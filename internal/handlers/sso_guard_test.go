package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// runSSOCallback plants a state for org and runs the callback with the state
// cookie set (or not), returning the redirect location.
func runSSOCallback(t *testing.T, app *handlers.App, orgID, nonce string, withCookie bool) (*fastglue.Request, string) {
	t.Helper()
	state := handlers.SSOState{OrgID: orgID, Provider: "custom", Nonce: nonce, ExpiresAt: time.Now().Add(5 * time.Minute)}
	stored, _ := json.Marshal(state)
	require.NoError(t, app.Redis.Set(context.Background(), "sso:state:"+nonce, stored, 5*time.Minute).Err())

	req := testutil.NewGETRequest(t)
	testutil.SetPathParam(req, "provider", "custom")
	testutil.SetQueryParam(req, "code", "c")
	testutil.SetQueryParam(req, "state", nonce)
	if withCookie {
		req.RequestCtx.Request.Header.SetCookie("whm_sso_state", nonce)
	}
	require.NoError(t, app.CallbackSSO(req))
	return req, string(req.RequestCtx.Response.Header.Peek("Location"))
}

func accessCookie(req *fastglue.Request) string { return testutil.GetResponseCookie(req, "whm_access") }

// SEC-02: org A's identity provider cannot sign in a user of org B, even when
// it returns that user's email.
func TestSSO_CallbackRefusesUserOfAnotherOrg(t *testing.T) {
	app := newSSOApp(t)
	fake := newFakeOAuth(t)
	orgA := testutil.CreateTestOrganization(t, app.DB)
	orgB := testutil.CreateTestOrganization(t, app.DB)
	createCustomSSOProvider(t, app, orgA.ID, fake)
	victim := testutil.CreateTestUser(t, app.DB, orgB.ID, testutil.WithEmail(testutil.UniqueEmail("victim")))
	fake.UserEmail = victim.Email

	res, loc := runSSOCallback(t, app, orgA.ID.String(), "cross-org-"+victim.ID.String()[:8], true)
	assert.Contains(t, loc, "not+a+member")
	assert.Empty(t, accessCookie(res))
}

// SEC-02: a super admin never signs in through an org's SSO.
func TestSSO_CallbackRefusesSuperAdmin(t *testing.T) {
	app := newSSOApp(t)
	fake := newFakeOAuth(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	createCustomSSOProvider(t, app, org.ID, fake)
	admin := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithEmail(testutil.UniqueEmail("root")), testutil.WithSuperAdmin())
	fake.UserEmail = admin.Email

	res, loc := runSSOCallback(t, app, org.ID.String(), "super-"+admin.ID.String()[:8], true)
	assert.Contains(t, loc, "sign+in+with+its+password")
	assert.Empty(t, accessCookie(res))
}

// SEC-02: a provider that says the email is not verified is refused.
func TestSSO_CallbackRefusesUnverifiedEmail(t *testing.T) {
	app := newSSOApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithEmail(testutil.UniqueEmail("unverified")))

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"t","token_type":"Bearer"}`))
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": "x", "email": user.Email, "email_verified": false})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	require.NoError(t, app.DB.Create(&models.SSOProvider{
		OrganizationID: org.ID, Provider: "custom", ClientID: "c", ClientSecret: "s", IsEnabled: true,
		AuthURL: srv.URL + "/auth", TokenURL: srv.URL + "/token", UserInfoURL: srv.URL + "/userinfo",
	}).Error)

	res, loc := runSSOCallback(t, app, org.ID.String(), "unverified-"+user.ID.String()[:8], true)
	assert.Contains(t, loc, "sso_error=")
	assert.Empty(t, accessCookie(res))
}

// SEC-02: a member of the org signs in, and the session is for that org.
func TestSSO_CallbackSignsInMember(t *testing.T) {
	app := newSSOApp(t)
	fake := newFakeOAuth(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	createCustomSSOProvider(t, app, org.ID, fake)
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithEmail(testutil.UniqueEmail("member")))
	fake.UserEmail = user.Email

	res, loc := runSSOCallback(t, app, org.ID.String(), "member-"+user.ID.String()[:8], true)
	assert.Contains(t, loc, "/auth/sso/callback")
	assert.NotEmpty(t, accessCookie(res))
}

// SEC-25: a callback without this browser's state cookie is refused, even
// with a valid state (login CSRF).
func TestSSO_CallbackRequiresStateCookie(t *testing.T) {
	app := newSSOApp(t)
	fake := newFakeOAuth(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	createCustomSSOProvider(t, app, org.ID, fake)
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithEmail(testutil.UniqueEmail("csrf")))
	fake.UserEmail = user.Email

	res, loc := runSSOCallback(t, app, org.ID.String(), "csrf-"+user.ID.String()[:8], false)
	assert.Contains(t, loc, "Invalid+or+expired+state")
	assert.Empty(t, accessCookie(res))
	assert.Empty(t, fake.LastTokenCode, "the code must not even be exchanged")
}

// SEC-02: with several orgs using the same provider type, InitSSO needs the
// org, and uses that org's config.
func TestSSO_InitPicksConfigByOrg(t *testing.T) {
	app := newSSOApp(t)
	fake := newFakeOAuth(t)
	orgA := testutil.CreateTestOrganization(t, app.DB)
	orgB := testutil.CreateTestOrganization(t, app.DB)
	createCustomSSOProvider(t, app, orgA.ID, fake)
	createCustomSSOProvider(t, app, orgB.ID, fake)

	// No org: ambiguous, refused.
	req := testutil.NewGETRequest(t)
	req.RequestCtx.Request.SetRequestURI("http://example.test/api/auth/sso/custom/init")
	testutil.SetPathParam(req, "provider", "custom")
	require.NoError(t, app.InitSSO(req))
	assert.Equal(t, fasthttp.StatusNotFound, testutil.GetResponseStatusCode(req))

	for _, org := range []*models.Organization{orgA, orgB} {
		req := testutil.NewGETRequest(t)
		req.RequestCtx.Request.SetRequestURI("http://example.test/api/auth/sso/custom/init?org=" + org.Slug)
		req.RequestCtx.Request.SetHost("example.test")
		testutil.SetPathParam(req, "provider", "custom")
		require.NoError(t, app.InitSSO(req))
		require.Equal(t, fasthttp.StatusTemporaryRedirect, testutil.GetResponseStatusCode(req))
		nonce := testutil.GetResponseCookie(req, "whm_sso_state")
		got, err := app.Redis.Get(context.Background(), "sso:state:"+nonce).Bytes()
		require.NoError(t, err)
		var st handlers.SSOState
		require.NoError(t, json.Unmarshal(got, &st))
		assert.Equal(t, org.ID.String(), st.OrgID)
	}
}

// SEC-25: custom provider URLs the server calls must be public.
func TestSSO_UpdateRejectsInternalCustomURLs(t *testing.T) {
	app := newSSOApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	user := createAdminUser(t, app, org.ID)

	req := testutil.NewJSONRequest(t, map[string]any{
		"client_id": "c", "client_secret": "s", "is_enabled": true,
		"auth_url": "https://idp.example.com/auth", "token_url": "http://169.254.169.254/token",
		"user_info_url": "https://idp.example.com/me",
	})
	testutil.SetAuthContext(req, org.ID, user.ID)
	testutil.SetPathParam(req, "provider", "custom")
	require.NoError(t, app.UpdateSSOProvider(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))
}
