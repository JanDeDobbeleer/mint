package daemon

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/source"
)

func TestStageFilesReportsCleanupFailure(t *testing.T) {
	cleanupErr := errors.New("cleanup denied")
	var allocated string
	path, err := stageFilesWithCleanup(map[string]source.File{"../invalid": {}}, func(directory string) error {
		allocated = directory
		return cleanupErr
	})
	t.Cleanup(func() {
		if allocated != "" {
			require.NoError(t, os.RemoveAll(allocated))
		}
	})
	require.Empty(t, path)
	require.ErrorIs(t, err, errWorkspaceCleanup)
	require.ErrorIs(t, err, cleanupErr)
	require.ErrorContains(t, err, "unsafe")
	require.ErrorContains(t, err, allocated)
}

func TestStageFilesRemovesIncompleteWorkspace(t *testing.T) {
	var allocated string
	path, err := stageFilesWithCleanup(map[string]source.File{"../invalid": {}}, func(directory string) error {
		allocated = directory
		return os.RemoveAll(directory)
	})
	require.Empty(t, path)
	require.ErrorContains(t, err, "unsafe")
	require.NotErrorIs(t, err, errWorkspaceCleanup)
	_, statErr := os.Stat(allocated)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}
