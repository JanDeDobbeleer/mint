package daemon

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	githubaction "github.com/JanDeDobbeleer/mint/internal/action/github"
	"github.com/JanDeDobbeleer/mint/internal/broker"
	"github.com/JanDeDobbeleer/mint/internal/cleanup"
	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/integration"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/secretfilter"
	"github.com/JanDeDobbeleer/mint/internal/source"
)

type ProjectBinding struct {
	Source           *source.GitHub
	Journal          *journal.Journal
	API              githubapi.API
	Integration      *integration.GitHub
	FetchCredentials []broker.FetchCredential
}

type WorkflowOptions struct {
	Config         *config.Config
	Runner         flow.AgentRunner
	Executor       rt.Executor
	Bindings       map[string]ProjectBinding
	Cleanup        *cleanup.Manager
	Prepare        func(context.Context, string, map[string]source.File, string) error
	Signing        core.Secret
	ConfigDigest   string
	StateDirectory string
	Owner          string
	DeniedPaths    []string
	Secrets        []core.Secret
}

type Workflows struct{ options WorkflowOptions }

type trackedAgentRunner struct {
	runner    flow.AgentRunner
	cancel    context.CancelFunc
	uncertain *atomic.Bool
}

type trackedExecutor struct {
	rt.Executor
	cancel    context.CancelFunc
	uncertain *atomic.Bool
}

func (e trackedExecutor) Exec(ctx context.Context, request rt.ExecRequest) (rt.ExecResult, error) {
	result, err := e.Executor.Exec(ctx, request)
	if errors.Is(err, core.ErrUnverifiedShutdown) {
		e.uncertain.Store(true)
		e.cancel()
	}
	return result, err
}

func (r trackedAgentRunner) Run(ctx context.Context, request flow.AgentRequest) (*a2a.Message, error) {
	message, err := r.runner.Run(ctx, request)
	if errors.Is(err, core.ErrUnverifiedShutdown) {
		r.uncertain.Store(true)
		r.cancel()
	}
	return message, err
}

func NewWorkflows(options WorkflowOptions) (*Workflows, error) {
	if options.Config == nil || options.Runner == nil || options.Executor == nil || options.Signing.IsZero() ||
		options.Owner == "" || options.ConfigDigest == "" || !filepath.IsAbs(options.StateDirectory) {
		return nil, errors.New("workflow worker requires authenticated configuration and isolated runtime/controller storage")
	}
	for project := range options.Config.Projects {
		binding := options.Bindings[project]
		if binding.Source == nil || binding.Journal == nil || binding.API == nil {
			return nil, errors.New("workflow project is missing its authenticated source or journal")
		}
	}
	return &Workflows{options: options}, nil
}

func snapshotFiles(files map[string]source.File) map[string]flow.File {
	result := make(map[string]flow.File, len(files))
	for path, file := range files {
		mode := os.FileMode(0o644)
		if file.Mode == "100755" {
			mode = 0o755
		}
		result[path] = flow.File{Data: file.Data, Mode: mode}
	}
	return result
}

var errWorkspaceCleanup = errors.New("cannot clean up incomplete offline workspace")

func stageFilesWithCleanup(files map[string]source.File, remove func(string) error, register func(string) error) (path string, resultErr error) {
	directory, err := os.MkdirTemp("", "mint-workspace-")
	if err != nil {
		return "", errors.New("cannot allocate private offline workspace")
	}
	ok := false
	defer func() {
		if !ok {
			if err := remove(directory); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("%w: %s: %w", errWorkspaceCleanup, directory, err))
			}
		}
	}()
	if register != nil {
		if err := register(directory); err != nil {
			return "", err
		}
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return "", errors.New("cannot open private offline workspace")
	}
	defer func() { _ = root.Close() }()
	seen := make(map[string]bool)
	for path, file := range files {
		local := filepath.FromSlash(path)
		if !filepath.IsLocal(local) || strings.ContainsAny(path, "\\:\x00\r\n") ||
			seen[strings.ToLower(path)] {
			return "", errors.New("snapshot contains an unsafe or colliding workspace path")
		}
		seen[strings.ToLower(path)] = true
		if err := root.MkdirAll(filepath.Dir(local), 0o700); err != nil {
			return "", errors.New("cannot stage offline workspace directories")
		}
		mode := os.FileMode(0o644)
		if file.Mode == "100755" {
			mode = 0o755
		}
		output, err := root.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return "", errors.New("cannot stage offline workspace file")
		}
		_, writeErr := output.Write(file.Data)
		closeErr := output.Close()
		if writeErr != nil || closeErr != nil {
			return "", errors.New("cannot persist offline workspace file")
		}
	}
	ok = true
	return directory, nil
}

func recoveryFailureState(err error) string {
	var fatal interface{ NonRetryable() }
	if errors.As(err, &fatal) || errors.Is(err, journal.ErrCommitted) || errors.Is(err, journal.ErrConflict) ||
		errors.Is(err, journal.ErrInvalid) || errors.Is(err, journal.ErrCleanup) || errors.Is(err, journal.ErrMergePending) {
		return "attention"
	}
	if errors.Is(err, journal.ErrLease) {
		return "retry"
	}
	if _, retryable := core.RetryDelay(err); retryable {
		return "retry"
	}
	return "attention"
}

func (w *Workflows) Run(ctx context.Context, job Job) (resultState string, resultErr error) {
	binding, exists := w.options.Bindings[job.Project]
	if !exists || !job.Event.Verified || (job.Event.Source != "github" && job.Event.Source != "cron") {
		return "failed", errors.New("workflow requires a verified configured source")
	}
	issue, err := strconv.ParseInt(job.Event.Thread.Key, 10, 64)
	if job.Event.Source == "cron" {
		issue = 0
		err = nil
	}
	if err != nil || issue < 0 {
		return "failed", errors.New("workflow has an invalid source thread")
	}
	run := job.Run
	if run == "" {
		run = journal.RunKey(job.Key)
	}
	var currentThread core.Event
	if issue > 0 {
		current, err := binding.Source.Thread(ctx, int(issue))
		if err != nil {
			return recoveryFailureState(err), err
		}
		if current.Attrs["state"] != "open" {
			return "stopped", nil
		}
		var labels []string
		if json.Unmarshal([]byte(current.Attrs["labels"]), &labels) != nil ||
			slices.Contains(labels, "mint:stop") || slices.Contains(labels, "mint:hold") {
			return "stopped", nil
		}
		currentThread = current
	}
	record, err := binding.Journal.Load(ctx, run, issue, w.options.ConfigDigest)
	if errors.Is(err, journal.ErrNotFound) {
		initial, readErr := binding.Source.DefaultSnapshot(ctx)
		if readErr != nil {
			return recoveryFailureState(readErr), readErr
		}
		if issue == 0 && job.Event.Source == "cron" {
			trigger := scheduledJob(job.Project, job.Flow, job.Event.Body)
			if trigger.Run != run || job.Event.ID != trigger.Event.ID {
				return "attention", errors.New("scheduled run has an invalid trigger")
			}
			record, err = binding.Journal.ClaimScheduled(ctx, run, initial.Head, job.Flow, w.options.ConfigDigest, job.Event.Body)
		} else {
			record, err = binding.Journal.Claim(ctx, run, initial.Head, issue, job.Flow, w.options.ConfigDigest)
		}
		if errors.Is(err, journal.ErrClaimed) || errors.Is(err, journal.ErrCommitted) {
			record, err = binding.Journal.Load(ctx, run, issue, w.options.ConfigDigest)
		}
	}
	if err != nil {
		return recoveryFailureState(err), err
	}
	if record.State.Flow != job.Flow {
		return "attention", errors.New("workflow does not match its signed claim")
	}
	if record.State.Stage == "done" {
		return "done", nil
	}
	if record.State.Owner != w.options.Owner || !record.State.LeaseUntil.After(time.Now()) {
		if record.State.Owner != w.options.Owner && record.State.LeaseUntil.After(time.Now()) {
			return "retry", nil
		}
		record, err = binding.Journal.Takeover(ctx, record)
		if err != nil {
			return recoveryFailureState(err), err
		}
	}
	record, err = binding.Journal.Renew(ctx, record)
	if err != nil {
		return recoveryFailureState(err), err
	}
	codeHead, baseHead := record.Head, record.State.Base
	checkpointBytes := slices.Clone(record.Checkpoint)
	if len(checkpointBytes) == 0 && issue == 0 && strings.HasPrefix(job.Event.ID, "reconcile:") {
		if record.State.ScheduledAt == "" {
			return "attention", errors.New("scheduled run lost its trigger before its first checkpoint")
		}
		trigger := scheduledJob(job.Project, job.Flow, record.State.ScheduledAt)
		if trigger.Run != run {
			return "attention", errors.New("scheduled run trigger does not match its signed claim")
		}
		job.Event, job.Trust = trigger.Event, trigger.Trust
	}
	if len(checkpointBytes) == 0 && issue > 0 && strings.HasPrefix(job.Event.ID, "reconcile:") {
		jobs, err := Route(w.options.Config, job.Project, currentThread)
		if err != nil {
			return "attention", err
		}
		found := false
		for _, current := range jobs {
			if current.Flow == job.Flow {
				job.Event, job.Trust = current.Event, current.Trust
				found = true
				break
			}
		}
		if !found {
			return "stopped", nil
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var recordMu sync.Mutex
	heartbeatDone := make(chan struct{})
	heartbeatErr := make(chan error, 1)
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(journal.LeaseDuration / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				recordMu.Lock()
				next, err := binding.Journal.Renew(ctx, record)
				if err == nil {
					record = next
				}
				recordMu.Unlock()
				if err != nil {
					heartbeatErr <- err
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-heartbeatDone
	}()
	files, err := binding.Source.Files(ctx, codeHead)
	if err != nil {
		return recoveryFailureState(err), err
	}
	baseline, err := binding.Source.Files(ctx, baseHead)
	if err != nil {
		return recoveryFailureState(err), err
	}
	var uncertainShutdown atomic.Bool
	var workspaceEntry *cleanup.Entry
	registerWorkspace := func(path string) error {
		if w.options.Cleanup == nil {
			return nil
		}
		var err error
		workspaceEntry, err = w.options.Cleanup.Begin(path, "workspace")
		return err
	}
	removeWorkspace := func(path string) error {
		if workspaceEntry != nil {
			return w.options.Cleanup.Finish(workspaceEntry)
		}
		return os.RemoveAll(path)
	}
	workspace, err := stageFilesWithCleanup(files, removeWorkspace, registerWorkspace)
	if err != nil {
		if errors.Is(err, errWorkspaceCleanup) {
			return "attention", err
		}
		return "failed", err
	}
	defer func() {
		if uncertainShutdown.Load() {
			resultState = "attention"
			resultErr = errors.Join(resultErr, fmt.Errorf("%w; retained offline workspace: %s", core.ErrUnverifiedShutdown, workspace))
			return
		}
		if err := removeWorkspace(workspace); err != nil {
			resultState = "attention"
			resultErr = errors.Join(resultErr, fmt.Errorf("remove offline workspace: %w", err))
		}
	}()
	controller, err := os.MkdirTemp(w.options.StateDirectory, "controller-")
	if err != nil {
		return "failed", errors.New("cannot allocate isolated controller storage")
	}
	var controllerEntry *cleanup.Entry
	defer func() {
		if uncertainShutdown.Load() {
			resultState = "attention"
			resultErr = errors.Join(resultErr, fmt.Errorf("%w; retained controller storage: %s", core.ErrUnverifiedShutdown, controller))
			return
		}
		var err error
		if controllerEntry != nil {
			err = w.options.Cleanup.Finish(controllerEntry)
		} else {
			err = os.RemoveAll(controller)
		}
		if err != nil {
			resultState = "attention"
			resultErr = errors.Join(resultErr, fmt.Errorf("remove controller storage: %w", err))
		}
	}()
	if w.options.Cleanup != nil {
		controllerEntry, err = w.options.Cleanup.Begin(controller, "controller")
		if err != nil {
			return "attention", fmt.Errorf("track controller storage: %w", err)
		}
	}
	if w.options.Prepare != nil {
		if err := w.options.Prepare(ctx, job.Project, baseline, workspace); err != nil {
			return "input_required", err
		}
	}
	var checkpoint *flow.Checkpoint
	if len(checkpointBytes) != 0 {
		checkpoint, err = flow.DecodeCheckpoint(checkpointBytes, w.options.Signing, w.options.ConfigDigest)
		if err != nil {
			return "attention", err
		}
		if checkpoint.Result.Task == nil || checkpoint.Result.Task.Status.State.Terminal() {
			return "failed", errors.New("terminal workflow requires an explicit new run")
		}
		checkpoint.Result.Workspace = workspace
		checkpoint.Result.DeniedPaths = nil
	}
	last, err := flow.Snapshot(workspace)
	if err != nil {
		return "failed", err
	}
	policy := w.options.Config.Output
	if project := w.options.Config.Projects[job.Project]; project.Output != nil {
		policy = *project.Output
	}
	actions := &workflowActions{binding: binding, record: &record, mu: &recordMu, config: w.options.Config,
		project: job.Project, secrets: w.options.Secrets, signing: w.options.Signing}
	recordMu.Lock()
	actions.prNumber = record.State.Counters["pr_number"]
	recordMu.Unlock()
	prompt := RenderInput(job)
	feedback := ""
	if checkpoint != nil {
		feedback = prompt
		prompt = ""
		actions.resumeStage = checkpoint.Result.Stage
	}
	denied := append(slices.Clone(w.options.DeniedPaths), w.options.StateDirectory)
	var engine *flow.Engine
	failedPersistence := false
	var persistenceErr error
	engine, err = flow.New(ctx, flow.Options{
		Config: w.options.Config, Project: job.Project, Flow: job.Flow, Run: run, Durable: true,
		Workspace: workspace, StateDirectory: controller, Runner: trackedAgentRunner{runner: w.options.Runner, uncertain: &uncertainShutdown, cancel: cancel},
		Executor: trackedExecutor{Executor: w.options.Executor, uncertain: &uncertainShutdown, cancel: cancel},
		Resume:   checkpoint, Actions: actions, Waiter: actions, Prompt: prompt, Feedback: feedback,
		DeniedPaths: denied, Secrets: w.options.Secrets, FetchCredentials: binding.FetchCredentials,
		Checkpoint: func(result *flow.Result) (checkpointErr error) {
			recordMu.Lock()
			defer recordMu.Unlock()
			defer func() {
				if checkpointErr != nil {
					failedPersistence = true
					if persistenceErr == nil {
						persistenceErr = checkpointErr
					}
				}
			}()
			if failedPersistence {
				return errors.New("workflow checkpoint previously failed; reconciliation is required")
			}
			current, err := flow.Snapshot(workspace)
			if err != nil {
				return err
			}
			if _, err := githubaction.ValidateDiff(snapshotFiles(baseline), current, policy, w.options.Secrets); err != nil {
				failedPersistence = true
				return err
			}
			changed, err := githubaction.ValidateDiff(last, current, policy, w.options.Secrets)
			if err != nil {
				failedPersistence = true
				return err
			}
			changes := make(map[string]journal.File)
			var removed []string
			for _, path := range changed {
				file, exists := current[path]
				if !exists {
					removed = append(removed, path)
					continue
				}
				mode := "100644"
				if original, existed := files[path]; existed {
					mode = original.Mode
				}
				changes[path] = journal.File{Data: file.Data, Mode: mode}
			}
			replay, err := engine.ReplaySnapshot()
			if err != nil {
				return err
			}
			data, err := json.Marshal(result)
			if err != nil {
				return err
			}
			var portable flow.Result
			if json.Unmarshal(data, &portable) != nil {
				return errors.New("cannot prepare portable workflow state")
			}
			portable.Workspace = "mint:workspace"
			portable.DeniedPaths = nil
			payload, err := flow.EncodeCheckpoint(flow.Checkpoint{Result: &portable, Replay: replay,
				ConfigDigest: w.options.ConfigDigest, WorkspaceDigest: flow.SnapshotDigest(current),
				CheckedDigest: engine.CheckedDigest()}, w.options.Signing)
			if err != nil || secretfilter.Redact(string(payload), w.options.Secrets) != string(payload) {
				return errors.New("portable checkpoint exceeds its budget or contains a protected credential")
			}
			next := record.State
			next.Stage, next.AgentSession = result.Stage, result.AgentSession
			next.LeaseUntil = time.Now().UTC().Add(journal.LeaseDuration)
			next.Counters = make(map[string]int64)
			maps.Copy(next.Counters, record.State.Counters)
			for stage, count := range result.Attempts {
				next.Counters["attempt:"+stage] = int64(count)
			}
			for stage, count := range result.Retries {
				next.Counters["retry:"+stage] = int64(count)
			}
			if actions.prNumber > 0 {
				next.Counters["pr_number"] = actions.prNumber
			}
			saved, err := binding.Journal.SaveWorkspace(ctx, record, next, payload, changes, removed)
			if err != nil {
				failedPersistence = true
				return err
			}
			record = saved
			last = current
			return nil
		},
	})
	if err != nil {
		return "failed", err
	}
	result, runErr := engine.Run(ctx)
	select {
	case err := <-heartbeatErr:
		return recoveryFailureState(err), err
	default:
	}
	if failedPersistence {
		return recoveryFailureState(persistenceErr), fmt.Errorf("workflow checkpoint failed: %w", persistenceErr)
	}
	if result != nil && result.Task.Status.State == a2a.TaskStateInputRequired {
		if errors.Is(runErr, flow.ErrRetry) {
			return "retry", runErr
		}
		if errors.Is(runErr, flow.ErrInputRequired) {
			runErr = nil
		}
		return "input_required", runErr
	}
	if runErr != nil {
		return "failed", runErr
	}
	return "done", nil
}

type workflowActions struct {
	record      *journal.Record
	mu          *sync.Mutex
	config      *config.Config
	signing     core.Secret
	project     string
	resumeStage string
	binding     ProjectBinding
	secrets     []core.Secret
	prNumber    int64
}

func (a *workflowActions) Preflight(_ context.Context, request flow.ActionRequest) error {
	if request.Stage.Wait != "" {
		if a.binding.Integration == nil {
			return errors.New("daemon wait requires a configured native gate")
		}
		return a.PreflightWait(request)
	}
	if request.Stage.Action != "github.open-pr" && request.Stage.Action != "git.push" &&
		request.Stage.Action != "comment" && request.Stage.Action != "github.merge" {
		return errors.New("daemon trusted action is unsupported")
	}
	for key, value := range request.Stage.With {
		if key != "title" && key != "base" && key != "body" && key != "method" && key != "recheck_heads" {
			return errors.New("daemon trusted action parameter is unsupported")
		}
		if len(value) > 64<<10 || secretfilter.Redact(value, a.secrets) != value {
			return errors.New("daemon action contains oversized text or a protected credential")
		}
	}
	if request.Stage.Action == "github.merge" && a.binding.Integration == nil {
		return errors.New("merge action requires a configured native integration gate")
	}
	return nil
}

func (a *workflowActions) Recover(ctx context.Context, request flow.ActionRequest) error {
	return a.Preflight(ctx, request)
}

func (a *workflowActions) Run(ctx context.Context, request flow.ActionRequest) (flow.ActionResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if request.CheckedDigest == "" {
		return flow.ActionResult{}, errors.New("daemon publication requires exact offline check evidence")
	}
	if request.Stage.Action == "git.push" {
		return flow.ActionResult{Summary: "Mint persisted validated workspace changes in the run branch.", Data: []byte(`{}`)}, nil
	}
	if request.Stage.Action == "comment" {
		body := request.Stage.With["body"]
		if body == "" || a.signing.IsZero() || request.Run == "" || request.Binding.Stage == "" ||
			a.record.State.Issue == "0" {
			return flow.ActionResult{}, errors.New("comment action requires explicit bounded text")
		}
		return a.comment(ctx, request, body)
	}
	if request.Stage.Action == "github.merge" {
		number := int(a.prNumber)
		if a.resumeStage == request.Binding.Stage {
			base := a.config.Projects[a.project].Integration.Where.Base
			if base == "" {
				var err error
				base, err = a.binding.Source.DefaultBranch(ctx)
				if err != nil {
					return flow.ActionResult{}, err
				}
			}
			head, merged, err := a.binding.Integration.RecoverMerge(ctx, number, a.record.Head, "mint/"+request.Run, base)
			if err != nil {
				return flow.ActionResult{}, err
			}
			if merged {
				data, _ := json.Marshal(map[string]string{"head": head})
				return flow.ActionResult{Summary: "The exact pull request head was already merged.", Data: data}, nil
			}
		}
		head, err := a.binding.Integration.Merge(ctx, number, a.record.Head)
		data, _ := json.Marshal(map[string]string{"head": head})
		return flow.ActionResult{Summary: "Mint merged the exact approved head.", Data: data}, err
	}
	current, err := flow.Snapshot(request.Workspace)
	if err != nil || flow.SnapshotDigest(current) != request.CheckedDigest {
		return flow.ActionResult{}, errors.New("draft publication workspace changed after offline checks")
	}
	base := request.Stage.With["base"]
	if base == "" {
		base = a.config.Projects[a.project].Integration.Where.Base
	}
	if base == "" {
		branch, err := a.binding.Source.DefaultBranch(ctx)
		if err != nil {
			return flow.ActionResult{}, err
		}
		base = branch
	}
	branch := "mint/" + request.Run
	type pull struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
		URL    string `json:"html_url"`
		Number int    `json:"number"`
		Draft  bool   `json:"draft"`
	}
	target := a.prefix() + "/pulls?state=all&head=" + url.QueryEscape(strings.Split(a.repo(), "/")[0]+":"+branch) + "&base=" + url.QueryEscape(base)
	response, err := a.binding.API.Request(ctx, "GET", target, nil)
	if err != nil {
		return flow.ActionResult{}, err
	}
	var existing []pull
	if response == nil || json.Unmarshal(response.Body, &existing) != nil || len(existing) > 1 {
		return flow.ActionResult{}, errors.New("run branch has ambiguous pull request publication")
	}
	var published pull
	if len(existing) == 1 {
		published = existing[0]
		if published.Head.SHA != a.record.Head {
			return flow.ActionResult{}, errors.New("existing run pull request changed head")
		}
	} else {
		title := request.Stage.With["title"]
		if title == "" {
			title = "Mint: " + request.Run
		}
		if len(title) > 256 || strings.ContainsAny(title, "\x00\r\n") {
			return flow.ActionResult{}, errors.New("draft title exceeds its text budget")
		}
		response, err = a.binding.API.Request(ctx, "POST", a.prefix()+"/pulls", map[string]any{
			"title": title, "head": branch, "base": base, "draft": true,
			"body": "Mint checked this workspace offline. Human review and native checks are required before merge.",
		})
		if err != nil {
			return flow.ActionResult{}, err
		}
		if response == nil || json.Unmarshal(response.Body, &published) != nil {
			return flow.ActionResult{}, errors.New("draft publication response is malformed")
		}
	}
	if published.Number <= 0 || published.URL != fmt.Sprintf("https://github.com/%s/pull/%d", a.repo(), published.Number) {
		return flow.ActionResult{}, errors.New("draft publication has an invalid repository identity")
	}
	a.prNumber = int64(published.Number)
	data, _ := json.Marshal(map[string]any{"number": published.Number, "url": published.URL, "head": a.record.Head})
	return flow.ActionResult{Summary: "Mint opened the checked draft pull request.", Data: data}, nil
}

func (a *workflowActions) comment(ctx context.Context, request flow.ActionRequest, text string) (flow.ActionResult, error) {
	mac := hmac.New(sha256.New, []byte(a.signing.Reveal()))
	for _, value := range []string{"mint:comment:v1", a.repo(), a.record.State.Issue, request.Run, request.Binding.Stage, text} {
		_, _ = fmt.Fprintf(mac, "%d:%s", len(value), value)
	}
	body := text + "\n\n<!-- mint:comment:v1:" + hex.EncodeToString(mac.Sum(nil)) + " -->"
	target := a.prefix() + "/issues/" + a.record.State.Issue + "/comments?per_page=100"
	seen := make(map[string]bool)
	for page := 0; target != ""; page++ {
		if page >= 100 || seen[target] {
			return flow.ActionResult{}, errors.New("comment recovery pagination exceeds its budget")
		}
		seen[target] = true
		response, err := a.binding.API.Request(ctx, "GET", target, nil)
		if err != nil {
			return flow.ActionResult{}, err
		}
		var comments []struct {
			Body string `json:"body"`
		}
		if response == nil || json.Unmarshal(response.Body, &comments) != nil || comments == nil {
			return flow.ActionResult{}, errors.New("comment recovery response is malformed")
		}
		for _, comment := range comments {
			if comment.Body == body {
				return flow.ActionResult{Summary: "Mint posted the configured source comment.", Data: []byte(`{}`)}, nil
			}
		}
		target = response.Next
	}
	_, err := a.binding.API.Request(ctx, "POST", a.prefix()+"/issues/"+a.record.State.Issue+"/comments", map[string]string{"body": body})
	return flow.ActionResult{Summary: "Mint posted the configured source comment.", Data: []byte(`{}`)}, err
}

func (a *workflowActions) repo() string {
	return strings.TrimPrefix(a.config.Projects[a.project].Repo, "github.com/")
}
func (a *workflowActions) prefix() string { return "/repos/" + a.repo() }

func (*workflowActions) PreflightWait(request flow.ActionRequest) error {
	if request.Stage.Wait != "approval" && request.Stage.Wait != "checks_green" {
		return errors.New("daemon wait condition is unsupported")
	}
	return nil
}

func (a *workflowActions) Ready(ctx context.Context, request flow.ActionRequest) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.PreflightWait(request); err != nil || a.binding.Integration == nil {
		return false, errors.New("daemon wait requires a configured native gate")
	}
	if request.Stage.Wait == "checks_green" {
		return a.binding.Integration.Checks(ctx, a.record.Head)
	}
	_, err := a.binding.Integration.Eligible(ctx, int(a.prNumber), a.record.Head)
	if errors.Is(err, integration.ErrNotReady) {
		return false, nil
	}
	return err == nil, err
}
