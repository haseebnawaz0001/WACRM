package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contactquery"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/notify"
	"github.com/shridarpatil/whatomate/internal/queue"
	"github.com/shridarpatil/whatomate/internal/scheduler"
	"github.com/shridarpatil/whatomate/internal/worker"
	"gorm.io/gorm"
)

// RegisterJobs registers the periodic jobs the server owns (plan 00, F4).
//
// Everything here runs behind the scheduler's leader lock, so adding a replica
// does not multiply the work. Jobs must be idempotent and safe to skip a tick.
func (a *App) RegisterJobs(s *scheduler.Scheduler) {
	s.Register(scheduler.Job{
		Name:     "scheduled_campaigns",
		Interval: time.Minute,
		Timeout:  5 * time.Minute,
		Run:      a.startDueCampaigns,
	})
	s.Register(scheduler.Job{
		Name:     "conversation_snooze_wakeup",
		Interval: time.Minute,
		Timeout:  2 * time.Minute,
		Run:      a.wakeSnoozedConversations,
	})
	s.Register(scheduler.Job{
		Name:     "task_due_notifier",
		Interval: time.Minute,
		Timeout:  3 * time.Minute,
		Run:      a.notifyDueTasks,
	})
	// Time-based automation rules (plan 08). Nothing happens when a customer
	// goes quiet, so somebody has to go looking; five minutes is fine-grained
	// enough for rules measured in hours and days.
	s.Register(scheduler.Job{
		Name:     "automation_time_triggers",
		Interval: 5 * time.Minute,
		Timeout:  10 * time.Minute,
		Run:      a.runAutomationTimeTriggers,
	})
	// Automation waits (plan 08). A run parked at "wait a day" carries on when
	// the day is up; every minute, because the shortest wait is one.
	s.Register(scheduler.Job{
		Name:     "automation_waits",
		Interval: time.Minute,
		Timeout:  5 * time.Minute,
		Run:      a.resumeAutomationWaits,
	})
	// Run history is for debugging what happened recently, not an archive.
	s.Register(scheduler.Job{
		Name:     "automation_runs_retention",
		Interval: 24 * time.Hour,
		Timeout:  10 * time.Minute,
		Run:      a.pruneAutomationRuns,
	})
	// Segment counts go stale as contacts change (plan 05). A number with no
	// age beside it is a number people quote long after it was true.
	s.Register(scheduler.Job{
		Name:     "segment_count_refresh",
		Interval: 15 * time.Minute,
		Timeout:  10 * time.Minute,
		Run:      a.refreshSegmentCounts,
	})
	// Duplicate scanning (plan 06). Two records for one person is a problem
	// that grows quietly; nobody goes looking for it by hand.
	s.Register(scheduler.Job{
		Name:     "duplicate_scan",
		Interval: 6 * time.Hour,
		Timeout:  15 * time.Minute,
		Run:      a.scanForDuplicates,
	})
	// Chatbot session timeouts (plan 10, X14). Runs every minute because the
	// shortest timeout an organization can configure is one minute, and a
	// session that times out ten minutes late has already resumed on the
	// customer's next unrelated message.
	s.Register(scheduler.Job{
		Name:     "chatbot_session_timeout",
		Interval: time.Minute,
		Timeout:  2 * time.Minute,
		Run:      a.TimeoutStaleChatSessions,
	})
	// SLA deadlines (plan 03). Under the scheduler's leader lock, so three
	// replicas produce one pass rather than three sets of warnings.
	sla := NewSLAProcessor(a, time.Minute)
	s.Register(scheduler.Job{
		Name:     "sla_processor",
		Interval: time.Minute,
		Timeout:  2 * time.Minute,
		Run:      sla.RunOnce,
	})
	// Conversations that quietly ended (plan 10, S5). Independent of the SLA
	// feature: an organization that does not want response-time alerting still
	// needs an inbox that finishes things. Quarter-hourly is fine for a rule
	// measured in hours.
	s.Register(scheduler.Job{
		Name:     "conversation_idle_sweep",
		Interval: 15 * time.Minute,
		Timeout:  10 * time.Minute,
		Run:      a.sweepIdleConversations,
	})
}

// sweepIdleConversations closes conversations nothing has happened in.
//
// It walks organizations one at a time because the thresholds are per
// organization, and skips the ones that have switched both rules off before
// touching the conversations table at all.
func (a *App) sweepIdleConversations(ctx context.Context) error {
	var orgIDs []uuid.UUID
	if err := a.DB.WithContext(ctx).Model(&models.Organization{}).
		Pluck("id", &orgIDs).Error; err != nil {
		return err
	}

	conversations := a.Conversations()
	now := time.Now().UTC()

	for _, orgID := range orgIDs {
		set := a.inboxSettings(orgID)
		if set.AutoResolveIdle <= 0 && set.PendingTimeout <= 0 {
			continue
		}

		result, err := conversations.SweepIdle(ctx, orgID, now)
		if err != nil {
			// One organization's failure must not stop the rest: a bad
			// setting or a lock timeout in one tenant would otherwise leave
			// every other tenant's inbox growing.
			a.Log.Error("Idle conversation sweep failed", "error", err, "org_id", orgID)
			continue
		}
		if result.Idle > 0 || result.Pending > 0 {
			a.Log.Info("Closed idle conversations",
				"org_id", orgID, "idle", result.Idle, "pending", result.Pending)
		}
	}
	return nil
}

// SegmentCountStaleAfter is how recently a segment must have been used for the
// refresher to bother recounting it. Recounting every saved audience every
// quarter hour would spend the database on numbers nobody is reading.
const SegmentCountStaleAfter = 7 * 24 * time.Hour

// refreshSegmentCounts recounts the segments people are actually using.
func (a *App) refreshSegmentCounts(ctx context.Context) error {
	var rows []models.Segment
	if err := a.DB.WithContext(ctx).
		Where("last_used_at IS NOT NULL AND last_used_at > ?", time.Now().UTC().Add(-SegmentCountStaleAfter)).
		Find(&rows).Error; err != nil {
		return err
	}

	for _, segment := range rows {
		registry, err := a.contactRegistry(segment.OrganizationID)
		if err != nil {
			a.Log.Error("Failed to build registry for segment count", "error", err,
				"segment_id", segment.ID)
			continue
		}
		// The refreshed number is the organization's, not one viewer's, so it
		// is counted unscoped; browsing still applies the viewer's scope.
		viewer := contactquery.Viewer{OrgID: segment.OrganizationID, CanSeeAllContacts: true}
		if _, err := a.Segments().Count(ctx, registry, viewer, segment.ID); err != nil {
			a.Log.Error("Failed to refresh segment count", "error", err, "segment_id", segment.ID)
		}
	}
	return nil
}

// scanForDuplicates looks for contacts that are probably the same person
// (plan 06).
func (a *App) scanForDuplicates(ctx context.Context) error {
	var orgIDs []uuid.UUID
	if err := a.DB.WithContext(ctx).Model(&models.Organization{}).Pluck("id", &orgIDs).Error; err != nil {
		return err
	}

	service := a.Dedupe()
	for _, orgID := range orgIDs {
		found, err := service.Scan(ctx, orgID)
		if err != nil {
			a.Log.Error("Duplicate scan failed", "error", err, "org_id", orgID)
			continue
		}
		if found > 0 {
			a.Log.Info("Duplicate candidates found", "org_id", orgID, "count", found)
		}
	}
	return nil
}

// runAutomationTimeTriggers fires the rules the scheduler owns (plan 08).
func (a *App) runAutomationTimeTriggers(ctx context.Context) error {
	fired, err := a.AutomationEngine().RunTimeTriggers(ctx)
	if err != nil {
		return err
	}
	if fired > 0 {
		a.Log.Info("Automation time triggers fired", "count", fired)
	}
	return nil
}

// resumeAutomationWaits carries on runs whose wait is over.
func (a *App) resumeAutomationWaits(ctx context.Context) error {
	resumed, err := a.AutomationEngine().ResumeWaits(ctx)
	if err != nil {
		return err
	}
	if resumed > 0 {
		a.Log.Info("Automation waits resumed", "count", resumed)
	}
	return nil
}

// AutomationRunRetention is how long a run stays readable.
const AutomationRunRetention = 30 * 24 * time.Hour

// pruneAutomationRuns deletes run history past the retention window.
func (a *App) pruneAutomationRuns(ctx context.Context) error {
	cutoff := time.Now().UTC().Add(-AutomationRunRetention)
	// A run still waiting is not history yet: deleting it would strand the
	// contact parked inside it.
	res := a.DB.WithContext(ctx).
		Where("started_at < ? AND status <> ?", cutoff, models.AutomationWaiting).
		Delete(&models.AutomationRun{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		a.Log.Info("Pruned automation runs", "rows", res.RowsAffected)
	}
	return nil
}

// notifyDueTasks reminds owners about tasks coming due, and about tasks that
// have lapsed (plan 04).
//
// A due date nobody is told about is a due date nobody meets. Each task is
// claimed by stamping the notification column, so a task is reminded once even
// though the job runs every minute.
func (a *App) notifyDueTasks(ctx context.Context) error {
	now := time.Now().UTC()

	if err := a.notifyTaskBatch(ctx, now,
		a.DB.Where("status = ? AND remind_at IS NOT NULL AND remind_at <= ? AND reminder_sent_at IS NULL",
			models.TaskOpen, now),
		"reminder_sent_at", models.NotificationTaskDue,
		"Task due soon", "A task you own is due soon."); err != nil {
		return err
	}

	// Overdue is derived from status and due_at; overdue_notified_at only
	// records that we said so, so the flag can never disagree with the data.
	return a.notifyTaskBatch(ctx, now,
		a.DB.Where("status = ? AND due_at < ? AND overdue_notified_at IS NULL",
			models.TaskOpen, now),
		"overdue_notified_at", models.NotificationTaskOverdue,
		"Task overdue", "A task you own is past its due date.")
}

// notifyTaskBatch notifies the owners of one batch and stamps the claim column.
func (a *App) notifyTaskBatch(ctx context.Context, now time.Time, query *gorm.DB, claimColumn, notificationType, title, body string) error {
	var due []models.Task
	// A follow-up for a deleted contact is nobody's work (plan 10, S2).
	// Chasing the owner about it would be asking them to call a customer the
	// organization has removed.
	query = query.Where(
		"EXISTS (SELECT 1 FROM contacts c WHERE c.id = tasks.contact_id AND c.deleted_at IS NULL)")
	if err := query.WithContext(ctx).Limit(500).Find(&due).Error; err != nil {
		return err
	}

	for i := range due {
		task := due[i]

		// Claim first: if the notification fails we would rather miss one
		// than send it on every tick forever. The overdue event commits with
		// the claim, so it is neither lost nor emitted twice (DUP-04).
		claimed := false
		err := a.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			result := tx.Model(&models.Task{}).
				Where("id = ? AND "+claimColumn+" IS NULL", task.ID).
				Update(claimColumn, now)
			if result.Error != nil || result.RowsAffected == 0 {
				return result.Error
			}
			claimed = true
			if notificationType != models.NotificationTaskOverdue {
				return nil
			}
			// The trigger's task-type filter reads type_key (COR-06).
			var typeKeys []string
			if err := tx.Model(&models.TaskType{}).
				Where("id = ?", task.TypeID).Limit(1).Pluck("key", &typeKeys).Error; err != nil {
				return err
			}
			typeKey := ""
			if len(typeKeys) > 0 {
				typeKey = typeKeys[0]
			}
			return crmevents.PublishTx(tx, crmevents.New(task.OrganizationID, "task.overdue",
				crmevents.SystemActor(), map[string]any{
					"task_id":  task.ID.String(),
					"title":    task.Title,
					"due_at":   task.DueAt.UTC(),
					"owner_id": task.OwnerID.String(),
					"status":   task.Status,
					"type_key": typeKey,
				}).ForContact(task.ContactID).About(crmevents.SubjectTask, task.ID))
		})
		if err != nil {
			a.Log.Error("Failed to claim task notification", "error", err, "task_id", task.ID)
			continue
		}
		if !claimed {
			continue
		}

		if err := a.Notify().Send(ctx, notify.Input{
			OrgID:   task.OrganizationID,
			UserIDs: []uuid.UUID{task.OwnerID},
			Type:    notificationType,
			Title:   title,
			Body:    task.Title,
			Link:    "/tasks?task=" + task.ID.String(),
			Entity:  notify.Entity{Type: "task", ID: &task.ID},
		}); err != nil {
			a.Log.Error("Failed to notify task owner", "error", err, "task_id", task.ID)
		}
	}

	return nil
}

// wakeSnoozedConversations reopens conversations whose snooze has expired
// (plan 03).
//
// Snoozing is "deal with this later"; without something to wake them, later
// never arrives and the conversation stays invisible to every inbox view.
//
// Conversations are woken in batches and each one is claimed by its status, so
// a conversation someone reopened by hand in the meantime is left alone.
func (a *App) wakeSnoozedConversations(ctx context.Context) error {
	var due []models.Conversation
	if err := a.DB.WithContext(ctx).
		Where("status = ? AND snoozed_until IS NOT NULL AND snoozed_until <= ?",
			models.ConversationSnoozed, time.Now().UTC()).
		Limit(500).Find(&due).Error; err != nil {
		return err
	}

	for i := range due {
		conv := due[i]
		// The status change and its event commit together (DUP-04).
		woken := false
		err := a.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			result := tx.Model(&models.Conversation{}).
				Where("id = ? AND status = ?", conv.ID, models.ConversationSnoozed).
				Updates(map[string]any{
					"status":        models.ConversationOpen,
					"snoozed_until": nil,
				})
			if result.Error != nil || result.RowsAffected == 0 {
				// RowsAffected 0: someone changed it first; nothing to announce.
				return result.Error
			}
			woken = true
			return crmevents.PublishTx(tx, crmevents.New(conv.OrganizationID, "conversation.status_changed",
				crmevents.SystemActor(), map[string]any{
					"conversation_id": conv.ID.String(),
					"from":            string(models.ConversationSnoozed),
					"to":              string(models.ConversationOpen),
					"reason":          "snooze_expired",
				}).ForContact(conv.ContactID).About(crmevents.SubjectConversation, conv.ID))
		})
		if err != nil {
			a.Log.Error("Failed to wake snoozed conversation", "error", err, "conversation_id", conv.ID)
			continue
		}
		if !woken {
			continue
		}

		// Tell whoever snoozed it that it is back, or the wake-up is silent
		// and they only find it by chance.
		if conv.SnoozedByID != nil {
			if err := a.Notify().Send(ctx, notify.Input{
				OrgID:   conv.OrganizationID,
				UserIDs: []uuid.UUID{*conv.SnoozedByID},
				Type:    models.NotificationConversationSnoozeEnded,
				Title:   "Snoozed conversation is back",
				Body:    "A conversation you snoozed is due for attention.",
				Link:    "/chat/" + conv.ContactID.String(),
				Entity:  notify.Entity{Type: "conversation", ID: &conv.ID},
			}); err != nil {
				a.Log.Error("Failed to notify snooze wakeup", "error", err, "conversation_id", conv.ID)
			}
		}
	}

	return nil
}

// startDueCampaigns starts campaigns whose scheduled time has arrived.
//
// Scheduling a campaign stored scheduled_at and set the status to "scheduled",
// and then nothing ever looked at it again — the campaign simply never sent.
// Starting one was only possible by pressing the button manually.
func (a *App) startDueCampaigns(ctx context.Context) error {
	// Settle sends whose stream entry has been given up on first, so a
	// campaign stuck on them completes on this same tick.
	if err := a.failAbandonedSends(ctx); err != nil {
		a.Log.Error("Failed to settle abandoned campaign sends", "error", err)
	}

	var due []models.BulkMessageCampaign
	if err := a.DB.WithContext(ctx).
		Where("status = ? AND scheduled_at IS NOT NULL AND scheduled_at <= ?",
			models.CampaignStatusScheduled, time.Now()).
		Find(&due).Error; err != nil {
		return err
	}

	for i := range due {
		campaign := due[i]
		if err := a.startScheduledCampaign(ctx, &campaign); err != nil {
			// One broken campaign must not stop the others from starting.
			a.Log.Error("Failed to start scheduled campaign",
				"campaign_id", campaign.ID, "error", err)
		}
	}
	return nil
}

// startScheduledCampaign performs the same work as the manual start button.
func (a *App) startScheduledCampaign(ctx context.Context, campaign *models.BulkMessageCampaign) error {
	// A segment-targeted campaign builds its recipients at start (plan 05), so
	// a campaign scheduled last week goes to whoever matches today. The actor
	// is the campaign's creator, because nobody pressed anything.
	if _, err := a.materializeSegmentAudience(campaign.OrganizationID, campaign.CreatedBy, campaign); err != nil {
		return err
	}

	var recipients []models.BulkMessageRecipient
	if err := a.DB.WithContext(ctx).
		Where("campaign_id = ? AND status = ?", campaign.ID, models.MessageStatusPending).
		Find(&recipients).Error; err != nil {
		return err
	}

	if len(recipients) == 0 {
		// Nothing to send. Complete it rather than leaving it scheduled
		// forever, where it would be retried on every tick.
		return a.DB.WithContext(ctx).Model(campaign).Updates(map[string]any{
			"status":       models.CampaignStatusCompleted,
			"completed_at": time.Now(),
		}).Error
	}

	// A template deleted between scheduling and sending would make the worker
	// fail on every recipient, so fail the campaign once instead.
	if campaign.TemplateID != uuid.Nil {
		var template models.Template
		if err := a.DB.WithContext(ctx).
			Where("id = ? AND organization_id = ?", campaign.TemplateID, campaign.OrganizationID).
			First(&template).Error; err != nil {
			a.Log.Error("Scheduled campaign template is missing, failing campaign",
				"campaign_id", campaign.ID, "template_id", campaign.TemplateID)
			return a.DB.WithContext(ctx).Model(campaign).
				Update("status", models.CampaignStatusFailed).Error
		}
	}

	// Check for a queue before claiming. Claiming first moved the campaign to
	// "processing" and then returned, and no tick ever looks at a processing
	// campaign again, so it sat there for ever (COR-17). Returning here
	// leaves it scheduled, and the next tick tries again.
	if a.Queue == nil {
		return fmt.Errorf("handlers: no job queue configured, cannot start campaign %s", campaign.ID)
	}

	// Claim the campaign before enqueuing. The status change is what stops a
	// later tick, or a manual Start, from starting it a second time.
	result := a.DB.WithContext(ctx).Model(&models.BulkMessageCampaign{}).
		Where("id = ? AND status = ?", campaign.ID, models.CampaignStatusScheduled).
		Updates(map[string]any{
			"status":     models.CampaignStatusProcessing,
			"started_at": time.Now(),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		// Someone started it in the meantime.
		return nil
	}

	jobs := make([]*queue.RecipientJob, len(recipients))
	for i, recipient := range recipients {
		jobs[i] = &queue.RecipientJob{
			CampaignID:     campaign.ID,
			RecipientID:    recipient.ID,
			OrganizationID: campaign.OrganizationID,
			PhoneNumber:    recipient.PhoneNumber,
			RecipientName:  recipient.RecipientName,
			TemplateParams: recipient.TemplateParams,
			HeaderParams:   recipient.HeaderParams,
		}
	}

	if err := a.Queue.EnqueueRecipients(ctx, jobs); err != nil {
		// Put it back so the next tick can retry rather than stranding it
		// in "processing" with nothing queued. The rollback is conditional:
		// a partial enqueue may already have let a worker finish the
		// campaign, or someone may have paused or cancelled it, and neither
		// may be overwritten back to "scheduled". Jobs that did get queued
		// find the campaign no longer processing and are acknowledged
		// without sending, so the retry does not send twice.
		if rb := a.DB.WithContext(ctx).Model(&models.BulkMessageCampaign{}).
			Where("id = ? AND status = ?", campaign.ID, models.CampaignStatusProcessing).
			Updates(map[string]any{
				"status":     models.CampaignStatusScheduled,
				"started_at": nil,
			}); rb.Error != nil {
			a.Log.Error("Failed to return campaign to scheduled after enqueue failure",
				"campaign_id", campaign.ID, "error", rb.Error)
		}
		return err
	}

	a.Log.Info("Scheduled campaign started",
		"campaign_id", campaign.ID, "recipients", len(jobs))
	return nil
}

// AbandonedSendAfter is how long a campaign recipient may stay "sending"
// before the scheduler fails it. The stream gives up on an entry after
// queue.MaxDeliveries reclaims, each queue.ClaimMinIdleTime apart (about 50
// minutes), and nothing looks at its recipient again after that. An hour is
// past that point, so the sweep never races a job that could still settle it.
const AbandonedSendAfter = time.Hour

// failAbandonedSends fails campaign recipients left in "sending" after their
// stream entry was given up, and completes the campaigns that were only
// waiting on them. Without it such a recipient stays "sending" for ever and
// its campaign never completes.
//
// Like the worker's own recovery, the recipient is failed with
// worker.InterruptedSendReason and never resent: whether Meta accepted it is
// unknown, and the operator can retry it.
func (a *App) failAbandonedSends(ctx context.Context) error {
	cutoff := time.Now().Add(-AbandonedSendAfter)
	var stuck []models.BulkMessageRecipient
	if err := a.DB.WithContext(ctx).
		Where("status = ?", models.MessageStatusSending).
		Where("(claimed_at IS NOT NULL AND claimed_at < ?) OR (claimed_at IS NULL AND updated_at < ?)", cutoff, cutoff).
		Limit(500).Find(&stuck).Error; err != nil {
		return err
	}

	touched := map[uuid.UUID]struct{}{}
	for i := range stuck {
		rec := stuck[i]
		failed := false
		err := a.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			res := tx.Model(&models.BulkMessageRecipient{}).
				Where("id = ? AND status = ?", rec.ID, models.MessageStatusSending).
				Updates(map[string]any{
					"status":        models.MessageStatusFailed,
					"error_message": worker.InterruptedSendReason,
				})
			if res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
			failed = true
			if rec.MessageID != nil {
				if err := tx.Model(&models.Message{}).
					Where("id = ? AND status = ?", *rec.MessageID, models.MessageStatusPending).
					Updates(map[string]any{
						"status":        models.MessageStatusFailed,
						"error_message": worker.InterruptedSendReason,
					}).Error; err != nil {
					return err
				}
			}
			return tx.Model(&models.BulkMessageCampaign{}).Where("id = ?", rec.CampaignID).
				Update("failed_count", gorm.Expr("failed_count + 1")).Error
		})
		if err != nil {
			a.Log.Error("Failed to fail an abandoned campaign send",
				"error", err, "recipient_id", rec.ID, "campaign_id", rec.CampaignID)
			continue
		}
		if failed {
			a.Log.Warn("Failed an abandoned campaign send without resending",
				"recipient_id", rec.ID, "campaign_id", rec.CampaignID)
			touched[rec.CampaignID] = struct{}{}
		}
	}

	for campaignID := range touched {
		a.completeCampaignIfSettled(ctx, campaignID)
	}
	return nil
}

// completeCampaignIfSettled marks a processing campaign completed once none of
// its recipients is still pending or sending, then announces its counts.
func (a *App) completeCampaignIfSettled(ctx context.Context, campaignID uuid.UUID) {
	res := a.DB.WithContext(ctx).Model(&models.BulkMessageCampaign{}).
		Where("id = ? AND status = ?", campaignID, models.CampaignStatusProcessing).
		Where("NOT EXISTS (SELECT 1 FROM bulk_message_recipients r WHERE r.campaign_id = ? AND r.status IN ? AND r.deleted_at IS NULL)",
			campaignID, []models.MessageStatus{models.MessageStatusPending, models.MessageStatusSending}).
		Updates(map[string]any{
			"status":       models.CampaignStatusCompleted,
			"completed_at": time.Now(),
		})
	if res.Error != nil {
		a.Log.Error("Failed to complete campaign after settling abandoned sends",
			"error", res.Error, "campaign_id", campaignID)
		return
	}
	if res.RowsAffected > 0 {
		a.Log.Info("Campaign completed after settling abandoned sends", "campaign_id", campaignID)
	}
	a.announceCampaignStats(ctx, campaignID)
}
