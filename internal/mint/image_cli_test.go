package mint

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/environment"
	"github.com/JanDeDobbeleer/mint/internal/vault"
)

func TestImageCLIStagesApprovesUpdatesAndPrunes(t *testing.T) {
	root := t.TempDir()
	t.Setenv("APPDATA", root)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	configDir, err := configDirectory()
	require.NoError(t, err)
	password := "test-master-password"
	prompter := vault.NewStdinPrompter(strings.NewReader(password + "\n"))
	store, err := vault.Unlock(configDir, prompter)
	require.NoError(t, err)
	prompter.Close()
	defer store.Close()
	key, err := store.DeriveKey(environmentKeyInfo, 32)
	require.NoError(t, err)
	defer key.Destroy()

	makeAsset := func(name, contents string) (string, string, string) {
		var data bytes.Buffer
		writer := tar.NewWriter(&data)
		require.NoError(t, writer.WriteHeader(&tar.Header{Name: "bin/tool", Mode: 0o644, Size: int64(len(contents))}))
		_, err := writer.Write([]byte(contents))
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		hash := sha256.Sum256(data.Bytes())
		digest := hex.EncodeToString(hash[:])
		archive := filepath.Join(root, name+".tar")
		descriptor := filepath.Join(root, name+".yaml")
		require.NoError(t, os.WriteFile(archive, data.Bytes(), 0o600))
		require.NoError(t, os.WriteFile(descriptor, []byte(fmt.Sprintf(
			"version: 1\narchitecture: arm64\nrootfs_sha256: %s\n", digest)), 0o600))
		return archive, descriptor, digest
	}
	oldArchive, oldDescriptor, oldDigest := makeAsset("old", "old")
	newArchive, newDescriptor, newDigest := makeAsset("new", "new")
	run := func(args ...string) map[string]any {
		t.Helper()
		var output, stderr bytes.Buffer
		err := runImage(append(args, "--password-stdin"), strings.NewReader(password+"\n"), &output, &stderr)
		require.NoError(t, err, stderr.String())
		var result map[string]any
		require.NoError(t, json.Unmarshal(output.Bytes(), &result))
		return result
	}
	checkResolved := func(path string, expected bool) {
		t.Helper()
		descriptor, err := readEnvironmentDescriptor(path)
		require.NoError(t, err)
		keyBytes := []byte(key.Reveal())
		defer clear(keyBytes)
		images, err := environment.Open(filepath.Join(configDir, "environments"), keyBytes)
		require.NoError(t, err)
		defer func() { require.NoError(t, images.Close()) }()
		resolved, err := images.Resolve(descriptor)
		if !expected {
			require.Error(t, err)
			return
		}
		require.NoError(t, err)
		require.NoError(t, resolved.Close())
	}

	staged := run("stage", "--descriptor", oldDescriptor, "--asset", oldDigest+"="+oldArchive)
	require.Equal(t, false, staged["approved"])
	checkResolved(oldDescriptor, false)
	approved := run("approve", "--descriptor", oldDescriptor)
	require.Equal(t, false, approved["runtime_certified"])
	oldID := approved["approval"].(string)
	checkResolved(oldDescriptor, true)
	updated := run("update", "--previous", oldDescriptor, "--descriptor", newDescriptor, "--asset", newDigest+"="+newArchive)
	require.NotEqual(t, oldID, updated["approval"])
	checkResolved(newDescriptor, true)
	run("prune", "--obsolete", oldID)
	checkResolved(oldDescriptor, false)
	checkResolved(newDescriptor, true)
}
