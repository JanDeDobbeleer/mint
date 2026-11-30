package publish

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/githubapi/githubtest"
)

const repository = "acme/mint"

func seeded(t *testing.T) (*githubtest.Fixture, string) {
	t.Helper()
	git := githubtest.New(t)
	base, err := git.SetDefaultFiles(map[string]githubtest.File{
		"keep.txt":   {Mode: "100644", Data: []byte("keep")},
		"edit.txt":   {Mode: "100644", Data: []byte("before")},
		"remove.txt": {Mode: "100644", Data: []byte("remove")},
	})
	require.NoError(t, err)
	return git, base
}

func TestPushCommitsChangesOnTopOfTheBaseAndCreatesTheBranch(t *testing.T) {
	git, base := seeded(t)
	head, err := Push(t.Context(), git, repository, "mint/run-1", base, "Mint: run-1",
		map[string]File{
			"edit.txt":    {Mode: "100644", Data: []byte("after")},
			"new/tool.sh": {Mode: "100755", Data: []byte("#!/bin/sh\n")},
		}, []string{"remove.txt"})
	require.NoError(t, err)

	commit, ok := git.Commit(head)
	require.True(t, ok)
	require.Equal(t, []string{base}, commit.Parents, "the commit sits directly on the base")
	require.Equal(t, "Mint: run-1", commit.Message)
	files, err := git.Files(head)
	require.NoError(t, err)
	require.Equal(t, "keep", string(files["keep.txt"].Data), "untouched files carry over")
	require.Equal(t, "after", string(files["edit.txt"].Data))
	require.Equal(t, "100755", files["new/tool.sh"].Mode, "the executable bit is preserved")
	require.NotContains(t, files, "remove.txt")
	got, ok := git.Ref("mint/run-1")
	require.True(t, ok)
	require.Equal(t, head, got, "the branch points at the new commit")
	main, _ := git.Ref("main")
	require.Equal(t, base, main, "the default branch is never touched")
}

func TestPushMovesAnExistingRunBranchForARetry(t *testing.T) {
	git, base := seeded(t)
	first, err := Push(t.Context(), git, repository, "mint/run-1", base, "Mint: first",
		map[string]File{"edit.txt": {Mode: "100644", Data: []byte("one")}}, nil)
	require.NoError(t, err)
	second, err := Push(t.Context(), git, repository, "mint/run-1", base, "Mint: second",
		map[string]File{"edit.txt": {Mode: "100644", Data: []byte("two")}}, nil)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	got, _ := git.Ref("mint/run-1")
	require.Equal(t, second, got, "a retried run replaces its own branch rather than failing")
	commit, _ := git.Commit(second)
	require.Equal(t, []string{base}, commit.Parents, "the retry starts from the base again, not from the old attempt")
}

func TestPushRefusesBranchesOutsideTheMintNamespace(t *testing.T) {
	git, base := seeded(t)
	change := map[string]File{"edit.txt": {Mode: "100644", Data: []byte("x")}}
	for _, branch := range []string{"main", "release/1", "mint", "mint/", "mint/../main", "mint/a b", "mint//x", "refs/heads/mint/x", "mint/.hidden"} {
		_, err := Push(t.Context(), git, repository, branch, base, "m", change, nil)
		require.ErrorIs(t, err, ErrInvalid, branch)
	}
	main, _ := git.Ref("main")
	require.Equal(t, base, main)
	require.Empty(t, git.Requests(), "nothing is sent for a refused branch")
}

func TestPushRefusesUnsafeOrAmbiguousChangeSets(t *testing.T) {
	git, base := seeded(t)
	file := File{Mode: "100644", Data: []byte("x")}
	for name, c := range map[string]struct {
		changes map[string]File
		removed []string
	}{
		"empty":                {nil, nil},
		"git directory":        {map[string]File{".git/config": file}, nil},
		"mint directory":       {map[string]File{".mint/x": file}, nil},
		"cache directory":      {map[string]File{".mint-cache/x": file}, nil},
		"traversal":            {map[string]File{"a/../b": file}, nil},
		"backslash":            {map[string]File{`a\b`: file}, nil},
		"drive":                {map[string]File{"c:evil": file}, nil},
		"trailing dot":         {map[string]File{"a.": file}, nil},
		"control character":    {map[string]File{"a\x01b": file}, nil},
		"bad mode":             {map[string]File{"a": {Mode: "120000", Data: []byte("t")}}, nil},
		"symlink mode":         {map[string]File{"a": {Mode: "160000", Data: nil}}, nil},
		"oversized file":       {map[string]File{"a": {Mode: "100644", Data: make([]byte, MaxFileBytes+1)}}, nil},
		"case-only duplicate":  {map[string]File{"A": file, "a": file}, nil},
		"file under directory": {map[string]File{"a": file, "a/b": file}, nil},
		"changed and removed":  {map[string]File{"a": file}, []string{"a"}},
		"unsafe removal":       {nil, []string{"../x"}},
	} {
		_, err := Push(t.Context(), git, repository, "mint/run-1", base, "m", c.changes, c.removed)
		require.ErrorIs(t, err, ErrInvalid, name)
	}
	_, ok := git.Ref("mint/run-1")
	require.False(t, ok, "no branch is created for a refused change set")
}

func TestPushRefusesAMalformedBaseOrRepository(t *testing.T) {
	git, base := seeded(t)
	change := map[string]File{"edit.txt": {Mode: "100644", Data: []byte("x")}}
	for _, c := range []struct{ repo, sha, message string }{
		{"acme", base, "m"}, {"a/b/c", base, "m"}, {repository, "not-a-sha", "m"}, {repository, strings.Repeat("A", 40), "m"},
		{repository, base, ""}, {repository, base, "bad\x00message"},
	} {
		_, err := Push(t.Context(), git, c.repo, "mint/run-1", c.sha, c.message, change, nil)
		require.ErrorIs(t, err, ErrInvalid)
	}
}

type failing struct {
	githubapi.API
	failOn string
	status int
	calls  int
}

func (f *failing) Request(ctx context.Context, method, path string, body any) (*githubapi.Response, error) {
	f.calls++
	if strings.Contains(method+" "+path, f.failOn) {
		return nil, githubapi.APIError{Status: f.status}
	}
	return f.API.Request(ctx, method, path, body)
}

func TestPushLeavesTheBranchUntouchedWhenAnEarlierStepFails(t *testing.T) {
	for _, step := range []string{"POST /repos/acme/mint/git/blobs", "POST /repos/acme/mint/git/trees", "POST /repos/acme/mint/git/commits"} {
		git, base := seeded(t)
		_, err := Push(t.Context(), &failing{API: git, failOn: step, status: http.StatusBadGateway}, repository, "mint/run-1", base, "m",
			map[string]File{"edit.txt": {Mode: "100644", Data: []byte("x")}}, nil)
		require.Error(t, err, step)
		_, exists := git.Ref("mint/run-1")
		require.False(t, exists, "a failure before the ref step never creates or moves the branch: %s", step)
	}
}

func TestPushKeepsTheRetryClassificationOfARemoteError(t *testing.T) {
	git, base := seeded(t)
	_, err := Push(t.Context(), &failing{API: git, failOn: "POST /repos/acme/mint/git/blobs", status: http.StatusBadGateway}, repository,
		"mint/run-1", base, "m", map[string]File{"edit.txt": {Mode: "100644", Data: []byte("x")}}, nil)
	apiErr, ok := errors.AsType[githubapi.APIError](err)
	require.True(t, ok, "the typed API error survives so callers can classify it")
	require.Equal(t, http.StatusBadGateway, apiErr.Status)
	_, retryable := apiErr.RetryDelay()
	require.True(t, retryable)
}
