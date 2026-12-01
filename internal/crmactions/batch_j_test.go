package crmactions_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shridarpatil/whatomate/internal/crmactions"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SEC-22: a value a customer controls fills in a string; it cannot add a JSON
// field, a query parameter or a header.
func TestCallWebhook_EscapesValuesForWhereTheyLand(t *testing.T) {
	_, deps, rc, _, _, _ := setup(t)
	deps.HTTPClient = http.DefaultClient
	rc.Vars = map[string]any{
		"answer": `","admin":true,"x":"`,
		"q":      "x&role=admin",
		"h":      "v\r\nX-Injected: 1",
	}

	var gotBody, gotQuery, gotHeader, gotInjected string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody, gotQuery = string(b), r.URL.RawQuery
		gotHeader, gotInjected = r.Header.Get("X-Value"), r.Header.Get("X-Injected")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	_, err := crmactions.Execute(ctx(), deps, rc, crmactions.TypeCallWebhook, crmactions.Config{
		"url":     server.URL + "/hook?q={{q}}",
		"body":    `{"answer":"{{answer}}"}`,
		"headers": map[string]any{"X-Value": "{{h}}"},
	})
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(gotBody), &decoded))
	assert.Equal(t, `","admin":true,"x":"`, decoded["answer"])
	assert.NotContains(t, decoded, "admin")
	assert.Equal(t, "q=x%26role%3Dadmin", gotQuery)
	assert.Equal(t, "vX-Injected: 1", gotHeader)
	assert.Empty(t, gotInjected)

	// A dry run shows the same rendering.
	rc.DryRun = true
	out, err := crmactions.Execute(ctx(), deps, rc, crmactions.TypeCallWebhook, crmactions.Config{
		"url": "https://example.com/hook?q={{q}}",
	})
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/hook?q=x%26role%3Dadmin", out["url"])
}
