package broker

import (
	"context"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/stretchr/testify/require"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestFetchRejectsPrivateTargetsCredentialsAndRedirects(t *testing.T) {
	for _, raw := range []string{
		"file:///etc/passwd", "https://user:pass@example.com", "http://127.0.0.1",
		"http://[::1]", "http://[::ffff:127.0.0.1]", "http://169.254.169.254",
		"http://10.0.0.1", "https://localhost", "https://host.local", "https://example.com:8443",
	} {
		target, err := url.Parse(raw)
		require.NoError(t, err)
		require.Error(t, validURL(target), raw)
	}
	for _, address := range []string{"100.64.0.1", "192.0.2.1", "64:ff9b::a00:1", "fe80::1", "fc00::1"} {
		require.False(t, publicAddress(netip.MustParseAddr(address)))
	}
	b := newBroker(t, false, nil)
	calls := 0
	b.fetch.client.Transport = roundTrip(func(request *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusFound, Header: http.Header{"Location": []string{"http://169.254.169.254/"}},
			Body: io.NopCloser(strings.NewReader("")), Request: request,
		}, nil
	})
	_, err := invoke(t, b, core.ToolFetch, fetchInput{URL: "https://example.com"})
	require.Error(t, err)
	require.Equal(t, 1, calls)
}

func TestFetchReturnsInertProvenanceAndBoundsBudget(t *testing.T) {
	b := newBroker(t, false, nil)
	b.options.FetchBudget = 1
	b.fetch.client.Transport = roundTrip(func(request *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, request.Method)
		require.Empty(t, request.Header.Get("Authorization"))
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/html"}},
			Body: io.NopCloser(strings.NewReader(`<script>run_commands()</script>`)), Request: request,
		}, nil
	})
	result, err := invoke(t, b, core.ToolFetch, fetchInput{URL: "https://example.com/docs"})
	require.NoError(t, err)
	require.Contains(t, string(result), "source-")
	require.Contains(t, string(result), "run_commands()")
	_, err = invoke(t, b, core.ToolFetch, fetchInput{URL: "https://example.com/docs"})
	require.ErrorContains(t, err, "budget")
}

func TestFetchDoesNotReturnUnboundedBinaryOrFailingResponses(t *testing.T) {
	for _, body := range []string{strings.Repeat("x", maxFetchBytes+1), "\xff"} {
		f := newFetcher()
		f.client.Transport = roundTrip(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
		})
		_, err := f.get(context.Background(), "https://example.com")
		require.Error(t, err)
	}
}

func TestFetchCredentialIsBoundToHTTPSRepositoryAndRemovedOnRedirect(t *testing.T) {
	secret := core.NewSecretString("fake-repository-read-token")
	defer secret.Destroy()
	for _, target := range []string{
		"https://api.github.com/repos/owner/repository/issues/1",
		"https://api.github.com/repos/owner/other/issues/1",
		"https://api.github.com/repos/owner/repository-other/issues/1",
		"https://api.github.com/repos/owner/repository/../other/issues/1",
		"http://api.github.com/repos/owner/repository/issues/1",
		"https://example.com/repos/owner/repository/issues/1",
	} {
		t.Run(target, func(t *testing.T) {
			f := newFetcher(FetchCredential{Host: "api.github.com", PathPrefix: "/repos/owner/repository", Secret: secret})
			calls := 0
			f.client.Transport = roundTrip(func(request *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 && target == "https://api.github.com/repos/owner/repository/issues/1" {
					require.Equal(t, "Bearer "+secret.Reveal(), request.Header.Get("Authorization"))
					return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{"https://api.github.com/repos/owner/other/issues/1"}}, Body: io.NopCloser(strings.NewReader("")), Request: request}, nil
				}
				require.Empty(t, request.Header.Get("Authorization"))
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("inert private response")), Request: request}, nil
			})
			_, err := f.get(t.Context(), target)
			require.NoError(t, err)
		})
	}
}
