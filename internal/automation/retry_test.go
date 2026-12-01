package automation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shridarpatil/whatomate/internal/crmactions"
	"github.com/stretchr/testify/assert"
)

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func flaky(failures int, err error) (func() (map[string]any, error), *int) {
	calls := 0
	return func() (map[string]any, error) {
		calls++
		if calls <= failures {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	}, &calls
}

// A retryable failure is tried again with backoff, a bounded number of times
// (DUP-19).
func TestExecuteWithRetry_RetriesARetryableFailure(t *testing.T) {
	e := &Engine{RetryDelays: []time.Duration{time.Millisecond, time.Millisecond}}
	step := ActionSpec{ID: "a1", Type: crmactions.TypeAddTags}

	run, calls := flaky(2, crmactions.Retryable{Err: errors.New("db blip")})
	out, attempts, err := e.executeWithRetry(context.Background(), step, false, run)
	assert.NoError(t, err)
	assert.Equal(t, 3, attempts)
	assert.Equal(t, 3, *calls)
	assert.Equal(t, true, out["ok"])

	run, calls = flaky(5, crmactions.Retryable{Err: errors.New("still down")})
	_, attempts, err = e.executeWithRetry(context.Background(), step, false, run)
	assert.Error(t, err)
	assert.Equal(t, 3, attempts, "bounded: one try and two retries")
	assert.Equal(t, 3, *calls)
}

// Nothing that could reach a customer twice is retried.
func TestExecuteWithRetry_NeverRetriesWhatCouldDoubleSend(t *testing.T) {
	e := &Engine{RetryDelays: []time.Duration{time.Millisecond, time.Millisecond}}
	cases := []struct {
		name string
		step ActionSpec
		err  error
	}{
		{"a permanent failure", ActionSpec{Type: crmactions.TypeAddTags}, crmactions.Permanent{Err: errors.New("opted out")}},
		{"an unclassified failure", ActionSpec{Type: crmactions.TypeAddTags}, errors.New("boom")},
		{"a message send", ActionSpec{Type: crmactions.TypeSendMessage}, crmactions.Retryable{Err: errors.New("5xx")}},
		{"a template send", ActionSpec{Type: crmactions.TypeSendTemplate}, crmactions.Retryable{Err: errors.New("5xx")}},
		{"a timeout", ActionSpec{Type: crmactions.TypeCallWebhook}, crmactions.Retryable{Err: timeoutErr{}}},
		{"a deadline", ActionSpec{Type: crmactions.TypeCallWebhook}, crmactions.Retryable{Err: context.DeadlineExceeded}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run, calls := flaky(1, c.err)
			_, attempts, err := e.executeWithRetry(context.Background(), c.step, false, run)
			assert.Error(t, err)
			assert.Equal(t, 1, attempts)
			assert.Equal(t, 1, *calls)
		})
	}

	run, calls := flaky(1, crmactions.Retryable{Err: errors.New("db blip")})
	_, _, err := e.executeWithRetry(context.Background(), ActionSpec{Type: crmactions.TypeAddTags}, true, run)
	assert.Error(t, err)
	assert.Equal(t, 1, *calls, "a dry run is not retried")
}
