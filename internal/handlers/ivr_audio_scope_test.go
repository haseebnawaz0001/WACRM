package handlers_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func serveAudio(t *testing.T, app *handlers.App, orgID, userID uuid.UUID, filename string) int {
	t.Helper()
	req := testutil.NewGETRequest(t)
	testutil.SetAuthContext(req, orgID, userID)
	testutil.SetPathParam(req, "filename", filename)
	require.NoError(t, app.ServeIVRAudio(req))
	return testutil.GetResponseStatusCode(req)
}

func writeAudio(t *testing.T, dir, name string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("OggS"), 0o644))
}

// SEC-26: every org's IVR audio sat in one directory and ServeIVRAudio served
// any file by name to any authenticated user.
func TestServeIVRAudio_OnlyTheOwningOrg(t *testing.T) {
	app := newTestApp(t)
	dir := t.TempDir()
	app.Config.Calling.AudioDir = dir
	app.Config.Calling.HoldMusicFile = "hold_music.opus"

	owner := testutil.CreateTestOrganization(t, app.DB)
	ownerAdmin := adminFor(t, app, owner)
	other := testutil.CreateTestOrganization(t, app.DB)
	otherAdmin := adminFor(t, app, other)

	// New-style names carry the owning org.
	prompt := "ivr_" + owner.ID.String() + "_" + uuid.NewString() + ".ogg"
	hold := "org_" + owner.ID.String() + "_hold_music.ogg"
	writeAudio(t, dir, prompt)
	writeAudio(t, dir, hold)

	assert.Equal(t, fasthttp.StatusOK, serveAudio(t, app, owner.ID, ownerAdmin.ID, prompt))
	assert.Equal(t, fasthttp.StatusOK, serveAudio(t, app, owner.ID, ownerAdmin.ID, hold))
	assert.Equal(t, fasthttp.StatusNotFound, serveAudio(t, app, other.ID, otherAdmin.ID, prompt))
	assert.Equal(t, fasthttp.StatusNotFound, serveAudio(t, app, other.ID, otherAdmin.ID, hold))

	// Legacy names (uploaded before the org prefix) are served only to an org
	// whose own flow references them.
	legacy := uuid.NewString() + ".ogg"
	writeAudio(t, dir, legacy)
	assert.Equal(t, fasthttp.StatusNotFound, serveAudio(t, app, owner.ID, ownerAdmin.ID, legacy))

	flow := models.IVRFlow{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  owner.ID,
		WhatsAppAccount: "acct",
		Name:            "main",
		Menu: models.JSONB{
			"version":    2,
			"entry_node": "n1",
			"nodes": []any{map[string]any{
				"id": "n1", "type": "greeting",
				"config": map[string]any{"audio_file": legacy},
			}},
		},
	}
	require.NoError(t, app.DB.Create(&flow).Error)

	assert.Equal(t, fasthttp.StatusOK, serveAudio(t, app, owner.ID, ownerAdmin.ID, legacy))
	assert.Equal(t, fasthttp.StatusNotFound, serveAudio(t, app, other.ID, otherAdmin.ID, legacy))

	// The server's default hold music is heard by every org.
	writeAudio(t, dir, "hold_music.opus")
	assert.Equal(t, fasthttp.StatusOK, serveAudio(t, app, other.ID, otherAdmin.ID, "hold_music.opus"))
}

// A flow cannot point at another org's audio: the engine would play it, and
// the legacy reference fallback must not become a way to fetch it.
func TestCreateIVRFlow_RejectsAnotherOrgsAudio(t *testing.T) {
	app := newTestApp(t)
	org := testutil.CreateTestOrganization(t, app.DB)
	admin := adminFor(t, app, org)
	foreign := "ivr_" + uuid.NewString() + "_" + uuid.NewString() + ".ogg"

	req := testutil.NewJSONRequest(t, map[string]any{
		"name":             "steal",
		"whatsapp_account": "acct",
		"menu": map[string]any{
			"version":    2,
			"entry_node": "n1",
			"nodes": []any{map[string]any{
				"id": "n1", "type": "greeting",
				"config": map[string]any{"audio_file": foreign},
			}},
		},
	})
	testutil.SetAuthContext(req, org.ID, admin.ID)

	require.NoError(t, app.CreateIVRFlow(req))
	assert.Equal(t, fasthttp.StatusBadRequest, testutil.GetResponseStatusCode(req))
}
