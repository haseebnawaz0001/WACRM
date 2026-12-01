package whatsapp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zerodha/logf"
)

func TestVerifyPhoneAccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "Unsupported get request", "code": 100}})
			return
		}
		switch r.URL.Path {
		case "/v21.0/111":
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "111"})
		case "/v21.0/222":
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "999"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewWithBaseURL(logf.New(logf.Opts{}), srv.URL).WithHTTPClient(srv.Client())

	assert.NoError(t, c.VerifyPhoneAccess(t.Context(), "111", "good", "v21.0"))

	for name, tc := range map[string]struct{ phone, token string }{
		"token cannot read the number": {"111", "bad"},
		"Meta returns a different id":  {"222", "good"},
		"unknown number":               {"333", "good"},
		"empty phone id":               {"", "good"},
	} {
		err := c.VerifyPhoneAccess(t.Context(), tc.phone, tc.token, "v21.0")
		assert.True(t, errors.Is(err, ErrPhoneAccessDenied), name)
	}
}
