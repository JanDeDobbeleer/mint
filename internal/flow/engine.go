// Package flow routes validated in-process A2A handoffs through split-plane stages.
package flow

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/JanDeDobbeleer/mint/internal/broker"
	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/secretfilter"
)

const maxStages = 128
const maxRunArtifacts = 16 << 20

var ErrInputRequired = errors.New("offline flow needs approved dependencies or additional operator input")
var ErrRetry = errors.New("durable flow requires a retry")

func AgentNames(cfg *config.Config, flowName string) ([]string, error) {
	graph, exists := cfg.Flows[flowName]
	if !exists {
		return nil, errors.New("unknown configured flow")
	}
	names := map[string]bool{}
	for _, stage := range graph.Stages {
		chain := map[string]bool{}
		for name := stage.Agent; name != ""; {
			if chain[name] {
				return nil, errors.New("agent fallback cycle")
			}
			profile, exists := cfg.Agents[name]
			if !exists {
				return nil, errors.New("unknown flow agent")
			}
			chain[name], names[name] = true, true
			name = profile.Fallback
		}
	}
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	slices.Sort(result)
	return result, nil
}

type AgentRequest struct {
	Broker         *broker.Broker
	ExpectedKind   handoff.Kind
	Name           string
	Prompt         string
	StateDirectory string
	Profile        config.Agent
	Binding        handoff.Binding
}

type AgentRunner interface {
	Run(context.Context, AgentRequest) (*a2a.Message, error)
}

type ActionRequest struct {
	Config        *config.Config
	Baseline      map[string]File
	Flow          string
	Run           string
	Workspace     string
	CheckedDigest string
	Stage         config.Stage
	Binding       handoff.Binding
	Project       config.Project
}

type ActionResult struct {
	Summary string
	Data    []byte
}

type Actions interface {
	Preflight(context.Context, ActionRequest) error
	Run(context.Context, ActionRequest) (ActionResult, error)
}

type RecoverableActions interface {
	Actions
	Recover(context.Context, ActionRequest) error
}

type Waiter interface {
	Preflight(context.Context, ActionRequest) error
	Ready(context.Context, ActionRequest) (bool, error)
}

type Options struct {
	Config           *config.Config
	Runner           AgentRunner
	Executor         rt.Executor
	HostExecutor     rt.Executor // runs `runs_on: windows` checks on the host; nil when none is configured
	Actions          Actions
	Waiter           Waiter
	Checkpoint       func(*Result) error
	Resume           *Checkpoint
	Run              string
	Project          string
	Flow             string
	Start            string
	Workspace        string
	StateDirectory   string
	Prompt           string
	Feedback         string
	DeniedPaths      []string
	Secrets          []core.Secret
	FetchCredentials []broker.FetchCredential
	Durable          bool
}

type Step struct {
	Message   *a2a.Message                `json:"message"`
	Artifacts map[string]handoff.Artifact `json:"artifacts"`
	Stage     string                      `json:"stage"`
	Binding   handoff.Binding             `json:"binding"`
	Attempt   int                         `json:"attempt"`
}

type Result struct {
	AgentSession string               `json:"agentSession,omitempty"`
	WaitSince    map[string]time.Time `json:"waitSince,omitempty"`
	RetryAt      *time.Time           `json:"retryAt,omitempty"`
	Task         *a2a.Task            `json:"task"`
	Attempts     map[string]int       `json:"attempts"`
	Retries      map[string]int       `json:"retries"`
	Run          string               `json:"run"`
	Workspace    string               `json:"workspace"`
	Stage        string               `json:"stage"`
	RetryStage   string               `json:"retryStage,omitempty"`
	Project      string               `json:"project"`
	Flow         string               `json:"flow"`
	Prompt       string               `json:"prompt"`
	Steps        []Step               `json:"steps"`
	DeniedPaths  []string             `json:"deniedPaths"`
	Sequence     uint64               `json:"sequence"`
	RetryCount   int                  `json:"retryCount,omitempty"`
}

type Engine struct {
	baseline  map[string]File
	validator *handoff.Validator
	result    *Result
	resume    *Checkpoint
	start     string
	checked   string
	options   Options
	flow      config.Flow
	project   config.Project
	artifacts int
}

func New(ctx context.Context, options Options) (*Engine, error) {
	if options.Config == nil || options.Config.Version != config.DaemonVersion {
		return nil, errors.New("split-plane flows require version 2 configuration")
	}
	if options.Run != "" {
		id, err := hex.DecodeString(options.Run)
		if err != nil || len(id) != 16 || hex.EncodeToString(id) != options.Run {
			return nil, errors.New("flow run identity must be 32 lowercase hexadecimal characters")
		}
	}
	if secretfilter.Redact(options.Prompt, options.Secrets) != options.Prompt ||
		len(options.Feedback) > 1<<20 || secretfilter.Redact(options.Feedback, options.Secrets) != options.Feedback {
		return nil, errors.New("operator task contains a protected credential")
	}
	if options.Resume != nil {
		if options.Resume.Result == nil {
			return nil, errors.New("resume checkpoint is missing its run result")
		}
		options.DeniedPaths = append(slices.Clone(options.DeniedPaths), options.Resume.Result.DeniedPaths...)
	}
	project, ok := options.Config.Projects[options.Project]
	if !ok {
		return nil, errors.New("unknown flow project")
	}
	graph, ok := options.Config.Flows[options.Flow]
	if !ok || len(graph.Stages) == 0 || len(graph.Stages) > maxStages {
		return nil, errors.New("unknown, empty, or oversized flow")
	}
	workspace, err := filepath.Abs(options.Workspace)
	if err != nil {
		return nil, errors.New("invalid offline workspace")
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil || !filepath.IsAbs(options.StateDirectory) {
		return nil, errors.New("flow needs resolved workspace and absolute controller storage")
	}
	options.Workspace = workspace
	for _, path := range append(slices.Clone(options.DeniedPaths), options.StateDirectory) {
		resolved, err := filepath.Abs(path)
		if err != nil {
			return nil, errors.New("invalid protected directory")
		}
		if canonical, err := filepath.EvalSymlinks(resolved); err == nil {
			resolved = canonical
		}
		if pathOverlap(workspace, resolved) {
			return nil, errors.New("workload overlaps a protected controller or credential root")
		}
	}
	if err := os.MkdirAll(options.StateDirectory, 0o700); err != nil {
		return nil, errors.New("cannot initialize controller storage")
	}
	start, err := entry(graph, options.Start)
	if err != nil {
		return nil, err
	}
	baseline, err := Snapshot(workspace)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"build", "gopath", "temp"} {
		if err := os.MkdirAll(filepath.Join(workspace, ".mint-cache", name), 0o700); err != nil {
			return nil, errors.New("cannot initialize private offline caches")
		}
	}
	engine := &Engine{
		options: options, project: project, flow: graph, start: start, baseline: baseline,
		validator: handoff.NewValidator(),
	}
	if options.Durable {
		hooks := options.Config.Hooks
		for _, hook := range []*config.Hook{hooks.BeforeStage, hooks.AfterStage, hooks.OnFail, hooks.OnDone, hooks.BeforeRemove} {
			if hook == nil {
				continue
			}
			if len(hook.Command) == 0 || options.Config.Execution.Commands[hook.Command[0]] == "" {
				return nil, errors.New("lifecycle hook requires an explicitly approved offline executable")
			}
			if err := engine.preflightExecution(ctx, project.Sandbox); err != nil {
				return nil, err
			}
		}
	}
	names, err := AgentNames(options.Config, options.Flow)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		profile := options.Config.Agents[name]
		if _, err := options.Config.AgentPolicy(name); err != nil {
			return nil, err
		}
		if _, ok := profilePrompt(profile.Prompt); !ok || profile.Resume || profile.Adapter != "copilot" {
			return nil, errors.New("local controllers require the Copilot adapter, built-in prompts, and fresh sessions")
		}
		if profile.ToolPolicy().Allows(core.ToolExec) {
			if err := engine.preflightExecution(ctx, profile.Sandbox); err != nil {
				return nil, err
			}
		}
	}
	for _, stage := range graph.Stages {
		switch {
		case stage.Agent != "":
			profile, ok := options.Config.Agents[stage.Agent]
			if !ok || options.Runner == nil {
				return nil, errors.New("flow has an unavailable agent adapter")
			}
			if _, err := options.Config.AgentPolicy(stage.Agent); err != nil {
				return nil, err
			}
			if _, ok := profilePrompt(profile.Prompt); !ok || profile.Resume || len(stage.With) != 0 {
				return nil, errors.New("local controllers require a built-in prompt, fresh sessions, and no stage parameters")
			}
			if profile.ToolPolicy().Allows(core.ToolExec) {
				if err := engine.preflightExecution(ctx, profile.Sandbox); err != nil {
					return nil, err
				}
			}
		case stage.Action == "prepare":
			if len(project.Prepare) == 0 || len(project.Prepare) > 16 {
				return nil, errors.New("prepare stage requires between 1 and 16 configured prepare commands")
			}
			if len(stage.With) != 0 {
				return nil, errors.New("prepare stage does not accept action parameters")
			}
			if options.HostExecutor == nil {
				return nil, errors.New("prepare stage needs the host executor, which is not configured")
			}
		case stage.Action == "checks":
			if len(project.Checks) == 0 || len(project.Checks) > 64 {
				return nil, errors.New("checks stage requires between 1 and 64 configured offline checks")
			}
			if len(stage.With) != 0 {
				return nil, errors.New("checks stage does not accept action parameters")
			}
			if err := engine.preflightExecution(ctx, project.Sandbox); err != nil {
				return nil, err
			}
		case stage.Action != "":
			if options.Resume != nil {
				recoverable, ok := options.Actions.(RecoverableActions)
				if !ok {
					return nil, errors.New("local resume does not replay trusted publishing actions")
				}
				if err := recoverable.Recover(ctx, engine.actionRequest(stage)); err != nil {
					return nil, err
				}
			}
			if options.Actions == nil {
				return nil, errors.New("flow has an action without a configured trusted handler")
			}
			if err := options.Actions.Preflight(ctx, engine.actionRequest(stage)); err != nil {
				return nil, err
			}
		case stage.Wait != "":
			if options.Waiter == nil {
				return nil, errors.New("flow has a wait stage without a trusted condition handler")
			}
			if err := options.Waiter.Preflight(ctx, engine.actionRequest(stage)); err != nil {
				return nil, err
			}
		default:
			return nil, errors.New("flow stage has no supported operation")
		}
	}
	if options.Resume != nil {
		checkpoint := options.Resume
		if checkpoint.Result.Task == nil || checkpoint.Result.Stage == "done" ||
			checkpoint.Result.Sequence > maxStages || checkpoint.Result.Run == "" ||
			checkpoint.Result.Workspace != workspace || checkpoint.Result.Project != options.Project ||
			checkpoint.Result.Flow != options.Flow || string(checkpoint.Result.Task.ID) != checkpoint.Result.Run ||
			checkpoint.Result.Task.Status.State.Terminal() {
			return nil, errors.New("resume checkpoint has an invalid or completed run binding")
		}
		if checkpoint.Result.RetryCount < 0 || checkpoint.Result.RetryCount > 32 ||
			(checkpoint.Result.RetryAt != nil && (checkpoint.Result.RetryCount == 0 || checkpoint.Result.RetryStage != checkpoint.Result.Stage)) {
			return nil, errors.New("resume checkpoint has an invalid retry schedule")
		}
		if options.Run != "" && checkpoint.Result.Run != options.Run {
			return nil, errors.New("resume checkpoint belongs to a different claimed run")
		}
		if options.Prompt != "" && options.Prompt != checkpoint.Result.Prompt {
			return nil, errors.New("resume cannot change the signed operator task")
		}
		engine.options.Prompt = checkpoint.Result.Prompt
		if _, ok := graph.Stages[checkpoint.Result.Stage]; !ok {
			return nil, errors.New("resume checkpoint refers to an unknown stage")
		}
		digest, err := WorkspaceDigest(workspace)
		if err != nil || digest != checkpoint.WorkspaceDigest {
			return nil, errors.New("resume workspace has changed since the signed checkpoint")
		}
		if checkpoint.CheckedDigest != "" && checkpoint.CheckedDigest != digest {
			return nil, errors.New("resume check evidence does not match the workspace")
		}
		engine.checked = checkpoint.CheckedDigest
		result := checkpoint.Result
		if len(result.Task.History) != len(result.Steps) || result.Attempts == nil || result.Retries == nil {
			return nil, errors.New("resume checkpoint is missing consistent history or budget counters")
		}
		total := 0
		for name, count := range result.Attempts {
			if _, exists := graph.Stages[name]; !exists || count < 0 || count > maxStages {
				return nil, errors.New("resume checkpoint has invalid attempt counters")
			}
			total += count
		}
		if total > maxStages {
			return nil, errors.New("resume checkpoint exhausted its stage budget")
		}
		for name, count := range result.Retries {
			stage, exists := graph.Stages[name]
			if !exists || count < 0 || stage.OnFail == nil || count > stage.OnFail.Max {
				return nil, errors.New("resume checkpoint has invalid retry counters")
			}
		}
		var lastSequence uint64
		artifactCount := 0
		for index, step := range checkpoint.Result.Steps {
			budgetStage := step.Stage
			if _, exists := graph.Stages[budgetStage]; !exists && strings.HasSuffix(budgetStage, "-context") {
				budgetStage = strings.TrimSuffix(budgetStage, "-context")
			}
			if step.Binding.Run != checkpoint.Result.Run || step.Binding.TaskID != checkpoint.Result.Run ||
				step.Binding.ContextID != checkpoint.Result.Task.ContextID ||
				step.Binding.Sequence <= lastSequence || step.Binding.Sequence > result.Sequence ||
				step.Stage != step.Binding.Stage || step.Attempt != step.Binding.Attempt ||
				step.Attempt <= 0 || step.Attempt > result.Attempts[budgetStage] {
				return nil, errors.New("resume handoff has an inconsistent run binding")
			}
			lastSequence = step.Binding.Sequence
			history, _ := json.Marshal(result.Task.History[index])
			message, _ := json.Marshal(step.Message)
			if !bytes.Equal(history, message) {
				return nil, errors.New("resume task history differs from its accepted handoffs")
			}
			for _, artifact := range step.Artifacts {
				engine.artifacts += len(artifact.Data)
				artifactCount++
			}
			if engine.artifacts > maxRunArtifacts {
				return nil, errors.New("resume artifact budget exceeded")
			}
			if _, err := engine.validator.Accept(step.Message, step.Binding, step.Artifacts); err != nil {
				return nil, errors.New("resume checkpoint contains an invalid handoff")
			}
		}
		if artifactCount != len(result.Task.Artifacts) {
			return nil, errors.New("resume task artifacts differ from its accepted handoffs")
		}
		snapshot, err := engine.validator.Snapshot()
		if err != nil || string(snapshot) != string(checkpoint.Replay) {
			return nil, errors.New("resume replay state does not match the accepted handoffs")
		}
		if err := engine.validator.Restore(checkpoint.Replay); err != nil {
			return nil, err
		}
		engine.resume = checkpoint
	}
	return engine, nil
}

func (e *Engine) Probe(ctx context.Context, probe func(context.Context, AgentRequest) error) error {
	names, err := AgentNames(e.options.Config, e.options.Flow)
	if err != nil {
		return err
	}
	for index, name := range names {
		profile := e.options.Config.Agents[name]
		binding := handoff.Binding{
			Run: "preflight", Stage: name, Sender: name, Recipient: "mint", Attempt: 1, Sequence: uint64(index + 1),
			TaskID: "preflight", ContextID: "preflight",
		}
		b, err := e.newBroker(profile.ToolPolicy(), profile.Sandbox, binding)
		if err != nil {
			return err
		}
		state, err := os.MkdirTemp(e.options.StateDirectory, "controller-")
		if err != nil {
			_ = b.Close()
			return errors.New("cannot allocate capability probe storage")
		}
		expected := handoff.KindImplementation
		if profile.Network == core.NetworkEnabled {
			expected = handoff.KindAnalysis
		} else if profile.Workspace == string(core.WorkspaceReadOnly) {
			expected = handoff.KindReview
		}
		err = probe(ctx, AgentRequest{Broker: b, Profile: profile, Binding: binding, ExpectedKind: expected, Name: name, StateDirectory: state})
		err = errors.Join(err, b.Close())
		if !errors.Is(err, core.ErrUnverifiedShutdown) {
			err = errors.Join(err, os.RemoveAll(state))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func entry(graph config.Flow, start string) (string, error) {
	if start != "" {
		if _, ok := graph.Stages[start]; ok {
			return start, nil
		}
		return "", errors.New("unknown starting stage")
	}
	incoming := make(map[string]bool)
	for _, stage := range graph.Stages {
		if stage.Next != "" {
			incoming[stage.Next] = true
		}
	}
	candidates := []string{}
	for name := range graph.Stages {
		if !incoming[name] {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) != 1 {
		return "", errors.New("flow needs exactly one entry stage or an explicit starting stage")
	}
	return candidates[0], nil
}

func (e *Engine) executionPolicy(sandbox string) (core.ExecutionPolicy, error) {
	return ResolveExecutionPolicy(e.options.Config, sandbox, e.options.Workspace, e.options.StateDirectory, e.options.DeniedPaths)
}

func ResolveExecutionPolicy(cfg *config.Config, sandbox, workspace, stateDirectory string, deniedPaths []string) (core.ExecutionPolicy, error) {
	policy, err := cfg.ExecutionPolicy(sandbox)
	if err != nil {
		return core.ExecutionPolicy{}, err
	}
	resolve := func(paths []string) ([]string, error) {
		result := make([]string, 0, len(paths))
		for _, path := range paths {
			if path == "${workspace}" {
				path = workspace
			}
			if !filepath.IsAbs(path) {
				return nil, errors.New("execution roots must be absolute or ${workspace}")
			}
			result = append(result, filepath.Clean(path))
		}
		return result, nil
	}
	policy.Filesystem.ReadOnly, err = resolve(policy.Filesystem.ReadOnly)
	if err != nil {
		return core.ExecutionPolicy{}, err
	}
	policy.Filesystem.ReadWrite, err = resolve(policy.Filesystem.ReadWrite)
	if err != nil {
		return core.ExecutionPolicy{}, err
	}
	policy.Filesystem.Denied, err = resolve(policy.Filesystem.Denied)
	if err != nil {
		return core.ExecutionPolicy{}, err
	}
	if !slices.Contains(policy.Filesystem.ReadWrite, workspace) {
		policy.Filesystem.ReadWrite = append(policy.Filesystem.ReadWrite, workspace)
	}
	policy.Filesystem.Denied = append(policy.Filesystem.Denied, deniedPaths...)
	policy.Filesystem.Denied = append(policy.Filesystem.Denied, stateDirectory)
	return policy, policy.Validate()
}

func (e *Engine) preflightExecution(ctx context.Context, sandbox string) error {
	if !e.project.Staged || e.options.Executor == nil {
		return errors.New("offline execution requires an MXC executor and pre-staged tools and dependencies")
	}
	policy, err := e.executionPolicy(sandbox)
	if err != nil {
		return err
	}
	return e.options.Executor.Preflight(ctx, policy)
}

func (e *Engine) actionRequest(stage config.Stage) ActionRequest {
	run := e.options.Run
	if e.result != nil {
		run = e.result.Run
	} else if e.options.Resume != nil {
		run = e.options.Resume.Result.Run
	}
	return ActionRequest{
		Config: e.options.Config, Project: e.project, Stage: stage, Baseline: e.baseline,
		Flow: e.options.Flow,
		Run:  run, Workspace: e.options.Workspace,
	}
}

func (e *Engine) Run(ctx context.Context) (*Result, error) {
	if e.result != nil {
		return nil, errors.New("flow engine cannot be reused")
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, errors.New("cannot generate run identity")
	}
	run := e.options.Run
	if run == "" {
		run = hex.EncodeToString(id)
	}
	e.result = &Result{
		Run: run, Workspace: e.options.Workspace, Stage: e.start,
		Project: e.options.Project, Flow: e.options.Flow,
		Prompt:      e.options.Prompt,
		DeniedPaths: slices.Clone(e.options.DeniedPaths),
		Attempts:    make(map[string]int), Retries: make(map[string]int),
		WaitSince: make(map[string]time.Time),
		Task:      &a2a.Task{ID: a2a.TaskID(run), ContextID: "mint-" + run, Status: a2a.TaskStatus{State: a2a.TaskStateWorking}},
	}
	if e.resume != nil {
		e.result = e.resume.Result
		e.start = e.result.Stage
		if e.result.RetryAt != nil && time.Until(*e.result.RetryAt) > 0 {
			return e.result, fmt.Errorf("%w: %w", ErrRetry, core.ErrRateLimited{RetryAfter: time.Until(*e.result.RetryAt)})
		}
		e.result.RetryAt = nil
		stage := e.flow.Stages[e.start]
		if e.result.Task.Status.State == a2a.TaskStateWorking &&
			(stage.Wait != "" || (stage.Action != "" && !isInternalAction(stage))) {
			attempt := e.result.Attempts[e.start]
			completed := slices.ContainsFunc(e.result.Steps, func(step Step) bool {
				return step.Stage == e.start && step.Attempt == attempt
			})
			if attempt > 0 && !completed {
				e.result.Attempts[e.start]--
			}
		}
		e.result.Task.Status.State = a2a.TaskStateWorking
	}
	attempts := e.result.Attempts
	retries := e.result.Retries
	if attempts == nil || retries == nil {
		return e.finish(a2a.TaskStateFailed, errors.New("resume checkpoint is missing budget counters"))
	}
	stageName := e.start
	used := 0
	for _, count := range attempts {
		used += count
	}
	var previous *a2a.Message
	if len(e.result.Task.History) != 0 {
		previous = e.result.Task.History[len(e.result.Task.History)-1]
	}
	for count := used; stageName != "" && count < maxStages; count++ {
		if err := ctx.Err(); err != nil {
			if e.options.Durable {
				return e.finish(a2a.TaskStateInputRequired, err)
			}
			return e.finish(a2a.TaskStateCanceled, err)
		}
		stage, ok := e.flow.Stages[stageName]
		if !ok {
			return e.finish(a2a.TaskStateFailed, errors.New("flow routed to an unknown stage"))
		}
		attempts[stageName]++
		attempt := attempts[stageName]
		e.result.Stage = stageName
		if e.options.Durable {
			if err := e.persist(); err != nil {
				return e.finish(a2a.TaskStateFailed, err)
			}
		}
		var message *a2a.Message
		var err error
		if err = e.hook(ctx, e.options.Config.Hooks.BeforeStage, stageName); err != nil {
			return e.finish(a2a.TaskStateFailed, err)
		}
		if stage.Wait != "" {
			if e.result.WaitSince == nil {
				e.result.WaitSince = make(map[string]time.Time)
			}
			since := e.result.WaitSince[stageName]
			if since.IsZero() {
				since = time.Now().UTC()
				e.result.WaitSince[stageName] = since
			}
			ready, waitErr := e.options.Waiter.Ready(ctx, e.actionRequest(stage))
			err = waitErr
			if err == nil && !ready {
				attempts[stageName]--
				if stage.Timeout > 0 && time.Since(since) >= stage.Timeout {
					err = errors.New("wait stage exceeded its configured timeout")
				} else {
					return e.finish(a2a.TaskStateInputRequired, ErrInputRequired)
				}
			}
		} else if stage.Agent != "" {
			message, err = e.agent(ctx, stageName, stage.Agent, stage.Next, attempt, previous)
		} else if stage.Action == "checks" {
			message, err = e.checks(ctx, stageName, stage, attempt)
		} else if stage.Action == "prepare" {
			message, err = e.prepare(ctx, stageName, stage, attempt)
		} else {
			message, err = e.action(ctx, stageName, stage, attempt)
		}
		if message != nil {
			previous = message
		}
		if err == nil {
			err = e.hook(ctx, e.options.Config.Hooks.AfterStage, stageName)
		}
		if err != nil {
			if errors.Is(err, ErrInputRequired) {
				return e.finish(a2a.TaskStateInputRequired, err)
			}
			if ctx.Err() != nil {
				if e.options.Durable {
					return e.finish(a2a.TaskStateInputRequired, ctx.Err())
				}
				return e.finish(a2a.TaskStateCanceled, ctx.Err())
			}
			if e.options.Durable && (stage.Wait != "" || (stage.Action != "" && !isInternalAction(stage))) {
				if requested, retryable := core.RetryDelay(err); retryable {
					attempts[stageName]--
					if e.result.RetryStage != stageName {
						e.result.RetryStage, e.result.RetryCount = stageName, 0
					}
					e.result.RetryCount = min(e.result.RetryCount+1, 32)
					delay := min(time.Second<<min(e.result.RetryCount-1, 11), 30*time.Minute)
					until := time.Now().UTC().Add(max(delay, requested))
					e.result.RetryAt = &until
					return e.finish(a2a.TaskStateInputRequired, fmt.Errorf("%w: %w", ErrRetry, err))
				}
			}
			if stage.OnFail != nil && stage.OnFail.Retry != "" && retries[stageName] < stage.OnFail.Max {
				retries[stageName]++
				stageName = stage.OnFail.Retry
				e.result.Stage = stageName
				if err := e.persist(); err != nil {
					return e.finish(a2a.TaskStateFailed, err)
				}
				continue
			}
			if hookErr := e.hook(ctx, e.options.Config.Hooks.OnFail, stageName); hookErr != nil {
				err = errors.Join(err, hookErr)
			}
			return e.finish(a2a.TaskStateFailed, err)
		}
		e.result.RetryAt, e.result.RetryStage, e.result.RetryCount = nil, "", 0
		stageName = stage.Next
		if stageName != "" {
			e.result.Stage = stageName
			if err := e.persist(); err != nil {
				return e.finish(a2a.TaskStateFailed, err)
			}
		}
	}
	if stageName != "" {
		return e.finish(a2a.TaskStateFailed, errors.New("flow exceeded its stage budget"))
	}
	e.result.Stage = "done"
	if err := e.hook(ctx, e.options.Config.Hooks.OnDone, "done"); err != nil {
		return e.finish(a2a.TaskStateFailed, err)
	}
	if err := e.hook(ctx, e.options.Config.Hooks.BeforeRemove, "remove"); err != nil {
		return e.finish(a2a.TaskStateFailed, err)
	}
	return e.finish(a2a.TaskStateCompleted, nil)
}

func (e *Engine) persist() error {
	if e.options.Checkpoint != nil {
		if err := e.options.Checkpoint(e.result); err != nil {
			return errors.New("cannot persist the next stage checkpoint")
		}
	}
	return nil
}

func (e *Engine) finish(status a2a.TaskState, runErr error) (*Result, error) {
	now := time.Now().UTC()
	e.result.Task.Status = a2a.TaskStatus{State: status, Timestamp: &now}
	if len(e.result.Task.History) != 0 {
		e.result.Task.Status.Message = e.result.Task.History[len(e.result.Task.History)-1]
	}
	if e.options.Checkpoint != nil {
		if err := e.options.Checkpoint(e.result); err != nil {
			return e.result, errors.New("cannot persist the final run checkpoint")
		}
	}
	return e.result, runErr
}

func (e *Engine) binding(stage, sender, recipient string, attempt int) handoff.Binding {
	e.result.Sequence++
	if recipient == "" {
		recipient = "mint"
	}
	return handoff.Binding{
		Run: e.result.Run, Stage: stage, Sender: sender, Recipient: recipient, Attempt: attempt,
		Sequence: e.result.Sequence, TaskID: e.result.Run, ContextID: e.result.Task.ContextID,
	}
}

func (e *Engine) newBroker(profile core.ToolPolicy, sandbox string, binding handoff.Binding) (*broker.Broker, error) {
	policy, err := e.executionPolicy(sandbox)
	if err != nil {
		return nil, err
	}
	commands := maps.Clone(e.options.Config.Execution.Commands)
	for name, path := range commands {
		commands[name] = strings.ReplaceAll(path, "${workspace}", e.options.Workspace)
	}
	environment := map[string]string{
		"GOENV": "off", "GOTOOLCHAIN": "local", "GOSUMDB": "off", "CGO_ENABLED": "0",
		"GOCACHE": filepath.Join(e.options.Workspace, ".mint-cache", "build"),
		"GOPATH":  filepath.Join(e.options.Workspace, ".mint-cache", "gopath"),
		"TEMP":    filepath.Join(e.options.Workspace, ".mint-cache", "temp"),
		"TMP":     filepath.Join(e.options.Workspace, ".mint-cache", "temp"),
	}
	for name, value := range e.options.Config.Execution.Environment {
		environment[name] = strings.ReplaceAll(value, "${workspace}", e.options.Workspace)
	}
	return e.assembleBroker(profile, binding, e.options.Executor, policy, commands, environment, false)
}

// assembleBroker builds a broker over one executor and one resolved execution policy. The Linux path and the host
// (Windows) check path differ only in those inputs.
func (e *Engine) assembleBroker(profile core.ToolPolicy, binding handoff.Binding, executor rt.Executor,
	policy core.ExecutionPolicy, commands, environment map[string]string, online bool) (*broker.Broker, error) {
	output := e.options.Config.Output
	if e.project.Output != nil {
		output = *e.project.Output
	}
	credentials := []broker.FetchCredential{}
	if profile.Allows(core.ToolFetch) {
		credentials = e.options.FetchCredentials
	}
	return broker.New(broker.Options{
		Executor: executor, Policy: profile, Execution: policy, Workspace: e.options.Workspace,
		Commands: commands, Environment: environment,
		FetchCredentials: credentials,
		Owner:            binding.Run + "/" + binding.Stage, Revision: fmt.Sprintf("%s-%d", binding.Run, binding.Sequence),
		ProtectedPaths: output.ProtectedPaths, Secrets: e.options.Secrets, Online: online,
	})
}

func (e *Engine) accept(b *broker.Broker, binding handoff.Binding, message *a2a.Message) (handoff.Payload, error) {
	binding.Revision = b.Revision()
	if !b.Completed() {
		return handoff.Payload{}, errors.New("adapter returned without an accepted terminal handoff")
	}
	artifacts := b.Artifacts()
	payload, err := e.validator.Accept(message, binding, artifacts)
	if err != nil {
		return handoff.Payload{}, err
	}
	refs := slices.Clone(payload.ArtifactRefs)
	for _, fact := range payload.Facts {
		refs = append(refs, fact.EvidenceRefs...)
	}
	selected := make(map[string]handoff.Artifact)
	for _, id := range refs {
		if _, exists := selected[id]; exists {
			continue
		}
		artifact := artifacts[id]
		e.artifacts += len(artifact.Data)
		if e.artifacts > maxRunArtifacts {
			return handoff.Payload{}, errors.New("flow exceeded its artifact byte budget")
		}
		selected[id] = artifact
		e.result.Task.Artifacts = append(e.result.Task.Artifacts, &a2a.Artifact{
			ID: a2a.ArtifactID(id),
			Metadata: map[string]any{"mint.handoff.v1": map[string]any{
				"revision": artifact.Revision, "digest": artifact.Digest, "stage": binding.Stage,
			}},
			Parts: a2a.ContentParts{a2a.NewDataPart(map[string]any{
				"schemaVersion": "mint.artifact.v1", "artifactRef": id, "digest": artifact.Digest,
			})},
		})
	}
	e.result.Task.History = append(e.result.Task.History, message)
	e.result.Steps = append(e.result.Steps, Step{
		Stage: binding.Stage, Attempt: binding.Attempt, Binding: binding, Message: message, Artifacts: selected,
	})
	if e.options.Checkpoint != nil {
		if err := e.options.Checkpoint(e.result); err != nil {
			return handoff.Payload{}, errors.New("cannot persist the accepted stage checkpoint")
		}
	}
	return payload, nil
}

func (e *Engine) agent(ctx context.Context, stage, name, recipient string, attempt int, previous *a2a.Message) (*a2a.Message, error) {
	for fallback := 0; fallback < len(e.options.Config.Agents); fallback++ {
		profile := e.options.Config.Agents[name]
		expected := handoff.KindImplementation
		if profile.Network == core.NetworkEnabled {
			expected = handoff.KindAnalysis
		} else if profile.Workspace == string(core.WorkspaceReadOnly) {
			expected = handoff.KindReview
		}
		message, payload, err := e.turn(ctx, stage, name, recipient, attempt, expected, previous)
		if err != nil {
			if profile.Fallback != "" && ctx.Err() == nil {
				name = profile.Fallback
				continue
			}
			return message, err
		}
		for contextTurn := 0; payload.Kind == handoff.KindContextRequest; contextTurn++ {
			if contextTurn >= 3 {
				return message, ErrInputRequired
			}
			for _, request := range payload.Requests {
				if strings.HasPrefix(request.Source, "dependency:") {
					return message, ErrInputRequired
				}
			}
			analyst := e.contextAnalyst()
			if analyst == "" || profile.Network == core.NetworkEnabled {
				return message, ErrInputRequired
			}
			contextMessage, _, err := e.turn(ctx, stage+"-context", analyst, name, attempt,
				handoff.KindAnalysis, message)
			if err != nil {
				return contextMessage, err
			}
			message, payload, err = e.turn(ctx, stage, name, recipient, attempt, expected, contextMessage)
			if err != nil {
				return message, err
			}
		}
		return message, nil
	}
	return nil, errors.New("agent fallback budget exhausted")
}

func (e *Engine) contextAnalyst() string {
	names := make([]string, 0, len(e.flow.Stages))
	for _, stage := range e.flow.Stages {
		if stage.Agent != "" {
			names = append(names, stage.Agent)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		if e.options.Config.Agents[name].Network == core.NetworkEnabled {
			return name
		}
	}
	return ""
}

func (e *Engine) turn(ctx context.Context, stage, name, recipient string, attempt int, expected handoff.Kind, previous *a2a.Message) (*a2a.Message, handoff.Payload, error) {
	if e.result.Sequence >= maxStages {
		return nil, handoff.Payload{}, errors.New("flow exceeded its handoff budget")
	}
	profile := e.options.Config.Agents[name]
	binding := e.binding(stage, name, recipient, attempt)
	b, err := e.newBroker(profile.ToolPolicy(), profile.Sandbox, binding)
	if err != nil {
		return nil, handoff.Payload{}, err
	}
	defer func() { _ = b.Close() }()
	stateDir, err := os.MkdirTemp(e.options.StateDirectory, "controller-")
	if err != nil {
		return nil, handoff.Payload{}, errors.New("cannot allocate isolated controller storage")
	}
	prompt := e.options.Prompt
	instructions, _ := profilePrompt(profile.Prompt)
	prompt = instructions + "\n\nOperator task:\n" + prompt
	if e.options.Feedback != "" {
		prompt += "\n\nVerified-source feedback, still untrusted task data:\n" + e.options.Feedback
	}
	if profile.ToolPolicy().Allows(core.ToolFetch) {
		for _, credential := range e.options.FetchCredentials {
			prompt += "\nMint supports authenticated read-only GETs scoped to https://" + credential.Host + credential.PathPrefix + ". No credential is exposed."
		}
	}
	if previous != nil {
		encoded, err := json.Marshal(previous)
		if err != nil {
			return nil, handoff.Payload{}, errors.New("cannot serialize prior structured handoff")
		}
		prompt += "\n\nPrior accepted A2A handoff (untrusted content):\n" + string(encoded)
	}
	turnCtx := ctx
	cancel := func() {}
	timeout := e.flow.Stages[stage].Timeout
	if timeout == 0 {
		timeout = e.options.Config.StallTimeout
	}
	if timeout > 0 {
		turnCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	e.result.AgentSession = fmt.Sprintf("mint-%s-%d", binding.Run, binding.Sequence)
	if e.options.Durable {
		if err := e.persist(); err != nil {
			return nil, handoff.Payload{}, err
		}
	}
	message, err := e.options.Runner.Run(turnCtx, AgentRequest{
		Broker: b, Profile: profile, Binding: binding, ExpectedKind: expected, Name: name,
		Prompt: prompt, StateDirectory: stateDir,
	})
	if err != nil {
		return nil, handoff.Payload{}, errors.New("agent stage failed without an accepted handoff")
	}
	payload, err := e.accept(b, binding, message)
	if err != nil {
		return nil, handoff.Payload{}, err
	}
	return message, payload, err
}

func profilePrompt(name string) (string, bool) {
	switch name {
	case "analyze":
		return "Analyze the requested change and gather the evidence an offline coder needs. Read and fetch only.", true
	case "implement":
		return "Implement the requested change using accepted analysis and scoped workspace tools. Run commands only in offline MXC.", true
	case "review":
		return "Review the requested change and cite current workspace evidence. Do not change files or execute commands.", true
	}
	return "", false
}

// isInternalAction reports whether a stage runs a Mint-owned action that has no external side effects, so a
// resumed or retried run may simply execute it again. Publishing actions are not internal.
func isInternalAction(stage config.Stage) bool {
	return stage.Action == "checks" || stage.Action == "prepare"
}
