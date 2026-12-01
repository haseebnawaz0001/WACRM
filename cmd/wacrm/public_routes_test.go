package main

import "testing"

// SEC-32: the auth middleware's skip list is the route table's public() set.
func TestIsPublicRoute(t *testing.T) {
	cases := []struct {
		method, path string
		want         bool
	}{
		{"POST", "/api/auth/login", true},
		{"POST", "/api/auth/register", true},
		{"POST", "/api/auth/refresh", true},
		{"POST", "/api/auth/logout", true},
		{"GET", "/api/auth/sso/google/init", true},
		{"GET", "/api/auth/sso/google/callback", true},
		{"GET", "/api/auth/sso/providers", true},
		{"GET", "/api/auth/invites/abc123", true},
		{"GET", "/api/custom-actions/redirect/tok", true},
		{"GET", "/api/webhook", true},
		{"POST", "/api/webhook", true},

		// Declared self(): it reads the caller's org, so it needs a login.
		{"GET", "/api/embedded-signup/config", false},
		// Method matters: only GET of the webhook verify and POST of login.
		{"GET", "/api/auth/login", false},
		{"DELETE", "/api/webhook", false},
		// No prefix matching: a public route's prefix does not open its children.
		{"GET", "/api/auth/sso/google/init/extra", false},
		{"GET", "/api/auth/invites/", false},
		{"GET", "/api/custom-actions/redirect", false},
		{"GET", "/api/contacts", false},
		{"GET", "/api/users", false},
	}
	for _, c := range cases {
		if got := isPublicRoute(c.method, c.path); got != c.want {
			t.Errorf("isPublicRoute(%s %s) = %v, want %v", c.method, c.path, got, c.want)
		}
	}
}
