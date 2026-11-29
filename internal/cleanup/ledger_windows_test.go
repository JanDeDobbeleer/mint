//go:build windows

package cleanup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func testManager(t *testing.T) (*Manager, string, string, []byte) {
	t.Helper()
	stateDir, tempDir := t.TempDir(), t.TempDir()
	key := bytes.Repeat([]byte{0x42}, 32)
	m, err := New(stateDir, tempDir, key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	return m, stateDir, tempDir, key
}

func TestSweepReclaimsOnlySignedQuiescentResources(t *testing.T) {
	m, stateDir, tempDir, key := testManager(t)
	active, err := os.MkdirTemp(tempDir, "mint-workspace-")
	require.NoError(t, err)
	_, err = m.Begin(active, "workspace")
	require.NoError(t, err)
	ready, err := os.MkdirTemp(stateDir, "controller-")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(ready, "file"), []byte("data"), 0o600))
	entry, err := m.Begin(ready, "controller")
	require.NoError(t, err)
	r := entry.record
	r.Phase = "ready"
	require.NoError(t, m.write(r.Token+".ready", r))
	require.NoError(t, m.Close())

	restarted, err := New(stateDir, tempDir, key)
	require.NoError(t, err)
	defer func() { _ = restarted.Close() }()
	require.NoError(t, restarted.Sweep())
	require.DirExists(t, active)
	_, err = os.Stat(ready)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestSweepRejectsChangedDirectoryAndForgedRecords(t *testing.T) {
	m, stateDir, _, _ := testManager(t)
	target, err := os.MkdirTemp(stateDir, "controller-")
	require.NoError(t, err)
	entry, err := m.Begin(target, "controller")
	require.NoError(t, err)
	original := target + "-original"
	require.NoError(t, os.Rename(target, original))
	require.NoError(t, os.Mkdir(target, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(target, "keep"), []byte("keep"), 0o600))
	require.ErrorContains(t, m.Finish(entry), "identity changed")
	require.FileExists(t, filepath.Join(target, "keep"))
	forged := bytes.Repeat([]byte("a"), 32)
	require.NoError(t, m.root.WriteFile(string(forged)+".ready", []byte(`{"record":{},"mac":"fake"}`), 0o600))
	err = m.Sweep()
	require.Error(t, err)
	require.FileExists(t, filepath.Join(target, "keep"))
}

func TestFinishRemovesOwnedDirectory(t *testing.T) {
	m, _, tempDir, _ := testManager(t)
	target, err := os.MkdirTemp(tempDir, "mint-workspace-")
	require.NoError(t, err)
	entry, err := m.Begin(target, "workspace")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(target, "file"), []byte("data"), 0o600))
	require.NoError(t, m.Finish(entry))
	_, err = os.Stat(target)
	require.True(t, errors.Is(err, os.ErrNotExist), "owned directory remains: %v", err)
}

func TestBusyCollectorLeavesReadyResourceForLater(t *testing.T) {
	m, _, tempDir, _ := testManager(t)
	target, err := os.MkdirTemp(tempDir, "mint-workspace-")
	require.NoError(t, err)
	entry, err := m.Begin(target, "workspace")
	require.NoError(t, err)
	unlock, err := lockEntry(m.root, "sweep.lock")
	require.NoError(t, err)
	require.NoError(t, m.Finish(entry))
	require.DirExists(t, target)
	unlock()
	require.NoError(t, m.Sweep())
	_, err = os.Stat(target)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestConcurrentSweeps(t *testing.T) {
	m, stateDir, tempDir, key := testManager(t)
	other, err := New(stateDir, tempDir, key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	target, err := os.MkdirTemp(tempDir, "mint-workspace-")
	require.NoError(t, err)
	entry, err := m.Begin(target, "workspace")
	require.NoError(t, err)
	r := entry.record
	r.Phase = "ready"
	require.NoError(t, m.write(r.Token+".ready", r))
	var group sync.WaitGroup
	errs := make(chan error, 2)
	for _, manager := range []*Manager{m, other} {
		group.Go(func() { errs <- manager.Sweep() })
	}
	group.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.NoError(t, m.Sweep())
	_, err = os.Stat(target)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestSweepRejectsReplacedDirectorySymlink(t *testing.T) {
	m, stateDir, _, _ := testManager(t)
	target, err := os.MkdirTemp(stateDir, "controller-")
	require.NoError(t, err)
	entry, err := m.Begin(target, "controller")
	require.NoError(t, err)
	other := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(other, "keep"), []byte("keep"), 0o600))
	require.NoError(t, os.Rename(target, target+"-original"))
	if err := os.Symlink(other, target); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	require.Error(t, m.Finish(entry))
	require.FileExists(t, filepath.Join(other, "keep"))
}
