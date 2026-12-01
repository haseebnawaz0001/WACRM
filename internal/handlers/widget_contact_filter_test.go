package handlers

import (
	"testing"
	"time"

	"github.com/shridarpatil/whatomate/internal/customfields"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Review DUP-09: widget contact filters compile through contactquery, so a
// dashboard can be narrowed by tags, custom fields and lifecycle stage the way
// a segment can.

func vipFilterConfig(measure string) map[string]any {
	return map[string]any{
		"measure": measure,
		"contact_filter": map[string]any{
			"op": "and",
			"rules": []any{
				map[string]any{"field": "tags", "operator": "contains_any", "value": []any{"VIP"}},
			},
		},
	}
}

// Every measure with a contact has to accept a contact filter against the
// real schema, including a custom-field rule, which compiles to a subquery
// over custom_field_values.
func TestEveryMeasureAcceptsAContactFilter(t *testing.T) {
	app := newMeasureTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	require.NoError(t, customfields.SeedOrganization(app.DB, org.ID))
	viewer := testutil.CreateTestUser(t, app.DB, org.ID)
	start, end := time.Now().AddDate(0, -1, 0), time.Now()

	config := map[string]any{
		"contact_filter": map[string]any{
			"op": "or",
			"rules": []any{
				map[string]any{"field": "tags", "operator": "contains_any", "value": []any{"VIP"}},
				map[string]any{"field": "assigned_user_id", "operator": "is_me"},
				map[string]any{"field": customfields.FieldKeyPrefix + models.FieldKeyLifecycleStage, "operator": "is_empty"},
			},
		},
	}

	for i := range widgetMeasures {
		m := &widgetMeasures[i]
		if m.ContactColumn() == "" {
			continue
		}
		t.Run(m.Key, func(t *testing.T) {
			contacts, err := app.widgetContactScope(org.ID, viewer.ID, m, config)
			require.NoError(t, err)
			require.NotEmpty(t, contacts.SQL)
			_, err = app.measureValue(org.ID, viewer.ID, m, nil, contacts, &start, &end)
			require.NoError(t, err)
		})
	}
}

func TestMeasureContactFilterNarrowsTheCount(t *testing.T) {
	app := newMeasureTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	viewer := testutil.CreateTestUser(t, app.DB, org.ID)
	start, end := time.Now().AddDate(0, 0, -1), time.Now().Add(time.Hour)

	vip := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithPhoneNumber("15553300001"), testutil.WithTags("VIP"))
	testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithPhoneNumber("15553300002"))
	require.NoError(t, app.DB.Create(&models.Conversation{
		OrganizationID: org.ID, ContactID: vip.ID, Status: models.ConversationOpen,
		Handling: models.ConversationHandling("agent"), WhatsAppAccount: "main", OpenedAt: time.Now(),
	}).Error)
	plain := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithPhoneNumber("15553300003"))
	require.NoError(t, app.DB.Create(&models.Conversation{
		OrganizationID: org.ID, ContactID: plain.ID, Status: models.ConversationOpen,
		Handling: models.ConversationHandling("agent"), WhatsAppAccount: "main", OpenedAt: time.Now(),
	}).Error)

	count := func(measure string, config map[string]any) float64 {
		t.Helper()
		m := measuresByKey[measure]
		contacts, err := app.widgetContactScope(org.ID, viewer.ID, m, config)
		require.NoError(t, err)
		v, err := app.measureValue(org.ID, viewer.ID, m, nil, contacts, &start, &end)
		require.NoError(t, err)
		return v
	}

	assert.Equal(t, 3.0, count("contacts_all", map[string]any{"measure": "contacts_all"}))
	assert.Equal(t, 1.0, count("contacts_all", vipFilterConfig("contacts_all")))
	assert.Equal(t, 2.0, count("conversations_open", map[string]any{"measure": "conversations_open"}))
	assert.Equal(t, 1.0, count("conversations_open", vipFilterConfig("conversations_open")),
		"a conversation is narrowed by its contact's tags")
}

func TestNormalizeMeasureWidget_KeepsTheContactFilter(t *testing.T) {
	req := WidgetRequest{Config: vipFilterConfig("deals_open")}
	require.Empty(t, normalizeMeasureWidget(&req))
	f, err := widgetContactFilterOf(req.Config)
	require.NoError(t, err)
	require.Len(t, f.Rules, 1)
	assert.Equal(t, "tags", f.Rules[0].Field)

	t.Run("a funnel has no contact to filter on", func(t *testing.T) {
		req := WidgetRequest{Config: vipFilterConfig("lifecycle_funnel")}
		assert.NotEmpty(t, normalizeMeasureWidget(&req))
	})

	t.Run("an empty filter is dropped", func(t *testing.T) {
		req := WidgetRequest{Config: map[string]any{
			"measure": "deals_open", "contact_filter": map[string]any{"op": "and", "rules": []any{}},
		}}
		require.Empty(t, normalizeMeasureWidget(&req))
		_, kept := req.Config["contact_filter"]
		assert.False(t, kept)
	})
}

func TestCheckWidgetContactFilter_RejectsUnknownFields(t *testing.T) {
	app := newMeasureTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	viewer := testutil.CreateTestUser(t, app.DB, org.ID)

	bad := map[string]any{
		"measure":        "contacts_all",
		"contact_filter": map[string]any{"field": "password_hash", "operator": "equals", "value": "x"},
	}
	assert.NotEmpty(t, app.checkWidgetContactFilter(org.ID, viewer.ID, bad))
	assert.Empty(t, app.checkWidgetContactFilter(org.ID, viewer.ID, vipFilterConfig("contacts_all")))
}

// Filters the original builder saved on the contacts source keep working, and
// now compile through contactquery — which also fixes the account filter that
// named a column contacts does not have.
func TestLegacyContactFilterCompilesThroughContactquery(t *testing.T) {
	sql, args, ok := buildFilterSQL("contacts", FilterInput{Field: "whatsapp_account", Operator: "equals", Value: "main"})
	require.True(t, ok)
	assert.Contains(t, sql, "contacts.whats_app_account")
	assert.NotEmpty(t, args)

	sql, _, ok = buildFilterSQL("contacts", FilterInput{Field: "assigned_user_id", Operator: "not_equals", Value: "00000000-0000-0000-0000-000000000001"})
	require.True(t, ok)
	assert.Contains(t, sql, "IS NULL", "\"is not\" keeps unassigned contacts, as a segment does")

	// Not in the registry: the allowlist path still serves it.
	sql, _, ok = buildFilterSQL("contacts", FilterInput{Field: "is_read", Operator: "equals", Value: "true"})
	require.True(t, ok)
	assert.Equal(t, "is_read = ?", sql)

	_, _, ok = buildFilterSQL("contacts", FilterInput{Field: "password_hash", Operator: "equals", Value: "x"})
	assert.False(t, ok)
}

func TestLegacyContactsWidgetFiltersByAccount(t *testing.T) {
	app := newMeasureTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	now := time.Now()
	for i, account := range []string{"main", "main", "other"} {
		c := testutil.CreateTestContactWith(t, app.DB, org.ID,
			testutil.WithPhoneNumber("1555340000"+string(rune('1'+i))), testutil.WithContactAccount(account))
		require.NoError(t, app.DB.Model(&models.Contact{}).Where("id = ?", c.ID).Update("last_message_at", now).Error)
	}
	got := app.queryContacts(org.ID, "count",
		[]FilterInput{{Field: "whatsapp_account", Operator: "equals", Value: "main"}},
		now.Add(-time.Hour), now.Add(time.Hour))
	assert.Equal(t, 2.0, got)
}
