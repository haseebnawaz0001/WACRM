package handlers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func createEventWebhook(t *testing.T, db *gorm.DB, orgID uuid.UUID, name, url string) models.Webhook {
	t.Helper()
	wh := models.Webhook{
		BaseModel:      models.BaseModel{ID: uuid.New()},
		OrganizationID: orgID,
		Name:           name,
		URL:            url,
		Events:         models.StringArray{"contact.created"},
		Headers:        models.JSONB{},
		IsActive:       true,
	}
	require.NoError(t, db.Create(&wh).Error)
	return wh
}

// COR-19: one slow webhook endpoint must not hold up another. Each webhook is
// its own delivery, in its own lane of the relay's worker pool, so the fast
// endpoint is delivered while the slow one is still waiting.
func TestEventRelay_SlowWebhookDoesNotBlockAnother(t *testing.T) {
	app := newTestApp(t)
	db := app.DB
	require.NoError(t, db.Exec("TRUNCATE TABLE crm_event_outbox, crm_event_deliveries").Error)
	org := testutil.CreateTestOrganization(t, db)

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()
	defer unblock()

	fastHits := make(chan http.Header, 4)
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fastHits <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer fast.Close()

	slowHook := createEventWebhook(t, db, org.ID, "slow", slow.URL)
	fastHook := createEventWebhook(t, db, org.ID, "fast", fast.URL)

	relay := app.NewEventRelay()
	relay.Interval = 50 * time.Millisecond
	relay.DeliveryTimeout = 20 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		relay.Run(ctx)
	}()
	defer func() {
		unblock()
		cancel()
		<-stopped
	}()

	event := crmevents.New(org.ID, "contact.created", crmevents.SystemActor(),
		map[string]any{"contact_phone": "+15550001111"})
	require.NoError(t, crmevents.PublishTx(db, event))

	select {
	case headers := <-fastHits:
		assert.Equal(t, event.ID.String(), headers.Get("X-Event-ID"))
		assert.Equal(t, event.ID.String(), headers.Get("Idempotency-Key"))
		assert.NotEmpty(t, headers.Get("X-Delivery-ID"))
		assert.Equal(t, "1", headers.Get("X-Delivery-Attempt"))
	case <-time.After(10 * time.Second):
		t.Fatal("the fast webhook was not delivered while the slow one was in flight")
	}

	deliveryLog := func(hook models.Webhook) *models.WebhookDelivery {
		var rows []models.WebhookDelivery
		require.NoError(t, db.Where("webhook_id = ? AND event_id = ?", hook.ID, event.ID).Find(&rows).Error)
		if len(rows) == 0 {
			return nil
		}
		require.Len(t, rows, 1, "one delivery log row per webhook and event")
		return &rows[0]
	}

	testutil.AssertEventually(t, func() bool {
		d := deliveryLog(fastHook)
		return d != nil && d.Success
	}, 5*time.Second, "the fast delivery should be logged as a success")
	assert.Nil(t, deliveryLog(slowHook), "the slow delivery is still in flight")

	unblock()
	testutil.AssertEventually(t, func() bool {
		d := deliveryLog(slowHook)
		return d != nil && d.Success
	}, 10*time.Second, "the slow delivery completes once its endpoint answers")

	var deliveries []models.CRMEventDelivery
	require.NoError(t, db.Where("event_id = ? AND sink = ?", event.ID, "webhook").Find(&deliveries).Error)
	require.Len(t, deliveries, 2, "each webhook gets its own delivery")

	// The relay settles its own record just after the webhook log is written.
	testutil.AssertEventually(t, func() bool {
		var delivered int64
		require.NoError(t, db.Model(&models.CRMEventDelivery{}).
			Where("event_id = ? AND sink = ? AND status = ?", event.ID, "webhook", models.DeliveryDelivered).
			Count(&delivered).Error)
		return delivered == 2
	}, 5*time.Second, "both webhook deliveries should be settled as delivered")
}

// A failed attempt is retried by the relay, and the delivery log keeps one row
// for the delivery with the attempt count, rather than one row per try.
func TestEventRelay_FailedWebhookIsRetriedUnderOneLogRow(t *testing.T) {
	app := newTestApp(t)
	db := app.DB
	require.NoError(t, db.Exec("TRUNCATE TABLE crm_event_outbox, crm_event_deliveries").Error)
	org := testutil.CreateTestOrganization(t, db)

	var (
		mu          sync.Mutex
		calls       int
		deliveryIDs []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		deliveryIDs = append(deliveryIDs, r.Header.Get("X-Delivery-ID"))
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	hook := createEventWebhook(t, db, org.ID, "flaky", server.URL)

	relay := app.NewEventRelay()
	relay.RetryBase = time.Millisecond
	relay.RetryMax = 5 * time.Millisecond
	relay.LanePause = time.Millisecond

	event := crmevents.New(org.ID, "contact.created", crmevents.SystemActor(), map[string]any{})
	require.NoError(t, crmevents.PublishTx(db, event))

	ctx := context.Background()
	_, err := relay.ProcessBatch(ctx)
	require.NoError(t, err)
	testutil.AssertEventually(t, func() bool {
		_, err := relay.DeliverDue(ctx)
		require.NoError(t, err)
		mu.Lock()
		defer mu.Unlock()
		return calls >= 2
	}, 5*time.Second, "the webhook should be retried")

	var rows []models.WebhookDelivery
	require.NoError(t, db.Where("webhook_id = ? AND event_id = ?", hook.ID, event.ID).Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].Success)
	assert.Equal(t, 2, rows[0].Attempts)
	assert.Empty(t, rows[0].Error)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, deliveryIDs, 2)
	assert.Equal(t, deliveryIDs[0], deliveryIDs[1], "a retry carries the same delivery id")
	assert.Equal(t, rows[0].ID.String(), deliveryIDs[0])
}
