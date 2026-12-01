package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/queue"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runCampaignJob sends one recipient through the worker against a stub Meta
// endpoint and returns the resulting message row.
func runCampaignJob(t *testing.T, failSend bool) (*Worker, *models.Message, *models.Contact, *models.Organization) {
	t.Helper()

	w := testWorker(t)
	org, account, _, campaign, recipient := createTestCampaignData(t, w)

	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		if failSend {
			rw.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"error": map[string]any{"message": "invalid recipient"},
			})
			return
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"messages": []map[string]any{{"id": "wamid.campaign123"}},
		})
	}))
	t.Cleanup(server.Close)

	require.NoError(t, w.DB.Model(account).Update("api_version", "v21.0").Error)
	w.WhatsApp = whatsapp.NewWithBaseURL(w.Log, server.URL)

	require.NoError(t, w.HandleRecipientJob(context.Background(), &queue.RecipientJob{
		CampaignID:     campaign.ID,
		RecipientID:    recipient.ID,
		OrganizationID: org.ID,
		PhoneNumber:    recipient.PhoneNumber,
		RecipientName:  recipient.RecipientName,
		TemplateParams: recipient.TemplateParams,
	}))

	var msg models.Message
	require.NoError(t, w.DB.Where("organization_id = ?", org.ID).First(&msg).Error)

	var contact models.Contact
	require.NoError(t, w.DB.Where("id = ?", msg.ContactID).First(&contact).Error)

	return w, &msg, &contact, org
}

// A campaign send must be attributable. Without sender_type it is
// indistinguishable from an agent reply, and would inflate first-response and
// agent analytics for every bulk send.
func TestCampaignSend_IsTaggedAsCampaign(t *testing.T) {
	_, msg, _, _ := runCampaignJob(t, false)

	assert.Equal(t, models.SenderCampaign, msg.SenderType)
	assert.False(t, msg.SenderType.CountsAsAgentReply(),
		"a campaign send must never count as an agent reply")
	assert.Equal(t, models.MessageStatusSent, msg.Status)
	assert.Equal(t, "wamid.campaign123", msg.WhatsAppMessageID)
}

// The worker wrote Message rows directly and never touched the contact, so a
// campaign left no trace in the inbox.
func TestCampaignSend_UpdatesContactLastMessage(t *testing.T) {
	_, msg, contact, _ := runCampaignJob(t, false)

	require.NotNil(t, contact.LastMessageAt, "a campaign send updates the contact's last message time")
	assert.NotEmpty(t, contact.LastMessagePreview, "the inbox needs a preview line")
	assert.Equal(t, msg.ContactID, contact.ID)
}

// The worker has no *App and cannot reach the WebSocket hub, but it can write
// an outbox row, which the relay fans out. A campaign send announces itself
// as message.sent, like every other send (COR-23); it used to emit
// message.outgoing, the echo event, so message.sent subscribers never saw it.
func TestCampaignSend_WritesOutgoingEventToOutbox(t *testing.T) {
	w, msg, contact, org := runCampaignJob(t, false)

	var events []models.CRMEventOutbox
	require.NoError(t, w.DB.Where("organization_id = ? AND type = ?",
		org.ID, string(models.WebhookEventMessageSent)).Find(&events).Error)

	require.Len(t, events, 1, "a successful campaign send records one outgoing event")
	event := events[0]
	require.NotNil(t, event.ContactID)
	assert.Equal(t, contact.ID, *event.ContactID)
	assert.Equal(t, msg.ID.String(), event.Data["message_id"])
	assert.Equal(t, contact.PhoneNumber, event.Data["contact_phone"])
	assert.Equal(t, string(models.SenderCampaign), event.Data["sender_type"])
	assert.Nil(t, event.PublishedAt, "the worker records; the relay publishes")

	var outgoing int64
	require.NoError(t, w.DB.Model(&models.CRMEventOutbox{}).Where("organization_id = ? AND type = ?",
		org.ID, string(models.WebhookEventMessageOutgoing)).Count(&outgoing).Error)
	assert.Zero(t, outgoing, "message.outgoing is the echo event, not a campaign send")
}

// A template with a dynamic URL button needs the button's value; the worker
// used to drop it, so the template worked from the API and failed from a
// campaign (COR-23). The recipient's button values now reach Meta, and the
// contact is addressed by BSUID too.
func TestCampaignSend_IncludesURLButtonParams(t *testing.T) {
	w := testWorker(t)
	org, account, template, campaign, recipient := createTestCampaignData(t, w)

	require.NoError(t, w.DB.Model(template).Update("buttons", models.JSONBArray{
		map[string]any{"type": "URL", "text": "Track", "url": "https://example.com/track/{{1}}"},
	}).Error)
	require.NoError(t, w.DB.Model(recipient).Update("button_params", models.JSONB{"0": "ORD-123"}).Error)

	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"messages": []map[string]any{{"id": "wamid.button"}},
		})
	}))
	defer server.Close()
	require.NoError(t, w.DB.Model(account).Update("api_version", "v21.0").Error)
	w.WhatsApp = whatsapp.NewWithBaseURL(w.Log, server.URL)

	require.NoError(t, w.HandleRecipientJob(context.Background(), &queue.RecipientJob{
		CampaignID:     campaign.ID,
		RecipientID:    recipient.ID,
		OrganizationID: org.ID,
		PhoneNumber:    recipient.PhoneNumber,
		RecipientName:  recipient.RecipientName,
		TemplateParams: recipient.TemplateParams,
	}))

	require.NotNil(t, captured, "the send reached Meta")
	components := captured["template"].(map[string]any)["components"].([]any)
	var button map[string]any
	for _, c := range components {
		if m := c.(map[string]any); m["type"] == "button" {
			button = m
		}
	}
	require.NotNil(t, button, "the URL button component is sent")
	assert.Equal(t, "url", button["sub_type"])
	assert.Equal(t, "0", button["index"])
	assert.Equal(t, "ORD-123", button["parameters"].([]any)[0].(map[string]any)["text"])

	var rec models.BulkMessageRecipient
	require.NoError(t, w.DB.First(&rec, recipient.ID).Error)
	assert.Equal(t, models.MessageStatusSent, rec.Status)
	require.NotNil(t, rec.ContactID, "the recipient is linked to its contact")
}

// A recipient whose template needs a button value it does not have is failed
// with the reason, not sent for Meta to reject.
func TestCampaignSend_MissingURLButtonValueIsRefused(t *testing.T) {
	w := testWorker(t)
	org, _, template, campaign, recipient := createTestCampaignData(t, w)
	require.NoError(t, w.DB.Model(template).Update("buttons", models.JSONBArray{
		map[string]any{"type": "URL", "text": "Track", "url": "https://example.com/track/{{1}}"},
	}).Error)

	require.NoError(t, w.HandleRecipientJob(context.Background(), &queue.RecipientJob{
		CampaignID:     campaign.ID,
		RecipientID:    recipient.ID,
		OrganizationID: org.ID,
		PhoneNumber:    recipient.PhoneNumber,
		RecipientName:  recipient.RecipientName,
		TemplateParams: recipient.TemplateParams,
	}))

	var rec models.BulkMessageRecipient
	require.NoError(t, w.DB.First(&rec, recipient.ID).Error)
	assert.Equal(t, models.MessageStatusFailed, rec.Status)
	assert.Contains(t, rec.ErrorMessage, "button 0 parameter")
}

// A failed send must not claim delivery: no contact update, no outgoing event.
func TestCampaignSend_FailureRecordsNoOutgoingEvent(t *testing.T) {
	w, msg, contact, org := runCampaignJob(t, true)

	assert.Equal(t, models.MessageStatusFailed, msg.Status)
	assert.NotEmpty(t, msg.ErrorMessage)
	assert.Equal(t, models.SenderCampaign, msg.SenderType,
		"a failed send is still attributed to the campaign")

	var count int64
	require.NoError(t, w.DB.Model(&models.CRMEventOutbox{}).
		Where("organization_id = ? AND type = ?",
			org.ID, string(models.WebhookEventMessageSent)).Count(&count).Error)
	assert.Zero(t, count, "a failed send must not announce an outgoing message")

	assert.Nil(t, contact.LastMessageAt, "a failed send must not update the contact")
}

// The row has to exist before Meta is called, or a delivery status webhook
// that arrives first has no message to attach to and is dropped.
func TestCampaignSend_MessageRowExistsBeforeMetaIsCalled(t *testing.T) {
	w := testWorker(t)
	org, account, _, campaign, recipient := createTestCampaignData(t, w)

	var existedDuringSend bool
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		// Inspect the database from inside the outbound call: at this point
		// the message row must already be persisted.
		var count int64
		_ = w.DB.Model(&models.Message{}).
			Where("organization_id = ? AND direction = ?", org.ID, models.DirectionOutgoing).
			Count(&count).Error
		existedDuringSend = count > 0

		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"messages": []map[string]any{{"id": "wamid.ordering"}},
		})
	}))
	defer server.Close()

	require.NoError(t, w.DB.Model(account).Update("api_version", "v21.0").Error)
	w.WhatsApp = whatsapp.NewWithBaseURL(w.Log, server.URL)

	require.NoError(t, w.HandleRecipientJob(context.Background(), &queue.RecipientJob{
		CampaignID:     campaign.ID,
		RecipientID:    recipient.ID,
		OrganizationID: org.ID,
		PhoneNumber:    recipient.PhoneNumber,
		RecipientName:  recipient.RecipientName,
		TemplateParams: recipient.TemplateParams,
	}))

	assert.True(t, existedDuringSend,
		"the message row must be persisted before the Meta call, not after it returns")
}
