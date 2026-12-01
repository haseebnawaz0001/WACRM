package handlers_test

import (
	"sync"
	"testing"

	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// campaignFixture is an org with an admin, an account, a template and a
// campaign in the given state with two pending recipients.
func campaignFixture(t *testing.T, status models.CampaignStatus) (*handlers.App, *testutil.MockQueue, *models.Organization, *models.User, *models.BulkMessageCampaign) {
	t.Helper()
	mockQueue := testutil.NewMockQueue()
	app := newTestApp(t, withQueue(mockQueue))
	org := testutil.CreateTestOrganization(t, app.DB)
	user := testutil.CreateTestUser(t, app.DB, org.ID,
		testutil.WithEmail(testutil.UniqueEmail("campaign-idem")), testutil.WithPassword("password"),
		testutil.WithRoleID(&testutil.CreateAdminRole(t, app.DB, org.ID).ID))
	account := testutil.CreateTestWhatsAppAccountWith(t, app.DB, org.ID,
		testutil.WithAccountName("idem-"+org.ID.String()[:8]))
	template := testutil.CreateTestTemplate(t, app.DB, org.ID, account.Name)
	campaign := createTestCampaign(t, app, org.ID, template.ID, user.ID, account.Name, status)
	return app, mockQueue, org, user, campaign
}

// callConcurrently runs the handler n times at once and returns the status
// codes.
func callConcurrently(t *testing.T, n int, org *models.Organization, user *models.User,
	campaign *models.BulkMessageCampaign, handler func(*fastglue.Request) error) []int {
	t.Helper()
	codes := make([]int, n)
	reqs := make([]*fastglue.Request, n)
	for i := range reqs {
		reqs[i] = testutil.NewJSONRequest(t, nil)
		testutil.SetAuthContext(reqs[i], org.ID, user.ID)
		testutil.SetPathParam(reqs[i], "id", campaign.ID.String())
	}
	var wg sync.WaitGroup
	for i := range reqs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = handler(reqs[i])
			codes[i] = testutil.GetResponseStatusCode(reqs[i])
		}(i)
	}
	wg.Wait()
	return codes
}

func countCode(codes []int, code int) int {
	n := 0
	for _, c := range codes {
		if c == code {
			n++
		}
	}
	return n
}

// A double click on Start (or a click racing the scheduler) used to enqueue
// every recipient twice.
func TestApp_StartCampaign_DoubleStartEnqueuesOnce(t *testing.T) {
	app, mockQueue, org, user, campaign := campaignFixture(t, models.CampaignStatusDraft)
	createTestRecipient(t, app, campaign.ID, "+1234567890", models.MessageStatusPending)
	createTestRecipient(t, app, campaign.ID, "+0987654321", models.MessageStatusPending)

	codes := callConcurrently(t, 4, org, user, campaign, app.StartCampaign)

	assert.Equal(t, 1, countCode(codes, fasthttp.StatusOK), "exactly one start wins: %v", codes)
	assert.Len(t, mockQueue.Jobs, 2, "each recipient is enqueued once")
}

// Sequentially too: a second Start on a running campaign is refused and
// enqueues nothing.
func TestApp_StartCampaign_SecondStartIsRefused(t *testing.T) {
	app, mockQueue, org, user, campaign := campaignFixture(t, models.CampaignStatusDraft)
	createTestRecipient(t, app, campaign.ID, "+1234567890", models.MessageStatusPending)

	codes := callConcurrently(t, 1, org, user, campaign, app.StartCampaign)
	require.Equal(t, fasthttp.StatusOK, codes[0])
	codes = callConcurrently(t, 1, org, user, campaign, app.StartCampaign)
	assert.NotEqual(t, fasthttp.StatusOK, codes[0])
	assert.Len(t, mockQueue.Jobs, 1)
}

// A failed enqueue puts the campaign back where it was, so a resumed campaign
// is not turned into a draft.
func TestApp_StartCampaign_EnqueueFailureRestoresPreviousStatus(t *testing.T) {
	app, mockQueue, org, user, campaign := campaignFixture(t, models.CampaignStatusPaused)
	createTestRecipient(t, app, campaign.ID, "+1234567890", models.MessageStatusPending)
	mockQueue.Error = assert.AnError

	codes := callConcurrently(t, 1, org, user, campaign, app.StartCampaign)
	assert.Equal(t, fasthttp.StatusInternalServerError, codes[0])

	var updated models.BulkMessageCampaign
	require.NoError(t, app.DB.First(&updated, "id = ?", campaign.ID).Error)
	assert.Equal(t, models.CampaignStatusPaused, updated.Status)
}

// Two retries at once: one resets and enqueues, the other is refused.
func TestApp_RetryFailed_ConcurrentRetriesEnqueueOnce(t *testing.T) {
	app, mockQueue, org, user, campaign := campaignFixture(t, models.CampaignStatusCompleted)
	createTestRecipient(t, app, campaign.ID, "+1234567890", models.MessageStatusFailed)
	createTestRecipient(t, app, campaign.ID, "+0987654321", models.MessageStatusSent)

	codes := callConcurrently(t, 4, org, user, campaign, app.RetryFailed)

	assert.Equal(t, 1, countCode(codes, fasthttp.StatusOK), "exactly one retry wins: %v", codes)
	assert.Len(t, mockQueue.Jobs, 1, "the failed recipient is enqueued once")
	assert.Equal(t, "+1234567890", mockQueue.Jobs[0].PhoneNumber)
}

// A retry whose enqueue fails is undone: the campaign and its recipients go
// back to how they were, so the retry can be tried again.
func TestApp_RetryFailed_EnqueueFailureIsUndone(t *testing.T) {
	app, mockQueue, org, user, campaign := campaignFixture(t, models.CampaignStatusCompleted)
	rec := createTestRecipient(t, app, campaign.ID, "+1234567890", models.MessageStatusFailed)
	mockQueue.Error = assert.AnError

	codes := callConcurrently(t, 1, org, user, campaign, app.RetryFailed)
	assert.Equal(t, fasthttp.StatusInternalServerError, codes[0])

	var updated models.BulkMessageCampaign
	require.NoError(t, app.DB.First(&updated, "id = ?", campaign.ID).Error)
	assert.Equal(t, models.CampaignStatusCompleted, updated.Status)
	var r models.BulkMessageRecipient
	require.NoError(t, app.DB.First(&r, "id = ?", rec.ID).Error)
	assert.Equal(t, models.MessageStatusFailed, r.Status)
}
