package handlers_test

import (
	"context"
	"testing"
	"time"

	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/queue"
	"github.com/shridarpatil/whatomate/internal/worker"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A failed enqueue used to put the campaign back to "scheduled" whatever its
// state had become. If a partial enqueue let a worker finish it meanwhile, the
// rollback reopened a completed campaign (batch N, item 6).
func TestScheduledCampaigns_EnqueueFailureDoesNotReopenAFinishedCampaign(t *testing.T) {
	mockQueue := testutil.NewMockQueue()
	app := newTestApp(t, withQueue(mockQueue))
	org := testutil.CreateTestOrganization(t, app.DB)
	account := testutil.CreateTestWhatsAppAccount(t, app.DB, org.ID)
	campaign := scheduledCampaign(t, app, org.ID, account.Name, time.Now().Add(-time.Minute))

	mockQueue.EnqueuesFunc = func(_ context.Context, _ []*queue.RecipientJob) error {
		// A worker completes the campaign before the enqueue reports failure.
		if err := app.DB.Model(&models.BulkMessageCampaign{}).
			Where("id = ?", campaign.ID).
			Update("status", models.CampaignStatusCompleted).Error; err != nil {
			return err
		}
		return assert.AnError
	}

	runScheduledCampaignsWithQueueAsIs(t, app)

	assert.Equal(t, models.CampaignStatusCompleted, campaignStatus(t, app, campaign.ID),
		"the rollback must only undo its own claim")
}

// A recipient left "sending" after its stream entry was given up stayed there
// for ever, and its campaign never completed (batch N, item 7).
func TestScheduledCampaigns_FailsAbandonedSendsAndCompletesTheCampaign(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	account := testutil.CreateTestWhatsAppAccount(t, app.DB, org.ID)
	campaign := scheduledCampaign(t, app, org.ID, account.Name, time.Now().Add(-time.Minute))
	require.NoError(t, app.DB.Model(campaign).Update("status", models.CampaignStatusProcessing).Error)

	var rec models.BulkMessageRecipient
	require.NoError(t, app.DB.Where("campaign_id = ?", campaign.ID).First(&rec).Error)
	require.NoError(t, app.DB.Model(&rec).Updates(map[string]any{
		"status": models.MessageStatusSending, "claimed_at": time.Now().Add(-2 * time.Hour),
	}).Error)

	runScheduledCampaignsJob(t, app)

	require.NoError(t, app.DB.First(&rec, "id = ?", rec.ID).Error)
	assert.Equal(t, models.MessageStatusFailed, rec.Status)
	assert.Equal(t, worker.InterruptedSendReason, rec.ErrorMessage)

	var c models.BulkMessageCampaign
	require.NoError(t, app.DB.First(&c, "id = ?", campaign.ID).Error)
	assert.Equal(t, models.CampaignStatusCompleted, c.Status)
	assert.Equal(t, 1, c.FailedCount)
}

// A send claimed recently may still be in flight and is left alone.
func TestScheduledCampaigns_LeavesRecentSendsAlone(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	account := testutil.CreateTestWhatsAppAccount(t, app.DB, org.ID)
	campaign := scheduledCampaign(t, app, org.ID, account.Name, time.Now().Add(-time.Minute))
	require.NoError(t, app.DB.Model(campaign).Update("status", models.CampaignStatusProcessing).Error)
	require.NoError(t, app.DB.Model(&models.BulkMessageRecipient{}).Where("campaign_id = ?", campaign.ID).
		Updates(map[string]any{"status": models.MessageStatusSending, "claimed_at": time.Now().Add(-10 * time.Minute)}).Error)

	runScheduledCampaignsJob(t, app)

	assert.Equal(t, models.CampaignStatusProcessing, campaignStatus(t, app, campaign.ID))
	var count int64
	app.DB.Model(&models.BulkMessageRecipient{}).
		Where("campaign_id = ? AND status = ?", campaign.ID, models.MessageStatusSending).Count(&count)
	assert.Equal(t, int64(1), count)
}
