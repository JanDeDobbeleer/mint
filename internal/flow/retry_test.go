package flow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
)

type failingWaiter struct{ err error }

func (f failingWaiter) Preflight(context.Context, ActionRequest) error { return nil }
func (f failingWaiter) Ready(context.Context, ActionRequest) (bool, error) {
	return false, f.err
}

func TestDurableWaitRetriesTransientErrorsWithoutExhaustingAttempts(t *testing.T) {
	options := flowOptions(t)
	options.Config.Flows["local"] = config.Flow{Stages: map[string]config.Stage{"approve": {Wait: "approval"}}}
	options.Run = strings.Repeat("a", 32)
	options.Durable = true
	options.Waiter = failingWaiter{err: core.ErrRateLimited{RetryAfter: 2 * time.Minute}}
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.ErrorIs(t, err, ErrRetry)
	delay, retryable := core.RetryDelay(err)
	require.True(t, retryable)
	require.Equal(t, 2*time.Minute, delay)
	require.Equal(t, a2a.TaskStateInputRequired, result.Task.Status.State)
	require.Zero(t, result.Attempts["approve"])
	require.NotNil(t, result.RetryAt)

	replay, err := engine.ReplaySnapshot()
	require.NoError(t, err)
	digest, err := WorkspaceDigest(options.Workspace)
	require.NoError(t, err)
	key := core.NewSecretString("retry-checkpoint-test")
	defer key.Destroy()
	encoded, err := EncodeCheckpoint(Checkpoint{Result: result, Replay: replay,
		WorkspaceDigest: digest, ConfigDigest: "config"}, key)
	require.NoError(t, err)
	options.Resume, err = DecodeCheckpoint(encoded, key, "config")
	require.NoError(t, err)
	options.Waiter = waitFixture(true)
	engine, err = New(t.Context(), options)
	require.NoError(t, err)
	_, err = engine.Run(t.Context())
	require.ErrorIs(t, err, ErrRetry)
	past := time.Now().Add(-time.Second)
	options.Resume.Result.RetryAt = &past
	engine, err = New(t.Context(), options)
	require.NoError(t, err)
	result, err = engine.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, a2a.TaskStateCompleted, result.Task.Status.State)
}

func TestDurableWaitDoesNotRetryCredentialCleanupFailure(t *testing.T) {
	options := flowOptions(t)
	options.Config.Flows["local"] = config.Flow{Stages: map[string]config.Stage{"approve": {Wait: "approval"}}}
	options.Run = strings.Repeat("a", 32)
	options.Durable = true
	options.Waiter = failingWaiter{err: errors.Join(core.ErrRateLimited{RetryAfter: time.Second}, githubapi.CredentialCleanupError{})}
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrRetry)
	require.Equal(t, a2a.TaskStateFailed, result.Task.Status.State)
}

func TestRetryReusesInterruptedAttemptWhenParkingCannotBeSaved(t *testing.T) {
	options := flowOptions(t)
	options.Config.Flows["local"] = config.Flow{Stages: map[string]config.Stage{"approve": {Wait: "approval"}}}
	options.Run = strings.Repeat("a", 32)
	options.Durable = true
	options.Waiter = failingWaiter{err: core.ErrRateLimited{RetryAfter: time.Second}}
	var saved Result
	options.Checkpoint = func(result *Result) error {
		if result.Task.Status.State == a2a.TaskStateInputRequired {
			return errors.New("journal temporarily unavailable")
		}
		data, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return json.Unmarshal(data, &saved)
	}
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	_, err = engine.Run(t.Context())
	require.Error(t, err)
	require.Equal(t, 1, saved.Attempts["approve"])
	replay, err := engine.ReplaySnapshot()
	require.NoError(t, err)
	digest, err := WorkspaceDigest(options.Workspace)
	require.NoError(t, err)
	options.Resume = &Checkpoint{Result: &saved, Replay: replay, WorkspaceDigest: digest}
	options.Checkpoint = nil
	options.Waiter = waitFixture(true)
	engine, err = New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, result.Attempts["approve"])
}
