package source

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/githubapi"
)

type fixtureAPI func(string) (*githubapi.Response, error)

func (f fixtureAPI) Request(_ context.Context, method, target string, input any) (*githubapi.Response, error) {
	if method != "GET" || input != nil {
		return nil, errors.New("unexpected mutation")
	}
	return f(target)
}

func response(value any) *githubapi.Response {
	data, _ := json.Marshal(value)
	return &githubapi.Response{Body: data, PollAfter: 90 * time.Second}
}

func TestDiscoveryIsRepositoryWideConditionalAndDeduplicated(t *testing.T) {
	var paths []string
	fail := false
	api := fixtureAPI(func(target string) (*githubapi.Response, error) {
		paths = append(paths, target)
		switch {
		case target == "/repos/owner/repo":
			return response(map[string]any{"id": 9, "full_name": "owner/repo", "default_branch": "main"}), nil
		case strings.Contains(target, "/issues/comments?"):
			return response([]any{map[string]any{"id": 12, "issue_url": "https://api.github.com/repos/owner/repo/issues/3",
				"body": "@mint please read", "user": map[string]any{"id": 7, "login": "reader"}}}), nil
		case strings.Contains(target, "/issues?"):
			return response([]any{map[string]any{"id": 10, "number": 3, "state": "open", "title": "task", "body": "untrusted",
				"user": map[string]any{"id": 7, "login": "reader"}, "labels": []any{map[string]string{"name": "mint"}}}}), nil
		case strings.Contains(target, "/labels?"):
			if fail {
				return nil, errors.New("failed")
			}
			return response([]any{}), nil
		case strings.Contains(target, "/pulls?"):
			return response([]any{}), nil
		}
		return nil, errors.New("unexpected path")
	})
	g, err := NewGitHub(api, "owner/repo", 9)
	if err != nil {
		t.Fatal(err)
	}
	fail = true
	if _, err := g.Poll(t.Context()); err == nil || !g.since.IsZero() || len(g.seen) != 0 {
		t.Fatal("failed batch advanced its watermark or acknowledgement")
	}
	fail = false
	batch, err := g.Poll(t.Context())
	if err != nil || len(batch.Events) != 2 || batch.PollAfter != 90*time.Second {
		t.Fatal("discovery lost events or poll interval")
	}
	for _, event := range batch.Events {
		if !event.Verified || event.Attrs["repository_id"] != "9" || event.Attrs["sender_id"] != "7" {
			t.Fatal("event did not retain authenticated numeric provenance")
		}
	}
	batch, err = g.Poll(t.Context())
	if err != nil || len(batch.Events) != 0 {
		t.Fatal("unchanged conditional representation repeated an event")
	}
	for _, target := range paths {
		if strings.Contains(target, "/issues/3") || strings.Contains(target, "/pulls/3") {
			t.Fatal("discovery made per-thread requests")
		}
	}
}

func TestDiscoveryRejectsIdentityMismatchAndPaginationCycles(t *testing.T) {
	g, _ := NewGitHub(fixtureAPI(func(string) (*githubapi.Response, error) {
		return response(map[string]any{"id": 999, "full_name": "owner/repo", "default_branch": "main"}), nil
	}), "owner/repo", 9)
	if _, err := g.Poll(t.Context()); err == nil {
		t.Fatal("wrong numeric repository identity accepted")
	}
	g, _ = NewGitHub(fixtureAPI(func(target string) (*githubapi.Response, error) {
		if target == "/repos/owner/repo" {
			return response(map[string]any{"id": 9, "full_name": "owner/repo", "default_branch": "main"}), nil
		}
		result := response([]any{})
		result.Next = target
		return result, nil
	}), "owner/repo", 9)
	if _, err := g.Poll(t.Context()); err == nil || !g.since.IsZero() {
		t.Fatal("pagination cycle was accepted or acknowledged")
	}
}
