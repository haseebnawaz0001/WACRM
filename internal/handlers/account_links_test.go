package handlers_test

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"golang.org/x/crypto/bcrypt"
)

// captureMailer records mail instead of sending it.
type captureMailer struct {
	mu   sync.Mutex
	sent []sentMail
}

type sentMail struct{ to, subject, body string }

func (m *captureMailer) Enabled() bool { return true }
func (m *captureMailer) Send(_ context.Context, to, subject, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, sentMail{to, subject, body})
	return nil
}

var linkToken = regexp.MustCompile(`token=([A-Za-z0-9_%\-]+)`)

func tokenFrom(t *testing.T, link string) string {
	t.Helper()
	m := linkToken.FindStringSubmatch(link)
	require.Len(t, m, 2, "no token in %q", link)
	tok, err := url.QueryUnescape(m[1])
	require.NoError(t, err)
	return tok
}

func createResetLink(t *testing.T, app *handlers.App, orgID, actorID, targetID uuid.UUID) (int, handlers.UserLinkResult) {
	t.Helper()
	req := testutil.NewJSONRequest(t, map[string]any{})
	testutil.SetAuthContext(req, orgID, actorID)
	testutil.SetPathParam(req, "id", targetID.String())
	require.NoError(t, app.CreatePasswordResetLink(req))
	var resp struct {
		Data handlers.UserLinkResult `json:"data"`
	}
	_ = json.Unmarshal(testutil.GetResponseBody(req), &resp)
	return testutil.GetResponseStatusCode(req), resp.Data
}

func resetPassword(t *testing.T, app *handlers.App, token, password string) int {
	t.Helper()
	req := testutil.NewJSONRequest(t, map[string]any{"token": token, "password": password})
	require.NoError(t, app.ResetPassword(req))
	return testutil.GetResponseStatusCode(req)
}

func passwordIs(t *testing.T, app *handlers.App, userID uuid.UUID, password string) bool {
	t.Helper()
	var u models.User
	require.NoError(t, app.DB.First(&u, "id = ?", userID).Error)
	return bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) == nil
}

// Without SMTP the admin is shown the link once; the link sets the password
// once, and every session the person had is revoked (SEC-10).
func TestPasswordResetLink_ShownToAdminWorksOnceAndRevokesSessions(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := createAdminUser(t, app, org.ID)
	target := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&testutil.CreateAgentRole(t, app.DB, org.ID).ID),
		testutil.WithPassword("old-password"))

	// A live refresh session for the target.
	ctx := context.Background()
	setKey := "refresh:user:" + target.ID.String()
	require.NoError(t, app.Redis.SAdd(ctx, setKey, "jti-1").Err())
	require.NoError(t, app.Redis.Set(ctx, "refresh:jti-1", target.ID.String(), time.Hour).Err())

	status, result := createResetLink(t, app, org.ID, admin.ID, target.ID)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.False(t, result.Emailed)
	require.NotEmpty(t, result.Link)
	assert.Contains(t, result.Link, "/reset-password?token=")
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), result.ExpiresAt, time.Minute)
	token := tokenFrom(t, result.Link)

	// Only the hash is stored.
	var row models.UserToken
	require.NoError(t, app.DB.Where("user_id = ?", target.ID).First(&row).Error)
	assert.NotEqual(t, token, row.TokenHash)
	assert.NotContains(t, row.TokenHash, token)

	assert.Equal(t, fasthttp.StatusBadRequest, resetPassword(t, app, token, "123"), "too short")
	assert.Equal(t, fasthttp.StatusOK, resetPassword(t, app, token, "brand-new-password"))
	assert.True(t, passwordIs(t, app, target.ID, "brand-new-password"))

	assert.Zero(t, app.Redis.Exists(ctx, setKey, "refresh:jti-1").Val(), "sessions are revoked")

	assert.Equal(t, fasthttp.StatusBadRequest, resetPassword(t, app, token, "another-password"), "single use")
	assert.True(t, passwordIs(t, app, target.ID, "brand-new-password"))
}

func TestPasswordResetLink_ExpiredOrReplacedLinksDoNotWork(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := createAdminUser(t, app, org.ID)
	target := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&testutil.CreateAgentRole(t, app.DB, org.ID).ID))

	_, first := createResetLink(t, app, org.ID, admin.ID, target.ID)
	_, second := createResetLink(t, app, org.ID, admin.ID, target.ID)
	assert.Equal(t, fasthttp.StatusBadRequest, resetPassword(t, app, tokenFrom(t, first.Link), "new-password-1"),
		"a newer link retires the older one")

	require.NoError(t, app.DB.Model(&models.UserToken{}).Where("user_id = ?", target.ID).
		Update("expires_at", time.Now().Add(-time.Minute)).Error)
	assert.Equal(t, fasthttp.StatusBadRequest, resetPassword(t, app, tokenFrom(t, second.Link), "new-password-2"),
		"an expired link is refused")

	assert.Equal(t, fasthttp.StatusBadRequest, resetPassword(t, app, "made-up", "new-password-3"))
}

// With SMTP the link is emailed to the person and never shown to the admin.
func TestPasswordResetLink_EmailedWhenSMTPIsConfigured(t *testing.T) {
	mailer := &captureMailer{}
	app := newTestApp(t)
	app.Mailer = mailer
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := createAdminUser(t, app, org.ID)
	target := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&testutil.CreateAgentRole(t, app.DB, org.ID).ID))

	status, result := createResetLink(t, app, org.ID, admin.ID, target.ID)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.True(t, result.Emailed)
	assert.Empty(t, result.Link, "the admin never sees an emailed link")
	require.Len(t, mailer.sent, 1)
	assert.Equal(t, target.Email, mailer.sent[0].to)

	assert.Equal(t, fasthttp.StatusOK, resetPassword(t, app, tokenFrom(t, mailer.sent[0].body), "emailed-new-password"))
	assert.True(t, passwordIs(t, app, target.ID, "emailed-new-password"))
}

// Admins cannot set someone's password directly, and cannot reset a super
// admin's or their own through the link.
func TestPasswordResetLink_Guards(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := createAdminUser(t, app, org.ID)
	root := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithSuperAdmin())
	target := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&testutil.CreateAgentRole(t, app.DB, org.ID).ID))

	status, _ := createResetLink(t, app, org.ID, admin.ID, root.ID)
	assert.Equal(t, fasthttp.StatusForbidden, status, "a super admin is reset only by a super admin")
	status, _ = createResetLink(t, app, org.ID, admin.ID, admin.ID)
	assert.Equal(t, fasthttp.StatusBadRequest, status, "your own password is changed on your profile")

	req := testutil.NewJSONRequest(t, map[string]any{"password": "set-directly"})
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "id", target.ID.String())
	require.NoError(t, app.UpdateUser(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))
	assert.False(t, passwordIs(t, app, target.ID, "set-directly"))
}

func updateEmail(t *testing.T, app *handlers.App, orgID, actorID, targetID uuid.UUID, email string) (int, handlers.UserResponse) {
	t.Helper()
	req := testutil.NewJSONRequest(t, map[string]any{"email": email})
	testutil.SetAuthContext(req, orgID, actorID)
	testutil.SetPathParam(req, "id", targetID.String())
	require.NoError(t, app.UpdateUser(req))
	var resp struct {
		Data handlers.UserResponse `json:"data"`
	}
	_ = json.Unmarshal(testutil.GetResponseBody(req), &resp)
	return testutil.GetResponseStatusCode(req), resp.Data
}

func confirmEmail(t *testing.T, app *handlers.App, token string) int {
	t.Helper()
	req := testutil.NewJSONRequest(t, map[string]any{"token": token})
	require.NoError(t, app.ConfirmEmailChange(req))
	return testutil.GetResponseStatusCode(req)
}

// Someone else's email changes only when the link sent to the new address is
// opened; without SMTP the admin is shown that link (SEC-10).
func TestEmailChange_WaitsForTheConfirmLink(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := createAdminUser(t, app, org.ID)
	target := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&testutil.CreateAgentRole(t, app.DB, org.ID).ID))
	oldEmail := target.Email
	newEmail := testutil.UniqueEmail("moved")

	status, resp := updateEmail(t, app, org.ID, admin.ID, target.ID, newEmail)
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, oldEmail, resp.Email, "the address has not changed yet")
	require.NotNil(t, resp.PendingEmail)
	assert.Equal(t, newEmail, resp.PendingEmail.Email)
	assert.False(t, resp.PendingEmail.Emailed)
	require.Contains(t, resp.PendingEmail.Link, "/confirm-email?token=")

	var u models.User
	require.NoError(t, app.DB.First(&u, "id = ?", target.ID).Error)
	assert.Equal(t, oldEmail, u.Email)

	token := tokenFrom(t, resp.PendingEmail.Link)
	assert.Equal(t, fasthttp.StatusOK, confirmEmail(t, app, token))
	require.NoError(t, app.DB.First(&u, "id = ?", target.ID).Error)
	assert.Equal(t, newEmail, u.Email)
	assert.Equal(t, fasthttp.StatusBadRequest, confirmEmail(t, app, token), "single use")
}

func TestEmailChange_LinkIsSentToTheNewAddress(t *testing.T) {
	mailer := &captureMailer{}
	app := newTestApp(t)
	app.Mailer = mailer
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := createAdminUser(t, app, org.ID)
	target := testutil.CreateTestUser(t, app.DB, org.ID, testutil.WithRoleID(&testutil.CreateAgentRole(t, app.DB, org.ID).ID))
	newEmail := testutil.UniqueEmail("new-address")

	status, resp := updateEmail(t, app, org.ID, admin.ID, target.ID, newEmail)
	require.Equal(t, fasthttp.StatusOK, status)
	require.NotNil(t, resp.PendingEmail)
	assert.True(t, resp.PendingEmail.Emailed)
	assert.Empty(t, resp.PendingEmail.Link)
	require.Len(t, mailer.sent, 1)
	assert.Equal(t, newEmail, mailer.sent[0].to, "the confirmation goes to the NEW address")

	// Someone else takes the address before the link is opened.
	other := testutil.CreateTestUser(t, app.DB, org.ID)
	require.NoError(t, app.DB.Model(other).Update("email", newEmail).Error)
	assert.Equal(t, fasthttp.StatusConflict, confirmEmail(t, app, tokenFrom(t, mailer.sent[0].body)))
}
