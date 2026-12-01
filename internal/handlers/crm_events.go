package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/activity"
	"github.com/shridarpatil/whatomate/internal/contacts"
	"github.com/shridarpatil/whatomate/internal/conversation"
	"github.com/shridarpatil/whatomate/internal/crmcontext"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/schedule"
	"github.com/shridarpatil/whatomate/internal/utils"
	"github.com/shridarpatil/whatomate/internal/websocket"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// OutboundEventPayload is the webhook envelope for events delivered through
// the CRM event outbox.
//
// It extends the legacy OutboundWebhookPayload shape with two ids, so a
// receiver can deduplicate retries and correlate what it received with what we
// recorded: event_id is stable across every delivery of the same domain event,
// delivery_id identifies this one attempt at this one endpoint.
type OutboundEventPayload struct {
	Event      string    `json:"event"`
	EventID    string    `json:"event_id"`
	DeliveryID string    `json:"delivery_id"`
	Timestamp  time.Time `json:"timestamp"`
	Data       any       `json:"data"`
}

// eventData converts a typed webhook payload struct into the generic map the
// outbox stores.
//
// It round-trips through JSON deliberately: the resulting keys are exactly the
// json tags external receivers already depend on, so moving a call site onto
// the outbox cannot silently change the shape of a delivered payload.
func eventData(v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

// PublishEvent writes a domain event to the outbox outside a transaction.
//
// Errors are logged rather than returned: these call sites sit at the end of a
// request that has already succeeded, and failing the user's request because an
// event could not be recorded would be worse than the missing event. Call sites
// that do run in a transaction should use PublishEventTx instead, which is the
// only form that guarantees the event and the change stay consistent.
func (a *App) PublishEvent(e crmevents.Event) {
	a.PublishEventTx(a.DB, e)
}

// PublishEventTx writes a domain event to the outbox using the caller's
// transaction, so the event commits or rolls back with the change.
func (a *App) PublishEventTx(tx *gorm.DB, e crmevents.Event) {
	if err := crmevents.PublishTx(tx, e); err != nil {
		a.Log.Error("failed to publish CRM event", "event_type", e.Type, "error", err)
	}
}

// WebhookTargets returns the active webhooks in the event's organization that
// subscribe to its type, one delivery each.
//
// It satisfies crmevents.WebhookDispatcher. The relay calls it inside its
// claiming transaction, so it reads the webhook cache rather than anything
// slow. A webhook created after the event was claimed does not receive it,
// which is the behaviour subscribers already had.
func (a *App) WebhookTargets(_ context.Context, e crmevents.Event) ([]uuid.UUID, error) {
	webhooks, err := a.getWebhooksCached(e.OrgID)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for _, webhook := range webhooks {
		if webhook.IsActive && containsEvent(webhook.Events, e.Type) {
			ids = append(ids, webhook.ID)
		}
	}
	return ids, nil
}

// DeliverWebhook makes one attempt to deliver an outbox event to one webhook
// and records it in webhook_deliveries.
//
// The relay owns retries (code review COR-05, COR-19): each webhook has its own
// delivery row, its own backoff and its own lane in a bounded worker pool, so a
// slow endpoint no longer spends the budget of the others, and nothing runs in
// a goroutine per event (SEC-33).
//
// Every attempt at the same event and webhook carries the same event_id and
// delivery_id, in the body and as the X-Event-ID / Idempotency-Key and
// X-Delivery-ID headers, so a receiver can drop a retry it already processed.
// The delivery log keeps one row per delivery, updated with each attempt.
func (a *App) DeliverWebhook(ctx context.Context, e crmevents.Event, webhookID uuid.UUID, at crmevents.Attempt) error {
	webhooks, err := a.getWebhooksCached(e.OrgID)
	if err != nil {
		return err
	}
	var webhook *models.Webhook
	for i := range webhooks {
		if webhooks[i].ID == webhookID {
			webhook = &webhooks[i]
			break
		}
	}
	// Deleted, deactivated or unsubscribed since the event was claimed:
	// there is no longer anyone to deliver to.
	if webhook == nil || !webhook.IsActive || !containsEvent(webhook.Events, e.Type) {
		return crmevents.ErrSkipDelivery
	}

	body, err := json.Marshal(OutboundEventPayload{
		Event:      e.Type,
		EventID:    e.ID.String(),
		DeliveryID: at.DeliveryID.String(),
		// The event's own time, so every attempt sends the same body.
		Timestamp: e.OccurredAt.UTC(),
		Data:      e.Data,
	})
	if err != nil {
		return err
	}

	headers := map[string]string{
		"X-Event-ID":         e.ID.String(),
		"Idempotency-Key":    e.ID.String(),
		"X-Event-Type":       e.Type,
		"X-Delivery-ID":      at.DeliveryID.String(),
		"X-Delivery-Attempt": strconv.Itoa(at.Number),
	}

	start := time.Now()
	statusCode, sendErr := a.sendWebhookRequestWithHeaders(ctx, *webhook, body, headers)

	eventID := e.ID
	record := models.WebhookDelivery{
		ID:             at.DeliveryID,
		OrganizationID: e.OrgID,
		WebhookID:      webhook.ID,
		EventID:        &eventID,
		EventType:      e.Type,
		URL:            webhook.URL,
		StatusCode:     statusCode,
		Success:        sendErr == nil,
		Attempts:       at.Number,
		DurationMs:     time.Since(start).Milliseconds(),
	}
	if sendErr != nil {
		record.Error = sendErr.Error()
		a.Log.Warn("event webhook attempt failed",
			"webhook_id", webhook.ID, "event", e.Type, "url", webhook.URL,
			"attempt", at.Number, "final", at.Final, "error", sendErr)
	} else {
		a.Log.Debug("event webhook delivered",
			"webhook_id", webhook.ID, "event", e.Type, "url", webhook.URL, "attempt", at.Number)
	}

	// One row per delivery, updated by each attempt, so the log reads as
	// "what happened to this event at this endpoint" rather than a row per
	// try. A failure to log does not fail the delivery: the relay's own
	// record is the source of truth for retries.
	if err := a.DB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"url", "status_code", "success", "attempts", "duration_ms", "error"}),
	}).Create(&record).Error; err != nil {
		a.Log.Error("failed to record webhook delivery", "error", err, "webhook_id", webhook.ID)
	}

	return sendErr
}

// StartCRMEventSubscriber subscribes this replica to the CRM event fan-out
// channel and relays what arrives to its local WebSocket hub.
//
// Every replica subscribes, which is what lets an event published by a process
// that holds no browser sockets — the campaign worker, the calling manager, a
// scheduler job — still reach connected clients.
//
// Only ids and the event type are forwarded, never the event payload. Event
// data can contain message content and phone numbers, and this broadcast is
// org-wide; clients refetch the affected record through the API, which applies
// their own permissions. Narrowing delivery to the users who can see a record
// is plan 10's S10/S9 work.
func (a *App) StartCRMEventSubscriber(ctx context.Context) error {
	if a.WSHub == nil {
		a.Log.Warn("WebSocket hub not initialized, skipping CRM event subscriber")
		return nil
	}

	pubsub := a.Redis.Subscribe(ctx, crmevents.WSFanoutChannel)
	if _, err := pubsub.Receive(ctx); err != nil {
		_ = pubsub.Close()
		return err
	}

	ch := pubsub.Channel()
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer func() { _ = pubsub.Close() }()
		for {
			select {
			case <-ctx.Done():
				a.Log.Info("CRM event subscriber shutting down")
				return
			case msg, ok := <-ch:
				if !ok {
					a.Log.Info("CRM event fan-out channel closed")
					return
				}
				event, err := crmevents.DecodeFanout([]byte(msg.Payload))
				if err != nil {
					a.Log.Error("failed to decode CRM event fan-out message", "error", err)
					continue
				}
				payload := crmEventPayload(event)
				if spec, ok := crmevents.Lookup(event.Type); !ok || !spec.RealtimeOnly {
					a.WSHub.BroadcastToOrg(event.OrgID, websocket.WSMessage{
						Type:    websocket.TypeCRMEvent,
						Payload: payload,
					})
				}
				a.broadcastTypedEvent(event, payload)
			}
		}
	}()

	a.Log.Info("CRM event subscriber started")
	return nil
}

// crmEventPayload builds the ids-only payload sent to browser clients.
func crmEventPayload(e crmevents.Event) map[string]any {
	payload := map[string]any{
		"event_id":    e.ID.String(),
		"type":        e.Type,
		"occurred_at": e.OccurredAt,
	}
	if e.ContactID != nil {
		payload["contact_id"] = e.ContactID.String()
	}
	if e.Subject.Type != "" {
		payload["subject_type"] = e.Subject.Type
	}
	if e.Subject.ID != nil {
		payload["subject_id"] = e.Subject.ID.String()
	}
	return payload
}

// NewEventRelay builds the outbox relay with the sinks this deployment needs.
// The webhook sink is wired to the App so deliveries reuse the webhook cache,
// the decrypted signing secret and the shared HTTP client.
//
// Run starts the relay's own bounded delivery pool; nothing here spawns a
// goroutine per event.
func (a *App) NewEventRelay() *crmevents.Relay {
	return &crmevents.Relay{
		DB:  a.DB,
		Log: a.Log,
		Sinks: []crmevents.Sink{
			// A transactional sink: the timeline row is written inside the
			// relay's claiming transaction, so it commits with the claim and
			// a replayed batch cannot write it twice.
			&crmevents.ActivitySink{DB: a.DB, Recorder: activity.Recorder{}},
			&crmevents.StreamSink{Redis: a.Redis},
			&crmevents.WSFanoutSink{Redis: a.Redis},
			&crmevents.WebhookSink{Dispatcher: a},
		},
	}
}

// Contacts returns the contact lifecycle service (plan 10, S2). Every path that
// resolves a phone number to a contact goes through it, so the restore policy
// is decided in one place rather than re-implemented per caller.
func (a *App) Contacts() *contacts.Service {
	svc := contacts.New(a.DB)
	svc.Conversations = a.Conversations()
	svc.Log = func(format string, args ...any) {
		a.Log.Error(fmt.Sprintf(format, args...))
	}
	// Every resolution expands local numbers with the org's country code
	// (COR-32), read from the settings cache rather than a query per message.
	svc.CountryCodeFor = func(orgID uuid.UUID) string {
		code, _ := a.getOrgSettingsCached(orgID)["default_country_code"].(string)
		return code
	}
	return svc
}

// OrgLocation returns the organization's timezone as a location, falling back
// to UTC (plan 10, S11).
//
// Business hours, SLA windows and date ranges are the organization's, not the
// server's. Evaluating them against the server's local clock meant a
// deployment in a different region routed customers by the wrong hours.
func (a *App) OrgLocation(orgID uuid.UUID) *time.Location {
	// Cached: business hours, task deadlines and every report bucket ask for
	// this, and none of them should cost a query.
	name, _ := a.getOrgSettingsCached(orgID)["timezone"].(string)
	return schedule.Location(name)
}

// Conversations returns the conversation state machine (plan 03).
//
// Every status transition goes through it, so the rules — when a conversation
// opens, reopens, or counts an agent as having responded — live in one place
// rather than being re-derived at each call site.
func (a *App) Conversations() *conversation.Service {
	return a.conversationsOn(a.DB)
}

// conversationsOn is Conversations bound to db, so a handler can make a
// conversation change and its audit row in one transaction (SEC-34).
func (a *App) conversationsOn(db *gorm.DB) *conversation.Service {
	svc := conversation.New(db)
	svc.SettingsFor = a.inboxSettings
	return svc
}

// inboxSettings reads one organization's inbox rules from its settings JSONB,
// falling back to the defaults.
//
// The values live under organizations.settings.inbox so they sit with the rest
// of the organization's configuration rather than in a table of their own, and
// they are read through the settings cache because every conversation
// transition asks for them.
func (a *App) inboxSettings(orgID uuid.UUID) conversation.Settings {
	set := conversation.DefaultSettings()

	inbox, _ := a.getOrgSettingsCached(orgID)["inbox"].(map[string]any)
	if inbox == nil {
		return set
	}

	if h := positiveHours(inbox["reopen_window_hours"]); h > 0 {
		set.ReopenWindow = h
	}
	// Zero means "never close on its own", which is the default and has to
	// stay expressible: an organization may want the list to be the record.
	set.AutoResolveIdle = positiveHours(inbox["auto_resolve_idle_hours"])
	set.PendingTimeout = positiveHours(inbox["pending_timeout_hours"])
	if v, ok := inbox["auto_pending_on_agent_reply"].(bool); ok {
		set.AutoPendingOnAgentReply = v
	}
	return set
}

// positiveHours reads a JSON number as a duration in hours. Anything absent,
// negative or not a number is zero, which every caller reads as "off".
func positiveHours(v any) time.Duration {
	f, ok := v.(float64)
	if !ok || f <= 0 {
		return 0
	}
	return time.Duration(f * float64(time.Hour))
}

// crmActorForUser builds an event actor for an acting user.
func crmActorForUser(userID uuid.UUID) crmevents.Actor {
	return crmevents.UserActor(userID, "")
}

// CRMContext returns the builder for the product's one template namespace
// (plan 10, S6).
func (a *App) CRMContext() *crmcontext.Builder {
	return crmcontext.New(a.DB)
}

// phoneMasker returns the masking function to apply to phone numbers rendered
// into a template for this viewer, or nil when they may see the real thing.
//
// Masking is a property of the organization and the viewer, never of the
// template, so it is resolved here and handed to the context builder rather
// than being re-decided at each interpolation site.
func (a *App) phoneMasker(orgID, viewerID uuid.UUID) func(string) string {
	if !a.ShouldMaskPhoneNumbers(orgID) {
		return nil
	}
	// Someone who may read the full contact record is not the person masking
	// protects against; hiding it from them only makes the product harder to
	// use without making anything safer.
	if a.HasPermission(viewerID, models.ResourceContacts, models.ActionRead, orgID) {
		return nil
	}
	return utils.MaskPhoneNumber
}

// broadcastTypedEvent sends the narrow, typed WebSocket events clients patch
// their views from (plan 10, S10).
//
// The generic crm_event is a firehose: a view that wants to know "did this
// contact change?" has to match on strings and guess. A typed event with a
// stable name and an ids-only payload lets a store patch one row, and lets the
// contact topic deliver it only to the tabs that are actually looking.
//
// Payloads stay ids-only for the same reason the generic one does: this is an
// org-wide channel, and the client refetches with its own permissions.
func (a *App) broadcastTypedEvent(e crmevents.Event, payload map[string]any) {
	if a.WSHub == nil {
		return
	}

	send := func(msgType string) {
		msg := websocket.WSMessage{Type: msgType, Payload: payload}
		a.WSHub.BroadcastToOrg(e.OrgID, msg)
		// Also on the contact topic, so a profile or a split view open on this
		// contact hears about it without watching the whole organization.
		if e.ContactID != nil {
			a.WSHub.BroadcastToTopic(e.OrgID, websocket.ContactTopic(e.ContactID.String()), msg)
		}
	}

	switch e.Type {
	case "contact.created", "contact.updated", "contact.assigned",
		"contact.tag_added", "contact.tag_removed",
		"contact.deleted", "contact.restored", "contact.lifecycle_stage_changed":
		send(websocket.TypeContactUpdated)
	case "contact.field_changed":
		send(websocket.TypeCustomFieldsUpdated)
	case "contact.merged":
		// The two contact ids travel with this one. They are not sensitive —
		// a client that cannot see either record gets nothing back when it
		// refetches — and without them a tab open on the merged-away contact
		// has no way to know where its conversation went.
		merged := map[string]any{}
		for key, value := range payload {
			merged[key] = value
		}
		merged["primary_contact_id"] = e.Data["primary_contact_id"]
		merged["secondary_contact_id"] = e.Data["secondary_contact_id"]

		msg := websocket.WSMessage{Type: websocket.TypeContactMerged, Payload: merged}
		a.WSHub.BroadcastToOrg(e.OrgID, msg)
		if secondary, ok := e.Data["secondary_contact_id"].(string); ok && secondary != "" {
			// The tab watching the record that is going away is the one that
			// most needs to hear this.
			a.WSHub.BroadcastToTopic(e.OrgID, websocket.ContactTopic(secondary), msg)
		}
	case "conversation.created", "conversation.status_changed", "conversation.assigned":
		send(websocket.TypeConversationUpdated)
	case "task.created", "task.completed", "task.updated",
		"task.cancelled", "task.overdue", "task.due":
		send(websocket.TypeTaskUpdated)
	case "transfer.created", "transfer.assigned", "transfer.resumed", "transfer.expired":
		// Ids only, like the rest (DUP-13, SEC-28): the client fetches the
		// transfer through the scoped transfers endpoint and decides from
		// that whether it is now theirs. "event" says what happened.
		withEvent := map[string]any{"event": e.Type}
		for key, value := range payload {
			withEvent[key] = value
		}
		msg := websocket.WSMessage{Type: websocket.TypeTransferUpdated, Payload: withEvent}
		a.WSHub.BroadcastToOrg(e.OrgID, msg)
	case "campaign.progress":
		// Campaign counts are aggregates, not contact data, and the campaign
		// page shows them as they arrive; refetching the campaign per send
		// would put a request per recipient on the API (DUP-13).
		a.WSHub.BroadcastToOrg(e.OrgID, websocket.WSMessage{
			Type: websocket.TypeCampaignStatsUpdate,
			Payload: map[string]any{
				"campaign_id":     e.Data["campaign_id"],
				"status":          e.Data["status"],
				"sent_count":      e.Data["sent_count"],
				"delivered_count": e.Data["delivered_count"],
				"read_count":      e.Data["read_count"],
				"failed_count":    e.Data["failed_count"],
			},
		})
	}
}
