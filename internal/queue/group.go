package queue

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Logger is the subset of a structured logger the group consumer needs.
// logf.Logger satisfies it, and so does automation.Logger.
type Logger interface {
	Info(msg string, fields ...any)
	Warn(msg string, fields ...any)
	Error(msg string, fields ...any)
}

// MessageHandler handles one stream entry. Returning nil acknowledges the
// entry; returning an error leaves it pending so a later reclaim retries it.
type MessageHandler func(ctx context.Context, msg redis.XMessage) error

// GroupConsumer reads a Redis stream through a consumer group and keeps
// reclaiming entries that were delivered but never acknowledged.
//
// Reclaiming runs on a timer, not just once at startup. An entry whose handler
// failed on a running consumer, or whose consumer died, is picked up again
// after MinIdle without waiting for a restart (review COR-03 item 4, COR-36).
//
// Delivery is at least once. A handler must tolerate seeing the same entry
// twice: a consumer can die after its side effect and before its ack.
//
// The campaign worker uses this. The automation consumer has the same loop
// written out by hand and can move onto this helper.
type GroupConsumer struct {
	Client *redis.Client
	Stream string
	Group  string
	// Name identifies this consumer inside the group. Two live consumers
	// sharing a name would see each other's pending entries as their own.
	Name string
	Log  Logger

	// Count bounds how many new entries one read takes. Default 1.
	Count int64
	// Block is how long a read waits for new entries. Default 5s.
	Block time.Duration
	// MinIdle is how long an entry must sit unacknowledged before another
	// consumer may take it over. It must be longer than the slowest handler,
	// or a slow entry is handed to a second consumer while still running.
	// Default 5m.
	MinIdle time.Duration
	// ReclaimEvery is how often pending entries are checked. Default 1m.
	ReclaimEvery time.Duration
	// MaxDeliveries acknowledges an entry after it has been delivered this
	// many times and still fails, so one poisoned entry is not retried for
	// ever. Zero means never give up.
	MaxDeliveries int64
}

func (g *GroupConsumer) count() int64 {
	if g.Count > 0 {
		return g.Count
	}
	return 1
}

func (g *GroupConsumer) block() time.Duration {
	if g.Block > 0 {
		return g.Block
	}
	return 5 * time.Second
}

func (g *GroupConsumer) minIdle() time.Duration {
	if g.MinIdle > 0 {
		return g.MinIdle
	}
	return 5 * time.Minute
}

func (g *GroupConsumer) reclaimEvery() time.Duration {
	if g.ReclaimEvery > 0 {
		return g.ReclaimEvery
	}
	return time.Minute
}

// EnsureGroup creates the stream and the group if either is missing. It reads
// from "0", so entries written before the group existed are still delivered.
func (g *GroupConsumer) EnsureGroup(ctx context.Context) error {
	err := g.Client.XGroupCreateMkStream(ctx, g.Stream, g.Group, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return err
	}
	return nil
}

// Run consumes until ctx is cancelled. Stale pending entries are reclaimed
// first, then every ReclaimEvery while new entries are read.
func (g *GroupConsumer) Run(ctx context.Context, handle MessageHandler) error {
	var lastReclaim time.Time
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		if time.Since(lastReclaim) >= g.reclaimEvery() {
			if _, err := g.Reclaim(ctx, handle); err != nil && ctx.Err() == nil {
				g.Log.Warn("Failed to reclaim pending stream entries",
					"stream", g.Stream, "error", err)
			}
			lastReclaim = time.Now()
		}

		// Never block past the next reclaim.
		block := g.block()
		if every := g.reclaimEvery(); block > every {
			block = every
		}

		streams, err := g.Client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    g.Group,
			Consumer: g.Name,
			Streams:  []string{g.Stream, ">"},
			Count:    g.count(),
			Block:    block,
		}).Result()
		if err != nil {
			if errors.Is(err, redis.Nil) {
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			g.Log.Error("Failed to read from stream", "stream", g.Stream, "error", err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
			continue
		}

		for _, stream := range streams {
			for _, msg := range stream.Messages {
				g.dispatch(ctx, msg, handle)
			}
		}
	}
}

// Reclaim takes over every entry idle for at least MinIdle, from any consumer
// in the group including this one, and handles it. It returns how many
// entries it handled.
func (g *GroupConsumer) Reclaim(ctx context.Context, handle MessageHandler) (int, error) {
	handled := 0
	start := "0-0"
	for {
		msgs, next, err := g.Client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
			Stream:   g.Stream,
			Group:    g.Group,
			Consumer: g.Name,
			MinIdle:  g.minIdle(),
			Start:    start,
			Count:    100,
		}).Result()
		if err != nil {
			if errors.Is(err, redis.Nil) {
				return handled, nil
			}
			return handled, err
		}

		if len(msgs) > 0 {
			g.Log.Info("Reclaimed stale stream entries", "stream", g.Stream, "count", len(msgs))
		}
		for _, msg := range msgs {
			if ctx.Err() != nil {
				return handled, ctx.Err()
			}
			g.dispatch(ctx, msg, handle)
			handled++
		}

		// "0-0" means the scan reached the end of the pending list.
		if next == "" || next == "0-0" {
			return handled, nil
		}
		start = next
	}
}

// dispatch runs the handler and acknowledges the entry unless it failed.
func (g *GroupConsumer) dispatch(ctx context.Context, msg redis.XMessage, handle MessageHandler) {
	if err := handle(ctx, msg); err != nil {
		if g.MaxDeliveries > 0 && g.deliveries(ctx, msg.ID) >= g.MaxDeliveries {
			g.Log.Error("Giving up on stream entry after repeated failures",
				"stream", g.Stream, "message_id", msg.ID, "error", err)
			g.ack(ctx, msg.ID)
			return
		}
		// Left pending: the next reclaim after MinIdle retries it.
		g.Log.Error("Failed to process stream entry", "stream", g.Stream,
			"message_id", msg.ID, "error", err)
		return
	}
	g.ack(ctx, msg.ID)
}

// deliveries reports how many times an entry has been handed out.
func (g *GroupConsumer) deliveries(ctx context.Context, id string) int64 {
	pending, err := g.Client.XPendingExt(ctx, &redis.XPendingExtArgs{
		Stream: g.Stream,
		Group:  g.Group,
		Start:  id,
		End:    id,
		Count:  1,
	}).Result()
	if err != nil || len(pending) == 0 {
		return 0
	}
	return pending[0].RetryCount
}

func (g *GroupConsumer) ack(ctx context.Context, id string) {
	if err := g.Client.XAck(ctx, g.Stream, g.Group, id).Err(); err != nil {
		g.Log.Error("Failed to ACK stream entry", "stream", g.Stream, "message_id", id, "error", err)
	}
}
