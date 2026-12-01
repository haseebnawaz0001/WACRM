package chatbot_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/chatbot"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// DUP-11: ending a session clears it, clears the contact's tracking and
// announces it, once — a second End is a no-op.
func TestSessionsEnd_OneEndOneEvent(t *testing.T) {
	db := testutil.SetupTestDB(t)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)
	now := time.Now()
	require.NoError(t, db.Model(contact).Updates(map[string]any{
		"chatbot_last_message_at": now, "chatbot_reminder_sent": true,
	}).Error)
	flow := models.ChatbotFlow{BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID,
		WhatsAppAccount: "acct", Name: "f", IsEnabled: true}
	require.NoError(t, db.Create(&flow).Error)
	flowID := flow.ID
	session := models.ChatbotSession{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, ContactID: contact.ID,
		WhatsAppAccount: "acct", PhoneNumber: contact.PhoneNumber, Status: models.SessionStatusActive,
		CurrentFlowID: &flowID, CurrentStep: "ask", StepRetries: 2, SessionData: models.JSONB{},
		StartedAt: now, LastActivityAt: now,
	}
	require.NoError(t, db.Create(&session).Error)

	svc := chatbot.NewSessions(db)
	ended, err := svc.End(context.Background(), session.ID, models.SessionStatusTimeout, chatbot.ReasonTimeout)
	require.NoError(t, err)
	assert.True(t, ended)
	ended, err = svc.End(context.Background(), session.ID, models.SessionStatusCancelled, chatbot.ReasonTransferred)
	require.NoError(t, err)
	assert.False(t, ended, "a session already over is not ended again")

	var got models.ChatbotSession
	require.NoError(t, db.First(&got, "id = ?", session.ID).Error)
	assert.Equal(t, models.SessionStatusTimeout, got.Status)
	assert.Empty(t, got.CurrentStep)
	assert.Zero(t, got.StepRetries)
	assert.NotNil(t, got.CompletedAt)

	var c models.Contact
	require.NoError(t, db.First(&c, "id = ?", contact.ID).Error)
	assert.Nil(t, c.ChatbotLastMessageAt)
	assert.False(t, c.ChatbotReminderSent)

	var rows []models.CRMEventOutbox
	require.NoError(t, db.Where("organization_id = ? AND type = ?", org.ID, chatbot.EventSessionEnded).Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "timeout", rows[0].Data["reason"])
	assert.Equal(t, "timeout", rows[0].Data["status"])
	assert.Equal(t, flowID.String(), rows[0].Data["flow_id"])
}
