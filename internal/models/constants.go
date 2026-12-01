package models

// AuditAction represents the type of audit action
type AuditAction string

const (
	AuditActionCreated AuditAction = "created"
	AuditActionUpdated AuditAction = "updated"
	AuditActionDeleted AuditAction = "deleted"

	// Four CRM operations that created/updated/deleted describes badly
	// (plan 10, 4.10). A merge is not an update to one contact — it ends
	// another one. Assigning work, starting a campaign and importing a file
	// are the changes people go to an audit log to find, and recording them
	// all as "updated" leaves them indistinguishable from a rename.
	AuditActionMerged   AuditAction = "merged"
	AuditActionAssigned AuditAction = "assigned"
	AuditActionStarted  AuditAction = "started"
	AuditActionImported AuditAction = "imported"
)

// TeamRole represents a user's role within a specific team (not organizational role)
type TeamRole string

const (
	TeamRoleManager TeamRole = "manager"
	TeamRoleAgent   TeamRole = "agent"
)

// Direction represents message direction
type Direction string

const (
	DirectionIncoming Direction = "incoming"
	DirectionOutgoing Direction = "outgoing"
)

// SenderType records who produced a message (plan 10, S4).
//
// Direction alone cannot answer the questions the product needs to ask. An
// outgoing message may come from an agent, the chatbot, an automation, a
// campaign, an SLA notice or the public API, and response-time metrics,
// "no agent reply" triggers and agent analytics must count only real agent
// replies. SentByUserID cannot stand in for this: it is also set for API-key
// sends, so today those paths are indistinguishable.
type SenderType string

const (
	// SenderContact is an inbound message from the customer.
	SenderContact SenderType = "contact"
	// SenderAgent is a human agent replying from the inbox. Only this type
	// counts towards first-response and agent analytics.
	SenderAgent SenderType = "agent"
	// SenderBot is the chatbot or a flow.
	SenderBot SenderType = "bot"
	// SenderAutomation is an automation rule action.
	SenderAutomation SenderType = "automation"
	// SenderCampaign is a bulk campaign send from the worker.
	SenderCampaign SenderType = "campaign"
	// SenderSystem is a product-generated message: SLA warnings,
	// out-of-hours replies, client-inactivity nudges.
	SenderSystem SenderType = "system"
	// SenderAPI is a send made with an API key.
	SenderAPI SenderType = "api"
	// SenderEcho is an outgoing message made in the WhatsApp Business app
	// and echoed back to us, not sent by this product.
	SenderEcho SenderType = "echo"
)

// CountsAsAgentReply reports whether a message counts as a human agent
// response for SLA and analytics purposes.
func (s SenderType) CountsAsAgentReply() bool {
	return s == SenderAgent
}

// Valid reports whether the sender type is one of the known values.
func (s SenderType) Valid() bool {
	switch s {
	case SenderContact, SenderAgent, SenderBot, SenderAutomation,
		SenderCampaign, SenderSystem, SenderAPI, SenderEcho:
		return true
	}
	return false
}

// MessageType represents the type of WhatsApp message
type MessageType string

const (
	MessageTypeText        MessageType = "text"
	MessageTypeImage       MessageType = "image"
	MessageTypeVideo       MessageType = "video"
	MessageTypeAudio       MessageType = "audio"
	MessageTypeDocument    MessageType = "document"
	MessageTypeTemplate    MessageType = "template"
	MessageTypeInteractive MessageType = "interactive"
	MessageTypeFlow        MessageType = "flow"
	MessageTypeReaction    MessageType = "reaction"
	MessageTypeLocation    MessageType = "location"
	MessageTypeContact     MessageType = "contact"
)

// MessageStatus represents the delivery status of a message
type MessageStatus string

const (
	MessageStatusPending   MessageStatus = "pending"
	MessageStatusSent      MessageStatus = "sent"
	MessageStatusDelivered MessageStatus = "delivered"
	MessageStatusRead      MessageStatus = "read"
	MessageStatusFailed    MessageStatus = "failed"
	MessageStatusReceived  MessageStatus = "received"

	// MessageStatusSending is used only by campaign recipients. A worker has
	// claimed the recipient and is calling Meta; no other job may send to it.
	// See the state machine on worker.HandleRecipientJob.
	MessageStatusSending MessageStatus = "sending"
)

// AIProvider represents supported AI providers
type AIProvider string

const (
	AIProviderOpenAI    AIProvider = "openai"
	AIProviderAnthropic AIProvider = "anthropic"
	AIProviderGoogle    AIProvider = "google"
)

// MatchType represents keyword matching strategies
type MatchType string

const (
	MatchTypeExact      MatchType = "exact"
	MatchTypeContains   MatchType = "contains"
	MatchTypeStartsWith MatchType = "starts_with"
	MatchTypeRegex      MatchType = "regex"
)

// ResponseType represents chatbot response types
type ResponseType string

const (
	ResponseTypeText     ResponseType = "text"
	ResponseTypeTemplate ResponseType = "template"
	ResponseTypeMedia    ResponseType = "media"
	ResponseTypeFlow     ResponseType = "flow"
	ResponseTypeScript   ResponseType = "script"
	ResponseTypeTransfer ResponseType = "transfer"
)

// FlowStepType represents chatbot flow step message types
type FlowStepType string

const (
	FlowStepTypeText         FlowStepType = "text"
	FlowStepTypeTemplate     FlowStepType = "template"
	FlowStepTypeScript       FlowStepType = "script"
	FlowStepTypeAPIFetch     FlowStepType = "api_fetch"
	FlowStepTypeButtons      FlowStepType = "buttons"
	FlowStepTypeTransfer     FlowStepType = "transfer"
	FlowStepTypeWhatsAppFlow FlowStepType = "whatsapp_flow"
)

// SessionStatus represents chatbot session states
type SessionStatus string

const (
	SessionStatusActive    SessionStatus = "active"
	SessionStatusCompleted SessionStatus = "completed"
	SessionStatusCancelled SessionStatus = "cancelled"
	SessionStatusTimeout   SessionStatus = "timeout"
)

// TransferStatus represents agent transfer states
type TransferStatus string

const (
	TransferStatusActive  TransferStatus = "active"
	TransferStatusResumed TransferStatus = "resumed"
	TransferStatusExpired TransferStatus = "expired"
)

// TransferSource represents how a transfer was initiated
type TransferSource string

const (
	TransferSourceManual          TransferSource = "manual"
	TransferSourceFlow            TransferSource = "flow"
	TransferSourceKeyword         TransferSource = "keyword"
	TransferSourceChatbotDisabled TransferSource = "chatbot_disabled"
	// TransferSourceAutomation is a transfer an automation rule asked for
	// (plan 08). It is distinct from "manual" because nobody clicked it, and
	// a queue full of unexplained transfers is a queue nobody trusts.
	TransferSourceAutomation TransferSource = "automation"
)

// CampaignStatus represents bulk message campaign states
type CampaignStatus string

const (
	CampaignStatusDraft      CampaignStatus = "draft"
	CampaignStatusScheduled  CampaignStatus = "scheduled"
	CampaignStatusQueued     CampaignStatus = "queued"
	CampaignStatusProcessing CampaignStatus = "processing"
	CampaignStatusPaused     CampaignStatus = "paused"
	CampaignStatusCompleted  CampaignStatus = "completed"
	CampaignStatusCancelled  CampaignStatus = "cancelled"
	CampaignStatusFailed     CampaignStatus = "failed"
)

// TemplateStatus represents WhatsApp template approval states
type TemplateStatus string

const (
	TemplateStatusPending  TemplateStatus = "PENDING"
	TemplateStatusApproved TemplateStatus = "APPROVED"
	TemplateStatusRejected TemplateStatus = "REJECTED"
)

// TemplateCategory represents WhatsApp template categories
type TemplateCategory string

const (
	TemplateCategoryMarketing      TemplateCategory = "MARKETING"
	TemplateCategoryUtility        TemplateCategory = "UTILITY"
	TemplateCategoryAuthentication TemplateCategory = "AUTHENTICATION"
)

// ContextType represents AI context types
type ContextType string

const (
	ContextTypeStatic ContextType = "static"
	ContextTypeAPI    ContextType = "api"
	// ContextTypeContactProfile gives the model what the CRM already knows
	// about the person it is talking to (plan 10, 4.3).
	//
	// Opt-in per context and per field: a language model is an external
	// service, and "everything we hold about this customer" is not a
	// reasonable default payload to send one.
	ContextTypeContactProfile ContextType = "contact_profile"
)

// KnownContextType reports whether a context type is one the processor builds.
func KnownContextType(value ContextType) bool {
	switch value {
	case ContextTypeStatic, ContextTypeAPI, ContextTypeContactProfile:
		return true
	}
	return false
}

// InputType represents chatbot flow step input types
type InputType string

const (
	InputTypeNone         InputType = "none"
	InputTypeText         InputType = "text"
	InputTypeNumber       InputType = "number"
	InputTypeEmail        InputType = "email"
	InputTypePhone        InputType = "phone"
	InputTypeDate         InputType = "date"
	InputTypeSelect       InputType = "select"
	InputTypeButton       InputType = "button"
	InputTypeWhatsAppFlow InputType = "whatsapp_flow"
)

// AssignmentStrategy represents team assignment strategies
type AssignmentStrategy string

const (
	AssignmentStrategyRoundRobin   AssignmentStrategy = "round_robin"
	AssignmentStrategyLoadBalanced AssignmentStrategy = "load_balanced"
	AssignmentStrategyManual       AssignmentStrategy = "manual"
)

// SSOProviderType represents supported SSO providers
type SSOProviderType string

const (
	SSOProviderGoogle    SSOProviderType = "google"
	SSOProviderMicrosoft SSOProviderType = "microsoft"
	SSOProviderGitHub    SSOProviderType = "github"
	SSOProviderFacebook  SSOProviderType = "facebook"
	SSOProviderCustom    SSOProviderType = "custom"
)

// WebhookEvent represents webhook event types
type WebhookEvent string

const (
	WebhookEventMessageIncoming  WebhookEvent = "message.incoming"
	WebhookEventMessageOutgoing  WebhookEvent = "message.outgoing"
	WebhookEventMessageSent      WebhookEvent = "message.sent"
	WebhookEventContactCreated   WebhookEvent = "contact.created"
	WebhookEventContactUpdated   WebhookEvent = "contact.updated"
	WebhookEventTransferCreated  WebhookEvent = "transfer.created"
	WebhookEventTransferResumed  WebhookEvent = "transfer.resumed"
	WebhookEventTransferAssigned WebhookEvent = "transfer.assigned"
)

// ActionType represents custom action types
type ActionType string

const (
	ActionTypeWebhook    ActionType = "webhook"
	ActionTypeURL        ActionType = "url"
	ActionTypeJavascript ActionType = "javascript"
)
