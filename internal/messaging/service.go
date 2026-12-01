package messaging

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/conversation"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/templateutil"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
	"gorm.io/gorm"
)

// ErrSendFailed wraps a transport failure: the message was allowed and
// recorded, and WhatsApp did not accept it. The message row is marked failed
// with Meta's reason.
var ErrSendFailed = errors.New("messaging: WhatsApp did not accept the message")

// Service sends WhatsApp messages and records them (DUP-01, DUP-02).
//
// Every outbound path — agent chat, the template API, the chatbot, SLA
// notices, automations, the campaign worker, reactions and call-permission
// requests — goes through it, so the answer to "may we send this?", the shape
// of the stored row, the inbox preview and the message.sent event are the same
// whoever sends. It needs only a database and the WhatsApp client, so the
// campaign worker, which has no *App, uses it too.
//
// A send has three steps, exposed separately because the campaign worker has
// to record its own recipient state between them:
//
//  1. Prepare: the policy check, then the pending message row.
//  2. Transmit: the call to Meta.
//  3. Settle: on success, in one transaction, the sent status and Meta's id,
//     the contact's last-message fields and preview, the conversation link
//     and the message.sent event (COR-33); on failure, the failed status and
//     Meta's reason.
//
// The row is written before Meta is called, because a delivery-status webhook
// can arrive before the send call returns and must find it. Everything that
// says "this message went out" is written after Meta accepts it, not before: a
// message that never left must not tell webhooks and automations it was sent,
// count against the conversation as somebody having replied, or move the
// contact to the top of the inbox.
//
// Events are published through s.DB.WithContext(ctx), so a send made inside an
// automation's action carries the rule's Origin (crmevents.WithOrigin).
type Service struct {
	DB       *gorm.DB
	WhatsApp *whatsapp.Client

	// ConversationSettings resolves an organization's inbox rules. Nil uses
	// the defaults, which is what the campaign worker has.
	ConversationSettings func(orgID uuid.UUID) conversation.Settings

	// Now is the clock. Nil is time.Now.
	Now func() time.Time
}

// New builds a Service.
func New(db *gorm.DB, wa *whatsapp.Client) *Service {
	return &Service{DB: db, WhatsApp: wa}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// conversations returns the conversation service bound to a transaction, so
// its writes commit with the message.
func (s *Service) conversations(tx *gorm.DB) *conversation.Service {
	svc := conversation.New(tx)
	svc.SettingsFor = s.ConversationSettings
	return svc
}

// Request is one outbound message.
type Request struct {
	Account *models.WhatsAppAccount
	Contact *models.Contact

	// Type selects which of the fields below are used.
	Type models.MessageType

	// Text.
	Content string

	// Media (image, video, audio, document).
	MediaID       string // WhatsApp media id, if already uploaded
	MediaData     []byte // raw bytes to upload when MediaID is empty
	MediaURL      string // local storage path, for the chat bubble
	MediaMimeType string
	MediaFilename string
	Caption       string

	// Interactive: "button", "list", "cta_url", "voice_call" or
	// "call_permission_request".
	InteractiveType  string
	BodyText         string
	Buttons          []whatsapp.Button
	ButtonText       string
	URL              string
	DisplayText      string
	TTLMinutes       int
	VoiceCallPayload string

	// Template.
	Template            *models.Template
	BodyParams          map[string]string
	HeaderParams        map[string]string
	HeaderMediaID       string
	HeaderMediaFilename string
	ButtonURLParams     map[string]string // button index -> value

	// WhatsApp Flow.
	FlowID          string
	FlowHeader      string
	FlowCTA         string
	FlowToken       string
	FlowFirstScreen string

	ReplyToMessage *models.Message

	// Stored on the row as is: the campaign worker records which campaign and
	// which raw recipient values a message came from.
	Metadata       models.JSONB
	TemplateParams models.JSONB
}

// Options says who is sending.
type Options struct {
	// SenderType is required in spirit: agent, api, bot, automation,
	// campaign or system. An invalid value is stored as system, so a
	// message is never silently counted as an agent reply it was not.
	SenderType models.SenderType

	// SentByUserID is the user behind an agent or API send.
	SentByUserID *uuid.UUID
}

// Check applies the send policy to a request without sending anything.
//
// A template is checked for approval, consent and every value it needs; any
// other message needs the customer's 24-hour window to be open. It fills an
// authentication template's OTP button from the code, the way the transport
// sends it, so it may change req.ButtonURLParams.
func (s *Service) Check(ctx context.Context, req *Request) error {
	if req.Account == nil {
		return errors.New("messaging: no WhatsApp account to send from")
	}
	if req.Type == models.MessageTypeTemplate {
		if req.Template == nil {
			return ErrTemplateMissing
		}
		req.ButtonURLParams = FillOTPButton(req.Template, req.BodyParams, req.ButtonURLParams)
		return CheckTemplate(req.Template, req.Contact, &TemplateValues{
			Body:    req.BodyParams,
			Header:  req.HeaderParams,
			Buttons: req.ButtonURLParams,
		})
	}

	err := CheckFreeText(req.Contact, s.now())
	if errors.Is(err, ErrOutsideServiceWindow) && req.Contact.ID != uuid.Nil {
		// The caller's copy of the contact may predate the customer's latest
		// message (a chatbot reply loads the contact before the message is
		// saved). The stored value is the one that counts.
		var stored models.Contact
		if s.DB.WithContext(ctx).Select("id", "last_inbound_at").
			Where("id = ?", req.Contact.ID).First(&stored).Error == nil && stored.LastInboundAt != nil {
			req.Contact.LastInboundAt = stored.LastInboundAt
			err = CheckFreeText(req.Contact, s.now())
		}
	}
	return err
}

// Prepare checks the policy and records the message as pending, before Meta
// is called: a delivery-status webhook can arrive before the send call
// returns, and must find the row.
func (s *Service) Prepare(ctx context.Context, req *Request, opts Options) (*models.Message, error) {
	if req.Contact == nil {
		return nil, ErrNoRecipient
	}
	if err := s.Check(ctx, req); err != nil {
		return nil, err
	}

	msg := BuildMessage(req, opts)
	if err := s.DB.WithContext(ctx).Create(msg).Error; err != nil {
		return nil, fmt.Errorf("failed to create message: %w", err)
	}
	return msg, nil
}

// Transmit sends the request to Meta and returns its message id.
func (s *Service) Transmit(ctx context.Context, req *Request) (string, error) {
	if s.WhatsApp == nil {
		return "", errors.New("messaging: no WhatsApp client")
	}
	wa := req.Account.ToWAAccount()
	rcpt := whatsapp.Recipient{Phone: req.Contact.PhoneNumber, BSUID: req.Contact.BSUID}

	var replyTo string
	if req.ReplyToMessage != nil {
		replyTo = req.ReplyToMessage.WhatsAppMessageID
	}

	switch req.Type {
	case models.MessageTypeText:
		return s.WhatsApp.SendTextMessage(ctx, wa, rcpt, req.Content, replyTo)

	case models.MessageTypeImage, models.MessageTypeVideo, models.MessageTypeAudio, models.MessageTypeDocument:
		mediaID := req.MediaID
		if mediaID == "" && len(req.MediaData) > 0 {
			var err error
			mediaID, err = s.WhatsApp.UploadMedia(ctx, wa, req.MediaData, req.MediaMimeType, req.MediaFilename)
			if err != nil {
				return "", fmt.Errorf("failed to upload media: %w", err)
			}
		}
		switch req.Type {
		case models.MessageTypeImage:
			return s.WhatsApp.SendImageMessage(ctx, wa, rcpt, mediaID, req.Caption)
		case models.MessageTypeVideo:
			return s.WhatsApp.SendVideoMessage(ctx, wa, rcpt, mediaID, req.Caption)
		case models.MessageTypeAudio:
			return s.WhatsApp.SendAudioMessage(ctx, wa, rcpt, mediaID)
		default:
			return s.WhatsApp.SendDocumentMessage(ctx, wa, rcpt, mediaID, req.MediaFilename, req.Caption)
		}

	case models.MessageTypeInteractive:
		switch req.InteractiveType {
		case "cta_url":
			return s.WhatsApp.SendCTAURLButton(ctx, wa, rcpt, req.BodyText, req.ButtonText, req.URL)
		case "voice_call":
			return s.WhatsApp.SendVoiceCallButton(ctx, wa, rcpt, req.BodyText, req.DisplayText, req.TTLMinutes, req.VoiceCallPayload)
		case "call_permission_request":
			return s.WhatsApp.SendCallPermissionRequest(ctx, wa, rcpt, req.BodyText)
		default: // "button" or "list"
			return s.WhatsApp.SendInteractiveButtons(ctx, wa, rcpt, req.BodyText, req.Buttons)
		}

	case models.MessageTypeTemplate:
		components, err := TemplateComponents(req)
		if err != nil {
			return "", err
		}
		return s.WhatsApp.SendTemplateMessage(ctx, wa, rcpt, req.Template.Name, req.Template.Language, components)

	case models.MessageTypeFlow:
		if req.FlowID == "" {
			return "", fmt.Errorf("flow ID is required for flow messages")
		}
		return s.WhatsApp.SendFlowMessage(ctx, wa, rcpt, req.FlowID, req.FlowHeader, req.BodyText, req.FlowCTA, req.FlowToken, req.FlowFirstScreen)
	}
	return "", fmt.Errorf("unsupported message type: %s", req.Type)
}

// TemplateComponents builds the components Meta needs for a template send:
// header, body, auto-generated buttons (Flow) and the dynamic URL / OTP
// button values. Every template path builds them here, so a dynamic URL button
// works from a campaign as it does from the API (COR-23).
func TemplateComponents(req *Request) ([]map[string]any, error) {
	if req.Template == nil {
		return nil, fmt.Errorf("template is required for template messages")
	}
	components, err := whatsapp.BuildTemplateComponents(
		req.BodyParams,
		req.Template.HeaderType, req.Template.HeaderContent,
		req.HeaderParams,
		req.HeaderMediaID, req.HeaderMediaFilename,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to build template components: %w", err)
	}
	components = append(components, whatsapp.AutoButtonComponents(req.Template.Buttons)...)
	components = append(components, whatsapp.ButtonURLParamsToComponents(req.ButtonURLParams, req.Template.Buttons)...)
	return components, nil
}

// Settle records the outcome of a send on msg.
//
// On success the sent status, Meta's id, the conversation link and the
// message.sent event commit together. If that transaction fails the status and
// id are still written on their own — the message did go out — and the error
// is returned for the caller to log.
func (s *Service) Settle(ctx context.Context, msg *models.Message, req *Request, wamid string, sendErr error) error {
	db := s.DB.WithContext(ctx)
	if sendErr != nil {
		msg.Status = models.MessageStatusFailed
		msg.ErrorMessage = sendErr.Error()
		return db.Model(&models.Message{}).Where("id = ?", msg.ID).Updates(map[string]any{
			"status":        models.MessageStatusFailed,
			"error_message": msg.ErrorMessage,
		}).Error
	}

	msg.Status = models.MessageStatusSent
	msg.WhatsAppMessageID = wamid
	now := s.now()
	preview := Preview(msg)
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.Message{}).Where("id = ?", msg.ID).Updates(map[string]any{
			"status":               models.MessageStatusSent,
			"whats_app_message_id": wamid,
		}).Error; err != nil {
			return err
		}
		// last_message_at only, never last_inbound_at: our sending does not
		// open the customer's window (COR-02).
		if err := tx.Model(&models.Contact{}).Where("id = ?", msg.ContactID).Updates(map[string]any{
			"last_message_at":      now,
			"last_message_preview": preview,
		}).Error; err != nil {
			return err
		}
		// A message that left counts against the conversation; one that
		// failed does not, which is why this is here and not in Prepare.
		conv, err := s.conversations(tx).RecordOutbound(ctx, msg.OrganizationID, msg.ContactID,
			msg.SenderType, msg.SentByUserID, s.now().UTC())
		if err != nil {
			return fmt.Errorf("record outbound conversation: %w", err)
		}
		if conv != nil {
			if err := tx.Model(&models.Message{}).Where("id = ?", msg.ID).
				Update("conversation_id", conv.ID.String()).Error; err != nil {
				return err
			}
			msg.ConversationID = conv.ID.String()
		}
		return crmevents.PublishTx(tx, MessageEvent(string(models.WebhookEventMessageSent),
			ActorFor(msg.SenderType, msg.SentByUserID), msg, req.Contact, req.Account))
	})
	if err != nil {
		if uerr := db.Model(&models.Message{}).Where("id = ?", msg.ID).Updates(map[string]any{
			"status":               models.MessageStatusSent,
			"whats_app_message_id": wamid,
		}).Error; uerr != nil {
			return errors.Join(err, uerr)
		}
		return err
	}
	return nil
}

// Send prepares, transmits and settles a message synchronously.
//
// A refused send returns the refusal and no message. A send Meta rejected
// returns the failed message and an error wrapping ErrSendFailed.
func (s *Service) Send(ctx context.Context, req *Request, opts Options) (*models.Message, error) {
	msg, err := s.Prepare(ctx, req, opts)
	if err != nil {
		return nil, err
	}
	wamid, sendErr := s.Transmit(ctx, req)
	settleErr := s.Settle(ctx, msg, req, wamid, sendErr)
	if sendErr != nil {
		return msg, fmt.Errorf("%w: %v", ErrSendFailed, sendErr)
	}
	return msg, settleErr
}

// SendReaction reacts to a message through the WhatsApp client (COR-34),
// addressing the contact by BSUID as well as phone, and returns Meta's error
// to the caller.
func (s *Service) SendReaction(ctx context.Context, account *models.WhatsAppAccount, contact *models.Contact, target *models.Message, emoji string) error {
	if s.WhatsApp == nil {
		return errors.New("messaging: no WhatsApp client")
	}
	if account == nil || contact == nil || target == nil {
		return errors.New("messaging: reaction needs an account, a contact and a message")
	}
	rcpt := whatsapp.Recipient{Phone: contact.PhoneNumber, BSUID: contact.BSUID}
	return s.WhatsApp.SendReaction(ctx, account.ToWAAccount(), rcpt, target.WhatsAppMessageID, emoji)
}

// BuildMessage builds the pending row for a request.
func BuildMessage(req *Request, opts Options) *models.Message {
	sender := opts.SenderType
	if !sender.Valid() {
		sender = models.SenderSystem
	}
	msg := &models.Message{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  req.Account.OrganizationID,
		WhatsAppAccount: req.Account.Name,
		ContactID:       req.Contact.ID,
		Direction:       models.DirectionOutgoing,
		MessageType:     req.Type,
		Status:          models.MessageStatusPending,
		SentByUserID:    opts.SentByUserID,
		SenderType:      sender,
		TemplateParams:  req.TemplateParams,
	}

	switch req.Type {
	case models.MessageTypeText:
		msg.Content = req.Content

	case models.MessageTypeImage, models.MessageTypeVideo, models.MessageTypeAudio, models.MessageTypeDocument:
		msg.Content = req.Caption
		msg.MediaURL = req.MediaURL
		msg.MediaMimeType = req.MediaMimeType
		msg.MediaFilename = req.MediaFilename

	case models.MessageTypeInteractive:
		msg.Content = req.BodyText
		msg.InteractiveData = interactiveData(req)

	case models.MessageTypeFlow:
		msg.Content = req.BodyText
		msg.InteractiveData = models.JSONB{
			"type":        "flow",
			"body":        req.BodyText,
			"button_text": req.FlowCTA,
			"flow_id":     req.FlowID,
		}

	case models.MessageTypeTemplate:
		if req.Template != nil {
			// The rendered text, so the thread shows what the customer read.
			content := templateutil.ReplaceWithStringParams(req.Template.BodyContent, req.BodyParams)
			if content == "" {
				content = templateLabel(req.Template)
			}
			msg.Content = content
			msg.TemplateName = req.Template.Name
			msg.Metadata = models.JSONB{
				"template_name": req.Template.Name,
				"template_id":   req.Template.ID.String(),
			}
			if req.MediaURL != "" {
				msg.MediaURL = req.MediaURL
				msg.MediaMimeType = req.MediaMimeType
				// The DOCUMENT header's filename, or the bubble shows the
				// literal "Document" for a file the customer got by name.
				msg.MediaFilename = req.HeaderMediaFilename
			}
			if len(req.Template.Buttons) > 0 {
				msg.InteractiveData = interactiveData(req)
			}
		}
	}

	if len(req.Metadata) > 0 {
		if msg.Metadata == nil {
			msg.Metadata = models.JSONB{}
		}
		maps.Copy(msg.Metadata, req.Metadata)
	}

	if req.ReplyToMessage != nil {
		msg.IsReply = true
		replyID := req.ReplyToMessage.ID
		msg.ReplyToMessageID = &replyID
	}
	return msg
}

// interactiveData is what the chat bubble renders for interactive and
// template messages.
func interactiveData(req *Request) models.JSONB {
	if req.Template != nil && len(req.Template.Buttons) > 0 {
		buttons := make([]any, len(req.Template.Buttons))
		for i, btn := range req.Template.Buttons {
			btnMap, ok := btn.(map[string]any)
			if !ok {
				buttons[i] = btn
				continue
			}
			resolved := make(map[string]any, len(btnMap))
			maps.Copy(resolved, btnMap)
			if resolved["type"] == "URL" {
				if urlStr, ok := resolved["url"].(string); ok {
					if val, exists := req.ButtonURLParams[strconv.Itoa(i)]; exists {
						resolved["url"] = templateutil.ParameterPattern.ReplaceAllString(urlStr, val)
					}
				}
			}
			buttons[i] = resolved
		}
		return models.JSONB{"type": "button", "buttons": buttons}
	}

	switch req.InteractiveType {
	case "cta_url":
		return models.JSONB{
			"type":        "cta_url",
			"body":        req.BodyText,
			"button_text": req.ButtonText,
			"url":         req.URL,
		}
	case "voice_call":
		// Not the payload: it carries server-only routing context.
		out := models.JSONB{
			"type":         "voice_call",
			"body":         req.BodyText,
			"display_text": req.DisplayText,
		}
		if req.TTLMinutes > 0 {
			out["ttl_minutes"] = req.TTLMinutes
		}
		return out
	case "call_permission_request":
		return models.JSONB{"type": "call_permission_request", "body": req.BodyText}
	case "list":
		rows := make([]any, len(req.Buttons))
		for i, btn := range req.Buttons {
			rows[i] = map[string]string{"id": btn.ID, "title": btn.Title}
		}
		return models.JSONB{"type": "list", "body": req.BodyText, "rows": rows}
	default:
		buttons := make([]any, len(req.Buttons))
		for i, btn := range req.Buttons {
			buttons[i] = map[string]string{"id": btn.ID, "title": btn.Title}
		}
		return models.JSONB{"type": "button", "body": req.BodyText, "buttons": buttons}
	}
}

func templateLabel(t *models.Template) string {
	name := t.DisplayName
	if name == "" {
		name = t.Name
	}
	return "[Template: " + name + "]"
}

// PreviewLength is the longest inbox preview line, in characters.
const PreviewLength = 100

// Preview is the inbox's one-line summary of a message.
//
// One format for every path (DUP-02): the inbox showed "[Template: X]" for a
// template sent from the chat and "Template: X" for the same template sent by
// a campaign, and "[image]" for a photo the customer sent but its caption for
// one an agent sent.
func Preview(msg *models.Message) string {
	if msg == nil {
		return ""
	}
	label := func(name string) string {
		if strings.TrimSpace(msg.Content) != "" {
			return truncate(msg.Content)
		}
		return "[" + name + "]"
	}
	switch msg.MessageType {
	case models.MessageTypeImage:
		return label("Image")
	case models.MessageTypeVideo:
		return label("Video")
	case models.MessageTypeAudio:
		return "[Audio]"
	case models.MessageTypeDocument:
		if msg.MediaFilename != "" {
			return truncate("[Document: " + msg.MediaFilename + "]")
		}
		return label("Document")
	case models.MessageTypeTemplate:
		if strings.TrimSpace(msg.Content) != "" {
			return truncate(msg.Content)
		}
		if msg.TemplateName != "" {
			return "[Template: " + msg.TemplateName + "]"
		}
		return "[Template]"
	case models.MessageTypeLocation:
		return label("Location")
	case models.MessageTypeContact:
		return "[Contact]"
	case models.MessageTypeReaction:
		return label("Reaction")
	}
	if strings.TrimSpace(msg.Content) != "" {
		return truncate(msg.Content)
	}
	if msg.MessageType == "" {
		return "[Message]"
	}
	t := string(msg.MessageType)
	return "[" + strings.ToUpper(t[:1]) + t[1:] + "]"
}

func truncate(s string) string {
	if utf8.RuneCountInString(s) <= PreviewLength {
		return s
	}
	runes := []rune(s)
	return string(runes[:PreviewLength-3]) + "..."
}

// ActorFor derives the event actor from who sent a message (COR-35). An
// automation's send used to be recorded as a system send, which read as "the
// product did this" and hid the chain loop protection follows.
func ActorFor(sender models.SenderType, userID *uuid.UUID) crmevents.Actor {
	switch sender {
	case models.SenderAgent:
		if userID != nil {
			return crmevents.UserActor(*userID, "")
		}
	case models.SenderAPI:
		return crmevents.Actor{Type: crmevents.ActorAPI, ID: userID}
	case models.SenderBot:
		return crmevents.BotActor()
	case models.SenderAutomation:
		return crmevents.Actor{Type: crmevents.ActorAutomation}
	}
	if userID != nil {
		return crmevents.UserActor(*userID, "")
	}
	return crmevents.SystemActor()
}

// MessageEvent builds a message.* event in the payload shape webhook
// subscribers already receive, plus the sender type.
func MessageEvent(eventType string, actor crmevents.Actor, msg *models.Message, contact *models.Contact, account *models.WhatsAppAccount) crmevents.Event {
	data := map[string]any{
		"message_id":       msg.ID.String(),
		"contact_id":       msg.ContactID.String(),
		"message_type":     string(msg.MessageType),
		"content":          msg.Content,
		"direction":        string(msg.Direction),
		"sender_type":      string(msg.SenderType),
		"whatsapp_account": msg.WhatsAppAccount,
	}
	if contact != nil {
		data["contact_phone"] = contact.PhoneNumber
		data["contact_name"] = contact.ProfileName
	}
	if account != nil && account.Name != "" {
		data["whatsapp_account"] = account.Name
	}
	if msg.MediaURL != "" {
		// The API path, never the storage path.
		data["media_url"] = "/api/media/" + msg.ID.String()
		data["media_mime_type"] = msg.MediaMimeType
		if msg.MediaFilename != "" {
			data["media_filename"] = msg.MediaFilename
		}
	}
	if msg.SentByUserID != nil {
		data["sent_by_user_id"] = msg.SentByUserID.String()
	}
	if msg.ConversationID != "" {
		data["conversation_id"] = msg.ConversationID
	}
	return crmevents.New(msg.OrganizationID, eventType, actor, data).
		ForContact(msg.ContactID).About(crmevents.SubjectMessage, msg.ID)
}
