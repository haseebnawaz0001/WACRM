package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/queue"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubMetaCounting points the worker at a fake Meta endpoint and returns the number of
// template sends it has received.
func stubMetaCounting(t *testing.T, w *Worker, account *models.WhatsAppAccount) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"messages": []map[string]any{{"id": "wamid.claim" + string(rune('0'+n))}},
		})
	}))
	t.Cleanup(server.Close)
	require.NoError(t, w.DB.Model(account).Update("api_version", "v21.0").Error)
	w.WhatsApp = whatsapp.NewWithBaseURL(w.Log, server.URL)
	return &calls
}

func jobFor(org *models.Organization, campaign *models.BulkMessageCampaign, recipient *models.BulkMessageRecipient) *queue.RecipientJob {
	return &queue.RecipientJob{
		CampaignID:     campaign.ID,
		RecipientID:    recipient.ID,
		OrganizationID: org.ID,
		PhoneNumber:    recipient.PhoneNumber,
		RecipientName:  recipient.RecipientName,
		TemplateParams: recipient.TemplateParams,
	}
}

func reloadRecipient(t *testing.T, w *Worker, id uuid.UUID) models.BulkMessageRecipient {
	t.Helper()
	var r models.BulkMessageRecipient
	require.NoError(t, w.DB.First(&r, "id = ?", id).Error)
	return r
}

func reloadCampaign(t *testing.T, w *Worker, id uuid.UUID) models.BulkMessageCampaign {
	t.Helper()
	var c models.BulkMessageCampaign
	require.NoError(t, w.DB.First(&c, "id = ?", id).Error)
	return c
}

// A double start, or a resume before the backlog drained, puts two jobs for
// one recipient on the stream. Only the first sends.
func TestClaim_DuplicateJobSendsOnce(t *testing.T) {
	w := testWorker(t)
	org, account, _, campaign, recipient := createTestCampaignData(t, w)
	calls := stubMetaCounting(t, w, account)
	job := jobFor(org, campaign, recipient)

	require.NoError(t, w.HandleRecipientJob(context.Background(), job))
	require.NoError(t, w.HandleRecipientJob(context.Background(), job))

	assert.Equal(t, int32(1), calls.Load(), "the recipient is sent the template once")
	r := reloadRecipient(t, w, recipient.ID)
	assert.Equal(t, models.MessageStatusSent, r.Status)
	assert.NotEmpty(t, r.WhatsAppMessageID)
	assert.Equal(t, 1, reloadCampaign(t, w, campaign.ID).SentCount, "sent once, counted once")
}

// Two workers handling the same recipient at the same moment: the claim lets
// exactly one through.
func TestClaim_ConcurrentDuplicateJobsSendOnce(t *testing.T) {
	w := testWorker(t)
	org, account, _, campaign, recipient := createTestCampaignData(t, w)
	calls := stubMetaCounting(t, w, account)
	job := jobFor(org, campaign, recipient)

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j := *job
			_ = w.HandleRecipientJob(context.Background(), &j)
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(1), calls.Load())
	assert.Equal(t, 1, reloadCampaign(t, w, campaign.ID).SentCount)
}

// A worker that crashed after Meta accepted the message, with the ID already
// recorded: the reclaimed job marks it sent and does not call Meta again.
func TestClaim_ReclaimedJobAfterSendDoesNotResend(t *testing.T) {
	w := testWorker(t)
	org, account, _, campaign, recipient := createTestCampaignData(t, w)
	calls := stubMetaCounting(t, w, account)

	claimed := time.Now().Add(-10 * time.Minute)
	require.NoError(t, w.DB.Model(recipient).Updates(map[string]any{
		"status":               models.MessageStatusSending,
		"claimed_at":           claimed,
		"whats_app_message_id": "wamid.already",
	}).Error)

	require.NoError(t, w.HandleRecipientJob(context.Background(), jobFor(org, campaign, recipient)))

	assert.Zero(t, calls.Load(), "a recorded send is never repeated")
	r := reloadRecipient(t, w, recipient.ID)
	assert.Equal(t, models.MessageStatusSent, r.Status)
	assert.Equal(t, "wamid.already", r.WhatsAppMessageID)
	assert.NotNil(t, r.SentAt)
	c := reloadCampaign(t, w, campaign.ID)
	assert.Equal(t, 1, c.SentCount)
	assert.Equal(t, models.CampaignStatusCompleted, c.Status, "the last recipient settled completes the campaign")
}

// A worker that crashed between claiming and recording Meta's answer: whether
// the message went out is unknown, so it is failed with a reason, not resent.
func TestClaim_ReclaimedJobWithUnknownOutcomeFailsWithoutResend(t *testing.T) {
	w := testWorker(t)
	org, account, _, campaign, recipient := createTestCampaignData(t, w)
	calls := stubMetaCounting(t, w, account)

	require.NoError(t, w.DB.Model(recipient).Updates(map[string]any{
		"status":     models.MessageStatusSending,
		"claimed_at": time.Now().Add(-10 * time.Minute),
	}).Error)

	require.NoError(t, w.HandleRecipientJob(context.Background(), jobFor(org, campaign, recipient)))

	assert.Zero(t, calls.Load(), "an interrupted send is not retried automatically")
	r := reloadRecipient(t, w, recipient.ID)
	assert.Equal(t, models.MessageStatusFailed, r.Status)
	assert.Equal(t, InterruptedSendReason, r.ErrorMessage)
	assert.Equal(t, 1, reloadCampaign(t, w, campaign.ID).FailedCount)
}

// A duplicate job that arrives while another worker is mid-send leaves the
// recipient alone: it is neither resent nor failed.
func TestClaim_DuplicateDuringInFlightSendIsSkipped(t *testing.T) {
	w := testWorker(t)
	org, account, _, campaign, recipient := createTestCampaignData(t, w)
	calls := stubMetaCounting(t, w, account)

	require.NoError(t, w.DB.Model(recipient).Updates(map[string]any{
		"status":     models.MessageStatusSending,
		"claimed_at": time.Now(),
	}).Error)

	require.NoError(t, w.HandleRecipientJob(context.Background(), jobFor(org, campaign, recipient)))

	assert.Zero(t, calls.Load())
	assert.Equal(t, models.MessageStatusSending, reloadRecipient(t, w, recipient.ID).Status)
}

// Pause, then resume before the paused jobs drained: the stream holds the old
// job and the resume's new one. The recipient is sent once.
func TestClaim_PauseThenResumeDoesNotDoubleSend(t *testing.T) {
	w := testWorker(t)
	org, account, _, campaign, recipient := createTestCampaignData(t, w)
	calls := stubMetaCounting(t, w, account)
	oldJob := jobFor(org, campaign, recipient)

	// Paused: the queued job reaches the worker and must not send.
	require.NoError(t, w.DB.Model(campaign).Update("status", models.CampaignStatusPaused).Error)
	require.NoError(t, w.HandleRecipientJob(context.Background(), oldJob))
	assert.Zero(t, calls.Load(), "a paused campaign sends nothing")
	assert.Equal(t, models.MessageStatusPending, reloadRecipient(t, w, recipient.ID).Status)

	// Resumed: Start re-enqueues every pending recipient, so the same
	// recipient now has two jobs.
	require.NoError(t, w.DB.Model(campaign).Update("status", models.CampaignStatusProcessing).Error)
	newJob := jobFor(org, campaign, recipient)
	require.NoError(t, w.HandleRecipientJob(context.Background(), newJob))
	require.NoError(t, w.HandleRecipientJob(context.Background(), oldJob))

	assert.Equal(t, int32(1), calls.Load(), "resume sends each recipient once")
	assert.Equal(t, models.MessageStatusSent, reloadRecipient(t, w, recipient.ID).Status)
}

// A failure after the claim is recorded once, however many jobs report it.
func TestClaim_FailedRecipientIsNotRetriedByDuplicateJob(t *testing.T) {
	w := testWorker(t)
	org, _, _, campaign, recipient := createTestCampaignData(t, w)
	campaign.WhatsAppAccount = "missing-account"
	require.NoError(t, w.DB.Save(campaign).Error)
	job := jobFor(org, campaign, recipient)

	require.NoError(t, w.HandleRecipientJob(context.Background(), job))
	require.NoError(t, w.HandleRecipientJob(context.Background(), job))

	assert.Equal(t, models.MessageStatusFailed, reloadRecipient(t, w, recipient.ID).Status)
	assert.Equal(t, 1, reloadCampaign(t, w, campaign.ID).FailedCount, "a failure is counted once")
}
