package handlers_test

import (
	"context"
	"testing"
	"time"

	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/scheduler"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zerodha/logf"
)

// runScheduledCampaignsWithQueueAsIs runs the job once without installing a
// queue, so a test can run it with none, or with a failing one.
func runScheduledCampaignsWithQueueAsIs(t *testing.T, app *handlers.App) {
	t.Helper()
	s := scheduler.New(app.Redis, logf.New(logf.Opts{Level: logf.ErrorLevel}))
	app.RegisterJobs(s)
	for _, j := range s.Jobs() {
		if j.Name == "scheduled_campaigns" {
			app.Redis.Del(context.Background(), "wacrm:lock:job:scheduled_campaigns")
			require.True(t, s.RunOnce(context.Background(), j))
			return
		}
	}
	t.Fatal("scheduled_campaigns must be registered")
}

// With no queue, the campaign used to be moved to "processing" and then
// abandoned, where no later tick would look at it again (COR-17).
func TestScheduledCampaigns_NoQueueLeavesCampaignScheduled(t *testing.T) {
	app := newTestApp(t)
	app.Queue = nil
	org := testutil.CreateTestOrganization(t, app.DB)
	account := testutil.CreateTestWhatsAppAccount(t, app.DB, org.ID)
	campaign := scheduledCampaign(t, app, org.ID, account.Name, time.Now().Add(-time.Minute))

	runScheduledCampaignsWithQueueAsIs(t, app)

	assert.Equal(t, models.CampaignStatusScheduled, campaignStatus(t, app, campaign.ID),
		"a campaign that could not be queued stays scheduled for the next tick")
}

// A queue that fails mid-enqueue puts the campaign back to scheduled.
func TestScheduledCampaigns_EnqueueFailureLeavesCampaignScheduled(t *testing.T) {
	mockQueue := testutil.NewMockQueue()
	mockQueue.Error = assert.AnError
	app := newTestApp(t, withQueue(mockQueue))
	org := testutil.CreateTestOrganization(t, app.DB)
	account := testutil.CreateTestWhatsAppAccount(t, app.DB, org.ID)
	campaign := scheduledCampaign(t, app, org.ID, account.Name, time.Now().Add(-time.Minute))

	runScheduledCampaignsWithQueueAsIs(t, app)

	assert.Equal(t, models.CampaignStatusScheduled, campaignStatus(t, app, campaign.ID))
}
