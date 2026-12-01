package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/contacts"
	"github.com/shridarpatil/whatomate/internal/conversation"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/messaging"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/queue"
	"github.com/shridarpatil/whatomate/internal/templateutil"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
	"github.com/zerodha/logf"
	"gorm.io/gorm"
)

// Worker processes jobs from the queue
type Worker struct {
	Config    *config.Config
	DB        *gorm.DB
	Redis     *redis.Client
	Log       logf.Logger
	WhatsApp  *whatsapp.Client
	Consumer  *queue.RedisConsumer
	Publisher *queue.Publisher
}

// Ensure Worker implements JobHandler interface
var _ queue.JobHandler = (*Worker)(nil)

// New creates a new Worker instance
func New(cfg *config.Config, db *gorm.DB, rdb *redis.Client, log logf.Logger) (*Worker, error) {
	consumer, err := queue.NewRedisConsumer(rdb, log)
	if err != nil {
		return nil, fmt.Errorf("failed to create consumer: %w", err)
	}

	publisher := queue.NewPublisher(rdb, log)

	return &Worker{
		Config:    cfg,
		DB:        db,
		Redis:     rdb,
		Log:       log,
		WhatsApp:  whatsapp.New(log),
		Consumer:  consumer,
		Publisher: publisher,
	}, nil
}

// Run starts the worker and processes jobs until context is cancelled
func (w *Worker) Run(ctx context.Context) error {
	w.Log.Info("Worker starting")

	err := w.Consumer.Consume(ctx, w)
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("consumer error: %w", err)
	}

	w.Log.Info("Worker stopped")
	return nil
}

// StaleSendingAfter is how long a recipient may stay "sending" before a job
// that finds it treats the send as abandoned rather than in flight. It is well
// above the Meta call timeout (30s) and below queue.ClaimMinIdleTime, so the
// reclaimed job of a crashed worker always sees its recipient as stale.
const StaleSendingAfter = 2 * time.Minute

// InterruptedSendReason is the error recorded on a recipient whose worker
// stopped mid-send. Whether Meta accepted the message is unknown, so it is not
// resent automatically: a duplicate is worse than a miss the operator can see
// and retry.
const InterruptedSendReason = "Send interrupted: the worker stopped before Meta confirmed this message, " +
	"so it may or may not have been delivered. It was not resent automatically. " +
	"Use Retry failed to send it again."

// sendingCampaignStatuses are the campaign states in which a recipient may be
// claimed. Pausing or cancelling a campaign takes it out of this set, which
// stops every send that has not yet been claimed.
var sendingCampaignStatuses = []models.CampaignStatus{
	models.CampaignStatusProcessing,
	models.CampaignStatusQueued,
}

// HandleRecipientJob processes a single recipient message job.
//
// A job can be delivered more than once: a double start, a resume before the
// backlog drained, a retry, or a stream entry reclaimed after a worker crash.
// The recipient row, not the job, decides what happens, so a recipient is
// sent the template at most once:
//
//	pending  --claim-->  sending  --Meta accepted-->  sent (+ whats_app_message_id)
//	                        |      --Meta rejected / pre-send check failed-->  failed
//	                        |
//	                        +-- found by a later job:
//	                              message ID recorded     -> sent (no resend)
//	                              claimed < StaleSendingAfter ago -> left alone (in flight)
//	                              otherwise               -> failed, InterruptedSendReason
//	failed   --Retry failed (operator)-->  pending
//
// The claim is a conditional UPDATE (status = 'pending' and the campaign still
// processing), so of two jobs for one recipient only one wins, and a paused or
// cancelled campaign stops before its next send. Every job that does not win
// the claim returns nil, so its stream entry is acknowledged.
func (w *Worker) HandleRecipientJob(ctx context.Context, job *queue.RecipientJob) error {
	var campaign models.BulkMessageCampaign
	if err := w.DB.Where("id = ?", job.CampaignID).Preload("Template").First(&campaign).Error; err != nil {
		w.Log.Error("Failed to load campaign", "error", err, "campaign_id", job.CampaignID)
		return fmt.Errorf("failed to load campaign: %w", err)
	}

	var current models.BulkMessageRecipient
	if err := w.DB.Where("id = ? AND campaign_id = ?", job.RecipientID, job.CampaignID).
		First(&current).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			w.Log.Info("Recipient no longer exists, skipping job",
				"campaign_id", job.CampaignID, "recipient_id", job.RecipientID)
			return nil
		}
		return fmt.Errorf("failed to load recipient: %w", err)
	}

	switch current.Status {
	case models.MessageStatusPending:
		// Fall through to the claim.
	case models.MessageStatusSending:
		return w.resolveSending(ctx, job, &current)
	default:
		// Already sent or failed by an earlier job: this one is a duplicate.
		w.Log.Debug("Recipient already processed, skipping duplicate job",
			"recipient_id", job.RecipientID, "status", current.Status)
		return nil
	}

	claimed, err := w.claimRecipient(job)
	if err != nil {
		return err
	}
	if !claimed {
		// Paused, cancelled, or another job claimed it first.
		w.Log.Info("Recipient not claimed, skipping",
			"campaign_id", job.CampaignID, "status", campaign.Status, "recipient_id", job.RecipientID)
		return nil
	}

	// Get WhatsApp account
	var account models.WhatsAppAccount
	if err := w.DB.Where("name = ? AND organization_id = ?", campaign.WhatsAppAccount, job.OrganizationID).First(&account).Error; err != nil {
		w.Log.Error("Failed to load WhatsApp account", "error", err, "account_name", campaign.WhatsAppAccount)
		return w.failClaimed(job, "WhatsApp account not found")
	}
	w.decryptAccountSecrets(&account)

	// Get or create contact for this recipient
	// A campaign send must never resurrect a deleted contact, and the
	// recipient name from the CSV must never overwrite the name WhatsApp
	// reported for that person.
	contact, _, err := contacts.New(w.DB).Resolve(ctx, job.OrganizationID,
		contacts.Identity{Phone: job.PhoneNumber}, contacts.ResolveOpts{
			CreateIfMissing: true,
			AllowRestore:    false,
			UpdateName:      false,
			Source:          contacts.SourceCampaign,
			ProfileName:     job.RecipientName,
			Actor:           crmevents.SystemActor(),
		})
	if err != nil || contact == nil {
		w.Log.Error("Failed to get or create contact", "error", err, "phone", job.PhoneNumber)
		return w.failClaimed(job, "Failed to create contact")
	}

	// A template deleted after the campaign's jobs were queued comes back from
	// Preload as nil, and sendTemplateMessage dereferences it immediately. The
	// scheduler checks this when it starts a campaign, but a delete that lands
	// mid-run reaches the worker instead, where a panic would take down every
	// other job on the same worker (plan 10, X6).
	if campaign.Template == nil {
		w.Log.Error("Campaign template is missing, failing recipient",
			"campaign_id", job.CampaignID, "recipient", job.PhoneNumber)
		// Don't retry: the template will not come back.
		if err := w.failClaimed(job, "Campaign template no longer exists"); err != nil {
			return err
		}
		w.checkCampaignCompletion(ctx, job.CampaignID, job.OrganizationID)
		return nil
	}

	// The same rules every other send path applies (plan 00, F10): approval,
	// marketing consent, and a reachable address. Each of these used to be
	// written out per caller, and they had drifted — the worker checked
	// approval only at campaign start, so a template Meta unapproved in the
	// meantime produced a rejected send instead of a stated reason.
	//
	// Parameters are not checked here: they are filled per recipient below.
	if err := messaging.CheckTemplate(campaign.Template, contact, nil); err != nil {
		w.Log.Info("Skipping recipient", "contact_id", contact.ID,
			"phone", job.PhoneNumber, "reason", err)
		// Permanent: none of these become true by retrying.
		return w.failClaimed(job, err.Error())
	}

	// Build recipient for sending
	recipient := &models.BulkMessageRecipient{
		PhoneNumber:    job.PhoneNumber,
		RecipientName:  job.RecipientName,
		TemplateParams: job.TemplateParams,
		HeaderParams:   job.HeaderParams,
	}

	// Build the message record. sender_type marks this as a campaign send so
	// it never counts towards first-response or agent analytics.
	message := models.Message{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  job.OrganizationID,
		WhatsAppAccount: campaign.WhatsAppAccount,
		ContactID:       contact.ID,
		Direction:       models.DirectionOutgoing,
		SenderType:      models.SenderCampaign,
		MessageType:     models.MessageTypeTemplate,
		TemplateParams:  job.TemplateParams,
		Status:          models.MessageStatusPending,
		Metadata: models.JSONB{
			"campaign_id":    job.CampaignID.String(),
			"recipient_name": job.RecipientName,
		},
	}
	message.TemplateName = campaign.Template.Name
	message.Content = templateutil.ReplaceWithJSONBParams(
		campaign.Template.BodyContent, campaign.Template.BodyContent, job.TemplateParams)
	// Store campaign header media so it renders in the chat bubble
	if campaign.HeaderMediaLocalPath != "" {
		message.MediaURL = campaign.HeaderMediaLocalPath
		message.MediaMimeType = campaign.HeaderMediaMimeType
		message.MediaFilename = campaign.HeaderMediaFilename
	}

	// Persist before calling Meta, the same order SendOutgoingMessage uses.
	// Creating the row afterwards left a window where a delivery status
	// webhook could arrive for a message that did not exist yet and be
	// dropped.
	if err := w.DB.Create(&message).Error; err != nil {
		w.Log.Error("Failed to save message", "error", err, "recipient", job.PhoneNumber)
	} else if err := w.DB.Model(&models.BulkMessageRecipient{}).Where("id = ?", job.RecipientID).
		Update("message_id", message.ID).Error; err != nil {
		// Only the crash-recovery path reads this link; the send goes ahead.
		w.Log.Error("Failed to link recipient to message", "error", err, "recipient_id", job.RecipientID)
	}

	// Send template message
	waMessageID, err := w.sendTemplateMessage(ctx, &account, campaign.Template, recipient, campaign.HeaderMediaID, campaign.HeaderMediaFilename)

	if err != nil {
		w.Log.Error("Failed to send message", "error", err, "recipient", job.PhoneNumber)
		message.Status = models.MessageStatusFailed
		message.ErrorMessage = err.Error()
		if ferr := w.failClaimed(job, err.Error()); ferr != nil {
			return ferr
		}
	} else {
		w.Log.Info("Message sent", "recipient", job.PhoneNumber, "message_id", waMessageID)
		message.Status = models.MessageStatusSent
		message.WhatsAppMessageID = waMessageID
		// Record Meta's ID before anything else. Once it is stored, a job
		// that finds this recipient can see it was sent and never resends.
		if serr := w.markClaimedSent(job, waMessageID); serr != nil {
			// Leave the stream entry pending. The reclaimed job finds
			// "sending" with no ID and fails it as interrupted rather than
			// resending.
			return serr
		}
	}

	if err := w.DB.Model(&models.Message{}).Where("id = ?", message.ID).
		Updates(map[string]any{
			"status":               message.Status,
			"whats_app_message_id": message.WhatsAppMessageID,
			"error_message":        message.ErrorMessage,
		}).Error; err != nil {
		w.Log.Error("Failed to update message status", "error", err, "message_id", message.ID)
	}

	// Side effects the worker used to skip entirely by writing the row
	// directly: the contact's last-message state, the conversation record and
	// the outgoing event.
	if message.Status == models.MessageStatusSent {
		w.recordCampaignSend(ctx, contact, &message)
	}

	// Check if campaign is complete (all recipients processed)
	w.checkCampaignCompletion(ctx, job.CampaignID, job.OrganizationID)

	return nil
}

// updateRecipientStatus updates the recipient's status in the database
func (w *Worker) updateRecipientStatus(recipientID uuid.UUID, status models.MessageStatus, waMessageID, errorMsg string) {
	updates := map[string]any{
		"status":               status,
		"whats_app_message_id": waMessageID,
	}
	if status == models.MessageStatusSent {
		updates["sent_at"] = time.Now()
	}
	if errorMsg != "" {
		updates["error_message"] = errorMsg
	}
	w.DB.Model(&models.BulkMessageRecipient{}).Where("id = ?", recipientID).Updates(updates)
}

// incrementCampaignCount increments a campaign counter atomically
func (w *Worker) incrementCampaignCount(campaignID uuid.UUID, column string) {
	w.DB.Model(&models.BulkMessageCampaign{}).
		Where("id = ?", campaignID).
		Update(column, gorm.Expr(column+" + 1"))
}

// claimRecipient moves a recipient from pending to sending, but only while its
// campaign is still running. It reports whether this job won the claim.
func (w *Worker) claimRecipient(job *queue.RecipientJob) (bool, error) {
	now := time.Now()
	res := w.DB.Model(&models.BulkMessageRecipient{}).
		Where("id = ? AND campaign_id = ? AND status = ?",
			job.RecipientID, job.CampaignID, models.MessageStatusPending).
		Where("EXISTS (SELECT 1 FROM bulk_message_campaigns c WHERE c.id = ? AND c.status IN ? AND c.deleted_at IS NULL)",
			job.CampaignID, sendingCampaignStatuses).
		Updates(map[string]any{
			"status":        models.MessageStatusSending,
			"claimed_at":    now,
			"error_message": "",
		})
	if res.Error != nil {
		return false, fmt.Errorf("failed to claim recipient: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
}

// markClaimedSent records Meta's message ID and the sent status in one
// statement, with the campaign's sent counter in the same transaction. It
// retries briefly: the send has already happened, and losing this write means
// the recipient is later reported as interrupted.
func (w *Worker) markClaimedSent(job *queue.RecipientJob, waMessageID string) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		}
		err = w.DB.Transaction(func(tx *gorm.DB) error {
			now := time.Now()
			res := tx.Model(&models.BulkMessageRecipient{}).
				Where("id = ? AND status = ?", job.RecipientID, models.MessageStatusSending).
				Updates(map[string]any{
					"status":               models.MessageStatusSent,
					"whats_app_message_id": waMessageID,
					"sent_at":              now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				w.Log.Warn("Recipient left the sending state before its send was recorded",
					"recipient_id", job.RecipientID, "whatsapp_message_id", waMessageID)
				return nil
			}
			return tx.Model(&models.BulkMessageCampaign{}).Where("id = ?", job.CampaignID).
				Update("sent_count", gorm.Expr("sent_count + 1")).Error
		})
		if err == nil {
			return nil
		}
	}
	w.Log.Error("Failed to record a completed send", "error", err,
		"recipient_id", job.RecipientID, "whatsapp_message_id", waMessageID)
	return fmt.Errorf("failed to record sent recipient: %w", err)
}

// failClaimed moves a claimed recipient to failed and counts it. A recipient
// some other job already resolved is left alone and not counted twice.
func (w *Worker) failClaimed(job *queue.RecipientJob, reason string) error {
	err := w.DB.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&models.BulkMessageRecipient{}).
			Where("id = ? AND status = ?", job.RecipientID, models.MessageStatusSending).
			Updates(map[string]any{
				"status":        models.MessageStatusFailed,
				"error_message": reason,
			})
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		return tx.Model(&models.BulkMessageCampaign{}).Where("id = ?", job.CampaignID).
			Update("failed_count", gorm.Expr("failed_count + 1")).Error
	})
	if err != nil {
		// The recipient stays "sending"; the reclaimed job fails it.
		return fmt.Errorf("failed to record failed recipient: %w", err)
	}
	return nil
}

// resolveSending handles a job that finds its recipient already claimed.
//
// That is either a duplicate job racing a send still in flight, or the
// reclaimed job of a worker that died mid-send. It never calls Meta.
func (w *Worker) resolveSending(ctx context.Context, job *queue.RecipientJob, rec *models.BulkMessageRecipient) error {
	if rec.WhatsAppMessageID != "" {
		// Meta accepted it; the worker stopped before marking it sent.
		err := w.DB.Transaction(func(tx *gorm.DB) error {
			res := tx.Model(&models.BulkMessageRecipient{}).
				Where("id = ? AND status = ?", rec.ID, models.MessageStatusSending).
				Updates(map[string]any{
					"status":  models.MessageStatusSent,
					"sent_at": gorm.Expr("COALESCE(sent_at, ?)", time.Now()),
				})
			if res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
			return tx.Model(&models.BulkMessageCampaign{}).Where("id = ?", job.CampaignID).
				Update("sent_count", gorm.Expr("sent_count + 1")).Error
		})
		if err != nil {
			return fmt.Errorf("failed to complete interrupted send: %w", err)
		}
		w.settleMessageRow(rec, models.MessageStatusSent, rec.WhatsAppMessageID, "")
		w.Log.Info("Recovered a sent recipient without resending",
			"recipient_id", rec.ID, "whatsapp_message_id", rec.WhatsAppMessageID)
		w.checkCampaignCompletion(ctx, job.CampaignID, job.OrganizationID)
		return nil
	}

	if rec.ClaimedAt != nil && time.Since(*rec.ClaimedAt) < StaleSendingAfter {
		// Another worker is sending it now. This job is a duplicate; the
		// other job, or its reclaim if that worker dies, settles the row.
		w.Log.Debug("Recipient is being sent by another job, skipping duplicate",
			"recipient_id", rec.ID)
		return nil
	}

	// The worker died between claiming and recording Meta's answer. The
	// message may have gone out, so it is failed with a stated reason, never
	// resent automatically. The operator can retry it.
	if err := w.failClaimed(job, InterruptedSendReason); err != nil {
		return err
	}
	w.settleMessageRow(rec, models.MessageStatusFailed, "", InterruptedSendReason)
	w.Log.Warn("Failed an interrupted campaign send without resending",
		"recipient_id", rec.ID, "campaign_id", job.CampaignID)
	w.checkCampaignCompletion(ctx, job.CampaignID, job.OrganizationID)
	return nil
}

// settleMessageRow brings the chat message row of an interrupted send in line
// with its recipient, so it does not stay "pending" in the inbox for ever.
func (w *Worker) settleMessageRow(rec *models.BulkMessageRecipient, status models.MessageStatus, waMessageID, reason string) {
	if rec.MessageID == nil {
		return
	}
	updates := map[string]any{"status": status}
	if waMessageID != "" {
		updates["whats_app_message_id"] = waMessageID
	}
	if reason != "" {
		updates["error_message"] = reason
	}
	if err := w.DB.Model(&models.Message{}).
		Where("id = ? AND status = ?", *rec.MessageID, models.MessageStatusPending).
		Updates(updates).Error; err != nil {
		w.Log.Error("Failed to settle message row of interrupted send", "error", err, "message_id", *rec.MessageID)
	}
}

// publishCampaignStats publishes campaign stats for real-time updates
func (w *Worker) publishCampaignStats(ctx context.Context, campaignID, organizationID uuid.UUID) {
	var campaign models.BulkMessageCampaign
	if err := w.DB.Where("id = ?", campaignID).First(&campaign).Error; err != nil {
		return
	}

	_ = w.Publisher.PublishCampaignStats(ctx, &queue.CampaignStatsUpdate{
		CampaignID:     campaignID.String(),
		OrganizationID: organizationID,
		Status:         campaign.Status,
		SentCount:      campaign.SentCount,
		DeliveredCount: campaign.DeliveredCount,
		ReadCount:      campaign.ReadCount,
		FailedCount:    campaign.FailedCount,
	})
}

// checkCampaignCompletion checks if all recipients are processed and marks campaign as completed
func (w *Worker) checkCampaignCompletion(ctx context.Context, campaignID, organizationID uuid.UUID) {
	// Count recipients not yet settled. A "sending" recipient is still owed
	// an outcome, so the campaign is not complete while one remains.
	var pendingCount int64
	w.DB.Model(&models.BulkMessageRecipient{}).
		Where("campaign_id = ? AND status IN ?", campaignID,
			[]models.MessageStatus{models.MessageStatusPending, models.MessageStatusSending}).
		Count(&pendingCount)

	// If no pending recipients, mark campaign as completed
	if pendingCount == 0 {
		var campaign models.BulkMessageCampaign
		if err := w.DB.Where("id = ?", campaignID).First(&campaign).Error; err != nil {
			return
		}

		// Only complete if currently processing
		if campaign.Status != models.CampaignStatusProcessing {
			return
		}

		now := time.Now()
		w.DB.Model(&campaign).Updates(map[string]any{
			"status":       models.CampaignStatusCompleted,
			"completed_at": now,
		})

		w.Log.Info("Campaign completed", "campaign_id", campaignID, "sent", campaign.SentCount, "failed", campaign.FailedCount)

		// Publish completion status
		_ = w.Publisher.PublishCampaignStats(ctx, &queue.CampaignStatsUpdate{
			CampaignID:     campaignID.String(),
			OrganizationID: organizationID,
			Status:         models.CampaignStatusCompleted,
			SentCount:      campaign.SentCount,
			DeliveredCount: campaign.DeliveredCount,
			ReadCount:      campaign.ReadCount,
			FailedCount:    campaign.FailedCount,
		})
	} else {
		// Publish current stats
		w.publishCampaignStats(ctx, campaignID, organizationID)
	}
}

// sendTemplateMessage sends a template message via WhatsApp Cloud API
func (w *Worker) sendTemplateMessage(ctx context.Context, account *models.WhatsAppAccount, template *models.Template, recipient *models.BulkMessageRecipient, campaignHeaderMediaID, campaignHeaderMediaFilename string) (string, error) {
	waAccount := account.ToWAAccount()

	// Resolve body parameters into a map for BuildTemplateComponents
	resolvedParams := templateutil.ResolveParams(template.BodyContent, recipient.TemplateParams)
	bodyParams := make(map[string]string, len(resolvedParams))
	paramNames := templateutil.ExtParamNames(template.BodyContent)
	for i, val := range resolvedParams {
		if i < len(paramNames) {
			bodyParams[paramNames[i]] = val
		} else {
			bodyParams[fmt.Sprintf("%d", i+1)] = val
		}
	}

	// Resolve the header text parameter (if any) into its own map. Prefer
	// recipient.HeaderParams (new path, populated by AddRecipients) and fall
	// back to a TemplateParams lookup for legacy recipient rows persisted
	// before HeaderParams existed.
	var headerParams map[string]string
	if template.HeaderType == "TEXT" {
		if hNames := templateutil.ExtParamNames(template.HeaderContent); len(hNames) == 1 {
			name := hNames[0]
			if raw, ok := recipient.HeaderParams[name]; ok {
				headerParams = map[string]string{name: fmt.Sprintf("%v", raw)}
			} else if raw, ok := recipient.TemplateParams[name]; ok {
				headerParams = map[string]string{name: fmt.Sprintf("%v", raw)}
			}
		}
	}

	// Use the shared component builder (same as chat template sending).
	components, err := whatsapp.BuildTemplateComponents(
		bodyParams,
		template.HeaderType, template.HeaderContent,
		headerParams,
		campaignHeaderMediaID, campaignHeaderMediaFilename,
	)
	if err != nil {
		return "", fmt.Errorf("failed to build template components: %w", err)
	}
	// Add auto-generated button components (Flow needs flow_token)
	flowComponents := whatsapp.AutoButtonComponents(template.Buttons)
	components = append(components, flowComponents...)

	rcpt := whatsapp.Recipient{Phone: recipient.PhoneNumber}
	return w.WhatsApp.SendTemplateMessage(ctx, waAccount, rcpt, template.Name, template.Language, components)
}

// decryptAccountSecrets decrypts the encrypted secrets on a WhatsApp account.
func (w *Worker) decryptAccountSecrets(account *models.WhatsAppAccount) {
	var key string
	if w.Config != nil {
		key = w.Config.App.EncryptionKey
	}
	account.DecryptSecrets(key)
}

// Close cleans up worker resources
func (w *Worker) Close() error {
	if w.Consumer != nil {
		return w.Consumer.Close()
	}
	return nil
}

// recordCampaignSend applies the side effects a campaign send used to skip.
//
// The worker wrote Message rows directly, so a campaign never updated the
// contact's last-message state (the inbox showed nothing) and never produced a
// message.outgoing event (no webhook, no realtime update). It has no *App and
// cannot reach the WebSocket hub, but it does not need to: writing an outbox
// row is enough, and the relay fans the event out to every replica.
func (w *Worker) recordCampaignSend(ctx context.Context, contact *models.Contact, message *models.Message) {
	now := time.Now()
	if err := w.DB.Model(&models.Contact{}).Where("id = ?", contact.ID).
		Updates(map[string]any{
			"last_message_at":      now,
			"last_message_preview": campaignPreview(message),
		}).Error; err != nil {
		w.Log.Error("Failed to update contact after campaign send", "error", err, "contact_id", contact.ID)
	}

	// Record the send against the contact's conversation, the same hook
	// SendOutgoingMessage runs (plan 10, S4/X3). RecordOutbound deliberately
	// does not open a conversation for a campaign sender — a blast to ten
	// thousand contacts is not ten thousand conversations — but where one is
	// already open the message belongs to it and has to be counted and linked,
	// or the thread shows a message the conversation does not know about.
	if conv, err := conversation.New(w.DB).RecordOutbound(ctx, message.OrganizationID,
		contact.ID, message.SenderType, nil, now); err != nil {
		w.Log.Error("Failed to record campaign send against conversation",
			"error", err, "message_id", message.ID)
	} else if conv != nil {
		if err := w.DB.Model(&models.Message{}).Where("id = ?", message.ID).
			Update("conversation_id", conv.ID.String()).Error; err != nil {
			w.Log.Error("Failed to link campaign message to conversation",
				"error", err, "message_id", message.ID)
		}
	}

	event := crmevents.New(message.OrganizationID, string(models.WebhookEventMessageOutgoing),
		crmevents.SystemActor(), map[string]any{
			"message_id":       message.ID.String(),
			"contact_id":       contact.ID.String(),
			"contact_phone":    contact.PhoneNumber,
			"contact_name":     contact.ProfileName,
			"message_type":     string(message.MessageType),
			"content":          message.Content,
			"whatsapp_account": message.WhatsAppAccount,
			"direction":        string(models.DirectionOutgoing),
		}).ForContact(contact.ID).About(crmevents.SubjectMessage, message.ID)

	if err := crmevents.Publish(w.DB, event); err != nil {
		w.Log.Error("Failed to publish campaign send event", "error", err, "message_id", message.ID)
	}
}

// campaignPreview builds the inbox preview line for a campaign message.
func campaignPreview(message *models.Message) string {
	if message.Content != "" {
		return message.Content
	}
	if message.TemplateName != "" {
		return "Template: " + message.TemplateName
	}
	return "Template message"
}
