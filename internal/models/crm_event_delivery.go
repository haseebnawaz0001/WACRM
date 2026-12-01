package models

import (
	"time"

	"github.com/google/uuid"
)

// Delivery states for CRMEventDelivery.Status.
const (
	// DeliveryPending is waiting for its first attempt or for a retry.
	DeliveryPending = "pending"
	// DeliveryDelivered reached its sink.
	DeliveryDelivered = "delivered"
	// DeliveryParked failed every allowed attempt. It is kept, with its last
	// error, for an operator to look at; it is never retried on its own.
	DeliveryParked = "parked"
	// DeliveryCancelled no longer has anywhere to go: its webhook was
	// deleted, deactivated or unsubscribed before it could be delivered.
	DeliveryCancelled = "cancelled"
)

// CRMEventDelivery tracks one outbox event's delivery to one sink, and for
// webhooks to one endpoint (code review COR-05, COR-19).
//
// The relay used to fan an event out to every sink inside the claiming
// transaction and mark the row published whatever happened, so a Redis blip
// lost the automation trigger for good and a failed commit replayed every
// side effect. Now the claim only expands the event into these rows; each is
// delivered, retried with backoff and eventually parked on its own, so one
// failing sink or slow endpoint neither loses nor delays the others.
//
// (event_id, sink, target) is unique, which is what makes the expansion and
// the activity sink idempotent if a batch is ever replayed.
type CRMEventDelivery struct {
	ID             uuid.UUID `gorm:"type:uuid;primary_key;default:gen_random_uuid()" json:"id"`
	EventID        uuid.UUID `gorm:"type:uuid;not null;uniqueIndex:idx_crm_event_deliveries_key,priority:1" json:"event_id"`
	OrganizationID uuid.UUID `gorm:"type:uuid;not null" json:"organization_id"`

	// Sink is the relay sink's name: activity, stream, ws_fanout, webhook.
	Sink string `gorm:"size:32;not null;uniqueIndex:idx_crm_event_deliveries_key,priority:2" json:"sink"`
	// Target narrows a sink that delivers to several places; for webhooks it
	// is the webhook id. Empty for single-destination sinks.
	Target string `gorm:"size:64;not null;default:'';uniqueIndex:idx_crm_event_deliveries_key,priority:3" json:"target"`

	Status        string    `gorm:"size:16;not null;default:'pending'" json:"status"`
	Attempts      int       `gorm:"not null;default:0" json:"attempts"`
	NextAttemptAt time.Time `gorm:"not null" json:"next_attempt_at"`
	LastError     string    `gorm:"type:text" json:"last_error,omitempty"`

	// OccurredAt is copied from the event so a sink's deliveries can be
	// worked oldest first without joining the outbox.
	OccurredAt  time.Time  `gorm:"not null" json:"occurred_at"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`

	CreatedAt time.Time `gorm:"autoCreateTime" json:"created_at"`
	UpdatedAt time.Time `gorm:"autoUpdateTime" json:"updated_at"`
}

func (CRMEventDelivery) TableName() string {
	return "crm_event_deliveries"
}
