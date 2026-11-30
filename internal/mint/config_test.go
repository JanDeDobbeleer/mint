package mint

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLegacyKeyDirectoryIsStillDeniedToAgents(t *testing.T) {
	dir := t.TempDir()
	require.Empty(t, legacyKeyDirectory(dir), "no configuration file means nothing to deny")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte("not json"), 0o600))
	require.Empty(t, legacyKeyDirectory(dir), "an unreadable configuration is ignored, not trusted")

	keys := filepath.Join(dir, "old-keys")
	data, err := json.Marshal(map[string]any{"app_id": 42, "key_file": filepath.Join(keys, "old-key.pem"), "remote": "origin"})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600))
	require.Equal(t, keys, legacyKeyDirectory(dir))

	data, err = json.Marshal(map[string]any{"remote": "origin"})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600))
	require.Empty(t, legacyKeyDirectory(dir), "a configuration without a key file denies nothing extra")
}
