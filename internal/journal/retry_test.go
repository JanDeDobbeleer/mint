package journal

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

type failingAPI struct{ err error }

func (f failingAPI) Request(context.Context, string, string, any) (*githubapi.Response, error) {
	return nil, f.err
}

type failedCleanupAPI struct{}

func (failedCleanupAPI) Request(context.Context, string, string, any) (*githubapi.Response, error) {
	return &githubapi.Response{Status: http.StatusNotFound}, githubapi.CredentialCleanupError{}
}

func TestNotFoundDoesNotHideCredentialCleanupFailure(t *testing.T) {
	key := core.NewSecretString("journal-test-key")
	defer key.Destroy()
	log, err := New(failedCleanupAPI{}, "owner/repo", state.Author{UserID: 1}, key, "owner")
	require.NoError(t, err)
	defer log.Close()
	_, err = log.Load(t.Context(), strings.Repeat("a", 32), 1, strings.Repeat("b", 64))
	require.ErrorIs(t, err, ErrRemote)
	require.NotErrorIs(t, err, ErrNotFound)
	_, retryable := core.RetryDelay(err)
	require.False(t, retryable)
}

func TestJournalPreservesRetryClassificationWithoutLeakingRemoteErrors(t *testing.T) {
	for _, tc := range []struct {
		err       error
		name      string
		retryable bool
	}{
		{name: "rate limited", err: core.ErrRateLimited{RetryAfter: 2 * time.Minute}, retryable: true},
		{name: "unavailable", err: githubapi.APIError{Status: 503}, retryable: true},
		{name: "cleanup failed", err: errors.Join(githubapi.RequestError{}, githubapi.CredentialCleanupError{})},
		{name: "unknown", err: errors.New("sensitive remote detail")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := core.NewSecretString("journal-test-key")
			defer key.Destroy()
			log, err := New(failingAPI{err: tc.err}, "owner/repo", state.Author{UserID: 1}, key, "owner")
			require.NoError(t, err)
			defer log.Close()
			_, err = log.Load(t.Context(), strings.Repeat("a", 32), 1, strings.Repeat("b", 64))
			require.ErrorIs(t, err, ErrRemote)
			_, retryable := core.RetryDelay(err)
			require.Equal(t, tc.retryable, retryable)
			require.NotContains(t, err.Error(), "sensitive remote detail")
		})
	}
}
