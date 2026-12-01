package transfers

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/membership"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Create, Assign and Expire (review DUP-12).
//
// Creating a transfer lived in four handler functions, assigning one in a
// handler with no lock and no transaction, and expiring one in four places.
// The HTTP create emitted transfer.created; the chatbot, keyword and
// automation creates did not (COR-29), so a "transfer created" webhook missed
// every transfer a bot made. Each operation now runs here, under the contact
// advisory lock in the canonical order, and publishes its event inside the
// transaction.

var (
	// ErrAlreadyActive: the contact is already being handled.
	ErrAlreadyActive = errors.New("transfers: contact already has an active transfer")
	// ErrNotActive: the transfer has already ended.
	ErrNotActive = errors.New("transfers: transfer is not active")
)

// CreateInput describes a new transfer.
type CreateInput struct {
	// Transfer is the row to insert: org, contact, account, phone, source,
	// agent, team, notes and SLA deadlines filled in by the caller (SLA
	// settings are not this package's concern). An agent set here is marked
	// as picked up.
	Transfer *models.AgentTransfer

	// AssignContactOwner pins the agent as the contact's owner when the
	// contact has none (the AssignToSameAgent setting).
	AssignContactOwner bool
	// EndChatbotSession cancels the contact's live chatbot session.
	EndChatbotSession bool

	// Actor is recorded on transfer.created. An automation's Origin rides on
	// ctx and is stamped by PublishTx.
	Actor crmevents.Actor
}

// Create inserts a transfer, hands the conversation to a human and announces
// it, all in one transaction. A contact that already has an active transfer
// gets ErrAlreadyActive and nothing changes.
func (s *Service) Create(ctx context.Context, in CreateInput) error {
	t := in.Transfer
	if t.ID == uuid.Nil {
		t.ID = uuid.New()
	}
	if t.Status == "" {
		t.Status = models.TransferStatusActive
	}
	if t.TransferredAt.IsZero() {
		t.TransferredAt = time.Now()
	}
	if t.AgentID != nil && t.SLA.PickedUpAt == nil {
		markPickedUp(t)
	}

	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockContact(tx, t.ContactID); err != nil {
			return err
		}
		var active int64
		if err := tx.Model(&models.AgentTransfer{}).
			Where("organization_id = ? AND contact_id = ? AND status = ?",
				t.OrganizationID, t.ContactID, models.TransferStatusActive).
			Count(&active).Error; err != nil {
			return err
		}
		if active > 0 {
			return ErrAlreadyActive
		}

		if err := tx.Create(t).Error; err != nil {
			return err
		}

		if in.AssignContactOwner && t.AgentID != nil {
			// Only when the contact has no owner: the active transfer already
			// grants visibility, and a relationship manager set by hand wins.
			if err := tx.Model(&models.Contact{}).
				Where("id = ? AND assigned_user_id IS NULL", t.ContactID).
				Update("assigned_user_id", *t.AgentID).Error; err != nil {
				return err
			}
		}

		if in.EndChatbotSession {
			if err := tx.Model(&models.ChatbotSession{}).
				Where("organization_id = ? AND contact_id = ? AND status = ?",
					t.OrganizationID, t.ContactID, models.SessionStatusActive).
				Updates(map[string]any{
					"status":       models.SessionStatusCancelled,
					"completed_at": time.Now(),
				}).Error; err != nil {
				return err
			}
		}

		// A transfer means a person owns the conversation now, even while it
		// waits in a queue (plan 10, S5).
		if err := tx.Model(&models.Conversation{}).
			Where("organization_id = ? AND contact_id = ? AND status <> ?",
				t.OrganizationID, t.ContactID, models.ConversationResolved).
			Update("handling", models.HandlingHuman).Error; err != nil {
			return err
		}
		if err := MirrorToConversation(tx, t); err != nil {
			return err
		}

		return publish(tx, t, "transfer.created", in.Actor, map[string]any{"reason": t.Notes})
	})
}

// AssignInput moves an active transfer to an agent, a team, or back to the
// queue.
type AssignInput struct {
	OrgID      uuid.UUID
	TransferID uuid.UUID

	// AgentID is the new agent; nil returns the transfer to its queue.
	AgentID *uuid.UUID
	// SetTeam says whether TeamID applies; TeamID nil with SetTeam moves the
	// transfer to the general queue.
	SetTeam bool
	TeamID  *uuid.UUID

	// AssignContactOwner pins the agent as owner of an ownerless contact.
	AssignContactOwner bool

	Actor crmevents.Actor
}

// Assign reassigns an active transfer under the contact lock. The agent must
// be an active member of the organization and the team must be one of its
// teams (review SEC-16); otherwise membership.ErrForeignUser / ErrForeignTeam.
func (s *Service) Assign(ctx context.Context, in AssignInput) (*models.AgentTransfer, error) {
	var team *uuid.UUID
	if in.SetTeam {
		team = in.TeamID
	}
	if err := membership.Validate(ctx, s.DB, in.OrgID, in.AgentID, team); err != nil {
		return nil, err
	}

	var out models.AgentTransfer
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		t, err := lockTransfer(tx, in.OrgID, in.TransferID)
		if err != nil {
			return err
		}
		if t.Status != models.TransferStatusActive {
			return ErrNotActive
		}

		t.AgentID = in.AgentID
		if in.SetTeam {
			t.TeamID = in.TeamID
		}
		if t.AgentID == nil {
			t.SLA.PickedUpAt = nil
		} else if t.SLA.PickedUpAt == nil {
			markPickedUp(t)
		}
		if err := tx.Save(t).Error; err != nil {
			return err
		}
		if err := MirrorToConversation(tx, t); err != nil {
			return err
		}
		if in.AssignContactOwner && t.AgentID != nil {
			if err := tx.Model(&models.Contact{}).
				Where("id = ? AND assigned_user_id IS NULL", t.ContactID).
				Update("assigned_user_id", *t.AgentID).Error; err != nil {
				return err
			}
		}
		out = *t
		return publish(tx, t, "transfer.assigned", in.Actor, nil)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ExpireInput says why a transfer is being closed.
type ExpireInput struct {
	OrgID      uuid.UUID
	TransferID uuid.UUID
	// Note is appended to the transfer's notes, e.g. why it auto-closed.
	Note string
}

// ExpireWithNote closes an active transfer that timed out, under the contact
// lock, and announces transfer.expired. A transfer that already ended is left
// alone and reports ErrNotActive.
func (s *Service) ExpireWithNote(ctx context.Context, in ExpireInput) (*models.AgentTransfer, error) {
	var out models.AgentTransfer
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		t, err := lockTransfer(tx, in.OrgID, in.TransferID)
		if err != nil {
			return err
		}
		if t.Status != models.TransferStatusActive {
			return ErrNotActive
		}
		if err := expireTx(tx, t, in.Note); err != nil {
			return err
		}
		out = *t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ExpireForContactTx expires every active transfer a contact has, inside the
// caller's transaction (which must hold the contact lock or otherwise own the
// contact, as a merge or a delete does). It returns how many it ended.
func ExpireForContactTx(tx *gorm.DB, orgID, contactID uuid.UUID, note string) (int, error) {
	var active []models.AgentTransfer
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("organization_id = ? AND contact_id = ? AND status = ?",
			orgID, contactID, models.TransferStatusActive).
		Find(&active).Error; err != nil {
		return 0, err
	}
	for i := range active {
		if err := expireTx(tx, &active[i], note); err != nil {
			return i, err
		}
	}
	return len(active), nil
}

func expireTx(tx *gorm.DB, t *models.AgentTransfer, note string) error {
	now := time.Now().UTC()
	updates := map[string]any{
		"status":     models.TransferStatusExpired,
		"resumed_at": now,
	}
	if note != "" {
		t.Notes += note
		updates["notes"] = t.Notes
	}
	if err := tx.Model(&models.AgentTransfer{}).Where("id = ?", t.ID).Updates(updates).Error; err != nil {
		return err
	}
	t.Status = models.TransferStatusExpired
	t.ResumedAt = &now
	if err := MirrorToConversation(tx, t); err != nil {
		return err
	}
	return publish(tx, t, "transfer.expired", crmevents.SystemActor(), nil)
}

// lockTransfer takes the contact lock for a transfer and re-reads it FOR
// UPDATE, in the canonical order (contact → conversation → transfer).
func lockTransfer(tx *gorm.DB, orgID, transferID uuid.UUID) (*models.AgentTransfer, error) {
	var t models.AgentTransfer
	if err := tx.Where("id = ? AND organization_id = ?", transferID, orgID).First(&t).Error; err != nil {
		return nil, err
	}
	if err := lockContact(tx, t.ContactID); err != nil {
		return nil, err
	}
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ?", transferID).First(&t).Error; err != nil {
		return nil, err
	}
	return &t, nil
}

// markPickedUp records the pickup and a breach if it came after the response
// deadline.
func markPickedUp(t *models.AgentTransfer) {
	now := time.Now().UTC()
	t.SLA.PickedUpAt = &now
	if t.SLA.ResponseDeadline != nil && now.After(*t.SLA.ResponseDeadline) {
		t.SLA.Breached = true
		t.SLA.BreachedAt = &now
	}
}

// publish records a transfer event in the caller's transaction. The payload
// keeps the shape webhook receivers already depend on (TransferEventData).
func publish(tx *gorm.DB, t *models.AgentTransfer, eventType string, actor crmevents.Actor, extra map[string]any) error {
	if actor.Type == "" {
		actor = crmevents.SystemActor()
	}
	data := map[string]any{
		"transfer_id":      t.ID.String(),
		"contact_id":       t.ContactID.String(),
		"source":           t.Source,
		"whatsapp_account": t.WhatsAppAccount,
	}
	var contact models.Contact
	if err := tx.Select("profile_name", "phone_number").
		Where("id = ?", t.ContactID).First(&contact).Error; err == nil {
		data["contact_name"] = contact.ProfileName
		data["contact_phone"] = contact.PhoneNumber
	}
	if t.AgentID != nil {
		data["agent_id"] = t.AgentID.String()
		var name string
		tx.Model(&models.User{}).Where("id = ?", *t.AgentID).Pluck("full_name", &name)
		if name != "" {
			data["agent_name"] = name
		}
	}
	if t.TeamID != nil {
		data["team_id"] = t.TeamID.String()
	}
	for k, v := range extra {
		if s, ok := v.(string); ok && s == "" {
			continue
		}
		data[k] = v
	}
	event := crmevents.New(t.OrganizationID, eventType, actor, data).
		ForContact(t.ContactID).
		About(crmevents.SubjectTransfer, t.ID)
	return crmevents.PublishTx(tx, event)
}

// PublishAssignedTx publishes transfer.assigned for a transfer whose
// assignment was changed outside this service (entityrefs.ReleaseUser returns
// a departing user's transfers to the queue), in the caller's transaction.
func PublishAssignedTx(tx *gorm.DB, t *models.AgentTransfer, actor crmevents.Actor) error {
	return publish(tx, t, "transfer.assigned", actor, nil)
}
