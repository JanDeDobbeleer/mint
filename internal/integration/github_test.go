package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
)

type fixture func(string, string, any) (*githubapi.Response, error)

func (f fixture) Request(_ context.Context, method, path string, input any) (*githubapi.Response, error) {
	return f(method, path, input)
}

func encoded(value any) *githubapi.Response {
	body, _ := json.Marshal(value)
	return &githubapi.Response{Body: body}
}

func TestMergePinsHeadAndRejectsStaleApprovalUnknownChecksOrMovedHead(t *testing.T) {
	head := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	for _, invalid := range []string{"", "approval", "checks", "moved", "dismissed", "identity", "second-read"} {
		t.Run(invalid, func(t *testing.T) {
			reads, writes := 0, 0
			project := config.Project{Repo: "github.com/owner/repo", RepositoryID: 9,
				Integration: config.Integration{Strategy: "merge", Method: "merge",
					Where: config.Where{Base: "main", ChecksGreen: true}}}
			g, err := New(fixture(func(method, path string, input any) (*githubapi.Response, error) {
				switch {
				case method == "PUT":
					writes++
					if input.(map[string]string)["sha"] != head {
						t.Error("merge omitted its exact head")
					}

					return encoded(map[string]any{"merged": true, "sha": other}), nil
				case strings.HasSuffix(path, "/pulls/3"):
					reads++
					if invalid == "second-read" && reads > 1 {
						return nil, githubapi.APIError{Status: 503}
					}
					current, repoID := head, 9
					if invalid == "moved" && reads > 1 {
						current = other
					}
					if invalid == "identity" {
						repoID = 10
					}
					return encoded(map[string]any{"number": 3, "state": "open", "draft": false, "mergeable_state": "clean",
						"head": map[string]any{"sha": current, "ref": "mint/run", "repo": map[string]int{"id": repoID}},
						"base": map[string]any{"ref": "main", "repo": map[string]int{"id": 9}}}), nil
				case strings.Contains(path, "/reviews?"):
					approvedHead, state := head, "APPROVED"
					if invalid == "approval" {
						approvedHead = other
					}
					if invalid == "dismissed" {
						state = "DISMISSED"
					}
					return encoded([]any{map[string]any{"id": 12, "user": map[string]int{"id": 7},
						"commit_id": approvedHead, "state": state}}), nil
				case strings.Contains(path, "/check-runs?"):
					conclusion := "success"
					if invalid == "checks" {
						conclusion = "neutral"
					}
					return encoded(map[string]any{"check_runs": []any{map[string]any{"id": 8,
						"app": map[string]int{"id": 1}, "name": "test", "status": "completed", "conclusion": conclusion}}}), nil
				case strings.Contains(path, "/status?"):
					return encoded(map[string]any{"state": "pending", "statuses": []any{}}), nil
				}
				return nil, fmt.Errorf("unexpected fixture path: %s", path)
			}), project, []int64{7})
			if err != nil {
				t.Fatal(err)
			}
			result, err := g.Merge(t.Context(), 3, head)
			if invalid == "" {
				if err != nil || result != other || writes != 1 {
					t.Fatal("approved current head did not merge")
				}
			} else if invalid == "second-read" {
				var apiErr githubapi.APIError
				if !errors.As(err, &apiErr) || apiErr.Status != 503 || writes != 0 {
					t.Fatal("merge concealed a transient final-read failure")
				}
			} else if !errors.Is(err, ErrNotReady) || writes != 0 {
				t.Fatal("merge passed a stale, unknown or mismatched gate")
			}
		})
	}
}
