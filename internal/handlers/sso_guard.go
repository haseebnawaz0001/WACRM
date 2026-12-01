package handlers

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/safehttp"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"
)

// cookieSSOStateName binds an SSO sign-in to the browser that started it
// (SEC-25). Without it, an attacker could finish their own sign-in in a
// victim's browser (login CSRF) by sending them the callback link.
const cookieSSOStateName = "whm_sso_state"

const ssoStateTTL = 5 * time.Minute

// ssoHTTPTimeout bounds each call to an identity provider.
const ssoHTTPTimeout = 15 * time.Second

func (a *App) ssoCookiePath() string {
	return sanitizeRedirectPath(a.Config.Server.BasePath) + "/api/auth/sso"
}

// setSSOStateCookie stores the state nonce in a short-lived HttpOnly cookie.
// SameSite=Lax still sends it on the provider's top-level redirect back.
func (a *App) setSSOStateCookie(r *fastglue.Request, nonce string, maxAge int) {
	c := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(c)
	c.SetKey(cookieSSOStateName)
	c.SetValue(nonce)
	c.SetHTTPOnly(true)
	c.SetSecure(a.Config.Cookie.Secure)
	c.SetSameSite(fasthttp.CookieSameSiteLaxMode)
	c.SetPath(a.ssoCookiePath())
	c.SetMaxAge(maxAge)
	if a.Config.Cookie.Domain != "" {
		c.SetDomain(a.Config.Cookie.Domain)
	}
	r.RequestCtx.Response.Header.SetCookie(c)
}

// ssoStateMatchesCookie reports whether the callback's state is the one this
// browser was given, and clears the cookie either way.
func (a *App) ssoStateMatchesCookie(r *fastglue.Request, state string) bool {
	got := r.RequestCtx.Request.Header.Cookie(cookieSSOStateName)
	a.setSSOStateCookie(r, "", -1)
	return len(got) > 0 && subtle.ConstantTimeCompare(got, []byte(state)) == 1
}

// ssoHTTPClient is the client for every identity-provider call: the shared
// client (built by safehttp in production, so a custom provider URL cannot
// reach the private network), or a fresh safe client.
func (a *App) ssoHTTPClient() *http.Client {
	if a.HTTPClient != nil {
		return a.HTTPClient
	}
	return safehttp.NewClient(ssoHTTPTimeout)
}

// findSSOConfig picks the provider config a sign-in uses (SEC-02). With an
// org (ID or slug) it is that org's config. Without one it is the only
// enabled config of that provider; when several orgs have one, the user must
// come through their org's sign-in link, so the wrong org is never guessed.
func (a *App) findSSOConfig(provider, org string) (*models.SSOProvider, string) {
	q := a.DB.Where("provider = ? AND is_enabled = ?", provider, true)
	if org != "" {
		orgID, err := a.resolveOrgRef(org)
		if err != nil {
			return nil, "SSO provider not configured or disabled"
		}
		var cfg models.SSOProvider
		if err := q.Where("organization_id = ?", orgID).First(&cfg).Error; err != nil {
			return nil, "SSO provider not configured or disabled"
		}
		return &cfg, ""
	}
	var cfgs []models.SSOProvider
	if err := q.Limit(2).Find(&cfgs).Error; err != nil || len(cfgs) == 0 {
		return nil, "SSO provider not configured or disabled"
	}
	if len(cfgs) > 1 {
		return nil, "More than one organization uses this sign-in option. Use your organization's sign-in link."
	}
	return &cfgs[0], ""
}

// resolveOrgRef turns an org UUID or slug into its ID.
func (a *App) resolveOrgRef(ref string) (uuid.UUID, error) {
	if id, err := uuid.Parse(ref); err == nil {
		return id, nil
	}
	var org models.Organization
	if err := a.DB.Select("id").Where("slug = ?", strings.ToLower(ref)).First(&org).Error; err != nil {
		return uuid.Nil, err
	}
	return org.ID, nil
}

// ssoMembership reports whether user belongs to orgID, and the role they hold
// there. A user's home org counts even without a membership row.
func (a *App) ssoMembership(user *models.User, orgID uuid.UUID) (bool, *uuid.UUID) {
	var uo models.UserOrganization
	err := a.DB.Where("user_id = ? AND organization_id = ?", user.ID, orgID).First(&uo).Error
	if err == nil {
		if uo.RoleID != nil {
			return true, uo.RoleID
		}
		return true, user.RoleID
	}
	if err != gorm.ErrRecordNotFound {
		return false, nil
	}
	if user.OrganizationID == orgID {
		return true, user.RoleID
	}
	return false, nil
}

// emailVerifiedClaim reads a provider's "email is verified" claim. present is
// false when the provider did not send it.
func emailVerifiedClaim(raw map[string]any, key string) (present, verified bool) {
	v, ok := raw[key]
	if !ok || v == nil {
		return false, false
	}
	switch t := v.(type) {
	case bool:
		return true, t
	case string:
		return true, strings.EqualFold(t, "true")
	default:
		return true, false
	}
}
