package mint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	githubaction "github.com/JanDeDobbeleer/mint/internal/action/github"
	"github.com/JanDeDobbeleer/mint/internal/agent/copilot"
	"github.com/JanDeDobbeleer/mint/internal/broker"
	daemonconfig "github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/runtime/mxc"
	"github.com/JanDeDobbeleer/mint/internal/vault"
)

const runHelp = `mint run executes a split-plane flow without Docker.

Usage:
  mint run --config PATH --project NAME --workspace PATH --prompt TEXT [options]
  mint run --config PATH --resume CHECKPOINT [options]

Options:
  --flow NAME             Configured flow (default: local)
  --stage NAME            Explicit entry stage
  --copilot PATH          Trusted absolute Copilot runtime executable
  --mxc-helper PATH       Trusted absolute mint-mxc helper
  --github-credential NAME Named fine-grained PAT for scoped private reads/draft PRs
  --github-app            Use the enrolled App with repository/role-scoped leases
  --preflight             Certify runtime/controller capabilities without model calls

The version 2 configuration declares tool roles, approved executables, and staged
offline dependencies. Mint copies workspace files without .git into a persistent
private execution directory; it never runs host bootstrap or package scripts.
Cloud model calls use named vault credentials from isolated controller storage.
Online readers cannot execute or edit; commands and checks always use offline MXC.
Results contain canonical A2A tasks, handoffs, artifact references, and workspace paths.
Local checkpoints are signed and can resume nonterminal local flows with fresh
controllers. Publishing/approval actions require their own trusted handlers.
`

type localAgentRunner struct {
	credentials map[string]core.Secret
	runtimePath string
}

func (r localAgentRunner) Run(ctx context.Context, request flow.AgentRequest) (*a2a.Message, error) {
	if request.Profile.Adapter != "copilot" {
		return nil, errors.New("requested controller adapter is unavailable")
	}
	controller, err := copilot.NewController(copilot.ControllerOptions{
		Broker: request.Broker, Binding: request.Binding, ExpectedKind: request.ExpectedKind,
		Validator: handoff.NewValidator(), Model: request.Profile.Model,
		StateDirectory: request.StateDirectory, RuntimePath: r.runtimePath,
		SessionID:  fmt.Sprintf("mint-%s-%d", request.Binding.Run, request.Binding.Sequence),
		Credential: r.credentials[request.Profile.Credential],
	})
	if err != nil {
		return nil, err
	}
	return controller.Run(ctx, request.Prompt)
}

type runOptions struct {
	configPath       string
	project          string
	flow             string
	stage            string
	workspace        string
	prompt           string
	copilot          string
	helper           string
	resume           string
	githubCredential string
	preflight        bool
	githubApp        bool
	explicitProject  bool
	explicitFlow     bool
}

func parseRunOptions(args []string, stderr io.Writer) (runOptions, error) {
	options := runOptions{}
	flags := flag.NewFlagSet("mint run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&options.configPath, "config", "", "version 2 configuration")
	flags.StringVar(&options.project, "project", "", "configured project")
	flags.StringVar(&options.flow, "flow", "local", "configured flow")
	flags.StringVar(&options.stage, "stage", "", "entry stage")
	flags.StringVar(&options.workspace, "workspace", "", "pre-staged workspace")
	flags.StringVar(&options.prompt, "prompt", "", "operator task")
	flags.StringVar(&options.copilot, "copilot", "", "trusted controller runtime")
	flags.StringVar(&options.helper, "mxc-helper", "", "trusted MXC helper")
	flags.StringVar(&options.resume, "resume", "", "signed local checkpoint")
	flags.StringVar(&options.githubCredential, "github-credential", "", "named repository-scoped GitHub credential")
	flags.BoolVar(&options.preflight, "preflight", false, "capability preflight only")
	flags.BoolVar(&options.githubApp, "github-app", false, "enrolled GitHub App authentication")
	flags.Usage = func() { _, _ = fmt.Fprint(stderr, runHelp) }
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	if flags.NArg() != 0 {
		return options, errors.New("mint run does not accept positional or credential values")
	}
	flags.Visit(func(value *flag.Flag) {
		if value.Name == "flow" {
			options.explicitFlow = true
		}
		if value.Name == "project" {
			options.explicitProject = true
		}
	})
	if options.resume != "" && (options.stage != "" || options.preflight) {
		return options, errors.New("resume cannot change entry stages or use preflight-only mode")
	}
	if options.githubApp && options.githubCredential != "" {
		return options, errors.New("app mode and named GitHub PAT mode are mutually exclusive")
	}
	if options.resume == "" && options.workspace == "" {
		return options, errors.New("mint run requires a pre-staged workspace")
	}
	if !options.preflight && options.resume == "" && options.prompt == "" {
		return options, errors.New("mint run requires an operator task")
	}
	for _, path := range []string{options.helper, options.copilot} {
		if path != "" && !filepath.IsAbs(path) {
			return options, errors.New("trusted executable paths must be absolute")
		}
	}
	if options.githubCredential != "" {
		if options.githubCredential == vault.GitHubAppPrivateKey {
			return options, errors.New("app private keys cannot be used as GitHub PAT credentials")
		}
		if strings.HasPrefix(options.githubCredential, "github_pat_") || strings.HasPrefix(options.githubCredential, "ghp_") {
			return options, errors.New("provide a vault credential name, not a GitHub token")
		}
		if err := vault.ValidName(options.githubCredential); err != nil {
			return options, errors.New("GitHub credentials are supplied by vault name, never as token arguments")
		}
	}
	return options, nil
}

func runFlow(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (returned error) {
	options, err := parseRunOptions(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	dir, err := configDirectory()
	if err != nil {
		return err
	}
	if options.configPath == "" {
		options.configPath = daemonconfig.DefaultPath(dir)
	}
	configData, err := readRunFile(options.configPath, 1<<20)
	if err != nil {
		return errors.New("cannot bind the loaded configuration")
	}
	cfg, err := daemonconfig.Parse(configData, "mint.yaml", daemonconfig.Options{Daemon: true})
	if err != nil {
		return err
	}
	configSum := sha256.Sum256(configData)
	configDigest := hex.EncodeToString(configSum[:])
	if options.project == "" && len(cfg.Projects) == 1 {
		for name := range cfg.Projects {
			options.project = name
		}
	}
	if _, ok := cfg.Projects[options.project]; !ok && options.resume == "" {
		return errors.New("a configured project is required")
	}
	if options.helper == "" {
		options.helper = cfg.Execution.Helper
	}
	if options.githubApp && cfg.GitHubApp == nil {
		return errors.New("app mode requires configured App identifiers")
	}
	executor, err := mxc.New(mxc.Config{
		Helper: options.helper, Backend: cfg.Execution.Backend, Image: cfg.Execution.Image,
		ImageTar: cfg.Execution.ImageTar, StoragePath: cfg.Execution.StoragePath,
	})
	if err != nil {
		return err
	}
	hostExecutor, err := newHostExecutor(cfg, options.helper)
	if err != nil {
		return err
	}
	stateRoot := cfg.StateDirectory
	if stateRoot == "" {
		stateRoot = filepath.Join(dir, "runs")
	}
	if !filepath.IsAbs(stateRoot) {
		return errors.New("controller state directory must be absolute")
	}
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		return errors.New("cannot initialize local run storage")
	}
	runDir, err := os.MkdirTemp(stateRoot, "run-")
	if err != nil {
		return errors.New("cannot allocate local run storage")
	}
	retain := false
	ownedWorkspace := ""
	defer func() {
		if errors.Is(returned, core.ErrUnverifiedShutdown) {
			retain = true
			returned = errors.Join(returned, fmt.Errorf("retained local run storage: %s", runDir))
			if ownedWorkspace != "" {
				returned = errors.Join(returned, fmt.Errorf("retained offline workspace: %s", ownedWorkspace))
			}
		}
		if !retain {
			_ = os.RemoveAll(runDir)
			if ownedWorkspace != "" {
				_ = os.RemoveAll(ownedWorkspace)
			}
		}
	}()
	configPath, err := filepath.Abs(options.configPath)
	if err != nil {
		return errors.New("cannot resolve operator configuration path")
	}
	denied := []string{dir, stateRoot, configPath}
	if home, err := os.UserHomeDir(); err == nil {
		denied = append(denied, filepath.Join(home, ".copilot"))
	}
	if home := os.Getenv("COPILOT_HOME"); filepath.IsAbs(home) {
		denied = append(denied, home)
	}
	if legacy, err := readConfig(dir); err == nil && legacy.LegacyKeyFile != "" {
		denied = append(denied, filepath.Dir(legacy.LegacyKeyFile))
	}
	runner := localAgentRunner{runtimePath: options.copilot, credentials: make(map[string]core.Secret)}
	var signing core.Secret
	var checkpoint *flow.Checkpoint
	var githubToken core.Secret
	var appKey core.Secret
	var cacheKey core.Secret
	secrets := []core.Secret{}
	if !options.preflight {
		store, err := vault.Unlock(dir, passwordPrompter{terminalPrompter{stdin: stdin, stderr: stderr}})
		if err != nil {
			return err
		}
		defer store.Close()
		signing, err = store.StateSigningKey()
		if err != nil {
			return err
		}
		defer signing.Destroy()
		secrets = append(secrets, signing)
		cacheKey, err = store.DeriveKey(githubapi.CacheKeyInfo, 32)
		if err != nil {
			return err
		}
		defer cacheKey.Destroy()
		if options.resume != "" {
			data, err := readRunFile(options.resume, 64<<20)
			if err != nil {
				return errors.New("cannot read local run checkpoint")
			}
			checkpoint, err = flow.DecodeCheckpoint(data, signing, configDigest)
			if err != nil {
				return err
			}
			if (options.explicitProject && options.project != checkpoint.Result.Project) ||
				(options.explicitFlow && options.flow != checkpoint.Result.Flow) {
				return errors.New("resume cannot change the signed project or flow")
			}
			options.project, options.flow = checkpoint.Result.Project, checkpoint.Result.Flow
			denied = append(denied, checkpoint.Result.DeniedPaths...)
		}
		names, err := flow.AgentNames(cfg, options.flow)
		if err != nil {
			return err
		}
		for _, name := range names {
			profile := cfg.Agents[name]
			if _, exists := runner.credentials[profile.Credential]; exists {
				continue
			}
			if profile.Credential == "" {
				return errors.New("daemon profiles require named provider credentials")
			}
			credential, err := store.Get(profile.Credential)
			if err != nil {
				return errors.New("required named provider credential is unavailable")
			}
			defer credential.Destroy()
			runner.credentials[profile.Credential] = credential
			secrets = append(secrets, credential)
		}
		if options.githubCredential != "" {
			githubToken, err = store.Get(options.githubCredential)
			if err != nil {
				return errors.New("named GitHub credential is unavailable")
			}
			defer githubToken.Destroy()
			secrets = append(secrets, githubToken)
		}
		if options.githubApp {
			appKey, err = store.Get(vault.GitHubAppPrivateKey)
			if err != nil {
				return errors.New("enrolled App key is unavailable")
			}
			defer appKey.Destroy()
			secrets = append(secrets, appKey)
		}
	}
	workspace := options.workspace
	if options.resume != "" {
		if options.preflight {
			return errors.New("resume requires authentication, not preflight-only mode")
		}
		if workspace != "" && workspace != checkpoint.Result.Workspace {
			return errors.New("resume cannot change the bound workspace")
		}
		workspace = checkpoint.Result.Workspace
		options.project, options.flow = checkpoint.Result.Project, checkpoint.Result.Flow
	} else {
		workspace, err = flow.PrepareWorkspace(workspace, denied)
		if err != nil {
			return err
		}
		ownedWorkspace = workspace
		if original, err := filepath.Abs(options.workspace); err == nil {
			denied = append(denied, original)
		}
	}
	if options.preflight {
		return preflightFlow(ctx, cfg, options, executor, hostExecutor, workspace, runDir, denied, stdout)
	}
	checkpointPath := filepath.Join(runDir, "checkpoint.json")
	var actions flow.Actions
	fetchCredentials := []broker.FetchCredential{}
	if !githubToken.IsZero() || options.githubApp {
		github, err := newRunGitHub(cfg, options.project, githubToken, appKey, cacheKey, dir, options.githubApp)
		if err != nil {
			return err
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			returned = errors.Join(returned, github.Close(cleanup))
		}()
		actions = githubaction.NewWithClient(github.client, signing, secrets...)
		fetchCredentials = append(fetchCredentials, broker.FetchCredential{
			Host: "api.github.com", PathPrefix: "/repos/" + strings.TrimPrefix(cfg.Projects[options.project].Repo, "github.com/"),
			Read: github.Fetch,
		})
	}
	var engine *flow.Engine
	engine, err = flow.New(ctx, flow.Options{
		Config: cfg, Project: options.project, Flow: options.flow, Start: options.stage, Workspace: workspace,
		StateDirectory: runDir, Prompt: options.prompt, DeniedPaths: denied, Secrets: secrets,
		Runner: runner, Executor: executor, HostExecutor: hostExecutor, Resume: checkpoint, Actions: actions, FetchCredentials: fetchCredentials,
		Checkpoint: func(result *flow.Result) error {
			replay, err := engine.ReplaySnapshot()
			if err != nil {
				return err
			}
			digest, err := flow.WorkspaceDigest(workspace)
			if err != nil {
				return err
			}
			return flow.SaveCheckpoint(checkpointPath, flow.Checkpoint{
				Result: result, Replay: replay, ConfigDigest: configDigest, WorkspaceDigest: digest, CheckedDigest: engine.CheckedDigest(),
			}, signing)
		},
	})
	if err != nil {
		return err
	}
	retain = true
	result, runErr := engine.Run(ctx)
	if result != nil {
		if err := json.NewEncoder(stdout).Encode(map[string]any{
			"result": result, "checkpoint": checkpointPath,
		}); err != nil {
			return errors.New("cannot report structured run result")
		}
	}
	return runErr
}

func preflightFlow(ctx context.Context, cfg *daemonconfig.Config, options runOptions, executor, hostExecutor rt.Executor,
	workspace, runDir string, denied []string, stdout io.Writer) error {
	engine, err := flow.New(ctx, flow.Options{
		Config: cfg, Project: options.project, Flow: options.flow, Start: options.stage, Workspace: workspace,
		StateDirectory: runDir, DeniedPaths: denied, Runner: localAgentRunner{}, Executor: executor, HostExecutor: hostExecutor, Actions: capabilityActions{},
	})
	if err != nil {
		return err
	}
	err = engine.Probe(ctx, func(ctx context.Context, request flow.AgentRequest) error {
		controller, err := copilot.NewController(copilot.ControllerOptions{
			Broker: request.Broker, Binding: request.Binding, ExpectedKind: request.ExpectedKind, Model: request.Profile.Model,
			StateDirectory: request.StateDirectory, SessionID: "mint-preflight-" + request.Name, RuntimePath: options.copilot,
		})
		if err == nil {
			err = controller.Preflight(ctx)
		}
		return err
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(map[string]any{"preflight": "passed", "executor": executor.Name(), "network": "disabled", "publication": "not authenticated by capability-only preflight"})
}

type capabilityActions struct{}

func (capabilityActions) Preflight(_ context.Context, request flow.ActionRequest) error {
	if request.Stage.Action != "github.open-pr" {
		return errors.New("unsupported publication action")
	}
	return nil
}
func (capabilityActions) Run(context.Context, flow.ActionRequest) (flow.ActionResult, error) {
	return flow.ActionResult{}, errors.New("capability preflight cannot publish")
}

func readRunFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("run input must be a bounded regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open run input")
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("run input exceeds its byte budget")
	}
	return data, nil
}
