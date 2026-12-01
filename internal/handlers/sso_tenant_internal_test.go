package handlers

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"golang.org/x/oauth2"
)

func tokenWithClaims(t *testing.T, claims map[string]any) *oauth2.Token {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	idToken := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
	return (&oauth2.Token{AccessToken: "x"}).WithExtra(map[string]any{"id_token": idToken})
}

func TestCheckMicrosoftTenant(t *testing.T) {
	const tenant = "72f988bf-86f1-41af-91ab-2d7cd011db47"

	assert.NoError(t, checkMicrosoftTenant(tokenWithClaims(t, map[string]any{"tid": tenant}), tenant))
	assert.NoError(t, checkMicrosoftTenant(tokenWithClaims(t, map[string]any{"tid": "72F988BF-86F1-41AF-91AB-2D7CD011DB47"}), tenant))
	assert.Error(t, checkMicrosoftTenant(tokenWithClaims(t, map[string]any{"tid": "9188040d-6c67-4c5b-b112-36a304b66dad"}), tenant),
		"another tenant's account is refused")
	assert.Error(t, checkMicrosoftTenant(tokenWithClaims(t, map[string]any{}), tenant), "no tid is refused")
	assert.Error(t, checkMicrosoftTenant(&oauth2.Token{AccessToken: "x"}, tenant), "no id_token is refused")
}

// With a tenant configured, the sign-in goes to that tenant's endpoint, not
// "common".
func TestBuildOAuthConfig_MicrosoftTenantEndpoint(t *testing.T) {
	a := &App{Config: &config.Config{App: config.AppConfig{Environment: "development"}}}
	req := &fastglue.Request{RequestCtx: &fasthttp.RequestCtx{}}
	req.RequestCtx.Request.SetHost("crm.example.com")

	cfg := a.buildOAuthConfig("microsoft", &models.SSOProvider{ClientID: "id", TenantID: "72f988bf-86f1-41af-91ab-2d7cd011db47"}, req)
	require.NotNil(t, cfg)
	assert.Contains(t, cfg.Endpoint.AuthURL, "login.microsoftonline.com/72f988bf-86f1-41af-91ab-2d7cd011db47/")
	assert.Contains(t, cfg.Endpoint.TokenURL, "login.microsoftonline.com/72f988bf-86f1-41af-91ab-2d7cd011db47/")

	cfg = a.buildOAuthConfig("microsoft", &models.SSOProvider{ClientID: "id"}, req)
	require.NotNil(t, cfg)
	assert.Contains(t, cfg.Endpoint.AuthURL, "/common/")
}
