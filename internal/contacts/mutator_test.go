package contacts_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/shridarpatil/whatomate/internal/contacts"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// COR-30: two concurrent tag edits both survive, and case does not make a
// second tag.
func TestMutator_ConcurrentTagEditsBothSurvive(t *testing.T) {
	db := testutil.SetupTestDB(t)
	org := testutil.CreateTestOrganization(t, db)
	contact := testutil.CreateTestContact(t, db, org.ID)
	require.NoError(t, db.Model(contact).Update("tags", models.JSONBArray{"VIP"}).Error)

	m := contacts.NewMutator(db)
	op := contacts.Op{OrgID: org.ID, ContactID: contact.ID, Actor: crmevents.SystemActor()}

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = m.AddTags(context.Background(), op, []string{fmt.Sprintf("t%d", i), "vip"})
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}

	var after models.Contact
	require.NoError(t, db.First(&after, contact.ID).Error)
	tags := contacts.TagStrings(after.Tags)
	assert.Len(t, tags, n+1, "every concurrent tag landed, and vip did not duplicate VIP: %v", tags)

	var added int64
	db.Model(&models.CRMEventOutbox{}).Where("contact_id = ? AND type = ?", contact.ID, "contact.tag_added").Count(&added)
	assert.EqualValues(t, n, added)
}
