package handlers_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A phone_id may belong to only one live WhatsApp account across all
// organizations (SEC-18), and the test database keeps rows between runs.
// Tests that need a fixed phone_id (for example because a fake Meta server
// echoes it back) release it first; everything else uses uniquePhoneID.

// uniquePhoneID returns a phone_id no other test uses.
func uniquePhoneID(prefix string) string {
	return prefix + "-" + uuid.NewString()[:12]
}

// releasePhoneID soft-deletes any live account holding phoneID. Only call it
// from tests that do not run in parallel.
func releasePhoneID(t *testing.T, db *gorm.DB, phoneID string) {
	t.Helper()
	require.NoError(t, db.Exec(
		`UPDATE whatsapp_accounts SET deleted_at = NOW() WHERE phone_id = ? AND deleted_at IS NULL`, phoneID).Error)
}
