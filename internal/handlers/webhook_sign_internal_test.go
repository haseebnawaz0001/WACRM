package handlers

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// testWebhookSecret signs deliveries in the internal webhook tests; every
// webhook must now carry a valid X-Hub-Signature-256 (SEC-01).
const testWebhookSecret = "webhook-test-app-secret"

func signTestWebhook(ctx *fasthttp.RequestCtx, body []byte) {
	mac := hmac.New(sha256.New, []byte(testWebhookSecret))
	mac.Write(body)
	ctx.Request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
}

// The webhook pool runs one key's tasks in submission order, never more than
// webhookWorkers at once, and keeps going after a task panics.
func TestWebhookPool_OrderAndBound(t *testing.T) {
	a := &App{Log: testutil.NopLogger()}

	var mu sync.Mutex
	var order []int
	for i := 0; i < 50; i++ {
		a.runWebhookTask("phone|customer", func() {
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
		})
	}
	a.runWebhookTask("phone|other", func() { panic("boom") })

	var running, peak atomic.Int32
	for i := 0; i < 200; i++ {
		a.runWebhookTask("k"+string(rune(i)), func() {
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			running.Add(-1)
		})
	}
	a.WaitForBackgroundTasks()

	require.Len(t, order, 50)
	for i, v := range order {
		assert.Equal(t, i, v, "tasks for one key must run in order")
	}
	assert.LessOrEqual(t, int(peak.Load()), webhookWorkers)
}
