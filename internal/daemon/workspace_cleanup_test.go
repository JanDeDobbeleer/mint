package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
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

func TestWorkflowRetainsResourcesWhenControllerShutdownIsUnverified(t *testing.T) {
	testWorkflowRetainsResources(t, false)
}

func TestWorkflowRetainsResourcesWhenExecutorShutdownIsUnverified(t *testing.T) {
	testWorkflowRetainsResources(t, true)
}

func testWorkflowRetainsResources(t *testing.T, runtimeFailure bool) {
	t.Helper()
	h := newHarness(t)
	if runtimeFailure {
		graph := h.cfg.Flows["issue-to-pr"]
		stage := graph.Stages["analyze"]
		stage.Agent = "coder"
		graph.Stages["analyze"] = stage
		h.cfg.Flows["issue-to-pr"] = graph
	}
	var workspace string
	var executor rt.Executor = &offlineExecutor{}
	if runtimeFailure {
		executor = uncertainExecutor{}
	}
	worker := h.workflows(executor, workflowRunner(func(ctx context.Context, request flow.AgentRequest) (*a2a.Message, error) {
		workspace = request.Broker.Workspace()
		if runtimeFailure {
			body, err := json.Marshal(map[string]any{"command": "go", "directory": ".", "revision": request.Broker.Revision()})
			require.NoError(t, err)
			_, err = request.Broker.Invoke(ctx, core.ToolExec, body)
			require.Error(t, err)
			return nil, errors.New("agent received failed execution")
		}
		return nil, core.ErrUnverifiedShutdown
	}))
	status, err := worker.Run(t.Context(), h.job())
	t.Cleanup(func() {
		if workspace != "" {
			require.NoError(t, os.RemoveAll(workspace))
		}
	})
	require.Equal(t, "attention", status)
	require.ErrorIs(t, err, core.ErrUnverifiedShutdown)
	require.NotEmpty(t, workspace)
	require.DirExists(t, workspace)
	require.ErrorContains(t, err, workspace)
	entries, err := os.ReadDir(worker.options.StateDirectory)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.DirExists(t, filepath.Join(worker.options.StateDirectory, entries[0].Name()))
	require.Contains(t, h.comment(1), "with an error", "an unverified shutdown is reported on the thread")
}

type uncertainExecutor struct{}

func (uncertainExecutor) Name() string                                          { return "uncertain" }
func (uncertainExecutor) Preflight(context.Context, core.ExecutionPolicy) error { return nil }
func (uncertainExecutor) Exec(context.Context, rt.ExecRequest) (rt.ExecResult, error) {
	return rt.ExecResult{}, core.ErrUnverifiedShutdown
}

func TestExecutorShutdownFailureCancelsWorkflow(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var uncertain atomic.Bool
	executor := trackedExecutor{Executor: uncertainExecutor{}, cancel: cancel, uncertain: &uncertain}
	_, err := executor.Exec(ctx, rt.ExecRequest{})
	require.ErrorIs(t, err, core.ErrUnverifiedShutdown)
	require.True(t, uncertain.Load())
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}
