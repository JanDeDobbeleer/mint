package flow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

func TestProbeRemovesControllerStorageOnSuccessAndFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failure"}[fail], func(t *testing.T) {
			options := flowOptions(t)
			var calls []string
			options.Runner = normalRunner(t, &calls)
			engine, err := New(t.Context(), options)
			require.NoError(t, err)
			probeErr := errors.New("probe failed")
			err = engine.Probe(t.Context(), func(_ context.Context, request AgentRequest) error {
				require.NoError(t, os.WriteFile(filepath.Join(request.StateDirectory, "private"), []byte("data"), 0o600))
				if fail {
					return probeErr
				}
				return nil
			})
			if fail {
				require.ErrorIs(t, err, probeErr)
			} else {
				require.NoError(t, err)
			}
			entries, err := os.ReadDir(options.StateDirectory)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestProbeRetainsStorageWhenShutdownIsUnverified(t *testing.T) {
	options := flowOptions(t)
	var calls []string
	options.Runner = normalRunner(t, &calls)
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	var path string
	err = engine.Probe(t.Context(), func(_ context.Context, request AgentRequest) error {
		path = request.StateDirectory
		return core.ErrUnverifiedShutdown
	})
	require.ErrorIs(t, err, core.ErrUnverifiedShutdown)
	require.DirExists(t, path)
}
