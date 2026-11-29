package githubapi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

type testCredential struct {
	token      core.Secret
	releaseErr error
	generation uint64
	released   bool
}

func (c *testCredential) Token() core.Secret { return c.token }
func (c *testCredential) Generation() uint64 { return c.generation }
func (c *testCredential) Release(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.released = true
	c.token.Destroy()
	return c.releaseErr
}

func TestCredentialSourceReceivesScopedMethodAndAddress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer selected-token" {
			t.Error("request used the wrong credential")
		}
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()
	var leases []*testCredential
	client, err := NewWithSource("owner/repo", func(ctx context.Context, method, target string) (Credential, error) {
		if method != http.MethodGet && method != http.MethodPost {
			t.Error("incorrect method")
		}
		if !strings.HasPrefix(target, server.URL+"/repos/owner/repo") {
			t.Error("credential acquired before URL scope validation")
		}
		lease := &testCredential{token: core.NewSecretString("selected-token"), generation: 7}
		leases = append(leases, lease)
		return lease, nil
	}, "", core.Secret{})
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	defer func() { _ = client.Close() }()
	if _, err := client.Request(t.Context(), http.MethodGet, "/repos/other/repo", nil); err == nil || len(leases) != 0 {
		t.Fatal("out-of-scope request acquired a credential")
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		if _, err := client.Request(t.Context(), method, "/repos/owner/repo/issues", nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, lease := range leases {
		if !lease.released || !lease.token.IsZero() {
			t.Fatal("request retained its lease")
		}
	}
}

func TestMutationCleanupFailurePreservesSuccessAndStopsClient(t *testing.T) {
	count := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count++
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"id":123}`)
	}))
	defer server.Close()
	client, err := NewWithSource("owner/repo", func(context.Context, string, string) (Credential, error) {
		return &testCredential{token: core.NewSecretString("selected-token"), generation: 1,
			releaseErr: errors.New("private upstream failure")}, nil
	}, "", core.Secret{})
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	defer func() { _ = client.Close() }()
	response, err := client.Request(t.Context(), http.MethodPost, "/repos/owner/repo/issues", nil)
	if _, ok := errors.AsType[CredentialCleanupError](err); !ok || response == nil || response.Status != http.StatusCreated {
		t.Fatal("successful mutation was lost after failed revocation")
	}
	if strings.Contains(err.Error(), "private upstream failure") {
		t.Fatal("cleanup exposed an upstream body")
	}
	if _, err := client.Request(t.Context(), http.MethodPost, "/repos/owner/repo/issues", nil); err == nil || count != 1 {
		t.Fatal("client continued after failed cleanup")
	}
}

func TestResponseCredentialEncodingsAndBranchPaths(t *testing.T) {
	token := core.NewSecretString("selected-token")
	defer token.Destroy()
	for _, text := range []string{
		`{"body":"selected-token"}`,
		`{"body":"\u0073elected-token"}`,
		`{"content":"` + base64.StdEncoding.EncodeToString([]byte("prefix selected-token suffix")) + `"}`,
	} {
		if !containsCredential([]byte(text), token) {
			t.Fatal("response credential encoding bypassed the filter")
		}
	}
	if containsCredential([]byte(`{"body":"ordinary text"}`), token) {
		t.Fatal("ordinary response was rejected")
	}
	client, err := New("owner/repo", token, 1, "", core.Secret{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	if _, err := client.scopedURL("/repos/owner/repo/git/ref/heads/mint%2Frun"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/repos/owner/repo/git/ref/heads/%6dint%2Frun", "/repos/owner/repo/git/ref/heads/mint%252Frun",
		"/repos/owner/repo/git/ref/heads/mint%2F..%2Frun", "/repos/owner/repo/contents/mint%2Frun"} {
		if _, err := client.scopedURL(path); err == nil {
			t.Fatalf("ambiguous path accepted: %s", path)
		}
	}
}
