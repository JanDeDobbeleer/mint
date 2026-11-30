package broker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/stretchr/testify/require"
)

type fakeExecutor struct {
	err     error
	request rt.ExecRequest
	calls   int
}

func (*fakeExecutor) Name() string { return "fake" }
func (*fakeExecutor) Preflight(_ context.Context, policy core.ExecutionPolicy) error {
	return policy.Validate()
}
func (e *fakeExecutor) Exec(_ context.Context, request rt.ExecRequest) (rt.ExecResult, error) {
	e.request, e.calls = request, e.calls+1
	return rt.ExecResult{Output: "command output", ExitCode: 7}, e.err
}

func newBroker(t *testing.T, writer bool, executor rt.Executor, secrets ...core.Secret) *Broker {
	t.Helper()
	policy := core.ToolPolicy{
		Network: core.NetworkEnabled, Workspace: core.WorkspaceReadOnly,
		Tools: []string{core.ToolRead, core.ToolFetch, core.ToolFinish},
	}
	if writer {
		policy = core.ToolPolicy{
			Network: core.NetworkDisabled, Workspace: core.WorkspaceReadWrite,
			Tools: []string{core.ToolRead, core.ToolEdit, core.ToolExec, core.ToolFinish},
		}
	}
	b, err := New(Options{
		Workspace: t.TempDir(), Owner: "run/stage", Revision: "base", Policy: policy,
		Execution: core.ExecutionPolicy{Network: core.NetworkDisabled}, Executor: executor,
		ProtectedPaths: []string{".mint", ".github/workflows"}, Secrets: secrets,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	return b
}

func invoke(t *testing.T, b *Broker, tool string, input any) (json.RawMessage, error) {
	t.Helper()
	data, err := json.Marshal(input)
	require.NoError(t, err)
	return b.Invoke(context.Background(), tool, data)
}

func TestBrokerEnforcesRolesOnEveryCall(t *testing.T) {
	reader := newBroker(t, false, nil)
	for _, tool := range []string{core.ToolExec, core.ToolEdit, "shell", "mint_finish"} {
		_, err := reader.Invoke(context.Background(), tool, []byte(`{}`))
		require.ErrorIs(t, err, ErrDenied)
	}
	writer := newBroker(t, true, &fakeExecutor{})
	_, err := writer.Invoke(context.Background(), core.ToolFetch, []byte(`{"url":"https://example.com"}`))
	require.ErrorIs(t, err, ErrDenied)
	policy := writer.Policy()
	policy.Tools[0] = core.ToolFetch
	require.True(t, writer.Policy().Allows(core.ToolRead), "the returned tool list is not mutable authority")
}

func TestWorkspaceEditUsesDigestRevisionAndProtectedPaths(t *testing.T) {
	b := newBroker(t, true, nil)
	require.NoError(t, os.WriteFile(filepath.Join(b.options.Workspace, "code.txt"), []byte("before"), 0o600))
	result, err := invoke(t, b, core.ToolRead, readInput{Path: "code.txt"})
	require.NoError(t, err)
	var before readResult
	require.NoError(t, json.Unmarshal(result, &before))
	_, err = invoke(t, b, core.ToolEdit, editInput{Path: "code.txt", Content: "after", Revision: before.Revision})
	require.ErrorContains(t, err, "digest")
	result, err = invoke(t, b, core.ToolEdit, editInput{
		Path: "code.txt", Content: "after", Digest: before.Digest, Revision: before.Revision,
	})
	require.NoError(t, err)
	var after readResult
	require.NoError(t, json.Unmarshal(result, &after))
	require.NotEqual(t, before.Revision, after.Revision)
	_, err = invoke(t, b, core.ToolEdit, editInput{Path: "new.txt", Content: "new", Revision: before.Revision})
	require.ErrorContains(t, err, "revision")
	require.NoError(t, os.Mkdir(filepath.Join(b.options.Workspace, ".mint"), 0o700))
	_, err = invoke(t, b, core.ToolEdit, editInput{Path: ".mint/attack", Content: "x", Revision: after.Revision})
	require.ErrorIs(t, err, ErrDenied)
	data, err := os.ReadFile(filepath.Join(b.options.Workspace, "code.txt"))
	require.NoError(t, err)
	require.Equal(t, "after", string(data))
}

func TestWorkspaceReadsRejectTraversalAliasesAndUnboundedData(t *testing.T) {
	b := newBroker(t, false, nil)
	for _, name := range []string{"../outside", "/etc/passwd", "C:\\secret", ".git/config", "file:stream"} {
		_, err := invoke(t, b, core.ToolRead, readInput{Path: name})
		require.ErrorIs(t, err, ErrDenied)
	}
	require.NoError(t, os.WriteFile(filepath.Join(b.options.Workspace, "large"), []byte(strings.Repeat("x", maxToolBytes+1)), 0o600))
	_, err := invoke(t, b, core.ToolRead, readInput{Path: "large"})
	require.ErrorContains(t, err, "bounded")
	if err := os.Symlink(t.TempDir(), filepath.Join(b.options.Workspace, "link")); err == nil {
		_, err = invoke(t, b, core.ToolRead, readInput{Path: "link"})
		require.ErrorIs(t, err, ErrDenied)
	}
}

func TestOfflineDispatchDoesNotAcceptNetworkOrEnvironmentOverrides(t *testing.T) {
	executor := &fakeExecutor{}
	b := newBroker(t, true, executor)
	_, err := b.Invoke(context.Background(), core.ToolExec, []byte(`{"command":"go","network":"enabled"}`))
	require.Error(t, err)
	require.Zero(t, executor.calls)
	_, err = b.Invoke(context.Background(), core.ToolExec, []byte(`{"command":"go","env":{"GH_TOKEN":"secret"}}`))
	require.Error(t, err)
	_, err = b.Invoke(context.Background(), core.ToolExec, []byte(`{"command":"go","online":true}`))
	require.Error(t, err, "an agent can never ask for internet access")
	require.Zero(t, executor.calls)
	result, err := invoke(t, b, core.ToolExec, execInput{Command: "go", Args: []string{"test", "./..."}, Revision: b.Revision()})
	require.NoError(t, err)
	require.False(t, executor.request.Online, "an ordinary broker never requests internet access")
	require.Equal(t, core.NetworkDisabled, executor.request.Policy.Network)
	require.Empty(t, executor.request.Command.Env)
	require.Equal(t, "run/stage", executor.request.Owner)
	var output rt.ExecResult
	require.NoError(t, json.Unmarshal(result, &output))
	require.Equal(t, 7, output.ExitCode)
	revision := b.Revision()
	executor.err = errors.New("failure with sensitive diagnostics")
	_, err = invoke(t, b, core.ToolExec, execInput{Command: "go", Revision: revision})
	require.ErrorContains(t, err, "offline command execution failed")
	require.NotEqual(t, revision, b.Revision(), "failure may still change workspace")
}

func TestBrokerRedactsSecretsBeforeJSONEncoding(t *testing.T) {
	secret := core.NewSecretString("sensitive\"quoted\nvalue")
	defer secret.Destroy()
	b := newBroker(t, true, nil, secret)
	require.NoError(t, os.WriteFile(filepath.Join(b.options.Workspace, "file"), []byte(secret.Reveal()), 0o600))
	result, err := invoke(t, b, core.ToolRead, readInput{Path: "file"})
	require.NoError(t, err)
	var read readResult
	require.NoError(t, json.Unmarshal(result, &read))
	require.Equal(t, "[REDACTED]", read.Content)
	_, err = invoke(t, b, core.ToolEdit, editInput{Path: "secret.txt", Content: secret.Reveal(), Revision: b.Revision()})
	require.ErrorIs(t, err, ErrDenied)
}

func TestBrokerRejectsWorkspaceOverlappingVault(t *testing.T) {
	workspace := t.TempDir()
	vault := filepath.Join(workspace, "vault")
	require.NoError(t, os.Mkdir(vault, 0o700))
	_, err := New(Options{
		Workspace: workspace, Owner: "run/stage", Revision: "base",
		Policy:    core.ToolPolicy{Network: core.NetworkEnabled, Workspace: core.WorkspaceReadOnly, Tools: []string{core.ToolFinish}},
		Execution: core.ExecutionPolicy{Network: core.NetworkDisabled, Filesystem: core.FSPolicy{Denied: []string{vault}}},
	})
	require.ErrorContains(t, err, "protected root")
}

func TestFinishBindsEvidenceAndFreezesWorkspace(t *testing.T) {
	b := newBroker(t, true, nil)
	result, err := invoke(t, b, core.ToolEdit, editInput{Path: "result.txt", Content: "implemented", Revision: b.Revision()})
	require.NoError(t, err)
	var file readResult
	require.NoError(t, json.Unmarshal(result, &file))
	binding := handoff.Binding{
		Run: "run", Stage: "implement", Sender: "coder", Recipient: "checks",
		TaskID: "task", ContextID: "context", Attempt: 1, Sequence: 1,
	}
	payload := handoff.Payload{
		SchemaVersion: handoff.SchemaVersion, Kind: handoff.KindImplementation,
		Summary: "Implemented the requested change.", ArtifactRefs: []string{file.ArtifactID},
	}
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	message, err := b.Finish(binding, "message", data, handoff.KindImplementation, handoff.NewValidator())
	require.NoError(t, err)
	require.Equal(t, "task", string(message.TaskID))
	_, err = invoke(t, b, core.ToolEdit, editInput{Path: "late.txt", Content: "late", Revision: b.Revision()})
	require.ErrorIs(t, err, ErrDenied)
	_, err = b.Finish(binding, "replay", data, handoff.KindImplementation, handoff.NewValidator())
	require.ErrorIs(t, err, ErrDenied)
}

func TestOnlineIsOnlyForwardedByABrokerMintMarksOnline(t *testing.T) {
	executor := &fakeExecutor{}
	b, err := New(Options{
		Workspace: t.TempDir(), Owner: "run/prepare", Revision: "base", Online: true,
		Policy: core.ToolPolicy{
			Network: core.NetworkDisabled, Workspace: core.WorkspaceReadWrite,
			Tools: []string{core.ToolExec, core.ToolFinish},
		},
		Execution: core.ExecutionPolicy{Network: core.NetworkDisabled}, Executor: executor,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	_, err = invoke(t, b, core.ToolExec, execInput{Command: "go", Args: []string{"mod", "download"}, Revision: b.Revision()})
	require.NoError(t, err)
	require.True(t, executor.request.Online)
	require.Equal(t, core.NetworkDisabled, executor.request.Policy.Network, "the policy itself still forbids networking")
}
