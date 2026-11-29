package integration

import (
	"strings"
	"testing"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
)

func TestRecoverMergeRequiresExactPullIdentity(t *testing.T) {
	head, merge := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, invalid := range []string{"", "head", "ref", "base", "head-repo", "base-repo", "number", "state", "merge-sha", "unmerged"} {
		t.Run(invalid, func(t *testing.T) {
			pull := map[string]any{
				"number": 3, "state": "closed", "merged": true, "merge_commit_sha": merge,
				"head": map[string]any{"sha": head, "ref": "mint/run", "repo": map[string]int{"id": 9}},
				"base": map[string]any{"ref": "main", "repo": map[string]int{"id": 9}},
			}
			switch invalid {
			case "head":
				pull["head"].(map[string]any)["sha"] = merge
			case "ref":
				pull["head"].(map[string]any)["ref"] = "mint/other"
			case "base":
				pull["base"].(map[string]any)["ref"] = "other"
			case "head-repo":
				pull["head"].(map[string]any)["repo"] = map[string]int{"id": 10}
			case "base-repo":
				pull["base"].(map[string]any)["repo"] = map[string]int{"id": 10}
			case "number":
				pull["number"] = 4
			case "state":
				pull["state"] = "open"
			case "merge-sha":
				pull["merge_commit_sha"] = "invalid"
			case "unmerged":
				pull["merged"] = false
			}
			g, err := New(fixture(func(method, path string, _ any) (*githubapi.Response, error) {
				if method != "GET" || path != "/repos/owner/repo/pulls/3" {
					t.Fatalf("unexpected recovery request: %s %s", method, path)
				}
				return encoded(pull), nil
			}), config.Project{Repo: "github.com/owner/repo", RepositoryID: 9,
				Integration: config.Integration{Strategy: "merge"}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, merged, err := g.RecoverMerge(t.Context(), 3, head, "mint/run", "main")
			switch invalid {
			case "":
				if err != nil || !merged || got != merge {
					t.Fatalf("expected verified merge: %q %v %v", got, merged, err)
				}
			case "unmerged":
				if err != nil || merged || got != "" {
					t.Fatalf("unmerged pull was accepted: %q %v %v", got, merged, err)
				}
			default:
				if err == nil || merged {
					t.Fatalf("invalid pull was accepted: %q %v %v", got, merged, err)
				}
			}
		})
	}
}
