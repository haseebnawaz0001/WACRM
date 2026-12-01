package handlers

import (
	"errors"
	"sync"

	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// webhookAuth says which parts of a signed webhook delivery may be processed.
type webhookAuth struct {
	// phones are the phone_number_ids whose changes were verified. A phone ID
	// this install does not know is absent, and its changes are dropped.
	phones map[string]bool
	// wabaAccounts are, per WABA ID, the accounts whose app secret signed the
	// delivery. Template status updates go to these accounts only.
	wabaAccounts map[string][]models.WhatsAppAccount
}

// authenticateWebhook checks the X-Hub-Signature-256 header against every
// account the delivery touches (SEC-01). Meta signs the raw body with the app
// secret of the app the account belongs to, so each account's secret is
// tried, falling back to the global whatsapp.app_secret when the account has
// none. Every change is checked, not just the first, and changes without a
// phone number ID (template status updates) are checked against the accounts
// of their WABA.
//
// It returns nil, an HTTP status and a message when the delivery must be
// refused: an account with no secret available, or a signature that does not
// match.
func (a *App) authenticateWebhook(body, signature []byte, payload *WebhookPayload) (*webhookAuth, int, string) {
	auth := &webhookAuth{phones: map[string]bool{}, wabaAccounts: map[string][]models.WhatsAppAccount{}}

	var global string
	if a.Config != nil {
		global = a.Config.WhatsApp.AppSecret
	}
	secretFor := func(acc *models.WhatsAppAccount) string {
		if acc.AppSecret != "" {
			return acc.AppSecret
		}
		return global
	}
	verified := map[string]bool{} // one HMAC per distinct secret
	verify := func(secret string) bool {
		ok, seen := verified[secret]
		if !seen {
			ok = verifyWebhookSignature(body, signature, []byte(secret))
			verified[secret] = ok
		}
		return ok
	}

	for _, entry := range payload.Entry {
		for _, change := range entry.Changes {
			if change.Field == "message_template_status_update" {
				if _, done := auth.wabaAccounts[entry.ID]; done || entry.ID == "" {
					continue
				}
				var accounts []models.WhatsAppAccount
				if err := a.DB.Where("business_id = ?", entry.ID).Find(&accounts).Error; err != nil {
					a.Log.Error("Webhook: failed to look up accounts for WABA", "waba_id", entry.ID, "error", err)
					return nil, fasthttp.StatusInternalServerError, "Could not check signature"
				}
				var allowed []models.WhatsAppAccount
				missing := 0
				for i := range accounts {
					a.decryptAccountSecrets(&accounts[i])
					secret := secretFor(&accounts[i])
					if secret == "" {
						missing++
						continue
					}
					if verify(secret) {
						allowed = append(allowed, accounts[i])
					}
				}
				if len(accounts) > 0 && len(allowed) == 0 {
					if missing == len(accounts) {
						a.warnWebhookOnce("no-secret-waba:"+entry.ID,
							"Refusing webhooks for a WhatsApp Business Account with no app secret. Add the Meta app secret to its accounts, or set whatsapp.app_secret.",
							"waba_id", entry.ID)
						return nil, fasthttp.StatusForbidden, "No app secret configured"
					}
					a.Log.Warn("Invalid webhook signature", "waba_id", entry.ID, "field", change.Field)
					return nil, fasthttp.StatusForbidden, "Invalid signature"
				}
				auth.wabaAccounts[entry.ID] = allowed
				continue
			}

			phoneID := change.Value.Metadata.PhoneNumberID
			if phoneID == "" {
				continue
			}
			if _, done := auth.phones[phoneID]; done {
				continue
			}
			account, err := a.getWhatsAppAccountCached(phoneID)
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					// Not a number this install serves: nothing to process.
					auth.phones[phoneID] = false
					continue
				}
				a.Log.Error("Webhook: failed to look up account", "phone_id", phoneID, "error", err)
				return nil, fasthttp.StatusInternalServerError, "Could not check signature"
			}
			secret := secretFor(account)
			if secret == "" {
				a.warnWebhookOnce("no-secret-phone:"+phoneID,
					"Refusing webhooks for a WhatsApp account with no app secret. Add the Meta app secret in the account settings, or set whatsapp.app_secret.",
					"phone_id", phoneID, "account", account.Name)
				return nil, fasthttp.StatusForbidden, "No app secret configured"
			}
			if !verify(secret) {
				a.Log.Warn("Invalid webhook signature", "phone_id", phoneID, "field", change.Field)
				return nil, fasthttp.StatusForbidden, "Invalid signature"
			}
			auth.phones[phoneID] = true
		}
	}
	return auth, fasthttp.StatusOK, ""
}

// webhookWarned remembers which refusal reasons were already logged, so a
// misconfigured account logs once instead of once per delivery.
var webhookWarned sync.Map

func (a *App) warnWebhookOnce(key, msg string, kv ...any) {
	if _, loaded := webhookWarned.LoadOrStore(key, struct{}{}); loaded {
		a.Log.Debug(msg, kv...)
		return
	}
	a.Log.Warn(msg, kv...)
}
