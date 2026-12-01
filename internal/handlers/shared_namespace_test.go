package handlers_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmcontext"
	"github.com/shridarpatil/whatomate/internal/customfields"
	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/templating"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A campaign parameter, a template and the AI contact profile all read a
// contact's fields from the one namespace (review DUP-06). Before, each had
// its own reader and formatter, so a number field could read "1234.5" in a
// template and "1234.500000" to the model.
func TestCampaignTemplateAndAIContextAgreeOnAFieldValue(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	require.NoError(t, customfields.SeedOrganization(app.DB, org.ID))
	contact := testutil.CreateTestContactWith(t, app.DB, org.ID,
		testutil.WithPhoneNumber("15557700901"), testutil.WithProfileName("Bilal"))

	visits := &models.CustomFieldDefinition{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID,
		EntityType: models.FieldEntityContact, Key: "spend", Label: "Spend",
		Type: models.FieldTypeNumber, Options: models.JSONBArray{}, Validation: models.JSONB{},
	}
	require.NoError(t, app.DB.Create(visits).Error)
	_, err := customfields.New(app.DB).SetValues(app.DB, org.ID, contact.ID,
		models.FieldEntityContact, map[string]any{"spend": 1234.5}, nil)
	require.NoError(t, err)

	data, err := crmcontext.New(app.DB).Build(context.Background(), org.ID,
		crmcontext.Opts{ContactID: contact.ID, IncludeFields: true})
	require.NoError(t, err)
	fromTemplate := templating.Process("{{contact.fields.spend}}", data)
	require.NotEmpty(t, fromTemplate)

	params, err := app.ResolveParamsForContactsForTest(org.ID, []models.Contact{*contact},
		map[string]handlers.ParamMapping{
			"spend": {Source: "contact.fields.spend"},
			"name":  {Source: "contact.name"},
		})
	require.NoError(t, err)
	assert.Equal(t, fromTemplate, params[contact.ID]["spend"],
		"a campaign must send the value a template shows")
	assert.Equal(t, templating.Process("{{contact.name}}", data), params[contact.ID]["name"])

	profile := app.BuildContactProfileContextForTest(org.ID,
		&models.ChatbotSession{OrganizationID: org.ID, ContactID: contact.ID},
		models.JSONB{"fields": []any{"spend"}})
	assert.Contains(t, profile, "Spend: "+fromTemplate,
		"the model must be told the value a template shows")
	assert.Contains(t, profile, "Name: Bilal")
}
