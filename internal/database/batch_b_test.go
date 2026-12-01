package database_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crypto"
	"github.com/shridarpatil/whatomate/internal/database"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testKey = "batch-b-encryption-key-32-bytes!"

// SEC-27: plaintext secrets saved without a key are encrypted once a key is
// set; running again changes nothing, and values encrypted with another key
// are left untouched.
func TestEncryptPlaintextSecrets(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cleanAll(t, db)
	org := testutil.CreateTestOrganization(t, db)

	otherKeyCipher, err := crypto.Encrypt("from-another-key", "some-other-key")
	require.NoError(t, err)

	acc := models.WhatsAppAccount{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID,
		Name: "enc-acc", PhoneID: "enc-" + uuid.NewString()[:8], BusinessID: "biz",
		AccessToken: "EAAplain", AppSecret: "plainsecret", Pin: otherKeyCipher,
	}
	require.NoError(t, db.Create(&acc).Error)
	sso := models.SSOProvider{OrganizationID: org.ID, Provider: "google", ClientID: "cid", ClientSecret: "plain-client-secret"}
	require.NoError(t, db.Create(&sso).Error)
	require.NoError(t, db.Exec(`UPDATE organizations SET settings = '{"meta_app_secret_encrypted":"plain-meta"}' WHERE id = ?`, org.ID).Error)

	// No key: nothing happens.
	require.NoError(t, database.EncryptPlaintextSecrets(db, "", testutil.NopLogger()))
	var got models.WhatsAppAccount
	require.NoError(t, db.First(&got, "id = ?", acc.ID).Error)
	assert.Equal(t, "EAAplain", got.AccessToken)

	require.NoError(t, database.EncryptPlaintextSecrets(db, testKey, testutil.NopLogger()))

	require.NoError(t, db.First(&got, "id = ?", acc.ID).Error)
	assert.True(t, crypto.IsEncrypted(got.AccessToken))
	assert.True(t, crypto.IsEncrypted(got.AppSecret))
	assert.Equal(t, otherKeyCipher, got.Pin, "a value encrypted with another key must not be rewritten")
	got.DecryptSecrets(testKey)
	assert.Equal(t, "EAAplain", got.AccessToken)
	assert.Equal(t, "plainsecret", got.AppSecret)

	var gotSSO models.SSOProvider
	require.NoError(t, db.First(&gotSSO, "id = ?", sso.ID).Error)
	plain, err := crypto.Decrypt(gotSSO.ClientSecret, testKey)
	require.NoError(t, err)
	assert.Equal(t, "plain-client-secret", plain)

	var meta string
	require.NoError(t, db.Raw(`SELECT settings->>'meta_app_secret_encrypted' FROM organizations WHERE id = ?`, org.ID).Scan(&meta).Error)
	plain, err = crypto.Decrypt(meta, testKey)
	require.NoError(t, err)
	assert.Equal(t, "plain-meta", plain)

	// Second run is a no-op.
	require.NoError(t, db.First(&got, "id = ?", acc.ID).Error)
	before := got.AccessToken
	require.NoError(t, database.EncryptPlaintextSecrets(db, testKey, testutil.NopLogger()))
	require.NoError(t, db.First(&got, "id = ?", acc.ID).Error)
	assert.Equal(t, before, got.AccessToken)
}

// SEC-18: duplicates are found and reported instead of failing startup, and
// the unique-index step never errors because of them.
func TestDuplicatePhoneIDs_ReportedNotFatal(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cleanAll(t, db)
	orgA := testutil.CreateTestOrganization(t, db)
	orgB := testutil.CreateTestOrganization(t, db)

	phone := "dup-" + uuid.NewString()[:8]
	// The live unique index may already exist from an earlier clean start;
	// drop it so the legacy duplicate state can be reproduced.
	require.NoError(t, db.Exec(`DROP INDEX IF EXISTS idx_whatsapp_accounts_phone_live`).Error)
	for i, org := range []uuid.UUID{orgA.ID, orgB.ID} {
		require.NoError(t, db.Create(&models.WhatsAppAccount{
			BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org,
			Name: "dup-" + string(rune('a'+i)), PhoneID: phone, BusinessID: "b", AccessToken: "t",
		}).Error)
	}

	dups, err := database.FindDuplicatePhoneIDs(db)
	require.NoError(t, err)
	require.Len(t, dups, 1)
	assert.Equal(t, phone, dups[0].PhoneID)
	assert.EqualValues(t, 2, dups[0].Accounts)

	require.NoError(t, database.CreateIndexes(db), "duplicates must not fail startup")
	database.ReportDuplicatePhoneIDs(db, testutil.NopLogger())

	var idx int64
	db.Raw(`SELECT COUNT(*) FROM pg_indexes WHERE indexname = 'idx_whatsapp_accounts_phone_live'`).Scan(&idx)
	assert.Zero(t, idx, "index must wait until duplicates are gone")

	// Remove the duplicate: the next start creates the index.
	require.NoError(t, db.Where("phone_id = ? AND organization_id = ?", phone, orgB.ID).Delete(&models.WhatsAppAccount{}).Error)
	require.NoError(t, database.CreateIndexes(db))
	db.Raw(`SELECT COUNT(*) FROM pg_indexes WHERE indexname = 'idx_whatsapp_accounts_phone_live'`).Scan(&idx)
	assert.EqualValues(t, 1, idx)

	// And now a second live account with that number is refused by the database.
	err = db.Create(&models.WhatsAppAccount{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: orgB.ID,
		Name: "dup-again", PhoneID: phone, BusinessID: "b", AccessToken: "t",
	}).Error
	require.Error(t, err)
}
