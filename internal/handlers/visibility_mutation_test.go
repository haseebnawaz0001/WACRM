package handlers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/websocket"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// restrictedEditor can edit, delete and export contacts and use the inbox,
// but holds no contacts:read, so the contact scope applies to everything.
func restrictedEditor(t *testing.T, app *handlers.App, orgID uuid.UUID) *models.User {
	t.Helper()
	role := testutil.CreateTestRoleWithKeys(t, app.DB, orgID, "restricted-"+uuid.NewString()[:8],
		[]string{"contacts:write", "contacts:delete", "contacts:export",
			"chat:read", "chat:write", "chat.assign:write"})
	return testutil.CreateTestUser(t, app.DB, orgID, testutil.WithRoleID(&role.ID))
}

// hiddenContact belongs to somebody else, with an open conversation assigned
// to them, so nothing about it is visible to a restricted user.
func hiddenContact(t *testing.T, app *handlers.App, orgID uuid.UUID) (*models.Contact, *models.User) {
	t.Helper()
	owner := testutil.CreateTestUser(t, app.DB, orgID)
	contact := testutil.CreateTestContactWith(t, app.DB, orgID,
		testutil.WithPhoneNumber(fmt.Sprintf("1555%07d", time.Now().UnixNano()%10000000)))
	require.NoError(t, app.DB.Model(contact).Update("assigned_user_id", owner.ID).Error)
	require.NoError(t, app.DB.Create(&models.Conversation{
		OrganizationID: orgID, ContactID: contact.ID, AssigneeID: &owner.ID,
		Status: models.ConversationOpen, Handling: models.HandlingHuman, OpenedAt: time.Now(),
	}).Error)
	return contact, owner
}

// Review SEC-15: every contact- and conversation-touching endpoint applies the
// same scope as the contact list. A restricted role used to resolve, snooze,
// assign, edit, tag, delete, read messages and media of, and export contacts
// it could not see in the list.
func TestRestrictedRole_CannotReachAHiddenContactThroughAnyEndpoint(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	agent := restrictedEditor(t, app, org.ID)
	contact, owner := hiddenContact(t, app, org.ID)

	rel := withStorageDir(t, app, "images/hidden.jpg", []byte("\xFF\xD8\xFF\xE0jpeg"))
	media := makeMediaMessage(t, app, org.ID, contact.ID, rel)

	byContact := func(body any) *fastglue.Request {
		req := testutil.NewJSONRequest(t, body)
		testutil.SetAuthContext(req, org.ID, agent.ID)
		testutil.SetPathParam(req, "id", contact.ID.String())
		return req
	}
	action := func(body map[string]any) *fastglue.Request {
		body["contact_id"] = contact.ID.String()
		req := testutil.NewJSONRequest(t, body)
		testutil.SetAuthContext(req, org.ID, agent.ID)
		return req
	}

	cases := []struct {
		name string
		call func() (*fastglue.Request, error)
		want int
	}{
		{"UpdateContact", func() (*fastglue.Request, error) {
			r := byContact(map[string]any{"profile_name": "renamed"})
			return r, app.UpdateContact(r)
		}, fasthttp.StatusNotFound},
		{"UpdateContactTags", func() (*fastglue.Request, error) {
			r := byContact(map[string]any{"tags": []string{"x"}})
			return r, app.UpdateContactTags(r)
		}, fasthttp.StatusNotFound},
		{"AssignContact", func() (*fastglue.Request, error) {
			r := byContact(map[string]any{"user_id": agent.ID})
			return r, app.AssignContact(r)
		}, fasthttp.StatusNotFound},
		{"DeleteContact", func() (*fastglue.Request, error) {
			r := byContact(nil)
			return r, app.DeleteContact(r)
		}, fasthttp.StatusNotFound},
		{"GetMessages", func() (*fastglue.Request, error) {
			r := byContact(nil)
			return r, app.GetMessages(r)
		}, fasthttp.StatusNotFound},
		{"GetConversation", func() (*fastglue.Request, error) {
			r := byContact(nil)
			return r, app.GetConversation(r)
		}, fasthttp.StatusNotFound},
		{"ResolveConversation", func() (*fastglue.Request, error) {
			r := action(map[string]any{})
			return r, app.ResolveConversation(r)
		}, fasthttp.StatusNotFound},
		{"SnoozeConversation", func() (*fastglue.Request, error) {
			r := action(map[string]any{"until": time.Now().Add(time.Hour)})
			return r, app.SnoozeConversation(r)
		}, fasthttp.StatusNotFound},
		{"MarkConversationPending", func() (*fastglue.Request, error) {
			r := action(map[string]any{})
			return r, app.MarkConversationPending(r)
		}, fasthttp.StatusNotFound},
		{"AssignConversation", func() (*fastglue.Request, error) {
			r := action(map[string]any{"assignee_id": agent.ID.String()})
			return r, app.AssignConversation(r)
		}, fasthttp.StatusNotFound},
		{"ServeMedia", func() (*fastglue.Request, error) {
			r := testutil.NewGETRequest(t)
			testutil.SetAuthContext(r, org.ID, agent.ID)
			testutil.SetPathParam(r, "message_id", media.ID.String())
			return r, app.ServeMedia(r)
		}, fasthttp.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := tc.call()
			require.NoError(t, err)
			assert.Equal(t, tc.want, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
		})
	}

	// Nothing changed hands.
	var after models.Contact
	require.NoError(t, app.DB.First(&after, contact.ID).Error)
	assert.Equal(t, &owner.ID, after.AssignedUserID)
	assert.NotEqual(t, "renamed", after.ProfileName)

	// Export without a segment leaves the hidden contact out.
	req := testutil.NewJSONRequest(t, map[string]any{
		"table": "contacts", "columns": []string{"phone_number", "profile_name"},
	})
	testutil.SetAuthContext(req, org.ID, agent.ID)
	require.NoError(t, app.ExportData(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
	assert.NotContains(t, string(testutil.GetResponseBody(req)), contact.PhoneNumber)
}

// GetMessages declared contacts:read and checked nothing; a user with
// neither contacts:read nor chat:read must be refused.
func TestGetMessages_RequiresAPermission(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	role := testutil.CreateTestRoleWithKeys(t, app.DB, org.ID, "nothing-"+uuid.NewString()[:8], []string{"tags:read"})
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))
	contact := testutil.CreateTestContact(t, app.DB, org.ID)
	require.NoError(t, app.DB.Model(contact).Update("assigned_user_id", user.ID).Error)

	req := testutil.NewGETRequest(t)
	testutil.SetAuthContext(req, org.ID, user.ID)
	testutil.SetPathParam(req, "id", contact.ID.String())
	require.NoError(t, app.GetMessages(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))
}

// COR-31: the conversation's assignee can open the contact whose messages
// they receive.
func TestGetContact_AllowsTheConversationAssignee(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	agent := chatOnlyAgent(t, app, org.ID)
	contact := testutil.CreateTestContact(t, app.DB, org.ID)
	require.NoError(t, app.DB.Create(&models.Conversation{
		OrganizationID: org.ID, ContactID: contact.ID, AssigneeID: &agent.ID,
		Status: models.ConversationOpen, Handling: models.HandlingHuman, OpenedAt: time.Now(),
	}).Error)

	req := testutil.NewGETRequest(t)
	testutil.SetAuthContext(req, org.ID, agent.ID)
	testutil.SetPathParam(req, "id", contact.ID.String())
	require.NoError(t, app.GetContact(req))
	assert.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req))

	got := app.FilterUsersWhoCanSeeContact(org.ID, contact, []uuid.UUID{agent.ID})
	assert.Equal(t, []uuid.UUID{agent.ID}, got, "audience and scope agree")
}

func adminUser(t *testing.T, app *handlers.App, orgID uuid.UUID) *models.User {
	t.Helper()
	role := testutil.CreateAdminRole(t, app.DB, orgID)
	return testutil.CreateTestUser(t, app.DB, orgID, testutil.WithRoleID(&role.ID))
}

func outboxTypes(t *testing.T, app *handlers.App, contactID uuid.UUID) []string {
	t.Helper()
	var types []string
	require.NoError(t, app.DB.Model(&models.CRMEventOutbox{}).
		Where("contact_id = ?", contactID).Order("occurred_at").Pluck("type", &types).Error)
	return types
}

// COR-30: "VIP" and "vip" are one tag in the single-contact editor too.
func TestUpdateContactTags_IsCaseInsensitive(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := adminUser(t, app, org.ID)
	contact := testutil.CreateTestContact(t, app.DB, org.ID)
	require.NoError(t, app.DB.Model(contact).Update("tags", models.JSONBArray{"VIP"}).Error)

	req := testutil.NewJSONRequest(t, map[string]any{"tags": []string{"vip", "Lead", "lead"}})
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "id", contact.ID.String())
	require.NoError(t, app.UpdateContactTags(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req))

	var after models.Contact
	require.NoError(t, app.DB.First(&after, contact.ID).Error)
	assert.Len(t, after.Tags, 2, "no duplicate tag by case")

	types := outboxTypes(t, app, contact.ID)
	assert.Equal(t, []string{"contact.tag_added"}, filter(types, "contact.tag_"),
		"VIP→vip is not a change; Lead is one tag added")
}

func filter(in []string, prefix string) []string {
	out := []string{}
	for _, s := range in {
		if strings.HasPrefix(s, prefix) {
			out = append(out, s)
		}
	}
	return out
}

// COR-29, SEC-34: assigning a contact emits contact.assigned and writes an
// audit row with the change.
func TestAssignContact_EmitsEventAndAuditRow(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := adminUser(t, app, org.ID)
	agent := testutil.CreateTestUser(t, app.DB, org.ID)
	contact := testutil.CreateTestContact(t, app.DB, org.ID)

	req := testutil.NewJSONRequest(t, map[string]any{"user_id": agent.ID})
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "id", contact.ID.String())
	require.NoError(t, app.AssignContact(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))

	assert.Contains(t, outboxTypes(t, app, contact.ID), "contact.assigned")

	var audits []models.AuditLog
	require.NoError(t, app.DB.Where("resource_id = ? AND action = ?", contact.ID, models.AuditActionAssigned).
		Find(&audits).Error)
	require.Len(t, audits, 1)
	assert.Equal(t, admin.ID, audits[0].UserID)
}

// SEC-16: an assignee or team from another organization is refused.
func TestAssign_RejectsAForeignUserOrTeam(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	other := testutil.CreateTestOrganization(t, app.DB)
	admin := adminUser(t, app, org.ID)
	stranger := testutil.CreateTestUser(t, app.DB, other.ID)
	foreignTeam := models.Team{BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: other.ID, Name: "Theirs"}
	require.NoError(t, app.DB.Create(&foreignTeam).Error)

	contact := testutil.CreateTestContact(t, app.DB, org.ID)
	require.NoError(t, app.DB.Create(&models.Conversation{
		OrganizationID: org.ID, ContactID: contact.ID,
		Status: models.ConversationOpen, Handling: models.HandlingHuman, OpenedAt: time.Now(),
	}).Error)

	t.Run("contact owner", func(t *testing.T) {
		req := testutil.NewJSONRequest(t, map[string]any{"user_id": stranger.ID})
		testutil.SetAuthContext(req, org.ID, admin.ID)
		testutil.SetPathParam(req, "id", contact.ID.String())
		require.NoError(t, app.AssignContact(req))
		assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))
	})
	t.Run("conversation assignee", func(t *testing.T) {
		req := testutil.NewJSONRequest(t, map[string]any{
			"contact_id": contact.ID.String(), "assignee_id": stranger.ID.String()})
		testutil.SetAuthContext(req, org.ID, admin.ID)
		require.NoError(t, app.AssignConversation(req))
		assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))
	})
	t.Run("conversation team", func(t *testing.T) {
		req := testutil.NewJSONRequest(t, map[string]any{
			"contact_id": contact.ID.String(), "team_id": foreignTeam.ID.String()})
		testutil.SetAuthContext(req, org.ID, admin.ID)
		require.NoError(t, app.AssignConversation(req))
		assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))
	})

	var conv models.Conversation
	require.NoError(t, app.DB.Where("contact_id = ?", contact.ID).First(&conv).Error)
	assert.Nil(t, conv.AssigneeID)
	assert.Nil(t, conv.TeamID)
}

// COR-29: a transfer the bot makes is announced like one made by hand.
func TestBotTransfer_EmitsTransferCreated(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	account := testutil.CreateTestWhatsAppAccount(t, app.DB, org.ID)
	contact := testutil.CreateTestContact(t, app.DB, org.ID)

	app.CreateTransferToQueueForTest(account, contact, models.TransferSourceFlow)

	var transfer models.AgentTransfer
	require.NoError(t, app.DB.Where("contact_id = ?", contact.ID).First(&transfer).Error)
	assert.Contains(t, outboxTypes(t, app, contact.ID), "transfer.created")

	var row models.CRMEventOutbox
	require.NoError(t, app.DB.Where("contact_id = ? AND type = ?", contact.ID, "transfer.created").First(&row).Error)
	assert.Equal(t, transfer.ID.String(), row.Data["transfer_id"])
}

// SEC-11: AssignAgentTransfer requires transfers:write.
func TestAssignAgentTransfer_RequiresTransfersWrite(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	account := testutil.CreateTestWhatsAppAccount(t, app.DB, org.ID)
	role := testutil.CreateTestRoleWithKeys(t, app.DB, org.ID, "pickup-"+uuid.NewString()[:8],
		[]string{"transfers:read", "transfers:pickup", "chat:read"})
	agent := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))
	holder := testutil.CreateTestUser(t, app.DB, org.ID)
	contact := testutil.CreateTestContact(t, app.DB, org.ID)

	transfer := models.AgentTransfer{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, ContactID: contact.ID,
		WhatsAppAccount: account.Name, PhoneNumber: contact.PhoneNumber,
		Status: models.TransferStatusActive, Source: models.TransferSourceManual, AgentID: &holder.ID,
	}
	require.NoError(t, app.DB.Create(&transfer).Error)

	for _, body := range []map[string]any{{}, {"agent_id": ""}} {
		req := testutil.NewJSONRequest(t, body)
		testutil.SetAuthContext(req, org.ID, agent.ID)
		testutil.SetPathParam(req, "id", transfer.ID.String())
		require.NoError(t, app.AssignAgentTransfer(req))
		assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))
	}

	var after models.AgentTransfer
	require.NoError(t, app.DB.First(&after, transfer.ID).Error)
	assert.Equal(t, &holder.ID, after.AgentID, "the transfer stays with its agent")

	// With transfers:write, the same request works and is announced.
	admin := adminUser(t, app, org.ID)
	req := testutil.NewJSONRequest(t, map[string]any{"agent_id": ""})
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "id", transfer.ID.String())
	require.NoError(t, app.AssignAgentTransfer(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
	assert.Contains(t, outboxTypes(t, app, contact.ID), "transfer.assigned")
}

// SEC-28: transfer broadcasts carry ids only and reach only users who can
// see the contact.
func TestTransferBroadcast_CarriesNoContactDetailsAndRespectsVisibility(t *testing.T) {
	hub := websocket.NewHub(testutil.NopLogger())
	go hub.Run()
	app := newTestApp(t)
	app.WSHub = hub
	hub.SetAudience(app.UsersWhoCanSeeContact)

	org := testutil.CreateTestOrganization(t, app.DB)
	admin := adminUser(t, app, org.ID)
	outsider := chatOnlyAgent(t, app, org.ID)
	contact, owner := hiddenContact(t, app, org.ID)
	require.NoError(t, app.DB.Model(contact).Update("profile_name", "Secret Name").Error)

	adminClient := websocket.NewClient(hub, nil, admin.ID, org.ID)
	outsiderClient := websocket.NewClient(hub, nil, outsider.ID, org.ID)
	hub.Register(adminClient)
	hub.Register(outsiderClient)
	require.Eventually(t, func() bool { return hub.GetClientCount() == 2 }, 2*time.Second, 10*time.Millisecond)

	req := testutil.NewJSONRequest(t, map[string]any{
		"contact_id": contact.ID.String(), "whatsapp_account": "acct", "notes": "private note",
		// Assigned, not queued: a queued transfer is visible to every agent
		// who could pick it up, which is the rule working as intended.
		"agent_id": owner.ID.String(),
	})
	// Transfer updates reach browsers through the outbox relay (DUP-13), so
	// run the relay and the fan-out subscriber the way the server does.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, app.StartCRMEventSubscriber(ctx))

	testutil.SetAuthContext(req, org.ID, admin.ID)
	require.NoError(t, app.CreateAgentTransfer(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
	// Hand this contact's transfer event to the fan-out sink, as the relay
	// would, without draining every other test's outbox rows first.
	var row models.CRMEventOutbox
	require.NoError(t, app.DB.Where("contact_id = ? AND type = ?", contact.ID, "transfer.created").First(&row).Error)
	sink := &crmevents.WSFanoutSink{Redis: app.Redis}
	require.NoError(t, sink.Handle(ctx, crmevents.EventFromOutbox(row)))

	// The admin may first get this contact's other realtime messages; wait
	// for the transfer one.
	var msg websocket.WSMessage
	deadline := time.After(3 * time.Second)
	for msg.Type != websocket.TypeTransferUpdated {
		select {
		case data := <-adminClient.SendChan():
			require.NoError(t, json.Unmarshal(data, &msg))
			raw := string(data)
			assert.NotContains(t, raw, contact.PhoneNumber)
			assert.NotContains(t, raw, "Secret Name")
			assert.NotContains(t, raw, "private note")
		case <-deadline:
			t.Fatal("the admin got no transfer update")
		}
	}
	payload, _ := msg.Payload.(map[string]any)
	assert.Equal(t, "transfer.created", payload["event"])
	assert.Equal(t, contact.ID.String(), payload["contact_id"])
	assert.NotEmpty(t, payload["subject_id"], "the transfer id travels so the client can fetch it")

	timeout := time.After(300 * time.Millisecond)
	for {
		select {
		case data := <-outsiderClient.SendChan():
			var other websocket.WSMessage
			require.NoError(t, json.Unmarshal(data, &other))
			assert.NotEqual(t, websocket.TypeTransferUpdated, other.Type,
				"a user who cannot see the contact got %s", data)
			assert.NotContains(t, string(data), contact.ID.String())
		case <-timeout:
			return
		}
	}
}

// Follow-up E: hold music and ringback must be this organization's audio.
func TestUpdateOrganizationSettings_RefusesAnotherOrgsAudio(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	other := testutil.CreateTestOrganization(t, app.DB)
	admin := adminUser(t, app, org.ID)

	for _, key := range []string{"hold_music_file", "ringback_file"} {
		req := testutil.NewJSONRequest(t, map[string]any{key: fmt.Sprintf("org_%s_hold.ogg", other.ID)})
		testutil.SetAuthContext(req, org.ID, admin.ID)
		require.NoError(t, app.UpdateOrganizationSettings(req))
		assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req), key)

		// A legacy name the org never referenced is refused too.
		req = testutil.NewJSONRequest(t, map[string]any{key: uuid.NewString() + ".ogg"})
		testutil.SetAuthContext(req, org.ID, admin.ID)
		require.NoError(t, app.UpdateOrganizationSettings(req))
		assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req), key)
	}

	req := testutil.NewJSONRequest(t, map[string]any{"hold_music_file": fmt.Sprintf("org_%s_hold.ogg", org.ID)})
	testutil.SetAuthContext(req, org.ID, admin.ID)
	require.NoError(t, app.UpdateOrganizationSettings(req))
	assert.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
}
