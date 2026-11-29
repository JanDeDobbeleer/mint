package flow

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
)

func TestSignedResumePreservesRunIdentityAndRejectsReplays(t *testing.T) {
	options := flowOptions(t)
	options.Start = "implement"
	options.Runner = runnerFunc(func(_ context.Context, request AgentRequest) (*a2a.Message, error) {
		return finishPayload(t, request, handoff.Payload{
			SchemaVersion: handoff.SchemaVersion, Kind: handoff.KindContextRequest, Summary: "Stage a dependency first.",
			Requests: []handoff.ContextRequest{{Source: "dependency:module", Reason: "Missing offline dependency."}},
		})
	})
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.ErrorIs(t, err, ErrInputRequired)
	snapshot, err := engine.ReplaySnapshot()
	require.NoError(t, err)
	digest, err := WorkspaceDigest(options.Workspace)
	require.NoError(t, err)
	key := core.NewSecretString("fake-signing-key")
	defer key.Destroy()
	data, err := EncodeCheckpoint(Checkpoint{
		Result: result, Replay: snapshot, ConfigDigest: "config", WorkspaceDigest: digest,
	}, key)
	require.NoError(t, err)
	checkpoint, err := DecodeCheckpoint(data, key, "config")
	require.NoError(t, err)
	for name, change := range map[string]func(*Checkpoint){
		"negative attempts": func(c *Checkpoint) { c.Result.Attempts["implement"] = -1 },
		"sequence rewind":   func(c *Checkpoint) { c.Result.Sequence = 0 },
		"forged history":    func(c *Checkpoint) { c.Result.Task.History = nil },
		"negative retries":  func(c *Checkpoint) { c.Result.Retries["verify"] = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			c, err := DecodeCheckpoint(data, key, "config")
			require.NoError(t, err)
			change(c)
			invalid := options
			invalid.Resume = c
			_, err = New(t.Context(), invalid)
			require.Error(t, err)
		})
	}
	calls := []string{}
	options.Runner = normalRunner(t, &calls)
	options.Resume = checkpoint
	resumed, err := New(t.Context(), options)
	require.NoError(t, err)
	old := checkpoint.Result.Steps[0]
	_, err = resumed.validator.Accept(old.Message, old.Binding, old.Artifacts)
	require.ErrorIs(t, err, handoff.ErrReplay)
	continued, err := resumed.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, result.Run, continued.Run)
	require.Equal(t, a2a.TaskStateCompleted, continued.Task.Status.State)
	require.Greater(t, continued.Sequence, result.Sequence)
	require.Equal(t, 2, continued.Steps[1].Attempt)
}

func TestCheckpointRejectsTamperingWrongConfigAndChangedWorkspace(t *testing.T) {
	options := flowOptions(t)
	key := core.NewSecretString("fake-key")
	defer key.Destroy()
	digest, err := WorkspaceDigest(options.Workspace)
	require.NoError(t, err)
	payload := Checkpoint{
		Result: &Result{
			Run: "run", Stage: "implement", Workspace: options.Workspace, Project: "example", Flow: "local",
			Task: &a2a.Task{ID: "run", ContextID: "context", Status: a2a.TaskStatus{State: a2a.TaskStateInputRequired}},
		},
		ConfigDigest: "config", WorkspaceDigest: digest,
	}
	data, err := EncodeCheckpoint(payload, key)
	require.NoError(t, err)
	_, err = DecodeCheckpoint(data, key, "other-config")
	require.Error(t, err)
	tampered := bytes.Replace(data, []byte(`"configDigest":"config"`), []byte(`"configDigest":"changed"`), 1)
	_, err = DecodeCheckpoint(tampered, key, "config")
	require.Error(t, err)
	options.Resume = &payload
	require.NoError(t, os.WriteFile(filepath.Join(options.Workspace, "source.txt"), []byte("changed"), 0o600))
	_, err = New(t.Context(), options)
	require.Error(t, err)
}
