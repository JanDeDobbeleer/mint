package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
)

var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

var ErrNotReady = errors.New("pull request is not approved and green at its current head")

type GitHub struct {
	api       githubapi.API
	approvers map[int64]bool
	repo      string
	project   config.Project
}

type Pull struct {
	Head   string `json:"head"`
	Base   string `json:"base"`
	Ref    string `json:"ref"`
	Number int    `json:"number"`
	Draft  bool   `json:"draft"`
}

func New(api githubapi.API, project config.Project, approvers []int64) (*GitHub, error) {
	repository := strings.TrimPrefix(project.Repo, "github.com/")
	if api == nil || !repoPattern.MatchString(repository) || project.RepositoryID <= 0 {
		return nil, errors.New("integration requires a scoped client and numeric repository identity")
	}
	identities := make(map[int64]bool)
	for _, id := range approvers {
		if id <= 0 || identities[id] {
			return nil, errors.New("integration approver IDs must be positive and unique")
		}
		identities[id] = true
	}
	return &GitHub{api: api, repo: repository, project: project, approvers: identities}, nil
}

func (g *GitHub) prefix() string { return "/repos/" + g.repo }

func (g *GitHub) read(ctx context.Context, endpoint string, output any) (*githubapi.Response, error) {
	response, err := g.api.Request(ctx, http.MethodGet, g.prefix()+endpoint, nil)
	if err != nil {
		return nil, err
	}
	if response == nil || json.Unmarshal(response.Body, output) != nil {
		return nil, errors.New("integration response is malformed")
	}
	return response, nil
}

func (g *GitHub) pull(ctx context.Context, number int) (Pull, error) {
	if number <= 0 {
		return Pull{}, errors.New("integration requires a positive pull request number")
	}
	type repository struct {
		ID int64 `json:"id"`
	}
	type branch struct {
		SHA  string     `json:"sha"`
		Ref  string     `json:"ref"`
		Repo repository `json:"repo"`
	}
	var result struct {
		Head      branch `json:"head"`
		Base      branch `json:"base"`
		State     string `json:"state"`
		Mergeable string `json:"mergeable_state"`
		Labels    []struct {
			Name string `json:"name"`
		} `json:"labels"`
		Number int  `json:"number"`
		Draft  bool `json:"draft"`
	}
	if _, err := g.read(ctx, fmt.Sprintf("/pulls/%d", number), &result); err != nil {
		return Pull{}, err
	}
	if result.Number != number || result.Head.Repo.ID != g.project.RepositoryID ||
		result.Base.Repo.ID != g.project.RepositoryID || !shaPattern.MatchString(result.Head.SHA) ||
		result.State != "open" || result.Draft || result.Mergeable != "clean" ||
		(g.project.Integration.Where.Base != "" && result.Base.Ref != g.project.Integration.Where.Base) {
		return Pull{}, ErrNotReady
	}
	for _, label := range result.Labels {
		if label.Name == "mint:stop" || label.Name == "mint:hold" ||
			(g.project.Integration.Where.NotLabeled != "" && label.Name == g.project.Integration.Where.NotLabeled) {
			return Pull{}, ErrNotReady
		}
	}
	return Pull{Number: number, Head: result.Head.SHA, Ref: result.Head.Ref, Base: result.Base.Ref, Draft: result.Draft}, nil
}

func (g *GitHub) reviews(ctx context.Context, pull Pull) (bool, error) {
	if len(g.approvers) == 0 {
		return false, nil
	}
	type review struct {
		Head  string `json:"commit_id"`
		State string `json:"state"`
		User  struct {
			ID int64 `json:"id"`
		} `json:"user"`
		ID int64 `json:"id"`
	}
	last := make(map[int64]review)
	target := g.prefix() + fmt.Sprintf("/pulls/%d/reviews?per_page=100", pull.Number)
	visited := make(map[string]bool)
	for pages := 0; target != ""; pages++ {
		if pages >= 100 || visited[target] {
			return false, errors.New("review pagination exceeds its budget")
		}
		visited[target] = true
		response, err := g.api.Request(ctx, http.MethodGet, target, nil)
		if err != nil {
			return false, err
		}
		var reviews []review
		if response == nil || json.Unmarshal(response.Body, &reviews) != nil || reviews == nil {
			return false, errors.New("review response is malformed")
		}
		for _, review := range reviews {
			if !g.approvers[review.User.ID] || review.State == "COMMENTED" || review.State == "PENDING" {
				continue
			}
			if review.ID <= 0 {
				return false, errors.New("review has an invalid identity")
			}
			if previous, found := last[review.User.ID]; !found || review.ID > previous.ID {
				last[review.User.ID] = review
			}
		}
		target = response.Next
	}
	approved := false
	for _, review := range last {
		if review.State == "CHANGES_REQUESTED" || review.State == "DISMISSED" {
			return false, nil
		}
		if review.State != "APPROVED" {
			return false, errors.New("review state is unknown")
		}
		approved = approved || review.Head == pull.Head
	}
	return approved, nil
}

func (g *GitHub) Checks(ctx context.Context, head string) (bool, error) {
	if !shaPattern.MatchString(head) {
		return false, errors.New("checks require an exact commit SHA")
	}
	type check struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		App        struct {
			ID int64 `json:"id"`
		} `json:"app"`
		ID int64 `json:"id"`
	}
	latest := make(map[string]check)
	target := g.prefix() + "/commits/" + head + "/check-runs?per_page=100"
	visited := make(map[string]bool)
	for page := 0; target != ""; page++ {
		if page >= 100 || visited[target] {
			return false, errors.New("check pagination exceeds its budget")
		}
		visited[target] = true
		response, err := g.api.Request(ctx, http.MethodGet, target, nil)
		if err != nil {
			return false, err
		}
		var data struct {
			Checks []check `json:"check_runs"`
		}
		if response == nil || json.Unmarshal(response.Body, &data) != nil || data.Checks == nil {
			return false, errors.New("check response is malformed")
		}
		for _, check := range data.Checks {
			if check.ID <= 0 || check.Name == "" || check.App.ID <= 0 {
				return false, errors.New("check identity is invalid")
			}
			key := fmt.Sprintf("%d:%s", check.App.ID, check.Name)
			if previous, exists := latest[key]; !exists || check.ID > previous.ID {
				latest[key] = check
			}
		}
		target = response.Next
	}
	for _, check := range latest {
		if check.Status != "completed" || check.Conclusion != "success" {
			return false, nil
		}
	}
	var status struct {
		State    string `json:"state"`
		Statuses []struct {
			State string `json:"state"`
		} `json:"statuses"`
	}
	if _, err := g.read(ctx, "/commits/"+head+"/status?per_page=100", &status); err != nil {
		return false, err
	}
	if len(status.Statuses) != 0 && status.State != "success" {
		return false, nil
	}
	for _, context := range status.Statuses {
		if context.State != "success" {
			return false, nil
		}
	}
	return len(latest)+len(status.Statuses) != 0, nil
}

func (g *GitHub) Eligible(ctx context.Context, number int, expected string) (Pull, error) {
	pull, err := g.pull(ctx, number)
	if err != nil {
		return Pull{}, err
	}
	if expected != "" && pull.Head != expected {
		return Pull{}, ErrNotReady
	}
	approved, err := g.reviews(ctx, pull)
	if err != nil {
		return Pull{}, err
	}
	if !approved {
		return Pull{}, ErrNotReady
	}
	if g.project.Integration.Where.ChecksGreen {
		green, err := g.Checks(ctx, pull.Head)
		if err != nil {
			return Pull{}, err
		}
		if !green {
			return Pull{}, ErrNotReady
		}
	}
	current, err := g.pull(ctx, number)
	if err != nil {
		return Pull{}, err
	}
	if current.Head != pull.Head || current.Base != pull.Base {
		return Pull{}, ErrNotReady
	}
	return pull, nil
}

func (g *GitHub) Merge(ctx context.Context, number int, expected string) (string, error) {
	if g.project.Integration.Strategy != "merge" || !shaPattern.MatchString(expected) {
		return "", errors.New("automatic merge requires an enabled strategy and an exact approved head")
	}
	pull, err := g.Eligible(ctx, number, expected)
	if err != nil {
		return "", err
	}
	method := g.project.Integration.Method
	if method != "merge" && method != "squash" && method != "rebase" {
		return "", errors.New("integration merge method is unknown")
	}
	response, err := g.api.Request(ctx, http.MethodPut, g.prefix()+fmt.Sprintf("/pulls/%d/merge", number),
		map[string]string{"sha": pull.Head, "merge_method": method})
	if err != nil {
		return "", err
	}
	var merged struct {
		SHA    string `json:"sha"`
		Merged bool   `json:"merged"`
	}
	if response == nil || json.Unmarshal(response.Body, &merged) != nil || !merged.Merged || !shaPattern.MatchString(merged.SHA) {
		return "", errors.New("GitHub did not confirm the exact-head merge")
	}
	return merged.SHA, nil
}

// RecoverMerge confirms an already merged pull request without issuing another merge.
func (g *GitHub) RecoverMerge(ctx context.Context, number int, head, ref, base string) (string, bool, error) {
	if g.project.Integration.Strategy != "merge" || number <= 0 || !shaPattern.MatchString(head) || ref == "" || base == "" {
		return "", false, errors.New("merge recovery requires an exact pull request identity")
	}
	var pull struct {
		State string `json:"state"`
		Merge string `json:"merge_commit_sha"`
		Head  struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			Repo struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"base"`
		Number int  `json:"number"`
		Merged bool `json:"merged"`
	}
	if _, err := g.read(ctx, fmt.Sprintf("/pulls/%d", number), &pull); err != nil {
		return "", false, err
	}
	if pull.Number != number || pull.Head.Repo.ID != g.project.RepositoryID ||
		pull.Base.Repo.ID != g.project.RepositoryID || pull.Head.SHA != head ||
		pull.Head.Ref != ref || pull.Base.Ref != base {
		return "", false, errors.New("merge recovery pull request identity changed")
	}
	if !pull.Merged {
		return "", false, nil
	}
	if pull.State != "closed" || !shaPattern.MatchString(pull.Merge) {
		return "", false, errors.New("merge recovery confirmation is invalid")
	}
	return pull.Merge, true, nil
}
