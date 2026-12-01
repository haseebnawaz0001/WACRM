package handlers_test

import (
	"testing"

	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// UpdateCampaign checked neither the template nor the account against the
// caller's org, so a draft could be pointed at another tenant's template and
// GetCampaign would show its name (SEC-17).
func TestApp_UpdateCampaign_RejectsForeignTemplate(t *testing.T) {
	app, _, org, user, campaign := campaignFixture(t, models.CampaignStatusDraft)

	other := testutil.CreateTestOrganization(t, app.DB)
	otherAccount := testutil.CreateTestWhatsAppAccountWith(t, app.DB, other.ID,
		testutil.WithAccountName("foreign-"+other.ID.String()[:8]))
	foreignTemplate := testutil.CreateTestTemplate(t, app.DB, other.ID, otherAccount.Name)

	req := testutil.NewJSONRequest(t, map[string]any{
		"name":        "Hijacked",
		"template_id": foreignTemplate.ID.String(),
	})
	testutil.SetAuthContext(req, org.ID, user.ID)
	testutil.SetPathParam(req, "id", campaign.ID.String())

	require.NoError(t, app.UpdateCampaign(req))
	assert.Equal(t, fasthttp.StatusNotFound, testutil.GetResponseStatusCode(req))

	var stored models.BulkMessageCampaign
	require.NoError(t, app.DB.First(&stored, "id = ?", campaign.ID).Error)
	assert.Equal(t, campaign.TemplateID, stored.TemplateID, "the foreign template was not saved")
	assert.NotEqual(t, "Hijacked", stored.Name, "a rejected update changes nothing")
}

func TestApp_UpdateCampaign_RejectsForeignAccount(t *testing.T) {
	app, _, org, user, campaign := campaignFixture(t, models.CampaignStatusDraft)

	other := testutil.CreateTestOrganization(t, app.DB)
	otherAccount := testutil.CreateTestWhatsAppAccountWith(t, app.DB, other.ID,
		testutil.WithAccountName("foreign-acct-"+other.ID.String()[:8]))

	req := testutil.NewJSONRequest(t, map[string]any{
		"name":             "Hijacked",
		"whatsapp_account": otherAccount.Name,
	})
	testutil.SetAuthContext(req, org.ID, user.ID)
	testutil.SetPathParam(req, "id", campaign.ID.String())

	require.NoError(t, app.UpdateCampaign(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))

	var stored models.BulkMessageCampaign
	require.NoError(t, app.DB.First(&stored, "id = ?", campaign.ID).Error)
	assert.Equal(t, campaign.WhatsAppAccount, stored.WhatsAppAccount)
}
