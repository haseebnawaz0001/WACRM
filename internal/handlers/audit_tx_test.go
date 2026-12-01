package handlers_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// An audit row written in the handler's transaction goes when the change is
// rolled back, and stays when it commits (SEC-34).
func TestLogAuditTx_CommitsAndRollsBackWithTheChange(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	user := testutil.CreateTestUser(t, app.DB, org.ID)

	rolledBack := uuid.New()
	err := app.DB.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, app.LogAuditTxForTest(tx, org.ID, user.ID, "team", rolledBack,
			models.AuditActionDeleted, map[string]any{"name": "x"}, nil))
		return errors.New("the change failed")
	})
	require.Error(t, err)

	committed := uuid.New()
	require.NoError(t, app.DB.Transaction(func(tx *gorm.DB) error {
		return app.LogAuditTxForTest(tx, org.ID, user.ID, "team", committed,
			models.AuditActionDeleted, map[string]any{"name": "y"}, nil)
	}))

	var n int64
	app.DB.Model(&models.AuditLog{}).Where("resource_id = ?", rolledBack).Count(&n)
	assert.Zero(t, n, "a rolled-back change leaves no audit row")
	app.DB.Model(&models.AuditLog{}).Where("resource_id = ?", committed).Count(&n)
	assert.Equal(t, int64(1), n)
}

// A converted handler has its audit row by the time it responds.
func TestCreateRole_AuditRowCommitsWithTheRole(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := createAdminUser(t, app, org.ID)

	req := testutil.NewJSONRequest(t, map[string]any{
		"name":        "Auditors " + uuid.NewString()[:8],
		"description": "audit test",
		"is_default":  true,
	})
	testutil.SetAuthContext(req, org.ID, admin.ID)
	require.NoError(t, app.CreateRole(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))

	var n int64
	app.DB.Model(&models.AuditLog{}).
		Where("organization_id = ? AND resource_type = ? AND action = ?", org.ID, "role", models.AuditActionCreated).
		Count(&n)
	assert.Equal(t, int64(1), n)
}
