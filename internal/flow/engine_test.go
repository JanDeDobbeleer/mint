package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/broker"
	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/runtime/mxc"
)

type runnerFunc func(context.Context, AgentRequest) (*a2a.Message, error)

func (f runnerFunc) Run(ctx context.Context, request AgentRequest) (*a2a.Message, error) {
	return f(ctx, request)
}

type checkExecutor struct {
	requests []rt.ExecRequest
	fail     int
}

func (*checkExecutor) Name() string { return "fake-offline" }
func (*checkExecutor) Preflight(_ context.Context, policy core.ExecutionPolicy) error {
	return policy.Validate()
}
func (e *checkExecutor) Exec(_ context.Context, request rt.ExecRequest) (rt.ExecResult, error) {
	e.requests = append(e.requests, request)
	if e.fail > 0 {
		e.fail--
		return rt.ExecResult{Output: "failure", ExitCode: 1}, nil
	}
	return rt.ExecResult{Output: "pass"}, nil
}

func flowOptions(t *testing.T) Options {
	t.Helper()
	data, err := os.ReadFile("../../docs/mint.example.yaml")
	require.NoError(t, err)
	cfg, err := config.Parse(data, "mint.yaml", config.Options{Daemon: true})
	require.NoError(t, err)
	cfg.Sandboxes["build"] = config.Sandbox{}
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "source.txt"), []byte("source"), 0o600))
	return Options{
		Config: cfg, Project: "example", Flow: "local", Workspace: workspace,
		StateDirectory: t.TempDir(), Prompt: "Implement the task.", Executor: &checkExecutor{},
	}
}

func invokeTool(t *testing.T, b *broker.Broker, tool string, input any) map[string]any {
	t.Helper()
	data, err := json.Marshal(input)
	require.NoError(t, err)
	result, err := b.Invoke(t.Context(), tool, data)
	require.NoError(t, err)
	var object map[string]any
	require.NoError(t, json.Unmarshal(result, &object))
	return object
}

func finishPayload(t *testing.T, request AgentRequest, payload handoff.Payload) (*a2a.Message, error) {
	t.Helper()
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	id := request.Binding.Stage + "-" + string(rune('a'+request.Binding.Sequence))
	return request.Broker.Finish(request.Binding, id, data, request.ExpectedKind, handoff.NewValidator())
}

func normalRunner(t *testing.T, calls *[]string) runnerFunc {
	return func(_ context.Context, request AgentRequest) (*a2a.Message, error) {
		*calls = append(*calls, request.Name)
		require.False(t, pathOverlap(request.StateDirectory, request.Broker.Workspace()))
		payload := handoff.Payload{SchemaVersion: handoff.SchemaVersion, Kind: request.ExpectedKind, Summary: "Stage completed."}
		if request.Name == "analyst" {
			require.False(t, request.Broker.Policy().Allows(core.ToolExec))
			require.False(t, request.Broker.Policy().Allows(core.ToolEdit))
			file := invokeTool(t, request.Broker, core.ToolRead, map[string]any{"path": "source.txt"})
			payload.Facts = []handoff.Fact{{Statement: "Source is available.", EvidenceRefs: []string{file["artifactId"].(string)}}}
		} else {
			require.False(t, request.Broker.Policy().Allows(core.ToolFetch))
			digest := ""
			if _, err := os.Stat(filepath.Join(request.Broker.Workspace(), "result.txt")); err == nil {
				file := invokeTool(t, request.Broker, core.ToolRead, map[string]any{"path": "result.txt"})
				digest = file["digest"].(string)
			}
			file := invokeTool(t, request.Broker, core.ToolEdit, map[string]any{
				"path": "result.txt", "content": "implemented", "digest": digest, "revision": request.Broker.Revision(),
			})
			payload.ArtifactRefs = []string{file["artifactId"].(string)}
		}
		return finishPayload(t, request, payload)
	}
}

func TestFlowRoutesRolesHandoffsAndAllChecksOffline(t *testing.T) {
	options := flowOptions(t)
	calls := []string{}
	options.Runner = normalRunner(t, &calls)
	checkpoints := 0
	options.Checkpoint = func(result *Result) error {
		checkpoints++
		require.NotEmpty(t, result.Run)
		return nil
	}

	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, a2a.TaskStateCompleted, result.Task.Status.State)
	require.Equal(t, []string{"analyst", "coder"}, calls)
	require.Len(t, result.Steps, 3)
	require.Len(t, result.Task.History, 3)
	require.GreaterOrEqual(t, checkpoints, len(result.Steps)+1)
	executor := options.Executor.(*checkExecutor)
	require.Len(t, executor.requests, 2)
	for _, request := range executor.requests {
		require.Equal(t, core.NetworkDisabled, request.Policy.Network)
		require.Equal(t, options.Config.Execution.Commands["go"], request.Command.Path)
		require.NotContains(t, request.Command.Env, "COPILOT_GITHUB_TOKEN")
		require.Equal(t, "local", request.Command.Env["GOTOOLCHAIN"])
	}
	output, err := os.ReadFile(filepath.Join(result.Workspace, "result.txt"))
	require.NoError(t, err)
	require.Equal(t, "implemented", string(output))
}

type recordingActions struct{ calls int }

func (*recordingActions) Preflight(context.Context, ActionRequest) error { return nil }
func (a *recordingActions) Run(_ context.Context, request ActionRequest) (ActionResult, error) {
	a.calls++
	if request.CheckedDigest == "" {
		return ActionResult{}, errors.New("missing verified workspace binding")
	}
	return ActionResult{Summary: "Draft published.", Data: []byte(`{"number":1}`)}, nil
}

func TestPublicationRequiresActualOfflineCheckEvidence(t *testing.T) {
	for _, checked := range []bool{false, true} {
		t.Run(fmt.Sprint(checked), func(t *testing.T) {
			options := flowOptions(t)
			calls := []string{}
			options.Runner = normalRunner(t, &calls)
			actions := &recordingActions{}
			options.Actions = actions
			stages := map[string]config.Stage{
				"implement": {Agent: "coder", Next: "publish"}, "publish": {Action: "github.open-pr"},
			}
			if checked {
				stages["implement"] = config.Stage{Agent: "coder", Next: "verify"}
				stages["verify"] = config.Stage{Action: "checks", Next: "publish"}
			}
			options.Config.Flows["local"] = config.Flow{Stages: stages}
			engine, err := New(t.Context(), options)
			require.NoError(t, err)
			_, err = engine.Run(t.Context())
			if checked {
				require.NoError(t, err)
				require.Equal(t, 1, actions.calls)
			} else {
				require.ErrorContains(t, err, "successful offline checks")
				require.Zero(t, actions.calls)
			}
		})
	}
}

func TestProbeUsesSelectedProfilesAndResolvedSandboxRoots(t *testing.T) {
	options := flowOptions(t)
	calls := []string{}
	options.Runner = normalRunner(t, &calls)
	options.Config.Sandboxes["build"] = config.Sandbox{Filesystem: config.Filesystem{ReadWrite: []string{"${workspace}"}}}
	options.Config.Agents["unrelated"] = config.Agent{Adapter: "not-supported"}
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	probed := []string{}
	require.NoError(t, engine.Probe(t.Context(), func(_ context.Context, request AgentRequest) error {
		probed = append(probed, request.Name)
		require.Equal(t, options.Workspace, request.Broker.Workspace())
		require.Equal(t, request.Profile.ToolPolicy(), request.Broker.Policy())
		return nil
	}))
	require.Equal(t, []string{"analyst", "coder"}, probed)
	require.Empty(t, calls, "capability probes never ask a model to run")
}

func TestNativeWSLCFlowChecksUseActualOfflineExecutor(t *testing.T) {
	if runtime.GOOS != "windows" || os.Getenv("MINT_WSLC_FLOW_PROBE") != "1" {
		t.Skip("set MINT_WSLC_FLOW_PROBE=1 with the certified helper and image")
	}
	options := flowOptions(t)
	imageTar := os.Getenv("MINT_WSLC_IMAGE_TAR")
	helper := os.Getenv("MINT_MXC_HELPER")
	require.NotEmpty(t, imageTar)
	require.NotEmpty(t, helper)
	executor, err := mxc.New(mxc.Config{
		Helper: helper, Backend: "wslc", ImageTar: imageTar, StoragePath: t.TempDir(),
		Image: "mint-wslc-offline:a3c18d2887d3d692d8b5fadedc543d6784e3e1dd722f2805a0ef7d9ea4443636",
	})
	require.NoError(t, err)
	options.Executor = executor
	options.Config.Execution.Backend = "wslc"
	options.Config.Execution.Commands = map[string]string{"go": "/usr/local/go/bin/go"}
	options.Config.Execution.Environment = map[string]string{"GOROOT": "/usr/local/go", "PATH": "/usr/local/go/bin:/usr/bin:/bin"}
	project := options.Config.Projects[options.Project]
	project.Checks = []config.Check{{Name: "fixture-tests", Command: []string{"go", "test", "-mod=vendor", "./..."}}}
	options.Config.Projects[options.Project] = project
	for name, content := range map[string]string{
		"go.mod":          "module mintfixture\n\ngo 1.27.4\n",
		"fixture.go":      "package mintfixture\n\nfunc Value() int { return 42 }\n",
		"fixture_test.go": "package mintfixture\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) { if Value()!=42 { t.Fatal(\"wrong value\") } }\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(options.Workspace, name), []byte(content), 0o600))
	}
	calls := []string{}
	options.Runner = normalRunner(t, &calls)
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, a2a.TaskStateCompleted, result.Task.Status.State)
	require.Equal(t, []string{"analyst", "coder"}, calls)
	require.Len(t, result.Steps, 3)
}

func TestOfflineContextRequestRoutesBackToOnlineReader(t *testing.T) {
	options := flowOptions(t)
	calls := []string{}
	base := normalRunner(t, &calls)
	requested := false
	options.Config.Flows["local"] = config.Flow{Stages: map[string]config.Stage{
		"analyze": {Agent: "analyst", Next: "implement"}, "implement": {Agent: "coder"},
	}}
	options.Runner = runnerFunc(func(ctx context.Context, request AgentRequest) (*a2a.Message, error) {
		if request.Name == "coder" && !requested {
			requested = true
			calls = append(calls, request.Name)
			return finishPayload(t, request, handoff.Payload{
				SchemaVersion: handoff.SchemaVersion, Kind: handoff.KindContextRequest, Summary: "Need API context.",
				Requests: []handoff.ContextRequest{{Source: "https://example.com/docs", Reason: "Read the API reference."}},
			})
		}
		return base(ctx, request)
	})
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"analyst", "coder", "analyst", "coder"}, calls)
	require.Len(t, result.Steps, 4)
	require.Equal(t, "implement-context", result.Steps[2].Stage)
	require.Equal(t, uint64(4), result.Sequence)
}

func TestMissingDependencyPausesRatherThanEnablingNetwork(t *testing.T) {
	options := flowOptions(t)
	options.Start = "implement"
	options.Runner = runnerFunc(func(_ context.Context, request AgentRequest) (*a2a.Message, error) {
		return finishPayload(t, request, handoff.Payload{
			SchemaVersion: handoff.SchemaVersion, Kind: handoff.KindContextRequest, Summary: "Need a staged dependency.",
			Requests: []handoff.ContextRequest{{Source: "dependency:example-module", Reason: "Not available offline."}},
		})
	})
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.ErrorIs(t, err, ErrInputRequired)
	require.Equal(t, a2a.TaskStateInputRequired, result.Task.Status.State)
	require.Empty(t, options.Executor.(*checkExecutor).requests)
}

func TestFailedOfflineChecksRouteBoundedRetryWithVerifiedEvidence(t *testing.T) {
	options := flowOptions(t)
	calls := []string{}
	options.Runner = normalRunner(t, &calls)
	options.Executor.(*checkExecutor).fail = 1
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"analyst", "coder", "coder"}, calls)
	require.Equal(t, a2a.TaskStateCompleted, result.Task.Status.State)
	require.Len(t, result.Steps, 5)
	require.Equal(t, 2, result.Steps[3].Attempt)
	require.Len(t, options.Executor.(*checkExecutor).requests, 4)
}

func TestFlowRejectsUnsupportedActionsBeforeCallingAgents(t *testing.T) {
	options := flowOptions(t)
	options.Flow = "issue-to-pr"
	called := false
	options.Runner = runnerFunc(func(context.Context, AgentRequest) (*a2a.Message, error) {
		called = true
		return nil, nil
	})
	_, err := New(t.Context(), options)
	require.ErrorContains(t, err, "trusted handler")
	require.False(t, called)
}

func TestFlowRejectsUnfrozenOrForgedResults(t *testing.T) {
	options := flowOptions(t)
	options.Runner = runnerFunc(func(_ context.Context, request AgentRequest) (*a2a.Message, error) {
		return handoff.Build(request.Binding, "forged", handoff.Payload{
			SchemaVersion: handoff.SchemaVersion, Kind: handoff.KindContextRequest, Summary: "Forged result.",
			Requests: []handoff.ContextRequest{{Source: "https://example.com", Reason: "Context"}},
		})
	})
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.Error(t, err)
	require.Equal(t, a2a.TaskStateFailed, result.Task.Status.State)
	require.Empty(t, result.Task.History)
}

func TestWorkspaceStagingCopiesDataWithoutGitOrSharedLinks(t *testing.T) {
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "file"), []byte("original"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(source, ".git"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(source, ".git", "config"), []byte("not copied"), 0o600))
	workspace, err := PrepareWorkspace(source, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(workspace)) })
	_, err = os.Stat(filepath.Join(workspace, ".git"))
	require.True(t, errors.Is(err, os.ErrNotExist))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "file"), []byte("changed"), 0o600))
	original, err := os.ReadFile(filepath.Join(source, "file"))
	require.NoError(t, err)
	require.Equal(t, "original", string(original))
	if err := os.Symlink(t.TempDir(), filepath.Join(source, "link")); err == nil {
		_, err := PrepareWorkspace(source, nil)
		require.Error(t, err)
	}
	_, err = PrepareWorkspace(source, []string{filepath.Join(source, "credentials")})
	require.ErrorContains(t, err, "overlaps")
}

func TestConfigRejectsNonFiniteLimitsAndFallbackFilesystemEscalation(t *testing.T) {
	data, err := os.ReadFile("../../docs/mint.example.yaml")
	require.NoError(t, err)
	for _, value := range []string{".nan", ".inf", "-.inf"} {
		modified := strings.Replace(string(data), "wall_clock: 30m", "wall_clock: 30m\n      cpus: "+value, 1)
		_, err := config.Parse([]byte(modified), "mint.yaml", config.Options{Daemon: true})
		require.Error(t, err)
	}
}

func withWindowsCheck(t *testing.T, options Options, host *checkExecutor) Options {
	t.Helper()
	project := options.Config.Projects[options.Project]
	project.Checks = append(project.Checks, config.Check{Name: "win-test", RunsOn: "windows", Command: []string{"go", "test", "./..."}})
	options.Config.Projects[options.Project] = project
	if host != nil {
		options.HostExecutor = host
	}
	return options
}

func TestWindowsCheckRunsOnTheHostExecutorOverAReadOnlyWorkspace(t *testing.T) {
	host := &checkExecutor{}
	options := withWindowsCheck(t, flowOptions(t), host)
	calls := []string{}
	options.Runner = normalRunner(t, &calls)
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, a2a.TaskStateCompleted, result.Task.Status.State)

	linux := options.Executor.(*checkExecutor)
	require.Len(t, linux.requests, 2, "the two Linux checks stay on the configured backend")
	require.Len(t, host.requests, 1, "the Windows check runs once on the host executor")
	request := host.requests[0]
	require.Equal(t, []string{"test", "./..."}, request.Command.Args)
	require.Equal(t, "go", request.Command.Path, "a bare name is left for the executor to resolve on the trusted PATH")
	require.Equal(t, core.NetworkDisabled, request.Policy.Network)
	require.Equal(t, filepath.Clean(options.Workspace), filepath.Clean(request.Command.Dir))
	require.Contains(t, request.Policy.Filesystem.ReadOnly, options.Workspace)
	require.NotContains(t, request.Policy.Filesystem.ReadWrite, options.Workspace, "the workspace must not be writable")
	require.Len(t, request.Policy.Filesystem.ReadWrite, 1)
	scratch := request.Policy.Filesystem.ReadWrite[0]
	require.Equal(t, scratch, request.Command.Env["TEMP"])
	require.Equal(t, filepath.Join(scratch, "gotmp"), request.Command.Env["GOTMPDIR"])
	require.Equal(t, "local", request.Command.Env["GOTOOLCHAIN"])
	for _, value := range request.Command.Env {
		require.NotContains(t, value, "/usr/local", "Linux guest paths must not leak into a host check")
	}
	require.NoDirExists(t, scratch, "the scratch directory is removed when the check ends")
}

func TestWindowsCheckFailsClosedWithoutAHostExecutor(t *testing.T) {
	options := withWindowsCheck(t, flowOptions(t), nil)
	calls := []string{}
	options.Runner = normalRunner(t, &calls)
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	_, err = engine.Run(t.Context())
	require.ErrorContains(t, err, "host executor")
}

func TestFailedWindowsCheckRoutesTheSameBoundedRetry(t *testing.T) {
	host := &checkExecutor{fail: 1}
	options := withWindowsCheck(t, flowOptions(t), host)
	calls := []string{}
	options.Runner = normalRunner(t, &calls)
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"analyst", "coder", "coder"}, calls, "a failing Windows check feeds the implementer, then passes")
	require.Equal(t, a2a.TaskStateCompleted, result.Task.Status.State)
	require.Len(t, host.requests, 2)
}

// TestWindowsCheckEndToEndOnTheHost drives the engine's real check path through the real helper: a `go test` found
// on the host PATH runs in a processcontainer over a read-only workspace. Opt in with MINT_MXC_SMOKE_HOST set to a
// helper built from this tree.
func TestWindowsCheckEndToEndOnTheHost(t *testing.T) {
	helper := os.Getenv("MINT_MXC_SMOKE_HOST")
	if helper == "" || runtime.GOOS != "windows" {
		t.Skip("opt-in Windows host check; set MINT_MXC_SMOKE_HOST to a helper built from this tree")
	}
	host, err := mxc.New(mxc.Config{Helper: helper, Backend: "processcontainer", AcceptHostIsolation: true})
	require.NoError(t, err)
	options := withWindowsCheck(t, flowOptions(t), nil)
	options.HostExecutor = host
	options.Runner = runnerFunc(func(context.Context, AgentRequest) (*a2a.Message, error) {
		return nil, errors.New("agents are not used by this test")
	})
	for name, body := range map[string]string{
		"go.mod":      "module example.test/e2e\n\ngo 1.21\n",
		"e2e_test.go": "package e2e\n\nimport \"testing\"\n\nfunc TestOK(t *testing.T) {}\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(options.Workspace, name), []byte(body), 0o600))
	}
	before, err := WorkspaceDigest(options.Workspace)
	require.NoError(t, err)
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	binding := handoff.Binding{Run: "run", Stage: "checks", Sender: "mint", Recipient: "mint", Attempt: 1, Sequence: 1, TaskID: "run", ContextID: "ctx"}
	check := config.Check{Name: "win-test", RunsOn: "windows", Command: []string{"go", "test", "./..."}}
	result, err := engine.execCheck(t.Context(), nil, binding, check)
	require.NoError(t, err)
	require.Zero(t, result.ExitCode, "output: %s\nstderr: %s", result.Output, result.Error)
	require.Contains(t, result.Output, "ok")
	after, err := WorkspaceDigest(options.Workspace)
	require.NoError(t, err)
	require.Equal(t, before, after, "a host check must leave the workspace untouched")
}

func withPrepareStage(t *testing.T, options Options, host rt.Executor) Options {
	t.Helper()
	project := options.Config.Projects[options.Project]
	project.Prepare = []config.Check{{Name: "modules", Command: []string{"go", "mod", "download"}}}
	options.Config.Projects[options.Project] = project
	flow := options.Config.Flows[options.Flow]
	flow.Stages = maps.Clone(flow.Stages)
	flow.Stages["prepare"] = config.Stage{Action: "prepare", Next: "analyze"}
	options.Config.Flows[options.Flow] = flow
	options.HostExecutor = host
	return options
}

func TestPrepareStageRunsOnlineOnTheHostBeforeAnyAgent(t *testing.T) {
	host := &checkExecutor{}
	options := withPrepareStage(t, flowOptions(t), host)
	calls := []string{}
	inner := normalRunner(t, &calls)
	options.Runner = runnerFunc(func(ctx context.Context, request AgentRequest) (*a2a.Message, error) {
		require.Len(t, host.requests, 1, "prepare runs before the first agent")
		return inner(ctx, request)
	})
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, a2a.TaskStateCompleted, result.Task.Status.State)
	require.Equal(t, []string{"analyst", "coder"}, calls)

	request := host.requests[0]
	require.True(t, request.Online, "the prepare command is the only one that gets internet access")
	require.Equal(t, "go", request.Command.Path)
	require.Equal(t, []string{"mod", "download"}, request.Command.Args)
	require.Equal(t, core.NetworkDisabled, request.Policy.Network, "the policy itself still forbids networking")
	require.Contains(t, request.Policy.Filesystem.ReadWrite, options.Workspace)
	cache := filepath.Join(options.Workspace, ".mint-cache")
	require.Equal(t, filepath.Join(cache, "gopath"), request.Command.Env["GOPATH"])
	require.Equal(t, "local", request.Command.Env["GOTOOLCHAIN"])
	require.NotContains(t, request.Command.Env, "GOSUMDB", "module checksums stay verified while online")

	linux := options.Executor.(*checkExecutor)
	require.NotEmpty(t, linux.requests)
	for _, offline := range linux.requests {
		require.False(t, offline.Online, "no offline command ever gets internet access")
	}
}

func TestFailedPrepareStopsTheRunBeforeAnyAgent(t *testing.T) {
	host := &checkExecutor{fail: 1}
	options := withPrepareStage(t, flowOptions(t), host)
	calls := []string{}
	options.Runner = normalRunner(t, &calls)
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	_, err = engine.Run(t.Context())
	require.ErrorContains(t, err, "prepare commands did not succeed")
	require.Empty(t, calls, "no agent runs after a failed prepare")
	require.Empty(t, options.Executor.(*checkExecutor).requests)
}

func TestPrepareStageNeedsTheHostExecutor(t *testing.T) {
	options := withPrepareStage(t, flowOptions(t), nil)
	options.Runner = normalRunner(t, &[]string{})
	_, err := New(t.Context(), options)
	require.ErrorContains(t, err, "host executor")
}

// vendoringExecutor writes a vendor directory into the workspace, as `go mod vendor` would.
type vendoringExecutor struct{ *checkExecutor }

func (e vendoringExecutor) Exec(ctx context.Context, request rt.ExecRequest) (rt.ExecResult, error) {
	dir := filepath.Join(request.Command.Dir, "vendor")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return rt.ExecResult{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "dep.go"), []byte("package dep\n"), 0o600); err != nil {
		return rt.ExecResult{}, err
	}
	return e.checkExecutor.Exec(ctx, request)
}

func TestPrepareOutputBecomesTheBaselineNotAnAgentChange(t *testing.T) {
	options := withPrepareStage(t, flowOptions(t), vendoringExecutor{&checkExecutor{}})
	calls := []string{}
	options.Runner = normalRunner(t, &calls)
	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	require.NotContains(t, engine.baseline, "vendor/dep.go", "the file does not exist before prepare")
	_, err = engine.Run(t.Context())
	require.NoError(t, err)
	require.Contains(t, engine.baseline, "vendor/dep.go", "prepare output is absorbed so it is never published as a change")
	require.NotContains(t, engine.baseline, "result.txt", "the agent's own change is not in the baseline")
}
