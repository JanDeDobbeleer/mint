package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/journal/journaltest"
	"github.com/JanDeDobbeleer/mint/internal/source"
)

func TestCredentialCleanupFailureStopsSourceRetry(t *testing.T) {
	api := journaltest.New(t)
	api.SetHook(func(context.Context, string, string, any) (*githubapi.Response, error, bool) {
		return nil, errors.Join(core.ErrRateLimited{RetryAfter: time.Second}, githubapi.CredentialCleanupError{}), true
	})
	reader, err := source.NewGitHub(api, "acme/mint", 1)
	require.NoError(t, err)
	worker := Workflows{options: WorkflowOptions{Bindings: map[string]ProjectBinding{"example": {Source: reader}}}}
	job := Job{Project: "example", Event: core.Event{Source: "github", Verified: true,
		Thread: core.ThreadRef{Source: "github", Key: "3"}}}
	state, err := worker.Run(t.Context(), job)
	require.Error(t, err)
	require.Equal(t, "attention", state)
}

func TestSourceRetryRequiresTransientFailure(t *testing.T) {
	for _, tc := range []struct {
		err   error
		name  string
		state string
	}{
		{err: githubapi.APIError{Status: 503}, name: "unavailable", state: "retry"},
		{err: journal.ErrLease, name: "lease race", state: "retry"},
		{err: errors.New("invalid source"), name: "invalid", state: "attention"},
		{err: errors.Join(journal.ErrCommitted, core.ErrRateLimited{RetryAfter: time.Second}), name: "ambiguous write", state: "attention"},
		{err: errors.Join(journal.ErrConflict, core.ErrRateLimited{RetryAfter: time.Second}), name: "conflicting history", state: "attention"},
		{err: errors.Join(journal.ErrLease, githubapi.CredentialCleanupError{}), name: "lease and cleanup failure", state: "attention"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.state, recoveryFailureState(tc.err))
		})
	}
}

func TestInvalidSourceThreadRequiresAttention(t *testing.T) {
	api := journaltest.New(t)
	api.SetHook(func(context.Context, string, string, any) (*githubapi.Response, error, bool) {
		return journaltest.JSON(200, map[string]any{"number": 4}), nil, true
	})
	reader, err := source.NewGitHub(api, "acme/mint", 1)
	require.NoError(t, err)
	worker := Workflows{options: WorkflowOptions{Bindings: map[string]ProjectBinding{"example": {Source: reader}}}}
	job := Job{Project: "example", Event: core.Event{Source: "github", Verified: true,
		Thread: core.ThreadRef{Source: "github", Key: "3"}}}
	result, err := worker.Run(t.Context(), job)
	require.ErrorContains(t, err, "identity does not match")
	require.Equal(t, "attention", result)
}
