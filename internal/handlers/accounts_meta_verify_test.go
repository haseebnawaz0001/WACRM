package handlers_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Before an account is activated, Meta must confirm the token can read the
// phone number ID; otherwise one tenant could register another's number and
// receive its inbound traffic (SEC-18).
func TestCreateAccount_RequiresMetaToConfirmThePhoneNumber(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newTestApp(t, withWhatsApp(whatsapp.NewWithBaseURL(testutil.NopLogger(), mock.server.URL)))
	org := testutil.CreateTestOrganization(t, app.DB)
	user := createAdminUser(t, app, org.ID)

	create := func(phoneID, token string) int {
		req := testutil.NewJSONRequest(t, map[string]any{
			"name":         "Meta check " + uuid.NewString()[:8],
			"phone_id":     phoneID,
			"business_id":  "987654321",
			"access_token": token,
			"api_version":  "v18.0",
		})
		testutil.SetAuthContext(req, org.ID, user.ID)
		require.NoError(t, app.CreateAccount(req))
		return testutil.GetResponseStatusCode(req)
	}

	// A token Meta rejects for this number is refused, and nothing is saved.
	refused := uniquePhoneID("phone-123")
	assert.Equal(t, fasthttp.StatusBadRequest, create(refused, "someone-elses-token"))
	var n int64
	app.DB.Model(&models.WhatsAppAccount{}).Where("phone_id = ?", refused).Count(&n)
	assert.Zero(t, n)

	// A number Meta does not know is refused too.
	assert.Equal(t, fasthttp.StatusBadRequest, create(uniquePhoneID("not-a-number"), "test-token"))

	// A confirmed number is created.
	assert.Equal(t, fasthttp.StatusOK, create(uniquePhoneID("phone-123"), "test-token"))
}

func TestUpdateAccount_ChecksANewPhoneNumberWithMeta(t *testing.T) {
	mock := newMockWhatsAppServer()
	defer mock.close()
	app := newTestApp(t, withWhatsApp(whatsapp.NewWithBaseURL(testutil.NopLogger(), mock.server.URL)))
	org := testutil.CreateTestOrganization(t, app.DB)
	user := createAdminUser(t, app, org.ID)
	account := testutil.CreateTestWhatsAppAccount(t, app.DB, org.ID)
	before := account.PhoneID

	req := testutil.NewJSONRequest(t, map[string]any{
		"name":         account.Name,
		"phone_id":     uniquePhoneID("phone-123"),
		"business_id":  account.BusinessID,
		"access_token": "someone-elses-token",
		"api_version":  "v18.0",
	})
	testutil.SetAuthContext(req, org.ID, user.ID)
	testutil.SetPathParam(req, "id", account.ID.String())
	require.NoError(t, app.UpdateAccount(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))

	var got models.WhatsAppAccount
	require.NoError(t, app.DB.First(&got, "id = ?", account.ID).Error)
	assert.Equal(t, before, got.PhoneID, "the unconfirmed number was not saved")
}
