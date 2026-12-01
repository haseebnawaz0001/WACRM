package handlers_test

import (
	"testing"

	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Review DUP-09: the board takes the contact filter segments use.
func TestBoard_ContactFilterNarrowsTheBoard(t *testing.T) {
	app := newTestApp(t)
	org, pipeline := dealOrg(t, app)
	admin := adminFor(t, app, org)
	plain := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithPhoneNumber("15554700001"))
	vip := testutil.CreateTestContactWith(t, app.DB, org.ID, testutil.WithPhoneNumber("15554700002"), testutil.WithTags("VIP"))

	createDealVia(t, app, org, admin, map[string]any{"contact_id": plain.ID.String(), "title": "Ordinary", "value": 10})
	createDealVia(t, app, org, admin, map[string]any{"contact_id": vip.ID.String(), "title": "Important", "value": 90})

	req := testutil.NewGETRequest(t)
	testutil.SetAuthContext(req, org.ID, admin.ID)
	testutil.SetPathParam(req, "id", pipeline.ID.String())
	testutil.SetQueryParam(req, "contact_filter", `{"field":"tags","operator":"contains_any","value":["VIP"]}`)

	require.NoError(t, app.Board(req))
	require.Equal(t, fasthttp.StatusOK, testutil.GetResponseStatusCode(req))
	columns := decodeBoard(t, testutil.GetResponseBody(req))
	require.Len(t, columns[0].Deals, 1)
	assert.Equal(t, "Important", columns[0].Deals[0].Title)
	assert.Equal(t, 90.0, columns[0].Value)
}

func TestBoard_RejectsAnInvalidContactFilter(t *testing.T) {
	app := newTestApp(t)
	org, pipeline := dealOrg(t, app)
	admin := adminFor(t, app, org)

	for _, raw := range []string{`{not json`, `{"field":"password_hash","operator":"equals","value":"x"}`} {
		req := testutil.NewGETRequest(t)
		testutil.SetAuthContext(req, org.ID, admin.ID)
		testutil.SetPathParam(req, "id", pipeline.ID.String())
		testutil.SetQueryParam(req, "contact_filter", raw)

		require.NoError(t, app.Board(req))
		assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req), raw)
	}
}
