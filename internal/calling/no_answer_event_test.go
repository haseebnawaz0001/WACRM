package calling

import (
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A transfer nobody accepted is closed and announced in one transaction, so
// the call.transfer_no_answer event cannot be lost after the status commits
// (DUP-04).
func TestHandleTransferNoAnswer_EventCommitsWithTheOutcome(t *testing.T) {
	m := lifecycleManager()
	m.db = testutil.SetupTestDB(t)

	org := testutil.CreateTestOrganization(t, m.db)
	contact := testutil.CreateTestContact(t, m.db, org.ID)
	callLog := models.CallLog{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  org.ID,
		WhatsAppAccount: "acct",
		ContactID:       contact.ID,
		WhatsAppCallID:  "wacid-" + uuid.NewString()[:8],
		CallerPhone:     "+15550001111",
		Direction:       models.CallDirectionIncoming,
		Status:          models.CallStatusTransferring,
	}
	require.NoError(t, m.db.Create(&callLog).Error)
	transfer := models.CallTransfer{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  org.ID,
		CallLogID:       callLog.ID,
		WhatsAppCallID:  callLog.WhatsAppCallID,
		CallerPhone:     callLog.CallerPhone,
		ContactID:       contact.ID,
		WhatsAppAccount: "acct",
		Status:          models.CallTransferStatusWaiting,
	}
	require.NoError(t, m.db.Create(&transfer).Error)

	s, _, _ := waitingTransferSession(m, "call-no-answer-"+uuid.NewString()[:8])
	s.OrganizationID = org.ID
	s.CallLogID = callLog.ID
	s.TransferID = transfer.ID

	m.handleTransferNoAnswer(s, transfer.ID)

	var got models.CallTransfer
	require.NoError(t, m.db.First(&got, "id = ?", transfer.ID).Error)
	assert.Equal(t, models.CallTransferStatusNoAnswer, got.Status)

	var events int64
	m.db.Model(&models.CRMEventOutbox{}).
		Where("organization_id = ? AND type = ? AND contact_id = ?", org.ID, "call.transfer_no_answer", contact.ID).
		Count(&events)
	assert.Equal(t, int64(1), events)
}
