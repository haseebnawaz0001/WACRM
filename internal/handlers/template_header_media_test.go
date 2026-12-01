package handlers

import (
	"testing"

	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/require"
)

// SEC-05: a template header URL must not reach the private network, and only
// media headers can be fetched at all.
func TestFetchTemplateHeaderMedia_RefusesInternalAndUnknown(t *testing.T) {
	a := &App{Log: testutil.NopLogger()}

	for _, u := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/api/health",
		"http://100.100.100.200/latest",
		"file:///etc/passwd",
	} {
		_, _, err := a.fetchTemplateHeaderMedia("IMAGE", u)
		require.Error(t, err, "%s must be refused", u)
	}

	_, _, err := a.fetchTemplateHeaderMedia("TEXT", "https://example.com/a.png")
	require.Error(t, err)
}

func TestHeaderMediaRulesCoverMediaHeaders(t *testing.T) {
	for _, h := range []string{"IMAGE", "VIDEO", "DOCUMENT"} {
		rule, ok := headerMediaRules[h]
		require.True(t, ok, h)
		require.Positive(t, rule.maxBytes)
		require.NotEmpty(t, rule.types)
	}
}
