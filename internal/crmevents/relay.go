package crmevents

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/zerodha/logf"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// Relay defaults.
const (
	DefaultBatchSize = 500
	// DefaultInterval is the outbox poll when LISTEN/NOTIFY is unavailable.
	DefaultInterval = time.Second
	// DefaultFallbackInterval is the outbox poll while the relay is
	// listening. A notification wakes it straight away, so this only
	// catches a notification lost while the listener reconnected.
	DefaultFallbackInterval = 15 * time.Second
	DefaultRetention        = 7 * 24 * time.Hour
	defaultPruneEvery       = time.Hour

	// DefaultWorkers bounds how many delivery lanes run at once.
	DefaultWorkers = 8
	// DefaultLaneSize is how many deliveries for one sink/target a worker
	// takes at a time.
	DefaultLaneSize = 25
	// DefaultDeliveryTimeout caps one delivery attempt.
	DefaultDeliveryTimeout = 30 * time.Second
	// DefaultMaxAttempts is how many attempts a delivery gets before it is
	// parked. With the default backoff that is a little under four hours.
	DefaultMaxAttempts = 12
	DefaultRetryBase   = 10 * time.Second
	DefaultRetryMax    = time.Hour
	// DefaultLanePause is how long the rest of a lane waits after one of its
	// deliveries failed, so a dead endpoint costs one attempt per pause
	// rather than a timeout per queued event.
	DefaultLanePause = 5 * time.Second
)

// Relay drains the outbox and delivers each event to its sinks.
//
// It works in two steps (code review COR-05):
//
//  1. ProcessBatch claims unpublished outbox rows with FOR UPDATE SKIP LOCKED
//     and, in that one transaction, runs the transactional sinks (the
//     activity timeline), records one pending crm_event_deliveries row per
//     other sink and per subscribed webhook, and marks the rows published. No
//     side effect leaves the database before that transaction commits, so a
//     failed commit replays nothing.
//  2. A bounded pool of delivery workers (COR-19, SEC-33) then works the
//     pending deliveries in lanes, one lane per sink and target, oldest first.
//     Each delivery is retried with exponential backoff and parked, with its
//     error, after MaxAttempts. A slow or failing endpoint occupies at most
//     one worker and never delays another target.
//
// Several replicas may run a relay at once: outbox rows are claimed with
// SKIP LOCKED and delivery lanes are leased, so an event is expanded once and
// each delivery is attempted by one worker at a time. Delivery is at least
// once; every sink is idempotent on the event id.
//
// The relay is woken by Postgres LISTEN/NOTIFY (PublishTx notifies inside the
// publishing transaction), with a slow fallback poll (COR-38).
type Relay struct {
	DB    *gorm.DB
	Log   logf.Logger
	Sinks []Sink

	// BatchSize caps how many events one pass claims.
	BatchSize int
	// Interval is how long to wait after an empty pass when the relay is
	// not listening for notifications.
	Interval time.Duration
	// FallbackInterval is how long to wait after an empty pass while the
	// relay is listening for notifications.
	FallbackInterval time.Duration
	// Retention is how long published rows are kept before pruning.
	Retention time.Duration

	// Workers bounds concurrent delivery lanes.
	Workers int
	// LaneSize is how many deliveries one lane claims at a time.
	LaneSize int
	// DeliveryTimeout caps one attempt.
	DeliveryTimeout time.Duration
	// MaxAttempts is how many attempts a delivery gets before it is parked.
	MaxAttempts int
	// RetryBase is the delay after the first failure; it doubles after each
	// further failure, up to RetryMax.
	RetryBase time.Duration
	RetryMax  time.Duration
	// LanePause is how long the rest of a lane waits after a failure.
	LanePause time.Duration

	// beforeCommit runs at the end of the claiming transaction. Tests use it
	// to simulate a failed commit.
	beforeCommit func(tx *gorm.DB) error

	deliveryWake chan struct{}
	listening    atomic.Bool
	defaultsOnce sync.Once
}

// Run drains the outbox and works deliveries until the context is cancelled.
func (r *Relay) Run(ctx context.Context) {
	r.applyDefaults()
	r.deliveryWake = make(chan struct{}, 1)
	outboxWake := make(chan struct{}, 1)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		r.listen(ctx, outboxWake)
	}()
	go func() {
		defer wg.Done()
		r.runDeliveries(ctx)
	}()
	defer wg.Wait()

	prune := time.NewTicker(defaultPruneEvery)
	defer prune.Stop()

	// Prune once at startup so a long downtime does not leave the table
	// holding weeks of published rows until the first tick.
	r.Prune(ctx)

	for {
		n, err := r.ProcessBatch(ctx)
		if err != nil && ctx.Err() == nil {
			r.Log.Error("CRM event relay batch failed", "error", err)
		}

		// A full batch means there is probably more waiting; keep going
		// without sleeping. Anything less means the outbox is drained.
		if n >= r.BatchSize && err == nil {
			select {
			case <-ctx.Done():
				r.Log.Info("CRM event relay stopped")
				return
			default:
				continue
			}
		}

		interval := r.Interval
		if r.listening.Load() {
			interval = r.FallbackInterval
		}

		select {
		case <-ctx.Done():
			r.Log.Info("CRM event relay stopped")
			return
		case <-prune.C:
			r.Prune(ctx)
		case <-outboxWake:
		case <-time.After(interval):
		}
	}
}

func (r *Relay) applyDefaults() {
	r.defaultsOnce.Do(func() {
		if r.BatchSize <= 0 {
			r.BatchSize = DefaultBatchSize
		}
		if r.Interval <= 0 {
			r.Interval = DefaultInterval
		}
		if r.FallbackInterval <= 0 {
			r.FallbackInterval = DefaultFallbackInterval
		}
		if r.Retention <= 0 {
			r.Retention = DefaultRetention
		}
		if r.Workers <= 0 {
			r.Workers = DefaultWorkers
		}
		if r.LaneSize <= 0 {
			r.LaneSize = DefaultLaneSize
		}
		if r.DeliveryTimeout <= 0 {
			r.DeliveryTimeout = DefaultDeliveryTimeout
		}
		if r.MaxAttempts <= 0 {
			r.MaxAttempts = DefaultMaxAttempts
		}
		if r.RetryBase <= 0 {
			r.RetryBase = DefaultRetryBase
		}
		if r.RetryMax <= 0 {
			r.RetryMax = DefaultRetryMax
		}
		if r.LanePause <= 0 {
			r.LanePause = DefaultLanePause
		}
	})
}

// quiet returns a session that does not log its SQL. The relay polls on every
// replica, and logging each poll at debug level filled the dev log with one
// identical query a second (COR-38). Errors are still returned and logged by
// the relay itself.
func (r *Relay) quiet(ctx context.Context) *gorm.DB {
	return r.DB.Session(&gorm.Session{
		Logger:  r.DB.Logger.LogMode(logger.Silent),
		Context: ctx,
	})
}

// ProcessBatch claims one batch of unpublished events, expands each into its
// deliveries and marks them published. It returns how many events it claimed.
//
// Everything happens in one transaction: the transactional sinks' writes, the
// delivery rows and the published mark commit together or not at all. Nothing
// is sent anywhere until the transaction has committed, so a crash or a failed
// commit leaves the events to the next pass with no side effect to repeat.
func (r *Relay) ProcessBatch(ctx context.Context) (int, error) {
	r.applyDefaults()

	var claimed []models.CRMEventOutbox
	err := r.quiet(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(`
			SELECT * FROM crm_event_outbox
			WHERE published_at IS NULL
			ORDER BY occurred_at
			LIMIT ?
			FOR UPDATE SKIP LOCKED`, r.BatchSize).Scan(&claimed).Error; err != nil {
			return err
		}
		if len(claimed) == 0 {
			return nil
		}

		now := time.Now().UTC()
		ids := make([]uuid.UUID, 0, len(claimed))
		var deliveries []models.CRMEventDelivery
		for i := range claimed {
			ids = append(ids, claimed[i].ID)
			e := eventFromRow(claimed[i])

			for _, sink := range r.Sinks {
				if a, ok := sink.(Applier); ok && !a.Applies(e) {
					continue
				}
				switch s := sink.(type) {
				case TxSink:
					retry, err := r.handleInClaim(ctx, tx, s, e, now)
					if err != nil {
						return err
					}
					if retry != nil {
						deliveries = append(deliveries, *retry)
					}
				case TargetedSink:
					targets, err := s.Targets(ctx, e)
					if err != nil {
						return fmt.Errorf("listing %s targets for event %s: %w", s.Name(), e.ID, err)
					}
					for _, target := range targets {
						deliveries = append(deliveries, newDelivery(e, s.Name(), target, now))
					}
				default:
					deliveries = append(deliveries, newDelivery(e, sink.Name(), "", now))
				}
			}
		}

		if len(deliveries) > 0 {
			// DO NOTHING on the (event, sink, target) key: expanding an
			// event twice must not queue its deliveries twice.
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
				CreateInBatches(deliveries, 500).Error; err != nil {
				return err
			}
		}

		if err := tx.Model(&models.CRMEventOutbox{}).
			Where("id IN ?", ids).
			Update("published_at", now).Error; err != nil {
			return err
		}

		if r.beforeCommit != nil {
			return r.beforeCommit(tx)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if len(claimed) > 0 {
		r.wakeDeliveries()
	}
	return len(claimed), nil
}

// txSinkSavepoint isolates one transactional sink's write, so its failure can
// be undone without aborting the whole claim.
const txSinkSavepoint = "crm_tx_sink"

// handleInClaim runs a transactional sink inside the claiming transaction.
//
// The sink's delivery row is inserted first, as a delivered marker. Its unique
// key is what keeps the write to once per event: if the row already exists the
// sink has already run and is skipped. If the sink fails, its write and the
// marker are rolled back to a savepoint and a pending delivery is returned for
// the caller to queue, so the failure is retried rather than lost.
func (r *Relay) handleInClaim(ctx context.Context, tx *gorm.DB, s TxSink, e Event, now time.Time) (*models.CRMEventDelivery, error) {
	if err := tx.SavePoint(txSinkSavepoint).Error; err != nil {
		return nil, err
	}

	marker := newDelivery(e, s.Name(), "", now)
	marker.Status = models.DeliveryDelivered
	marker.Attempts = 1
	marker.DeliveredAt = &now
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&marker)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, nil
	}

	sinkErr := s.HandleTx(ctx, tx, e)
	if sinkErr == nil {
		return nil, nil
	}
	if err := tx.RollbackTo(txSinkSavepoint).Error; err != nil {
		return nil, err
	}

	r.Log.Warn("CRM event sink failed in the claiming transaction; will retry",
		"sink", s.Name(), "event_type", e.Type, "event_id", e.ID, "error", sinkErr)
	retry := newDelivery(e, s.Name(), "", now)
	retry.Attempts = 1
	retry.LastError = sinkErr.Error()
	retry.NextAttemptAt = now.Add(r.backoff(1))
	return &retry, nil
}

func newDelivery(e Event, sink, target string, now time.Time) models.CRMEventDelivery {
	occurred := e.OccurredAt
	if occurred.IsZero() {
		occurred = now
	}
	return models.CRMEventDelivery{
		ID:             uuid.New(),
		EventID:        e.ID,
		OrganizationID: e.OrgID,
		Sink:           sink,
		Target:         target,
		Status:         models.DeliveryPending,
		NextAttemptAt:  now,
		OccurredAt:     occurred,
	}
}

func (r *Relay) wakeDeliveries() {
	if r.deliveryWake == nil {
		return
	}
	select {
	case r.deliveryWake <- struct{}{}:
	default:
	}
}

// pendingDeliveriesExist is the condition that keeps an event in the outbox:
// its deliveries still need the payload.
const pendingDeliveriesExist = `EXISTS (
	SELECT 1 FROM crm_event_deliveries d
	WHERE d.event_id = crm_event_outbox.id AND d.status = 'pending')`

// Prune deletes published events past the retention window, with their
// delivery records. An event with a delivery still pending is kept whatever
// its age, because the delivery needs its payload.
func (r *Relay) Prune(ctx context.Context) {
	r.applyDefaults()

	cutoff := time.Now().UTC().Add(-r.Retention)
	var pruned int64
	err := r.quiet(ctx).Transaction(func(tx *gorm.DB) error {
		expired := `SELECT id FROM crm_event_outbox
			WHERE published_at IS NOT NULL AND published_at < ? AND NOT ` + pendingDeliveriesExist
		if err := tx.Exec(`DELETE FROM crm_event_deliveries WHERE event_id IN (`+expired+`)`, cutoff).Error; err != nil {
			return err
		}
		res := tx.Exec(`DELETE FROM crm_event_outbox
			WHERE published_at IS NOT NULL AND published_at < ? AND NOT `+pendingDeliveriesExist, cutoff)
		pruned = res.RowsAffected
		return res.Error
	})
	if err != nil {
		r.Log.Error("CRM event outbox prune failed", "error", err)
		return
	}
	if pruned > 0 {
		r.Log.Info("Pruned published CRM events", "count", pruned)
	}
}
