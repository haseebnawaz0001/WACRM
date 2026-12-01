package handlers

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A breach is marked and announced in one transaction, and only by the pass
// that marked it (review DUP-04). The old code bulk-updated the rows it had
// read and then announced all of them; when two passes read overlapping but
// different sets, each announced transfers the other had marked. That
// interleaving is hard to force in a test, so this pins the guarantee itself:
// however many passes run at once, one breach is one event.
func TestMarkSLABreached_AnnouncesEachBreachOnceUnderConcurrentPasses(t *testing.T) {
	app := newSLATestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID,
		testutil.WithPhoneNumber("15558800"+uuid.New().String()[:3]))

	now := time.Now()
	deadline := now.Add(-time.Minute)
	transfer := &models.AgentTransfer{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  org.ID,
		ContactID:       contact.ID,
		WhatsAppAccount: "acc",
		PhoneNumber:     contact.PhoneNumber,
		Status:          models.TransferStatusActive,
		TransferredAt:   now.Add(-10 * time.Minute),
		SLA:             models.SLATracking{ResponseDeadline: &deadline},
	}
	require.NoError(t, app.DB.Create(transfer).Error)

	p := NewSLAProcessor(app)
	scope := settingsScope{settings: models.ChatbotSettings{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID,
	}}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.markSLABreached(scope, now)
		}()
	}
	wg.Wait()

	var got models.AgentTransfer
	require.NoError(t, app.DB.First(&got, "id = ?", transfer.ID).Error)
	assert.True(t, got.SLA.Breached)

	var events int64
	require.NoError(t, app.DB.Table("crm_event_outbox").
		Where("organization_id = ? AND type = ? AND contact_id = ?",
			org.ID, "conversation.sla_breached", contact.ID).
		Count(&events).Error)
	assert.Equal(t, int64(1), events, "four passes at once must announce the breach once")
}
