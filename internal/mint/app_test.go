package mint

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	daemonconfig "github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/vault"
	"github.com/stretchr/testify/require"
)

func appKey(t *testing.T, bits int) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func appConfigFile(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "mint.example.yaml"))
	require.NoError(t, err)
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.Replace(text, "version: 2", "version: 2\ngithub_app:\n  issuer: Iv1.example\n  installation_id: 42", 1)
	text = strings.Replace(text, "repo: github.com/owner/repository", "repo: github.com/owner/repository\n    repository_id: 123", 1)
	path := daemonconfig.DefaultPath(dir)
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	return path
}

func runAppHarness(h *credsHarness, args ...string) error {
	return appCommand(args, credsEnv{
		prompts: h.prompts, stdin: strings.NewReader(h.stdin), stdout: &h.stdout, stderr: &h.stderr, dir: h.dir,
	})
}

func TestAppEnrolmentStoresOnlyAnEncryptedKeyAndPreservesConfig(t *testing.T) {
	key := appKey(t, 2048)
	lines := strings.Split(strings.TrimSpace(key), "\n")
	h := newCredsHarness(t, append([]string{"master", "master"}, lines...)...)
	path := appConfigFile(t, h.dir)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, runAppHarness(h, "enroll"))
	h.assertNoLeak(nil, key, lines[1], "master")
	require.Contains(t, h.stderr.String(), "have not been authenticated")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
	raw, err := os.ReadFile(filepath.Join(h.dir, "credentials", vault.GitHubAppPrivateKey+".enc"))
	require.NoError(t, err)
	require.NotContains(t, string(raw), lines[1])
	stored, err := openVault(t, h.dir, "master").Get(vault.GitHubAppPrivateKey)
	require.NoError(t, err)
	defer stored.Destroy()
	require.Equal(t, key, stored.Reveal())

	declined := &credsHarness{t: t, dir: h.dir, prompts: &testSecretPrompter{values: []string{"master"}}}
	err = runAppHarness(declined, "enroll")
	require.ErrorContains(t, err, "kept")
	declined.assertNoLeak(err, lines[1], "master")
	current, err := os.ReadFile(filepath.Join(h.dir, "credentials", vault.GitHubAppPrivateKey+".enc"))
	require.NoError(t, err)
	require.Equal(t, raw, current)
}

func TestAppEnrolmentRejectsWeakKeysWithoutReplacingTheCredential(t *testing.T) {
	valid := appKey(t, 2048)
	h := newCredsHarness(t, append([]string{"master", "master"}, strings.Split(strings.TrimSpace(valid), "\n")...)...)
	appConfigFile(t, h.dir)
	require.NoError(t, runAppHarness(h, "enroll"))
	path := filepath.Join(h.dir, "credentials", vault.GitHubAppPrivateKey+".enc")
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	weak := appKey(t, 1024)
	bad := &credsHarness{t: t, dir: h.dir, prompts: &testSecretPrompter{
		values: append([]string{"master"}, strings.Split(strings.TrimSpace(weak), "\n")...), confirmAnswer: true,
	}}
	err = runAppHarness(bad, "enroll")
	require.ErrorContains(t, err, "at least 2048 bits")
	bad.assertNoLeak(err, weak, strings.Split(weak, "\n")[1], "master")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAppEnrolmentRejectsBadArgumentsAndConfigBeforeUnlock(t *testing.T) {
	for _, args := range [][]string{
		{"enroll", "--private-key=secret-value"},
		{"enroll", "--password=secret-value"},
		{"enroll", "secret-value"},
		{"enroll", "--config"},
		{"enroll", "--config", "secret-value"},
		{"enroll", "--password-stdin=secret-value"},
		{"enroll", "--password-stdin", "--password-stdin"},
		{"unknown", "secret-value"},
	} {
		h := newCredsHarness(t)
		err := runAppHarness(h, args...)
		require.Error(t, err)
		h.assertNoLeak(err, "secret-value")
		require.Empty(t, h.prompts.messages)
		require.NoFileExists(t, filepath.Join(h.dir, "master.enc"))
	}
	h := newCredsHarness(t)
	path := appConfigFile(t, h.dir)
	require.NoError(t, os.WriteFile(path, []byte("version: 2\n"), 0o600))
	require.Error(t, runAppHarness(h, "enroll"))
	require.Empty(t, h.prompts.messages)
	require.NoFileExists(t, filepath.Join(h.dir, "master.enc"))
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "mint.example.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	require.ErrorContains(t, runAppHarness(h, "enroll"), "requires configured github_app")
	require.Empty(t, h.prompts.messages)
	require.NoFileExists(t, filepath.Join(h.dir, "master.enc"))
}

func TestAppEnrolmentStdinPasswordAndCLIHelp(t *testing.T) {
	key := appKey(t, 2048)
	h := newCredsHarness(t, strings.Split(strings.TrimSpace(key), "\n")...)
	h.stdin = "stdin-master\n"
	path := appConfigFile(t, h.dir)
	require.NoError(t, runAppHarness(h, "enroll", "--config="+path, "--password-stdin"))
	h.assertNoLeak(nil, strings.Split(key, "\n")[1], "stdin-master")
	require.NotContains(t, strings.Join(h.prompts.messages, ""), "master password")
	stored, err := openVault(t, h.dir, "stdin-master").Get(vault.GitHubAppPrivateKey)
	require.NoError(t, err)
	defer stored.Destroy()
	require.Equal(t, key, stored.Reveal())

	base := t.TempDir()
	for _, name := range []string{"APPDATA", "HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(name, base)
	}
	var stdout, stderr bytes.Buffer
	require.NoError(t, Run(t.Context(), []string{"app", "--help"}, "", strings.NewReader(""), &stdout, &stderr))
	require.Contains(t, stderr.String(), "mint app enroll")
	require.Contains(t, stderr.String(), "does not contact GitHub")
}
