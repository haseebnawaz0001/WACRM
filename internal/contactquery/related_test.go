package contactquery_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contactquery"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompile_EmptyFilterIsNoRestriction(t *testing.T) {
	compiled, err := contactquery.Compile(contactquery.NewRegistry(), contactquery.Viewer{}, contactquery.Filter{})
	require.NoError(t, err)
	assert.Empty(t, compiled.SQL)

	compiled, err = contactquery.MatchingContacts("x.contact_id", contactquery.NewRegistry(), contactquery.Viewer{}, contactquery.Filter{})
	require.NoError(t, err)
	assert.Empty(t, compiled.SQL)
}

func TestCompile_RejectsUnknownFields(t *testing.T) {
	_, err := contactquery.MatchingContacts("x.contact_id", contactquery.NewRegistry(), contactquery.Viewer{},
		leaf("secret_column", "equals", "x"))
	require.Error(t, err)
}

// Another table — here contacts under an alias, standing in for deals or
// conversations — is narrowed by its contact the way a segment would be.
func TestMatchingContacts_FiltersARelatedTable(t *testing.T) {
	db := testutil.SetupTestDB(t)
	org := testutil.CreateTestOrganization(t, db)
	other := testutil.CreateTestOrganization(t, db)

	vip := testutil.CreateTestContactWith(t, db, org.ID, testutil.WithPhoneNumber("15551190001"), testutil.WithTags("VIP"))
	plain := testutil.CreateTestContactWith(t, db, org.ID, testutil.WithPhoneNumber("15551190002"))
	foreign := testutil.CreateTestContactWith(t, db, other.ID, testutil.WithPhoneNumber("15551190003"), testutil.WithTags("VIP"))

	compiled, err := contactquery.MatchingContacts("r.id", contactquery.NewRegistry(),
		adminViewer(org.ID, uuid.New()), leaf("tags", "contains_any", []any{"VIP"}))
	require.NoError(t, err)

	var got []uuid.UUID
	require.NoError(t, db.Table("contacts AS r").Where(compiled.SQL, compiled.Args...).Pluck("r.id", &got).Error)
	assert.Contains(t, got, vip.ID)
	assert.NotContains(t, got, plain.ID)
	assert.NotContains(t, got, foreign.ID, "the subquery is scoped to the viewer's organization")
}

// A restricted viewer's filter only ever matches contacts they may see.
func TestMatchingContacts_AppliesTheViewersScope(t *testing.T) {
	db := testutil.SetupTestDB(t)
	org := testutil.CreateTestOrganization(t, db)
	agent := testutil.CreateTestUser(t, db, org.ID)

	mine := testutil.CreateTestContactWith(t, db, org.ID, testutil.WithPhoneNumber("15551190011"), testutil.WithTags("VIP"))
	theirs := testutil.CreateTestContactWith(t, db, org.ID, testutil.WithPhoneNumber("15551190012"), testutil.WithTags("VIP"))
	require.NoError(t, db.Model(&models.Contact{}).Where("id = ?", mine.ID).Update("assigned_user_id", agent.ID).Error)

	v := contactquery.Viewer{OrgID: org.ID, UserID: agent.ID}
	compiled, err := contactquery.MatchingContacts("r.id", contactquery.NewRegistry(), v, leaf("tags", "contains_any", []any{"VIP"}))
	require.NoError(t, err)

	var got []uuid.UUID
	require.NoError(t, db.Table("contacts AS r").Where(compiled.SQL, compiled.Args...).Pluck("r.id", &got).Error)
	assert.Contains(t, got, mine.ID)
	assert.NotContains(t, got, theirs.ID)
}
