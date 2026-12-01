package handlers_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/websocket"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Campaign progress reaches open campaign pages through the outbox relay, as
// the same campaign_stats_update message the page already reads, and not as a
// generic crm_event that makes every tab refresh its badges (DUP-13).
func TestCampaignProgress_ReachesTheCampaignPageThroughTheRelay(t *testing.T) {
	hub := websocket.NewHub(testutil.NopLogger())
	go hub.Run()
	app := newTestApp(t)
	app.WSHub = hub

	org := testutil.CreateTestOrganization(t, app.DB)
	user := testutil.CreateTestUser(t, app.DB, org.ID)
	client := websocket.NewClient(hub, nil, user.ID, org.ID)
	hub.Register(client)
	require.Eventually(t, func() bool { return hub.GetClientCount() >= 1 }, 2*time.Second, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, app.StartCRMEventSubscriber(ctx))

	account := testutil.CreateTestWhatsAppAccount(t, app.DB, org.ID)
	template := testutil.CreateTestTemplate(t, app.DB, org.ID, account.Name)
	campaign := &models.BulkMessageCampaign{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  org.ID,
		Name:            "Progress",
		WhatsAppAccount: account.Name,
		TemplateID:      template.ID,
		Status:          models.CampaignStatusProcessing,
		CreatedBy:       user.ID,
		SentCount:       7,
		FailedCount:     2,
	}
	require.NoError(t, app.DB.Create(campaign).Error)

	require.NoError(t, crmevents.PublishCampaignProgress(app.DB, campaign.ID))
	var row models.CRMEventOutbox
	require.NoError(t, app.DB.Where("type = ? AND subject_id = ?", "campaign.progress", campaign.ID).First(&row).Error)
	sink := &crmevents.WSFanoutSink{Redis: app.Redis}
	require.NoError(t, sink.Handle(ctx, crmevents.EventFromOutbox(row)))

	var msg websocket.WSMessage
	select {
	case data := <-client.SendChan():
		require.NoError(t, json.Unmarshal(data, &msg))
	case <-time.After(3 * time.Second):
		t.Fatal("no campaign update arrived")
	}
	require.Equal(t, websocket.TypeCampaignStatsUpdate, msg.Type, "the first message is the typed one, with no crm_event before it")
	payload, _ := msg.Payload.(map[string]any)
	assert.Equal(t, campaign.ID.String(), payload["campaign_id"])
	assert.Equal(t, float64(7), payload["sent_count"])
	assert.Equal(t, float64(2), payload["failed_count"])
	assert.Equal(t, string(models.CampaignStatusProcessing), payload["status"])

	select {
	case data := <-client.SendChan():
		t.Fatalf("a realtime-only event also went out as %s", data)
	case <-time.After(300 * time.Millisecond):
	}
}
