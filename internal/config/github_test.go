package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func appExample(t *testing.T) string {
	t.Helper()
	data := strings.Replace(daemonExample(t), "version: 2", "version: 2\ngithub_app:\n  issuer: Iv1.example\n  installation_id: 42", 1)
	return strings.Replace(data, "repo: github.com/owner/repository", "repo: github.com/owner/repository\n    repository_id: 123", 1)
}

func TestAppIdentifiersAreOptionalAndRequireExplicitScope(t *testing.T) {
	legacy, err := Parse([]byte(daemonExample(t)), "mint.yaml", Options{Daemon: true})
	require.NoError(t, err)
	require.Nil(t, legacy.GitHubApp)
	cfg, err := Parse([]byte(appExample(t)), "mint.yaml", Options{Daemon: true})
	require.NoError(t, err)
	require.Equal(t, "Iv1.example", cfg.GitHubApp.Issuer)
	require.EqualValues(t, 42, cfg.GitHubApp.InstallationID)
	require.EqualValues(t, 123, cfg.Projects["example"].RepositoryID)
	for _, replacement := range []struct{ old, new string }{
		{"issuer: Iv1.example", "issuer: ''"},
		{"issuer: Iv1.example", "issuer: 'invalid issuer'"},
		{"installation_id: 42", "installation_id: 0"},
		{"installation_id: 42", "installation_id: -1"},
		{"    repository_id: 123", ""},
		{"repository_id: 123", "repository_id: -1"},
		{"repository_id: 123", "repository_id: 0"},
		{"credential: copilot-token", "credential: github-app-private-key"},
	} {
		_, err := Parse([]byte(strings.Replace(appExample(t), replacement.old, replacement.new, 1)), "mint.yaml", Options{Daemon: true})
		require.Error(t, err)
	}
	_, err = Parse([]byte("version: 1\ngithub_app:\n  issuer: '123'\n  installation_id: 42\n"), "mint.yaml", Options{})
	require.ErrorContains(t, err, "require version 2")
}

func TestAppRejectsSecretsAndDuplicateRepositoryIDs(t *testing.T) {
	data := strings.Replace(appExample(t), "issuer: Iv1.example", "issuer: github_pat_never_echo_this_credential", 1)
	_, err := Parse([]byte(data), "mint.yaml", Options{Daemon: true})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "never_echo_this_credential")
	data = strings.Replace(appExample(t), "issuer: Iv1.example", "issuer: Iv1.example\n  private_key: never_echo_this_value", 1)
	_, err = Parse([]byte(data), "mint.yaml", Options{Daemon: true})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "never_echo_this_value")
	data = strings.Replace(appExample(t), "projects:\n", "projects:\n  other:\n    repo: github.com/owner/other\n    repository_id: 123\n    runs_on: mxc\n    sandbox: build\n", 1)
	_, err = Parse([]byte(data), "mint.yaml", Options{Daemon: true})
	require.ErrorContains(t, err, "repository_id: already used")
}
