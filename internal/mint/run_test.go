package mint

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunOptionsPreserveExplicitResumeBindingsAndRejectCredentials(t *testing.T) {
	options, err := parseRunOptions([]string{"--resume", "checkpoint.json", "--flow", "local", "--project", "example"}, new(bytes.Buffer))
	require.NoError(t, err)
	require.True(t, options.explicitFlow)
	require.True(t, options.explicitProject)
	for _, args := range [][]string{
		{"--workspace", t.TempDir(), "--prompt", "task", "--github-credential", "github_pat_do-not-pass-tokens"},
		{"--workspace", t.TempDir(), "--prompt", "task", "--github-credential", "github-app-private-key"},
		{"--workspace", t.TempDir(), "--prompt", "task", "--github-app", "--github-credential", "repo-read"},
		{"--resume", "checkpoint.json", "--stage", "implement"},
		{"--resume", "checkpoint.json", "--preflight"},
		{"--workspace", t.TempDir(), "--prompt", "task", "--mxc-helper", "relative.exe"},
	} {
		_, err := parseRunOptions(args, new(bytes.Buffer))
		require.Error(t, err)
	}
	options, err = parseRunOptions([]string{"--workspace", t.TempDir(), "--preflight", "--mxc-helper", filepath.Join(t.TempDir(), "helper.exe"), "--github-credential", "repo-read"}, new(bytes.Buffer))
	require.NoError(t, err)
	require.True(t, options.preflight)
	require.Equal(t, "repo-read", options.githubCredential)
}
