package safehttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shridarpatil/whatomate/internal/templating"
)

// The one builder for outbound calls whose URL, headers and body are
// templates an organization wrote (review DUP-07 / SEC-22).
//
// Six places built these requests by hand. Two of them — the chatbot's
// api_call, webhook and AI-context calls, and automation's call_webhook —
// pasted values in raw, so a customer who answered a prompt with
// `","admin":true,"x":"` added a field to the org's own JSON payload, and one
// who answered `x&role=admin` added a query parameter. The SSRF-safe client
// limits where a call can go; this limits what it can say.
//
// Every substituted value is encoded for the part of the request it lands in:
//
//   - URL: as a query component (templating.EscapeQuery). The template's own
//     text — the scheme, host, path and the "?" and "&" the author typed — is
//     left alone; only the values are encoded.
//   - Headers: CR and LF stripped (templating.EscapeHeader), so a value cannot
//     start a second header.
//   - Body: by content type — JSON string escaping for JSON (the default),
//     query escaping for a form body, and raw only for other types, where the
//     author has chosen a format this package cannot know how to escape.

// DefaultMaxBody is how much of a response is read when the caller sets no
// limit. Responses are read only to be logged or mapped into variables; a
// misconfigured endpoint streaming gigabytes must not exhaust memory.
const DefaultMaxBody = 1 << 20

// Request is an outbound call described by templates.
type Request struct {
	Method string
	// URL, Headers and Body are templates rendered against Vars.
	URL     string
	Headers map[string]string
	Body    string
	Vars    map[string]any

	// ContentType is sent when the headers do not name one. Empty means
	// application/json.
	ContentType string

	// Missing is the missing-variable policy (see package templating).
	Missing templating.Missing
}

// Rendered is a request with every template filled in and encoded. It is also
// what a dry run reports.
type Rendered struct {
	Method  string
	URL     string
	Headers map[string]string
	Body    string
}

// Render fills in the templates, encoding each value for where it lands.
func (r Request) Render() Rendered {
	method := strings.ToUpper(strings.TrimSpace(r.Method))
	if method == "" {
		method = http.MethodGet
	}

	headers := make(map[string]string, len(r.Headers)+1)
	for k, v := range r.Headers {
		// The header name is the author's; only CR/LF are removed in case it
		// was built from a variable somewhere upstream.
		headers[templating.Encode(templating.EscapeHeader, k)] = r.render(v, templating.EscapeHeader)
	}

	contentType := headerValue(headers, "Content-Type")
	if contentType == "" {
		contentType = r.ContentType
		if contentType == "" {
			contentType = "application/json"
		}
		headers["Content-Type"] = contentType
	}

	return Rendered{
		Method:  method,
		URL:     r.render(r.URL, templating.EscapeQuery),
		Headers: headers,
		Body:    r.render(r.Body, BodyEscape(contentType)),
	}
}

func (r Request) render(tpl string, mode templating.EscapeMode) string {
	if !strings.Contains(tpl, "{{") {
		return tpl
	}
	return templating.Render(tpl, r.Vars, templating.Options{Escape: mode, Missing: r.Missing})
}

// BodyEscape is the encoding a body of this content type needs.
func BodyEscape(contentType string) templating.EscapeMode {
	ct := strings.ToLower(contentType)
	switch {
	case ct == "" || strings.Contains(ct, "json"):
		return templating.EscapeJSON
	case strings.Contains(ct, "x-www-form-urlencoded"):
		return templating.EscapeQuery
	}
	return templating.EscapeRaw
}

func headerValue(headers map[string]string, name string) string {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// Options control how a rendered request is sent.
type Options struct {
	// Timeout bounds the whole call, on top of the client's own. Zero leaves
	// only the client's.
	Timeout time.Duration
	// MaxBody caps how much of the response is read. Zero is DefaultMaxBody.
	MaxBody int64
	// Validate runs ValidateURL on the rendered URL first. The safe client's
	// dialer is the real guard; validation gives a clearer error.
	Validate bool
}

// Response is what came back. Body holds at most Options.MaxBody bytes.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	// Truncated says the body was longer than the cap.
	Truncated bool
}

// OK reports a 2xx status.
func (r *Response) OK() bool { return r.StatusCode >= 200 && r.StatusCode < 300 }

// Do sends a rendered request.
//
// The client is a parameter so callers share one pooled client and tests can
// point it at a local server; production callers pass a client from
// NewClient. Errors never carry the URL: Go's *url.Error includes the whole
// URL, and a URL with a key in its query string ends up in the logs.
func (r Rendered) Do(ctx context.Context, client *http.Client, opts Options) (*Response, error) {
	if client == nil {
		return nil, errors.New("safehttp: no HTTP client")
	}
	if opts.Validate {
		if err := ValidateURL(r.URL); err != nil {
			return nil, err
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	var body io.Reader
	if r.Body != "" {
		body = strings.NewReader(r.Body)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, r.URL, body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", RedactError(err))
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, RedactError(err)
	}
	defer resp.Body.Close() //nolint:errcheck

	limit := opts.MaxBody
	if limit <= 0 {
		limit = DefaultMaxBody
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", RedactError(err))
	}
	out := &Response{StatusCode: resp.StatusCode, Header: resp.Header}
	if int64(len(data)) > limit {
		data = data[:limit]
		out.Truncated = true
	}
	out.Body = data
	return out, nil
}

// Do renders and sends a request.
func Do(ctx context.Context, client *http.Client, r Request, opts Options) (*Response, error) {
	return r.Render().Do(ctx, client, opts)
}

// RedactError removes the URL from a *url.Error, keeping the operation and the
// underlying cause. Anything else is returned unchanged.
func RedactError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return &url.Error{Op: ue.Op, URL: RedactURL(ue.URL), Err: ue.Err}
	}
	return err
}

// RedactURL keeps the scheme, host and path of a URL and drops the query,
// fragment and any user info, which is where keys and tokens travel.
func RedactURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<invalid_url>"
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return parsed.Path
	}
	return parsed.Scheme + "://" + parsed.Host + parsed.Path
}
