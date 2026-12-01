package crmactions

// Field describes one setting an action reads (DUP-18).
//
// The builder used to restate each action's required fields and choices by
// hand ("mirrors the server"). The schema here is the authority: it is served
// in the automation catalog, a test holds Validate to it, and a generated copy
// the frontend checks itself against is regenerated from it.
type Field struct {
	Key string `json:"key"`

	// Kind is the shape of the value, which is also what a test feeds
	// Validate: text, number, boolean, uuid, choice, tags, duration,
	// object, any.
	Kind string `json:"kind"`

	// Required fields must be set for Validate to accept the action. When
	// When is set, the field is required only while every key in it holds
	// that value ("user_id" when mode is "user").
	Required bool              `json:"required,omitempty"`
	When     map[string]string `json:"when,omitempty"`

	// Options are the values a choice accepts.
	Options []string `json:"options,omitempty"`
}

// schemas are the settings each action reads, in the order a form shows them.
var schemas = map[string][]Field{
	TypeAddTags:    {{Key: "tags", Kind: "tags", Required: true}},
	TypeRemoveTags: {{Key: "tags", Kind: "tags", Required: true}},
	TypeSetField: {
		{Key: "field", Kind: "text", Required: true},
		{Key: "value", Kind: "any", Required: true},
	},
	TypeSetContactOwner: {
		{Key: "mode", Kind: "choice", Required: true, Options: []string{"user", "conversation_assignee", "unassign"}},
		{Key: "user_id", Kind: "uuid", Required: true, When: map[string]string{"mode": "user"}},
	},
	TypeSetConversationStatus: {
		{Key: "status", Kind: "choice", Required: true, Options: []string{"open", "resolved", "snoozed"}},
		{Key: "snooze_for", Kind: "duration", Required: true, When: map[string]string{"status": "snoozed"}},
	},
	TypeAssignConversation: {
		{Key: "mode", Kind: "choice", Required: true, Options: []string{"team", "user", "unassign"}},
		{Key: "team_id", Kind: "uuid", Required: true, When: map[string]string{"mode": "team"}},
		{Key: "user_id", Kind: "uuid", Required: true, When: map[string]string{"mode": "user"}},
	},
	TypeCreateTask: {
		{Key: "title", Kind: "text", Required: true},
		{Key: "due_in", Kind: "duration"},
		{Key: "owner", Kind: "object"},
		{Key: "type_key", Kind: "text"},
		{Key: "description", Kind: "text"},
		{Key: "priority", Kind: "choice", Options: []string{"low", "normal", "high"}},
		{Key: "all_day", Kind: "boolean"},
	},
	TypeAddNote: {{Key: "content", Kind: "text", Required: true}},
	TypeNotifyUsers: {
		{Key: "recipients", Kind: "object", Required: true},
		{Key: "title", Kind: "text", Required: true},
		{Key: "body", Kind: "text"},
	},
	TypeSendMessage: {{Key: "text", Kind: "text", Required: true}},
	TypeSendTemplate: {
		{Key: "template_id", Kind: "uuid", Required: true},
		{Key: "param_mappings", Kind: "object"},
	},
	TypeCreateDeal: {
		{Key: "title", Kind: "text", Required: true},
		{Key: "value", Kind: "number"},
		{Key: "pipeline_id", Kind: "uuid"},
		{Key: "stage_id", Kind: "uuid"},
	},
	TypeMoveDealStage: {
		{Key: "stage_id", Kind: "uuid", Required: true},
		{Key: "deal_id", Kind: "uuid"},
	},
	TypeCallWebhook: {
		{Key: "url", Kind: "text", Required: true},
		{Key: "method", Kind: "choice", Options: []string{"POST", "GET", "PUT", "PATCH", "DELETE"}},
		{Key: "body", Kind: "text"},
		{Key: "headers", Kind: "object"},
		{Key: "sign", Kind: "boolean"},
		{Key: "signing_secret", Kind: "text"},
		{Key: "timeout_s", Kind: "number"},
	},
}

// Schema returns the settings an action reads.
func Schema(actionType string) []Field {
	return schemas[actionType]
}

// Schemas returns every action's settings, keyed by type.
func Schemas() map[string][]Field {
	out := make(map[string][]Field, len(schemas))
	for _, key := range Types() {
		out[key] = schemas[key]
	}
	return out
}
