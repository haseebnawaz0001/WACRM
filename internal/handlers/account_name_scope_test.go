package handlers_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account name is unique within its organization. The index used to be on
// the name alone, so a second organization could not call its account "Main"
// once anybody else had, and a template on its "Main" collided with another
// organization's template of the same name.
func TestAccountNamesAndTemplatesAreUniquePerOrganization(t *testing.T) {
	app := newTestApp(t)
	orgA := testutil.CreateTestOrganization(t, app.DB)
	orgB := testutil.CreateTestOrganization(t, app.DB)
	name := "Main-" + uuid.New().String()[:8]

	account := func(orgID uuid.UUID) *models.WhatsAppAccount {
		return &models.WhatsAppAccount{
			BaseModel:          models.BaseModel{ID: uuid.New()},
			OrganizationID:     orgID,
			Name:               name,
			PhoneID:            "phone-" + uuid.New().String()[:8],
			BusinessID:         "biz-" + uuid.New().String()[:8],
			AccessToken:        "tok",
			WebhookVerifyToken: "vt",
			APIVersion:         "v18.0",
			Status:             "active",
		}
	}

	require.NoError(t, app.DB.Create(account(orgA.ID)).Error)
	require.NoError(t, app.DB.Create(account(orgB.ID)).Error,
		"another organization may use the same account name")
	assert.Error(t, app.DB.Create(account(orgA.ID)).Error,
		"one organization may not have two accounts with the same name")

	template := func(orgID uuid.UUID) *models.Template {
		return &models.Template{
			BaseModel:       models.BaseModel{ID: uuid.New()},
			OrganizationID:  orgID,
			WhatsAppAccount: name,
			Name:            "welcome",
			Language:        "en",
			Category:        "UTILITY",
			Status:          "APPROVED",
			BodyContent:     "Hi",
		}
	}
	require.NoError(t, app.DB.Create(template(orgA.ID)).Error)
	require.NoError(t, app.DB.Create(template(orgB.ID)).Error,
		"each organization's account may hold its own template of that name")
	assert.Error(t, app.DB.Create(template(orgA.ID)).Error)
}
