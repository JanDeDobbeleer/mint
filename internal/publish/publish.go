// Package publish writes a validated workspace change set to a Mint-owned branch through GitHub's Git data API.
// Mint always pushes: an agent never holds a GitHub credential, and the only branches Mint writes live under mint/.
package publish

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/JanDeDobbeleer/mint/internal/githubapi"
)

const (
	// MaxFiles bounds the number of changed paths in one commit.
	MaxFiles = 10_000
	// MaxFileBytes is the largest single file Mint will publish.
	MaxFileBytes = 10 << 20
	// MaxTotalBytes bounds the combined size of the changed files.
	MaxTotalBytes = 64 << 20
	// BranchPrefix is the only namespace Mint writes.
	BranchPrefix = "mint/"
)

// ErrInvalid reports a change set or branch name Mint refuses to publish.
var ErrInvalid = errors.New("publish: invalid change set or branch")

var (
	shaRE    = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	branchRE = regexp.MustCompile(`^mint/[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// File is one changed file. Mode is a Git file mode: "100644" or "100755".
type File struct {
	Mode string
	Data []byte
}

// Push commits changes and removals on top of baseSHA and points refs/heads/<branch> at the new commit,
// creating the branch or moving it. The branch is Mint-owned, so an existing run branch is replaced: a retried
// run starts again from the current base. It returns the new head commit.
//
// The caller is responsible for the content policy (protected paths, secret scanning). Push only refuses paths
// and sizes that Git or the API could misinterpret.
func Push(ctx context.Context, api githubapi.API, repository, branch, baseSHA, message string, changes map[string]File, removed []string) (string, error) {
	if !branchRE.MatchString(branch) || !shaRE.MatchString(baseSHA) || strings.Count(repository, "/") != 1 ||
		message == "" || len(message) > 4096 || strings.ContainsRune(message, 0) {
		return "", ErrInvalid
	}
	if err := validate(changes, removed); err != nil {
		return "", err
	}
	if len(changes) == 0 && len(removed) == 0 {
		return "", fmt.Errorf("%w: nothing to publish", ErrInvalid)
	}
	prefix := "/repos/" + repository
	var base struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := call(ctx, api, http.MethodGet, prefix+"/git/commits/"+baseSHA, nil, http.StatusOK, &base); err != nil {
		return "", err
	}
	if !shaRE.MatchString(base.Tree.SHA) {
		return "", ErrInvalid
	}
	names := make([]string, 0, len(changes))
	for name := range changes {
		names = append(names, name)
	}
	sort.Strings(names)
	entries := make([]map[string]any, 0, len(changes)+len(removed))
	for _, name := range names {
		file := changes[name]
		var blob struct {
			SHA string `json:"sha"`
		}
		err := call(ctx, api, http.MethodPost, prefix+"/git/blobs", map[string]any{
			"content": base64.StdEncoding.EncodeToString(file.Data), "encoding": "base64",
		}, http.StatusCreated, &blob)
		if err != nil {
			return "", err
		}
		if !shaRE.MatchString(blob.SHA) {
			return "", ErrInvalid
		}
		entries = append(entries, map[string]any{"path": name, "mode": file.Mode, "type": "blob", "sha": blob.SHA})
	}
	removed = append([]string(nil), removed...)
	sort.Strings(removed)
	for _, name := range removed {
		entries = append(entries, map[string]any{"path": name, "mode": "100644", "type": "blob", "sha": nil})
	}
	var tree struct {
		SHA string `json:"sha"`
	}
	if err := call(ctx, api, http.MethodPost, prefix+"/git/trees", map[string]any{"base_tree": base.Tree.SHA, "tree": entries},
		http.StatusCreated, &tree); err != nil {
		return "", err
	}
	if !shaRE.MatchString(tree.SHA) {
		return "", ErrInvalid
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	if err := call(ctx, api, http.MethodPost, prefix+"/git/commits", map[string]any{
		"message": message, "tree": tree.SHA, "parents": []string{baseSHA},
	}, http.StatusCreated, &commit); err != nil {
		return "", err
	}
	if !shaRE.MatchString(commit.SHA) {
		return "", ErrInvalid
	}
	if err := point(ctx, api, prefix, branch, commit.SHA); err != nil {
		return "", err
	}
	return commit.SHA, nil
}

// point creates refs/heads/<branch> or force-moves it. Only mint/* branches reach this, and a Mint-owned run
// branch is expected to be replaced when a run is retried.
func point(ctx context.Context, api githubapi.API, prefix, branch, sha string) error {
	response, err := api.Request(ctx, http.MethodGet, prefix+"/git/ref/heads/"+escape(branch), nil)
	switch {
	case isStatus(err, response, http.StatusNotFound):
		return call(ctx, api, http.MethodPost, prefix+"/git/refs", map[string]any{"ref": "refs/heads/" + branch, "sha": sha}, http.StatusCreated, nil)
	case err != nil:
		return remote(err)
	case response == nil || response.Status != http.StatusOK:
		return ErrInvalid
	}
	return call(ctx, api, http.MethodPatch, prefix+"/git/refs/heads/"+escape(branch), map[string]any{"sha": sha, "force": true}, http.StatusOK, nil)
}

func escape(branch string) string {
	parts := strings.Split(branch, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func call(ctx context.Context, api githubapi.API, method, path string, body any, want int, out any) error {
	response, err := api.Request(ctx, method, path, body)
	if err != nil {
		return remote(err)
	}
	if response == nil || response.Status != want {
		return ErrInvalid
	}
	if out != nil && json.Unmarshal(response.Body, out) != nil {
		return ErrInvalid
	}
	return nil
}

func isStatus(err error, response *githubapi.Response, code int) bool {
	if response != nil && response.Status == code {
		return true
	}
	apiErr, ok := errors.AsType[githubapi.APIError](err)
	return ok && apiErr.Status == code
}

// remote keeps the retry and rate-limit classification of the underlying error and drops everything else.
func remote(err error) error { return fmt.Errorf("publish: GitHub request failed: %w", err) }

func validate(changes map[string]File, removed []string) error {
	if len(changes)+len(removed) > MaxFiles {
		return fmt.Errorf("%w: too many paths", ErrInvalid)
	}
	paths := make([]string, 0, len(changes)+len(removed))
	total := 0
	for name, file := range changes {
		if !safePath(name) || (file.Mode != "100644" && file.Mode != "100755") || len(file.Data) > MaxFileBytes {
			return fmt.Errorf("%w: unsafe path, mode or size", ErrInvalid)
		}
		total += len(file.Data)
		if total > MaxTotalBytes {
			return fmt.Errorf("%w: change set is too large", ErrInvalid)
		}
		paths = append(paths, strings.ToLower(name))
	}
	for _, name := range removed {
		if !safePath(name) {
			return fmt.Errorf("%w: unsafe path", ErrInvalid)
		}
		paths = append(paths, strings.ToLower(name))
	}
	sort.Strings(paths)
	for i := 1; i < len(paths); i++ {
		// Case-insensitive duplicates and file/directory collisions would be ambiguous on some filesystems.
		if paths[i] == paths[i-1] || strings.HasPrefix(paths[i], paths[i-1]+"/") {
			return fmt.Errorf("%w: conflicting paths", ErrInvalid)
		}
	}
	return nil
}

func safePath(name string) bool {
	if name == "" || len(name) > 4096 || strings.ContainsAny(name, "\\:\x00") {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part == "." || part == ".." || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
		switch strings.ToLower(part) {
		case ".git", ".mint", ".mint-cache":
			return false
		}
		for _, r := range part {
			if r < 32 || r == 127 {
				return false
			}
		}
	}
	return true
}
