package githubapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

func TestRequestClassifiesTransientFailuresWithoutLeakingDetails(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		transient bool
	}{
		{name: "server unavailable", status: http.StatusServiceUnavailable, transient: true},
		{name: "permission denied", status: http.StatusForbidden},
		{name: "connection lost", transient: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(tc.status)
			}))
			defer server.Close()
			client := newTestClient(t, server, "", "opaque-token", 1)
			_, err := client.Request(t.Context(), http.MethodGet, "/repos/owner/repo", nil)
			require.Error(t, err)
			_, retryable := core.RetryDelay(err)
			require.Equal(t, tc.transient, retryable)
			require.NotContains(t, err.Error(), "opaque-token")
		})
	}
}
