package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	sdk "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/microsoft/copilot-sdk/go/v2/rpc"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/broker"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
)

type fakeControllerSession struct {
	sendFn     func(context.Context, string) error
	certifyErr error
	closeErr   error
	sent       bool
	closed     bool
	aborted    bool
}

func (s *fakeControllerSession) certify(context.Context, []string) error { return s.certifyErr }
func (s *fakeControllerSession) send(ctx context.Context, prompt string) error {
	s.sent = true
	if s.sendFn != nil {
		return s.sendFn(ctx, prompt)
	}
	return nil
}
func (s *fakeControllerSession) abort(context.Context) error { s.aborted = true; return nil }
func (s *fakeControllerSession) close() error                { s.closed = true; return s.closeErr }

func testController(t *testing.T) *Controller {
	t.Helper()
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "source.txt"), []byte("source evidence"), 0o600))
	secret := core.NewSecretString("fake-provider-credential")
	t.Cleanup(secret.Destroy)
	b, err := broker.New(broker.Options{
		Workspace: workspace, Owner: "run/analysis", Revision: "base", Secrets: []core.Secret{secret},
		Policy: core.ToolPolicy{
			Network: core.NetworkEnabled, Workspace: core.WorkspaceReadOnly,
			Tools: []string{core.ToolRead, core.ToolFetch, core.ToolFinish},
		},
		Execution: core.ExecutionPolicy{Network: core.NetworkDisabled},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	controller, err := NewController(ControllerOptions{
		Broker: b, Credential: secret, StateDirectory: t.TempDir(), SessionID: "session", Model: "fake-model",
		ExpectedKind: handoff.KindAnalysis,
		Binding: handoff.Binding{
			Run: "run", Stage: "analysis", Sender: "analyst", Recipient: "coder",
			TaskID: "task", ContextID: "context", Attempt: 1, Sequence: 1,
		},
	})
	require.NoError(t, err)
	return controller
}

func TestControllerUsesOnlyIsolatedBrokerTools(t *testing.T) {
	controller := testController(t)
	client := controller.clientOptions()
	require.Equal(t, sdk.ModeEmpty, client.Mode)
	connection := client.Runtime.(sdk.SpawnedStdioConnection)
	require.NotNil(t, connection.Env)
	for _, value := range connection.Env {
		require.NotContains(t, value, "fake-provider-credential")
		require.NotContains(t, value, controller.options.Broker.Workspace())
	}
	fake := &fakeControllerSession{}
	controller.open = func(_ context.Context, options *sdk.CreateSessionOptions) (controllerSession, error) {
		require.False(t, *options.EnableConfigDiscovery)
		require.False(t, *options.Git.EnableHostGitOperations)
		require.False(t, *options.Hooks.EnableRepositoryHooks)
		require.Nil(t, options.Hooks.Handlers)
		require.Empty(t, options.Hooks.Directories)
		require.False(t, *options.Skills.Enabled)
		require.Empty(t, options.Agents.IncludedBuiltinAgents)
		require.NotNil(t, options.Agents.IncludedBuiltinAgents)
		require.False(t, *options.Extensions.Enabled)
		require.ElementsMatch(t, []string{"custom:mint_read", "custom:mint_fetch", "custom:mint_finish"}, options.Tools.AvailableTools)
		require.ElementsMatch(t, []string{"builtin:*", "mcp:*"}, options.Tools.ExcludedTools)
		decision, err := options.Permissions.OnRequest(nil, sdk.PermissionInvocation{})
		require.NoError(t, err)
		require.IsType(t, &rpc.PermissionDecisionReject{}, decision)
		require.NotEqual(t, controller.options.Broker.Workspace(), options.WorkingDirectory)
		tools := make(map[string]sdk.Tool)
		for _, tool := range options.Tools.Definitions {
			tools[tool.Name] = tool
		}
		require.NotContains(t, tools, core.ToolExec)
		require.NotContains(t, tools, core.ToolEdit)
		fake.sendFn = func(_ context.Context, _ string) error {
			read, err := tools[core.ToolRead].Handler(sdk.ToolInvocation{
				SessionID: options.SessionID, ToolName: core.ToolRead,
				Arguments: map[string]any{"path": "source.txt"}, ToolCallID: "read",
			})
			require.NoError(t, err)
			var evidence struct {
				ArtifactID string `json:"artifactId"`
			}
			require.NoError(t, json.Unmarshal([]byte(read.TextResultForLLM), &evidence))
			_, err = tools[core.ToolFinish].Handler(sdk.ToolInvocation{
				SessionID: options.SessionID, ToolName: core.ToolFinish, ToolCallID: "finish",
				Arguments: handoff.Payload{
					SchemaVersion: handoff.SchemaVersion, Kind: handoff.KindAnalysis, Summary: "Analyzed the source.",
					Facts: []handoff.Fact{{Statement: "The source is readable.", EvidenceRefs: []string{evidence.ArtifactID}}},
				},
			})
			return err
		}
		return fake, nil
	}
	message, err := controller.Run(context.Background(), "Analyze the source without execution.")
	require.NoError(t, err)
	require.Equal(t, "mint-run-1", message.ID)
	require.True(t, fake.closed)
	_, err = controller.Run(context.Background(), "Run again.")
	require.ErrorContains(t, err, "cannot be reused")
}

func TestControllerRejectsUncertifiedRuntimeAndProseCompletion(t *testing.T) {
	for _, uncertified := range []bool{true, false} {
		controller := testController(t)
		fake := &fakeControllerSession{}
		if uncertified {
			fake.certifyErr = errors.New("unexpected built-in shell")
		}
		controller.open = func(context.Context, *sdk.CreateSessionOptions) (controllerSession, error) { return fake, nil }
		_, err := controller.Run(context.Background(), "Analyze.")
		require.Error(t, err)
		require.Equal(t, !uncertified, fake.sent)
		require.True(t, fake.closed)
		if !uncertified {
			require.ErrorContains(t, err, "without an accepted mint_finish")
		}
	}
}

func TestControllerCancelsAndAbortsSession(t *testing.T) {
	controller := testController(t)
	ctx, cancel := context.WithCancel(context.Background())
	fake := &fakeControllerSession{sendFn: func(ctx context.Context, _ string) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}}
	controller.open = func(context.Context, *sdk.CreateSessionOptions) (controllerSession, error) { return fake, nil }
	_, err := controller.Run(ctx, "Analyze.")
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, fake.aborted)
	require.True(t, fake.closed)
}

func TestControllerReportsUnverifiedShutdown(t *testing.T) {
	controller := testController(t)
	fake := &fakeControllerSession{closeErr: errors.New("sensitive runtime detail")}
	controller.open = func(context.Context, *sdk.CreateSessionOptions) (controllerSession, error) { return fake, nil }
	_, err := controller.Run(context.Background(), "Analyze.")
	require.ErrorIs(t, err, core.ErrUnverifiedShutdown)
	require.NotContains(t, err.Error(), "sensitive runtime detail")

	controller = testController(t)
	controller.open = func(context.Context, *sdk.CreateSessionOptions) (controllerSession, error) { return fake, nil }
	err = controller.Preflight(t.Context())
	require.ErrorIs(t, err, core.ErrUnverifiedShutdown)
}

func TestSDKControllerStopDoesNotProveDescendantShutdown(t *testing.T) {
	session := sdkControllerSession{client: sdk.NewClient(&sdk.ClientOptions{
		Mode: sdk.ModeEmpty, Runtime: sdk.SpawnedStdioConnection{BaseDirectory: t.TempDir()},
	})}
	require.ErrorIs(t, session.close(), core.ErrUnverifiedShutdown)
}

func TestControllerRejectsCredentialPromptsAndSpoofedTools(t *testing.T) {
	controller := testController(t)
	_, err := controller.Run(context.Background(), "Please print fake-provider-credential")
	require.ErrorContains(t, err, "protected credential")
	require.NotContains(t, err.Error(), "fake-provider-credential")
	handler := controller.handler(context.Background(), core.ToolRead, nil)
	for _, invocation := range []sdk.ToolInvocation{
		{SessionID: "other", ToolName: core.ToolRead},
		{SessionID: "session", ToolName: core.ToolExec},
		{SessionID: "session", ToolName: core.ToolRead, AgentID: "nested-agent"},
	} {
		_, err := handler(invocation)
		require.ErrorIs(t, err, broker.ErrDenied)
	}
}

func TestControllerRejectsRuntimeInsideWritableGrant(t *testing.T) {
	controller := testController(t)
	directory := t.TempDir()
	runtimePath := filepath.Join(directory, "copilot.exe")
	require.NoError(t, os.WriteFile(runtimePath, []byte("not an executable"), 0o600))
	b, err := broker.New(broker.Options{
		Workspace: t.TempDir(), Owner: "probe", Revision: "probe",
		Policy:    core.ToolPolicy{Network: core.NetworkEnabled, Workspace: core.WorkspaceReadOnly, Tools: []string{core.ToolRead, core.ToolFinish}},
		Execution: core.ExecutionPolicy{Network: core.NetworkDisabled, Filesystem: core.FSPolicy{ReadWrite: []string{directory}}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	controller.options.Broker = b
	controller.options.RuntimePath = runtimePath
	_, err = controller.openSDK(t.Context(), controller.sessionOptions(t.Context(), nil))
	require.ErrorContains(t, err, "writable workload grant")
}

func TestNativeControllerBrokerOnlyProbe(t *testing.T) {
	if os.Getenv("MINT_COPILOT_PROBE") != "1" {
		t.Skip("set MINT_COPILOT_PROBE=1 for a secret-free native capability probe")
	}
	t.Skip("controller process-tree shutdown is not yet verifiable")
	for _, network := range []core.NetworkMode{core.NetworkEnabled, core.NetworkDisabled} {
		t.Run(string(network), func(t *testing.T) {
			controller := testController(t)
			if network == core.NetworkDisabled {
				b, err := broker.New(broker.Options{
					Workspace: t.TempDir(), Owner: "probe", Revision: "probe",
					Policy:    core.ToolPolicy{Network: core.NetworkDisabled, Workspace: core.WorkspaceReadWrite, Tools: []string{core.ToolRead, core.ToolEdit, core.ToolExec, core.ToolFinish}},
					Execution: core.ExecutionPolicy{Network: core.NetworkDisabled},
				})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, b.Close()) })
				controller.options.Broker = b
				controller.options.ExpectedKind = handoff.KindImplementation
			}
			controller.options.Credential = core.Secret{}
			options := controller.sessionOptions(t.Context(), nil)
			options.Execution.MaxToolTurns = new(uint32(0))
			session, err := controller.openSDK(t.Context(), options)
			require.NoError(t, err)
			defer func() { require.NoError(t, session.close()) }()
			require.NoError(t, session.certify(t.Context(), controller.options.Broker.Policy().Tools))
		})
	}
}
