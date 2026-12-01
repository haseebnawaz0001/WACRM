package crmevents

import "sort"

// Spec declares how one event type is handled by the relay's sinks.
type Spec struct {
	// Type is the dotted catalog name.
	Type string

	// RecordActivity writes a contact_activities row for the timeline.
	// Consumed by the activity sink once plan 00's F3 lands; until then the
	// flag is carried but no sink reads it.
	RecordActivity bool

	// Webhook exposes the event to outbound webhook subscribers. Only types
	// flagged here may be selected when creating a webhook.
	Webhook bool

	// Automatable puts the event on the Redis stream the automation engine
	// (plan 08) consumes. It is derived from Trigger at init and never set by
	// hand: an event reaches the engine exactly when a rule can start on it.
	Automatable bool

	// Label and Description are the event's human name, for the webhook
	// picker and anywhere else the event is offered by name.
	Label       string
	Description string

	// Trigger makes the event an automation trigger and says which settings
	// narrow it (DUP-14). Nil means no rule can start on this event.
	Trigger *Trigger

	// RealtimeOnly events exist to update open screens. They reach browsers
	// only as their typed message, not also as a generic crm_event, which
	// every tab answers by refreshing its sidebar badges.
	RealtimeOnly bool
}

// Trigger is what the automation builder needs to offer an event as the
// start of a rule.
type Trigger struct {
	// Group buckets triggers in the builder's picker.
	Group string
	// Filters are the settings the trigger accepts, in the order the builder
	// shows them. Each one narrows on one key of the event's payload.
	Filters []Filter
}

// Filter is one trigger setting and the payload key it is compared with.
//
// Reads is what keeps the setting honest (COR-06): a filter on a key the
// event never carries can never match, and the rule silently never fires.
// Tests publish each event through its real producer and check its payload
// has every key a filter reads.
type Filter struct {
	Key   string
	Reads string
}

// ConfigKeys lists the settings the trigger accepts.
func (t *Trigger) ConfigKeys() []string {
	if t == nil {
		return nil
	}
	out := make([]string, 0, len(t.Filters))
	for _, f := range t.Filters {
		out = append(out, f.Key)
	}
	return out
}

// The catalog below is the only list of events (DUP-14). The automation
// engine's event triggers and the webhook picker's labels are read from it.
func init() {
	for key, spec := range catalog {
		spec.Automatable = spec.Trigger != nil
		catalog[key] = spec
	}
}

// Specs returns every catalog entry, sorted by type.
func Specs() []Spec {
	out := make([]Spec, 0, len(catalog))
	for _, s := range catalog {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type < out[j].Type })
	return out
}

// catalog holds every event the product can emit today.
//
// It deliberately lists only events that existing code actually fires. The
// full target catalog in docs/feature-plans/README.md also names task.*,
// deal.*, conversation.* and similar, but those cannot fire until their plans
// ship, and listing them early would let an admin subscribe a webhook to an
// event that never arrives. Each plan adds its own entries here as it lands.
var catalog = map[string]Spec{
	// Messaging. Not recorded as activity: messages are already the chat
	// thread, so a timeline row would duplicate them.
	"message.incoming": {Type: "message.incoming", Webhook: true, Label: "Message Incoming", Description: "A new message is received from a contact"},
	"message.outgoing": {Type: "message.outgoing", Webhook: true, Label: "Message Outgoing", Description: "A message is sent to a contact (includes echoes)"},
	"message.sent":     {Type: "message.sent", Webhook: true, Label: "Message Sent", Description: "An agent sends a message"},

	// Contacts. Delete and restore are not automation triggers: a rule acting
	// on a contact that has just been removed is more likely to surprise than
	// to help.
	"contact.created": {Type: "contact.created", RecordActivity: true, Webhook: true, Label: "Contact Created", Description: "A new contact is created", Trigger: &Trigger{Group: "contacts", Filters: []Filter{{Key: "sources", Reads: "source"}}}},
	"contact.deleted": {Type: "contact.deleted", RecordActivity: true, Webhook: true, Label: "Contact Deleted", Description: "A contact is deleted"},
	// contact.updated is the subscriber-facing "this record changed" event. It
	// carries the contact with its typed custom fields, which is why
	// field_changed is not a webhook of its own: one delivery per edited field
	// would flood subscribers during an import.
	"contact.updated": {Type: "contact.updated", Webhook: true, Label: "Contact Updated", Description: "A contact's details or custom fields change"},
	// field_changed stays an activity and an automation trigger: the timeline
	// and a rule both need to know *which* field moved.
	"contact.field_changed": {Type: "contact.field_changed", RecordActivity: true, Trigger: &Trigger{Group: "contacts", Filters: []Filter{{Key: "field", Reads: "field"}, {Key: "to", Reads: "to"}}}},
	"contact.restored":      {Type: "contact.restored", RecordActivity: true, Webhook: true, Label: "Contact Restored", Description: "A deleted contact is restored"},
	// Tags and ownership (plan 08). These are the changes people most often
	// want to react to — "tag a lead VIP and it goes to the senior team" is
	// the canonical automation — so they are triggers as well as history.
	"contact.tag_added":   {Type: "contact.tag_added", RecordActivity: true, Webhook: true, Label: "Tag Added", Description: "A tag is added to a contact", Trigger: &Trigger{Group: "contacts", Filters: []Filter{{Key: "tags", Reads: "tag"}}}},
	"contact.tag_removed": {Type: "contact.tag_removed", RecordActivity: true, Webhook: true, Label: "Tag Removed", Description: "A tag is removed from a contact", Trigger: &Trigger{Group: "contacts", Filters: []Filter{{Key: "tags", Reads: "tag"}}}},
	"contact.assigned":    {Type: "contact.assigned", RecordActivity: true, Webhook: true, Label: "Contact Assigned", Description: "A contact's owner changes", Trigger: &Trigger{Group: "contacts", Filters: []Filter{{Key: "to_user_ids", Reads: "to"}}}},

	// Conversations (plan 03).
	"conversation.created":        {Type: "conversation.created", RecordActivity: true, Webhook: true, Label: "Conversation Started", Description: "A new conversation opens", Trigger: &Trigger{Group: "conversations", Filters: []Filter{{Key: "accounts", Reads: "account"}}}},
	"conversation.status_changed": {Type: "conversation.status_changed", RecordActivity: true, Webhook: true, Label: "Conversation Status Changed", Description: "A conversation is resolved, snoozed, pending or reopened", Trigger: &Trigger{Group: "conversations", Filters: []Filter{{Key: "to", Reads: "to"}, {Key: "reasons", Reads: "reason"}}}},
	"conversation.assigned":       {Type: "conversation.assigned", RecordActivity: true, Webhook: true, Label: "Conversation Assigned", Description: "A conversation is assigned to an agent or team", Trigger: &Trigger{Group: "conversations", Filters: []Filter{{Key: "user_ids", Reads: "assignee_id"}, {Key: "team_ids", Reads: "team_id"}}}},

	// Tasks (plan 04). task.updated is not a webhook: a reassignment is
	// internal bookkeeping, and delivering one per edit would be noise.
	"task.created":   {Type: "task.created", RecordActivity: true, Webhook: true, Label: "Task Created", Description: "A follow-up task is created", Trigger: &Trigger{Group: "tasks", Filters: []Filter{{Key: "type_keys", Reads: "type_key"}}}},
	"task.completed": {Type: "task.completed", RecordActivity: true, Webhook: true, Label: "Task Completed", Description: "A task is completed", Trigger: &Trigger{Group: "tasks", Filters: []Filter{{Key: "type_keys", Reads: "type_key"}}}},
	"task.cancelled": {Type: "task.cancelled", RecordActivity: true},
	"task.updated":   {Type: "task.updated", RecordActivity: true},
	"task.due":       {Type: "task.due"},
	"task.overdue":   {Type: "task.overdue", RecordActivity: true, Webhook: true, Label: "Task Overdue", Description: "A task passes its deadline", Trigger: &Trigger{Group: "tasks", Filters: []Filter{{Key: "type_keys", Reads: "type_key"}}}},

	// Merge (plan 06). Not an automation trigger: a rule firing on a contact
	// that has just absorbed another is more likely to surprise than help.
	"contact.merged": {Type: "contact.merged", RecordActivity: true, Webhook: true, Label: "Contact Merged", Description: "Two contacts are merged"},

	// Deals (plan 07).
	"deal.created":       {Type: "deal.created", RecordActivity: true, Webhook: true, Label: "Deal Created", Description: "A deal is added to a pipeline", Trigger: &Trigger{Group: "deals", Filters: []Filter{{Key: "pipeline_id", Reads: "pipeline_id"}}}},
	"deal.stage_changed": {Type: "deal.stage_changed", RecordActivity: true, Webhook: true, Label: "Deal Stage Changed", Description: "A deal moves to another stage", Trigger: &Trigger{Group: "deals", Filters: []Filter{{Key: "pipeline_id", Reads: "pipeline_id"}, {Key: "to_stage_ids", Reads: "stage_id"}}}},
	"deal.won":           {Type: "deal.won", RecordActivity: true, Webhook: true, Label: "Deal Won", Description: "A deal is marked won", Trigger: &Trigger{Group: "deals", Filters: []Filter{{Key: "pipeline_id", Reads: "pipeline_id"}}}},
	"deal.lost":          {Type: "deal.lost", RecordActivity: true, Webhook: true, Label: "Deal Lost", Description: "A deal is marked lost", Trigger: &Trigger{Group: "deals", Filters: []Filter{{Key: "pipeline_id", Reads: "pipeline_id"}}}},
	// Edits and deletions are worth a webhook and a timeline entry, but
	// they are not a trigger: automating on "someone changed a field"
	// fires on every keystroke-sized save.
	"deal.updated": {Type: "deal.updated", RecordActivity: true, Webhook: true, Label: "Deal Updated", Description: "A deal's details change"},
	"deal.deleted": {Type: "deal.deleted", RecordActivity: true, Webhook: true, Label: "Deal Deleted", Description: "A deal is deleted"},

	// Agent transfers. Expiry is new: a transfer that timed out is a customer
	// nobody answered, which is exactly what a subscriber wants to hear about.
	"transfer.created":  {Type: "transfer.created", RecordActivity: true, Webhook: true, Label: "Transfer Created", Description: "A transfer to a human agent is requested"},
	"transfer.assigned": {Type: "transfer.assigned", RecordActivity: true, Webhook: true, Label: "Transfer Assigned", Description: "A transfer is assigned to an agent"},
	"transfer.resumed":  {Type: "transfer.resumed", RecordActivity: true, Webhook: true, Label: "Transfer Resumed", Description: "The chatbot resumes (transfer closed)"},
	"transfer.expired":  {Type: "transfer.expired", RecordActivity: true, Webhook: true, Label: "Transfer Expired", Description: "A transfer timed out before anyone picked it up"},

	// Lifecycle stage is the one contact field worth its own event (plan 01):
	// "became a customer" is the change reporting counts and automation reacts
	// to, and digging it out of a generic field_changed payload made every
	// consumer re-implement the same filter.
	"contact.lifecycle_stage_changed": {Type: "contact.lifecycle_stage_changed", RecordActivity: true, Webhook: true, Label: "Lifecycle Stage Changed", Description: "A contact moved to a different lifecycle stage", Trigger: &Trigger{Group: "contacts", Filters: []Filter{{Key: "to", Reads: "stage"}}}},

	// Marketing preference. Not a trigger: the only sensible reaction to
	// someone opting out is to stop, which the send path already enforces.
	"contact.opt_out_changed": {Type: "contact.opt_out_changed", RecordActivity: true},

	// Calls (plan 10, §4.4). A missed call is the canonical reason to want a
	// callback task created automatically.
	"call.missed":             {Type: "call.missed", RecordActivity: true, Webhook: true, Label: "Call Missed", Description: "A call ended without anyone answering", Trigger: &Trigger{Group: "calls", Filters: []Filter{{Key: "direction", Reads: "direction"}}}},
	"call.completed":          {Type: "call.completed", RecordActivity: true, Webhook: true, Label: "Call Completed", Description: "A call was answered and has ended", Trigger: &Trigger{Group: "calls", Filters: []Filter{{Key: "direction", Reads: "direction"}}}},
	"call.transfer_no_answer": {Type: "call.transfer_no_answer", RecordActivity: true, Webhook: true, Label: "Call Transfer Not Answered", Description: "A call transfer timed out with no agent accepting"},

	// Chatbot. flow_completed is how a qualification flow tells the rest of
	// the product it finished, which is when the CRM work starts.
	// session_ended is published by every path that ends a session
	// (internal/chatbot Sessions.End, review DUP-11), with the status and the
	// reason. Not on the timeline (the session rows already are) and not a
	// webhook: it is the bookkeeping record of why a conversation with the bot
	// stopped.
	"chatbot.session_ended":  {Type: "chatbot.session_ended"},
	"chatbot.flow_completed": {Type: "chatbot.flow_completed", RecordActivity: true, Webhook: true, Label: "Chatbot Flow Completed", Description: "A contact reached the end of a chatbot flow", Trigger: &Trigger{Group: "chatbot", Filters: []Filter{{Key: "flow_ids", Reads: "flow_id"}}}},

	// Campaigns (plan 10, §4.5). A reply to a campaign is the moment a blast
	// becomes a conversation, and the one campaign event worth automating.
	"campaign.replied": {Type: "campaign.replied", RecordActivity: true, Webhook: true, Label: "Campaign Replied", Description: "A contact replied after receiving a campaign", Trigger: &Trigger{Group: "campaigns", Filters: []Filter{{Key: "campaign_ids", Reads: "campaign_id"}}}},
	// Per-recipient sends are recorded against the campaign, not the timeline:
	// a timeline row per recipient would bury the contact's own history.
	"campaign.sent_to_contact": {Type: "campaign.sent_to_contact", Webhook: false},
	// A campaign's counts changed (DUP-13). It carries the counts so an open
	// campaign page updates without a request per send; it is not a webhook,
	// a timeline entry or a trigger.
	"campaign.progress": {Type: "campaign.progress", RealtimeOnly: true},

	// SLA (plan 03). A breach is a promise the organization made and missed,
	// so it is both a webhook and something rules escalate on.
	"conversation.sla_breached":  {Type: "conversation.sla_breached", RecordActivity: true, Webhook: true, Label: "SLA Breached", Description: "A conversation passed its response deadline", Trigger: &Trigger{Group: "conversations", Filters: nil}},
	"conversation.sla_escalated": {Type: "conversation.sla_escalated", RecordActivity: true, Webhook: true, Label: "SLA Escalated", Description: "A conversation was escalated after going unanswered"},

	// Notes. Timeline only: a note is internal commentary, and delivering it
	// to an external subscriber would leak what agents say about customers.
	"note.created": {Type: "note.created", RecordActivity: true},

	// Custom actions. Recorded so "who ran what against this contact" is
	// answerable; not exposed, because the action's own webhook already fired.
	"custom_action.executed": {Type: "custom_action.executed", RecordActivity: true},
}

// Lookup returns the spec for an event type.
func Lookup(eventType string) (Spec, bool) {
	s, ok := catalog[eventType]
	return s, ok
}

// IsKnown reports whether the event type is in the catalog.
func IsKnown(eventType string) bool {
	_, ok := catalog[eventType]
	return ok
}

// WebhookEventTypes returns the sorted event types a webhook may subscribe to.
// It is the validation list for webhook creation (plan 00, F11) and the source
// for the backend-driven event catalog the UI renders (plan 10, S9).
func WebhookEventTypes() []string {
	out := make([]string, 0, len(catalog))
	for t, s := range catalog {
		if s.Webhook {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// AutomatableEventTypes returns the sorted event types that reach the
// automation stream.
func AutomatableEventTypes() []string {
	out := make([]string, 0, len(catalog))
	for t, s := range catalog {
		if s.Automatable {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// ActivityEventTypes lists the events the catalog records on a contact's
// timeline, sorted.
func ActivityEventTypes() []string {
	out := make([]string, 0, len(catalog))
	for key, spec := range catalog {
		if spec.RecordActivity {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}
