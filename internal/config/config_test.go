package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parse(t *testing.T, text string) (*Config, error) {
	t.Helper()
	return Parse([]byte(text), "mint.yaml", Options{})
}

// mutate replaces one snippet of the example, failing the test if the snippet is not there.
func mutate(t *testing.T, old, replacement string) string {
	t.Helper()
	text := daemonExample(t)
	require.Contains(t, text, old, "test setup: snippet must exist in the example")
	return strings.Replace(text, old, replacement, 1)
}

// minimal is the smallest configuration the loader accepts.
const minimal = "version: 2\nexecution:\n  backend: bubblewrap\n"

// flowHead defines one agent that flows in these tests can use.
const flowHead = minimal + "agents:\n  a: {adapter: copilot, model: m, prompt: p, network: enabled, workspace: readonly, tools: [mint_read, mint_finish]}\n"

func TestExampleConfigurationLoadsAndDecodesEveryArea(t *testing.T) {
	cfg, err := parse(t, daemonExample(t))
	require.NoError(t, err)

	assert.Equal(t, SchemaVersion, cfg.Version)
	assert.Equal(t, 1, cfg.Limits.MaxConcurrentRuns)
	assert.Equal(t, 1, cfg.Limits.PerRepo)
	assert.Equal(t, 5*time.Minute, cfg.StallTimeout)
	assert.Equal(t, "wslc", cfg.Execution.Backend)

	coder := cfg.Agents["coder"]
	assert.Equal(t, "build", coder.Sandbox)
	assert.Equal(t, []string{"mint_read", "mint_edit", "mint_exec", "mint_finish"}, coder.Tools)
	assert.Equal(t, "default", parseSandboxOf(t, "analyst"), "an omitted sandbox is default")

	project := cfg.Projects["example"]
	assert.True(t, project.Staged)
	assert.Len(t, project.Checks, 2)
	assert.Equal(t, 30*time.Minute, cfg.Sandboxes["build"].Limits.WallClock)

	assert.Contains(t, cfg.Output.ProtectedPaths, ".github/workflows")
	assert.Equal(t, 1048576, cfg.Output.MaxPatchBytes)

	verify := cfg.Flows["issue-to-pr"].Stages["verify"].OnFail
	assert.Equal(t, &OnFail{Retry: "implement", Max: 2}, verify)
	assert.Equal(t, "mint", cfg.Flows["issue-to-pr"].On.Label)
}

func parseSandboxOf(t *testing.T, agent string) string {
	t.Helper()
	cfg, err := parse(t, daemonExample(t))
	require.NoError(t, err)
	return cfg.Agents[agent].Sandbox
}

func TestDefaultsBuiltInSandboxesAndRequiredBackend(t *testing.T) {
	cfg, err := parse(t, minimal)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, cfg.StallTimeout)
	assert.Equal(t, 1, cfg.Limits.MaxConcurrentRuns)
	assert.Contains(t, cfg.Sandboxes, "default")
	assert.Contains(t, cfg.Sandboxes, "readonly")

	policy, err := cfg.ExecutionPolicy("default")
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, policy.Limits.StallTimeout, "the global stall timeout is the default")
	assert.Equal(t, "disabled", string(policy.Network))
	_, err = cfg.ExecutionPolicy("nope")
	require.Error(t, err)

	_, err = parse(t, "version: 2\n")
	require.ErrorContains(t, err, "execution.backend: must select a supported MXC backend")
}

// --- strictness ---

func TestUnknownKeysAreErrors(t *testing.T) {
	for name, text := range map[string]string{
		"top level":        minimal + "unknwon: 1\n",
		"nested":           mutate(t, "    staged: true\n", "    staged: true\n    stagged: true\n"),
		"inside a stage":   mutate(t, "publish: { action: github.open-pr }", "publish: { action: github.open-pr, nxt: x }"),
		"forbidden field":  minimal + "projects:\n  a:\n    repo: github.com/o/a\n    token: x\n",
		"wrong value type": minimal + "limits:\n  max_concurrent_runs: many\n",
		"duplicate key":    "version: 2\nversion: 2\n",
		"not a mapping":    "- a\n- b\n",
		"second document":  minimal + "---\nversion: 2\n",
		"empty":            "",
		"unparsable":       "version: [2\n",
		"bad duration":     minimal + "stall_timeout: soon\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse(t, text)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "mint.yaml")
		})
	}
}

func TestSettingsOfTheRemovedLegacySchemaAreRejected(t *testing.T) {
	for name, text := range map[string]string{
		"hooks":                minimal + "hooks:\n  after_stage:\n    command: [go]\n",
		"network bundles":      minimal + "network_bundles:\n  github: [github.com]\n",
		"global triggers":      minimal + "triggers:\n  - { source: github, project: auto }\n",
		"retry block":          minimal + "retry:\n  max_attempts: 3\n",
		"per-runtime limit":    minimal + "limits:\n  per_runtime:\n    mxc: 1\n",
		"project runtime":      mutate(t, "    staged: true\n", "    staged: true\n    runs_on: mxc\n"),
		"integration strategy": mutate(t, "    staged: true\n", "    staged: true\n    integration:\n      strategy: merge\n"),
		"sandbox network":      mutate(t, "    limits:\n      wall_clock: 30m\n", "    network:\n      bundles: [github]\n"),
		"sandbox credentials":  mutate(t, "    limits:\n      wall_clock: 30m\n", "    credentials:\n      copilot-token: [github.com]\n"),
		"agent args":           mutate(t, "    network: enabled\n", "    network: enabled\n    args: [--yolo]\n"),
		"agent resume":         mutate(t, "    network: enabled\n", "    network: enabled\n    resume: true\n"),
		"flow schedule":        mutate(t, "    on: { source: github, kind: issue, label: mint }\n", "    on: { schedule: \"0 5 * * *\" }\n"),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse(t, text)
			require.Error(t, err, "the loader no longer understands this setting")
		})
	}
}

func TestVersionIsRequiredAndChecked(t *testing.T) {
	for _, text := range []string{"", "limits: {}\n", "version: 3\n", "version: 0\n", "version: 1\n"} {
		_, err := parse(t, text)
		require.Error(t, err, text)
	}
	_, err := parse(t, "limits: {}\n")
	require.ErrorContains(t, err, "version: must be 2")
	_, err = parse(t, "version: 1\nexecution:\n  backend: bubblewrap\n")
	require.ErrorContains(t, err, "version: must be 2 (got 1)", "the legacy schema is no longer accepted")
}

func TestOversizedAndIrregularFilesAreRejected(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.yaml")
	require.NoError(t, os.WriteFile(big, []byte("version: 2\n#"+strings.Repeat("x", maxFileSize)), 0o600))
	_, err := LoadFile(big, Options{})
	require.ErrorContains(t, err, "regular file")
	_, err = LoadFile(dir, Options{})
	require.ErrorContains(t, err, "regular file")
	_, err = LoadFile(filepath.Join(dir, "missing.yaml"), Options{})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), dir, "errors name the file, not the directory")
}

// --- reference and rule validation, with paths in the messages ---

func TestValidationErrorsCarryConfigPaths(t *testing.T) {
	const coderTail = "    sandbox: build\n    tools: [mint_read, mint_edit, mint_exec, mint_finish]"
	tests := []struct{ name, old, replacement, want string }{
		{"unknown sandbox on a project", "    sandbox: build\n    staged", "    sandbox: nope\n    staged", "projects.example.sandbox: unknown sandbox profile"},
		{"unknown sandbox on an agent", coderTail, "    sandbox: nope\n    tools: [mint_read, mint_edit, mint_exec, mint_finish]", "agents.coder.sandbox: unknown sandbox profile"},
		{"unknown adapter", "  analyst:\n    adapter: copilot", "  analyst:\n    adapter: gemini", "agents.analyst.adapter: unknown adapter"},
		{"missing model", "    model: example-model\n    prompt: analyze", "    prompt: analyze", "agents.analyst.model: a model is required"},
		{"missing prompt", "    prompt: analyze\n", "", "agents.analyst.prompt: a prompt name is required"},
		{"unknown credential", "    credential: copilot-token", "    credential: made-up-token", "agents.analyst.credential: unknown credential name"},
		{"app key as a controller credential", "    credential: copilot-token", "    credential: github-app-private-key", "App private keys cannot be controller credentials"},
		{"unknown fallback", coderTail, coderTail + "\n    fallback: ghost", "agents.coder.fallback: unknown agent profile"},
		{"analyst with the exec tool", "    tools: [mint_read, mint_fetch, mint_finish]", "    tools: [mint_read, mint_fetch, mint_exec, mint_finish]", "agents.analyst"},
		{"unknown agent in a stage", "analyze: { agent: analyst,", "analyze: { agent: ghost,", "flows.local.stages.analyze.agent: unknown agent profile"},
		{"unknown next stage", "next: implement }\n      implement", "next: ghost }\n      implement", "unknown stage \"ghost\""},
		{"unbounded retry", "on_fail: { retry: implement, max: 2 }", "on_fail: { retry: implement, max: 0 }", "on_fail.max"},
		{"retry to nowhere", "on_fail: { retry: implement, max: 2 }", "on_fail: { retry: ghost, max: 2 }", "on_fail.retry"},
		{"stage with two kinds", "publish: { action: github.open-pr }", "publish: { action: github.open-pr, agent: coder }", "exactly one of agent, action or wait"},
		{"stage with no kind", "publish: { action: github.open-pr }", "publish: { next: analyze }", "exactly one of agent, action or wait"},
		{"bad repo", "repo: github.com/owner/repository", "repo: gitlab.com/owner/repository", "projects.example.repo"},
		{"duplicate repo", "projects:\n  example:\n", "projects:\n  other:\n    repo: github.com/OWNER/repository\n    sandbox: build\n  example:\n", "already used by project"},
		{"bad sender", `"github:owner", trust: maintainer }`, `"owner", trust: maintainer }`, "senders[0].match"},
		{"bad trust", `trust: maintainer }`, `trust: stranger }`, "senders[0].trust"},
		{"empty check command", "{ name: vet, command: [go, vet, ./...] }", "{ name: vet, command: [] }", "checks[1]"},
		{"negative limit", "      wall_clock: 30m", "      wall_clock: 30m\n      pids: -1", "limits cannot be negative"},
		{"negative stall timeout", "stall_timeout: 5m", "stall_timeout: -1s", "stall_timeout: cannot be negative"},
		{"per-project limit for a missing project", "  per_repo: 1\n", "  per_repo: 1\n  per_project:\n    ghost: 1\n", "limits.per_project.ghost"},
		{"unknown output type", "output:\n", "output:\n  max: { gossip: 5 }\n", "output.max.gossip"},
		{"absolute protected path", "protected_paths: [.github/workflows, .mint]", "protected_paths: [/etc, .mint]", "output.protected_paths"},
		{"bad label glob", "output:\n", "output:\n  label_block: [\"[x\"]\n", "not a valid label glob"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parse(t, mutate(t, tt.old, tt.replacement))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestFlowGraphRules(t *testing.T) {
	flowWith := func(stages string) string {
		return flowHead + "flows:\n  f:\n    on: {source: github, label: go}\n    stages:\n" + stages
	}
	_, err := parse(t, flowWith("      x: {agent: a, next: y}\n      y: {agent: a, next: x}\n"))
	require.ErrorContains(t, err, "exactly one entry stage")

	_, err = parse(t, flowWith("      start: {agent: a, next: y}\n      y: {agent: a, next: z}\n      z: {agent: a, next: y}\n"))
	require.ErrorContains(t, err, "form a cycle")

	_, err = parse(t, flowWith("      x: {agent: a}\n      y: {agent: a}\n"))
	require.ErrorContains(t, err, "exactly one entry stage")

	_, err = parse(t, flowWith("      x: {agent: a}\n"))
	require.NoError(t, err)

	fallbackCycle := minimal + "agents:\n" +
		"  a: {adapter: copilot, model: m, prompt: p, network: enabled, workspace: readonly, tools: [mint_read], fallback: b}\n" +
		"  b: {adapter: copilot, model: m, prompt: p, network: enabled, workspace: readonly, tools: [mint_read], fallback: a}\n"
	_, err = parse(t, fallbackCycle)
	require.ErrorContains(t, err, "fallback profiles form a cycle")

	_, err = parse(t, minimal+"flows:\n  f:\n    stages:\n      x: {action: checks}\n")
	require.ErrorContains(t, err, "needs a source")
}

func TestOptionsDefineTheRegisteredAdapters(t *testing.T) {
	text := minimal + "agents:\n  c: {adapter: claude, model: m, prompt: p, network: enabled, workspace: readonly, tools: [mint_read, mint_finish]}\n"
	_, err := parse(t, text)
	require.Error(t, err)
	cfg, err := Parse([]byte(text), "mint.yaml", Options{Adapters: []string{"copilot", "claude"}})
	require.NoError(t, err)
	assert.Equal(t, "claude", cfg.Agents["c"].Adapter)
}

func TestAllProblemsAreReportedTogetherInStableOrder(t *testing.T) {
	text := "version: 3\nagents:\n  b: {adapter: x, prompt: p}\n  a: {adapter: x, model: m}\n"
	_, err := parse(t, text)
	require.Error(t, err)
	lines := strings.Split(err.Error(), "\n")
	assert.Greater(t, len(lines), 4)
	sorted := append([]string(nil), lines[1:]...)
	for i := 1; i < len(sorted); i++ {
		assert.LessOrEqual(t, strings.TrimSpace(sorted[i-1]), strings.TrimSpace(sorted[i]))
	}
	_, again := parse(t, text)
	assert.Equal(t, err.Error(), again.Error())
}

// --- secrets ---

func TestSecretLookingValuesAreRejectedWithoutBeingEchoed(t *testing.T) {
	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----"
	for name, value := range map[string]string{
		"classic PAT":      "ghp_" + strings.Repeat("a1B2c3", 6),
		"fine-grained PAT": "github_pat_11ABCDEFG0abcdefghijklmnop",
		"installation":     "ghs_" + strings.Repeat("Zy9x", 9),
		"anthropic key":    "sk-ant-api03-" + strings.Repeat("q", 20),
		"aws key id":       "AKIAIOSFODNN7EXAMPLE",
		"slack":            "xoxb-123456789012-abcdefghijkl",
		"random token":     "q8Zr2LmN7xKp4VtYc9HdJw3BsUe6GfAa",
		"base64url secret": "dGhpcyBpcyBub3QgYSByZWFsIGtleSBidXQgbG9va3Mgb2s_-",
	} {
		t.Run(name, func(t *testing.T) {
			text := minimal + "  environment:\n    FLAG: \"--flag=" + value + "\"\n    OTHER: \"" + value + "\"\n"
			_, err := parse(t, text)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "looks like")
			assert.Contains(t, err.Error(), "line ")
			assert.NotContains(t, err.Error(), value)
		})
	}

	_, err := parse(t, minimal+"agents:\n  a:\n    adapter: copilot\n    model: m\n    prompt: |\n      "+strings.ReplaceAll(pem, "\n", "\n      ")+"\n")
	require.ErrorContains(t, err, "PEM block")
	assert.NotContains(t, err.Error(), "MIIEow")

	// Sensitive text in a place where the YAML decoder would echo it in a type error.
	_, err = parse(t, minimal+"limits:\n  max_concurrent_runs: ghp_"+strings.Repeat("x9", 12)+"\n")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "x9x9x9")
	_, err = parse(t, minimal+"limits:\n  max_concurrent_runs: not-a-number-but-harmless-text\n")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "not-a-number-but-harmless-text", "type errors do not echo values")
}

func TestOrdinaryValuesAreNotMistakenForSecrets(t *testing.T) {
	// The example holds paths, URLs, hashes of images and long ordinary words.
	_, err := parse(t, daemonExample(t))
	require.NoError(t, err)
	for _, value := range []string{
		"github.com/me/a-rather-long-repository-name-for-testing",
		"C:\\\\Users\\\\someone\\\\mint\\\\hooks\\\\after-stage.ps1",
		"internationalizationandlocalizationconsiderations",
		"0123456789012345678901234567890123456789",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"mint:issue-to-pr:github:owner/repo#123-extra-words",
	} {
		assert.Empty(t, secretKind(value), value)
	}
}
