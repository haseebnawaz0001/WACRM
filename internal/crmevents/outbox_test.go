package crmevents_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/activity"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zerodha/logf"
	"gorm.io/gorm"
)

func testLogger() logf.Logger {
	return logf.New(logf.Opts{Level: logf.FatalLevel})
}

// recordingSink captures the events it is handed, and can be told to fail
// for its first failures calls (or for ever, with failures < 0).
type recordingSink struct {
	name     string
	err      error
	failures int

	mu     sync.Mutex
	calls  int
	events []crmevents.Event
}

func (s *recordingSink) Name() string { return s.name }

func (s *recordingSink) Handle(_ context.Context, e crmevents.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil && (s.failures < 0 || s.calls <= s.failures) {
		return s.err
	}
	s.events = append(s.events, e)
	return nil
}

func (s *recordingSink) delivered() []crmevents.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]crmevents.Event(nil), s.events...)
}

func (s *recordingSink) attempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// freshOutbox empties the outbox and its deliveries for one test.
// SetupTestDB truncates once per package rather than per test, and the relay
// drains every organization by design, so leftover rows from an earlier test
// would otherwise be picked up.
func freshOutbox(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec("TRUNCATE TABLE crm_event_outbox, crm_event_deliveries").Error)
}

// newRelay builds a relay with retries fast enough to drain in a test.
func newRelay(db *gorm.DB, sinks ...crmevents.Sink) *crmevents.Relay {
	return &crmevents.Relay{
		DB: db, Log: testLogger(), Sinks: sinks, BatchSize: 100,
		MaxAttempts: 3,
		RetryBase:   time.Millisecond,
		RetryMax:    5 * time.Millisecond,
		LanePause:   time.Millisecond,
	}
}

// drain claims every unpublished event and then works deliveries until none
// is pending, retries included.
func drain(t *testing.T, db *gorm.DB, r *crmevents.Relay) {
	t.Helper()
	ctx := context.Background()
	for {
		n, err := r.ProcessBatch(ctx)
		require.NoError(t, err)
		if n == 0 {
			break
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, err := r.DeliverDue(ctx)
		require.NoError(t, err)
		var pending int64
		require.NoError(t, db.Model(&models.CRMEventDelivery{}).
			Where("status = ?", models.DeliveryPending).Count(&pending).Error)
		if pending == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("deliveries did not drain")
}

func deliveryFor(t *testing.T, db *gorm.DB, eventID uuid.UUID, sink string) models.CRMEventDelivery {
	t.Helper()
	var d models.CRMEventDelivery
	require.NoError(t, db.Where("event_id = ? AND sink = ?", eventID, sink).First(&d).Error)
	return d
}

func contactEvent(orgID, contactID uuid.UUID) crmevents.Event {
	return crmevents.New(orgID, "contact.created", crmevents.SystemActor(), map[string]any{
		"contact_phone": "+15550001111",
	}).ForContact(contactID)
}

// --- PublishTx ---


// The whole point of the outbox: the event must commit with the change that
// caused it, and disappear with it on rollback.
func TestPublishTx_RollsBackWithTheChange(t *testing.T) {
	db := testutil.SetupTestDB(t)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	sentinel := errors.New("business rule failed")
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.Contact{}).Where("id = ?", contact.ID).
			Update("profile_name", "Renamed").Error; err != nil {
			return err
		}
		if err := crmevents.PublishTx(tx, contactEvent(org.ID, contact.ID)); err != nil {
			return err
		}
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)

	var events int64
	require.NoError(t, db.Model(&models.CRMEventOutbox{}).
		Where("organization_id = ?", org.ID).Count(&events).Error)
	assert.Zero(t, events, "event must not survive a rolled-back transaction")

	var reloaded models.Contact
	require.NoError(t, db.First(&reloaded, "id = ?", contact.ID).Error)
	assert.NotEqual(t, "Renamed", reloaded.ProfileName, "the change itself must have rolled back too")
}

func TestPublishTx_CommitsWithTheChange(t *testing.T) {
	db := testutil.SetupTestDB(t)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return crmevents.PublishTx(tx, contactEvent(org.ID, contact.ID))
	}))

	var row models.CRMEventOutbox
	require.NoError(t, db.Where("organization_id = ?", org.ID).First(&row).Error)
	assert.Equal(t, "contact.created", row.Type)
	assert.Equal(t, crmevents.ActorSystem, row.ActorType)
	require.NotNil(t, row.ContactID)
	assert.Equal(t, contact.ID, *row.ContactID)
	assert.Equal(t, crmevents.SubjectContact, row.SubjectType)
	assert.Nil(t, row.PublishedAt, "a fresh event is unpublished")
	assert.Equal(t, "+15550001111", row.Data["contact_phone"])
}

func TestPublishTx_RejectsUnknownEventType(t *testing.T) {
	db := testutil.SetupTestDB(t)
	org := testutil.CreateTestOrganization(t, db)

	err := crmevents.PublishTx(db, crmevents.New(org.ID, "contact.teleported", crmevents.SystemActor(), nil))
	require.ErrorIs(t, err, crmevents.ErrUnknownEventType)

	var count int64
	require.NoError(t, db.Model(&models.CRMEventOutbox{}).
		Where("organization_id = ?", org.ID).Count(&count).Error)
	assert.Zero(t, count)
}

func TestPublishTx_RejectsMissingOrganization(t *testing.T) {
	db := testutil.SetupTestDB(t)

	err := crmevents.PublishTx(db, crmevents.New(uuid.Nil, "contact.created", crmevents.SystemActor(), nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no organization")
}

// --- Relay ---

// Claiming only queues deliveries: nothing reaches a sink until the claiming
// transaction has committed, and then everything does.
func TestRelay_ClaimsThenDelivers(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	require.NoError(t, crmevents.PublishTx(db, contactEvent(org.ID, contact.ID)))

	sink := &recordingSink{name: "test"}
	relay := newRelay(db, sink)
	n, err := relay.ProcessBatch(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Empty(t, sink.delivered(), "no sink runs inside the claiming transaction")

	drain(t, db, relay)

	got := sink.delivered()
	require.Len(t, got, 1)
	assert.Equal(t, "contact.created", got[0].Type)
	assert.Equal(t, org.ID, got[0].OrgID)
	require.NotNil(t, got[0].ContactID)
	assert.Equal(t, contact.ID, *got[0].ContactID)
	assert.Equal(t, "+15550001111", got[0].Data["contact_phone"])

	var row models.CRMEventOutbox
	require.NoError(t, db.First(&row, "id = ?", got[0].ID).Error)
	assert.NotNil(t, row.PublishedAt, "relayed events are marked published")

	d := deliveryFor(t, db, got[0].ID, "test")
	assert.Equal(t, models.DeliveryDelivered, d.Status)
	assert.Equal(t, 1, d.Attempts)
	assert.NotNil(t, d.DeliveredAt)
}

// A second pass must not redeliver what the first already delivered,
// otherwise every webhook subscriber would see duplicates forever.
func TestRelay_DoesNotRedeliverPublishedEvents(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	require.NoError(t, crmevents.PublishTx(db, contactEvent(org.ID, contact.ID)))

	sink := &recordingSink{name: "test"}
	relay := newRelay(db, sink)
	drain(t, db, relay)
	drain(t, db, relay)
	assert.Len(t, sink.delivered(), 1, "the event must be delivered exactly once")
}

// COR-05: a sink that fails once is retried, not lost.
func TestRelay_SinkFailingOnceIsRetriedAndDelivered(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	e := contactEvent(org.ID, contact.ID)
	require.NoError(t, crmevents.PublishTx(db, e))

	flaky := &recordingSink{name: "flaky", err: errors.New("redis blip"), failures: 1}
	drain(t, db, newRelay(db, flaky))

	assert.Equal(t, 2, flaky.attempts())
	require.Len(t, flaky.delivered(), 1, "the retry delivers the event")
	assert.Equal(t, e.ID, flaky.delivered()[0].ID)

	d := deliveryFor(t, db, e.ID, "flaky")
	assert.Equal(t, models.DeliveryDelivered, d.Status)
	assert.Equal(t, 2, d.Attempts)
	assert.Empty(t, d.LastError, "a later success clears the error")
}

// COR-05: a sink that never succeeds is parked with its error visible, and
// does not stop the other sinks from delivering.
func TestRelay_SinkFailingForeverIsParkedAndOthersStillDeliver(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	e := contactEvent(org.ID, contact.ID)
	require.NoError(t, crmevents.PublishTx(db, e))

	broken := &recordingSink{name: "broken", err: errors.New("endpoint down"), failures: -1}
	healthy := &recordingSink{name: "healthy"}
	relay := newRelay(db, broken, healthy)
	drain(t, db, relay)

	assert.Len(t, healthy.delivered(), 1, "a failing sink must not stop the others")
	assert.Equal(t, relay.MaxAttempts, broken.attempts(), "retried up to the limit, then left alone")

	d := deliveryFor(t, db, e.ID, "broken")
	assert.Equal(t, models.DeliveryParked, d.Status)
	assert.Equal(t, relay.MaxAttempts, d.Attempts)
	assert.Equal(t, "endpoint down", d.LastError)

	var row models.CRMEventOutbox
	require.NoError(t, db.First(&row, "id = ?", e.ID).Error)
	assert.Contains(t, row.LastError, "broken: endpoint down", "the parked sink shows on the event")

	// A parked delivery is not retried by later passes.
	drain(t, db, relay)
	assert.Equal(t, relay.MaxAttempts, broken.attempts())
}

// COR-05: a batch replayed after its commit failed must not duplicate the
// timeline row, and nothing may have been sent by the failed attempt.
func TestRelay_ReplayAfterFailedCommitDoesNotDuplicateActivity(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	e := contactEvent(org.ID, contact.ID)
	require.NoError(t, crmevents.PublishTx(db, e))

	stream := &recordingSink{name: "stream-like"}
	relay := newRelay(db, &crmevents.ActivitySink{DB: db, Recorder: activity.Recorder{}}, stream)

	failed := false
	crmevents.SetBeforeCommit(relay, func(*gorm.DB) error {
		if !failed {
			failed = true
			return errors.New("commit failed")
		}
		return nil
	})

	_, err := relay.ProcessBatch(context.Background())
	require.Error(t, err)
	_, err = relay.DeliverDue(context.Background())
	require.NoError(t, err)
	assert.Empty(t, stream.delivered(), "a failed claim sends nothing")

	countActivity := func() int64 {
		var n int64
		require.NoError(t, db.Model(&models.ContactActivity{}).
			Where("contact_id = ? AND type = ?", contact.ID, "contact.created").Count(&n).Error)
		return n
	}
	assert.Zero(t, countActivity(), "the timeline row rolled back with the claim")

	drain(t, db, relay)
	assert.Equal(t, int64(1), countActivity())
	assert.Len(t, stream.delivered(), 1)

	// Even if the claim is somehow replayed after it did commit (a commit
	// whose acknowledgement was lost), the per-event keys hold.
	require.NoError(t, db.Model(&models.CRMEventOutbox{}).Where("id = ?", e.ID).
		Update("published_at", nil).Error)
	drain(t, db, relay)
	assert.Equal(t, int64(1), countActivity(), "the activity row is unique per event")
	assert.Len(t, stream.delivered(), 1, "the delivery is not queued twice")
}

// failingRecorder fails its first call, then records normally.
type failingRecorder struct {
	failed bool
}

func (r *failingRecorder) Handle(tx *gorm.DB, e crmevents.Event) error {
	if !r.failed {
		r.failed = true
		return errors.New("timeline unavailable")
	}
	return activity.Recorder{}.Handle(tx, e)
}

// An activity write that fails inside the claim is rolled back to a
// savepoint, so the claim still commits, and the write is retried later.
func TestRelay_ActivityFailureInClaimIsRetried(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	e := contactEvent(org.ID, contact.ID)
	require.NoError(t, crmevents.PublishTx(db, e))

	other := &recordingSink{name: "other"}
	relay := newRelay(db, &crmevents.ActivitySink{DB: db, Recorder: &failingRecorder{}}, other)
	drain(t, db, relay)

	var n int64
	require.NoError(t, db.Model(&models.ContactActivity{}).
		Where("contact_id = ? AND type = ?", contact.ID, "contact.created").Count(&n).Error)
	assert.Equal(t, int64(1), n)
	assert.Len(t, other.delivered(), 1, "the claim committed despite the failed write")

	d := deliveryFor(t, db, e.ID, "activity")
	assert.Equal(t, models.DeliveryDelivered, d.Status)
	assert.Equal(t, 2, d.Attempts)
}

func TestRelay_DeliversInOccurredAtOrder(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	now := time.Now().UTC()
	for i, offset := range []time.Duration{-2 * time.Hour, -time.Hour, 0} {
		e := contactEvent(org.ID, contact.ID)
		e.OccurredAt = now.Add(offset)
		e.Data = map[string]any{"seq": float64(i)}
		require.NoError(t, crmevents.PublishTx(db, e))
	}

	sink := &recordingSink{name: "test"}
	drain(t, db, newRelay(db, sink))

	got := sink.delivered()
	require.Len(t, got, 3)
	for i, e := range got {
		assert.Equal(t, float64(i), e.Data["seq"], "events are delivered oldest first")
	}
}

func TestRelay_BatchSizeCapsOnePass(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	for i := 0; i < 5; i++ {
		require.NoError(t, crmevents.PublishTx(db, contactEvent(org.ID, contact.ID)))
	}

	sink := &recordingSink{name: "test"}
	relay := newRelay(db, sink)
	relay.BatchSize = 2

	n, err := relay.ProcessBatch(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	n, err = relay.ProcessBatch(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	n, err = relay.ProcessBatch(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// Rows published before deliveries were tracked (an upgrade) have no
// delivery rows, and unpublished ones are expanded like any other.
func TestRelay_UnpublishedRowsFromBeforeTheUpgradeAreDelivered(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	e := contactEvent(org.ID, contact.ID)
	// Written the way the old code wrote it: a bare row, no notify.
	require.NoError(t, db.Create(&models.CRMEventOutbox{
		ID: e.ID, OrganizationID: org.ID, Type: e.Type, ContactID: e.ContactID,
		ActorType: crmevents.ActorSystem, Data: models.JSONB{}, OccurredAt: e.OccurredAt,
	}).Error)

	sink := &recordingSink{name: "test"}
	drain(t, db, newRelay(db, sink))
	require.Len(t, sink.delivered(), 1)
	assert.Equal(t, e.ID, sink.delivered()[0].ID)
}

// --- Prune ---

func TestPrune_RemovesOnlyExpiredFinishedRows(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	// One old published, one old with a delivery still pending, one recent
	// published, one still unpublished.
	old := contactEvent(org.ID, contact.ID)
	oldPending := contactEvent(org.ID, contact.ID)
	recent := contactEvent(org.ID, contact.ID)
	pending := contactEvent(org.ID, contact.ID)
	for _, e := range []crmevents.Event{old, oldPending, recent, pending} {
		require.NoError(t, crmevents.PublishTx(db, e))
	}

	longAgo := time.Now().UTC().Add(-30 * 24 * time.Hour)
	yesterday := time.Now().UTC().Add(-24 * time.Hour)
	require.NoError(t, db.Model(&models.CRMEventOutbox{}).Where("id IN ?", []uuid.UUID{old.ID, oldPending.ID}).
		Update("published_at", longAgo).Error)
	require.NoError(t, db.Model(&models.CRMEventOutbox{}).Where("id = ?", recent.ID).
		Update("published_at", yesterday).Error)

	for _, d := range []models.CRMEventDelivery{
		{ID: uuid.New(), EventID: old.ID, OrganizationID: org.ID, Sink: "test", Status: models.DeliveryDelivered, NextAttemptAt: longAgo, OccurredAt: longAgo},
		{ID: uuid.New(), EventID: oldPending.ID, OrganizationID: org.ID, Sink: "test", Status: models.DeliveryPending, NextAttemptAt: longAgo, OccurredAt: longAgo},
	} {
		require.NoError(t, db.Create(&d).Error)
	}

	newRelay(db).Prune(context.Background())

	var remaining []models.CRMEventOutbox
	require.NoError(t, db.Where("organization_id = ?", org.ID).Find(&remaining).Error)

	ids := map[uuid.UUID]bool{}
	for _, r := range remaining {
		ids[r.ID] = true
	}
	assert.False(t, ids[old.ID], "published rows past retention are pruned")
	assert.True(t, ids[oldPending.ID], "a row with a delivery still pending is kept")
	assert.True(t, ids[recent.ID], "recently published rows are kept")
	assert.True(t, ids[pending.ID], "unpublished rows are never pruned")

	var orphaned int64
	require.NoError(t, db.Model(&models.CRMEventDelivery{}).Where("event_id = ?", old.ID).Count(&orphaned).Error)
	assert.Zero(t, orphaned, "a pruned event's deliveries go with it")
}

// --- Stream idempotency ---

// The stream sink is retried like any other, so appending the same event
// twice must leave one entry.
func TestStreamSink_AppendsAnEventOnce(t *testing.T) {
	rdb := testutil.SetupTestRedis(t)
	if rdb == nil {
		t.Skip("TEST_REDIS_URL not set")
	}
	ctx := context.Background()
	e := crmevents.New(uuid.New(), "contact.created", crmevents.SystemActor(), map[string]any{})

	sink := &crmevents.StreamSink{Redis: rdb}
	require.NoError(t, sink.Handle(ctx, e))
	require.NoError(t, sink.Handle(ctx, e))

	entries, err := rdb.XRevRangeN(ctx, crmevents.EventStreamKey, "+", "-", 50).Result()
	require.NoError(t, err)
	count := 0
	for _, entry := range entries {
		if entry.Values["event_id"] == e.ID.String() {
			count++
		}
	}
	assert.Equal(t, 1, count)
}

// --- Catalog ---

func TestCatalog_OnlyExposesEventsThatCanFire(t *testing.T) {
	events := crmevents.WebhookEventTypes()

	// Every webhook-exposed type must be a real, known event.
	for _, e := range events {
		assert.True(t, crmevents.IsKnown(e), "%s is offered to webhooks but not in the catalog", e)
	}

	assert.Contains(t, events, "contact.created")
	assert.Contains(t, events, "message.incoming")
	assert.Contains(t, events, "transfer.created")
	// Plans 03, 04, 06 and 07 shipped, so their events are now subscribable.
	assert.Contains(t, events, "conversation.status_changed")
	assert.Contains(t, events, "task.created")
	assert.Contains(t, events, "contact.merged")
	assert.Contains(t, events, "deal.created")
	assert.Contains(t, events, "deal.stage_changed")
	assert.Contains(t, events, "deal.won")
}

func TestCatalog_AutomatableIsASubsetOfKnown(t *testing.T) {
	for _, e := range crmevents.AutomatableEventTypes() {
		spec, ok := crmevents.Lookup(e)
		require.True(t, ok)
		assert.True(t, spec.Automatable)
	}
}

// --- Concurrency ---

// Running a relay on every replica is only safe because outbox rows are
// claimed with FOR UPDATE SKIP LOCKED and delivery lanes are leased. If that
// broke, every webhook subscriber would receive duplicates, so it is worth
// asserting rather than assuming.
func TestRelay_ConcurrentRelaysDeliverEachEventExactlyOnce(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	const total = 40
	for i := 0; i < total; i++ {
		require.NoError(t, crmevents.PublishTx(db, contactEvent(org.ID, contact.ID)))
	}

	sink := &recordingSink{name: "concurrent"}

	// Small batches and lanes force the two relays to interleave.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			relay := newRelay(db, sink)
			relay.BatchSize = 3
			relay.LaneSize = 2
			for {
				claimed, err := relay.ProcessBatch(context.Background())
				if err != nil {
					return
				}
				delivered, err := relay.DeliverDue(context.Background())
				if err != nil {
					return
				}
				if claimed == 0 && delivered == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()

	seen := map[uuid.UUID]int{}
	for _, e := range sink.delivered() {
		seen[e.ID]++
	}
	for id, count := range seen {
		assert.Equal(t, 1, count, "event %s was delivered %d times", id, count)
	}
	assert.Len(t, seen, total, "every event must be delivered exactly once")

	var unpublished, pending int64
	require.NoError(t, db.Model(&models.CRMEventOutbox{}).
		Where("published_at IS NULL").Count(&unpublished).Error)
	assert.Zero(t, unpublished, "the outbox must be fully drained")
	require.NoError(t, db.Model(&models.CRMEventDelivery{}).
		Where("status = ?", models.DeliveryPending).Count(&pending).Error)
	assert.Zero(t, pending, "every delivery must be settled")
}

// COR-38: a publish wakes a running relay through NOTIFY, long before its
// fallback poll would.
func TestRelay_NotifyWakesTheRelay(t *testing.T) {
	db := testutil.SetupTestDB(t)
	freshOutbox(t, db)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)

	sink := &recordingSink{name: "test"}
	relay := newRelay(db, sink)
	relay.Interval = time.Hour
	relay.FallbackInterval = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		relay.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// Let the relay finish its first pass and start listening before the
	// publish, so only the notification can deliver it.
	time.Sleep(500 * time.Millisecond)
	require.NoError(t, crmevents.PublishTx(db, contactEvent(org.ID, contact.ID)))

	deadline := time.Now().Add(5 * time.Second)
	for len(sink.delivered()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	assert.Len(t, sink.delivered(), 1, "the notification should have woken the relay")
}
