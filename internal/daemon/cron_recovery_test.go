package daemon

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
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
