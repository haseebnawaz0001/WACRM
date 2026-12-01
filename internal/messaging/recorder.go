package messaging

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrDuplicate is returned when a message with the same WhatsApp id has
// already been recorded. Meta delivers some webhooks more than once.
var ErrDuplicate = errors.New("messaging: message already recorded")

// Received is a message that reached us from WhatsApp rather than being sent
// by this product: a customer's inbound message, or an echo of one somebody
// sent from the WhatsApp Business app.
type Received struct {
	Account           *models.WhatsAppAccount
	Contact           *models.Contact
	WhatsAppMessageID string
	Type              models.MessageType
	Content           string
	MediaURL          string
	MediaMimeType     string
	MediaFilename     string
	// ReplyToWAMID is the WhatsApp id of the message this one quotes.
	ReplyToWAMID string
	// BotActive says the chatbot will answer. The conversation is marked
	// bot-handled and the message pre-marked read, so the unread badge does
	// not flash before the bot replies (issue #280).
	BotActive bool
	// At is when it happened. Zero is now.
	At time.Time
}

// RecordInbound records a customer's message (DUP-02).
//
// The row, the conversation it opens or reopens, the contact's last-message
// fields — including last_inbound_at, which opens the 24-hour window — and the
// message.incoming event commit in one transaction (COR-33). A failure part
// way used to leave a message attached to no conversation, or a contact whose
// preview was stale.
func (s *Service) RecordInbound(ctx context.Context, in Received) (*models.Message, *models.Conversation, error) {
	at := in.At
	if at.IsZero() {
		at = s.now()
	}
	status := models.MessageStatusReceived
	if in.BotActive {
		status = models.MessageStatusRead
	}
	msg := s.receivedRow(ctx, in, models.DirectionIncoming, models.SenderContact, status)
	preview := Preview(msg)

	var conv *models.Conversation
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Insert-or-ignore against the unique WhatsApp-message-id index
		// (COR-04). Meta redelivers webhooks, and two replicas can each
		// receive one copy: the second insert is a no-op and the caller is
		// told, so the chatbot does not answer the same message twice. A
		// check-then-insert raced.
		created := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(msg)
		if created.Error != nil {
			return created.Error
		}
		if created.RowsAffected == 0 {
			return ErrDuplicate
		}
		var err error
		conv, err = s.conversations(tx).TouchInbound(ctx, in.Account.OrganizationID, in.Contact.ID,
			in.Account.Name, at, in.BotActive)
		if err != nil {
			return err
		}
		if conv != nil {
			if err := tx.Model(&models.Message{}).Where("id = ?", msg.ID).
				Update("conversation_id", conv.ID.String()).Error; err != nil {
				return err
			}
			msg.ConversationID = conv.ID.String()
		}
		if err := tx.Model(&models.Contact{}).Where("id = ?", in.Contact.ID).Updates(map[string]any{
			"last_message_at":      at,
			"last_message_preview": preview,
			"is_read":              false,
			"whats_app_account":    in.Account.Name,
			"last_inbound_at":      at,
		}).Error; err != nil {
			return err
		}
		return crmevents.PublishTx(tx, MessageEvent(string(models.WebhookEventMessageIncoming),
			crmevents.ContactActor(in.Contact.ID, in.Contact.ProfileName), msg, in.Contact, in.Account))
	})
	if err != nil {
		return nil, nil, err
	}

	in.Contact.LastMessageAt = &at
	in.Contact.LastInboundAt = &at
	in.Contact.LastMessagePreview = preview
	in.Contact.IsRead = false
	in.Contact.WhatsAppAccount = in.Account.Name
	return msg, conv, nil
}

// RecordEcho records a message somebody sent from the WhatsApp Business app.
//
// It is outgoing and already sent, with sender_type echo so it never counts
// as the product's first response. The row, the conversation's outbound
// count, the contact's last-message fields and the message.outgoing event
// commit together. It does not touch last_inbound_at: the business writing
// does not open the customer's window.
func (s *Service) RecordEcho(ctx context.Context, in Received) (*models.Message, error) {
	at := in.At
	if at.IsZero() {
		at = s.now()
	}
	if in.WhatsAppMessageID != "" {
		var count int64
		s.DB.WithContext(ctx).Model(&models.Message{}).
			Where("organization_id = ? AND whats_app_message_id = ?", in.Account.OrganizationID, in.WhatsAppMessageID).
			Count(&count)
		if count > 0 {
			return nil, ErrDuplicate
		}
	}

	msg := s.receivedRow(ctx, in, models.DirectionOutgoing, models.SenderEcho, models.MessageStatusSent)
	preview := Preview(msg)

	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Insert-or-ignore, like RecordInbound (COR-04): the count above is
		// only a fast path.
		created := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(msg)
		if created.Error != nil {
			return created.Error
		}
		if created.RowsAffected == 0 {
			return ErrDuplicate
		}
		conv, err := s.conversations(tx).RecordOutbound(ctx, in.Account.OrganizationID, in.Contact.ID,
			models.SenderEcho, nil, at)
		if err != nil {
			return err
		}
		if conv != nil {
			if err := tx.Model(&models.Message{}).Where("id = ?", msg.ID).
				Update("conversation_id", conv.ID.String()).Error; err != nil {
				return err
			}
			msg.ConversationID = conv.ID.String()
		}
		if err := tx.Model(&models.Contact{}).Where("id = ?", in.Contact.ID).Updates(map[string]any{
			"last_message_at":      at,
			"last_message_preview": preview,
			// Answered from the phone, so the conversation has been read.
			"is_read":           true,
			"whats_app_account": in.Account.Name,
		}).Error; err != nil {
			return err
		}
		return crmevents.PublishTx(tx, MessageEvent(string(models.WebhookEventMessageOutgoing),
			crmevents.SystemActor(), msg, in.Contact, in.Account))
	})
	if err != nil {
		return nil, err
	}

	in.Contact.LastMessageAt = &at
	in.Contact.LastMessagePreview = preview
	in.Contact.IsRead = true
	in.Contact.WhatsAppAccount = in.Account.Name
	return msg, nil
}

// receivedRow builds the row for a received message, resolving the quoted
// message within the organization.
func (s *Service) receivedRow(ctx context.Context, in Received, dir models.Direction, sender models.SenderType, status models.MessageStatus) *models.Message {
	msg := &models.Message{
		BaseModel:         models.BaseModel{ID: uuid.New()},
		OrganizationID:    in.Account.OrganizationID,
		WhatsAppAccount:   in.Account.Name,
		ContactID:         in.Contact.ID,
		WhatsAppMessageID: in.WhatsAppMessageID,
		Direction:         dir,
		SenderType:        sender,
		MessageType:       in.Type,
		Content:           in.Content,
		Status:            status,
		MediaURL:          in.MediaURL,
		MediaMimeType:     in.MediaMimeType,
		MediaFilename:     in.MediaFilename,
	}
	if in.ReplyToWAMID != "" {
		var quoted models.Message
		// Scoped to the organization: a WhatsApp id from another tenant's
		// thread must not become this message's reply context.
		if err := s.DB.WithContext(ctx).Select("id").
			Where("organization_id = ? AND whats_app_message_id = ?", in.Account.OrganizationID, in.ReplyToWAMID).
			First(&quoted).Error; err == nil {
			msg.IsReply = true
			msg.ReplyToMessageID = &quoted.ID
		}
	}
	return msg
}
