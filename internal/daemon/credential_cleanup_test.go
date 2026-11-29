package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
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
