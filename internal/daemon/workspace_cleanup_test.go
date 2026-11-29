package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/cleanup"
	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/journal/journaltest"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/source"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

func TestStageFilesReportsCleanupFailure(t *testing.T) {
	cleanupErr := errors.New("cleanup denied")
	var allocated string
	path, err := stageFilesWithCleanup(map[string]source.File{"../invalid": {}}, func(directory string) error {
		allocated = directory
		return cleanupErr
	}, nil)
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
	}, nil)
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
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "mint.example.yaml"))
	require.NoError(t, err)
	cfg, err := config.Parse(data, "mint.yaml", config.Options{Daemon: true})
	require.NoError(t, err)
	if runtimeFailure {
		graph := cfg.Flows["issue-to-pr"]
		stage := graph.Stages["analyze"]
		stage.Agent = "coder"
		graph.Stages["analyze"] = stage
		cfg.Flows["issue-to-pr"] = graph
	}
	api := journaltest.New(t)
	reader, err := source.NewGitHub(api, "acme/mint", 1)
	require.NoError(t, err)
	key := core.NewSecretString("cleanup-test-signing-key")
	defer key.Destroy()
	log, err := journal.New(api, "acme/mint", state.Author{UserID: 42, AppID: 99}, key, "owner")
	require.NoError(t, err)
	defer log.Close()
	snapshot, err := reader.DefaultSnapshot(t.Context())
	require.NoError(t, err)
	digest := strings.Repeat("c", 64)
	trigger := scheduledJob("example", "issue-to-pr", "2026-01-01T00:00:00Z")
	_, err = log.ClaimScheduled(t.Context(), trigger.Run, snapshot.Head, trigger.Flow, digest, trigger.Event.Body)
	require.NoError(t, err)
	var workspace string
	controllerRoot := t.TempDir()
	var executor rt.Executor = &offlineExecutor{}
	if runtimeFailure {
		executor = uncertainExecutor{}
	}
	worker := Workflows{options: WorkflowOptions{
		Bindings: map[string]ProjectBinding{"example": {Source: reader, Journal: log, API: api}},
		Config:   cfg, ConfigDigest: digest, Owner: "owner", Signing: key, StateDirectory: controllerRoot,
		Executor: executor,
		Runner: workflowRunner(func(ctx context.Context, request flow.AgentRequest) (*a2a.Message, error) {
			workspace = request.Broker.Workspace()
			if runtimeFailure {
				body, err := json.Marshal(map[string]any{"command": "go", "directory": ".", "revision": request.Broker.Revision()})
				require.NoError(t, err)
				_, err = request.Broker.Invoke(ctx, core.ToolExec, body)
				require.Error(t, err)
				return nil, errors.New("agent received failed execution")
			}
			return nil, core.ErrUnverifiedShutdown
		}),
	}}
	if goruntime.GOOS == "windows" {
		manager, err := cleanup.New(controllerRoot, os.TempDir(), []byte(strings.Repeat("x", 32)))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, manager.Close()) })
		worker.options.Cleanup = manager
	}
	status, err := worker.Run(t.Context(), trigger)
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
	entries, err := os.ReadDir(controllerRoot)
	require.NoError(t, err)
	var controller string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "controller-") {
			controller = filepath.Join(controllerRoot, entry.Name())
		}
	}
	require.NotEmpty(t, controller)
	require.DirExists(t, controller)
	if worker.options.Cleanup != nil {
		require.NoError(t, worker.options.Cleanup.Sweep())
		require.DirExists(t, workspace)
		require.DirExists(t, controller)
		ledger, err := os.ReadDir(filepath.Join(controllerRoot, "cleanup-ledger-v2"))
		require.NoError(t, err)
		require.Len(t, ledger, 2)
		for _, entry := range ledger {
			require.True(t, strings.HasSuffix(entry.Name(), ".active"))
		}
	}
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
