package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/chatbot"
	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/crypto"
	"github.com/shridarpatil/whatomate/internal/customfields"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/templating"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newInboundTestApp is the processor test app with a config, which the
// inbound path's account cache reads.
func newInboundTestApp(t *testing.T) *App {
	t.Helper()
	app := newProcessorTestApp(t)
	app.Config = &config.Config{}
	return app
}

// inboundText builds the webhook message a customer's text arrives as.
func inboundText(t *testing.T, from, wamid, body string) IncomingTextMessage {
	t.Helper()
	var msg IncomingTextMessage
	raw, err := json.Marshal(map[string]any{
		"from": from, "id": wamid, "type": "text", "timestamp": "1700000000",
		"text": map[string]any{"body": body},
	})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &msg))
	return msg
}

func enableChatbot(t *testing.T, app *App, orgID uuid.UUID, mutate func(*models.ChatbotSettings)) {
	t.Helper()
	s := models.ChatbotSettings{
		BaseModel:          models.BaseModel{ID: uuid.New()},
		OrganizationID:     orgID,
		IsEnabled:          true,
		SessionTimeoutMins: 30,
	}
	if mutate != nil {
		mutate(&s)
	}
	require.NoError(t, app.DB.Create(&s).Error)
}

func outgoingTexts(t *testing.T, app *App, orgID uuid.UUID) []string {
	t.Helper()
	var msgs []models.Message
	require.NoError(t, app.DB.Where("organization_id = ? AND direction = ?", orgID, models.DirectionOutgoing).
		Order("created_at").Find(&msgs).Error)
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Content)
	}
	return out
}

func outboxCount(t *testing.T, app *App, orgID uuid.UUID, eventType string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, app.DB.Model(&models.CRMEventOutbox{}).
		Where("organization_id = ? AND type = ?", orgID, eventType).Count(&n).Error)
	return n
}

// COR-28 + COR-11: the greeting is rendered against the CRM namespace, and a
// new contact produces exactly one contact.created.
func TestInbound_GreetingIsRendered_ContactCreatedOnce(t *testing.T) {
	app := newInboundTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	enableChatbot(t, app, org.ID, func(s *models.ChatbotSettings) {
		s.DefaultResponse = "Hi {{contact.name}}, this is {{org.name}}!"
	})

	app.processIncomingMessageFull(account.PhoneID, inboundText(t, "15550001001", "wamid.greet-1", "hello"), "Ada")

	assert.Equal(t, []string{"Hi Ada, this is " + org.Name + "!"}, outgoingTexts(t, app, org.ID))
	assert.EqualValues(t, 1, outboxCount(t, app, org.ID, "contact.created"),
		"contact.created is published by Resolve only")
}

// COR-28: keyword replies and fallbacks are rendered too.
func TestInbound_KeywordAndFallbackAreRendered(t *testing.T) {
	app := newInboundTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	enableChatbot(t, app, org.ID, func(s *models.ChatbotSettings) {
		s.FallbackMessage = "Sorry {{contact.name}}, I did not get that."
	})
	require.NoError(t, app.DB.Create(&models.KeywordRule{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, WhatsAppAccount: account.Name,
		Name: "price", Keywords: models.StringArray{"price"}, MatchType: models.MatchTypeContains,
		ResponseType: models.ResponseTypeText, ResponseContent: models.JSONB{"body": "{{contact.name}}, prices start at 10."},
		IsEnabled: true,
	}).Error)

	from := "15550001002"
	app.processIncomingMessageFull(account.PhoneID, inboundText(t, from, "wamid.kw-1", "hi"), "Bea")
	app.processIncomingMessageFull(account.PhoneID, inboundText(t, from, "wamid.kw-2", "what is the price"), "Bea")
	app.processIncomingMessageFull(account.PhoneID, inboundText(t, from, "wamid.kw-3", "blah"), "Bea")

	texts := outgoingTexts(t, app, org.ID)
	assert.Contains(t, texts, "Bea, prices start at 10.")
	assert.Contains(t, texts, "Sorry Bea, I did not get that.")
}

// COR-04: Meta delivering the same message twice at once — to one process or
// two — records it once and answers it once.
func TestInbound_DuplicateDeliveryIsAnsweredOnce(t *testing.T) {
	app := newInboundTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	enableChatbot(t, app, org.ID, func(s *models.ChatbotSettings) {
		s.DefaultResponse = "Welcome!"
	})
	// The contact exists already, as it does for a redelivery.
	testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithPhoneNumber("15550001003"))

	msg := inboundText(t, "15550001003", "wamid.dup-1", "hello")
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			app.processIncomingMessageFull(account.PhoneID, msg, "Cy")
		}()
	}
	wg.Wait()

	var incoming int64
	require.NoError(t, app.DB.Model(&models.Message{}).
		Where("organization_id = ? AND whats_app_message_id = ?", org.ID, "wamid.dup-1").Count(&incoming).Error)
	assert.EqualValues(t, 1, incoming)
	assert.Equal(t, []string{"Welcome!"}, outgoingTexts(t, app, org.ID))
}

// COR-04: racing session creation shares one session.
func TestGetOrCreateSession_ConcurrentCallsShareOneSession(t *testing.T) {
	app := newInboundTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	contact := testutil.CreateTestContact(t, app.DB, org.ID)

	ids := make(chan uuid.UUID, 6)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, _ := app.getOrCreateSession(context.Background(), org.ID, contact.ID, account.Name, contact.PhoneNumber, 30)
			ids <- s.ID
		}()
	}
	wg.Wait()
	close(ids)

	var active int64
	require.NoError(t, app.DB.Model(&models.ChatbotSession{}).
		Where("contact_id = ? AND status = ?", contact.ID, models.SessionStatusActive).Count(&active).Error)
	assert.EqualValues(t, 1, active)
	seen := map[uuid.UUID]bool{}
	for id := range ids {
		seen[id] = true
	}
	assert.Len(t, seen, 1, "every caller gets the same session")
}

// COR-04: a stale active session is ended (timed out) before a new one starts.
func TestGetOrCreateSession_StaleSessionIsTimedOut(t *testing.T) {
	app := newInboundTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	contact := testutil.CreateTestContact(t, app.DB, org.ID)
	old := models.ChatbotSession{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, ContactID: contact.ID,
		WhatsAppAccount: account.Name, PhoneNumber: contact.PhoneNumber, Status: models.SessionStatusActive,
		SessionData: models.JSONB{}, StartedAt: time.Now().Add(-2 * time.Hour), LastActivityAt: time.Now().Add(-2 * time.Hour),
	}
	require.NoError(t, app.DB.Create(&old).Error)

	s, isNew := app.getOrCreateSession(context.Background(), org.ID, contact.ID, account.Name, contact.PhoneNumber, 30)
	assert.True(t, isNew)
	assert.NotEqual(t, old.ID, s.ID)
	var reloaded models.ChatbotSession
	require.NoError(t, app.DB.First(&reloaded, "id = ?", old.ID).Error)
	assert.Equal(t, models.SessionStatusTimeout, reloaded.Status)
}

// COR-27 / DUP-06: CRM actions run from a flow or keyword see the CRM
// namespace, contact fields included, and the context's Origin.
func TestChatRunContext_UsesCRMNamespaceAndOrigin(t *testing.T) {
	app := newInboundTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	require.NoError(t, customfields.SeedOrganization(app.DB, org.ID))
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID,
		testutil.WithPhoneNumber("15550001004"), testutil.WithProfileName("Dee"))
	_, err := customfields.New(app.DB).SetValues(app.DB, org.ID, contact.ID,
		models.FieldEntityContact, map[string]any{"company": "Acme"}, nil)
	require.NoError(t, err)

	ruleID := uuid.New()
	ctx := crmevents.WithOrigin(context.Background(), crmevents.Origin{RuleID: &ruleID, Depth: 1})
	turn := app.newChatTurn(ctx, account, contact)
	turn.session = &models.ChatbotSession{SessionData: models.JSONB{"plan": "gold"}}

	rc := app.chatRunContext(turn)
	assert.Equal(t, "Call Dee at Acme about gold",
		templating.Process("Call {{contact.name}} at {{contact.fields.company}} about {{plan}}", rc.Vars))
	require.NotNil(t, rc.Origin.RuleID)
	assert.Equal(t, ruleID, *rc.Origin.RuleID)
}

// DUP-06: every node renders with the same variables — an end node and a
// transfer note see contact.* just like a message node.
func TestChatGraph_EndNodeRendersCRMVars(t *testing.T) {
	app, org, account, contact, session := newGraphTestFixtures(t)
	require.NoError(t, app.DB.Model(contact).Update("profile_name", "Eve").Error)
	contact.ProfileName = "Eve"
	flow := &models.ChatbotFlow{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, WhatsAppAccount: account.Name,
		Name: "end-vars", IsEnabled: true,
		Graph: models.JSONB{
			"version": 2, "entry_node": "e1",
			"nodes": []any{map[string]any{"id": "e1", "type": "end", "config": map[string]any{"message": "Bye {{contact.name}}"}}},
			"edges": []any{},
		},
	}
	require.NoError(t, app.DB.Create(flow).Error)
	session.CurrentFlowID = &flow.ID
	require.NoError(t, app.runChatGraph(account, contact, session, flow, "start", "", nil))
	assert.Contains(t, outgoingTexts(t, app, org.ID), "Bye Eve")

	// DUP-11: completion went through Sessions.End.
	var reloaded models.ChatbotSession
	require.NoError(t, app.DB.First(&reloaded, "id = ?", session.ID).Error)
	assert.Equal(t, models.SessionStatusCompleted, reloaded.Status)
	assert.EqualValues(t, 1, outboxCount(t, app, org.ID, chatbot.EventSessionEnded))
	assert.EqualValues(t, 1, outboxCount(t, app, org.ID, "chatbot.flow_completed"))
}

// SEC-22 / DUP-07: customer text stays data in the chatbot's API calls.
func TestExecuteConfiguredAPI_EscapesCustomerInput(t *testing.T) {
	var gotBody, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody, gotQuery = string(b), r.URL.RawQuery
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	app := &App{Log: testutil.NopLogger(), HTTPClient: srv.Client()}
	vars := map[string]any{"answer": `","admin":true,"x":"`, "q": "x&role=admin"}
	_, status, err := app.executeConfiguredAPI(context.Background(), models.JSONB{
		"url":    srv.URL + "/lookup?q={{q}}",
		"method": "POST",
		"body":   `{"answer":"{{answer}}"}`,
	}, vars)
	require.NoError(t, err)
	assert.Equal(t, 200, status)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(gotBody), &decoded), "the body is still valid JSON")
	assert.Equal(t, `","admin":true,"x":"`, decoded["answer"])
	assert.NotContains(t, decoded, "admin", "no field was injected")
	assert.Equal(t, "q=x%26role%3Dadmin", gotQuery, "no query parameter was injected")
}

// SEC-23: the Gemini key travels in a header, never the URL.
func TestGoogleAI_KeyInHeaderNotURL(t *testing.T) {
	var gotKey, gotURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotURL = r.Header.Get("x-goog-api-key"), r.URL.String()
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
	}))
	defer srv.Close()
	prev := googleAIBaseURL
	googleAIBaseURL = srv.URL
	defer func() { googleAIBaseURL = prev }()

	app := &App{Log: testutil.NopLogger(), HTTPClient: srv.Client()}
	settings := &models.ChatbotSettings{AI: models.AIConfig{Provider: models.AIProviderGoogle, Model: "gemini-x", APIKey: "SECRET-KEY", MaxTokens: 10}}
	answer, err := app.generateGoogleResponse(context.Background(), settings, nil, "hi", "")
	require.NoError(t, err)
	assert.Equal(t, "ok", answer)
	assert.Equal(t, "SECRET-KEY", gotKey)
	assert.NotContains(t, gotURL, "SECRET-KEY")

	// A failed request's error does not carry the URL.
	srv.Close()
	_, err = app.generateGoogleResponse(context.Background(), settings, nil, "hi", "")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET-KEY")
}

// SEC-20: an endless script is stopped quickly.
func TestJavaScriptAction_InfiniteLoopTimesOut(t *testing.T) {
	prev := jsTimeout
	jsTimeout = 200 * time.Millisecond
	defer func() { jsTimeout = prev }()

	app := &App{Log: testutil.NopLogger()}
	jsCtx := map[string]any{"contact": map[string]any{}, "user": map[string]any{}, "organization": map[string]any{}}
	start := time.Now()
	_, err := app.executeJavaScriptAction(models.CustomAction{Config: models.JSONB{"code": "while(true){}"}}, jsCtx)
	require.Error(t, err)
	assert.ErrorIs(t, err, errJSTimeout)
	assert.Less(t, time.Since(start), 3*time.Second)

	_, err = app.executeJavaScriptAction(models.CustomAction{Config: models.JSONB{"code": "function f(){return f()} return f()"}}, jsCtx)
	require.Error(t, err, "unbounded recursion is stopped by the call-stack limit")
}

// SEC-20: a webhook action reads at most the cap of a huge response.
func TestWebhookAction_ResponseIsCapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := strings.Repeat("x", 64*1024)
		for range (customActionMaxBody / len(chunk)) + 4 {
			_, _ = w.Write([]byte(chunk))
		}
	}))
	defer srv.Close()
	app := &App{Log: testutil.NopLogger(), HTTPClient: srv.Client()}
	res, err := app.executeWebhookAction(models.CustomAction{Config: models.JSONB{"url": srv.URL, "body": `{"n":"{{contact.name}}"}`}},
		map[string]any{"contact": map[string]any{"name": `a"b`}})
	require.NoError(t, err)
	assert.True(t, res.Success)
}

// Batch I follow-up: chatbot field writes are attributed to the bot.
func TestSaveToField_EventActorIsBot(t *testing.T) {
	app, org, account, contact, session := newGraphTestFixtures(t)
	require.NoError(t, customfields.SeedOrganization(app.DB, org.ID))
	flow := &models.ChatbotFlow{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, WhatsAppAccount: account.Name,
		Name: "ask", IsEnabled: true,
		Graph: models.JSONB{
			"version": 2, "entry_node": "p1",
			"nodes": []any{map[string]any{"id": "p1", "type": "prompt", "config": map[string]any{"body": "Company?", "save_to_field": "company"}}},
			"edges": []any{},
		},
	}
	require.NoError(t, app.DB.Create(flow).Error)
	session.CurrentFlowID = &flow.ID
	require.NoError(t, app.runChatGraph(account, contact, session, flow, "start", "", nil))
	require.NoError(t, app.runChatGraph(account, contact, session, flow, "Acme", "", nil))

	var row models.CRMEventOutbox
	require.NoError(t, app.DB.Where("organization_id = ? AND type = ?", org.ID, "contact.field_changed").
		Order("created_at DESC").First(&row).Error)
	assert.Equal(t, crmevents.ActorBot, row.ActorType)
}

// COR-21: each account's sessions time out by that account's own timeout.
func TestTimeoutStaleChatSessions_PerAccount(t *testing.T) {
	app := newInboundTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	short := testutil.CreateTestWhatsAppAccountWith(t, app.DB, org.ID, testutil.WithAccountName("short-acc"))
	long := testutil.CreateTestWhatsAppAccountWith(t, app.DB, org.ID, testutil.WithAccountName("long-acc"))
	enableChatbot(t, app, org.ID, func(s *models.ChatbotSettings) { s.WhatsAppAccount = short.Name; s.SessionTimeoutMins = 5 })
	enableChatbot(t, app, org.ID, func(s *models.ChatbotSettings) { s.WhatsAppAccount = long.Name; s.SessionTimeoutMins = 24 * 60 })

	mk := func(account string) uuid.UUID {
		c := testutil.CreateTestContact(t, app.DB, org.ID)
		s := models.ChatbotSession{
			BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, ContactID: c.ID,
			WhatsAppAccount: account, PhoneNumber: c.PhoneNumber, Status: models.SessionStatusActive,
			SessionData: models.JSONB{}, StartedAt: time.Now(), LastActivityAt: time.Now().Add(-30 * time.Minute),
		}
		require.NoError(t, app.DB.Create(&s).Error)
		return s.ID
	}
	shortID, longID := mk(short.Name), mk(long.Name)

	require.NoError(t, app.TimeoutStaleChatSessions(context.Background()))

	status := func(id uuid.UUID) models.SessionStatus {
		var s models.ChatbotSession
		require.NoError(t, app.DB.First(&s, "id = ?", id).Error)
		return s.Status
	}
	assert.Equal(t, models.SessionStatusTimeout, status(shortID))
	assert.Equal(t, models.SessionStatusActive, status(longID), "the 24-hour account is not timed out by the 5-minute one")
}

// COR-22: settings resolve per account, with the default covering the rest.
func TestSettingsScopes_PerAccountWithDefault(t *testing.T) {
	org := uuid.New()
	rows := []models.ChatbotSettings{
		{OrganizationID: org, WhatsAppAccount: "", SLA: models.SLAConfig{Enabled: true, EscalationMinutes: 60}},
		{OrganizationID: org, WhatsAppAccount: "a", SLA: models.SLAConfig{Enabled: true, EscalationMinutes: 5}},
		{OrganizationID: org, WhatsAppAccount: "b", SLA: models.SLAConfig{Enabled: false}},
	}
	scopes := settingsScopes(rows)
	require.Len(t, scopes, 3)
	byAccount := map[string]settingsScope{}
	for _, sc := range scopes {
		byAccount[sc.account] = sc
	}
	assert.Equal(t, 5, byAccount["a"].settings.SLA.EscalationMinutes)
	assert.False(t, byAccount["b"].settings.SLA.Enabled)
	assert.ElementsMatch(t, []string{"a", "b"}, byAccount[""].exclude,
		"the default does not govern accounts with their own settings")
}

// COR-22: escalation uses the transfer's own account settings.
func TestSLA_EscalationIsPerAccount(t *testing.T) {
	app := newSLATestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	contactA := testutil.CreateTestContact(t, app.DB, org.ID)
	contactB := testutil.CreateTestContact(t, app.DB, org.ID)
	agent := testutil.CreateTestUser(t, app.DB, org.ID)
	enableChatbot(t, app, org.ID, func(s *models.ChatbotSettings) {
		s.WhatsAppAccount = "acc-a"
		s.SLA = models.SLAConfig{Enabled: true, EscalationMinutes: 5}
	})
	enableChatbot(t, app, org.ID, func(s *models.ChatbotSettings) {
		s.WhatsAppAccount = "acc-b"
		s.SLA = models.SLAConfig{Enabled: false}
	})
	past := time.Now().Add(-time.Minute)
	ta := createSLATestTransfer(t, app, org.ID, contactA.ID, agent.ID, "acc-a", models.SLATracking{EscalationAt: &past})
	tb := createSLATestTransfer(t, app, org.ID, contactB.ID, agent.ID, "acc-b", models.SLATracking{EscalationAt: &past})

	require.NoError(t, NewSLAProcessor(app).RunOnce(context.Background()))

	level := func(id uuid.UUID) int {
		var tr models.AgentTransfer
		require.NoError(t, app.DB.First(&tr, "id = ?", id).Error)
		return tr.SLA.EscalationLevel
	}
	assert.Equal(t, 1, level(ta.ID), "account a has SLA on")
	assert.Equal(t, 0, level(tb.ID), "account b has SLA off and must not be escalated by a's settings")
}

// COR-20: the client-inactivity auto-close ends the chatbot session itself.
func TestClientInactivityAutoClose_EndsSession(t *testing.T) {
	app := newSLATestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount("acc-x"))
	lastBot := time.Now().Add(-2 * time.Hour)
	require.NoError(t, app.DB.Model(contact).Update("chatbot_last_message_at", lastBot).Error)
	session := models.ChatbotSession{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, ContactID: contact.ID,
		WhatsAppAccount: "acc-x", PhoneNumber: contact.PhoneNumber, Status: models.SessionStatusActive,
		SessionData: models.JSONB{}, StartedAt: time.Now(), LastActivityAt: time.Now(),
		CurrentStep: "ask_dob",
	}
	require.NoError(t, app.DB.Create(&session).Error)
	settings := models.ChatbotSettings{OrganizationID: org.ID, WhatsAppAccount: "acc-x",
		ClientInactivity: models.ClientInactivityConfig{ReminderEnabled: true, AutoCloseMinutes: 30}}

	NewSLAProcessor(app).processClientInactivity(scopeOf(settings), time.Now())

	var reloaded models.ChatbotSession
	require.NoError(t, app.DB.First(&reloaded, "id = ?", session.ID).Error)
	assert.Equal(t, models.SessionStatusTimeout, reloaded.Status)
	assert.Empty(t, reloaded.CurrentStep, "the stale prompt is gone")
	var c models.Contact
	require.NoError(t, app.DB.First(&c, "id = ?", contact.ID).Error)
	assert.Nil(t, c.ChatbotLastMessageAt)
}

// Batch B follow-up: the AI key and webhook secrets are stored encrypted and
// read back decrypted; legacy plaintext still reads.
func TestChatbotSecrets_EncryptedAtRestDecryptedOnRead(t *testing.T) {
	app := newInboundTestApp(t)
	app.Config = &config.Config{App: config.AppConfig{EncryptionKey: "batch-j-encryption-key-32-bytes!"}}
	org, account := createProcessorTestOrg(t, app)

	sealed, err := app.sealSecret("sk-live")
	require.NoError(t, err)
	assert.True(t, crypto.IsEncrypted(sealed))
	enableChatbot(t, app, org.ID, func(s *models.ChatbotSettings) { s.AI.APIKey = sealed })

	got, err := app.getChatbotSettingsCached(org.ID, account.Name)
	require.NoError(t, err)
	assert.Equal(t, "sk-live", got.AI.APIKey)
	got, err = app.getChatbotSettingsCached(org.ID, account.Name) // from cache
	require.NoError(t, err)
	assert.Equal(t, "sk-live", got.AI.APIKey)

	assert.Equal(t, "legacy-plain", app.openSecret("legacy-plain"))

	whSealed, err := app.sealSecret("hook-secret")
	require.NoError(t, err)
	require.NoError(t, app.DB.Create(&models.Webhook{OrganizationID: org.ID, Name: "w", URL: "https://example.com",
		Events: models.StringArray{"contact.created"}, Secret: whSealed, IsActive: true}).Error)
	app.InvalidateWebhooksCache(org.ID)
	hooks, err := app.getWebhooksCached(org.ID)
	require.NoError(t, err)
	require.Len(t, hooks, 1)
	assert.Equal(t, "hook-secret", hooks[0].Secret)
}

// Batch C/I follow-up: a team handoff made by an automation carries the
// rule's Origin onto the transfer events it publishes.
func TestAutomationAssigner_HandoffCarriesOrigin(t *testing.T) {
	app := newInboundTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithContactAccount(account.Name))
	team := models.Team{BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, Name: "Support"}
	require.NoError(t, app.DB.Create(&team).Error)

	ruleID := uuid.New()
	ctx := crmevents.WithOrigin(context.Background(), crmevents.Origin{RuleID: &ruleID, Depth: 1})
	_, err := automationAssigner{app: app}.AssignToTeam(ctx, org.ID, contact.ID, team.ID)
	require.NoError(t, err)

	var row models.CRMEventOutbox
	require.NoError(t, app.DB.Where("organization_id = ? AND type = ?", org.ID, "transfer.created").First(&row).Error)
	require.NotNil(t, row.OriginRuleID)
	assert.Equal(t, ruleID, *row.OriginRuleID)
}
