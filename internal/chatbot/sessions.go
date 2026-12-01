// Package chatbot holds the chatbot's session lifecycle (review DUP-11).
//
// Eight places used to end a chatbot session, each with its own UPDATE and
// its own idea of what else had to happen: some cleared the contact's
// "waiting for the customer" tracking and some did not, none said why the
// session ended, and an SLA auto-close cleared the tracking while leaving the
// session itself active, so the customer's next message, days later, was read
// as the answer to a forgotten prompt (COR-20).
//
// Sessions.End is now the only way a session stops. It lives in its own small
// package so the services that end sessions as a side effect — deleting a
// contact, resolving a conversation, a transfer, a merge — can call it inside
// their own transactions without importing the handlers.
package chatbot

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
)

// Why a session ended. Stored on the chatbot.session_ended event.
const (
	// ReasonFlowCompleted: the flow reached its end.
	ReasonFlowCompleted = "flow_completed"
	// ReasonCancelledByCustomer: the customer typed one of the flow's cancel
	// keywords.
	ReasonCancelledByCustomer = "cancelled_by_customer"
	// ReasonTimeout: the session outlived the account's session timeout.
	ReasonTimeout = "timeout"
	// ReasonClientInactive: the client-inactivity auto-close fired.
	ReasonClientInactive = "client_inactive"
	// ReasonTransferred: a person took the conversation over.
	ReasonTransferred = "transferred"
	// ReasonConversationResolved: the conversation was resolved.
	ReasonConversationResolved = "conversation_resolved"
	// ReasonContactDeleted: the contact was deleted.
	ReasonContactDeleted = "contact_deleted"
	// ReasonMerged: the contact was merged into another that has its own
	// session.
	ReasonMerged = "merged"
	// ReasonFlowUnavailable: the session's flow can no longer be run.
	ReasonFlowUnavailable = "flow_unavailable"
)

// EventSessionEnded is published every time a session ends.
const EventSessionEnded = "chatbot.session_ended"

// Sessions ends chatbot sessions.
type Sessions struct {
	DB  *gorm.DB
	Now func() time.Time
}

// NewSessions builds the service.
func NewSessions(db *gorm.DB) *Sessions { return &Sessions{DB: db} }

func (s *Sessions) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

// End ends one session, if it is still active, in its own transaction. It
// reports whether this call ended it: a session somebody else already ended
// is left alone and announced once, not twice.
func (s *Sessions) End(ctx context.Context, id uuid.UUID, status models.SessionStatus, reason string) (bool, error) {
	var ended bool
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		ended, err = s.EndTx(tx, id, status, reason)
		return err
	})
	return ended, err
}

// EndTx is End inside the caller's transaction.
//
// Ending a session always does the same three things together: the row stops
// being active (and forgets the step it was on), the contact stops being
// tracked as "the bot is waiting for an answer", and chatbot.session_ended is
// published with the status and the reason.
func (s *Sessions) EndTx(tx *gorm.DB, id uuid.UUID, status models.SessionStatus, reason string) (bool, error) {
	if status == models.SessionStatusActive || status == "" {
		status = models.SessionStatusCompleted
	}
	var session models.ChatbotSession
	if err := tx.Where("id = ?", id).First(&session).Error; err != nil {
		return false, err
	}
	return s.endTx(tx, &session, status, reason)
}

// EndForContactTx ends every active session a contact has, inside the
// caller's transaction, and returns how many it ended.
func (s *Sessions) EndForContactTx(tx *gorm.DB, orgID, contactID uuid.UUID, status models.SessionStatus, reason string) (int, error) {
	var active []models.ChatbotSession
	if err := tx.Where("organization_id = ? AND contact_id = ? AND status = ?",
		orgID, contactID, models.SessionStatusActive).Find(&active).Error; err != nil {
		return 0, err
	}
	n := 0
	for i := range active {
		ended, err := s.endTx(tx, &active[i], status, reason)
		if err != nil {
			return n, err
		}
		if ended {
			n++
		}
	}
	return n, nil
}

func (s *Sessions) endTx(tx *gorm.DB, session *models.ChatbotSession, status models.SessionStatus, reason string) (bool, error) {
	now := s.now()
	// Conditional on still being active, so two paths ending the same session
	// at once (a timeout racing a transfer) produce one end and one event.
	result := tx.Model(&models.ChatbotSession{}).
		Where("id = ? AND status = ?", session.ID, models.SessionStatusActive).
		Updates(map[string]any{
			"status":       status,
			"current_step": "",
			"step_retries": 0,
			"completed_at": now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected == 0 {
		return false, nil
	}
	session.Status = status
	session.CurrentStep = ""
	session.StepRetries = 0
	session.CompletedAt = &now

	if err := tx.Model(&models.Contact{}).Where("id = ?", session.ContactID).
		Updates(map[string]any{
			"chatbot_last_message_at": nil,
			"chatbot_reminder_sent":   false,
		}).Error; err != nil {
		return false, err
	}

	data := map[string]any{
		"session_id": session.ID.String(),
		"status":     string(status),
		"reason":     reason,
	}
	if session.CurrentFlowID != nil {
		data["flow_id"] = session.CurrentFlowID.String()
	}
	event := crmevents.New(session.OrganizationID, EventSessionEnded, crmevents.BotActor(), data)
	if session.ContactID != uuid.Nil {
		event = event.ForContact(session.ContactID)
	}
	if err := crmevents.PublishTx(tx, event); err != nil {
		return false, err
	}
	return true, nil
}
