package database_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crypto"
	"github.com/shridarpatil/whatomate/internal/database"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Batch B follow-up: the chatbot AI key and webhook signing secrets are now
// encrypted at startup like the other secrets.
func TestEncryptPlaintextSecrets_AIKeyAndWebhookSecrets(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cleanAll(t, db)
	org := testutil.CreateTestOrganization(t, db)

	settings := models.ChatbotSettings{BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID,
		AI: models.AIConfig{APIKey: "sk-plain"}}
	require.NoError(t, db.Create(&settings).Error)
	hook := models.Webhook{OrganizationID: org.ID, Name: "w", URL: "https://example.com",
		Events: models.StringArray{"contact.created"}, Secret: "hook-plain", IsActive: true}
	require.NoError(t, db.Create(&hook).Error)

	require.NoError(t, database.EncryptPlaintextSecrets(db, testKey, testutil.NopLogger()))

	var key, secret string
	require.NoError(t, db.Raw(`SELECT ai_api_key FROM chatbot_settings WHERE id = ?`, settings.ID).Scan(&key).Error)
	require.NoError(t, db.Raw(`SELECT secret FROM webhooks WHERE id = ?`, hook.ID).Scan(&secret).Error)
	require.True(t, crypto.IsEncrypted(key))
	require.True(t, crypto.IsEncrypted(secret))
	plain, err := crypto.Decrypt(key, testKey)
	require.NoError(t, err)
	assert.Equal(t, "sk-plain", plain)
	plain, err = crypto.Decrypt(secret, testKey)
	require.NoError(t, err)
	assert.Equal(t, "hook-plain", plain)
}

// COR-04: duplicates keep the unique indexes from being created without
// failing startup; once they are gone the indexes appear.
func TestBatchJIndexes_DuplicatesReportedNotFatal(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cleanAll(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	require.NoError(t, db.Exec(`DROP INDEX IF EXISTS idx_chatbot_sessions_one_active`).Error)
	for range 2 {
		require.NoError(t, db.Create(&models.ChatbotSession{
			BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, ContactID: contact.ID,
			WhatsAppAccount: "acct", PhoneNumber: "1", Status: models.SessionStatusActive,
			StartedAt: time.Now(), LastActivityAt: time.Now(),
		}).Error)
	}

	require.NoError(t, database.CreateIndexes(db), "duplicates must not fail startup")
	database.ReportBatchJDuplicates(db, testutil.NopLogger())
	indexExists := func(name string) bool {
		var n int64
		db.Raw(`SELECT COUNT(*) FROM pg_indexes WHERE indexname = ?`, name).Scan(&n)
		return n > 0
	}
	assert.False(t, indexExists("idx_chatbot_sessions_one_active"))
	assert.True(t, indexExists("idx_messages_org_wamid_unique"))

	require.NoError(t, db.Exec(`UPDATE chatbot_sessions SET status = 'cancelled' WHERE contact_id = ?`, contact.ID).Error)
	require.NoError(t, database.CreateIndexes(db))
	assert.True(t, indexExists("idx_chatbot_sessions_one_active"))
}
