package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// ErrPhoneAccessDenied means Meta did not confirm that an access token can
// read a phone number ID.
var ErrPhoneAccessDenied = errors.New("whatsapp: the access token cannot read this phone number")

// WithHTTPClient returns a copy of the client that sends its requests through
// httpClient, for example one that refuses private addresses.
func (c *Client) WithHTTPClient(httpClient *http.Client) *Client {
	cp := *c
	if httpClient != nil {
		cp.HTTPClient = httpClient
	}
	return &cp
}

// VerifyPhoneAccess asks Meta for the phone number object (GET /{phone_id})
// with the given token and checks that Meta returns that same ID.
//
// Inbound webhooks are routed by phone_id, so an account must not be
// activated for a number its token cannot read: that would let one tenant
// register another tenant's number (SEC-18). Any failure, including Meta
// being unreachable, wraps ErrPhoneAccessDenied: an unverified number is
// never activated.
func (c *Client) VerifyPhoneAccess(ctx context.Context, phoneID, accessToken, apiVersion string) error {
	if phoneID == "" || accessToken == "" {
		return ErrPhoneAccessDenied
	}
	u := fmt.Sprintf("%s/%s/%s?fields=id", c.getBaseURL(), apiVersion, url.PathEscape(phoneID))
	result, err := doJSON[struct {
		ID string `json:"id"`
	}](ctx, c, http.MethodGet, u, nil, accessToken)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPhoneAccessDenied, err)
	}
	if result.ID != phoneID {
		return ErrPhoneAccessDenied
	}
	return nil
}
