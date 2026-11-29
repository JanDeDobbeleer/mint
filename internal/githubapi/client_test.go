package githubapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

func newTestClient(t *testing.T, server *httptest.Server, directory, token string, generation uint64) *Client {
	t.Helper()
	secret := core.NewSecretString(token)
	key := core.NewSecretString(strings.Repeat("k", 32))
	defer secret.Destroy()
	defer key.Destroy()
	client, err := New("owner/repo", secret, generation, directory, key)
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestPersistedAuthenticatedConditionalReads(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer opaque-token" || r.Header.Get("X-GitHub-Api-Version") != "2026-03-10" {
			t.Error("conditional request lost its authentication or version")
		}
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4999")
		w.Header().Set("X-RateLimit-Used", "1")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		if count.Add(1) > 1 {
			if r.Header.Get("If-None-Match") != `W/"first"` {
				t.Error("persisted ETag was not used after restart")
			}
			w.Header().Set("X-Poll-Interval", "90")
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `W/"first"`)
		w.Header().Set("Link", "<http://"+r.Host+`/repos/owner/repo/issues/comments?since=2026-11-29&page=2>; rel="next"`)
		w.Header().Set("X-Poll-Interval", "60")
		_, _ = fmt.Fprint(w, `[{"body":"private issue text"}]`)
	}))
	defer server.Close()
	directory := t.TempDir()
	target := "/repos/owner/repo/issues/comments?since=2026-11-29"
	client := newTestClient(t, server, directory, "opaque-token", 7)
	first, err := client.Request(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(directory)
	if len(files) != 1 {
		t.Fatal("cache transaction was not persisted or left scratch files")
	}
	data, err := os.ReadFile(filepath.Join(directory, files[0].Name()))
	if err != nil || bytes.Contains(data, []byte("private issue text")) || bytes.Contains(data, []byte("opaque-token")) {
		t.Fatal("cache contains plaintext private content or token")
	}
	reopened := newTestClient(t, server, directory, "opaque-token", 7)
	second, err := reopened.Request(t.Context(), http.MethodGet, target, nil)
	if err != nil || !second.NotModified || !bytes.Equal(first.Body, second.Body) ||
		second.Next != first.Next || second.PollAfter != 90*time.Second {
		t.Fatal("304 lost its cached body, pagination or poll interval")
	}
	metrics := reopened.Metrics()
	if !metrics.RateKnown || metrics.Limit != 5000 || metrics.Remaining != 4999 || metrics.Used != 1 ||
		metrics.Requests != 1 || metrics.NotModified != 1 || metrics.Generation != 7 {
		t.Fatal("rate-limit metrics are not bound to this token generation")
	}
}

func TestCacheTokenGenerationTamperAndURLBinding(t *testing.T) {
	var conditional atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conditional.Store(r.Header.Get("If-None-Match") != "")
		w.Header().Set("ETag", `"tag"`)
		_, _ = fmt.Fprint(w, `{"body":"private"}`)
	}))
	defer server.Close()
	directory := t.TempDir()
	target := "/repos/owner/repo/pulls"
	client := newTestClient(t, server, directory, "token-one", 1)
	if _, err := client.Request(t.Context(), http.MethodGet, target, nil); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		token      string
		target     string
		generation uint64
	}{{"token-one", target, 2}, {"token-two", target, 1}, {"token-one", target + "?page=2", 1}} {
		other := newTestClient(t, server, directory, spec.token, spec.generation)
		if _, err := other.Request(t.Context(), http.MethodGet, spec.target, nil); err != nil || conditional.Load() {
			t.Fatal("ETag crossed a token identity, generation or URL")
		}
	}
	address, _ := client.scopedURL(target)
	name := client.cacheName(address)
	data, err := os.ReadFile(filepath.Join(directory, name))
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 1
	if err := os.WriteFile(filepath.Join(directory, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Request(t.Context(), http.MethodGet, target, nil); err != nil || conditional.Load() {
		t.Fatal("tampered cache was trusted instead of fetched unconditionally")
	}
}

func TestScopeRedirectAndMalformedResponses(t *testing.T) {
	var count atomic.Int32
	var redirects atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirects.Add(1)
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer external.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		switch r.URL.Query().Get("kind") {
		case "redirect":
			http.Redirect(w, r, external.URL, http.StatusTemporaryRedirect)
		case "duplicate":
			_, _ = fmt.Fprint(w, `{"id":1,"id":2}`)
		case "utf8":
			_, _ = w.Write([]byte{'{', '"', 'x', '"', ':', '"', 0xff, '"', '}'})
		case "304":
			w.WriteHeader(http.StatusNotModified)
		case "pagination":
			w.Header().Set("Link", "<"+external.URL+`>; rel="next"`)
			_, _ = fmt.Fprint(w, `{}`)
		case "error":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, "sensitive error body")
		case "oversized":
			_, _ = fmt.Fprint(w, strings.Repeat("x", maxResponse+1))
		}
	}))
	defer server.Close()
	client := newTestClient(t, server, "", "opaque-token", 1)
	for _, target := range []string{external.URL, "/repos/owner/repository", "/repos/owner/repo/../other",
		"/repos/owner/repo/%2e%2e/other", "/repos/owner/repo/%2fother", "//other/repos/owner/repo",
		"/repos/owner/repo#fragment", "/repos/owner/repo\\other", "/repos/owner/repo/%252e%252e/other",
		"/repos/owner/repo/%5C..%5Cother", "/repos/owner/repo/%00"} {
		if _, err := client.Request(t.Context(), http.MethodGet, target, nil); err == nil {
			t.Fatalf("unsafe URL accepted: %s", target)
		}
	}
	if count.Load() != 0 {
		t.Fatal("out-of-scope URL reached the transport")
	}
	for _, kind := range []string{"redirect", "duplicate", "utf8", "304", "pagination", "error", "oversized"} {
		_, err := client.Request(t.Context(), http.MethodGet, "/repos/owner/repo?kind="+kind, nil)
		if err == nil || strings.Contains(err.Error(), "opaque-token") || strings.Contains(err.Error(), "sensitive error body") {
			t.Fatal("bad response accepted or credential/body leaked")
		}
	}
	if redirects.Load() != 0 {
		t.Fatal("authentication followed a redirect")
	}
}

func TestSerializedSpacedWritesAndCancellation(t *testing.T) {
	var mu sync.Mutex
	var starts []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			t.Error("mutative request used a conditional cache")
		}
		mu.Lock()
		starts = append(starts, time.Now())
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := newTestClient(t, server, "", "opaque-token", 1)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if _, err := client.Request(t.Context(), http.MethodPost, "/repos/owner/repo/issues", map[string]string{"title": "test"}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(starts) != 2 || starts[1].Sub(starts[0]) < time.Second {
		t.Fatal("writes were not serialized and spaced")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := client.Request(ctx, http.MethodPost, "/repos/owner/repo/issues", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("write-delay cancellation was ignored")
	}
	if len(starts) != 2 {
		t.Fatal("cancelled write reached GitHub")
	}
}

func TestRateLimitCooldownWithoutAutomaticRetry(t *testing.T) {
	var count atomic.Int32
	now := time.Now().UTC()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count.Add(1)
		w.Header().Set("Retry-After", "30")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(now.Add(2*time.Minute).Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	client := newTestClient(t, server, "", "opaque-token", 1)
	client.now = func() time.Time { return now }
	for range 2 {
		_, err := client.Request(t.Context(), http.MethodGet, "/repos/owner/repo", nil)
		var limited core.ErrRateLimited
		if !errors.As(err, &limited) || limited.RetryAfter < time.Minute {
			t.Fatal("primary rate-limit reset did not override shorter retry delay")
		}
	}
	if count.Load() != 1 {
		t.Fatal("rate-limited requests were retried or cooldown ignored")
	}
}

func TestNoStoreAndExpiredCache(t *testing.T) {
	var mode atomic.Int32
	var conditional atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conditional.Store(r.Header.Get("If-None-Match") != "")
		w.Header().Set("ETag", `"tag"`)
		if mode.Load() == 1 {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	directory := t.TempDir()
	client := newTestClient(t, server, directory, "opaque-token", 1)
	target := "/repos/owner/repo"
	if _, err := client.Request(t.Context(), http.MethodGet, target, nil); err != nil {
		t.Fatal(err)
	}
	mode.Store(1)
	if _, err := client.Request(t.Context(), http.MethodGet, target, nil); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(directory)
	if len(files) != 0 {
		t.Fatal("no-store response left an older persisted representation")
	}
	mode.Store(0)
	if _, err := client.Request(t.Context(), http.MethodGet, target, nil); err != nil || conditional.Load() {
		t.Fatal("no-store representation was used")
	}
	client.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	if _, err := client.Request(t.Context(), http.MethodGet, target, nil); err != nil || conditional.Load() {
		t.Fatal("expired cached representation was used")
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Request(t.Context(), http.MethodGet, target, nil); err == nil {
		t.Fatal("closed client accepted requests")
	}
}

func TestClientSecretRedactionAndInputDenial(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count.Add(1)
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	client := newTestClient(t, server, t.TempDir(), "sensitive-token", 1)
	var log strings.Builder
	slog.New(slog.NewTextHandler(&log, nil)).Info("client", "value", client)
	text := fmt.Sprintf("%v %+v %#v %s", client, client, client, log.String())
	if strings.Contains(text, "sensitive-token") || strings.Contains(text, strings.Repeat("k", 32)) {
		t.Fatal("client formatting or logging leaked authentication/encryption secrets")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.Request(ctx, http.MethodGet, "/repos/owner/repo", nil); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled read accepted")
	}
	if _, err := client.Request(t.Context(), http.MethodGet, "/repos/owner/repo", map[string]string{"query": "value"}); err == nil {
		t.Fatal("conditional GET accepted a body")
	}
	if count.Load() != 0 {
		t.Fatal("invalid requests reached GitHub")
	}
	if err := client.Close(); err != nil || !client.token.IsZero() || !client.cacheKey.IsZero() {
		t.Fatal("Close did not destroy owned secrets")
	}
}

func TestQueuedRequestCancellation(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	client := newTestClient(t, server, "", "opaque-token", 1)
	first := make(chan error, 1)
	firstContext, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	go func() {
		_, err := client.Request(firstContext, http.MethodGet, "/repos/owner/repo", nil)
		first <- err
	}()
	select {
	case <-entered:
	case <-firstContext.Done():
		t.Fatal("first request did not reach the server")
	}
	timer := time.AfterFunc(500*time.Millisecond, func() { once.Do(func() { close(release) }) })
	defer timer.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := client.Request(ctx, http.MethodGet, "/repos/owner/repo", nil)
	once.Do(func() { close(release) })
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) >= 400*time.Millisecond {
		t.Fatal("queued cancellation waited for another request to finish")
	}
	if err := <-first; err != nil || count.Load() != 1 {
		t.Fatal("queued cancellation reached GitHub or disrupted the active request")
	}
}

func TestSecondaryLimitsWithoutRetryHeaders(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var count atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				count.Add(1)
				w.WriteHeader(status)
				_, _ = fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit."}`)
			}))
			defer server.Close()
			client := newTestClient(t, server, "", "opaque-token", 1)
			for range 2 {
				_, err := client.Request(t.Context(), http.MethodGet, "/repos/owner/repo", nil)
				var limited core.ErrRateLimited
				if !errors.As(err, &limited) || limited.RetryAfter <= 0 || limited.RetryAfter > time.Minute {
					t.Fatal("header-free secondary limit did not enter cooldown")
				}
			}
			if count.Load() != 1 {
				t.Fatal("secondary-limited request was retried without waiting")
			}
		})
	}
}
