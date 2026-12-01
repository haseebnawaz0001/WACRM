package handlers_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// refuseAuditWritesFor makes every audit_logs insert for one organization fail,
// the way a full disk or a broken constraint would. The trigger only looks at
// that organization, so tests running beside this one keep auditing normally.
func refuseAuditWritesFor(t *testing.T, db *gorm.DB, orgID uuid.UUID) {
	t.Helper()
	name := "test_refuse_audit_" + strings.ReplaceAll(orgID.String(), "-", "")

	require.NoError(t, db.Exec(fmt.Sprintf(`
		CREATE FUNCTION %s() RETURNS trigger AS $fn$
		BEGIN
			IF NEW.organization_id = '%s'::uuid THEN
				RAISE EXCEPTION 'audit write refused by test';
			END IF;
			RETURN NEW;
		END
		$fn$ LANGUAGE plpgsql`, name, orgID)).Error)
	require.NoError(t, db.Exec(fmt.Sprintf(
		`CREATE TRIGGER %s BEFORE INSERT ON audit_logs FOR EACH ROW EXECUTE FUNCTION %s()`,
		name, name)).Error)

	t.Cleanup(func() {
		db.Exec(fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON audit_logs`, name))
		db.Exec(fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, name))
	})
}

func auditRows(t *testing.T, db *gorm.DB, orgID uuid.UUID, resourceType string, action models.AuditAction) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(&models.AuditLog{}).
		Where("organization_id = ? AND resource_type = ? AND action = ?", orgID, resourceType, action).
		Count(&n).Error)
	return n
}

// A change whose audit row cannot be written is not made (SEC-34). Before, the
// handler committed the change and then tried the audit write, so a failure
// there left a change nobody could trace.
func TestAuditWriteFailure_RollsBackTheChange(t *testing.T) {
	t.Run("a plain write", func(t *testing.T) {
		app := newTestApp(t)
		org := testutil.CreateTestOrganization(t, app.DB)
		user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithAdminRole(t, app.DB, org.ID))
		refuseAuditWritesFor(t, app.DB, org.ID)

		req := testutil.NewJSONRequest(t, map[string]any{
			"name":    "Unaudited reply",
			"content": "This should never be saved",
		})
		testutil.SetAuthContext(req, org.ID, user.ID)
		require.NoError(t, app.CreateCannedResponse(req))
		assert.Equal(t, fasthttp.StatusInternalServerError, testutil.GetResponseStatusCode(req))

		var saved int64
		app.DB.Model(&models.CannedResponse{}).
			Where("organization_id = ? AND name = ?", org.ID, "Unaudited reply").Count(&saved)
		assert.Zero(t, saved, "the canned response was saved without its audit row")
	})

	t.Run("a service with its own transaction and event", func(t *testing.T) {
		app := newTestApp(t)
		org, _ := dealOrg(t, app)
		admin := adminFor(t, app, org)
		contact := testutil.CreateTestContactWith(t, app.DB, org.ID,
			testutil.WithPhoneNumber("15554509301"))
		deal := createDealVia(t, app, org, admin, map[string]any{
			"contact_id": contact.ID.String(), "title": "Keep me", "value": 100,
		})
		dealID := uuid.MustParse(deal.ID)

		refuseAuditWritesFor(t, app.DB, org.ID)

		req := testutil.NewJSONRequest(t, nil)
		testutil.SetAuthContext(req, org.ID, admin.ID)
		testutil.SetPathParam(req, "id", deal.ID)
		require.NoError(t, app.DeleteDeal(req))
		assert.Equal(t, fasthttp.StatusInternalServerError, testutil.GetResponseStatusCode(req))

		var live int64
		app.DB.Model(&models.Deal{}).Where("id = ?", dealID).Count(&live)
		assert.Equal(t, int64(1), live, "the deal was deleted without its audit row")

		var events int64
		app.DB.Model(&models.CRMEventOutbox{}).
			Where("organization_id = ? AND type = ? AND subject_id = ?", org.ID, "deal.deleted", dealID).
			Count(&events)
		assert.Zero(t, events, "deal.deleted was announced for a delete that did not happen")
	})
}

// A change that succeeds leaves exactly one audit row: not none, and not a
// second one from a leftover after-commit write.
func TestAuditWrite_OneRowPerSuccessfulChange(t *testing.T) {
	t.Run("a plain write", func(t *testing.T) {
		app := newTestApp(t)
		org := testutil.CreateTestOrganization(t, app.DB)
		user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithAdminRole(t, app.DB, org.ID))

		req := testutil.NewJSONRequest(t, map[string]any{
			"name":    "Audited reply",
			"content": "Hello",
		})
		testutil.SetAuthContext(req, org.ID, user.ID)
		require.NoError(t, app.CreateCannedResponse(req))
		require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))

		assert.Equal(t, int64(1), auditRows(t, app.DB, org.ID, "canned_response", models.AuditActionCreated))
	})

	t.Run("a service with its own transaction and event", func(t *testing.T) {
		app := newTestApp(t)
		org, _ := dealOrg(t, app)
		admin := adminFor(t, app, org)
		contact := testutil.CreateTestContactWith(t, app.DB, org.ID,
			testutil.WithPhoneNumber("15554509302"))
		deal := createDealVia(t, app, org, admin, map[string]any{
			"contact_id": contact.ID.String(), "title": "Delete me", "value": 100,
		})

		req := testutil.NewJSONRequest(t, nil)
		testutil.SetAuthContext(req, org.ID, admin.ID)
		testutil.SetPathParam(req, "id", deal.ID)
		require.NoError(t, app.DeleteDeal(req))
		require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))

		assert.Equal(t, int64(1), auditRows(t, app.DB, org.ID, models.ResourceDeals, models.AuditActionCreated))
		assert.Equal(t, int64(1), auditRows(t, app.DB, org.ID, models.ResourceDeals, models.AuditActionDeleted))

		var events int64
		app.DB.Model(&models.CRMEventOutbox{}).
			Where("organization_id = ? AND type = ?", org.ID, "deal.deleted").Count(&events)
		assert.Equal(t, int64(1), events, "the delete and its event commit together")
	})
}
