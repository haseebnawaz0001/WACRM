package handlers_test

// Tests for the identity-and-access fixes from the 2026-12-01 code review
// (batch A): SEC-03, 04, 07, 08, 09, 10, 12, 13, 29, 30.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/middleware"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// storedRefreshToken returns a refresh token whose JTI is live in Redis, as a
// real one issued at sign-in would be.
func storedRefreshToken(t *testing.T, app *handlers.App, user *models.User) string {
	t.Helper()
	jti := uuid.NewString()
	require.NoError(t, app.Redis.Set(context.Background(), "refresh:"+jti, user.ID.String(), time.Hour).Err())
	return generateRefreshTokenWithJTI(t, testutil.TestJWTSecret, user, jti, time.Hour)
}

// seedInvite stores a single-use invite to orgID and returns its token.
func seedInvite(t *testing.T, app *handlers.App, orgID uuid.UUID) string {
	t.Helper()
	token := uuid.NewString() + uuid.NewString()
	sum := sha256.Sum256([]byte(token))
	require.NoError(t, app.DB.Create(&models.OrganizationInvite{
		OrganizationID: orgID,
		TokenHash:      hex.EncodeToString(sum[:]),
		ExpiresAt:      time.Now().Add(time.Hour),
		MaxUses:        1,
	}).Error)
	return token
}

func loginCookies(t *testing.T, app *handlers.App, email, password string) (access, refresh string) {
	t.Helper()
	req := testutil.NewJSONRequest(t, map[string]string{"email": email, "password": password})
	require.NoError(t, app.Login(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
	return testutil.GetResponseCookie(req, "whm_access"), testutil.GetResponseCookie(req, "whm_refresh")
}

func refreshWith(t *testing.T, app *handlers.App, token string) *fastglue.Request {
	t.Helper()
	req := testutil.NewJSONRequest(t, map[string]string{"refresh_token": token})
	require.NoError(t, app.RefreshToken(req))
	return req
}

func adminRoleFor(t *testing.T, app *handlers.App, orgID uuid.UUID) *models.CustomRole {
	t.Helper()
	return testutil.CreateTestRoleExact(t, app.DB, orgID, "admin", true, false, testutil.GetOrCreateTestPermissions(t, app.DB))
}

// --- SEC-03: token types ---

func TestSEC03_RefreshRejectsAccessAndWSTokens(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	email := testutil.UniqueEmail("sec03")
	user := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithEmail(email), testutil.WithPassword("validpassword123"))

	access, refresh := loginCookies(t, app, email, "validpassword123")
	require.NotEmpty(t, access)

	// An access token is not a refresh token.
	testutil.AssertErrorResponse(t, refreshWith(t, app, access), fasthttp.StatusUnauthorized, "Invalid refresh token")

	// Nor is a WebSocket ticket.
	wsReq := testutil.NewRequest(t)
	testutil.SetAuthContext(wsReq, org.ID, user.ID)
	require.NoError(t, app.GetWSToken(wsReq))
	var ws struct {
		Data struct{ Token string } `json:"data"`
	}
	require.NoError(t, json.Unmarshal(testutil.GetResponseBody(wsReq), &ws))
	testutil.AssertErrorResponse(t, refreshWith(t, app, ws.Data.Token), fasthttp.StatusUnauthorized, "Invalid refresh token")

	// A refresh token is not a bearer credential.
	authReq := testutil.NewRequest(t)
	authReq.RequestCtx.Request.Header.Set("Authorization", "Bearer "+refresh)
	assert.Nil(t, middleware.Auth(testutil.TestJWTSecret)(authReq))

	// The real refresh token works, once.
	assert.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(refreshWith(t, app, refresh)))
	testutil.AssertErrorResponse(t, refreshWith(t, app, refresh), fasthttp.StatusUnauthorized, "Refresh token has been revoked")
}

func TestSEC03_RefreshTokenWithoutLiveJTIIsRefused(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	user := testutil.CreateTestUser(t, app.DB, org.ID)
	token := testutil.GenerateTestRefreshToken(t, user, testutil.TestJWTSecret, time.Hour)
	testutil.AssertErrorResponse(t, refreshWith(t, app, token), fasthttp.StatusUnauthorized, "Refresh token has been revoked")
}

// --- SEC-04 / SEC-13: deactivation and super-admin revocation apply at once ---

func TestSEC04_DeactivationEndsSessions(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&adminRoleFor(t, app, org.ID).ID))
	agentRole := testutil.CreateAgentRole(t, app.DB, org.ID)
	email := testutil.UniqueEmail("sec04")
	target := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithEmail(email), testutil.WithPassword("validpassword123"), testutil.WithRoleID(&agentRole.ID))

	_, refresh := loginCookies(t, app, email, "validpassword123")
	st, err := app.CheckSession(target.ID, org.ID)
	require.NoError(t, err)
	require.True(t, st.Allowed)

	req := testutil.NewJSONRequest(t, map[string]any{"is_active": false})
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "id", target.ID.String())
	require.NoError(t, app.UpdateUser(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))

	st, err = app.CheckSession(target.ID, org.ID)
	require.NoError(t, err)
	assert.False(t, st.Allowed, "the access token must stop working on the next request")
	testutil.AssertErrorResponse(t, refreshWith(t, app, refresh), fasthttp.StatusUnauthorized, "Refresh token has been revoked")

	// SwitchOrg must not mint tokens for a deactivated user.
	sw := testutil.NewJSONRequest(t, map[string]any{"organization_id": org.ID})
	testutil.SetAuthContext(sw, org.ID, target.ID)
	require.NoError(t, app.SwitchOrg(sw))
	assert.Equal(t, fasthttp.StatusUnauthorized, testutil.GetResponseStatusCode(sw))
}

func TestSEC13_SuperAdminRevocationIsImmediate(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	root := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithSuperAdmin())
	other := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithSuperAdmin())

	require.True(t, app.IsSuperAdmin(other.ID)) // warm the cache
	st, err := app.CheckSession(other.ID, org.ID)
	require.NoError(t, err)
	require.True(t, st.IsSuperAdmin)

	req := testutil.NewJSONRequest(t, map[string]any{"is_super_admin": false})
	testutil.SetAuthContext(req, org.ID, root.ID)
	testutil.SetPathParam(req, "id", other.ID.String())
	require.NoError(t, app.UpdateUser(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))

	assert.False(t, app.IsSuperAdmin(other.ID))
	st, err = app.CheckSession(other.ID, org.ID)
	require.NoError(t, err)
	assert.False(t, st.IsSuperAdmin)
}

// --- SEC-07: invites ---

func createInvite(t *testing.T, app *handlers.App, orgID, actorID uuid.UUID, body map[string]any) (string, uuid.UUID) {
	t.Helper()
	req := testutil.NewJSONRequest(t, body)
	testutil.SetAuthContext(req, orgID, actorID)
	require.NoError(t, app.CreateInvite(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
	var resp struct {
		Data struct {
			Token  string                  `json:"token"`
			Invite handlers.InviteResponse `json:"invite"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(testutil.GetResponseBody(req), &resp))
	require.NotEmpty(t, resp.Data.Token)
	return resp.Data.Token, resp.Data.Invite.ID
}

func register(t *testing.T, app *handlers.App, body map[string]any) *fastglue.Request {
	t.Helper()
	req := testutil.NewJSONRequest(t, body)
	require.NoError(t, app.Register(req))
	return req
}

func TestSEC07_RegisterNeedsInvite(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	testutil.CreateTestRoleExact(t, app.DB, org.ID, "agent", true, true, nil)

	// The old "join by org ID" request no longer works.
	req := register(t, app, map[string]any{
		"email": testutil.UniqueEmail("noinvite"), "password": "validpassword123",
		"full_name": "No Invite", "organization_id": org.ID,
	})
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))

	req = register(t, app, map[string]any{
		"email": testutil.UniqueEmail("badinvite"), "password": "validpassword123",
		"full_name": "Bad Invite", "invite_token": "not-a-real-token",
	})
	assert.Equal(t, fasthttp.StatusGone, testutil.GetResponseStatusCode(req))
}

func TestSEC07_InviteLifecycle(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&adminRoleFor(t, app, org.ID).ID))
	agentRole := testutil.CreateAgentRole(t, app.DB, org.ID)

	// Single-use invite with a role: the first sign-up gets that role.
	token, _ := createInvite(t, app, org.ID, admin.ID, map[string]any{"role_id": agentRole.ID})

	preview := testutil.NewRequest(t)
	testutil.SetPathParam(preview, "token", token)
	require.NoError(t, app.GetInvitePreview(preview))
	assert.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(preview))
	assert.Contains(t, string(testutil.GetResponseBody(preview)), org.Name)

	email := testutil.UniqueEmail("invited")
	req := register(t, app, map[string]any{"email": email, "password": "validpassword123", "full_name": "Invited", "invite_token": token})
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))

	var newUser models.User
	require.NoError(t, app.DB.Where("email = ?", email).First(&newUser).Error)
	var membership models.UserOrganization
	require.NoError(t, app.DB.Where("user_id = ? AND organization_id = ?", newUser.ID, org.ID).First(&membership).Error)
	require.NotNil(t, membership.RoleID)
	assert.Equal(t, agentRole.ID, *membership.RoleID)

	// Used up.
	req = register(t, app, map[string]any{"email": testutil.UniqueEmail("second"), "password": "validpassword123", "full_name": "Second", "invite_token": token})
	assert.Equal(t, fasthttp.StatusGone, testutil.GetResponseStatusCode(req))

	// Bound to an email.
	token, _ = createInvite(t, app, org.ID, admin.ID, map[string]any{"email": "only-this@example.com"})
	req = register(t, app, map[string]any{"email": testutil.UniqueEmail("other"), "password": "validpassword123", "full_name": "Other", "invite_token": token})
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))

	// Revoked.
	token, inviteID := createInvite(t, app, org.ID, admin.ID, map[string]any{"max_uses": 5})
	rev := testutil.NewRequest(t)
	testutil.SetAuthContext(rev, org.ID, admin.ID)
	testutil.SetPathParam(rev, "id", inviteID.String())
	require.NoError(t, app.RevokeInvite(rev))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(rev))
	req = register(t, app, map[string]any{"email": testutil.UniqueEmail("late"), "password": "validpassword123", "full_name": "Late", "invite_token": token})
	assert.Equal(t, fasthttp.StatusGone, testutil.GetResponseStatusCode(req))

	// The list shows status but never a token.
	list := testutil.NewRequest(t)
	testutil.SetAuthContext(list, org.ID, admin.ID)
	require.NoError(t, app.ListInvites(list))
	body := string(testutil.GetResponseBody(list))
	assert.Contains(t, body, `"status":"revoked"`)
	assert.Contains(t, body, `"status":"used"`)
	assert.NotContains(t, body, token)
}

func TestSEC07_InviteCannotGrantMoreThanInviterHolds(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	managerRole := testutil.CreateTestRoleWithKeys(t, app.DB, org.ID, "manager", []string{"users:read", "users:write"})
	manager := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&managerRole.ID))
	admin := adminRoleFor(t, app, org.ID)

	req := testutil.NewJSONRequest(t, map[string]any{"role_id": admin.ID})
	testutil.SetAuthContext(req, org.ID, manager.ID)
	require.NoError(t, app.CreateInvite(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))
}

func TestSEC07_ListOrganizationsShowsOnlyMemberships(t *testing.T) {
	app := newTestApp(t)
	home := testutil.CreateTestOrganization(t, app.DB)
	other := testutil.CreateTestOrganization(t, app.DB)
	role := testutil.CreateTestRoleWithKeys(t, app.DB, home.ID, "manager", []string{"organizations:read"})
	user := testutil.CreateTestUser(t, app.DB, home.ID, testutil.WithRoleID(&role.ID))

	req := testutil.NewRequest(t)
	testutil.SetAuthContext(req, home.ID, user.ID)
	require.NoError(t, app.ListOrganizations(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
	body := string(testutil.GetResponseBody(req))
	assert.Contains(t, body, home.ID.String())
	assert.NotContains(t, body, other.ID.String())
}

// --- SEC-08: removing a member removes their access ---

func TestSEC08_RemovedHomeOrgMemberLosesAccess(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	adminRole := adminRoleFor(t, app, org.ID)
	admin := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&adminRole.ID))
	agentRole := testutil.CreateAgentRole(t, app.DB, org.ID)
	target := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&agentRole.ID))

	key := models.APIKey{OrganizationID: org.ID, UserID: target.ID, Name: "k", KeyPrefix: "abcd", KeyHash: "x", IsActive: true}
	require.NoError(t, app.DB.Create(&key).Error)

	require.True(t, app.HasPermission(target.ID, "chat", "read", org.ID))

	req := testutil.NewRequest(t)
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "member_id", target.ID.String())
	require.NoError(t, app.RemoveOrganizationMember(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))

	// users.role_id still points at the agent role; it must not come back.
	assert.False(t, app.HasPermission(target.ID, "chat", "read", org.ID))
	st, err := app.CheckSession(target.ID, org.ID)
	require.NoError(t, err)
	assert.False(t, st.Allowed)

	require.NoError(t, app.DB.First(&key, key.ID).Error)
	assert.False(t, key.IsActive, "their API keys in the org are revoked")
}

func TestSEC12_LastAdminCannotBeRemoved(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	adminRole := adminRoleFor(t, app, org.ID)
	root := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithSuperAdmin())
	onlyAdmin := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&adminRole.ID))

	req := testutil.NewRequest(t)
	testutil.SetAuthContext(req, org.ID, root.ID)
	testutil.SetPathParam(req, "member_id", onlyAdmin.ID.String())
	require.NoError(t, app.RemoveOrganizationMember(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))
}

// --- SEC-09: API keys stay in their org ---

func TestSEC09_APIKeyIgnoresOrgHeader(t *testing.T) {
	app := newTestApp(t)
	orgA := testutil.CreateTestOrganization(t, app.DB)
	orgB := testutil.CreateTestOrganization(t, app.DB)
	user := testutil.CreateTestUser(t, app.DB, orgA.ID)
	require.NoError(t, app.DB.Create(&models.UserOrganization{UserID: user.ID, OrganizationID: orgB.ID}).Error)

	call := func(method string) string {
		req := testutil.NewRequest(t)
		testutil.SetAuthContext(req, orgA.ID, user.ID)
		req.RequestCtx.SetUserValue(middleware.ContextKeyAuthMethod, method)
		req.RequestCtx.Request.Header.Set("X-Organization-ID", orgB.ID.String())
		require.NoError(t, app.GetCurrentOrganization(req))
		return string(testutil.GetResponseBody(req))
	}
	assert.Contains(t, call(middleware.AuthMethodAPIKey), orgA.ID.String(), "a key acts only in its own org")
	assert.Contains(t, call(middleware.AuthMethodJWT), orgB.ID.String(), "a signed-in member can still switch")
}

// --- SEC-10: account takeover through UpdateUser ---

func TestSEC10_OrgAdminCannotEditSuperAdmin(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&adminRoleFor(t, app, org.ID).ID))
	root := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithSuperAdmin())

	req := testutil.NewJSONRequest(t, map[string]any{"password": "attacker-chosen-pass", "email": testutil.UniqueEmail("takeover")})
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "id", root.ID.String())
	require.NoError(t, app.UpdateUser(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))
}

func TestSEC10_CannotResetPasswordOfMemberOfAnotherOrg(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	other := testutil.CreateTestOrganization(t, app.DB)
	admin := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&adminRoleFor(t, app, org.ID).ID))
	agentRole := testutil.CreateAgentRole(t, app.DB, org.ID)
	target := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&agentRole.ID))
	otherAdmin := adminRoleFor(t, app, other.ID)
	require.NoError(t, app.DB.Create(&models.UserOrganization{UserID: target.ID, OrganizationID: other.ID, RoleID: &otherAdmin.ID}).Error)

	// Setting the password directly is refused for everyone now (batch N);
	// the reset link is refused for someone who belongs to another org.
	req := testutil.NewJSONRequest(t, map[string]any{"password": "attacker-chosen-pass"})
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "id", target.ID.String())
	require.NoError(t, app.UpdateUser(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))

	req = testutil.NewJSONRequest(t, map[string]any{})
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "id", target.ID.String())
	require.NoError(t, app.CreatePasswordResetLink(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))
}

// --- SEC-12: self-escalation ---

func TestSEC12_CannotPromoteSelf(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	adminRole := adminRoleFor(t, app, org.ID)
	managerRole := testutil.CreateTestRoleWithKeys(t, app.DB, org.ID, "manager",
		[]string{"users:read", "users:write", "roles:read", "roles:write", "organizations:assign"})
	manager := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&managerRole.ID), testutil.WithPassword("validpassword123"))

	// users:write on yourself.
	req := testutil.NewJSONRequest(t, map[string]any{"role_id": adminRole.ID})
	testutil.SetAuthContext(req, org.ID, manager.ID)
	testutil.SetPathParam(req, "id", manager.ID.String())
	require.NoError(t, app.UpdateUser(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))

	// organizations:assign on yourself.
	req = testutil.NewJSONRequest(t, map[string]any{"role_id": adminRole.ID})
	testutil.SetAuthContext(req, org.ID, manager.ID)
	testutil.SetPathParam(req, "member_id", manager.ID.String())
	require.NoError(t, app.UpdateOrganizationMemberRole(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))

	// roles:write on your own role.
	req = testutil.NewJSONRequest(t, map[string]any{"permissions": []string{"users:read", "settings.general:write"}})
	testutil.SetAuthContext(req, org.ID, manager.ID)
	testutil.SetPathParam(req, "id", managerRole.ID.String())
	require.NoError(t, app.UpdateRole(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))

	// A new role with permissions you lack.
	req = testutil.NewJSONRequest(t, map[string]any{"name": "sneaky", "permissions": []string{"users:read", "api_keys:write"}})
	testutil.SetAuthContext(req, org.ID, manager.ID)
	require.NoError(t, app.CreateRole(req))
	assert.Equal(t, fasthttp.StatusForbidden, testutil.GetResponseStatusCode(req))

	// Your own password without the current one.
	req = testutil.NewJSONRequest(t, map[string]any{"password": "brand-new-password"})
	testutil.SetAuthContext(req, org.ID, manager.ID)
	testutil.SetPathParam(req, "id", manager.ID.String())
	require.NoError(t, app.UpdateUser(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))

	// Your own email needs the current password.
	req = testutil.NewJSONRequest(t, map[string]any{"email": testutil.UniqueEmail("moved")})
	testutil.SetAuthContext(req, org.ID, manager.ID)
	testutil.SetPathParam(req, "id", manager.ID.String())
	require.NoError(t, app.UpdateUser(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))

	req = testutil.NewJSONRequest(t, map[string]any{"email": testutil.UniqueEmail("moved"), "current_password": "validpassword123"})
	testutil.SetAuthContext(req, org.ID, manager.ID)
	testutil.SetPathParam(req, "id", manager.ID.String())
	require.NoError(t, app.UpdateUser(req))
	assert.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req), string(testutil.GetResponseBody(req)))
}

func TestSEC12_LastAdminCannotBeDemoted(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	adminRole := adminRoleFor(t, app, org.ID)
	agentRole := testutil.CreateAgentRole(t, app.DB, org.ID)
	root := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithSuperAdmin())
	onlyAdmin := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&adminRole.ID))

	req := testutil.NewJSONRequest(t, map[string]any{"role_id": agentRole.ID})
	testutil.SetAuthContext(req, org.ID, root.ID)
	testutil.SetPathParam(req, "member_id", onlyAdmin.ID.String())
	require.NoError(t, app.UpdateOrganizationMemberRole(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))

	req = testutil.NewJSONRequest(t, map[string]any{"role_id": agentRole.ID})
	testutil.SetAuthContext(req, org.ID, root.ID)
	testutil.SetPathParam(req, "id", onlyAdmin.ID.String())
	require.NoError(t, app.UpdateUser(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))
}

// --- SEC-29: a role held through a membership cannot be deleted ---

func TestSEC29_DeleteRoleCountsMemberships(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	other := testutil.CreateTestOrganization(t, app.DB)
	admin := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&adminRoleFor(t, app, org.ID).ID))
	role := testutil.CreateTestRoleWithKeys(t, app.DB, org.ID, "support", []string{"chat:read"})
	// A user from another org holds this role only through a membership row.
	member := testutil.CreateTestUser(t, app.DB, other.ID)
	require.NoError(t, app.DB.Create(&models.UserOrganization{UserID: member.ID, OrganizationID: org.ID, RoleID: &role.ID}).Error)

	req := testutil.NewRequest(t)
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "id", role.ID.String())
	require.NoError(t, app.DeleteRole(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))
}

// --- SEC-30: deleting a user checks every org they admin ---

func TestSEC30_DeleteUserKeepsAnAdminInEveryOrg(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	other := testutil.CreateTestOrganization(t, app.DB)
	root := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithSuperAdmin())
	agentRole := testutil.CreateAgentRole(t, app.DB, org.ID)
	target := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&agentRole.ID))
	otherAdmin := adminRoleFor(t, app, other.ID)
	require.NoError(t, app.DB.Create(&models.UserOrganization{UserID: target.ID, OrganizationID: other.ID, RoleID: &otherAdmin.ID}).Error)

	req := testutil.NewRequest(t)
	testutil.SetAuthContext(req, org.ID, root.ID)
	testutil.SetPathParam(req, "id", target.ID.String())
	require.NoError(t, app.DeleteUser(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))

	var count int64
	app.DB.Model(&models.User{}).Where("id = ?", target.ID).Count(&count)
	assert.Equal(t, int64(1), count, "the user is still there")
}
