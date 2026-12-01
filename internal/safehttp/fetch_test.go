package safehttp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBlockedCoversSpecialRanges(t *testing.T) {
	for _, s := range []string{
		"100.100.100.200", // Alibaba Cloud metadata (CGNAT)
		"100.64.0.1",
		"0.1.2.3",
		"64:ff9b::7f00:1", // NAT64 of 127.0.0.1
		"64:ff9b::a9fe:a9fe",
		"198.18.0.1",
		"255.255.255.255",
		"224.0.0.1",
		"::ffff:127.0.0.1",
		"fd00::1",
	} {
		require.True(t, blocked(net.ParseIP(s)), "%s must be blocked", s)
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2001:4860:4860::8888"} {
		require.False(t, blocked(net.ParseIP(s)), "%s must be allowed", s)
	}
	require.Error(t, ValidateURL("http://100.100.100.200/latest/meta-data"))
	require.Error(t, ValidateURL("http://[64:ff9b::a9fe:a9fe]/"))
}

// withLoopbackAllowed lets Fetch reach an httptest server for the duration of
// a test. The production check is covered by TestFetchRejectsInternalURL.
func withLoopbackAllowed(t *testing.T) {
	t.Helper()
	orig := validateFetchURL
	validateFetchURL = func(string) error { return nil }
	t.Cleanup(func() { validateFetchURL = orig })
}

func TestFetchRejectsInternalURL(t *testing.T) {
	_, _, err := Fetch(context.Background(), NewClient(time.Second), "http://169.254.169.254/latest", 10, []string{"image/png"})
	require.Error(t, err)
}

func TestFetch(t *testing.T) {
	withLoopbackAllowed(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "image/png; charset=binary")
			_, _ = w.Write([]byte("12345"))
		case "/big":
			w.Header().Set("Content-Type", "image/png")
			// Streamed with no Content-Length, so only the read cap catches it.
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte(strings.Repeat("x", 100)))
		case "/html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	allowed := []string{"image/png", "image/jpeg"}

	body, ct, err := Fetch(context.Background(), client, srv.URL+"/ok", 10, allowed)
	require.NoError(t, err)
	require.Equal(t, "12345", string(body))
	require.Equal(t, "image/png", ct)

	_, _, err = Fetch(context.Background(), client, srv.URL+"/big", 10, allowed)
	require.ErrorIs(t, err, ErrTooLarge)

	_, _, err = Fetch(context.Background(), client, srv.URL+"/html", 10, allowed)
	require.ErrorIs(t, err, ErrContentType)

	_, _, err = Fetch(context.Background(), client, srv.URL+"/missing", 10, allowed)
	var se *StatusError
	require.True(t, errors.As(err, &se))
	require.Equal(t, http.StatusNotFound, se.Code)
}
