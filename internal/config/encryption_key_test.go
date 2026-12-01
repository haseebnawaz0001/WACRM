package config_test

import (
	"testing"

	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/stretchr/testify/require"
)

// SEC-27: production refuses to start without an encryption key; other
// environments may run without one (main logs a loud warning).
func TestCheckEncryptionKey(t *testing.T) {
	cfg := &config.Config{App: config.AppConfig{Environment: "production"}}
	require.ErrorIs(t, cfg.CheckEncryptionKey(), config.ErrNoEncryptionKey)

	cfg.App.EncryptionKey = "k"
	require.NoError(t, cfg.CheckEncryptionKey())

	cfg = &config.Config{App: config.AppConfig{Environment: "development"}}
	require.NoError(t, cfg.CheckEncryptionKey())
}
