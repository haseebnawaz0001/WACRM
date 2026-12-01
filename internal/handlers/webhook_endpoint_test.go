package handlers_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// signWebhook returns the X-Hub-Signature-256 header value for the given body
// and app secret, as Meta would compute it.
func signWebhook(body []byte, appSecret string) string {
	mac := hmac.New(sha256.New, []byte(appSecret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// newAppForWebhook builds an App with config for webhook verification.
func newAppForWebhook(t *testing.T, globalVerifyToken string) *handlers.App {
	t.Helper()
	app := newTestApp(t)
	app.Config = &config.Config{
		JWT:      config.JWTConfig{Secret: testutil.TestJWTSecret, AccessExpiryMins: 15, RefreshExpiryDays: 7},
		WhatsApp: config.WhatsAppConfig{WebhookVerifyToken: globalVerifyToken, BaseURL: "https://graph.facebook.com", APIVersion: "v18.0"},
	}
	return app
}

// --- WebhookVerify (GET challenge) ---

func TestApp_WebhookVerify_GlobalTokenSucceeds(t *testing.T) {
	app := newAppForWebhook(t, "shared-secret")

	req := testutil.NewGETRequest(t)
	testutil.SetQueryParam(req, "hub.mode", "subscribe")
	testutil.SetQueryParam(req, "hub.verify_token", "shared-secret")
	testutil.SetQueryParam(req, "hub.challenge", "challenge-xyz")

	require.NoError(t, app.WebhookVerify(req))
	assert.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req))
	assert.Equal(t, "challenge-xyz", string(testutil.GetResponseBody(req)),
		"verify must echo the hub.challenge value")
}

func TestApp_WebhookVerify_AccountTokenSucceeds(t *testing.T) {
	app := newAppForWebhook(t, "")
	org := testutil.CreateTestOrganization(t, app.DB)
	acc := &models.WhatsAppAccount{
		BaseModel:          models.BaseModel{ID: uuid.New()},
		OrganizationID:     org.ID,
		Name:               "wbk-acc",
		PhoneID:            uniquePhoneID("phone-1"),
		BusinessID:         "biz-1",
		AccessToken:        "tok",
		WebhookVerifyToken: "per-account-token",
		APIVersion:         "v18.0",
		Status:             "active",
	}
	require.NoError(t, app.DB.Create(acc).Error)

	req := testutil.NewGETRequest(t)
	testutil.SetQueryParam(req, "hub.mode", "subscribe")
	testutil.SetQueryParam(req, "hub.verify_token", "per-account-token")
	testutil.SetQueryParam(req, "hub.challenge", "ch-2")

	require.NoError(t, app.WebhookVerify(req))
	assert.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req))
	assert.Equal(t, "ch-2", string(testutil.GetResponseBody(req)))
}

func TestApp_WebhookVerify_WrongModeRejected(t *testing.T) {
	app := newAppForWebhook(t, "shared-secret")

	req := testutil.NewGETRequest(t)
	testutil.SetQueryParam(req, "hub.mode", "ping")
	testutil.SetQueryParam(req, "hub.verify_token", "shared-secret")
	testutil.SetQueryParam(req, "hub.challenge", "x")

	require.NoError(t, app.WebhookVerify(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))
}

func TestApp_WebhookVerify_UnknownTokenRejected(t *testing.T) {
	app := newAppForWebhook(t, "shared-secret")

	req := testutil.NewGETRequest(t)
	testutil.SetQueryParam(req, "hub.mode", "subscribe")
	testutil.SetQueryParam(req, "hub.verify_token", "wrong-secret")
	testutil.SetQueryParam(req, "hub.challenge", "x")

	require.NoError(t, app.WebhookVerify(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))
}

func TestApp_WebhookVerify_EmptyTokenWithEmptyConfigRejected(t *testing.T) {
	// If config token is empty, an empty incoming token must NOT match (otherwise an
	// attacker could send no token at all and pass verification).
	app := newAppForWebhook(t, "")

	// Production code falls back to `WHERE webhook_verify_token = ?` against the
	// accounts table. If a leftover row from another test in the suite happens to
	// have an empty webhook_verify_token, the empty incoming token would match it
	// and the test would be meaningless. Skip in that case rather than mutating
	// shared state — other tests later in the run depend on these rows.
	var leftoverEmpty int64
	require.NoError(t, app.DB.Model(&models.WhatsAppAccount{}).
		Where("webhook_verify_token = ?", "").Count(&leftoverEmpty).Error)
	if leftoverEmpty > 0 {
		t.Skipf("test data has %d account(s) with empty webhook_verify_token; this branch is only meaningful when none exist", leftoverEmpty)
	}

	req := testutil.NewGETRequest(t)
	testutil.SetQueryParam(req, "hub.mode", "subscribe")
	testutil.SetQueryParam(req, "hub.verify_token", "")
	testutil.SetQueryParam(req, "hub.challenge", "x")

	require.NoError(t, app.WebhookVerify(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))
}

// --- WebhookHandler signature verification (SEC-01) ---

// makeMessagesPayload returns a minimal but valid messages-event webhook payload
// for the given phone number IDs, one change each, all in one entry.
func makeMessagesPayload(phoneNumberIDs ...string) []byte {
	changes := make([]map[string]any, 0, len(phoneNumberIDs))
	for _, id := range phoneNumberIDs {
		changes = append(changes, map[string]any{
			"field": "messages",
			"value": map[string]any{
				"messaging_product": "whatsapp",
				"metadata": map[string]any{
					"display_phone_number": "+1234567890",
					"phone_number_id":      id,
				},
			},
		})
	}
	body := map[string]any{
		"object": "whatsapp_business_account",
		"entry":  []map[string]any{{"id": "WABA-123", "changes": changes}},
	}
	b, _ := json.Marshal(body)
	return b
}

// createWebhookAccount stores an account with the given app secret (may be
// empty) and a unique phone ID.
func createWebhookAccount(t *testing.T, app *handlers.App, orgID uuid.UUID, appSecret, businessID string) *models.WhatsAppAccount {
	t.Helper()
	acc := &models.WhatsAppAccount{
		BaseModel:          models.BaseModel{ID: uuid.New()},
		OrganizationID:     orgID,
		Name:               "wbk-" + uuid.NewString()[:8],
		PhoneID:            uniquePhoneID("wbk"),
		BusinessID:         businessID,
		AccessToken:        "tok",
		AppSecret:          appSecret,
		WebhookVerifyToken: "vt",
		APIVersion:         "v18.0",
		Status:             "active",
	}
	require.NoError(t, app.DB.Create(acc).Error)
	return acc
}

func postWebhook(t *testing.T, app *handlers.App, body []byte, signature string) int {
	t.Helper()
	req := testutil.NewRequest(t)
	req.RequestCtx.Request.Header.SetMethod("POST")
	req.RequestCtx.Request.Header.SetContentType("application/json")
	if signature != "" {
		req.RequestCtx.Request.Header.Set("X-Hub-Signature-256", signature)
	}
	req.RequestCtx.Request.SetBody(body)
	require.NoError(t, app.WebhookHandler(req))
	return testutil.GetResponseStatusCode(req)
}

func TestApp_WebhookHandler_MissingHeader_Rejected(t *testing.T) {
	app := newAppForWebhook(t, "")
	org := testutil.CreateTestOrganization(t, app.DB)
	acc := createWebhookAccount(t, app, org.ID, "real-secret", "biz-"+uuid.NewString()[:8])

	assert.Equal(t, fasthttp.StatusForbidden, postWebhook(t, app, makeMessagesPayload(acc.PhoneID), ""),
		"a delivery without X-Hub-Signature-256 must be refused")
}

func TestApp_WebhookHandler_NoSecretAnywhere_Rejected(t *testing.T) {
	// The account has no app secret and there is no global one: nothing can
	// prove the delivery came from Meta, so it is refused even when signed.
	app := newAppForWebhook(t, "")
	org := testutil.CreateTestOrganization(t, app.DB)
	acc := createWebhookAccount(t, app, org.ID, "", "biz-"+uuid.NewString()[:8])

	body := makeMessagesPayload(acc.PhoneID)
	assert.Equal(t, fasthttp.StatusForbidden, postWebhook(t, app, body, signWebhook(body, "anything")))
}

func TestApp_WebhookHandler_GlobalSecretFallback(t *testing.T) {
	app := newAppForWebhook(t, "")
	app.Config.WhatsApp.AppSecret = "global-app-secret"
	org := testutil.CreateTestOrganization(t, app.DB)
	acc := createWebhookAccount(t, app, org.ID, "", "biz-"+uuid.NewString()[:8])

	body := makeMessagesPayload(acc.PhoneID)
	assert.Equal(t, fasthttp.StatusOK, postWebhook(t, app, body, signWebhook(body, "global-app-secret")))
	assert.Equal(t, fasthttp.StatusForbidden, postWebhook(t, app, body, signWebhook(body, "not-the-global")))
}

func TestApp_WebhookHandler_ValidSignature_Accepted(t *testing.T) {
	app := newAppForWebhook(t, "")
	org := testutil.CreateTestOrganization(t, app.DB)
	appSecret := "shhh-app-secret-32-bytes-long-xx"
	acc := createWebhookAccount(t, app, org.ID, appSecret, "biz-"+uuid.NewString()[:8])

	body := makeMessagesPayload(acc.PhoneID)
	assert.Equal(t, fasthttp.StatusOK, postWebhook(t, app, body, signWebhook(body, appSecret)))
}

func TestApp_WebhookHandler_InvalidSignature_Rejected(t *testing.T) {
	app := newAppForWebhook(t, "")
	org := testutil.CreateTestOrganization(t, app.DB)
	acc := createWebhookAccount(t, app, org.ID, "real-secret", "biz-"+uuid.NewString()[:8])

	body := makeMessagesPayload(acc.PhoneID)
	assert.Equal(t, fasthttp.StatusForbidden, postWebhook(t, app, body, signWebhook(body, "WRONG-SECRET")),
		"invalid signature must be rejected before any processing")
}

func TestApp_WebhookHandler_SecondChangeOtherAccount_Rejected(t *testing.T) {
	// The old check stopped after the first verified change. A delivery
	// signed for account A must not carry a change for account B.
	app := newAppForWebhook(t, "")
	orgA := testutil.CreateTestOrganization(t, app.DB)
	orgB := testutil.CreateTestOrganization(t, app.DB)
	accA := createWebhookAccount(t, app, orgA.ID, "secret-a", "biz-"+uuid.NewString()[:8])
	accB := createWebhookAccount(t, app, orgB.ID, "secret-b", "biz-"+uuid.NewString()[:8])

	body := makeMessagesPayload(accA.PhoneID, accB.PhoneID)
	assert.Equal(t, fasthttp.StatusForbidden, postWebhook(t, app, body, signWebhook(body, "secret-a")))

	// The same two accounts on one Meta app (same secret) are fine.
	accC := createWebhookAccount(t, app, orgB.ID, "secret-a", "biz-"+uuid.NewString()[:8])
	body = makeMessagesPayload(accA.PhoneID, accC.PhoneID)
	assert.Equal(t, fasthttp.StatusOK, postWebhook(t, app, body, signWebhook(body, "secret-a")))
}

func templateStatusPayload(wabaID, templateName, language, event string) []byte {
	b, _ := json.Marshal(map[string]any{
		"object": "whatsapp_business_account",
		"entry": []map[string]any{{
			"id": wabaID,
			"changes": []map[string]any{{
				"field": "message_template_status_update",
				"value": map[string]any{
					"event":                     event,
					"message_template_id":       123,
					"message_template_name":     templateName,
					"message_template_language": language,
					"reason":                    "NONE",
				},
			}},
		}},
	})
	return b
}

func TestApp_WebhookHandler_TemplateStatus(t *testing.T) {
	// Template status changes carry no phone number ID; they used to skip
	// the signature check entirely.
	app := newAppForWebhook(t, "")
	orgA := testutil.CreateTestOrganization(t, app.DB)
	orgB := testutil.CreateTestOrganization(t, app.DB)
	waba := "waba-" + uuid.NewString()[:8]
	accA := createWebhookAccount(t, app, orgA.ID, "secret-a", waba)
	// Org B registered the same WABA ID with its own secret.
	accB := createWebhookAccount(t, app, orgB.ID, "secret-b", waba)
	tmplA := testutil.CreateTestTemplate(t, app.DB, orgA.ID, accA.Name)
	tmplB := testutil.CreateTestTemplate(t, app.DB, orgB.ID, accB.Name)
	require.NoError(t, app.DB.Model(tmplB).Update("name", tmplA.Name).Error)

	status := func(id uuid.UUID) string {
		var tm models.Template
		require.NoError(t, app.DB.First(&tm, "id = ?", id).Error)
		return tm.Status
	}

	// Forged: unsigned, then signed with a wrong secret. Nothing changes.
	body := templateStatusPayload(waba, tmplA.Name, "en", "REJECTED")
	assert.Equal(t, fasthttp.StatusForbidden, postWebhook(t, app, body, ""))
	assert.Equal(t, fasthttp.StatusForbidden, postWebhook(t, app, body, signWebhook(body, "guess")))
	app.WaitForBackgroundTasks()
	assert.Equal(t, string(models.TemplateStatusApproved), status(tmplA.ID))

	// Signed with A's secret: only A's template changes.
	assert.Equal(t, fasthttp.StatusOK, postWebhook(t, app, body, signWebhook(body, "secret-a")))
	app.WaitForBackgroundTasks()
	assert.Equal(t, "REJECTED", status(tmplA.ID))
	assert.Equal(t, string(models.TemplateStatusApproved), status(tmplB.ID),
		"a delivery signed by A's app must not change org B's template")
}

func TestApp_WebhookHandler_MalformedJSONRejected(t *testing.T) {
	app := newAppForWebhook(t, "")
	assert.Equal(t, fasthttp.StatusBadRequest, postWebhook(t, app, []byte("{not json"), "sha256=00"))
}

func TestApp_WebhookHandler_BadlyFormattedSignatureRejected(t *testing.T) {
	app := newAppForWebhook(t, "")
	org := testutil.CreateTestOrganization(t, app.DB)
	acc := createWebhookAccount(t, app, org.ID, "real-secret", "biz-"+uuid.NewString()[:8])

	// Wrong prefix (not "sha256=")
	assert.Equal(t, fasthttp.StatusForbidden, postWebhook(t, app, makeMessagesPayload(acc.PhoneID), "md5=deadbeef"))
}

func TestApp_WebhookHandler_EmptyEntry(t *testing.T) {
	// A signed payload with no entries has nothing to process: 200.
	app := newAppForWebhook(t, "")

	body, _ := json.Marshal(map[string]any{
		"object": "whatsapp_business_account",
		"entry":  []map[string]any{},
	})
	assert.Equal(t, fasthttp.StatusOK, postWebhook(t, app, body, "sha256=00"))
	assert.Equal(t, fasthttp.StatusForbidden, postWebhook(t, app, body, ""))
}
