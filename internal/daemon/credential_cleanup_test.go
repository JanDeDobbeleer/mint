package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/a2aproject/a2a-go/v2/a2a"
)

func unusedRunner() workflowRunner {
	return func(context.Context, flow.AgentRequest) (*a2a.Message, error) { return nil, errors.New("must not run") }
}

func TestCredentialCleanupFailureStopsSourceRetry(t *testing.T) {
	h := newHarness(t)
	h.git.SetHook(func(context.Context, string, string, any) (*githubapi.Response, error, bool) {
		return nil, errors.Join(core.ErrRateLimited{RetryAfter: time.Second}, githubapi.CredentialCleanupError{}), true
	})
	state, err := h.workflows(&offlineExecutor{}, unusedRunner()).Run(t.Context(), h.job())
	require.Error(t, err)
	require.Equal(t, "attention", state, "a rate limit that also failed credential cleanup is never retried automatically")
}

func TestInvalidSourceThreadRequiresAttention(t *testing.T) {
	h := newHarness(t)
	h.git.SetHook(func(context.Context, string, string, any) (*githubapi.Response, error, bool) {
		return githubtestJSON(map[string]any{"number": 4}), nil, true
	})
	result, err := h.workflows(&offlineExecutor{}, unusedRunner()).Run(t.Context(), h.job())
	require.ErrorContains(t, err, "identity does not match")
	require.Equal(t, "attention", result)
}
