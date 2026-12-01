package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/middleware"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

// LoginRequest represents login credentials
type LoginRequest struct {
	Email    string `json:"email" validate:"required,email"`
	Password string `json:"password" validate:"required,min=12"`
}

// RegisterRequest represents registration data.
//
// Joining an organization needs an invite token (SEC-07). The old
// organization_id field is still accepted so an old client gets a clear
// "you need an invite" answer instead of a decode error, but on its own it
// no longer lets anyone in.
type RegisterRequest struct {
	Email          string    `json:"email" validate:"required,email"`
	Password       string    `json:"password" validate:"required,min=12"`
	FullName       string    `json:"full_name" validate:"required"`
	InviteToken    string    `json:"invite_token"`
	OrganizationID uuid.UUID `json:"organization_id"`
}

// CookieAuthResponse represents authentication response when tokens are in cookies.
// No tokens in the body — only the expiry hint and user object.
type CookieAuthResponse struct {
	ExpiresIn int         `json:"expires_in"`
	User      models.User `json:"user"`
}

// RefreshRequest represents token refresh request
type RefreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

const (
	msgNoOrganization = "Your account isn't part of any organization any more. Ask an admin to invite you again."
)

// loadRoleWithPermissions sets user.Role (with its permissions) from user.RoleID.
func (a *App) loadRoleWithPermissions(user *models.User) {
	user.Role = nil
	if user.RoleID == nil {
		return
	}
	var role models.CustomRole
	if err := a.DB.Where("id = ?", *user.RoleID).First(&role).Error; err != nil {
		return
	}
	if cachedPerms, err := a.GetRolePermissionsCached(*user.RoleID); err == nil {
		permissions := make([]models.Permission, 0, len(cachedPerms))
		for _, p := range cachedPerms {
			if parts := splitPermission(p); len(parts) == 2 {
				permissions = append(permissions, models.Permission{Resource: parts[0], Action: parts[1]})
			}
		}
		role.Permissions = permissions
	}
	user.Role = &role
}

// issueSession signs a fresh access and refresh token for user (in the org set
// on it), sets the cookies and writes the response.
func (a *App) issueSession(r *fastglue.Request, user *models.User) error {
	accessToken, err := a.generateAccessToken(user)
	if err != nil {
		a.Log.Error("Failed to generate access token", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to generate token", nil, "")
	}
	refreshToken, err := a.generateRefreshToken(user)
	if err != nil {
		a.Log.Error("Failed to generate refresh token", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to generate token", nil, "")
	}

	a.setAuthCookies(r, accessToken, refreshToken)

	return r.SendEnvelope(CookieAuthResponse{
		ExpiresIn: a.Config.JWT.AccessExpiryMins * 60,
		User:      *user,
	})
}

// Login authenticates a user and returns tokens
func (a *App) Login(r *fastglue.Request) error {
	var req LoginRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	var user models.User
	if err := a.DB.Where("email = ?", req.Email).First(&user).Error; err != nil {
		// Run dummy bcrypt to prevent timing-based account enumeration
		_ = bcrypt.CompareHashAndPassword([]byte("$2a$10$xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"), []byte(req.Password))
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Invalid credentials", nil, "")
	}

	// Check if user is active
	if !user.IsActive {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Account is disabled", nil, "")
	}

	// Verify password
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.Password)); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Invalid credentials", nil, "")
	}

	// Start in the home org if the user still belongs to it, otherwise in
	// another org they belong to (SEC-08).
	ok, err := a.resolveSessionOrg(&user, user.OrganizationID)
	if err != nil {
		a.Log.Error("Failed to resolve organization for login", "error", err, "user_id", user.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to sign in", nil, "")
	}
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, msgNoOrganization, nil, "")
	}
	a.loadRoleWithPermissions(&user)

	return a.issueSession(r, &user)
}

// Register creates an account, or adds an existing account to an
// organization, from an invite (SEC-07).
func (a *App) Register(r *fastglue.Request) error {
	var req RegisterRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	req.Email = strings.TrimSpace(req.Email)
	if req.Email == "" || req.Password == "" || strings.TrimSpace(req.FullName) == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Enter your name, email and a password.", nil, "")
	}
	if req.InviteToken == "" {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden,
			"You need an invite link to create an account. Ask your organization's admin to send you one.", nil, "")
	}

	invite, err := a.findUsableInvite(req.InviteToken)
	if err != nil {
		if errors.Is(err, errInviteUnusable) {
			return r.SendErrorEnvelope(fasthttp.StatusGone, msgInviteUnusable, nil, "")
		}
		a.Log.Error("Failed to look up invite", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create account", nil, "")
	}
	if invite.Email != "" && !strings.EqualFold(invite.Email, req.Email) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden,
			"This invite was sent to a different email address. Sign up with the address the invite went to, or ask your admin for a new invite.", nil, "")
	}
	orgID := invite.OrganizationID

	role, err := a.inviteRole(invite)
	if err != nil {
		a.Log.Error("Failed to find role for invite", "error", err, "invite_id", invite.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError,
			"This invite's role no longer exists. Ask your admin for a new invite.", nil, "")
	}

	// Check if email already exists
	var existingUser models.User
	if err := a.DB.Where("email = ?", req.Email).First(&existingUser).Error; err == nil {
		// User exists — verify password and add to this org
		if err := bcrypt.CompareHashAndPassword([]byte(existingUser.PasswordHash), []byte(req.Password)); err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusConflict, "An account with this email already exists. Enter that account's password to join, or sign in instead.", nil, "")
		}
		if !existingUser.IsActive {
			return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Account is disabled", nil, "")
		}

		// A removed member's soft-deleted row still holds the (user, org) pair
		// in the unique index, so it has to be revived rather than recreated.
		var membership models.UserOrganization
		found := a.DB.Unscoped().Where("user_id = ? AND organization_id = ?", existingUser.ID, orgID).First(&membership).Error == nil
		if found && !membership.DeletedAt.Valid {
			return r.SendErrorEnvelope(fasthttp.StatusConflict, "You are already a member of this organization. Sign in instead.", nil, "")
		}

		err := a.DB.Transaction(func(tx *gorm.DB) error {
			if err := consumeInvite(tx, invite.ID); err != nil {
				return err
			}
			if found {
				return tx.Unscoped().Model(&membership).Updates(map[string]any{"deleted_at": nil, "role_id": role.ID}).Error
			}
			return tx.Create(&models.UserOrganization{
				UserID:         existingUser.ID,
				OrganizationID: orgID,
				RoleID:         &role.ID,
			}).Error
		})
		if errors.Is(err, errInviteUnusable) {
			return r.SendErrorEnvelope(fasthttp.StatusGone, msgInviteUnusable, nil, "")
		}
		if err != nil {
			a.Log.Error("Failed to add existing user to organization", "error", err)
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to join organization", nil, "")
		}
		a.InvalidateUserPermissionsCache(existingUser.ID)

		a.Log.Info("Existing user joined organization from invite", "user_id", existingUser.ID, "org_id", orgID, "invite_id", invite.ID)

		existingUser.OrganizationID = orgID
		existingUser.RoleID = &role.ID
		a.loadRoleWithPermissions(&existingUser)
		return a.issueSession(r, &existingUser)
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		a.Log.Error("Failed to hash password", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create account", nil, "")
	}

	user := models.User{
		OrganizationID: orgID,
		Email:          req.Email,
		PasswordHash:   string(hashedPassword),
		FullName:       strings.TrimSpace(req.FullName),
		RoleID:         &role.ID,
		IsActive:       true,
	}

	err = a.DB.Transaction(func(tx *gorm.DB) error {
		if err := consumeInvite(tx, invite.ID); err != nil {
			return err
		}
		if err := tx.Create(&user).Error; err != nil {
			return err
		}
		return tx.Create(&models.UserOrganization{
			UserID:         user.ID,
			OrganizationID: orgID,
			RoleID:         &role.ID,
			IsDefault:      true,
		}).Error
	})
	if errors.Is(err, errInviteUnusable) {
		return r.SendErrorEnvelope(fasthttp.StatusGone, msgInviteUnusable, nil, "")
	}
	if err != nil {
		a.Log.Error("Failed to create account", "error", err, "org_id", orgID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create account", nil, "")
	}

	a.Log.Info("Registration completed", "user_id", user.ID, "org_id", orgID, "invite_id", invite.ID)

	a.loadRoleWithPermissions(&user)
	return a.issueSession(r, &user)
}

// RefreshToken refreshes access token using refresh token with rotation.
// The old refresh token is invalidated (single-use) and a new one is issued.
func (a *App) RefreshToken(r *fastglue.Request) error {
	// Read refresh token from cookie first, fall back to JSON body.
	refreshTokenStr := string(r.RequestCtx.Request.Header.Cookie(cookieRefreshName))
	if refreshTokenStr == "" {
		var req RefreshRequest
		_ = r.Decode(&req, "json")
		refreshTokenStr = req.RefreshToken
	}
	if refreshTokenStr == "" {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Missing refresh token", nil, "")
	}

	// Only a refresh token, with a JTI, can be exchanged. Access and WebSocket
	// tokens used to be accepted here too, which turned any stolen 15-minute
	// token into a permanent session (SEC-03). Tokens from before the typ
	// claim fail here, and the client sends the user to sign in again.
	claims, err := middleware.ParseToken(refreshTokenStr, a.Config.JWT.Secret, middleware.TokenTypeRefresh)
	if err != nil || claims.ID == "" {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Invalid refresh token", nil, "")
	}

	// Single use: the JTI must exist, and consuming it deletes it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	deleted, err := a.Redis.Del(ctx, refreshTokenKey(claims.ID)).Result()
	if err != nil || deleted == 0 {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Refresh token has been revoked", nil, "")
	}
	a.Redis.SRem(ctx, refreshUserSetKey(claims.UserID), claims.ID)

	var user models.User
	if err := a.DB.Where("id = ?", claims.UserID).First(&user).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "User not found", nil, "")
	}

	if !user.IsActive {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Account is disabled", nil, "")
	}

	// users.organization_id is only the home org, so carry forward the org this
	// session was switched into — otherwise the first refresh silently reverts a
	// switched session. Re-validate it: a member removed since the last refresh
	// drops back to an org they still belong to.
	ok, err := a.resolveSessionOrg(&user, claims.OrganizationID)
	if err != nil {
		a.Log.Error("Failed to resolve organization for refresh", "error", err, "user_id", user.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to refresh session", nil, "")
	}
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, msgNoOrganization, nil, "")
	}

	return a.issueSession(r, &user)
}

func (a *App) generateAccessToken(user *models.User) (string, error) {
	claims := middleware.JWTClaims{
		UserID:         user.ID,
		OrganizationID: user.OrganizationID,
		Email:          user.Email,
		RoleID:         user.RoleID,
		IsSuperAdmin:   user.IsSuperAdmin,
		TokenType:      middleware.TokenTypeAccess,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Duration(a.Config.JWT.AccessExpiryMins) * time.Minute)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    middleware.TokenIssuer,
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(a.Config.JWT.Secret))
}

func (a *App) generateRefreshToken(user *models.User) (string, error) {
	jti := uuid.New().String()
	expiry := time.Duration(a.Config.JWT.RefreshExpiryDays) * 24 * time.Hour

	claims := middleware.JWTClaims{
		UserID:         user.ID,
		OrganizationID: user.OrganizationID,
		Email:          user.Email,
		RoleID:         user.RoleID,
		IsSuperAdmin:   user.IsSuperAdmin,
		TokenType:      middleware.TokenTypeRefresh,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        jti,
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(expiry)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    middleware.TokenIssuer,
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(a.Config.JWT.Secret))
	if err != nil {
		return "", err
	}

	// Store the JTI so the token can be used once and revoked. A refresh token
	// whose JTI never reached Redis could never be used, so this is an error.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Redis.Set(ctx, refreshTokenKey(jti), user.ID.String(), expiry).Err(); err != nil {
		return "", fmt.Errorf("store refresh token: %w", err)
	}
	// Index it under the user so deactivation can revoke every session.
	setKey := refreshUserSetKey(user.ID)
	pipe := a.Redis.TxPipeline()
	pipe.SAdd(ctx, setKey, jti)
	pipe.Expire(ctx, setKey, expiry)
	if _, err := pipe.Exec(ctx); err != nil {
		a.Log.Error("Failed to index refresh token", "error", err, "user_id", user.ID)
	}

	return signed, nil
}

// refreshTokenKey returns the Redis key for a refresh token JTI.
func refreshTokenKey(jti string) string {
	return fmt.Sprintf("refresh:%s", jti)
}

// wsTokenKey returns the Redis key for a WebSocket token JTI.
func wsTokenKey(jti string) string {
	return fmt.Sprintf("wstoken:%s", jti)
}

// SwitchOrgRequest represents the request body for switching organization
type SwitchOrgRequest struct {
	OrganizationID uuid.UUID `json:"organization_id"`
}

// SwitchOrg generates new tokens for a different organization the user belongs to
func (a *App) SwitchOrg(r *fastglue.Request) error {
	userID, ok := r.RequestCtx.UserValue("user_id").(uuid.UUID)
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var req SwitchOrgRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	if req.OrganizationID == uuid.Nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "organization_id is required", nil, "")
	}

	// Verify the organization exists
	var org models.Organization
	if err := a.DB.Where("id = ?", req.OrganizationID).First(&org).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Organization not found", nil, "")
	}

	// Get the user
	var user models.User
	if err := a.DB.Where("id = ?", userID).First(&user).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
	}

	// A deactivated user must not be able to mint fresh tokens (SEC-04).
	if !user.IsActive {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Account is disabled", nil, "")
	}

	// Super admins can switch to any org; others need membership. The target
	// org's membership row is the only source of the role there; keeping the
	// home-org role would carry its permissions across tenants.
	roleID, member, err := a.membershipRole(a.DB, &user, req.OrganizationID)
	if err != nil {
		a.Log.Error("Failed to check membership", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to switch organization", nil, "")
	}
	if !member && !user.IsSuperAdmin {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You are not a member of this organization", nil, "")
	}
	if member || roleID != nil {
		user.RoleID = roleID
	}

	// Set the target org on the user for token generation
	user.OrganizationID = req.OrganizationID
	a.loadRoleWithPermissions(&user)

	return a.issueSession(r, &user)
}

// LogoutRequest represents logout request body
type LogoutRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// Logout invalidates the user's refresh token
func (a *App) Logout(r *fastglue.Request) error {
	// Read refresh token from cookie first, fall back to body.
	refreshTokenStr := string(r.RequestCtx.Request.Header.Cookie(cookieRefreshName))
	if refreshTokenStr == "" {
		var req LogoutRequest
		_ = r.Decode(&req, "json")
		refreshTokenStr = req.RefreshToken
	}

	if refreshTokenStr != "" {
		if claims, err := middleware.ParseToken(refreshTokenStr, a.Config.JWT.Secret, middleware.TokenTypeRefresh); err == nil && claims.ID != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			a.Redis.Del(ctx, refreshTokenKey(claims.ID))
			a.Redis.SRem(ctx, refreshUserSetKey(claims.UserID), claims.ID)
		}
	}

	a.clearAuthCookies(r)

	return r.SendEnvelope(map[string]string{"status": "logged_out"})
}

func generateSlug(name string) string {
	// Simple slug generation - in production, use a proper slugify library
	slug := ""
	for _, c := range name {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			slug += string(c)
		} else if c >= 'A' && c <= 'Z' {
			slug += string(c + 32)
		} else if c == ' ' || c == '-' {
			slug += "-"
		}
	}
	return slug + "-" + uuid.New().String()[:8]
}

// wsTokenTTL is how long a WebSocket ticket can wait before it is used.
const wsTokenTTL = 30 * time.Second

// GetWSToken returns a short-lived single-use JWT for WebSocket authentication.
// This is needed because httpOnly cookies cannot be read by JavaScript to pass
// as a query parameter to the WebSocket connection URL.
func (a *App) GetWSToken(r *fastglue.Request) error {
	userID, ok := r.RequestCtx.UserValue("user_id").(uuid.UUID)
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}
	// The hub registers the client under this org and BroadcastToOrg fans out by
	// it, so resolve the active org rather than trusting the JWT's default.
	orgID, err := a.getOrgID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	jti := uuid.New().String()
	claims := middleware.JWTClaims{
		UserID:         userID,
		OrganizationID: orgID,
		TokenType:      middleware.TokenTypeWS,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        jti,
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(wsTokenTTL)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    middleware.TokenIssuer,
			Subject:   "ws",
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(a.Config.JWT.Secret))
	if err != nil {
		a.Log.Error("Failed to generate WS token", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to generate token", nil, "")
	}

	// Single use: the WebSocket upgrade deletes this key when it accepts the
	// token, so a leaked ticket cannot open a second connection.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Redis.Set(ctx, wsTokenKey(jti), userID.String(), wsTokenTTL).Err(); err != nil {
		a.Log.Error("Failed to store WS token", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to generate token", nil, "")
	}

	return r.SendEnvelope(map[string]string{"token": signed})
}

// consumeWSToken validates a WebSocket ticket and uses it up.
func (a *App) consumeWSToken(tokenString string) (*middleware.JWTClaims, error) {
	claims, err := middleware.ParseToken(tokenString, a.Config.JWT.Secret, middleware.TokenTypeWS)
	if err != nil {
		return nil, err
	}
	if claims.ID == "" {
		return nil, jwt.ErrTokenInvalidClaims
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	deleted, err := a.Redis.Del(ctx, wsTokenKey(claims.ID)).Result()
	if err != nil {
		return nil, err
	}
	if deleted == 0 {
		return nil, jwt.ErrTokenInvalidClaims
	}
	return claims, nil
}
