package automation

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/shridarpatil/whatomate/internal/crmactions"
)

// DefaultRetryDelays is how long a run waits before each retry of an action
// that failed in a way that may succeed later (DUP-19). Two short retries ride
// out a database blip or a webhook receiver's restart; anything longer is an
// outage the run history should show rather than hide.
var DefaultRetryDelays = []time.Duration{2 * time.Second, 8 * time.Second}

// executeWithRetry runs one action, retrying a crmactions.Retryable failure
// with bounded backoff. It returns the output, how many attempts were made,
// and the last error.
//
// A retry must never send something twice, so it is allowed only where the
// failed attempt cannot have had its effect:
//
//   - Sending a message or template is never retried. Its failures are
//     permanent today, and a send that timed out may still have reached
//     Meta, so it is excluded by type rather than trusted to stay so.
//   - A timeout is never retried. The other side may have acted on the
//     request before we stopped waiting (a webhook receiver, a slow commit).
//   - Every other retryable failure is a database error inside the action's
//     own transaction, which rolled back, or a webhook that answered 5xx or
//     refused the connection: nothing happened, so trying again is safe.
//
// A dry run is never retried: it changes nothing worth trying again.
func (e *Engine) executeWithRetry(ctx context.Context, step ActionSpec, dryRun bool, run func() (map[string]any, error)) (map[string]any, int, error) {
	delays := e.RetryDelays
	if delays == nil {
		delays = DefaultRetryDelays
	}

	attempts := 0
	for {
		attempts++
		output, err := run()
		if err == nil || dryRun || !retryable(step, err) || attempts > len(delays) {
			return output, attempts, err
		}

		e.log().Warn("Automation action failed, retrying", "error", err,
			"step", step.ID, "type", step.Type, "attempt", attempts)
		timer := time.NewTimer(delays[attempts-1])
		select {
		case <-ctx.Done():
			timer.Stop()
			return output, attempts, err
		case <-timer.C:
		}
	}
}

// retryable decides whether a failed action may be tried again.
func retryable(step ActionSpec, err error) bool {
	switch step.Type {
	case crmactions.TypeSendMessage, crmactions.TypeSendTemplate:
		return false
	}
	if !crmactions.IsRetryable(err) || crmactions.IsPermanent(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	return true
}
