package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/journal/journaltest"
	"github.com/JanDeDobbeleer/mint/internal/source"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

func TestScheduledClaimWithoutCheckpointRequiresAttention(t *testing.T) {
	api := journaltest.New(t)
	reader, err := source.NewGitHub(api, "acme/mint", 1)
	require.NoError(t, err)
	key := core.NewSecretString("cron-test-signing-key")
	defer key.Destroy()
	log, err := journal.New(api, "acme/mint", state.Author{UserID: 42, AppID: 99}, key, "owner")
	require.NoError(t, err)
	defer log.Close()
	snapshot, err := reader.DefaultSnapshot(t.Context())
	require.NoError(t, err)
	digest := strings.Repeat("c", 64)
	run := journal.RunKey("scheduled-task")
	_, err = log.Claim(t.Context(), run, snapshot.Head, 0, "flow", digest)
	require.NoError(t, err)
	worker := Workflows{options: WorkflowOptions{Bindings: map[string]ProjectBinding{"project": {Source: reader, Journal: log}},
		Config: &config.Config{}, ConfigDigest: digest, Owner: "owner"}}
	status, err := worker.Run(t.Context(), Job{Run: run, Project: "project", Flow: "flow",
		Event: core.Event{ID: "reconcile:" + run, Source: "cron", Verified: true}})
	require.ErrorContains(t, err, "lost its trigger")
	require.Equal(t, "attention", status)
}

func TestScheduledClaimRecoversOriginalTriggerBeforeFirstCheckpoint(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "mint.example.yaml"))
	require.NoError(t, err)
	cfg, err := config.Parse(data, "mint.yaml", config.Options{Daemon: true})
	require.NoError(t, err)
	api := journaltest.New(t)
	reader, err := source.NewGitHub(api, "acme/mint", 1)
	require.NoError(t, err)
	key := core.NewSecretString("cron-test-signing-key")
	defer key.Destroy()
	log, err := journal.New(api, "acme/mint", state.Author{UserID: 42, AppID: 99}, key, "owner")
	require.NoError(t, err)
	defer log.Close()
	snapshot, err := reader.DefaultSnapshot(t.Context())
	require.NoError(t, err)
	digest := strings.Repeat("c", 64)
	trigger := scheduledJob("example", "issue-to-pr", "2026-01-01T01:00:00+01:00")
	_, err = log.ClaimScheduled(t.Context(), trigger.Run, snapshot.Head, trigger.Flow, digest, trigger.Event.Body)
	require.NoError(t, err)
	var prompts []string
	worker := Workflows{options: WorkflowOptions{
		Bindings: map[string]ProjectBinding{"example": {Source: reader, Journal: log, API: api}},
		Config:   cfg, ConfigDigest: digest, Owner: "owner", Signing: key, StateDirectory: t.TempDir(),
		Executor: &offlineExecutor{},
		Runner: workflowRunner(func(_ context.Context, request flow.AgentRequest) (*a2a.Message, error) {
			prompts = append(prompts, request.Prompt)
			return nil, errors.New("stop after verifying recovered input")
		}),
	}}
	_, _ = worker.Run(t.Context(), Job{Run: trigger.Run, Project: trigger.Project, Flow: trigger.Flow,
		Event: core.Event{ID: "reconcile:" + trigger.Run, Source: "cron", Verified: true}})
	require.NotEmpty(t, prompts)
	require.Contains(t, prompts[0], trigger.Event.Body)
	require.Contains(t, prompts[0], trigger.Event.ID)
	require.Contains(t, prompts[0], `"trust":"maintainer"`)
}

func TestScheduledClaimRejectsTriggerForDifferentRun(t *testing.T) {
	api := journaltest.New(t)
	reader, err := source.NewGitHub(api, "acme/mint", 1)
	require.NoError(t, err)
	key := core.NewSecretString("cron-test-signing-key")
	defer key.Destroy()
	log, err := journal.New(api, "acme/mint", state.Author{UserID: 42, AppID: 99}, key, "owner")
	require.NoError(t, err)
	defer log.Close()
	snapshot, err := reader.DefaultSnapshot(t.Context())
	require.NoError(t, err)
	digest := strings.Repeat("c", 64)
	run := journal.RunKey("different-trigger")
	_, err = log.ClaimScheduled(t.Context(), run, snapshot.Head, "flow", digest, "2026-01-01T00:00:00Z")
	require.NoError(t, err)
	worker := Workflows{options: WorkflowOptions{Bindings: map[string]ProjectBinding{"project": {Source: reader, Journal: log}},
		Config: &config.Config{}, ConfigDigest: digest, Owner: "owner"}}
	status, err := worker.Run(t.Context(), Job{Run: run, Project: "project", Flow: "flow",
		Event: core.Event{ID: "reconcile:" + run, Source: "cron", Verified: true}})
	require.ErrorContains(t, err, "does not match")
	require.Equal(t, "attention", status)
}
