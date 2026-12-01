package middleware_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/middleware"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// SEC-06: a panicking handler must answer 500 and leave the server serving.
func TestRecoverPanics_ServerKeepsServing(t *testing.T) {
	t.Parallel()

	handler := middleware.RecoverPanics(testutil.NopLogger(), func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) == "/boom" {
			var m map[string]int
			m["nil map write"] = 1 // runtime panic
		}
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBodyString("ok")
	})

	ln := fasthttputil.NewInmemoryListener()
	server := &fasthttp.Server{Handler: handler}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Shutdown() })

	client := &fasthttp.Client{
		Dial: func(addr string) (net.Conn, error) { return ln.Dial() },
	}
	do := func(path string) (int, string) {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.SetRequestURI("http://test" + path)
		require.NoError(t, client.DoTimeout(req, resp, 5*time.Second))
		return resp.StatusCode(), string(resp.Body())
	}

	status, body := do("/boom")
	assert.Equal(t, fasthttp.StatusInternalServerError, status)
	assert.Contains(t, body, `"status":"error"`)

	for i := 0; i < 3; i++ {
		status, body = do("/fine")
		assert.Equal(t, fasthttp.StatusOK, status)
		assert.Equal(t, "ok", body)
	}
}

func signClaims(t *testing.T, claims middleware.JWTClaims) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(testJWTSecret))
	require.NoError(t, err)
	return tok
}

func claimsOfType(typ string) middleware.JWTClaims {
	return middleware.JWTClaims{
		UserID:         uuid.New(),
		OrganizationID: uuid.New(),
		TokenType:      typ,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        uuid.NewString(),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    middleware.TokenIssuer,
		},
	}
}

// SEC-03: only access tokens are bearer credentials.
func TestAuth_RejectsNonAccessTokens(t *testing.T) {
	t.Parallel()

	legacy := claimsOfType("")
	wrongIssuer := claimsOfType(middleware.TokenTypeAccess)
	wrongIssuer.Issuer = "someone-else"

	cases := map[string]middleware.JWTClaims{
		"refresh token":           claimsOfType(middleware.TokenTypeRefresh),
		"websocket token":         claimsOfType(middleware.TokenTypeWS),
		"token from before typ":   legacy,
		"token from other issuer": wrongIssuer,
	}
	for name, claims := range cases {
		t.Run(name, func(t *testing.T) {
			req := newTestRequest()
			req.RequestCtx.Request.Header.Set("Authorization", "Bearer "+signClaims(t, claims))
			assert.Nil(t, middleware.Auth(testJWTSecret)(req))
			assert.Equal(t, fasthttp.StatusUnauthorized, req.RequestCtx.Response.StatusCode())
		})
	}

	t.Run("access token passes", func(t *testing.T) {
		req := newTestRequest()
		req.RequestCtx.Request.Header.Set("Authorization", "Bearer "+signClaims(t, claimsOfType(middleware.TokenTypeAccess)))
		assert.NotNil(t, middleware.Auth(testJWTSecret)(req))
	})
}

// SEC-04 / SEC-08 / SEC-13: the session checker overrides what the token says.
func TestAuth_SessionChecker(t *testing.T) {
	t.Parallel()

	claims := claimsOfType(middleware.TokenTypeAccess)
	claims.IsSuperAdmin = true
	token := signClaims(t, claims)

	run := func(check middleware.SessionChecker) (*fasthttpResult, bool) {
		req := newTestRequest()
		req.RequestCtx.Request.Header.Set("Authorization", "Bearer "+token)
		out := middleware.AuthWithOptions(middleware.AuthOptions{Secret: testJWTSecret, Session: check})(req)
		sa, _ := req.RequestCtx.UserValue(middleware.ContextKeyIsSuperAdmin).(bool)
		return &fasthttpResult{status: req.RequestCtx.Response.StatusCode(), superAdmin: sa}, out != nil
	}

	res, passed := run(func(u, o uuid.UUID) (middleware.SessionStatus, error) {
		assert.Equal(t, claims.UserID, u)
		assert.Equal(t, claims.OrganizationID, o)
		return middleware.SessionStatus{Allowed: false}, nil
	})
	assert.False(t, passed, "a deactivated or removed user is refused")
	assert.Equal(t, fasthttp.StatusUnauthorized, res.status)

	res, passed = run(func(u, o uuid.UUID) (middleware.SessionStatus, error) {
		return middleware.SessionStatus{Allowed: true, IsSuperAdmin: false}, nil
	})
	assert.True(t, passed)
	assert.False(t, res.superAdmin, "a revoked super admin flag overrides the token claim")

	res, passed = run(func(u, o uuid.UUID) (middleware.SessionStatus, error) {
		return middleware.SessionStatus{}, errors.New("redis down")
	})
	assert.False(t, passed)
	assert.Equal(t, fasthttp.StatusServiceUnavailable, res.status)
}

type fasthttpResult struct {
	status     int
	superAdmin bool
}

// SEC-19: rotating the client-written part of X-Forwarded-For must not buy a
// fresh quota. Only the entry our proxy appended counts.
func TestRateLimit_IgnoresSpoofedForwardedFor(t *testing.T) {
	t.Parallel()
	rdb := testutil.SetupTestRedis(t)
	if rdb == nil {
		t.Skip("TEST_REDIS_URL not set")
	}

	rl := middleware.RateLimit(middleware.RateLimitOpts{
		Redis:      rdb,
		Log:        testutil.NopLogger(),
		Max:        2,
		Window:     10 * time.Second,
		KeyPrefix:  "test_xff_" + uuid.New().String()[:8],
		TrustProxy: true,
	})

	for i := 0; i < 3; i++ {
		req := newTestRequest()
		req.RequestCtx.SetRemoteAddr(mockAddr("10.0.0.9:12345"))
		req.RequestCtx.Request.Header.Set("X-Forwarded-For", fmt.Sprintf("1.2.3.%d, 203.0.113.7", i))
		result := rl(req)
		if i < 2 {
			require.NotNil(t, result, "request %d should be allowed", i+1)
		} else {
			assert.Nil(t, result, "a spoofed left-most entry must not reset the limit")
		}
	}
}

// SEC-19: a counter that lost its expiry (an EXPIRE that never ran) is
// repaired on the next hit instead of blocking the client forever.
func TestRateLimit_RepairsKeyWithoutExpiry(t *testing.T) {
	t.Parallel()
	rdb := testutil.SetupTestRedis(t)
	if rdb == nil {
		t.Skip("TEST_REDIS_URL not set")
	}

	prefix := "test_ttl_" + uuid.New().String()[:8]
	key := "ratelimit:" + prefix + ":10.0.0.10"
	require.NoError(t, rdb.Set(context.Background(), key, 100, 0).Err())

	rl := middleware.RateLimit(middleware.RateLimitOpts{
		Redis: rdb, Log: testutil.NopLogger(), Max: 2, Window: 10 * time.Second, KeyPrefix: prefix,
	})
	req := newTestRequest()
	req.RequestCtx.SetRemoteAddr(mockAddr("10.0.0.10:12345"))
	assert.Nil(t, rl(req))

	ttl, err := rdb.TTL(context.Background(), key).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, time.Duration(0), "the key must now expire")
}
