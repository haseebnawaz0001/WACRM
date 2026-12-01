package middleware

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"github.com/zerodha/logf"
)

// RateLimitOpts configures the rate limit middleware.
type RateLimitOpts struct {
	Redis      *redis.Client
	Log        logf.Logger
	Max        int           // Maximum attempts within the window.
	Window     time.Duration // Fixed window duration.
	KeyPrefix  string        // Redis key prefix (e.g., "login", "register").
	TrustProxy bool          // Trust X-Forwarded-For / X-Real-IP headers.
	// TrustedProxyHops is how many reverse proxies in front of the server
	// append to X-Forwarded-For. The client address is the entry that many
	// places from the right; everything left of it was written by the client
	// and can say anything (SEC-19). Zero means one.
	TrustedProxyHops int
}

// incrWithExpiry increments the window counter and makes sure it expires, in
// one round trip the server runs atomically. The TTL check also repairs a key
// left without an expiry, so a counter can never block a client forever
// (SEC-19).
var incrWithExpiry = redis.NewScript(`
local count = redis.call('INCR', KEYS[1])
local ttl = redis.call('PTTL', KEYS[1])
if ttl < 0 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
  ttl = tonumber(ARGV[1])
end
return {count, ttl}
`)

// RateLimit returns a fastglue middleware that enforces a fixed-window
// rate limit per client IP using Redis INCR + EXPIRE.
// It fails open: if Redis is unavailable the request is allowed through.
func RateLimit(opts RateLimitOpts) fastglue.FastMiddleware {
	return func(r *fastglue.Request) *fastglue.Request {
		ip := extractClientIP(r, opts.TrustProxy, opts.TrustedProxyHops)
		key := fmt.Sprintf("ratelimit:%s:%s", opts.KeyPrefix, ip)
		return enforce(opts, r, key)
	}
}

// UserAwareRateLimit returns a middleware that keys by authenticated user ID
// when available, falling back to client IP for unauthenticated requests.
// This prevents shared-IP environments (VPNs, offices) from pooling quotas.
func UserAwareRateLimit(opts RateLimitOpts) fastglue.FastMiddleware {
	return func(r *fastglue.Request) *fastglue.Request {
		identity := ""
		if uid, ok := r.RequestCtx.UserValue(ContextKeyUserID).(uuid.UUID); ok && uid != uuid.Nil {
			identity = "u:" + uid.String()
		} else {
			identity = "ip:" + extractClientIP(r, opts.TrustProxy, opts.TrustedProxyHops)
		}
		key := fmt.Sprintf("ratelimit:%s:%s", opts.KeyPrefix, identity)
		return enforce(opts, r, key)
	}
}

// enforce applies the fixed-window limit for an already-computed key. It writes
// a 429 envelope and returns nil when the limit is exceeded, returns the request
// unchanged otherwise, and fails open (allows the request) if Redis is down.
func enforce(opts RateLimitOpts, r *fastglue.Request, key string) *fastglue.Request {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := incrWithExpiry.Run(ctx, opts.Redis, []string{key}, opts.Window.Milliseconds()).Int64Slice()
	if err != nil || len(res) != 2 {
		// Fail open — log and allow request.
		opts.Log.Error("Rate limit Redis update failed", "error", err, "key", key)
		return r
	}
	count, ttl := res[0], time.Duration(res[1])*time.Millisecond

	if count > int64(opts.Max) {
		retryAfter := max(int(ttl.Seconds()), 1)

		r.RequestCtx.Response.Header.Set("Retry-After", fmt.Sprintf("%d", retryAfter))
		_ = r.SendErrorEnvelope(fasthttp.StatusTooManyRequests,
			"Too many requests. Please try again later.", nil, "")
		return nil
	}

	return r
}

// extractClientIP returns the client IP address from the request.
//
// When trustProxy is true the server sits behind hops reverse proxies, each of
// which appends the address it received the request from to X-Forwarded-For.
// The client is therefore the entry hops places from the right. Entries to the
// left of it were sent by the client and are ignored: trusting the left-most
// one let anyone pick a fresh "IP" per request and walk past the login limit.
func extractClientIP(r *fastglue.Request, trustProxy bool, hops int) string {
	if trustProxy {
		if hops < 1 {
			hops = 1
		}
		if xff := string(r.RequestCtx.Request.Header.Peek("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			idx := len(parts) - hops
			if idx < 0 {
				// Fewer entries than proxies: the left-most is the closest we
				// have to the client, and it was written by our own proxy.
				idx = 0
			}
			if ip := strings.TrimSpace(parts[idx]); ip != "" {
				return ip
			}
		}
		if realIP := string(r.RequestCtx.Request.Header.Peek("X-Real-IP")); realIP != "" {
			return strings.TrimSpace(realIP)
		}
	}

	// Fall back to RemoteAddr (strip port).
	addr := r.RequestCtx.RemoteAddr().String()
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}
