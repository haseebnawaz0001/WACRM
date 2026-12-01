package handlers

import (
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Meta sends some opt-outs with a BSUID and no phone number. The lookup used
// to query a "bsuid" column, but GORM names the column "bs_uid", so every
// such opt-out was silently dropped and the contact kept receiving marketing.
func TestProcessMarketingPreference_FindsContactByBSUID(t *testing.T) {
	app := cacheTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	phoneID := "phone-" + uuid.New().String()[:8]
	makeAccount(t, app, org.ID, phoneID, "tok", "secret")

	bsuid := "bsuid-" + uuid.New().String()[:8]
	contact := &models.Contact{
		BaseModel:      models.BaseModel{ID: uuid.New()},
		OrganizationID: org.ID,
		PhoneNumber:    "92300" + uuid.New().String()[:7],
		BSUID:          bsuid,
	}
	require.NoError(t, app.DB.Create(contact).Error)

	app.processMarketingPreference(phoneID, "", bsuid, "stop")

	var got models.Contact
	require.NoError(t, app.DB.First(&got, "id = ?", contact.ID).Error)
	assert.True(t, got.MarketingOptOut, "an opt-out sent with only a BSUID must reach the contact")

	app.processMarketingPreference(phoneID, "", bsuid, "resume")
	require.NoError(t, app.DB.First(&got, "id = ?", contact.ID).Error)
	assert.False(t, got.MarketingOptOut)
}
