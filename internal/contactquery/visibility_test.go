package contactquery_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contactquery"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The SQL scope (lists, loads) and the audience function (broadcasts) must
// give the same answer for every user and contact (review DUP-08). Each
// fixture below is one way to reach a contact, plus ways that must not.
func TestVisibility_ScopeAndAudienceAgree(t *testing.T) {
	db := testutil.SetupTestDB(t)
	org := testutil.CreateTestOrganization(t, db)
	account := testutil.CreateTestWhatsAppAccount(t, db, org.ID)

	owner := testutil.CreateTestUser(t, db, org.ID)
	transferAgent := testutil.CreateTestUser(t, db, org.ID)
	assignee := testutil.CreateTestUser(t, db, org.ID)
	teamMember := testutil.CreateTestUser(t, db, org.ID)
	outsider := testutil.CreateTestUser(t, db, org.ID)
	users := []uuid.UUID{owner.ID, transferAgent.ID, assignee.ID, teamMember.ID, outsider.ID}

	team := models.Team{BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, Name: "Sales"}
	require.NoError(t, db.Create(&team).Error)
	require.NoError(t, db.Create(&models.TeamMember{TeamID: team.ID, UserID: teamMember.ID}).Error)

	n := 0
	contact := func() *models.Contact {
		n++
		return testutil.CreateTestContactWith(t, db, org.ID,
			testutil.WithPhoneNumber(fmt.Sprintf("1555130%04d", n)))
	}
	conv := func(c *models.Contact, assigneeID, teamID *uuid.UUID, handling models.ConversationHandling, status models.ConversationStatus) {
		require.NoError(t, db.Create(&models.Conversation{
			BaseModel:      models.BaseModel{ID: uuid.New()},
			OrganizationID: org.ID, ContactID: c.ID, AssigneeID: assigneeID, TeamID: teamID,
			Handling: handling, Status: status, OpenedAt: time.Now(),
		}).Error)
	}

	owned := contact()
	require.NoError(t, db.Model(&models.Contact{}).Where("id = ?", owned.ID).
		Update("assigned_user_id", owner.ID).Error)

	transferred := contact()
	require.NoError(t, db.Create(&models.AgentTransfer{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, ContactID: transferred.ID,
		AgentID: &transferAgent.ID, WhatsAppAccount: account.Name, PhoneNumber: transferred.PhoneNumber,
		Status: models.TransferStatusActive, Source: models.TransferSourceManual,
	}).Error)

	// COR-31: the conversation assignee sees the contact in both.
	assigned := contact()
	conv(assigned, &assignee.ID, nil, models.HandlingHuman, models.ConversationOpen)

	teamQueue := contact()
	conv(teamQueue, nil, &team.ID, models.HandlingHuman, models.ConversationOpen)

	generalQueue := contact()
	conv(generalQueue, nil, nil, models.HandlingHuman, models.ConversationOpen)

	botHeld := contact()
	conv(botHeld, nil, nil, models.HandlingBot, models.ConversationOpen)

	resolvedAssigned := contact()
	conv(resolvedAssigned, &assignee.ID, nil, models.HandlingHuman, models.ConversationResolved)

	hidden := contact()

	contacts := []*models.Contact{owned, transferred, assigned, teamQueue, generalQueue, botHeld, resolvedAssigned, hidden}

	for _, c := range contacts {
		audience, err := contactquery.UsersWhoCanSee(db, org.ID, c.ID, users, nil)
		require.NoError(t, err)
		inAudience := map[uuid.UUID]bool{}
		for _, id := range audience {
			inAudience[id] = true
		}
		for _, u := range users {
			viewer := contactquery.Viewer{OrgID: org.ID, UserID: u, Location: time.UTC}
			listed := ids(run(t, db, viewer, contactquery.Filter{}))[c.ID]
			assert.Equal(t, listed, inAudience[u],
				"scope and audience disagree for contact %s and user %s", c.PhoneNumber, u)
		}
	}

	// And the expected answers, so parity cannot be satisfied by both being wrong.
	see := func(c *models.Contact, u uuid.UUID) bool {
		got, err := contactquery.UsersWhoCanSee(db, org.ID, c.ID, []uuid.UUID{u}, nil)
		require.NoError(t, err)
		return len(got) == 1
	}
	assert.True(t, see(owned, owner.ID))
	assert.True(t, see(transferred, transferAgent.ID))
	assert.True(t, see(assigned, assignee.ID), "a conversation assignee can open the contact (COR-31)")
	assert.True(t, see(teamQueue, teamMember.ID))
	assert.False(t, see(teamQueue, outsider.ID))
	assert.True(t, see(generalQueue, outsider.ID))
	assert.False(t, see(botHeld, outsider.ID))
	assert.False(t, see(resolvedAssigned, assignee.ID))
	assert.False(t, see(hidden, owner.ID))
	assert.False(t, see(assigned, outsider.ID))

	// A user whose role sees everything passes without the query.
	all, err := contactquery.UsersWhoCanSee(db, org.ID, hidden.ID, []uuid.UUID{outsider.ID},
		func(uuid.UUID) bool { return true })
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{outsider.ID}, all)
}
