package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestEmailVerifiedClaim(t *testing.T) {
	for _, tc := range []struct {
		raw              map[string]any
		present, verfied bool
	}{
		{map[string]any{}, false, false},
		{map[string]any{"email_verified": true}, true, true},
		{map[string]any{"email_verified": false}, true, false},
		{map[string]any{"email_verified": "true"}, true, true},
		{map[string]any{"email_verified": "false"}, true, false},
		{map[string]any{"email_verified": 1}, true, false},
	} {
		p, v := emailVerifiedClaim(tc.raw, "email_verified")
		assert.Equal(t, tc.present, p, "%v", tc.raw)
		assert.Equal(t, tc.verfied, v, "%v", tc.raw)
	}
}

// SEC-02: Microsoft's userPrincipalName is not used as an email, and Google's
// verified_email=false is refused.
func TestFetchUserInfo_UntrustedEmails(t *testing.T) {
	var reply map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer srv.Close()

	for _, p := range []string{"microsoft", "google"} {
		orig := oauthProviders[p]
		patched := orig
		patched.UserInfoURL = srv.URL
		oauthProviders[p] = patched
		t.Cleanup(func() { oauthProviders[p] = orig })
	}

	a := &App{Log: testutil.NopLogger(), HTTPClient: srv.Client()}
	tok := &oauth2.Token{AccessToken: "t"}

	reply = map[string]any{"id": "1", "userPrincipalName": "ceo@victim.com", "displayName": "X"}
	_, err := a.fetchUserInfo("microsoft", &models.SSOProvider{}, tok)
	require.Error(t, err, "userPrincipalName must not be taken as the email")

	reply = map[string]any{"id": "1", "mail": "user@corp.com"}
	info, err := a.fetchUserInfo("microsoft", &models.SSOProvider{}, tok)
	require.NoError(t, err)
	assert.Equal(t, "user@corp.com", info.Email)

	reply = map[string]any{"id": "1", "email": "user@gmail.com", "verified_email": false}
	_, err = a.fetchUserInfo("google", &models.SSOProvider{}, tok)
	require.Error(t, err)

	reply = map[string]any{"id": "1", "email": "user@gmail.com", "verified_email": true}
	_, err = a.fetchUserInfo("google", &models.SSOProvider{}, tok)
	require.NoError(t, err)
}
