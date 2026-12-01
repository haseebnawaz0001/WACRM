package worker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/contacts"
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

	// Get or create contact for this recipient.
	// A campaign send must never resurrect a deleted contact, and the
	// recipient name from the CSV must never overwrite the name WhatsApp
	// reported for that person. The lifecycle service expands a local number
	// with the organization's country code (COR-32), so "0321…" in a CSV
	// finds the imported "92321…" instead of creating a second contact.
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
	// Preload as nil. The scheduler checks this when it starts a campaign, but
	// a delete that lands mid-run reaches the worker instead (plan 10, X6).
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

	// The values come from the job, the button values from the recipient row
	// (jobs queued before button values existed carry none).
	recipient := &models.BulkMessageRecipient{
		PhoneNumber:    job.PhoneNumber,
		RecipientName:  job.RecipientName,
		TemplateParams: job.TemplateParams,
		HeaderParams:   job.HeaderParams,
		ButtonParams:   current.ButtonParams,
	}
	req := campaignRequest(&account, campaign.Template, contact, recipient,
		campaign.HeaderMediaID, campaign.HeaderMediaFilename)
	req.MediaURL = campaign.HeaderMediaLocalPath
	req.MediaMimeType = campaign.HeaderMediaMimeType
	req.TemplateParams = job.TemplateParams
	req.Metadata = models.JSONB{
		"campaign_id":    job.CampaignID.String(),
		"recipient_name": job.RecipientName,
	}

	// The shared messaging service (DUP-01, COR-23): the same approval,
	// consent and template-value check as every other path, run with this
	// recipient's real values (COR-37); the same row; and on success the same
	// message.sent event, conversation link and inbox preview.
	svc := w.messaging()
	message, err := svc.Prepare(ctx, req, messaging.Options{SenderType: models.SenderCampaign})
	if err != nil {
		// A refusal is permanent: none of these become true by retrying. A
		// row that could not be saved is not sent either — a message that
		// reaches WhatsApp but not the CRM is worse than one the operator
		// can see failed and retry (COR-23).
		reason := err.Error()
		if messaging.IsRefusal(err) {
			w.Log.Info("Skipping recipient", "contact_id", contact.ID, "phone", job.PhoneNumber, "reason", err)
		} else {
			w.Log.Error("Failed to save campaign message", "error", err, "recipient", job.PhoneNumber)
			reason = "Failed to save the message: " + reason
		}
		if ferr := w.failClaimed(job, reason); ferr != nil {
			return ferr
		}
		w.checkCampaignCompletion(ctx, job.CampaignID, job.OrganizationID)
		return nil
	}

	// The crash-recovery path reads the message link to settle the row; the
	// contact link lets results be read back per contact (COR-32).
	if err := w.DB.Model(&models.BulkMessageRecipient{}).Where("id = ?", job.RecipientID).
		Updates(map[string]any{"message_id": message.ID, "contact_id": contact.ID}).Error; err != nil {
		w.Log.Error("Failed to link recipient to message", "error", err, "recipient_id", job.RecipientID)
	}

	waMessageID, sendErr := svc.Transmit(ctx, req)
	if sendErr != nil {
		w.Log.Error("Failed to send message", "error", sendErr, "recipient", job.PhoneNumber)
		if ferr := w.failClaimed(job, sendErr.Error()); ferr != nil {
			return ferr
		}
	} else {
		w.Log.Info("Message sent", "recipient", job.PhoneNumber, "message_id", waMessageID)
		// Record Meta's ID before anything else. Once it is stored, a job
		// that finds this recipient can see it was sent and never resends.
		if serr := w.markClaimedSent(job, waMessageID); serr != nil {
			// Leave the stream entry pending. The reclaimed job finds
			// "sending" with no ID and fails it as interrupted rather than
			// resending; settleMessageRow brings the row in line.
			return serr
		}
	}

	if err := svc.Settle(ctx, message, req, waMessageID, sendErr); err != nil {
		w.Log.Error("Failed to record campaign send", "error", err, "message_id", message.ID)
	}

	// Check if campaign is complete (all recipients processed)
	w.checkCampaignCompletion(ctx, job.CampaignID, job.OrganizationID)

	return nil
}

// messaging returns the shared send service for the worker's database and
// WhatsApp client.
func (w *Worker) messaging() *messaging.Service {
	return messaging.New(w.DB, w.WhatsApp)
}

// campaignRequest builds the send request for one recipient.
//
// Body values are keyed by the template's own names, resolving positional
// keys; the TEXT header's value comes from the recipient's header values,
// falling back to its template values for rows saved before header values
// existed; and the dynamic URL button values ride along, which the worker
// used to drop, so a template with a tracking link failed from a campaign
// and worked from the API (COR-23).
func campaignRequest(account *models.WhatsAppAccount, template *models.Template, contact *models.Contact,
	recipient *models.BulkMessageRecipient, headerMediaID, headerMediaFilename string) *messaging.Request {

	resolved := templateutil.ResolveParams(template.BodyContent, recipient.TemplateParams)
	paramNames := templateutil.ExtParamNames(template.BodyContent)
	bodyParams := make(map[string]string, len(resolved))
	for i, val := range resolved {
		if i < len(paramNames) {
			bodyParams[paramNames[i]] = val
		} else {
			bodyParams[strconv.Itoa(i+1)] = val
		}
	}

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

	var buttonParams map[string]string
	if len(recipient.ButtonParams) > 0 {
		buttonParams = make(map[string]string, len(recipient.ButtonParams))
		for key, raw := range recipient.ButtonParams {
			buttonParams[key] = fmt.Sprintf("%v", raw)
		}
	}

	return &messaging.Request{
		Account:             account,
		Contact:             contact,
		Type:                models.MessageTypeTemplate,
		Template:            template,
		BodyParams:          bodyParams,
		HeaderParams:        headerParams,
		HeaderMediaID:       headerMediaID,
		HeaderMediaFilename: headerMediaFilename,
		ButtonURLParams:     buttonParams,
	}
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

// sendTemplateMessage sends one recipient's template through the messaging
// service's transport, addressing the recipient by phone. It is the transport
// step on its own, without recording; HandleRecipientJob records through the
// service as well.
func (w *Worker) sendTemplateMessage(ctx context.Context, account *models.WhatsAppAccount, template *models.Template, recipient *models.BulkMessageRecipient, campaignHeaderMediaID, campaignHeaderMediaFilename string) (string, error) {
	contact := &models.Contact{PhoneNumber: recipient.PhoneNumber}
	req := campaignRequest(account, template, contact, recipient, campaignHeaderMediaID, campaignHeaderMediaFilename)
	return w.messaging().Transmit(ctx, req)
}
