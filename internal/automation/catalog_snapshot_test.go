package automation_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/shridarpatil/whatomate/internal/automation"
	"github.com/shridarpatil/whatomate/internal/crmactions"
	"github.com/stretchr/testify/require"
)

// catalogSnapshot is the frontend's checked copy of the automation catalog.
// The builder's trigger and action forms are tested against it (DUP-18), so
// the two cannot drift apart without a test failing on one side or the other.
var catalogSnapshot = filepath.Join("..", "..", "frontend", "src", "components", "automations", "backend-catalog.json")

func renderCatalogSnapshot(t *testing.T) []byte {
	t.Helper()
	type trigger struct {
		Type       string   `json:"type"`
		Kind       string   `json:"kind"`
		ConfigKeys []string `json:"config_keys"`
	}
	triggers := make([]trigger, 0)
	for _, tr := range automation.Triggers() {
		keys := tr.ConfigKeys
		if keys == nil {
			keys = []string{}
		}
		triggers = append(triggers, trigger{Type: tr.Type, Kind: tr.Kind, ConfigKeys: keys})
	}
	raw, err := json.MarshalIndent(map[string]any{
		"_comment":      "Generated from the Go catalog by internal/automation/catalog_snapshot_test.go. Do not edit; run UPDATE_CATALOG_SNAPSHOT=1 go test ./internal/automation -run TestCatalogSnapshot.",
		"triggers":      triggers,
		"action_fields": crmactions.Schemas(),
	}, "", "  ")
	require.NoError(t, err)
	return append(raw, '\n')
}

func TestCatalogSnapshot_IsCurrent(t *testing.T) {
	want := renderCatalogSnapshot(t)
	if os.Getenv("UPDATE_CATALOG_SNAPSHOT") != "" {
		require.NoError(t, os.WriteFile(catalogSnapshot, want, 0o644))
		return
	}
	got, err := os.ReadFile(catalogSnapshot)
	require.NoError(t, err, "the frontend's catalog snapshot is missing; regenerate it")
	got = bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n"))
	require.Equal(t, string(want), string(got),
		"the backend catalog changed: run UPDATE_CATALOG_SNAPSHOT=1 go test ./internal/automation -run TestCatalogSnapshot and update the builder")
}
