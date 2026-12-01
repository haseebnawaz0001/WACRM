package handlers_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/calling"
	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/middleware"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// openWindow records that the customer wrote just now, which is what opens
// WhatsApp's 24-hour window for free-form messages.
func openWindow(t *testing.T, db *gorm.DB, contact *models.Contact) {
	t.Helper()
	now := time.Now()
	require.NoError(t, db.Model(contact).Update("last_inbound_at", now).Error)
	contact.LastInboundAt = &now
}

// windowContact creates a contact who wrote just now, so free-form messages
// to them are allowed.
func windowContact(t *testing.T, db *gorm.DB, orgID uuid.UUID, accountName string) *models.Contact {
	t.Helper()
	contact := testutil.CreateTestContactWith(t, db, orgID, testutil.WithContactAccount(accountName))
	openWindow(t, db, contact)
	return contact
}

// messageSentEvent returns the message.sent outbox row for a message.
func messageSentEvent(t *testing.T, db *gorm.DB, messageID uuid.UUID) models.CRMEventOutbox {
	t.Helper()
	var events []models.CRMEventOutbox
	require.NoError(t, db.Where("type = ? AND subject_id = ?",
		string(models.WebhookEventMessageSent), messageID).Find(&events).Error)
	require.Len(t, events, 1, "every send records exactly one message.sent")
	return events[0]
}

func approvedTemplate(t *testing.T, db *gorm.DB, orgID uuid.UUID, accountName, body string) *models.Template {
	t.Helper()
	tpl := &models.Template{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  orgID,
		WhatsAppAccount: accountName,
		Name:            "tpl_" + uuid.NewString()[:8],
		DisplayName:     "Order update",
		Language:        "en",
		Category:        "UTILITY",
		Status:          "approved", // any case: Meta's spelling has varied
		BodyContent:     body,
	}
	require.NoError(t, db.Create(tpl).Error)
	return tpl
}

// COR-25: a free-form reply to a customer who has not written in 24 hours is
// refused with a sentence the agent can act on — and nothing reaches Meta or
// the thread.
func TestSendMessage_OutsideTheWindowIsRefusedInPlainLanguage(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newMsgTestApp(t, mock)
	org := testutil.CreateTestOrganization(t, app.DB)
	role := testutil.CreateAdminRole(t, app.DB, org.ID)
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))
	account := createTestAccount(t, app, org.ID)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))

	// We wrote to them a minute ago; they last wrote three days ago. Our
	// send does not open the window (COR-02).
	recent, old := time.Now().Add(-time.Minute), time.Now().Add(-72*time.Hour)
	require.NoError(t, app.DB.Model(contact).Updates(map[string]any{
		"last_message_at": recent, "last_inbound_at": old,
	}).Error)

	req := testutil.NewJSONRequest(t, map[string]any{"type": "text", "content": map[string]string{"body": "Hi"}})
	testutil.SetAuthContext(req, org.ID, user.ID)
	testutil.SetPathParam(req, "id", contact.ID.String())
	require.NoError(t, app.SendMessage(req))

	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))
	assert.Contains(t, string(testutil.GetResponseBody(req)),
		"This customer last wrote more than 24 hours ago. Send an approved template instead.")
	assert.Empty(t, mock.sentMessages, "nothing is sent to Meta")

	var count int64
	app.DB.Model(&models.Message{}).Where("contact_id = ?", contact.ID).Count(&count)
	assert.Zero(t, count, "a refused send leaves nothing in the thread")
}

// Every send path records a message row and one message.sent event carrying
// who sent it (DUP-01, COR-26, COR-35). Chatbot and SLA sends used to emit no
// message.sent at all.
func TestSendPaths_EachRecordsMessageSentWithItsSenderType(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newMsgTestApp(t, mock)
	org := testutil.CreateTestOrganization(t, app.DB)
	account := createTestAccount(t, app, org.ID)
	userID := testutil.CreateTestUser(t, app.DB, org.ID).ID

	cases := []struct {
		name      string
		opts      handlers.MessageSendOptions
		sender    models.SenderType
		actorType string
	}{
		{"agent", func() handlers.MessageSendOptions {
			o := handlers.DefaultSendOptions()
			o.SentByUserID = &userID
			return o
		}(), models.SenderAgent, crmevents.ActorUser},
		{"api", func() handlers.MessageSendOptions {
			o := handlers.APISendOptions()
			o.SentByUserID = &userID
			return o
		}(), models.SenderAPI, crmevents.ActorAPI},
		{"chatbot", handlers.ChatbotSendOptions(), models.SenderBot, crmevents.ActorBot},
		{"sla", handlers.SLASendOptions(), models.SenderSystem, crmevents.ActorSystem},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
			openWindow(t, app.DB, contact)

			msg, err := app.SendOutgoingMessage(context.Background(), handlers.OutgoingMessageRequest{
				Account: account, Contact: contact, Type: models.MessageTypeText, Content: "hello " + tc.name,
			}, tc.opts)
			require.NoError(t, err)
			app.WaitForBackgroundTasks()

			var row models.Message
			require.NoError(t, app.DB.First(&row, msg.ID).Error)
			assert.Equal(t, tc.sender, row.SenderType)
			assert.Equal(t, models.MessageStatusSent, row.Status)

			event := messageSentEvent(t, app.DB, msg.ID)
			assert.Equal(t, string(tc.sender), event.Data["sender_type"])
			assert.Equal(t, tc.actorType, event.ActorType)

			var stored models.Contact
			require.NoError(t, app.DB.First(&stored, contact.ID).Error)
			assert.Equal(t, "hello "+tc.name, stored.LastMessagePreview)
		})
	}

	t.Run("automation", func(t *testing.T) {
		contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
		openWindow(t, app.DB, contact)

		id, err := app.AutomationMessengerForTest().SendText(context.Background(), org.ID, contact.ID, "nudge")
		require.NoError(t, err)

		var row models.Message
		require.NoError(t, app.DB.First(&row, id).Error)
		assert.Equal(t, models.SenderAutomation, row.SenderType)
		event := messageSentEvent(t, app.DB, id)
		assert.Equal(t, string(models.SenderAutomation), event.Data["sender_type"])
		assert.Equal(t, crmevents.ActorAutomation, event.ActorType)
	})
}

// A message sent by an automation's action carries the rule's Origin on its
// message.sent event, so loop protection can follow a chain that passes
// through a message (COR-35, COR-01).
func TestAutomationSend_MessageSentCarriesTheRulesOrigin(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newMsgTestApp(t, mock)
	org := testutil.CreateTestOrganization(t, app.DB)
	account := createTestAccount(t, app, org.ID)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
	openWindow(t, app.DB, contact)

	ruleID := uuid.New()
	ctx := crmevents.WithOrigin(context.Background(), crmevents.Origin{RuleID: &ruleID, Depth: 2})

	id, err := app.AutomationMessengerForTest().SendText(ctx, org.ID, contact.ID, "from a rule")
	require.NoError(t, err)

	event := messageSentEvent(t, app.DB, id)
	require.NotNil(t, event.OriginRuleID, "the event names the rule that caused it")
	assert.Equal(t, ruleID, *event.OriginRuleID)
	assert.Equal(t, 2, event.OriginDepth)
}

// An automation's free-form message outside the window is refused by the
// service with the window error, not sent for Meta to reject.
func TestAutomationSend_OutsideTheWindowIsRefused(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newMsgTestApp(t, mock)
	org := testutil.CreateTestOrganization(t, app.DB)
	account := createTestAccount(t, app, org.ID)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
	// A campaign just went out: last_message_at is fresh, the customer never wrote.
	require.NoError(t, app.DB.Model(contact).Update("last_message_at", time.Now()).Error)

	_, err := app.AutomationMessengerForTest().SendText(context.Background(), org.ID, contact.ID, "hi")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "24-hour")
	assert.Empty(t, mock.sentMessages)
}

// COR-18 / COR-32: send-by-phone resolves through the lifecycle service with
// the organization's country code, so a local "0321…" and the international
// "92321…" are one contact — stored in the form WhatsApp can deliver to.
func TestSendTemplate_ByPhoneResolvesLocalAndInternationalToOneContact(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newMsgTestApp(t, mock)
	org := testutil.CreateTestOrganization(t, app.DB)
	require.NoError(t, app.DB.Model(org).Update("settings", models.JSONB{"default_country_code": "92"}).Error)
	role := testutil.CreateAdminRole(t, app.DB, org.ID)
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))
	account := createTestAccount(t, app, org.ID)
	tpl := approvedTemplate(t, app.DB, org.ID, account.Name, "Your order is ready")

	local := "03211234567"
	international := "923211234567"

	for _, phone := range []string{local, international} {
		req := testutil.NewJSONRequest(t, map[string]any{"phone_number": phone, "template_id": tpl.ID.String()})
		testutil.SetAuthContext(req, org.ID, user.ID)
		require.NoError(t, app.SendTemplateMessage(req))
		require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
	}
	app.WaitForBackgroundTasks()

	var found []models.Contact
	require.NoError(t, app.DB.Where("organization_id = ?", org.ID).Find(&found).Error)
	require.Len(t, found, 1, "0321… and 92321… are the same person")
	assert.Equal(t, international, found[0].PhoneNumber, "stored in international form")
	assert.Equal(t, "manual", found[0].Source, "created through the lifecycle service, with a source")

	require.Len(t, mock.sentMessages, 2)
	for _, sent := range mock.sentMessages {
		assert.Equal(t, international, sent["to"])
	}
}

// COR-24: an API key's template send is recorded as an API send, and the
// approval check is the shared, case-insensitive one.
func TestSendTemplate_APIKeySendIsRecordedAsAPI(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newMsgTestApp(t, mock)
	org := testutil.CreateTestOrganization(t, app.DB)
	role := testutil.CreateAdminRole(t, app.DB, org.ID)
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))
	account := createTestAccount(t, app, org.ID)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
	tpl := approvedTemplate(t, app.DB, org.ID, account.Name, "Hi {{1}}")

	req := testutil.NewJSONRequest(t, map[string]any{
		"contact_id": contact.ID.String(), "template_id": tpl.ID.String(),
		"template_params": map[string]string{"1": "Amara"},
	})
	testutil.SetAuthContext(req, org.ID, user.ID)
	req.RequestCtx.SetUserValue(middleware.ContextKeyAuthMethod, middleware.AuthMethodAPIKey)
	require.NoError(t, app.SendTemplateMessage(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
	app.WaitForBackgroundTasks()

	var row models.Message
	require.NoError(t, app.DB.Where("contact_id = ?", contact.ID).First(&row).Error)
	assert.Equal(t, models.SenderAPI, row.SenderType)
	assert.Equal(t, "Hi Amara", row.Content)
	event := messageSentEvent(t, app.DB, row.ID)
	assert.Equal(t, string(models.SenderAPI), event.Data["sender_type"])
}

// COR-24 / COR-37: a missing value is reported once, by the shared check.
func TestSendTemplate_MissingValueIsNamed(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newMsgTestApp(t, mock)
	org := testutil.CreateTestOrganization(t, app.DB)
	role := testutil.CreateAdminRole(t, app.DB, org.ID)
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))
	account := createTestAccount(t, app, org.ID)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
	tpl := approvedTemplate(t, app.DB, org.ID, account.Name, "Hi {{name}}")

	req := testutil.NewJSONRequest(t, map[string]any{"contact_id": contact.ID.String(), "template_id": tpl.ID.String()})
	testutil.SetAuthContext(req, org.ID, user.ID)
	require.NoError(t, app.SendTemplateMessage(req))
	testutil.AssertErrorResponse(t, req, fasthttp.StatusBadRequest, "Missing: name")
	assert.Empty(t, mock.sentMessages)
}

// COR-18: the contact_id branch applies the agent's visibility scope.
func TestSendTemplate_ContactIDBranchAppliesTheAgentScope(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newMsgTestApp(t, mock)
	org := testutil.CreateTestOrganization(t, app.DB)
	role := testutil.CreateTestRoleWithKeys(t, app.DB, org.ID, "chatter-"+uuid.NewString()[:8], []string{"chat:write"})
	agent := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))
	other := testutil.CreateTestUser(t, app.DB, org.ID)
	account := createTestAccount(t, app, org.ID)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
	require.NoError(t, app.DB.Model(contact).Update("assigned_user_id", other.ID).Error)
	tpl := approvedTemplate(t, app.DB, org.ID, account.Name, "Hello")

	req := testutil.NewJSONRequest(t, map[string]any{"contact_id": contact.ID.String(), "template_id": tpl.ID.String()})
	testutil.SetAuthContext(req, org.ID, agent.ID)
	require.NoError(t, app.SendTemplateMessage(req))
	assert.Equal(t, fasthttp.StatusNotFound, testutil.GetResponseStatusCode(req))
	assert.Empty(t, mock.sentMessages)
}

// COR-34: a reaction goes through the WhatsApp client, addressed by BSUID as
// well as phone, before it is recorded.
func TestSendReaction_GoesThroughTheClient(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newMsgTestApp(t, mock)
	org := testutil.CreateTestOrganization(t, app.DB)
	role := testutil.CreateAdminRole(t, app.DB, org.ID)
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))
	account := createTestAccount(t, app, org.ID)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
	require.NoError(t, app.DB.Model(contact).Update("BSUID", "US.123456").Error)

	msg := &models.Message{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, WhatsAppAccount: account.Name,
		ContactID: contact.ID, WhatsAppMessageID: "wamid.react-target", Direction: models.DirectionIncoming,
		MessageType: models.MessageTypeText, Content: "Hello", Status: models.MessageStatusDelivered,
	}
	require.NoError(t, app.DB.Create(msg).Error)

	req := testutil.NewJSONRequest(t, map[string]any{"emoji": "\U0001F44D"})
	testutil.SetAuthContext(req, org.ID, user.ID)
	testutil.SetPathParam(req, "id", contact.ID.String())
	testutil.SetPathParam(req, "message_id", msg.ID.String())
	require.NoError(t, app.SendReaction(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))

	require.Len(t, mock.sentMessages, 1, "sent synchronously through the client")
	sent := mock.sentMessages[0]
	assert.Equal(t, "reaction", sent["type"])
	assert.Equal(t, "US.123456", sent["recipient"], "addressed by BSUID")
	reaction := sent["reaction"].(map[string]any)
	assert.Equal(t, "wamid.react-target", reaction["message_id"])
	assert.Equal(t, "\U0001F44D", reaction["emoji"])
}

// A reaction Meta rejects is reported to the agent and not recorded.
func TestSendReaction_AFailureIsReported(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	mock.returnError = true
	mock.errorMessage = "rejected"
	app := newMsgTestApp(t, mock)
	org := testutil.CreateTestOrganization(t, app.DB)
	role := testutil.CreateAdminRole(t, app.DB, org.ID)
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))
	account := createTestAccount(t, app, org.ID)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
	msg := &models.Message{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, WhatsAppAccount: account.Name,
		ContactID: contact.ID, WhatsAppMessageID: "wamid.react-fail", Direction: models.DirectionIncoming,
		MessageType: models.MessageTypeText, Content: "Hello", Status: models.MessageStatusDelivered,
	}
	require.NoError(t, app.DB.Create(msg).Error)

	req := testutil.NewJSONRequest(t, map[string]any{"emoji": "\U0001F44D"})
	testutil.SetAuthContext(req, org.ID, user.ID)
	testutil.SetPathParam(req, "id", contact.ID.String())
	testutil.SetPathParam(req, "message_id", msg.ID.String())
	require.NoError(t, app.SendReaction(req))
	assert.Equal(t, fasthttp.StatusBadGateway, testutil.GetResponseStatusCode(req))

	var stored models.Message
	require.NoError(t, app.DB.First(&stored, msg.ID).Error)
	assert.Nil(t, stored.Metadata["reactions"], "a reaction the customer never got is not recorded")
}

// SEC-14 leftover: the call-permission request goes through the messaging
// service, so it appears in the thread and emits message.sent.
func TestSendCallPermissionRequest_CreatesAMessageRow(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newMsgTestApp(t, mock)
	app.Config.Calling = config.CallingConfig{}
	app.CallManager = calling.NewManager(&app.Config.Calling, nil, app.DB, app.Redis, nil, nil, nil, app.Log)

	org := testutil.CreateTestOrganization(t, app.DB)
	enableCalling(t, app, org)
	role := testutil.CreateAdminRole(t, app.DB, org.ID)
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&role.ID))
	account := createTestAccount(t, app, org.ID)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
	openWindow(t, app.DB, contact)

	req := testutil.NewJSONRequest(t, map[string]any{
		"contact_id": contact.ID.String(), "whatsapp_account": account.Name,
	})
	testutil.SetAuthContext(req, org.ID, user.ID)
	require.NoError(t, app.SendCallPermissionRequest(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))

	require.Len(t, mock.sentMessages, 1)
	assert.Equal(t, "call_permission_request",
		mock.sentMessages[0]["interactive"].(map[string]any)["type"])

	var row models.Message
	require.NoError(t, app.DB.Where("contact_id = ?", contact.ID).First(&row).Error,
		"the request is in the thread")
	assert.Equal(t, models.MessageTypeInteractive, row.MessageType)
	assert.Equal(t, "call_permission_request", row.InteractiveData["type"])
	assert.Equal(t, models.MessageStatusSent, row.Status)
	assert.Equal(t, mock.nextMessageID, row.WhatsAppMessageID)
	messageSentEvent(t, app.DB, row.ID)

	var perm models.CallPermission
	require.NoError(t, app.DB.Where("contact_id = ?", contact.ID).First(&perm).Error)
	assert.Equal(t, mock.nextMessageID, perm.MessageID)
}
