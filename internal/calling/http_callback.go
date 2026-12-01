package calling

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/shridarpatil/whatomate/internal/safehttp"
	"github.com/shridarpatil/whatomate/internal/templating"
)

// HTTPCallbackResult holds the response from an HTTP callback.
type HTTPCallbackResult struct {
	StatusCode int
	Body       string
}

// callbackClients caches one safe client per timeout, so an IVR flow running
// on every call does not build a fresh connection pool each time.
var (
	callbackMu      sync.Mutex
	callbackClients = map[time.Duration]*http.Client{}
)

// callbackClient returns the shared SSRF-safe client for a timeout.
func callbackClient(timeout time.Duration) *http.Client {
	callbackMu.Lock()
	defer callbackMu.Unlock()
	if c, ok := callbackClients[timeout]; ok {
		return c
	}
	c := safehttp.NewClient(timeout)
	callbackClients[timeout] = c
	return c
}

// executeHTTPCallback performs an HTTP request with configurable method, headers, and body.
//
// The URL is admin-configured via the IVR flow editor rather than typed by a
// caller, but "admin-configured" is not the same as trusted: anyone who can
// edit a flow could otherwise point a callback at the metadata service or an
// internal host and read the response back through the IVR. The request goes
// through the same validation and SSRF-safe dialer as webhooks (plan 10, X12).
func executeHTTPCallback(url, method string, headers map[string]string, body string, timeout time.Duration) (*HTTPCallbackResult, error) {
	// The templates were rendered by interpolateTemplate with the same escape
	// modes the shared builder uses; sending goes through the builder's send
	// half (review DUP-07) for validation, the body cap and a URL-free error.
	if body != "" && !hasHeader(headers, "Content-Type") {
		withType := make(map[string]string, len(headers)+1)
		for k, v := range headers {
			withType[k] = v
		}
		withType["Content-Type"] = "application/json"
		headers = withType
	}
	resp, err := safehttp.Rendered{
		Method:  method,
		URL:     url,
		Headers: headers,
		Body:    body,
	}.Do(context.Background(), callbackClient(timeout), safehttp.Options{
		Validate: true,
		MaxBody:  64 * 1024,
	})
	if err != nil {
		return nil, fmt.Errorf("http callback: %w", err)
	}
	return &HTTPCallbackResult{
		StatusCode: resp.StatusCode,
		Body:       string(resp.Body),
	}, nil
}

func hasHeader(headers map[string]string, name string) bool {
	for k := range headers {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// interpolateTemplate replaces {{key}} placeholders with values from the
// variables map, encoded for the destination (plan 10, S6/X9).
//
// The traversal is the shared renderer's. The mode matters because these
// templates become URLs, headers and JSON bodies, and the variables include
// caller-supplied data: without encoding, a value containing a quote or a
// newline rewrites the request rather than filling it in.
func interpolateTemplate(tpl string, vars map[string]string, mode templating.EscapeMode) string {
	if !strings.Contains(tpl, "{{") {
		return tpl
	}
	return templating.RenderEscapedStrings(tpl, vars, mode)
}
