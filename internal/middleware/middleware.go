package middleware

import (
	"context"
	"runtime/debug"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"github.com/zerodha/logf"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

// Context keys
const (
	ContextKeyUserID         = "user_id"
	ContextKeyOrganizationID = "organization_id"
	ContextKeyEmail          = "email"
	ContextKeyRoleID         = "role_id"
	ContextKeyIsSuperAdmin   = "is_super_admin"
	ContextKeyUser           = "user"
	ContextKeyOrganization   = "organization"
	// ContextKeyAuthMethod records how the request authenticated: AuthMethodJWT
	// (browser session or bearer token) or AuthMethodAPIKey.
	ContextKeyAuthMethod = "auth_method"
)

// Values stored under ContextKeyAuthMethod.
const (
	AuthMethodJWT    = "jwt"
	AuthMethodAPIKey = "api_key"
)

// Token types carried in the "typ" claim. Each kind of token is accepted only
// where it belongs: a refresh token is not a bearer credential, an access token
// cannot be exchanged for a new session, and a WebSocket ticket is good for one
// upgrade and nothing else (SEC-03).
const (
	TokenTypeAccess  = "access"
	TokenTypeRefresh = "refresh"
	TokenTypeWS      = "ws"
)

// TokenIssuer is the "iss" claim on every token this server signs.
const TokenIssuer = "whatomate"

// JWTClaims represents JWT claims
type JWTClaims struct {
	UserID         uuid.UUID  `json:"user_id"`
	OrganizationID uuid.UUID  `json:"organization_id"`
	Email          string     `json:"email"`
	RoleID         *uuid.UUID `json:"role_id,omitempty"`
	IsSuperAdmin   bool       `json:"is_super_admin"`
	// TokenType is one of TokenTypeAccess, TokenTypeRefresh or TokenTypeWS.
	// Tokens signed before the claim existed have it empty and are rejected
	// everywhere, so those sessions get a 401 and sign in again.
	TokenType string `json:"typ"`
	jwt.RegisteredClaims
}

// ParseToken verifies a token's signature, expiry, issuer and type, and
// returns its claims. Any failure returns an error; callers answer 401.
func ParseToken(tokenString, secret, wantType string) (*JWTClaims, error) {
	claims := &JWTClaims{}
	token, err := jwt.ParseWithClaims(tokenString, claims, func(token *jwt.Token) (any, error) {
		return []byte(secret), nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithIssuer(TokenIssuer))
	if err != nil {
		return nil, err
	}
	if !token.Valid {
		return nil, jwt.ErrTokenInvalidClaims
	}
	if claims.TokenType != wantType {
		return nil, jwt.ErrTokenInvalidClaims
	}
	if claims.UserID == uuid.Nil {
		return nil, jwt.ErrTokenInvalidClaims
	}
	return claims, nil
}

// RequestLogger logs incoming requests
func RequestLogger(log logf.Logger) fastglue.FastMiddleware {
	return func(r *fastglue.Request) *fastglue.Request {
		start := time.Now()

		// Store start time for later use
		r.RequestCtx.SetUserValue("request_start", start)

		return r
	}
}

// ParseAllowedOrigins parses a comma-separated list of allowed origins into a set.
func ParseAllowedOrigins(allowedOrigins string) map[string]bool {
	origins := make(map[string]bool)
	for _, o := range strings.Split(allowedOrigins, ",") {
		o = strings.TrimSpace(o)
		if o != "" {
			origins[o] = true
		}
	}
	return origins
}

// IsOriginAllowed checks if origin is in the allowed set.
// If no origins are configured, all origins are allowed (development mode).
func IsOriginAllowed(origin string, allowedOrigins map[string]bool) bool {
	if len(allowedOrigins) == 0 {
		return true // No whitelist configured = allow all (development)
	}
	return allowedOrigins[origin]
}

// CORS handles Cross-Origin Resource Sharing with origin validation.
func CORS(allowedOrigins map[string]bool) fastglue.FastMiddleware {
	return func(r *fastglue.Request) *fastglue.Request {
		origin := string(r.RequestCtx.Request.Header.Peek("Origin"))

		if origin != "" && IsOriginAllowed(origin, allowedOrigins) {
			r.RequestCtx.Response.Header.Set("Access-Control-Allow-Origin", origin)
			r.RequestCtx.Response.Header.Set("Access-Control-Allow-Credentials", "true")
		} else if len(allowedOrigins) == 0 {
			// Development: no whitelist configured, allow the request origin
			if origin != "" {
				r.RequestCtx.Response.Header.Set("Access-Control-Allow-Origin", origin)
			}
		}
		// If origin is not allowed, no Access-Control-Allow-Origin header is set,
		// which causes the browser to block the request.

		r.RequestCtx.Response.Header.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS, PATCH")
		r.RequestCtx.Response.Header.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key, X-Organization-ID, X-CSRF-Token")
		r.RequestCtx.Response.Header.Set("Access-Control-Max-Age", "86400")

		return r
	}
}

// SecurityHeaders adds standard security headers to every response.
func SecurityHeaders() fastglue.FastMiddleware {
	return func(r *fastglue.Request) *fastglue.Request {
		h := &r.RequestCtx.Response.Header
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(self), geolocation=()")
		h.Set("X-XSS-Protection", "0") // Disabled per OWASP recommendation (use CSP instead)
		return r
	}
}

// RecoverPanics wraps the server's top-level handler so a panic in any route,
// middleware or hook becomes a logged 500 for that one request instead of
// taking the process (and every tenant on it) down. fasthttp does not recover
// panics itself, and a fastglue Before hook cannot: its deferred recover runs
// when the hook returns, before the handler has even been called (SEC-06).
func RecoverPanics(log logf.Logger, next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Error("Panic recovered",
					"error", rec,
					"method", string(ctx.Method()),
					"path", string(ctx.Path()),
					"stack", string(debug.Stack()))
				ctx.Response.Reset()
				ctx.SetStatusCode(fasthttp.StatusInternalServerError)
				ctx.SetContentType("application/json")
				ctx.SetBodyString(`{"status":"error","message":"Something went wrong on our side. Please try again."}`)
			}
		}()
		next(ctx)
	}
}

// Auth validates JWT tokens (legacy - use AuthWithDB for API key support)
func Auth(secret string) fastglue.FastMiddleware {
	return AuthWithOptions(AuthOptions{Secret: secret})
}

// AuthWithDB validates both JWT tokens and API keys
func AuthWithDB(secret string, db *gorm.DB) fastglue.FastMiddleware {
	return AuthWithOptions(AuthOptions{Secret: secret, DB: db})
}

// SessionStatus is what the server currently knows about a signed-in user in
// one organization, as opposed to what their token said when it was issued.
type SessionStatus struct {
	// Allowed is false when the user is deactivated, deleted, or no longer a
	// member of the organization the request is for.
	Allowed bool
	// IsSuperAdmin is the current flag. It replaces the token's claim, so a
	// revoked super admin loses the role on the next request (SEC-13).
	IsSuperAdmin bool
}

// SessionChecker reports a user's current status in an organization. It runs
// on every authenticated request, so implementations should cache.
type SessionChecker func(userID, orgID uuid.UUID) (SessionStatus, error)

// AuthOptions configures AuthWithOptions.
type AuthOptions struct {
	Secret string
	// DB enables API key authentication. Nil means JWT only.
	DB *gorm.DB
	// Session, when set, re-checks every request against the user's current
	// status, so deactivation and removal take effect at once rather than
	// when the access token expires (SEC-04, SEC-08).
	Session SessionChecker
}

// AuthWithOptions validates JWT access tokens and API keys.
func AuthWithOptions(opts AuthOptions) fastglue.FastMiddleware {
	return func(r *fastglue.Request) *fastglue.Request {
		authHeader := string(r.RequestCtx.Request.Header.Peek("Authorization"))
		apiKey := string(r.RequestCtx.Request.Header.Peek("X-API-Key"))

		// Try API key authentication first
		if apiKey != "" && opts.DB != nil {
			if !validateAPIKey(r, apiKey, opts.DB) {
				// API key was provided but invalid
				_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Invalid API key", nil, "")
				return nil
			}
			return checkSession(r, opts.Session)
		}

		// Fall back to JWT authentication (Bearer header or cookie)
		var tokenString string

		if authHeader != "" {
			// Extract token from "Bearer <token>"
			parts := strings.Split(authHeader, " ")
			if len(parts) != 2 || parts[0] != "Bearer" {
				_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Invalid authorization header format", nil, "")
				return nil
			}
			tokenString = parts[1]
		} else {
			// Fall back to whm_access cookie
			tokenString = string(r.RequestCtx.Request.Header.Cookie("whm_access"))
		}

		if tokenString == "" {
			_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Missing authorization", nil, "")
			return nil
		}

		// Only access tokens are bearer credentials. Refresh and WebSocket
		// tokens, and tokens signed before token types existed, are refused.
		claims, err := ParseToken(tokenString, opts.Secret, TokenTypeAccess)
		if err != nil {
			_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Invalid or expired token", nil, "")
			return nil
		}

		// Store claims in context
		r.RequestCtx.SetUserValue(ContextKeyUserID, claims.UserID)
		r.RequestCtx.SetUserValue(ContextKeyOrganizationID, claims.OrganizationID)
		r.RequestCtx.SetUserValue(ContextKeyEmail, claims.Email)
		if claims.RoleID != nil {
			r.RequestCtx.SetUserValue(ContextKeyRoleID, *claims.RoleID)
		}
		r.RequestCtx.SetUserValue(ContextKeyIsSuperAdmin, claims.IsSuperAdmin)
		r.RequestCtx.SetUserValue(ContextKeyAuthMethod, AuthMethodJWT)

		return checkSession(r, opts.Session)
	}
}

// checkSession applies the SessionChecker to an authenticated request.
func checkSession(r *fastglue.Request, check SessionChecker) *fastglue.Request {
	if check == nil {
		return r
	}
	userID, _ := r.RequestCtx.UserValue(ContextKeyUserID).(uuid.UUID)
	orgID, _ := r.RequestCtx.UserValue(ContextKeyOrganizationID).(uuid.UUID)
	status, err := check(userID, orgID)
	if err != nil {
		_ = r.SendErrorEnvelope(fasthttp.StatusServiceUnavailable,
			"We couldn't check your session just now. Please try again in a moment.", nil, "")
		return nil
	}
	if !status.Allowed {
		_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized,
			"Your session has ended. Please sign in again.", nil, "")
		return nil
	}
	r.RequestCtx.SetUserValue(ContextKeyIsSuperAdmin, status.IsSuperAdmin)
	return r
}

// validateAPIKey validates an API key and sets context values
func validateAPIKey(r *fastglue.Request, key string, db *gorm.DB) bool {
	// API key format: whm_<32 hex chars>
	if len(key) != 36 || key[:4] != "whm_" {
		return false
	}

	// Extract both new (16-char) and old (8-char) prefixes for backward compatibility.
	// New keys store 16 chars; old keys store 8 chars. Query matches either.
	newPrefix := key[4:20]
	oldPrefix := key[4:12]

	// Find API keys with matching prefix (supports both old and new prefix lengths)
	var apiKeys []models.APIKey
	if err := db.Preload("User").Where("(key_prefix = ? OR key_prefix = ?) AND is_active = ?", newPrefix, oldPrefix, true).Find(&apiKeys).Error; err != nil {
		return false
	}

	// Check each key with bcrypt
	for _, apiKey := range apiKeys {
		if err := bcrypt.CompareHashAndPassword([]byte(apiKey.KeyHash), []byte(key)); err == nil {
			// Key matches - check expiration
			if apiKey.ExpiresAt != nil && time.Now().After(*apiKey.ExpiresAt) {
				return false // Key expired
			}

			// Update last used timestamp (async to not block request)
			go func(id uuid.UUID) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				now := time.Now()
				db.WithContext(ctx).Model(&models.APIKey{}).Where("id = ?", id).Update("last_used_at", now)
			}(apiKey.ID)

			// Set context values from the user who created the key. Keys of
			// deactivated users stop working; removed org members are rejected by
			// the per-handler permission checks (permissions come from membership).
			if apiKey.User != nil && apiKey.User.IsActive {
				r.RequestCtx.SetUserValue(ContextKeyUserID, apiKey.UserID)
				r.RequestCtx.SetUserValue(ContextKeyOrganizationID, apiKey.OrganizationID)
				r.RequestCtx.SetUserValue(ContextKeyEmail, apiKey.User.Email)
				if apiKey.User.RoleID != nil {
					r.RequestCtx.SetUserValue(ContextKeyRoleID, *apiKey.User.RoleID)
				}
				r.RequestCtx.SetUserValue(ContextKeyIsSuperAdmin, apiKey.User.IsSuperAdmin)
				r.RequestCtx.SetUserValue(ContextKeyAuthMethod, AuthMethodAPIKey)
				return true
			}
		}
	}

	return false
}

// OrganizationContext loads organization and user from database
func OrganizationContext(db *gorm.DB) fastglue.FastMiddleware {
	return func(r *fastglue.Request) *fastglue.Request {
		userID, ok := r.RequestCtx.UserValue(ContextKeyUserID).(uuid.UUID)
		if !ok {
			_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "User ID not found in context", nil, "")
			return nil
		}

		orgID, ok := r.RequestCtx.UserValue(ContextKeyOrganizationID).(uuid.UUID)
		if !ok {
			_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Organization ID not found in context", nil, "")
			return nil
		}

		// Load user
		var user models.User
		if err := db.Where("id = ?", userID).First(&user).Error; err != nil {
			_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "User not found", nil, "")
			return nil
		}

		if !user.IsActive {
			_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Account is disabled", nil, "")
			return nil
		}

		// Load organization
		var org models.Organization
		if err := db.Where("id = ?", orgID).First(&org).Error; err != nil {
			_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Organization not found", nil, "")
			return nil
		}

		// Store in context
		r.RequestCtx.SetUserValue(ContextKeyUser, &user)
		r.RequestCtx.SetUserValue(ContextKeyOrganization, &org)

		return r
	}
}

// PermissionChecker is a function that checks if a user has a permission
type PermissionChecker func(userID uuid.UUID, resource, action string) bool

// RequirePermission checks if user has the required permission using the provided checker
func RequirePermission(checker PermissionChecker, resource, action string) fastglue.FastMiddleware {
	return func(r *fastglue.Request) *fastglue.Request {
		userID, ok := r.RequestCtx.UserValue(ContextKeyUserID).(uuid.UUID)
		if !ok {
			_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "User not authenticated", nil, "")
			return nil
		}

		if !checker(userID, resource, action) {
			_ = r.SendErrorEnvelope(fasthttp.StatusForbidden, "Insufficient permissions", nil, "")
			return nil
		}

		return r
	}
}

// RequireAnyPermission checks if user has any of the required permissions
func RequireAnyPermission(checker PermissionChecker, permissions ...string) fastglue.FastMiddleware {
	return func(r *fastglue.Request) *fastglue.Request {
		userID, ok := r.RequestCtx.UserValue(ContextKeyUserID).(uuid.UUID)
		if !ok {
			_ = r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "User not authenticated", nil, "")
			return nil
		}

		for _, perm := range permissions {
			parts := strings.Split(perm, ":")
			if len(parts) == 2 && checker(userID, parts[0], parts[1]) {
				return r
			}
		}

		_ = r.SendErrorEnvelope(fasthttp.StatusForbidden, "Insufficient permissions", nil, "")
		return nil
	}
}

// GetUserID extracts user ID from request context
func GetUserID(r *fastglue.Request) (uuid.UUID, bool) {
	userID, ok := r.RequestCtx.UserValue(ContextKeyUserID).(uuid.UUID)
	return userID, ok
}

// GetOrganizationID extracts organization ID from request context
func GetOrganizationID(r *fastglue.Request) (uuid.UUID, bool) {
	orgID, ok := r.RequestCtx.UserValue(ContextKeyOrganizationID).(uuid.UUID)
	return orgID, ok
}

// GetUser extracts user from request context
func GetUser(r *fastglue.Request) (*models.User, bool) {
	user, ok := r.RequestCtx.UserValue(ContextKeyUser).(*models.User)
	return user, ok
}

// GetOrganization extracts organization from request context
func GetOrganization(r *fastglue.Request) (*models.Organization, bool) {
	org, ok := r.RequestCtx.UserValue(ContextKeyOrganization).(*models.Organization)
	return org, ok
}

// IsSuperAdmin checks if the current user is a super admin
func IsSuperAdmin(r *fastglue.Request) bool {
	isSuperAdmin, ok := r.RequestCtx.UserValue(ContextKeyIsSuperAdmin).(bool)
	return ok && isSuperAdmin
}
