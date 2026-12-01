package handlers_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/calling"
	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// callingApp is a test app with a CallManager wired, so the call-control
// handlers get past their "calling is not enabled" guard.
func callingApp(t *testing.T) *handlers.App {
	t.Helper()
	app := newTestApp(t)
	app.Config.Calling = config.CallingConfig{}
	app.CallManager = calling.NewManager(&app.Config.Calling, nil, app.DB, app.Redis, nil, nil, nil, app.Log)
	return app
}

func enableCalling(t *testing.T, app *handlers.App, org *models.Organization) {
	t.Helper()
	require.NoError(t, app.DB.Model(org).
		Update("settings", models.JSONB{"calling_enabled": true}).Error)
}

// SEC-14: call controls took the call-log ID from the URL and handed it to the
// CallManager, which never compared orgs, so a user in one organization could
// hold, resume, hang up or transfer another organization's live call.
func TestCallControls_RejectAnotherOrgsCall(t *testing.T) {
	app := callingApp(t)

	victimOrg := testutil.CreateTestOrganization(t, app.DB)
	victimContact := testutil.CreateTestContact(t, app.DB, victimOrg.ID)
	victimCall := seedCallLog(t, app, victimOrg.ID, victimContact.ID, nil)

	attackerOrg := testutil.CreateTestOrganization(t, app.DB)
	attacker := adminFor(t, app, attackerOrg)

	controls := map[string]func(*fastglue.Request) error{
		"hold":            app.HoldCall,
		"resume":          app.ResumeCall,
		"hangup_outgoing": app.HangupOutgoingCall,
	}
	for name, handler := range controls {
		t.Run(name, func(t *testing.T) {
			req := testutil.NewJSONRequest(t, nil)
			testutil.SetAuthContext(req, attackerOrg.ID, attacker.ID)
			testutil.SetPathParam(req, "id", victimCall.ID.String())

			require.NoError(t, handler(req))
			assert.Equal(t, fasthttp.StatusNotFound, testutil.GetResponseStatusCode(req))
		})
	}

	// The id-only update in HangupOutgoingCall must not have touched the row.
	var after models.CallLog
	require.NoError(t, app.DB.First(&after, "id = ?", victimCall.ID).Error)
	assert.Empty(t, after.DisconnectedBy)
}

func TestInitiateAgentTransfer_RejectsAnotherOrgsCall(t *testing.T) {
	app := callingApp(t)

	victimOrg := testutil.CreateTestOrganization(t, app.DB)
	victimContact := testutil.CreateTestContact(t, app.DB, victimOrg.ID)
	victimCall := seedCallLog(t, app, victimOrg.ID, victimContact.ID, nil)

	attackerOrg := testutil.CreateTestOrganization(t, app.DB)
	enableCalling(t, app, attackerOrg)
	attacker := adminFor(t, app, attackerOrg)
	team := models.Team{
		BaseModel:      models.BaseModel{ID: uuid.New()},
		OrganizationID: attackerOrg.ID,
		Name:           "team-" + uuid.NewString()[:8],
	}
	require.NoError(t, app.DB.Create(&team).Error)

	req := testutil.NewJSONRequest(t, map[string]any{
		"call_log_id": victimCall.ID.String(),
		"team_id":     team.ID.String(),
	})
	testutil.SetAuthContext(req, attackerOrg.ID, attacker.ID)

	require.NoError(t, app.InitiateAgentTransfer(req))
	assert.Equal(t, fasthttp.StatusNotFound, testutil.GetResponseStatusCode(req))
}

// The call-permission request looked the contact up with no agent scope, so
// any agent could message any contact in the org by ID.
func TestSendCallPermissionRequest_HidesAContactTheAgentCannotSee(t *testing.T) {
	app := callingApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	enableCalling(t, app, org)

	role := testutil.CreateTestRoleWithKeys(t, app.DB, org.ID, "caller-"+uuid.NewString()[:8],
		[]string{"outgoing_calls:write"})
	agent := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))

	other := testutil.CreateTestUser(t, app.DB, org.ID)
	contact := testutil.CreateTestContact(t, app.DB, org.ID)
	require.NoError(t, app.DB.Model(contact).Update("assigned_user_id", other.ID).Error)

	req := testutil.NewJSONRequest(t, map[string]any{
		"contact_id":       contact.ID.String(),
		"whatsapp_account": "acct",
	})
	testutil.SetAuthContext(req, org.ID, agent.ID)

	require.NoError(t, app.SendCallPermissionRequest(req))
	assert.Equal(t, fasthttp.StatusNotFound, testutil.GetResponseStatusCode(req))

	var count int64
	app.DB.Model(&models.CallPermission{}).Where("contact_id = ?", contact.ID).Count(&count)
	assert.Zero(t, count)
}
