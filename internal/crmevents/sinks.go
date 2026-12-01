package crmevents

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// Redis keys used by the relay.
const (
	// EventStreamKey is the automation engine's event stream (plan 08).
	EventStreamKey = "wacrm:crm_events"

	// EventStreamMaxLen bounds the stream so an idle consumer cannot grow
	// it without limit. Approximate trimming is much cheaper than exact.
	EventStreamMaxLen = 200000

	// WSFanoutChannel carries realtime events to every server replica.
	// Each replica relays what it receives to its own local hub, which is
	// what lets an event published by the worker reach browser clients.
	WSFanoutChannel = "wacrm:ws_fanout"
)

// Sink delivers events to one destination.
//
// The relay does not call sinks inside its claiming transaction. Claiming an
// event only records one pending delivery per sink (crm_event_deliveries); the
// delivery workers call Handle after that transaction has committed, and retry
// it with backoff until it succeeds or is parked. Handle can therefore be
// called more than once for the same event, and must be idempotent on e.ID, or
// at least harmless to repeat.
type Sink interface {
	Name() string
	Handle(ctx context.Context, e Event) error
}

// Applier is implemented by sinks that only act on some events. Events a sink
// does not apply to get no delivery row at all, which keeps the deliveries
// table to the work that actually has to happen.
type Applier interface {
	Applies(e Event) bool
}

// TxSink is a sink whose write belongs in the database. The relay runs it
// inside the claiming transaction, so the write commits or rolls back with the
// claim and a batch replayed after a failed commit cannot write it twice. If it
// fails there, it is retried later as an ordinary delivery, again inside a
// transaction that also marks the delivery done.
type TxSink interface {
	Sink
	HandleTx(ctx context.Context, tx *gorm.DB, e Event) error
}

// Attempt describes one delivery attempt to a targeted sink.
type Attempt struct {
	// DeliveryID is stable across retries of the same event to the same
	// target, so a receiver can correlate what it got with what was recorded.
	DeliveryID uuid.UUID
	// Number is 1 for the first attempt.
	Number int
	// Final is true when a failure of this attempt parks the delivery.
	Final bool
}

// TargetedSink delivers one event to several independent destinations, such
// as an organization's webhooks. Each target gets its own delivery row, its own
// retries and its own lane in the worker pool, so one slow or failing endpoint
// cannot delay or starve another.
type TargetedSink interface {
	Sink
	// Targets lists where the event has to go. It is called inside the
	// claiming transaction, so it must be fast (a cached lookup).
	Targets(ctx context.Context, e Event) ([]string, error)
	// DeliverTo makes one attempt at one target.
	DeliverTo(ctx context.Context, e Event, target string, a Attempt) error
}

// ErrSkipDelivery tells the relay that a delivery has nowhere to go any more,
// for example because its webhook was deleted. The delivery is cancelled rather
// than retried.
var ErrSkipDelivery = errors.New("crmevents: delivery no longer applies")

// envelope is the wire format for both the stream and the fan-out channel.
// event_id lets a consumer deduplicate if it sees an event twice.
type envelope struct {
	EventID     uuid.UUID      `json:"event_id"`
	Type        string         `json:"type"`
	OrgID       uuid.UUID      `json:"organization_id"`
	ContactID   *uuid.UUID     `json:"contact_id,omitempty"`
	SubjectType string         `json:"subject_type,omitempty"`
	SubjectID   *uuid.UUID     `json:"subject_id,omitempty"`
	ActorType   string         `json:"actor_type"`
	ActorID     *uuid.UUID     `json:"actor_id,omitempty"`
	ActorName   string         `json:"actor_name,omitempty"`
	Data        map[string]any `json:"data"`
	OccurredAt  string         `json:"occurred_at"`

	// Origin travels with the event because automation loop protection is
	// evaluated by a consumer in another process: a depth that stopped at the
	// outbox row would leave the engine unable to tell a rule's own output
	// from a person's change.
	OriginRuleID *uuid.UUID `json:"origin_rule_id,omitempty"`
	OriginDepth  int        `json:"origin_depth,omitempty"`
}

const occurredAtLayout = "2006-01-02T15:04:05.000000Z07:00"

func newEnvelope(e Event) envelope {
	return envelope{
		EventID:      e.ID,
		Type:         e.Type,
		OrgID:        e.OrgID,
		ContactID:    e.ContactID,
		SubjectType:  e.Subject.Type,
		SubjectID:    e.Subject.ID,
		ActorType:    e.Actor.Type,
		ActorID:      e.Actor.ID,
		ActorName:    e.Actor.Name,
		Data:         e.Data,
		OccurredAt:   e.OccurredAt.UTC().Format(occurredAtLayout),
		OriginRuleID: e.Origin.RuleID,
		OriginDepth:  e.Origin.Depth,
	}
}

// StreamSink appends automatable events to the Redis stream the automation
// engine consumes. Events that are not flagged automatable are skipped.
//
// It is idempotent on the event id. Redis assigns stream ids itself and they
// must increase, so the id cannot be derived from the event. Instead a marker
// key is set with NX in the same Lua script as the XADD, so a retry of an
// event that was already appended (say, after the reply to the first XADD was
// lost) does nothing.
type StreamSink struct {
	Redis *redis.Client
}

// StreamDedupTTL is how long the stream sink remembers an appended event. It
// only has to outlive the relay's retry window.
const StreamDedupTTL = 48 * time.Hour

// streamDedupPrefix keys the per-event marker. This assumes a single Redis
// node: in a cluster the marker and the stream would need a shared hash tag.
const streamDedupPrefix = "wacrm:crm_events:appended:"

var streamAppendOnce = redis.NewScript(`
if redis.call('SET', KEYS[2], '1', 'NX', 'EX', tonumber(ARGV[2])) then
  return redis.call('XADD', KEYS[1], 'MAXLEN', '~', ARGV[1], '*',
    'event_id', ARGV[3], 'type', ARGV[4], 'org_id', ARGV[5], 'payload', ARGV[6])
end
return false
`)

func (s *StreamSink) Name() string { return "stream" }

// Applies limits the stream to events the automation engine can trigger on.
func (s *StreamSink) Applies(e Event) bool {
	spec, ok := Lookup(e.Type)
	return ok && spec.Automatable
}

func (s *StreamSink) Handle(ctx context.Context, e Event) error {
	if !s.Applies(e) {
		return nil
	}
	payload, err := json.Marshal(newEnvelope(e))
	if err != nil {
		return err
	}
	err = streamAppendOnce.Run(ctx, s.Redis,
		[]string{EventStreamKey, streamDedupPrefix + e.ID.String()},
		EventStreamMaxLen, int(StreamDedupTTL/time.Second),
		e.ID.String(), e.Type, e.OrgID.String(), string(payload),
	).Err()
	if errors.Is(err, redis.Nil) {
		// An earlier attempt already appended it.
		return nil
	}
	return err
}

// WSFanoutSink publishes every event to the Redis channel each replica
// subscribes to, so realtime delivery no longer depends on the event having
// been produced by the process that happens to hold the client's socket.
//
// Publishing twice is harmless: clients refetch the record the event names.
type WSFanoutSink struct {
	Redis *redis.Client
}

func (s *WSFanoutSink) Name() string { return "ws_fanout" }

func (s *WSFanoutSink) Handle(ctx context.Context, e Event) error {
	payload, err := json.Marshal(newEnvelope(e))
	if err != nil {
		return err
	}
	return s.Redis.Publish(ctx, WSFanoutChannel, payload).Err()
}

// DecodeFanout parses a message received on WSFanoutChannel. Subscribers use
// it to rebuild the event without importing the envelope type.
func DecodeFanout(payload []byte) (Event, error) {
	var env envelope
	if err := json.Unmarshal(payload, &env); err != nil {
		return Event{}, err
	}
	return Event{
		ID:         env.EventID,
		Type:       env.Type,
		OrgID:      env.OrgID,
		ContactID:  env.ContactID,
		Subject:    Subject{Type: env.SubjectType, ID: env.SubjectID},
		Actor:      Actor{Type: env.ActorType, ID: env.ActorID, Name: env.ActorName},
		Data:       env.Data,
		OccurredAt: parseOccurredAt(env.OccurredAt),
		Origin:     Origin{RuleID: env.OriginRuleID, Depth: env.OriginDepth},
	}, nil
}

// parseOccurredAt reads the envelope's timestamp; anything unparseable is
// zero, which is what decoding produced before the field was read at all.
func parseOccurredAt(v string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}
	}
	return t
}

// WebhookDispatcher delivers events to an organization's webhooks. It is
// satisfied by the handlers package, which owns the webhook cache, the signing
// secret and the HTTP client.
type WebhookDispatcher interface {
	// WebhookTargets returns the ids of the active webhooks subscribed to
	// the event. It runs inside the claiming transaction, so it must be a
	// cached lookup rather than anything slow.
	WebhookTargets(ctx context.Context, e Event) ([]uuid.UUID, error)
	// DeliverWebhook makes one attempt at one webhook and records it in the
	// delivery log. It returns ErrSkipDelivery when the webhook no longer
	// exists or no longer wants the event.
	DeliverWebhook(ctx context.Context, e Event, webhookID uuid.UUID, a Attempt) error
}

// WebhookSink fans events flagged for webhook delivery out to one delivery per
// subscribed webhook.
type WebhookSink struct {
	Dispatcher WebhookDispatcher
}

func (s *WebhookSink) Name() string { return "webhook" }

// Applies limits webhook deliveries to events the catalog exposes to them.
func (s *WebhookSink) Applies(e Event) bool {
	spec, ok := Lookup(e.Type)
	return ok && spec.Webhook && s.Dispatcher != nil
}

func (s *WebhookSink) Targets(ctx context.Context, e Event) ([]string, error) {
	ids, err := s.Dispatcher.WebhookTargets(ctx, e)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out, nil
}

func (s *WebhookSink) DeliverTo(ctx context.Context, e Event, target string, a Attempt) error {
	id, err := uuid.Parse(target)
	if err != nil {
		return ErrSkipDelivery
	}
	return s.Dispatcher.DeliverWebhook(ctx, e, id, a)
}

// Handle is never called for a targeted sink; the relay uses DeliverTo.
func (s *WebhookSink) Handle(context.Context, Event) error {
	return errors.New("crmevents: the webhook sink delivers per target")
}

// ActivityRecorder writes a contact-timeline row for an event. It is satisfied
// by internal/activity, which crmevents cannot import directly without a cycle.
type ActivityRecorder interface {
	Handle(tx *gorm.DB, e Event) error
}

// ActivitySink records timeline entries for events the catalog flags with
// RecordActivity.
//
// It is a TxSink: the relay runs it inside the claiming transaction, so an
// event's timeline row commits with the claim, and a batch replayed after a
// failed commit writes it once. Its delivery row, unique per event, guards the
// write if it ever runs again.
type ActivitySink struct {
	// DB is used only when Handle is called outside the relay.
	DB       *gorm.DB
	Recorder ActivityRecorder
}

func (s *ActivitySink) Name() string { return "activity" }

// Applies limits the timeline to flagged events that belong to a contact.
func (s *ActivitySink) Applies(e Event) bool {
	spec, ok := Lookup(e.Type)
	return ok && spec.RecordActivity && e.ContactID != nil && s.Recorder != nil
}

func (s *ActivitySink) HandleTx(_ context.Context, tx *gorm.DB, e Event) error {
	if !s.Applies(e) {
		return nil
	}
	return s.Recorder.Handle(tx, e)
}

func (s *ActivitySink) Handle(ctx context.Context, e Event) error {
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.HandleTx(ctx, tx, e)
	})
}
