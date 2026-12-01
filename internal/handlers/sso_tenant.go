package handlers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/oauth2"
)

// checkMicrosoftTenant checks that the ID token Microsoft returned with the
// access token names the expected tenant in its tid claim.
//
// The ID token came straight from Microsoft's token endpoint over TLS, in
// exchange for a code only this server could redeem, so its claims are read
// without verifying the signature (OpenID Connect Core, section 3.1.3.7).
func checkMicrosoftTenant(token *oauth2.Token, tenantID string) error {
	raw, _ := token.Extra("id_token").(string)
	if raw == "" {
		return errors.New("no id_token in the token response")
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return errors.New("malformed id_token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("malformed id_token payload: %w", err)
	}
	var claims struct {
		TenantID string `json:"tid"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return fmt.Errorf("malformed id_token claims: %w", err)
	}
	if !strings.EqualFold(claims.TenantID, tenantID) {
		return fmt.Errorf("id_token tenant %q is not the configured tenant", claims.TenantID)
	}
	return nil
}
