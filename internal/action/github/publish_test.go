package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

func TestPublisherUsesPinnedTreeAndRESTWithoutHostGit(t *testing.T) {
	token := core.NewSecretString("github_pat_fake-scoped")
	key := core.NewSecretString("fake-signing")
	defer token.Destroy()
	defer key.Destroy()
	p := New(token, key, token)
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "source.txt"), []byte("original"), 0o600))
	baseline, err := flow.Snapshot(workspace)
	require.NoError(t, err)
	head := strings.Repeat("a", 40)
	tree := strings.Repeat("b", 40)
	commit := strings.Repeat("c", 40)
	posts := []string{}
	comment := ""
	commentFailures := 1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+token.Reveal(), r.Header.Get("Authorization"))
		if r.Method == http.MethodPost {
			posts = append(posts, r.URL.Path)
		}
		switch {
		case r.URL.Path == "/repos/owner/repository":
			_, _ = w.Write([]byte(`{"full_name":"owner/repository","default_branch":"main"}`))
		case strings.HasSuffix(r.URL.Path, "/git/ref/heads/main"):
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": head}})
		case r.URL.Path == "/repos/owner/repository/git/commits/"+head:
			_ = json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": tree}})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/git/trees/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"tree": []map[string]string{
				{"path": "source.txt", "type": "blob", "mode": "100644", "sha": blobSHA([]byte("original"))},
			}})
		case strings.HasSuffix(r.URL.Path, "/git/blobs"):
			_ = json.NewEncoder(w).Encode(map[string]string{"sha": strings.Repeat("e", 40)})
		case strings.HasSuffix(r.URL.Path, "/git/trees"):
			_ = json.NewEncoder(w).Encode(map[string]string{"sha": strings.Repeat("f", 40)})
		case strings.HasSuffix(r.URL.Path, "/git/commits"):
			_ = json.NewEncoder(w).Encode(map[string]string{"sha": commit})
		case strings.HasSuffix(r.URL.Path, "/git/refs"):
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/pulls") && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`[]`))
		case strings.HasSuffix(r.URL.Path, "/pulls"):
			_, _ = w.Write([]byte(`{"number":7,"html_url":"https://github.com/owner/repository/pull/7"}`))
		case strings.HasSuffix(r.URL.Path, "/issues/7/comments"):
			if commentFailures > 0 {
				commentFailures--
				w.WriteHeader(503)
				return
			}
			var data struct {
				Body string `json:"body"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&data))
			comment = data.Body
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected scoped request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	p.baseURL = server.URL
	request := flow.ActionRequest{
		Config:  &config.Config{Output: config.OutputPolicy{MaxPatchBytes: 1024, ProtectedPaths: []string{".github/workflows"}}},
		Project: config.Project{Repo: "github.com/owner/repository"},
		Stage:   config.Stage{Action: "github.open-pr"}, Baseline: baseline, Workspace: workspace,
		Run: strings.Repeat("d", 32), Flow: "issue-to-pr",
		Binding: handoff.Binding{Attempt: 1, Sequence: 3},
	}
	require.NoError(t, p.Preflight(t.Context(), request))
	require.Empty(t, posts)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "source.txt"), []byte("modified"), 0o600))
	_, err = p.Run(t.Context(), request)
	require.ErrorContains(t, err, "signed run checkpoint")
	require.Len(t, posts, 6)
	result, err := p.Run(t.Context(), request)
	require.NoError(t, err)
	require.Contains(t, string(result.Data), `"number":7`)
	require.Len(t, posts, 7, "checkpoint retries reuse the already created PR")
	verified, err := state.Verify(state.Comment{Body: comment, AuthorID: 42}, state.Author{UserID: 42}, request.Run, key)
	require.NoError(t, err)
	require.Equal(t, request.Binding.Sequence, verified.Seq)
	count := len(posts)
	_, err = p.Run(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, posts, count, "a retry does not create another PR or commit")
}

func TestPublisherRejectsStaleBaseProtectedPathsAndSecretChanges(t *testing.T) {
	for _, kind := range []string{"stale", "protected", "secret"} {
		t.Run(kind, func(t *testing.T) {
			token := core.NewSecretString("github_pat_fake")
			key := core.NewSecretString("fake-key")
			defer token.Destroy()
			defer key.Destroy()
			p := New(token, key, token)
			p.prepared, p.repo, p.base, p.head, p.tree = true, "owner/repository", "main", "head", "tree"
			p.modes = map[string]string{"source.txt": "100644", ".github/workflows/check.yaml": "100644"}
			workspace := t.TempDir()
			name := "source.txt"
			if kind == "protected" {
				name = ".github/workflows/check.yaml"
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(workspace, filepath.FromSlash(name))), 0o700))
			}
			require.NoError(t, os.WriteFile(filepath.Join(workspace, filepath.FromSlash(name)), []byte("before"), 0o600))
			baseline, err := flow.Snapshot(workspace)
			require.NoError(t, err)
			content := "after"
			if kind == "secret" {
				content = token.Reveal()
			}
			require.NoError(t, os.WriteFile(filepath.Join(workspace, filepath.FromSlash(name)), []byte(content), 0o600))
			posts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts++
				}
				head := "head"
				if kind == "stale" {
					head = "changed"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": head}})
			}))
			defer server.Close()
			p.baseURL = server.URL
			_, err = p.Run(t.Context(), flow.ActionRequest{
				Config: &config.Config{Output: config.OutputPolicy{ProtectedPaths: []string{".github/workflows"}}},
				Stage:  config.Stage{Action: "github.open-pr"}, Baseline: baseline, Workspace: workspace, Run: strings.Repeat("e", 32),
			})
			require.Error(t, err)
			require.Zero(t, posts)
		})
	}
}
