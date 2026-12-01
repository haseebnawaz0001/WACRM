package automation

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/queue"
)

// Consumer group settings.
const (
	// ConsumerGroup is shared by every replica, so each event is handled once
	// however many servers are running.
	ConsumerGroup = "automation"

	// ReadBatch bounds how many entries one read claims.
	ReadBatch = 50

	// ReadBlock is how long a read waits for new entries before looping, which
	// is also how quickly the consumer notices it has been asked to stop.
	ReadBlock = 5 * time.Second

	// ReclaimAfter is how long an entry may sit unacknowledged before another
	// consumer takes it over — the replica that had it has probably died.
	ReclaimAfter = time.Minute

	// ReclaimEvery is how often pending entries are checked for reclaiming.
	ReclaimEvery = 15 * time.Second

	// MaxDeliveries stops an entry that kills its consumer from being retried
	// for ever.
	//
	// Engine.Handle now returns rule failures instead of swallowing them, and
	// an event whose run is still marked running is left pending until that
	// run finishes or is abandoned (COR-09). With entries reclaimed after
	// ReclaimAfter, twenty deliveries span about twenty minutes, which outlasts
	// StaleRunAfter, so an abandoned run is always taken over before the
	// event is given up on.
	MaxDeliveries = 20
)

// Consumer reads the CRM event stream and runs rules against it.
type Consumer struct {
	Redis  *redis.Client
	Engine *Engine
	Log    Logger

	// Name identifies this replica inside the group. Two replicas sharing a
	// name would steal each other's pending entries.
	Name string
}

func (c *Consumer) log() Logger {
	if c.Log != nil {
		return c.Log
	}
	return slogLogger{slog.Default()}
}

// Run consumes until the context is cancelled.
//
// The read, reclaim and give-up loop is the shared queue.GroupConsumer, the
// same one the campaign worker uses (review DUP-13, COR-36), so a stuck entry
// is reclaimed the same way for both. Each event is still de-duplicated by its
// event_id through the engine's run claim, which is what makes the group's
// at-least-once delivery safe here.
func (c *Consumer) Run(ctx context.Context) error {
	if c.Redis == nil || c.Engine == nil {
		return errors.New("automation: the consumer needs Redis and an engine")
	}
	if c.Name == "" {
		c.Name = uuid.NewString()
	}

	group := &queue.GroupConsumer{
		Client:        c.Redis,
		Stream:        crmevents.EventStreamKey,
		Group:         ConsumerGroup,
		Name:          c.Name,
		Log:           c.log(),
		Count:         ReadBatch,
		Block:         ReadBlock,
		MinIdle:       ReclaimAfter,
		ReclaimEvery:  ReclaimEvery,
		MaxDeliveries: MaxDeliveries,
	}
	// "0", not "$": an event written while the server was restarting still
	// deserves its rules.
	if err := group.EnsureGroup(ctx); err != nil {
		return err
	}

	c.log().Info("Automation consumer started", "consumer", c.Name)

	err := group.Run(ctx, c.handleEntry)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// handleEntry runs one event's rules. Returning nil acknowledges the entry; an
// error leaves it pending for the group's reclaim to retry.
func (c *Consumer) handleEntry(ctx context.Context, entry redis.XMessage) error {
	payload, _ := entry.Values["payload"].(string)

	event, err := crmevents.DecodeFanout([]byte(payload))
	if err != nil {
		// An entry nothing can parse will never parse. Acknowledging it stops
		// it being redelivered for ever.
		c.log().Error("Automation could not decode an event", "error", err, "entry", entry.ID)
		return nil
	}

	if _, err := c.Engine.Handle(ctx, event); err != nil {
		return err
	}
	return nil
}
