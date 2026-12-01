package database

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crypto"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/zerodha/logf"
	"gorm.io/gorm"
)

// EncryptPlaintextSecrets encrypts secrets that were saved while no
// encryption key was configured (SEC-27). It is safe to run on every start:
//
//   - A value is treated as ciphertext only when it carries crypto's "enc:"
//     prefix. Every reader of these columns already decrypts through
//     crypto.Decrypt, which returns un-prefixed values unchanged, so encrypting
//     one here never breaks a reader.
//   - Prefixed values are left alone. If one does not decrypt with the current
//     key it is counted and reported, never rewritten, so a wrong key cannot
//     destroy data.
//   - With an empty key it does nothing.
//
// Covered: WhatsApp account access token, app secret and PIN; SSO client
// secrets; the organization's Meta app secret; the chatbot AI API key; and
// outgoing webhook signing secrets (their readers decrypt since batch J).
func EncryptPlaintextSecrets(db *gorm.DB, key string, log logf.Logger) error {
	if key == "" {
		return nil
	}
	var encrypted, undecryptable int

	check := func(v string) (needsEncrypt bool) {
		if v == "" {
			return false
		}
		if crypto.IsEncrypted(v) {
			if _, err := crypto.Decrypt(v, key); err != nil {
				undecryptable++
			}
			return false
		}
		return true
	}

	// WhatsApp accounts, soft-deleted ones included.
	var accounts []models.WhatsAppAccount
	if err := db.Unscoped().Select("id", "access_token", "app_secret", "pin").Find(&accounts).Error; err != nil {
		return fmt.Errorf("load whatsapp accounts: %w", err)
	}
	for _, acc := range accounts {
		updates := map[string]any{}
		for col, v := range map[string]string{"access_token": acc.AccessToken, "app_secret": acc.AppSecret, "pin": acc.Pin} {
			if !check(v) {
				continue
			}
			enc, err := crypto.Encrypt(v, key)
			if err != nil {
				return err
			}
			updates[col] = enc
		}
		if len(updates) == 0 {
			continue
		}
		if err := db.Unscoped().Model(&models.WhatsAppAccount{}).Where("id = ?", acc.ID).UpdateColumns(updates).Error; err != nil {
			log.Error("Could not encrypt WhatsApp account secrets", "account_id", acc.ID, "error", err)
			continue
		}
		encrypted += len(updates)
	}

	// SSO client secrets.
	var providers []models.SSOProvider
	if err := db.Unscoped().Select("id", "client_secret").Find(&providers).Error; err != nil {
		return fmt.Errorf("load sso providers: %w", err)
	}
	for _, p := range providers {
		if !check(p.ClientSecret) {
			continue
		}
		enc, err := crypto.Encrypt(p.ClientSecret, key)
		if err != nil {
			return err
		}
		if err := db.Unscoped().Model(&models.SSOProvider{}).Where("id = ?", p.ID).UpdateColumn("client_secret", enc).Error; err != nil {
			log.Error("Could not encrypt SSO client secret", "provider_id", p.ID, "error", err)
			continue
		}
		encrypted++
	}

	// Organization Meta app secret, kept inside the settings JSON.
	var orgs []struct {
		ID     uuid.UUID
		Secret string
	}
	if err := db.Raw(`SELECT id, settings->>'meta_app_secret_encrypted' AS secret FROM organizations
		WHERE COALESCE(settings->>'meta_app_secret_encrypted', '') <> ''`).Scan(&orgs).Error; err != nil {
		return fmt.Errorf("load organization settings: %w", err)
	}
	for _, o := range orgs {
		if !check(o.Secret) {
			continue
		}
		enc, err := crypto.Encrypt(o.Secret, key)
		if err != nil {
			return err
		}
		if err := db.Exec(`UPDATE organizations SET settings = jsonb_set(settings, '{meta_app_secret_encrypted}', to_jsonb(?::text)) WHERE id = ?`,
			enc, o.ID).Error; err != nil {
			log.Error("Could not encrypt organization Meta app secret", "organization_id", o.ID, "error", err)
			continue
		}
		encrypted++
	}

	// Single-column secrets: the chatbot AI provider key and outgoing webhook
	// signing secrets.
	for _, t := range []struct {
		table, column, label string
	}{
		{"chatbot_settings", "ai_api_key", "chatbot AI API key"},
		{"webhooks", "secret", "webhook signing secret"},
	} {
		var rows []struct {
			ID    uuid.UUID
			Value string
		}
		if err := db.Raw(`SELECT id, ` + t.column + ` AS value FROM ` + t.table +
			` WHERE COALESCE(` + t.column + `, '') <> ''`).Scan(&rows).Error; err != nil {
			return fmt.Errorf("load %s: %w", t.label, err)
		}
		for _, row := range rows {
			if !check(row.Value) {
				continue
			}
			enc, err := crypto.Encrypt(row.Value, key)
			if err != nil {
				return err
			}
			if err := db.Exec(`UPDATE `+t.table+` SET `+t.column+` = ? WHERE id = ?`, enc, row.ID).Error; err != nil {
				log.Error("Could not encrypt "+t.label, "id", row.ID, "error", err)
				continue
			}
			encrypted++
		}
	}

	if encrypted > 0 {
		log.Info("Encrypted secrets that were stored in plain text", "count", encrypted)
	}
	if undecryptable > 0 {
		log.Warn("Some stored secrets cannot be decrypted with the current encryption_key; they were left unchanged. Was the key changed?",
			"count", undecryptable)
	}
	return nil
}
