package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contacts"
	"github.com/shridarpatil/whatomate/internal/messaging"
	"github.com/shridarpatil/whatomate/internal/middleware"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/utils"
	"github.com/shridarpatil/whatomate/internal/websocket"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// ============================================================================
// Unified Message Sending
// ============================================================================

// OutgoingMessageRequest is one outbound message. It is the messaging
// service's request: the handlers add nothing to it, so there is one
// definition of what a send carries.
type OutgoingMessageRequest = messaging.Request

// MessageSendOptions configures who is sending and what the App does around
// the send. The send itself — policy, persistence, transport and the
// message.sent event — is the messaging service's and is the same for every
// preset.
type MessageSendOptions struct {
	// BroadcastWebSocket pushes the new message and its status to the
	// clients that can see the contact.
	BroadcastWebSocket bool

	// TrackSLA records the send as a chatbot message for the inactivity
	// reminders.
	TrackSLA bool

	// SentByUserID sets the user who sent the message (agent and API sends).
	SentByUserID *uuid.UUID

	// SenderType records who produced the message. Every preset sets it; a
	// zero value falls back to system so a message can never be silently
	// counted as an agent reply it was not.
	SenderType models.SenderType

	// Async sends in the background and returns as soon as the message is
	// recorded. The row is updated when Meta answers.
	Async bool

	// MarkIncomingRead marks the contact's incoming messages as read after a
	// successful send, so a bot-handled exchange doesn't leave an unread
	// badge (issue #280).
	MarkIncomingRead bool
}

// DefaultSendOptions returns options suitable for agent UI sends
func DefaultSendOptions() MessageSendOptions {
	return MessageSendOptions{
		SenderType:         models.SenderAgent,
		BroadcastWebSocket: true,
		TrackSLA:           false,
		Async:              true,
	}
}

// ChatbotSendOptions returns options suitable for chatbot sends
func ChatbotSendOptions() MessageSendOptions {
	return MessageSendOptions{
		SenderType:         models.SenderBot,
		BroadcastWebSocket: true,
		TrackSLA:           true,
		Async:              false,
		MarkIncomingRead:   true,
	}
}

// APISendOptions returns options suitable for API-key sends
func APISendOptions() MessageSendOptions {
	return MessageSendOptions{
		SenderType:         models.SenderAPI,
		BroadcastWebSocket: false,
		TrackSLA:           false,
		Async:              true,
	}
}

// SLASendOptions returns options suitable for SLA system notifications
func SLASendOptions() MessageSendOptions {
	return MessageSendOptions{
		SenderType:         models.SenderSystem,
		BroadcastWebSocket: true,
		TrackSLA:           false,
		Async:              false, // Sync to ensure message is sent before continuing
	}
}

// Messaging returns the shared send service (DUP-01). Every outbound path
// goes through it, so the rules, the stored row and the events are the same
// whoever sends.
func (a *App) Messaging() *messaging.Service {
	svc := messaging.New(a.DB, a.WhatsApp)
	svc.ConversationSettings = a.inboxSettings
	return svc
}

// SendOutgoingMessage sends any kind of WhatsApp message through the
// messaging service and does the App's own work around it: the real-time
// update for the clients that can see the contact, SLA tracking and read
// marking.
//
// A refused send (outside the 24-hour window, unapproved template, missing
// values, opted out) returns the refusal and records nothing. A send Meta
// rejects is recorded as failed and returns the message with no error, so a
// chatbot flow carries on as it always has; callers that must know use
// deliverOutgoing.
func (a *App) SendOutgoingMessage(ctx context.Context, req OutgoingMessageRequest, opts MessageSendOptions) (*models.Message, error) {
	msg, err := a.deliverOutgoing(ctx, req, opts)
	if err != nil && errors.Is(err, messaging.ErrSendFailed) {
		return msg, nil
	}
	return msg, err
}

// deliverOutgoing is SendOutgoingMessage that also reports a synchronous
// send Meta rejected, wrapped in messaging.ErrSendFailed.
func (a *App) deliverOutgoing(ctx context.Context, req OutgoingMessageRequest, opts MessageSendOptions) (*models.Message, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	svc := a.Messaging()
	sendOpts := messaging.Options{
		SenderType:   senderTypeOrSystem(opts.SenderType),
		SentByUserID: opts.SentByUserID,
	}

	msg, err := svc.Prepare(ctx, &req, sendOpts)
	if err != nil {
		return nil, err
	}

	// The thread shows the message straight away, as pending.
	if opts.BroadcastWebSocket {
		a.broadcastNewMessage(req.Account.OrganizationID, msg, req.Contact)
	}
	if opts.TrackSLA {
		a.UpdateContactChatbotMessage(req.Contact.ID)
	}

	if opts.Async {
		// The goroutine settles its own copy: the caller is about to read
		// msg to build the HTTP response.
		settled := *msg
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			// Keep the caller's values (an automation's Origin) but not its
			// cancellation: the request ends before Meta answers.
			sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			a.transmitAndSettle(sendCtx, svc, &settled, &req, opts)
		}()
		return msg, nil
	}

	if sendErr := a.transmitAndSettle(ctx, svc, msg, &req, opts); sendErr != nil {
		return msg, fmt.Errorf("%w: %v", messaging.ErrSendFailed, sendErr)
	}
	return msg, nil
}

// transmitAndSettle calls Meta, records the outcome and tells the clients.
// It returns Meta's error, if any.
func (a *App) transmitAndSettle(ctx context.Context, svc *messaging.Service, msg *models.Message, req *OutgoingMessageRequest, opts MessageSendOptions) error {
	wamid, sendErr := svc.Transmit(ctx, req)
	if err := svc.Settle(ctx, msg, req, wamid, sendErr); err != nil {
		a.Log.Error("Failed to record message outcome", "error", err, "message_id", msg.ID)
	}

	if sendErr != nil {
		a.Log.Error("Failed to send message", "error", sendErr, "message_id", msg.ID, "type", msg.MessageType)
		if opts.BroadcastWebSocket {
			a.broadcastStatusUpdate(req.Account.OrganizationID, req.Contact, map[string]any{
				"message_id":    msg.ID,
				"contact_id":    req.Contact.ID,
				"status":        models.MessageStatusFailed,
				"error_message": sendErr.Error(),
			})
		}
		return sendErr
	}

	a.Log.Info("Message sent", "message_id", msg.ID, "wa_message_id", wamid, "type", msg.MessageType)
	if opts.BroadcastWebSocket {
		a.broadcastStatusUpdate(req.Account.OrganizationID, req.Contact, map[string]any{
			"message_id": msg.ID,
			"contact_id": req.Contact.ID,
			"status":     models.MessageStatusSent,
			"wamid":      wamid,
		})
	}
	// Mark the contact's incoming messages as read once a chatbot reply has
	// gone out (issue #280).
	if opts.MarkIncomingRead {
		a.markMessagesAsRead(req.Account.OrganizationID, req.Contact.ID, req.Contact)
	}
	return nil
}

// ============================================================================
// Internal Helpers
// ============================================================================

// toWhatsAppAccount converts models.WhatsAppAccount to whatsapp.Account
func (a *App) toWhatsAppAccount(account *models.WhatsAppAccount) *whatsapp.Account {
	return account.ToWAAccount()
}

// senderTypeOrSystem defaults an unset sender to system. Defaulting to agent
// would let an unattributed send inflate response-time metrics, so the safe
// fallback is the one that counts towards nothing.
func senderTypeOrSystem(s models.SenderType) models.SenderType {
	if !s.Valid() {
		return models.SenderSystem
	}
	return s
}

// broadcastStatusUpdate tells the clients that can see the contact about a
// message's delivery status.
//
// These real-time updates stay direct rather than going through the outbox
// relay: the relay's fan-out is ids-only (it is org-wide), and the inbox
// patches the bubble from this payload. Sending them to the contact's
// audience, not the whole organization, keeps the message body and error
// with the people who can open the conversation (SEC-28).
func (a *App) broadcastStatusUpdate(orgID uuid.UUID, contact *models.Contact, payload map[string]any) {
	if a.WSHub == nil || contact == nil {
		return
	}
	audience := a.FilterUsersWhoCanSeeContact(orgID, contact, a.WSHub.OnlineUserIDs(orgID))
	if len(audience) == 0 {
		return
	}
	a.WSHub.BroadcastToUsers(orgID, audience, websocket.WSMessage{
		Type:    websocket.TypeStatusUpdate,
		Payload: payload,
	})
}

// broadcastNewMessage broadcasts a new message via WebSocket
func (a *App) broadcastNewMessage(orgID uuid.UUID, msg *models.Message, contact *models.Contact) {
	if a.WSHub == nil {
		return
	}

	var assignedUserIDStr string
	if contact.AssignedUserID != nil {
		assignedUserIDStr = contact.AssignedUserID.String()
	}
	profileName := contact.ProfileName
	if a.ShouldMaskPhoneNumbers(orgID) {
		profileName = utils.MaskIfPhoneNumber(profileName)
	}

	// The conversation assignee, not just the contact owner: the person who
	// needs to know a reply landed is whoever is handling the conversation,
	// and the client had only the owner to go on (plan 10, S10).
	var conversationAssigneeID string
	var liveConv models.Conversation
	if err := a.DB.
		Where("organization_id = ? AND contact_id = ? AND status <> ? AND deleted_at IS NULL",
			orgID, contact.ID, models.ConversationResolved).
		Order("opened_at DESC").First(&liveConv).Error; err == nil && liveConv.AssigneeID != nil {
		conversationAssigneeID = liveConv.AssigneeID.String()
	}

	payload := map[string]any{
		"id":                       msg.ID.String(),
		"contact_id":               contact.ID.String(),
		"assigned_user_id":         assignedUserIDStr,
		"conversation_assignee_id": conversationAssigneeID,
		"profile_name":             profileName,
		"direction":                msg.Direction,
		"message_type":             msg.MessageType,
		"content":                  map[string]string{"body": msg.Content},
		"media_url":                messageMediaURL(msg),
		"media_mime_type":          msg.MediaMimeType,
		"media_filename":           msg.MediaFilename,
		"interactive_data":         msg.InteractiveData,
		"status":                   msg.Status,
		"wamid":                    msg.WhatsAppMessageID,
		"created_at":               msg.CreatedAt,
		"updated_at":               msg.UpdatedAt,
		"is_reply":                 msg.IsReply,
	}

	// Add interactive data
	if msg.InteractiveData != nil {
		payload["interactive_data"] = msg.InteractiveData
	}

	// Add reply context
	if msg.IsReply && msg.ReplyToMessageID != nil {
		payload["reply_to_message_id"] = msg.ReplyToMessageID.String()

		// Include reply preview for UI
		var replyToMsg models.Message
		if err := a.DB.First(&replyToMsg, msg.ReplyToMessageID).Error; err == nil {
			payload["reply_to_message"] = map[string]any{
				"id":           replyToMsg.ID.String(),
				"content":      map[string]string{"body": replyToMsg.Content},
				"message_type": replyToMsg.MessageType,
				"direction":    replyToMsg.Direction,
			}
		}
	}

	// Targeted, not org-wide (plan 10, S10). This payload carries the
	// contact's name and the message body; sending it to every connected
	// client meant every agent received every customer conversation in the
	// organization, including the ones they cannot open.
	//
	// It stays a direct broadcast rather than an outbox event: the relay's
	// fan-out carries ids only, and the inbox appends the bubble from this
	// payload without a refetch.
	msgOut := websocket.WSMessage{
		Type:    websocket.TypeNewMessage,
		Payload: payload,
	}
	audience := a.FilterUsersWhoCanSeeContact(orgID, contact, a.WSHub.OnlineUserIDs(orgID))
	if len(audience) > 0 {
		a.WSHub.BroadcastToUsers(orgID, audience, msgOut)
	}
}

// broadcastReactionUpdate tells the clients that can see the contact about a
// message's reactions.
func (a *App) broadcastReactionUpdate(orgID uuid.UUID, messageID, contactID uuid.UUID, reactions any) {
	if a.WSHub == nil {
		return
	}
	msg := websocket.WSMessage{
		Type: "reaction_update",
		Payload: map[string]any{
			"message_id": messageID.String(),
			"contact_id": contactID.String(),
			"reactions":  reactions,
		},
	}
	var contact models.Contact
	if err := a.DB.Where("id = ? AND organization_id = ?", contactID, orgID).First(&contact).Error; err != nil {
		return
	}
	audience := a.FilterUsersWhoCanSeeContact(orgID, &contact, a.WSHub.OnlineUserIDs(orgID))
	if len(audience) > 0 {
		a.WSHub.BroadcastToUsers(orgID, audience, msg)
	}
}

// sendRefusal answers an HTTP send that the messaging policy refused with a
// 400 the person can act on, and anything else with a 500.
func sendRefusal(r *fastglue.Request, err error, fallback string) error {
	if messaging.IsRefusal(err) {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, messaging.UserMessage(err), nil, "")
	}
	return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, fallback, nil, "")
}

// ============================================================================
// HTTP Handlers
// ============================================================================

// SendTemplateMessageRequest represents the request to send a template message
type SendTemplateMessageRequest struct {
	ContactID      string            `json:"contact_id"`
	PhoneNumber    string            `json:"phone_number"`    // Alternative to contact_id - send to phone directly
	TemplateName   string            `json:"template_name"`   // Template name
	TemplateID     string            `json:"template_id"`     // Alternative: template UUID
	TemplateParams map[string]string `json:"template_params"` // Named or positional params
	ButtonParams   map[string]string `json:"button_params"`   // Button index -> dynamic URL param value
	AccountName    string            `json:"account_name"`    // Optional: specific WhatsApp account

	// Header media for templates with IMAGE/VIDEO/DOCUMENT headers.
	// Three options (in priority order):
	//   1. header_media_id  — pre-uploaded WhatsApp media ID (skip upload)
	//   2. header_media_url — URL to fetch the media from (server downloads & uploads to WhatsApp)
	//   3. multipart header_file — raw file upload via multipart/form-data
	HeaderMediaID       string `json:"header_media_id"`       // Already-uploaded WhatsApp media ID
	HeaderMediaURL      string `json:"header_media_url"`      // URL to download media from
	HeaderMediaFilename string `json:"header_media_filename"` // Filename — required by Meta for DOCUMENT headers (#351)

	// Header text parameter values for TEXT headers that contain a {{var}}.
	// Meta only permits one variable in a TEXT header. Keyed by the variable's
	// name (named templates) or by "1" (positional). Optional — if absent, the
	// value is looked up in TemplateParams as a fallback.
	HeaderParams map[string]string `json:"header_params"`
}

// SendTemplateMessage sends a template message to a contact or phone number.
// Accepts either JSON body or multipart/form-data (when a header media file is included).
func (a *App) SendTemplateMessage(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceChat, models.ActionWrite)
	if err != nil {
		return nil
	}

	var req SendTemplateMessageRequest
	var headerFileData []byte
	var headerFileMimeType string
	var headerFileFilename string

	contentType := string(r.RequestCtx.Request.Header.ContentType())
	if strings.HasPrefix(contentType, "multipart/form-data") {
		// Parse multipart form — used when template has a media header
		form, err := r.RequestCtx.MultipartForm()
		if err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid multipart form", nil, "")
		}
		if v := form.Value["contact_id"]; len(v) > 0 {
			req.ContactID = v[0]
		}
		if v := form.Value["phone_number"]; len(v) > 0 {
			req.PhoneNumber = v[0]
		}
		if v := form.Value["template_name"]; len(v) > 0 {
			req.TemplateName = v[0]
		}
		if v := form.Value["template_id"]; len(v) > 0 {
			req.TemplateID = v[0]
		}
		if v := form.Value["account_name"]; len(v) > 0 {
			req.AccountName = v[0]
		}
		// Parse template_params from JSON string
		if v := form.Value["template_params"]; len(v) > 0 && v[0] != "" {
			if err := json.Unmarshal([]byte(v[0]), &req.TemplateParams); err != nil {
				return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid template_params JSON", nil, "")
			}
		}
		// Parse button_params from JSON string
		if v := form.Value["button_params"]; len(v) > 0 && v[0] != "" {
			if err := json.Unmarshal([]byte(v[0]), &req.ButtonParams); err != nil {
				return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid button_params JSON", nil, "")
			}
		}
		// Parse header_params from JSON string
		if v := form.Value["header_params"]; len(v) > 0 && v[0] != "" {
			if err := json.Unmarshal([]byte(v[0]), &req.HeaderParams); err != nil {
				return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid header_params JSON", nil, "")
			}
		}
		// Read header media file
		if files := form.File["header_file"]; len(files) > 0 {
			fh := files[0]
			f, err := fh.Open()
			if err != nil {
				return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Failed to read header file", nil, "")
			}
			defer f.Close() //nolint:errcheck
			headerFileData, err = io.ReadAll(f)
			if err != nil {
				a.Log.Error("Failed to read header file", "error", err)
				return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to read header file", nil, "")
			}
			headerFileMimeType = fh.Header.Get("Content-Type")
			if headerFileMimeType == "" {
				headerFileMimeType = "application/octet-stream"
			}
			headerFileFilename = fh.Filename
		}
		if v := form.Value["header_media_filename"]; len(v) > 0 {
			req.HeaderMediaFilename = v[0]
		}
	} else {
		if err := a.decodeRequest(r, &req); err != nil {
			return nil
		}
	}

	// Must have either contact_id or phone_number
	if req.ContactID == "" && req.PhoneNumber == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Either contact_id or phone_number is required", nil, "")
	}

	// Must have either template_name or template_id
	if req.TemplateName == "" && req.TemplateID == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Either template_name or template_id is required", nil, "")
	}

	// Get template
	var template models.Template
	if req.TemplateID != "" {
		templateID, err := uuid.Parse(req.TemplateID)
		if err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid template_id", nil, "")
		}
		t, err := findByIDAndOrg[models.Template](a.DB, r, templateID, orgID, "Template")
		if err != nil {
			return nil
		}
		template = *t
	} else {
		if err := a.DB.Where("name = ? AND organization_id = ?", req.TemplateName, orgID).First(&template).Error; err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Template not found", nil, "")
		}
	}

	isAPIKey := false
	if method, ok := r.RequestCtx.UserValue(middleware.ContextKeyAuthMethod).(string); ok && method == middleware.AuthMethodAPIKey {
		isAPIKey = true
	}

	// Get contact or use phone number directly
	var contact *models.Contact
	if req.ContactID != "" {
		cID, err := uuid.Parse(req.ContactID)
		if err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid contact_id", nil, "")
		}
		// The same visibility rule as the chat endpoints: an agent without
		// contacts:read reaches only the contacts assigned to them.
		var c models.Contact
		query := a.scopeAssignedContact(a.DB.Where("id = ? AND organization_id = ?", cID, orgID), userID, orgID)
		if err := query.First(&c).Error; err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Contact not found", nil, "")
		}
		contact = &c
	} else {
		// Through the lifecycle service (COR-18): the org's country code
		// matches "0321…" to a stored "92321…", a deleted contact is not
		// resurrected, and a new one gets its source, stage and
		// contact.created event like any other.
		actor := crmActorForUser(userID)
		source := contacts.SourceManual
		if isAPIKey {
			source = contacts.SourceAPI
		}
		c, _, err := a.Contacts().Resolve(context.Background(), orgID,
			contacts.Identity{Phone: req.PhoneNumber}, contacts.ResolveOpts{
				CreateIfMissing:    true,
				AllowRestore:       false,
				Source:             source,
				Actor:              actor,
				DefaultCountryCode: a.orgDefaultCountryCode(orgID),
			})
		if err != nil || c == nil {
			a.Log.Error("Failed to resolve contact", "error", err, "phone", req.PhoneNumber)
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create contact", nil, "")
		}
		contact = c
	}

	// Determine which WhatsApp account to use (explicit > template > contact > default)
	accountName := req.AccountName
	if accountName == "" {
		accountName = template.WhatsAppAccount
	}
	if accountName == "" && contact != nil {
		accountName = contact.WhatsAppAccount
	}

	account, err := a.resolveWhatsAppAccount(orgID, accountName)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}

	msgReq := OutgoingMessageRequest{
		Account:         account,
		Contact:         contact,
		Type:            models.MessageTypeTemplate,
		Template:        &template,
		BodyParams:      req.TemplateParams,
		HeaderParams:    req.HeaderParams,
		ButtonURLParams: req.ButtonParams,
	}

	// Approval, consent and every value the template needs, decided once by
	// the messaging service (COR-24, COR-37) — and before any header media is
	// fetched or uploaded for a send that would be refused anyway.
	svc := a.Messaging()
	if err := svc.Check(context.Background(), &msgReq); err != nil {
		return sendRefusal(r, err, "Failed to send template message")
	}

	// Resolve header media for templates with IMAGE/VIDEO/DOCUMENT headers.
	// Priority: header_media_id > header_media_url > multipart header_file
	var headerMediaID string
	var headerMediaData []byte
	var headerMimeType string
	if template.HeaderType == "IMAGE" || template.HeaderType == "VIDEO" || template.HeaderType == "DOCUMENT" {
		if req.HeaderMediaID != "" {
			// Option 1: Pre-uploaded WhatsApp media ID — use directly (no local preview)
			headerMediaID = req.HeaderMediaID
		} else if req.HeaderMediaURL != "" {
			// Option 2: Download from URL, then upload to WhatsApp
			// Safe client, size cap and type allowlist (SEC-05).
			data, mimeType, err := a.fetchTemplateHeaderMedia(template.HeaderType, req.HeaderMediaURL)
			if err != nil {
				return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
			}
			headerMediaData, headerMimeType = data, mimeType
		} else if len(headerFileData) > 0 {
			// Option 3: Multipart file upload
			headerMediaData = headerFileData
			headerMimeType = headerFileMimeType
		}

		// Upload to WhatsApp if we have raw data (options 2 & 3)
		if len(headerMediaData) > 0 {
			waAcct := a.toWhatsAppAccount(account)
			mediaID, err := a.WhatsApp.UploadMedia(context.Background(), waAcct, headerMediaData, headerMimeType, "header")
			if err != nil {
				a.Log.Error("Failed to upload template header media", "error", err)
				return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to upload header media to WhatsApp", nil, "")
			}
			headerMediaID = mediaID
		}
	}

	// Save header media locally so it can be served for chat preview
	var headerLocalPath string
	if len(headerMediaData) > 0 {
		localPath, err := a.saveMediaLocally(headerMediaData, headerMimeType, "header")
		if err != nil {
			a.Log.Error("Failed to save template header media locally", "error", err)
			// Non-fatal — message will still send, just won't show preview
		} else {
			headerLocalPath = localPath
		}
	}

	// Resolve filename for DOCUMENT headers — required by Meta (#351).
	// Caller-supplied wins, then the multipart filename.
	headerMediaFilename := req.HeaderMediaFilename
	if headerMediaFilename == "" {
		headerMediaFilename = headerFileFilename
	}
	if headerMediaFilename == "" && req.HeaderMediaURL != "" {
		if mediaURL, err := url.Parse(req.HeaderMediaURL); err == nil {
			headerMediaFilename = path.Base(mediaURL.Path)
			if headerMediaFilename == "." || headerMediaFilename == "/" {
				headerMediaFilename = ""
			}
		}
	}

	msgReq.HeaderMediaID = headerMediaID
	msgReq.HeaderMediaFilename = headerMediaFilename
	msgReq.MediaURL = headerLocalPath
	msgReq.MediaMimeType = headerMimeType

	// An API key's send is recorded as an API send, so reports and
	// automations can tell it from a person's (COR-24).
	opts := DefaultSendOptions()
	if isAPIKey {
		opts = APISendOptions()
	}
	opts.SentByUserID = &userID

	message, err := a.SendOutgoingMessage(context.Background(), msgReq, opts)
	if err != nil {
		a.Log.Error("Failed to send template message", "error", err)
		return sendRefusal(r, err, "Failed to send template message")
	}

	// Build full message response (same shape as SendMessage)
	response := MessageResponse{
		ID:              message.ID,
		ContactID:       message.ContactID,
		Direction:       message.Direction,
		MessageType:     message.MessageType,
		Content:         map[string]string{"body": message.Content},
		InteractiveData: message.InteractiveData,
		MediaURL:        message.MediaURL,
		MediaMimeType:   message.MediaMimeType,
		MediaFilename:   message.MediaFilename,
		Status:          message.Status,
		IsReply:         message.IsReply,
		WhatsAppAccount: message.WhatsAppAccount,
		CreatedAt:       message.CreatedAt,
		UpdatedAt:       message.UpdatedAt,
	}
	return r.SendEnvelope(response)
}
