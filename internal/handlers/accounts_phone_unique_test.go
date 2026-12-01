package handlers_test

import (
	"testing"

	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// SEC-18: a phone number ID already connected in one organization cannot be
// registered in another.
func TestApp_CreateAccount_PhoneIDTakenInOtherOrg(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	orgA := testutil.CreateTestOrganization(t, app.DB)
	orgB := testutil.CreateTestOrganization(t, app.DB)
	accA := testutil.CreateTestWhatsAppAccount(t, app.DB, orgA.ID)
	userB := createAdminUser(t, app, orgB.ID)

	req := testutil.NewJSONRequest(t, map[string]any{
		"name": "squatter", "phone_id": accA.PhoneID, "business_id": "b", "access_token": "t",
	})
	testutil.SetAuthContext(req, orgB.ID, userB.ID)
	require.NoError(t, app.CreateAccount(req))
	assert.Equal(t, fasthttp.StatusConflict, testutil.GetResponseStatusCode(req))
	assert.Contains(t, string(testutil.GetResponseBody(req)), "already connected")

	var n int64
	app.DB.Model(&models.WhatsAppAccount{}).Where("phone_id = ?", accA.PhoneID).Count(&n)
	assert.EqualValues(t, 1, n)
}

func TestApp_UpdateAccount_PhoneIDTakenInOtherOrg(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	orgA := testutil.CreateTestOrganization(t, app.DB)
	orgB := testutil.CreateTestOrganization(t, app.DB)
	accA := testutil.CreateTestWhatsAppAccount(t, app.DB, orgA.ID)
	accB := testutil.CreateTestWhatsAppAccount(t, app.DB, orgB.ID)
	userB := createAdminUser(t, app, orgB.ID)

	req := testutil.NewJSONRequest(t, map[string]any{"phone_id": accA.PhoneID})
	testutil.SetAuthContext(req, orgB.ID, userB.ID)
	testutil.SetPathParam(req, "id", accB.ID.String())
	require.NoError(t, app.UpdateAccount(req))
	assert.Equal(t, fasthttp.StatusConflict, testutil.GetResponseStatusCode(req))

	var stored models.WhatsAppAccount
	require.NoError(t, app.DB.First(&stored, "id = ?", accB.ID).Error)
	assert.Equal(t, accB.PhoneID, stored.PhoneID)

	// Saving the account with its own phone ID is not a conflict.
	req = testutil.NewJSONRequest(t, map[string]any{"phone_id": accB.PhoneID, "name": "renamed-" + accB.Name})
	testutil.SetAuthContext(req, orgB.ID, userB.ID)
	testutil.SetPathParam(req, "id", accB.ID.String())
	require.NoError(t, app.UpdateAccount(req))
	assert.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req))
}

// SEC-31: when the insert fails, the org keeps its existing default account.
func TestApp_CreateAccount_FailedInsertKeepsDefault(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	user := createAdminUser(t, app, org.ID)
	existing := testutil.CreateTestWhatsAppAccount(t, app.DB, org.ID)
	require.NoError(t, app.DB.Model(existing).Updates(map[string]any{
		"is_default_incoming": true, "is_default_outgoing": true}).Error)

	// Same name as the existing account: the insert violates the per-org
	// name index after the defaults would have been unset.
	req := testutil.NewJSONRequest(t, map[string]any{
		"name": existing.Name, "phone_id": uniquePhoneID("p"), "business_id": "b", "access_token": "t",
		"is_default_incoming": true, "is_default_outgoing": true,
	})
	testutil.SetAuthContext(req, org.ID, user.ID)
	require.NoError(t, app.CreateAccount(req))
	assert.Equal(t, fasthttp.StatusConflict, testutil.GetResponseStatusCode(req))

	var stored models.WhatsAppAccount
	require.NoError(t, app.DB.First(&stored, "id = ?", existing.ID).Error)
	assert.True(t, stored.IsDefaultIncoming, "default incoming must survive a failed create")
	assert.True(t, stored.IsDefaultOutgoing, "default outgoing must survive a failed create")
}
