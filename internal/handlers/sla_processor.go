package handlers

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/chatbot"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/transfers"
	"github.com/shridarpatil/whatomate/internal/websocket"
	"gorm.io/gorm"
)

// SLAProcessor handles SLA checks and escalations. It has no loop of its own:
// the scheduler runs RunOnce under its leader lock, as part of the chatbot
// idle job (RunChatbotIdle). The ticker it used to run in every replica, and
// its Start/Stop, were dead code and are gone (DUP-11).
type SLAProcessor struct {
	app *App
}

// NewSLAProcessor creates a new SLA processor
func NewSLAProcessor(app *App) *SLAProcessor {
	return &SLAProcessor{app: app}
}

// processStaleTransfers runs one SLA pass over every settings scope.
//
// Per account, not per organization (COR-22). chatbot_settings has a row per
// WhatsApp account plus an organization default; the pass used to keep the
// first row per organization and apply it to every account, so the other
// accounts' thresholds, escalation contacts and messages never applied. Each
// scope now applies its own settings to its own transfers and contacts, and
// each transfer is still evaluated once, because the scopes do not overlap.
func (p *SLAProcessor) processStaleTransfers(ctx context.Context) {
	now := time.Now()

	scopes, err := p.app.chatbotSettingsScopes(ctx)
	if err != nil {
		p.app.Log.Error("Failed to load SLA settings", "error", err)
		return
	}
	for _, sc := range scopes {
		if !sc.settings.SLA.Enabled {
			continue
		}
		p.processScopeSLA(sc, now)
	}
}

// RunOnce performs one SLA pass. It is the entry point for the scheduler,
// which holds the leader lock (plan 00, F4 / plan 03).
func (p *SLAProcessor) RunOnce(ctx context.Context) error {
	p.processStaleTransfers(ctx)
	return ctx.Err()
}

// processScopeSLA processes SLA for the conversations one settings row
// governs.
func (p *SLAProcessor) processScopeSLA(sc settingsScope, now time.Time) {
	settings := sc.settings

	// 1. Auto-close expired transfers
	if settings.SLA.AutoCloseHours > 0 {
		p.autoCloseExpiredTransfers(sc, now)
	}

	// 2. Escalate transfers past escalation deadline
	if settings.SLA.EscalationMinutes > 0 {
		p.escalateTransfers(sc, now)
	}

	// 3. Mark SLA breached for transfers past response deadline
	if settings.SLA.ResponseMinutes > 0 {
		p.markSLABreached(sc, now)
	}

	// 4. Handle client inactivity (reminders and auto-close)
	if settings.ClientInactivity.ReminderEnabled {
		p.processClientInactivity(sc, now)
	}
}

// autoCloseExpiredTransfers closes transfers that have exceeded their expiry time
func (p *SLAProcessor) autoCloseExpiredTransfers(sc settingsScope, now time.Time) {
	settings := sc.settings
	orgID := settings.OrganizationID
	var expiring []models.AgentTransfer
	if err := sc.apply(p.app.DB.Where(
		"organization_id = ? AND status = ? AND expires_at IS NOT NULL AND expires_at < ?",
		orgID, models.TransferStatusActive, now,
	), "whats_app_account").Find(&expiring).Error; err != nil {
		p.app.Log.Error("Failed to find expired transfers", "error", err, "org_id", orgID)
		return
	}

	closedCount := 0
	for _, transfer := range expiring {
		// Check if the assigned agent has been actively responding.
		// If so, extend the expiry deadline instead of auto-closing.
		deadline := transfer.SLA.ExpiresAt
		if deadline != nil && p.agentRespondedSince(transfer, deadline.Add(-time.Duration(settings.SLA.AutoCloseHours)*time.Hour)) {
			newExpiry := now.Add(time.Duration(settings.SLA.AutoCloseHours) * time.Hour)
			if err := p.app.DB.Model(&transfer).Update("expires_at", newExpiry).Error; err != nil {
				p.app.Log.Error("Failed to extend transfer expiry", "error", err, "transfer_id", transfer.ID)
			} else {
				p.app.Log.Info("Extended transfer expiry due to agent activity",
					"transfer_id", transfer.ID,
					"new_expires_at", newExpiry,
				)
			}
			// Also record first_response_at if not yet set
			p.app.UpdateSLAOnFirstResponse(&transfer)
			if transfer.SLA.FirstResponseAt != nil {
				p.app.DB.Model(&transfer).Update("first_response_at", transfer.SLA.FirstResponseAt)
			}
			continue
		}

		// Send auto-close message to customer if configured
		if settings.SLA.AutoCloseMessage != "" {
			p.sendSLATextToCustomer(transfer, "SLA auto-close message", settings.SLA.AutoCloseMessage)
		}

		// Through the transfer service (review DUP-12): under the contact
		// lock, re-checked as still active, mirrored onto the conversation
		// and announced as transfer.expired in the same transaction.
		expired, err := transfers.New(p.app.DB).ExpireWithNote(context.Background(), transfers.ExpireInput{
			OrgID:      orgID,
			TransferID: transfer.ID,
			Note:       "\n[Auto-closed: No agent response within SLA]",
		})
		if errors.Is(err, transfers.ErrNotActive) {
			continue
		}
		if err != nil {
			p.app.Log.Error("Failed to expire transfer", "error", err, "transfer_id", transfer.ID)
			continue
		}
		transfer = *expired

		closedCount++
		p.app.Log.Info("Transfer auto-closed due to expiry",
			"transfer_id", transfer.ID,
			"contact_id", transfer.ContactID,
			"expires_at", transfer.SLA.ExpiresAt,
		)

		// Broadcast update
		p.broadcastTransferUpdate(transfer, websocket.TypeTransferExpired)
	}

	if closedCount > 0 {
		p.app.Log.Info("Auto-closed expired transfers", "count", closedCount, "org_id", orgID)
	}
}

// escalateTransfers escalates transfers past their escalation deadline
func (p *SLAProcessor) escalateTransfers(sc settingsScope, now time.Time) {
	settings := sc.settings
	orgID := settings.OrganizationID
	var transfers []models.AgentTransfer
	if err := sc.apply(p.app.DB.Where(
		"organization_id = ? AND status = ? AND sla_escalation_at IS NOT NULL AND sla_escalation_at < ? AND escalation_level < 2",
		orgID, models.TransferStatusActive, now,
	), "whats_app_account").Find(&transfers).Error; err != nil {
		p.app.Log.Error("Failed to find transfers for escalation", "error", err, "org_id", orgID)
		return
	}

	escalatedCount := 0
	for _, transfer := range transfers {
		// Anchor the escalation window at the customer's last incoming message
		// (or the transfer's start when the customer hasn't spoken since). The
		// agent is "responsive" only if they've replied *after* the customer's
		// latest message — so a conversation where both sides have wound down
		// stays in steady state instead of repeatedly warning the customer that
		// "we'll respond shortly" when there's nothing pending. Previous
		// behavior keyed off the escalation deadline minus EscalationMinutes,
		// which meant agent silence alone triggered the warning regardless of
		// whether the customer was actually waiting.
		since := p.customerLastSpokeAt(transfer)
		if p.agentRespondedSince(transfer, since) {
			newEscalation := now.Add(time.Duration(settings.SLA.EscalationMinutes) * time.Minute)
			if err := p.app.DB.Model(&transfer).Update("sla_escalation_at", newEscalation).Error; err != nil {
				p.app.Log.Error("Failed to extend transfer escalation", "error", err, "transfer_id", transfer.ID)
			} else {
				p.app.Log.Info("Extended transfer escalation — agent has replied since customer's last message",
					"transfer_id", transfer.ID,
					"new_escalation_at", newEscalation,
				)
			}
			// Also record first_response_at if not yet set
			p.app.UpdateSLAOnFirstResponse(&transfer)
			if transfer.SLA.FirstResponseAt != nil {
				p.app.DB.Model(&transfer).Update("first_response_at", transfer.SLA.FirstResponseAt)
			}
			continue
		}

		newLevel := transfer.SLA.EscalationLevel + 1

		// Update transfer
		updates := map[string]any{
			"escalation_level": newLevel,
			"escalated_at":     now,
		}

		// If not yet breached and past response deadline, mark as breached
		if !transfer.SLA.Breached && transfer.SLA.ResponseDeadline != nil && now.After(*transfer.SLA.ResponseDeadline) {
			updates["sla_breached"] = true
			updates["sla_breached_at"] = now
		}

		// The escalation and its event commit together (review DUP-04), so the
		// timeline and webhook subscribers never miss an escalation that
		// happened, nor hear of one that rolled back.
		if err := p.app.DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&transfer).Updates(updates).Error; err != nil {
				return err
			}
			return crmevents.PublishTx(tx, crmevents.New(orgID, "conversation.sla_escalated",
				crmevents.SystemActor(), map[string]any{
					"transfer_id": transfer.ID.String(),
					"level":       newLevel,
				}).ForContact(transfer.ContactID))
		}); err != nil {
			p.app.Log.Error("Failed to escalate transfer", "error", err, "transfer_id", transfer.ID)
			continue
		}

		escalatedCount++
		p.app.Log.Warn("Transfer escalated",
			"transfer_id", transfer.ID,
			"contact_id", transfer.ContactID,
			"new_level", newLevel,
			"escalation_at", transfer.SLA.EscalationAt,
		)

		// Send notification to escalation contacts
		p.notifyEscalation(transfer, settings, newLevel)

		// Broadcast update
		p.broadcastTransferUpdate(transfer, websocket.TypeTransferEscalated)

		// Send warning message to customer if configured
		if newLevel == 1 && settings.SLA.WarningMessage != "" {
			p.sendSLATextToCustomer(transfer, "SLA warning message", settings.SLA.WarningMessage)
		}
	}

	if escalatedCount > 0 {
		p.app.Log.Info("Escalated transfers", "count", escalatedCount, "org_id", orgID)
	}
}

// markSLABreached marks transfers as SLA breached when past response deadline
func (p *SLAProcessor) markSLABreached(sc settingsScope, now time.Time) {
	orgID := sc.settings.OrganizationID
	// Read the rows before flipping the flag, so each breach can be announced
	// once with the contact it belongs to. A bulk UPDATE alone tells us how
	// many there were and nothing about who they are — which is why breaches
	// reached nobody outside the SLA screen.
	var breaching []models.AgentTransfer
	if err := sc.apply(p.app.DB.Where(
		"organization_id = ? AND status = ? AND sla_breached = ? AND sla_response_deadline IS NOT NULL AND sla_response_deadline < ? AND agent_id IS NULL",
		orgID, models.TransferStatusActive, false, now,
	), "whats_app_account").Limit(500).Find(&breaching).Error; err != nil {
		p.app.Log.Error("Failed to load breaching transfers", "error", err, "org_id", orgID)
		return
	}
	if len(breaching) == 0 {
		return
	}

	// Each transfer is marked and announced in one transaction (review
	// DUP-04). The flag is re-checked in the UPDATE, so a concurrent pass
	// that already marked a transfer announces it and this one does not:
	// a bulk update followed by announcing every transfer in the list would
	// announce some breaches twice.
	marked := 0
	for _, transfer := range breaching {
		err := p.app.DB.Transaction(func(tx *gorm.DB) error {
			result := tx.Model(&models.AgentTransfer{}).
				Where("id = ? AND sla_breached = ?", transfer.ID, false).
				Updates(map[string]any{
					"sla_breached":    true,
					"sla_breached_at": now,
				})
			if result.Error != nil || result.RowsAffected == 0 {
				return result.Error
			}
			if err := crmevents.PublishTx(tx, crmevents.New(orgID, "conversation.sla_breached",
				crmevents.SystemActor(), map[string]any{
					"transfer_id": transfer.ID.String(),
					"waited_for":  now.Sub(transfer.TransferredAt).Round(time.Second).String(),
				}).ForContact(transfer.ContactID)); err != nil {
				return err
			}
			marked++
			return nil
		})
		if err != nil {
			p.app.Log.Error("Failed to mark SLA breached", "error", err, "transfer_id", transfer.ID)
		}
	}

	if marked > 0 {
		p.app.Log.Warn("Marked transfers as SLA breached", "count", marked, "org_id", orgID)
	}
}

// notifyEscalation sends notifications to escalation contacts via WebSocket broadcast
func (p *SLAProcessor) notifyEscalation(transfer models.AgentTransfer, settings models.ChatbotSettings, level int) {
	if len(settings.SLA.EscalationNotifyIDs) == 0 {
		return
	}

	// Prepare notification payload
	levelName := "warning"
	if level >= 2 {
		levelName = "critical"
	}

	// Ids only, and only to the people the escalation settings name who can
	// see this contact (review SEC-28). It used to go to the whole
	// organization with the contact's name and phone number; the client
	// fetches the transfer through the scoped transfers endpoint.
	payload := map[string]any{
		"id":                    transfer.ID.String(),
		"contact_id":            transfer.ContactID.String(),
		"escalation_level":      level,
		"level_name":            levelName,
		"waiting_since":         transfer.TransferredAt.Format(time.RFC3339),
		"escalation_notify_ids": settings.SLA.EscalationNotifyIDs,
	}
	if transfer.TeamID != nil {
		payload["team_id"] = transfer.TeamID.String()
	}
	notify := make([]uuid.UUID, 0, len(settings.SLA.EscalationNotifyIDs))
	for _, raw := range settings.SLA.EscalationNotifyIDs {
		if id, err := uuid.Parse(raw); err == nil {
			notify = append(notify, id)
		}
	}
	audience := p.app.UsersWhoCanSeeContact(transfer.OrganizationID, transfer.ContactID, notify)
	if len(audience) > 0 {
		p.app.WSHub.BroadcastToUsers(transfer.OrganizationID, audience, websocket.WSMessage{
			Type:    websocket.TypeTransferEscalation,
			Payload: payload,
		})
	}

	p.app.Log.Info("Escalation notification sent",
		"transfer_id", transfer.ID,
		"level", level,
		"notify_count", len(settings.SLA.EscalationNotifyIDs),
	)
}

// sendSLATextToCustomer sends an SLA-related text message to the customer.
func (p *SLAProcessor) sendSLATextToCustomer(transfer models.AgentTransfer, label, message string) {
	account, err := p.app.resolveWhatsAppAccount(transfer.OrganizationID, transfer.WhatsAppAccount)
	if err != nil {
		p.app.Log.Error("Failed to load WhatsApp account for "+label, "error", err)
		return
	}

	var contact models.Contact
	if err := p.app.DB.Where("id = ?", transfer.ContactID).First(&contact).Error; err != nil {
		p.app.Log.Error("Failed to load contact for "+label, "error", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := p.app.SendOutgoingMessage(ctx, OutgoingMessageRequest{
		Account: account,
		Contact: &contact,
		Type:    models.MessageTypeText,
		Content: message,
	}, SLASendOptions()); err != nil {
		p.app.Log.Error("Failed to send "+label, "error", err, "phone", transfer.PhoneNumber)
		return
	}

	p.app.Log.Info(label+" sent to customer", "phone", transfer.PhoneNumber, "transfer_id", transfer.ID)
}

// broadcastTransferUpdate broadcasts a transfer's new SLA state. Ids and
// state only (review SEC-28); the hub limits it to users who can see the
// contact.
func (p *SLAProcessor) broadcastTransferUpdate(transfer models.AgentTransfer, wsType string) {
	p.app.WSHub.BroadcastToOrg(transfer.OrganizationID, websocket.WSMessage{
		Type: wsType,
		Payload: map[string]any{
			"id":               transfer.ID.String(),
			"contact_id":       transfer.ContactID.String(),
			"status":           transfer.Status,
			"escalation_level": transfer.SLA.EscalationLevel,
			"sla_breached":     transfer.SLA.Breached,
		},
	})
}

// customerLastSpokeAt returns when the contact most recently sent an
// incoming message, falling back to the transfer's start when they
// haven't messaged since. Anchors the escalation window at the customer's
// latest activity so escalation only fires when there's an outstanding
// question.
func (p *SLAProcessor) customerLastSpokeAt(transfer models.AgentTransfer) time.Time {
	var t time.Time
	p.app.DB.Model(&models.Message{}).
		Where("contact_id = ? AND direction = ?", transfer.ContactID, models.DirectionIncoming).
		Select("MAX(created_at)").
		Scan(&t)
	if t.Before(transfer.TransferredAt) {
		return transfer.TransferredAt
	}
	return t
}

// agentRespondedSince checks if the assigned agent sent an outgoing message
// after the given timestamp. This is used to detect active agent conversations
// so that SLA deadlines can be extended instead of firing warnings/auto-close.
func (p *SLAProcessor) agentRespondedSince(transfer models.AgentTransfer, since time.Time) bool {
	if transfer.AgentID == nil {
		return false
	}

	// sender_type, not just sent_by_user_id: API-key sends also carry the
	// creating user's id, so without this filter an automated template send
	// would look like the agent replying and silently suppress SLA warnings.
	var count int64
	p.app.DB.Model(&models.Message{}).
		Where("contact_id = ? AND sent_by_user_id = ? AND direction = ? AND sender_type = ? AND created_at > ?",
			transfer.ContactID, *transfer.AgentID, models.DirectionOutgoing, models.SenderAgent, since,
		).Count(&count)

	return count > 0
}

// SetSLADeadlines sets SLA deadlines on a new transfer based on settings
func (a *App) SetSLADeadlines(transfer *models.AgentTransfer, settings *models.ChatbotSettings) {
	if !settings.SLA.Enabled {
		return
	}

	now := time.Now()

	// Response deadline (time to pick up)
	if settings.SLA.ResponseMinutes > 0 {
		deadline := now.Add(time.Duration(settings.SLA.ResponseMinutes) * time.Minute)
		transfer.SLA.ResponseDeadline = &deadline
	}

	// Resolution deadline
	if settings.SLA.ResolutionMinutes > 0 {
		deadline := now.Add(time.Duration(settings.SLA.ResolutionMinutes) * time.Minute)
		transfer.SLA.ResolutionDeadline = &deadline
	}

	// Escalation deadline
	if settings.SLA.EscalationMinutes > 0 {
		deadline := now.Add(time.Duration(settings.SLA.EscalationMinutes) * time.Minute)
		transfer.SLA.EscalationAt = &deadline
	}

	// Expiry deadline (auto-close)
	if settings.SLA.AutoCloseHours > 0 {
		deadline := now.Add(time.Duration(settings.SLA.AutoCloseHours) * time.Hour)
		transfer.SLA.ExpiresAt = &deadline
	}

	a.Log.Debug("SLA deadlines set",
		"transfer_id", transfer.ID,
		"response_deadline", transfer.SLA.ResponseDeadline,
		"escalation_at", transfer.SLA.EscalationAt,
		"expires_at", transfer.SLA.ExpiresAt,
	)
}

// UpdateSLAOnPickup updates SLA tracking when a transfer is picked up
func (a *App) UpdateSLAOnPickup(transfer *models.AgentTransfer) {
	now := time.Now()
	transfer.SLA.PickedUpAt = &now

	// Check if SLA was breached (picked up after response deadline)
	if transfer.SLA.ResponseDeadline != nil && now.After(*transfer.SLA.ResponseDeadline) {
		transfer.SLA.Breached = true
		transfer.SLA.BreachedAt = &now
	}
}

// UpdateSLAOnFirstResponse updates SLA tracking when agent sends first response
func (a *App) UpdateSLAOnFirstResponse(transfer *models.AgentTransfer) {
	if transfer.SLA.FirstResponseAt != nil {
		return // Already responded
	}

	now := time.Now()
	transfer.SLA.FirstResponseAt = &now
}

// processClientInactivity handles client inactivity reminders and auto-close for chatbot conversations only
func (p *SLAProcessor) processClientInactivity(sc settingsScope, now time.Time) {
	settings := sc.settings
	orgID := settings.OrganizationID
	// Find contacts where chatbot has sent a message and is waiting for client response
	var contacts []models.Contact
	if err := sc.apply(p.app.DB.Where(
		"organization_id = ? AND chatbot_last_message_at IS NOT NULL",
		orgID,
	), "whats_app_account").Find(&contacts).Error; err != nil {
		p.app.Log.Error("Failed to find contacts for client inactivity check", "error", err, "org_id", orgID)
		return
	}

	for _, contact := range contacts {
		// Skip if contact has an active agent transfer
		if p.app.hasActiveAgentTransfer(orgID, contact.ID) {
			continue
		}

		// Calculate time since chatbot's last message
		timeSinceChatbotMsg := now.Sub(*contact.ChatbotLastMessageAt)

		// Check if we should auto-close (takes precedence over reminder)
		if settings.ClientInactivity.AutoCloseMinutes > 0 {
			autoCloseThreshold := time.Duration(settings.ClientInactivity.AutoCloseMinutes) * time.Minute
			if timeSinceChatbotMsg >= autoCloseThreshold {
				p.autoCloseChatbotSession(contact, settings)
				continue
			}
		}

		// Check if we should send reminder
		if settings.ClientInactivity.ReminderMinutes > 0 && !contact.ChatbotReminderSent {
			reminderThreshold := time.Duration(settings.ClientInactivity.ReminderMinutes) * time.Minute
			if timeSinceChatbotMsg >= reminderThreshold {
				p.sendChatbotReminder(contact, settings)
			}
		}
	}
}

// sendChatbotReminder sends a reminder message to an inactive client during chatbot conversation
func (p *SLAProcessor) sendChatbotReminder(contact models.Contact, settings models.ChatbotSettings) {
	if settings.ClientInactivity.ReminderMessage == "" {
		return
	}

	// Get WhatsApp account
	account, err := p.app.resolveWhatsAppAccount(contact.OrganizationID, contact.WhatsAppAccount)
	if err != nil {
		p.app.Log.Error("Failed to load WhatsApp account for chatbot reminder", "error", err)
		return
	}

	// Send using unified message sender
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err = p.app.SendOutgoingMessage(ctx, OutgoingMessageRequest{
		Account: account,
		Contact: &contact,
		Type:    models.MessageTypeText,
		Content: settings.ClientInactivity.ReminderMessage,
	}, SLASendOptions())

	if err != nil {
		p.app.Log.Error("Failed to send chatbot reminder message", "error", err, "phone", contact.PhoneNumber)
		return
	}

	// Mark reminder as sent
	if err := p.app.DB.Model(&contact).Update("chatbot_reminder_sent", true).Error; err != nil {
		p.app.Log.Error("Failed to update chatbot_reminder_sent", "error", err, "contact_id", contact.ID)
	}

	p.app.Log.Info("Chatbot reminder sent",
		"contact_id", contact.ID,
		"phone", contact.PhoneNumber,
		"inactive_since", contact.ChatbotLastMessageAt,
	)
}

// autoCloseChatbotSession closes a chatbot session due to client inactivity
func (p *SLAProcessor) autoCloseChatbotSession(contact models.Contact, settings models.ChatbotSettings) {
	// Save the timestamp before clearing for logging
	var inactiveSince time.Time
	if contact.ChatbotLastMessageAt != nil {
		inactiveSince = *contact.ChatbotLastMessageAt
	}

	// Send auto-close message if configured
	if settings.ClientInactivity.AutoCloseMessage != "" {
		if account, err := p.app.resolveWhatsAppAccount(contact.OrganizationID, contact.WhatsAppAccount); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			_, err := p.app.SendOutgoingMessage(ctx, OutgoingMessageRequest{
				Account: account,
				Contact: &contact,
				Type:    models.MessageTypeText,
				Content: settings.ClientInactivity.AutoCloseMessage,
			}, SLASendOptions())

			if err != nil {
				p.app.Log.Error("Failed to send chatbot auto-close message", "error", err, "phone", contact.PhoneNumber)
			}
		}
	}

	// End the session itself, not just the tracking (COR-20). Clearing only
	// the contact's tracking columns left chatbot_sessions active, so the
	// customer's next message, days later, resumed a stale prompt instead of
	// starting over. Sessions.End clears the tracking too.
	var n int
	err := p.app.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		n, err = chatbot.NewSessions(tx).EndForContactTx(tx, contact.OrganizationID, contact.ID,
			models.SessionStatusTimeout, chatbot.ReasonClientInactive)
		return err
	})
	if err != nil {
		p.app.Log.Error("Failed to close chatbot session for client inactivity", "error", err, "contact_id", contact.ID)
		return
	}
	if n == 0 {
		// No live session (the bot sent a one-off reply): the tracking is
		// all there is to clear.
		p.app.ClearContactChatbotTracking(contact.ID)
	}

	p.app.Log.Info("Chatbot session closed due to client inactivity",
		"contact_id", contact.ID,
		"phone", contact.PhoneNumber,
		"inactive_since", inactiveSince,
	)
}

// UpdateContactChatbotMessage updates the chatbot last message timestamp for a contact
func (a *App) UpdateContactChatbotMessage(contactID uuid.UUID) {
	now := time.Now().UTC()
	a.DB.Model(&models.Contact{}).Where("id = ?", contactID).Updates(map[string]any{
		"chatbot_last_message_at": now,
		"chatbot_reminder_sent":   false,
	})
}

// ClearContactChatbotTracking clears chatbot tracking when client replies or is transferred
func (a *App) ClearContactChatbotTracking(contactID uuid.UUID) {
	a.DB.Model(&models.Contact{}).
		Where("id = ?", contactID).
		Updates(map[string]any{
			"chatbot_last_message_at": nil,
			"chatbot_reminder_sent":   false,
		})
}
