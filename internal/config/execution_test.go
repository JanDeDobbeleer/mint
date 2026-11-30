package config

import (
	"os"
	"strings"
	"testing"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/stretchr/testify/require"
)

func daemonExample(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../docs/mint.example.yaml")
	require.NoError(t, err)
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

func TestDaemonExampleUsesOfflineExecutionAndSeparatedRoles(t *testing.T) {
	cfg, err := Parse([]byte(daemonExample(t)), "mint.yaml", Options{Daemon: true})
	require.NoError(t, err)
	reader, err := cfg.AgentPolicy("analyst")
	require.NoError(t, err)
	require.True(t, reader.Allows(core.ToolFetch))
	require.False(t, reader.Allows(core.ToolExec))
	writer, err := cfg.AgentPolicy("coder")
	require.NoError(t, err)
	require.True(t, writer.Allows(core.ToolExec))
	require.False(t, writer.Allows(core.ToolFetch))
	policy, err := cfg.ExecutionPolicy("build")
	require.NoError(t, err)
	require.Equal(t, core.NetworkDisabled, policy.Network)
}

func TestWSLCApprovesAbsoluteGuestCommandsWithoutHostPathFallback(t *testing.T) {
	data := daemonExample(t)
	cfg, err := Parse([]byte(data), "mint.yaml", Options{Daemon: true})
	require.NoError(t, err)
	require.Equal(t, "/usr/local/go/bin/go", cfg.Execution.Commands["go"])
	for _, command := range []string{"usr/local/go", "/bin/../bin/sh", `/bin\sh`} {
		invalid := strings.Replace(data, "go: /usr/local/go/bin/go", "go: "+command, 1)
		_, err := Parse([]byte(invalid), "mint.yaml", Options{Daemon: true})
		require.Error(t, err)
	}
}

func TestDaemonRejectsLegacyPolicyAndCapabilityEscalation(t *testing.T) {
	_, err := Parse([]byte("version: 1\n"), "mint.yaml", Options{Daemon: true})
	require.ErrorContains(t, err, "legacy profiles cannot run")
	for _, replacement := range []struct{ old, new string }{
		{"network: disabled", "network: enabled"},
		{"[mint_read, mint_fetch, mint_finish]", "[mint_read, mint_exec, mint_finish]"},
		{"[mint_read, mint_edit, mint_exec, mint_finish]", "[mint_read, mint_fetch, mint_exec, mint_finish]"},
		{"tools: [mint_read, mint_fetch, mint_finish]", "tools: [mint_read, mint_fetch, mint_finish]\n    args: [--yolo]"},
		{"runs_on: mxc", "runs_on: container"},
		{"sandbox: build\n    tools", "sandbox: build\n    fallback: analyst\n    tools"},
		{"  build:\n", "  build:\n    network:\n      allowed_hosts: [example.com]\n"},
	} {
		data := strings.Replace(daemonExample(t), replacement.old, replacement.new, 1)
		require.NotEqual(t, daemonExample(t), data)
		_, err := Parse([]byte(data), "mint.yaml", Options{Daemon: true})
		require.Error(t, err)
	}
}

const (
	exampleExecution = "execution:\n  backend: wslc\n"
	exampleCheck     = "      - { name: test, command: [go, test, '-mod=vendor', ./...] }\n"
	hostBlock        = "  host:\n    accept_host_isolation: true\n"
	windowsCheck     = "      - { name: win-test, runs_on: windows, command: [go, test, ./...] }\n"
)

func TestWindowsChecksRunOnTheHostOnlyWhenAcceptedAndMaintainerGated(t *testing.T) {
	base := daemonExample(t)
	require.Contains(t, base, exampleExecution)
	require.Contains(t, base, exampleCheck)
	withHost := strings.Replace(base, exampleExecution, exampleExecution+hostBlock, 1)
	withWindows := strings.Replace(withHost, exampleCheck, exampleCheck+windowsCheck, 1)

	cfg, err := Parse([]byte(withWindows), "mint.yaml", Options{Daemon: true})
	require.NoError(t, err)
	require.NotNil(t, cfg.Execution.Host)
	require.True(t, cfg.Execution.Host.AcceptHostIsolation)
	checks := cfg.Projects["example"].Checks
	require.Len(t, checks, 3)
	require.Empty(t, checks[0].RunsOn, "an unset runs_on keeps the Linux default")
	require.Equal(t, "windows", checks[1].RunsOn)
	require.Empty(t, checks[2].RunsOn)

	for name, c := range map[string]struct{ data, want string }{
		"no host block": {strings.Replace(base, exampleCheck, exampleCheck+windowsCheck, 1), "execution.host"},
		"host not accepted": {
			strings.Replace(withWindows, "accept_host_isolation: true", "accept_host_isolation: false", 1),
			"accept_host_isolation",
		},
		"unknown runs_on": {
			strings.Replace(withWindows, windowsCheck, strings.Replace(windowsCheck, "windows", "macos", 1), 1),
			"must be linux or windows",
		},
		"customer sender": {strings.Replace(withWindows, "trust: maintainer", "trust: customer", 1), "maintainer senders only"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(c.data), "mint.yaml", Options{Daemon: true})
			require.ErrorContains(t, err, c.want)
		})
	}
	_, err = Parse([]byte(withHost), "mint.yaml", Options{Daemon: true})
	require.NoError(t, err, "a host block without a Windows check is allowed")
}

const prepareBlock = "    prepare:\n      - { name: modules, command: [go, mod, download] }\n"

func TestPrepareCommandsRunOnlineOnlyWhenAcceptedAndMaintainerGated(t *testing.T) {
	base := daemonExample(t)
	require.Contains(t, base, "    checks:\n")
	withHost := strings.Replace(base, exampleExecution, exampleExecution+hostBlock, 1)
	withPrepare := strings.Replace(withHost, "    checks:\n", prepareBlock+"    checks:\n", 1)

	cfg, err := Parse([]byte(withPrepare), "mint.yaml", Options{Daemon: true})
	require.NoError(t, err)
	prepare := cfg.Projects["example"].Prepare
	require.Len(t, prepare, 1)
	require.Equal(t, "modules", prepare[0].Name)
	require.Equal(t, []string{"go", "mod", "download"}, prepare[0].Command)

	many := strings.Repeat("      - { name: x, command: [go, mod, download] }\n", maxPrepareCommands)
	for name, c := range map[string]struct{ data, want string }{
		"no host block":   {strings.Replace(base, "    checks:\n", prepareBlock+"    checks:\n", 1), "execution.host"},
		"customer sender": {strings.Replace(withPrepare, "trust: maintainer", "trust: customer", 1), "maintainer senders only"},
		"runs_on is not allowed": {
			strings.Replace(withPrepare, prepareBlock, strings.Replace(prepareBlock, "{ name: modules,", "{ name: modules, runs_on: windows,", 1), 1),
			"remove runs_on",
		},
		"empty command": {
			strings.Replace(withPrepare, prepareBlock, strings.Replace(prepareBlock, "command: [go, mod, download]", "command: []", 1), 1),
			"a prepare command needs a name",
		},
		"too many": {strings.Replace(withPrepare, prepareBlock, prepareBlock+many, 1), "at most"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(c.data), "mint.yaml", Options{Daemon: true})
			require.ErrorContains(t, err, c.want)
		})
	}
}

func TestAGitHubFlowNeedsATriggerLabelBecauseItIsTheRunClaim(t *testing.T) {
	base := daemonExample(t)
	const labelled = "    on: { source: github, kind: issue, label: mint-local }\n"
	require.Contains(t, base, labelled)
	_, err := Parse([]byte(strings.Replace(base, labelled, "    on: { source: github, kind: issue }\n", 1)), "mint.yaml", Options{Daemon: true})
	require.ErrorContains(t, err, "needs a trigger label")
	_, err = Parse([]byte(strings.Replace(base, labelled, "    on: { kind: issue, label: mint-local }\n", 1)), "mint.yaml", Options{Daemon: true})
	require.ErrorContains(t, err, "needs a source")
}
