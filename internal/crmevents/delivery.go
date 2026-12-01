package crmevents

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
)

// lane is a run of pending deliveries for one sink and target, leased to one
// worker and delivered oldest first.
type lane struct {
	key    string
	sink   Sink
	target string
	items  []models.CRMEventDelivery
}

func laneKey(sink, target string) string { return sink + "\x00" + target }

func (r *Relay) sinksByName() (map[string]Sink, []string) {
	byName := make(map[string]Sink, len(r.Sinks))
	names := make([]string, 0, len(r.Sinks))
	for _, s := range r.Sinks {
		byName[s.Name()] = s
		names = append(names, s.Name())
	}
	return byName, names
}

// lease is how long a claimed lane stays invisible to other workers. It covers
// every delivery in the lane timing out, so a lane is only reclaimed early if
// the worker holding it died.
func (r *Relay) lease() time.Duration {
	return time.Duration(r.LaneSize)*r.DeliveryTimeout + 30*time.Second
}

// backoff is the delay before attempt n+1 after n failed attempts: RetryBase
// doubled per failure, capped at RetryMax, with ±10% jitter so deliveries
// that failed together do not all retry in the same instant.
func (r *Relay) backoff(failures int) time.Duration {
	d := r.RetryBase
	for i := 1; i < failures && d < r.RetryMax; i++ {
		d *= 2
	}
	if d > r.RetryMax {
		d = r.RetryMax
	}
	if spread := int64(d / 5); spread > 0 {
		d += time.Duration(rand.Int64N(spread)) - d/10
	}
	return d
}

// claimLanes leases up to max lanes that have due deliveries, skipping lanes
// this process is already working.
func (r *Relay) claimLanes(ctx context.Context, max int, busy map[string]bool) ([]lane, error) {
	byName, names := r.sinksByName()
	if max <= 0 || len(names) == 0 {
		return nil, nil
	}
	db := r.quiet(ctx)
	now := time.Now().UTC()

	var keys []struct {
		Sink   string
		Target string
	}
	if err := db.Raw(`
		SELECT sink, target FROM crm_event_deliveries
		WHERE status = 'pending' AND next_attempt_at <= ? AND sink IN ?
		GROUP BY sink, target
		ORDER BY MIN(occurred_at)
		LIMIT ?`, now, names, max+len(busy)).Scan(&keys).Error; err != nil {
		return nil, err
	}

	var lanes []lane
	for _, k := range keys {
		if len(lanes) >= max {
			break
		}
		key := laneKey(k.Sink, k.Target)
		if busy[key] {
			continue
		}
		// The UPDATE re-checks status and due time on each row it locks,
		// and SKIP LOCKED passes over rows another worker is leasing, so
		// two replicas cannot lease the same delivery.
		var items []models.CRMEventDelivery
		if err := db.Raw(`
			UPDATE crm_event_deliveries SET next_attempt_at = ?, updated_at = ?
			WHERE id IN (
				SELECT id FROM crm_event_deliveries
				WHERE status = 'pending' AND sink = ? AND target = ? AND next_attempt_at <= ?
				ORDER BY occurred_at, id
				LIMIT ?
				FOR UPDATE SKIP LOCKED)
			RETURNING *`, now.Add(r.lease()), now, k.Sink, k.Target, now, r.LaneSize).
			Scan(&items).Error; err != nil {
			return lanes, err
		}
		if len(items) == 0 {
			continue
		}
		sort.Slice(items, func(i, j int) bool {
			if !items[i].OccurredAt.Equal(items[j].OccurredAt) {
				return items[i].OccurredAt.Before(items[j].OccurredAt)
			}
			return items[i].ID.String() < items[j].ID.String()
		})
		lanes = append(lanes, lane{key: key, sink: byName[k.Sink], target: k.Target, items: items})
	}
	return lanes, nil
}

// DeliverDue leases the lanes that are due now, up to Workers of them, works
// them concurrently and returns how many deliveries it attempted. Run does
// this continuously; tests and tools call it directly.
func (r *Relay) DeliverDue(ctx context.Context) (int, error) {
	r.applyDefaults()
	lanes, err := r.claimLanes(ctx, r.Workers, nil)

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		total int
	)
	for _, l := range lanes {
		wg.Add(1)
		go func(l lane) {
			defer wg.Done()
			n := r.runLane(ctx, l)
			mu.Lock()
			total += n
			mu.Unlock()
		}(l)
	}
	wg.Wait()
	return total, err
}

// runDeliveries is the delivery dispatcher: a fixed pool of workers, each
// working one lane at a time. Only one lane per sink/target is in flight in
// this process, so one slow endpoint holds at most one worker.
func (r *Relay) runDeliveries(ctx context.Context) {
	jobs := make(chan lane, r.Workers)
	done := make(chan string, r.Workers)

	var workers sync.WaitGroup
	for i := 0; i < r.Workers; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for l := range jobs {
				r.runLane(ctx, l)
				done <- l.key
			}
		}()
	}
	defer func() {
		close(jobs)
		workers.Wait()
	}()

	busy := map[string]bool{}
	for {
		free := r.Workers - len(busy)
		saturated := free == 0
		if free > 0 && ctx.Err() == nil {
			lanes, err := r.claimLanes(ctx, free, busy)
			if err != nil && ctx.Err() == nil {
				r.Log.Error("CRM event delivery claim failed", "error", err)
			}
			for _, l := range lanes {
				busy[l.key] = true
				jobs <- l
			}
			saturated = len(lanes) == free
		}

		var wait <-chan time.Time
		if !saturated {
			wait = time.After(r.untilNextDue(ctx))
		}

		select {
		case <-ctx.Done():
			// Let the workers release what they hold before returning.
			for len(busy) > 0 {
				delete(busy, <-done)
			}
			return
		case key := <-done:
			delete(busy, key)
		case <-r.deliveryWake:
		case <-wait:
		}
	}
}

// untilNextDue returns how long to sleep before the next pending delivery is
// due, bounded by the fallback poll so deliveries queued by another replica
// are still picked up.
func (r *Relay) untilNextDue(ctx context.Context) time.Duration {
	wait := r.Interval
	if r.listening.Load() {
		wait = r.FallbackInterval
	}
	_, names := r.sinksByName()
	if len(names) == 0 {
		return wait
	}
	var next sql.NullTime
	if err := r.quiet(ctx).Raw(`
		SELECT MIN(next_attempt_at) FROM crm_event_deliveries
		WHERE status = 'pending' AND sink IN ?`, names).Row().Scan(&next); err != nil || !next.Valid {
		return wait
	}
	// Something already due that was not claimed belongs to a lane this
	// process is working; finishing that lane wakes the loop, so there is
	// no point polling for it.
	if d := time.Until(next.Time); d > 0 && d < wait {
		wait = d
	}
	return wait
}

// runLane delivers a lane's deliveries in order and returns how many it
// attempted.
//
// After a failure the rest of the lane is released with a short pause rather
// than attempted: if the endpoint is down, every one of them would wait out the
// same timeout. The failed delivery backs off on its own schedule, so a single
// poison event does not hold the lane behind it.
func (r *Relay) runLane(ctx context.Context, l lane) int {
	ids := make([]uuid.UUID, 0, len(l.items))
	for _, d := range l.items {
		ids = append(ids, d.EventID)
	}
	var rows []models.CRMEventOutbox
	if err := r.quiet(ctx).Where("id IN ?", ids).Find(&rows).Error; err != nil {
		r.Log.Error("CRM event delivery could not load events", "sink", l.sink.Name(), "error", err)
		r.release(l.items, time.Now().UTC().Add(r.LanePause))
		return 0
	}
	events := make(map[uuid.UUID]Event, len(rows))
	for i := range rows {
		events[rows[i].ID] = eventFromRow(rows[i])
	}

	var delivered []uuid.UUID
	attempted := 0
	for i, d := range l.items {
		if ctx.Err() != nil {
			r.release(l.items[i:], time.Now().UTC())
			break
		}
		e, ok := events[d.EventID]
		if !ok {
			r.settle(d, models.DeliveryCancelled, "event is no longer in the outbox")
			continue
		}

		attempted++
		marked, err := r.attempt(ctx, l, e, d)
		switch {
		case err == nil:
			if !marked {
				delivered = append(delivered, d.ID)
			}
		case errors.Is(err, ErrSkipDelivery):
			r.settle(d, models.DeliveryCancelled, err.Error())
		case ctx.Err() != nil:
			// Shutting down: this attempt was cut short, not failed.
			r.release(l.items[i:], time.Now().UTC())
			r.markDelivered(delivered)
			return attempted
		default:
			r.fail(l, d, err)
			r.release(l.items[i+1:], time.Now().UTC().Add(r.LanePause))
			r.markDelivered(delivered)
			return attempted
		}
	}
	r.markDelivered(delivered)
	return attempted
}

// attempt makes one delivery attempt. marked reports whether the attempt has
// already recorded its own success, which transactional sinks do in the same
// transaction as their write.
func (r *Relay) attempt(ctx context.Context, l lane, e Event, d models.CRMEventDelivery) (marked bool, err error) {
	actx, cancel := context.WithTimeout(ctx, r.DeliveryTimeout)
	defer cancel()
	number := d.Attempts + 1

	switch s := l.sink.(type) {
	case TxSink:
		err := r.quiet(actx).Transaction(func(tx *gorm.DB) error {
			now := time.Now().UTC()
			res := tx.Model(&models.CRMEventDelivery{}).
				Where("id = ? AND status = ?", d.ID, models.DeliveryPending).
				Updates(map[string]any{
					"status":       models.DeliveryDelivered,
					"attempts":     number,
					"delivered_at": now,
					"last_error":   "",
					"updated_at":   now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				// Already settled elsewhere; writing again would
				// duplicate the row.
				return nil
			}
			return s.HandleTx(actx, tx, e)
		})
		return true, err
	case TargetedSink:
		return false, s.DeliverTo(actx, e, l.target, Attempt{
			DeliveryID: d.ID,
			Number:     number,
			Final:      number >= r.MaxAttempts,
		})
	default:
		return false, l.sink.Handle(actx, e)
	}
}

// background is a context for bookkeeping that must outlive a cancelled run:
// recording what happened is what lets the next run carry on correctly.
func background() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}

func (r *Relay) markDelivered(ids []uuid.UUID) {
	if len(ids) == 0 {
		return
	}
	ctx, cancel := background()
	defer cancel()
	now := time.Now().UTC()
	if err := r.quiet(ctx).Model(&models.CRMEventDelivery{}).
		Where("id IN ? AND status = ?", ids, models.DeliveryPending).
		Updates(map[string]any{
			"status":       models.DeliveryDelivered,
			"attempts":     gorm.Expr("attempts + 1"),
			"delivered_at": now,
			"last_error":   "",
			"updated_at":   now,
		}).Error; err != nil {
		// The lease runs out and they are sent again, which every sink
		// tolerates; logging is all that is left to do.
		r.Log.Error("CRM event delivery could not record success", "count", len(ids), "error", err)
	}
}

// fail records a failed attempt: a retry after backoff, or parked once the
// delivery has used all its attempts.
func (r *Relay) fail(l lane, d models.CRMEventDelivery, cause error) {
	ctx, cancel := background()
	defer cancel()
	now := time.Now().UTC()
	number := d.Attempts + 1
	updates := map[string]any{
		"attempts":   number,
		"last_error": cause.Error(),
		"updated_at": now,
	}

	parked := number >= r.MaxAttempts
	if parked {
		updates["status"] = models.DeliveryParked
		r.Log.Error("CRM event delivery parked after its last attempt",
			"sink", l.sink.Name(), "target", l.target, "event_id", d.EventID,
			"attempts", number, "error", cause)
	} else {
		updates["next_attempt_at"] = now.Add(r.backoff(number))
		r.Log.Warn("CRM event delivery failed; will retry",
			"sink", l.sink.Name(), "target", l.target, "event_id", d.EventID,
			"attempt", number, "error", cause)
	}

	err := r.quiet(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.CRMEventDelivery{}).
			Where("id = ? AND status = ?", d.ID, models.DeliveryPending).
			Updates(updates).Error; err != nil {
			return err
		}
		if !parked {
			return nil
		}
		// Surface the parked delivery on the event too, where anyone
		// looking at the outbox will see it.
		label := l.sink.Name()
		if l.target != "" {
			label += "[" + l.target + "]"
		}
		return tx.Model(&models.CRMEventOutbox{}).Where("id = ?", d.EventID).
			Updates(map[string]any{
				"attempts":   gorm.Expr("attempts + 1"),
				"last_error": label + ": " + cause.Error(),
			}).Error
	})
	if err != nil {
		r.Log.Error("CRM event delivery could not record a failure", "delivery_id", d.ID, "error", err)
	}
}

// settle closes a delivery without delivering it.
func (r *Relay) settle(d models.CRMEventDelivery, status, reason string) {
	ctx, cancel := background()
	defer cancel()
	if err := r.quiet(ctx).Model(&models.CRMEventDelivery{}).
		Where("id = ? AND status = ?", d.ID, models.DeliveryPending).
		Updates(map[string]any{
			"status":     status,
			"last_error": reason,
			"updated_at": time.Now().UTC(),
		}).Error; err != nil {
		r.Log.Error("CRM event delivery could not be settled", "delivery_id", d.ID, "error", err)
	}
}

// release hands deliveries back without counting an attempt, due at the given
// time.
func (r *Relay) release(items []models.CRMEventDelivery, at time.Time) {
	if len(items) == 0 {
		return
	}
	ids := make([]uuid.UUID, 0, len(items))
	for _, d := range items {
		ids = append(ids, d.ID)
	}
	ctx, cancel := background()
	defer cancel()
	if err := r.quiet(ctx).Model(&models.CRMEventDelivery{}).
		Where("id IN ? AND status = ?", ids, models.DeliveryPending).
		Updates(map[string]any{"next_attempt_at": at, "updated_at": time.Now().UTC()}).Error; err != nil {
		// The lease expires on its own; this only made them due sooner.
		r.Log.Warn("CRM event delivery could not release a lane", "count", len(ids), "error", err)
	}
}
