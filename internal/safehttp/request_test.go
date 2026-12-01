package safehttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shridarpatil/whatomate/internal/templating"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SEC-22 / DUP-07: injected text stays data in every part of the request.
func TestRequestRender_EscapesEachPart(t *testing.T) {
	vars := map[string]any{
		"answer": `","admin":true,"x":"`,
		"q":      "x&role=admin",
		"h":      "v\r\nX-Injected: 1",
	}
	r := Request{
		Method:  "post",
		URL:     "https://api.example.com/lookup?q={{q}}&fixed=1",
		Headers: map[string]string{"X-Value": "{{h}}"},
		Body:    `{"answer":"{{answer}}"}`,
		Vars:    vars,
	}.Render()

	assert.Equal(t, "POST", r.Method)
	assert.Equal(t, "https://api.example.com/lookup?q=x%26role%3Dadmin&fixed=1", r.URL)
	assert.Equal(t, "vX-Injected: 1", r.Headers["X-Value"])
	assert.Equal(t, "application/json", r.Headers["Content-Type"])

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(r.Body), &decoded))
	assert.Equal(t, `","admin":true,"x":"`, decoded["answer"])
	assert.NotContains(t, decoded, "admin")
}

// A form body is query-escaped; a text body is left to its author.
func TestRequestRender_BodyEscapeFollowsContentType(t *testing.T) {
	vars := map[string]any{"v": "a&b=c"}
	form := Request{URL: "https://x.test", Body: "v={{v}}", Vars: vars,
		Headers: map[string]string{"content-type": "application/x-www-form-urlencoded"}}.Render()
	assert.Equal(t, "v=a%26b%3Dc", form.Body)

	text := Request{URL: "https://x.test", Body: "v={{v}}", Vars: vars, ContentType: "text/plain"}.Render()
	assert.Equal(t, "v=a&b=c", text.Body)
}

// The missing-variable policy is the caller's.
func TestRequestRender_MissingPolicy(t *testing.T) {
	empty := Request{URL: "https://x.test/?a={{nope.x}}"}.Render()
	assert.Equal(t, "https://x.test/?a=", empty.URL)
	keep := Request{URL: "https://x.test/?a={{nope.x}}", Missing: templating.MissingKeep}.Render()
	assert.Equal(t, "https://x.test/?a={{nope.x}}", keep.URL)
}

// The response is capped, and errors never carry the URL.
func TestRenderedDo_CapsBodyAndRedactsErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 100)))
	}))
	resp, err := Rendered{Method: "GET", URL: srv.URL}.Do(context.Background(), srv.Client(), Options{MaxBody: 10})
	require.NoError(t, err)
	assert.Len(t, resp.Body, 10)
	assert.True(t, resp.Truncated)
	srv.Close()

	_, err = Rendered{Method: "GET", URL: srv.URL + "/v1?key=SECRET"}.Do(context.Background(), srv.Client(), Options{})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET")
}

func TestRedactError_KeepsCause(t *testing.T) {
	cause := errors.New("boom")
	err := RedactError(&urlErr{cause})
	assert.ErrorIs(t, err, cause)
}

type urlErr struct{ err error }

func (u *urlErr) Error() string { return u.err.Error() }
func (u *urlErr) Unwrap() error { return u.err }
