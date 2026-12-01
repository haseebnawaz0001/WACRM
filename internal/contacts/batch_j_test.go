package contacts_test

import (
	"context"
	"testing"

	"github.com/shridarpatil/whatomate/internal/contacts"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Batch I follow-up: deleting a contact expires its transfer through the
// transfer service (announced as transfer.expired) and ends its session
// through chatbot.Sessions (announced as chatbot.session_ended).
func TestDelete_EndsWorkThroughTheServices(t *testing.T) {
	db := testutil.SetupTestDB(t)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)
	activeTransfer(t, db, org.ID, contact.ID)
	activeSession(t, db, org.ID, contact.ID)

	require.NoError(t, cascadingService(db).
		Delete(context.Background(), org.ID, contact.ID, contacts.ReasonUser, crmevents.SystemActor()))

	count := func(eventType string) int64 {
		var n int64
		require.NoError(t, db.Model(&models.CRMEventOutbox{}).
			Where("organization_id = ? AND contact_id = ? AND type = ?", org.ID, contact.ID, eventType).
			Count(&n).Error)
		return n
	}
	assert.EqualValues(t, 1, count("transfer.expired"))
	assert.EqualValues(t, 1, count("chatbot.session_ended"))
}

// COR-11: a new contact, its system fields and one contact.created commit
// together; the event names the account the contact arrived on.
func TestResolve_CreatePublishesOnceWithAccount(t *testing.T) {
	db := testutil.SetupTestDB(t)
	org := testutil.CreateTestOrganization(t, db)

	contact, outcome, err := contacts.New(db).Resolve(context.Background(), org.ID,
		contacts.Identity{Phone: "15550009911"}, contacts.ResolveOpts{
			CreateIfMissing: true, Source: contacts.SourceInbound, WhatsAppAccount: "main",
		})
	require.NoError(t, err)
	require.Equal(t, contacts.OutcomeCreated, outcome)

	var rows []models.CRMEventOutbox
	require.NoError(t, db.Where("organization_id = ? AND type = ?", org.ID, "contact.created").Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "main", rows[0].Data["whatsapp_account"])
	assert.Equal(t, contact.ID, *rows[0].ContactID)
}
