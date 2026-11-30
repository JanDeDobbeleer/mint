package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	githubaction "github.com/JanDeDobbeleer/mint/internal/action/github"
	"github.com/JanDeDobbeleer/mint/internal/broker"
	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/publish"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/secretfilter"
	"github.com/JanDeDobbeleer/mint/internal/source"
)

// ProjectBinding is the authenticated GitHub access for one configured project.
type ProjectBinding struct {
	Source           *source.GitHub
	API              githubapi.API
	FetchCredentials []broker.FetchCredential
}

type WorkflowOptions struct {
	Config         *config.Config
	Runner         flow.AgentRunner
	Executor       rt.Executor
	HostExecutor   rt.Executor // runs `runs_on: windows` checks and prepare commands; nil when none is configured
	Bindings       map[string]ProjectBinding
	StateDirectory string
	DeniedPaths    []string
	Secrets        []core.Secret
}

// Workflows runs one flow for one claimed trigger. State is deliberately local and short-lived: the trigger label
// is the claim, an in-flight run is not resumed after a restart, and re-applying the label starts a new run.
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
	if options.Config == nil || options.Runner == nil || options.Executor == nil || !filepath.IsAbs(options.StateDirectory) {
		return nil, errors.New("workflow worker requires configuration and isolated runtime/controller storage")
	}
	for project := range options.Config.Projects {
		binding := options.Bindings[project]
		if binding.Source == nil || binding.API == nil {
			return nil, errors.New("workflow project is missing its authenticated source")
		}
	}
	return &Workflows{options: options}, nil
}

var errWorkspaceCleanup = errors.New("cannot clean up incomplete offline workspace")

func stageFiles(files map[string]source.File) (string, error) {
	return stageFilesWithCleanup(files, os.RemoveAll)
}

func stageFilesWithCleanup(files map[string]source.File, remove func(string) error) (path string, resultErr error) {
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

// runKey maps a job key to a short, branch-safe identifier.
func runKey(key string) string {
	sum := sha256.Sum256([]byte("mint:run:v1\x00" + key))
	return hex.EncodeToString(sum[:16])
}

// failureState classifies an error that happened before the run was claimed. Only transient errors are retried,
// because nothing has been consumed yet.
func failureState(err error) string {
	var fatal interface{ NonRetryable() }
	if errors.As(err, &fatal) {
		return "attention"
	}
	if _, retryable := core.RetryDelay(err); retryable {
		return "retry"
	}
	return "attention"
}

// Run claims and runs one job. The trigger label is consumed as the claim, so a later event for the same thread no
// longer matches the flow: nothing is deduplicated locally and nothing is resumed after a restart. Transient errors
// before the claim return "retry". Once the label is consumed every outcome is terminal and is reported in a
// status comment on the thread.
func (w *Workflows) Run(ctx context.Context, job Job) (resultState string, resultErr error) {
	binding, exists := w.options.Bindings[job.Project]
	if !exists || !job.Event.Verified || job.Event.Source != "github" {
		return "failed", errors.New("workflow requires a verified configured source")
	}
	issue, err := strconv.Atoi(job.Event.Thread.Key)
	if err != nil || issue <= 0 {
		return "failed", errors.New("workflow has an invalid source thread")
	}
	trigger := w.options.Config.Flows[job.Flow].On.Label
	if trigger == "" {
		return "failed", errors.New("flow has no trigger label")
	}
	current, err := binding.Source.Thread(ctx, issue)
	if err != nil {
		return failureState(err), err
	}
	var labels []string
	if current.Attrs["state"] != "open" || json.Unmarshal([]byte(current.Attrs["labels"]), &labels) != nil ||
		slices.Contains(labels, "mint:stop") || slices.Contains(labels, "mint:hold") || !slices.Contains(labels, trigger) {
		return "stopped", nil
	}
	snapshot, err := binding.Source.DefaultSnapshot(ctx)
	if err != nil {
		return failureState(err), err
	}
	repo := strings.TrimPrefix(w.options.Config.Projects[job.Project].Repo, "github.com/")
	run := runKey(job.Key)
	status := &thread{api: binding.API, repo: repo, issue: issue, secrets: w.options.Secrets}
	if claimed, err := status.claim(ctx, trigger); err != nil {
		return failureState(err), err
	} else if !claimed {
		return "stopped", nil
	}
	status.start(ctx, job.Flow, run, trigger)
	defer func() {
		// The caller's context may already be canceled by a stop label or a shutdown; the report must still go out.
		report, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		status.finish(report, job.Flow, trigger, resultState, resultErr)
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var uncertainShutdown atomic.Bool
	workspace, err := stageFiles(snapshot.Files)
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
		if err := os.RemoveAll(workspace); err != nil {
			resultState = "attention"
			resultErr = errors.Join(resultErr, fmt.Errorf("remove offline workspace: %w", err))
		}
	}()
	controller, err := os.MkdirTemp(w.options.StateDirectory, "controller-")
	if err != nil {
		return "failed", errors.New("cannot allocate isolated controller storage")
	}
	defer func() {
		if uncertainShutdown.Load() {
			resultState = "attention"
			resultErr = errors.Join(resultErr, fmt.Errorf("%w; retained controller storage: %s", core.ErrUnverifiedShutdown, controller))
			return
		}
		if err := os.RemoveAll(controller); err != nil {
			resultState = "attention"
			resultErr = errors.Join(resultErr, fmt.Errorf("remove controller storage: %w", err))
		}
	}()
	actions := &workflowActions{binding: binding, config: w.options.Config, project: job.Project, secrets: w.options.Secrets,
		repo: repo, baseSHA: snapshot.Head, thread: status}
	var hostExecutor rt.Executor
	if w.options.HostExecutor != nil {
		hostExecutor = trackedExecutor{Executor: w.options.HostExecutor, uncertain: &uncertainShutdown, cancel: cancel}
	}
	engine, err := flow.New(ctx, flow.Options{
		Config: w.options.Config, Project: job.Project, Flow: job.Flow, Run: run,
		Workspace: workspace, StateDirectory: controller, Runner: trackedAgentRunner{runner: w.options.Runner, uncertain: &uncertainShutdown, cancel: cancel},
		Executor: trackedExecutor{Executor: w.options.Executor, uncertain: &uncertainShutdown, cancel: cancel}, HostExecutor: hostExecutor,
		Actions: actions, Prompt: RenderInput(job),
		DeniedPaths: append(slices.Clone(w.options.DeniedPaths), w.options.StateDirectory), Secrets: w.options.Secrets,
		FetchCredentials: binding.FetchCredentials,
	})
	if err != nil {
		return "failed", err
	}
	result, runErr := engine.Run(ctx)
	status.pullRequest = actions.pullRequest
	if result != nil && result.Task.Status.State == a2a.TaskStateInputRequired && errors.Is(runErr, flow.ErrInputRequired) {
		return "needs_input", nil
	}
	if ctx.Err() != nil {
		return "stopped", nil
	}
	if runErr != nil {
		return "failed", runErr
	}
	return "done", nil
}

// thread posts and updates the one status comment of a run, and consumes the trigger label.
type thread struct {
	api         githubapi.API
	repo        string
	pullRequest string
	secrets     []core.Secret
	issue       int
	commentID   int64
}

func (t *thread) path(suffix string) string {
	return "/repos/" + t.repo + "/issues/" + strconv.Itoa(t.issue) + suffix
}

// claim removes the trigger label. It reports false when the label was already gone, which means another worker
// or the maintainer got there first.
func (t *thread) claim(ctx context.Context, label string) (bool, error) {
	response, err := t.api.Request(ctx, http.MethodDelete, t.path("/labels/"+url.PathEscape(label)), nil)
	if apiErr, ok := errors.AsType[githubapi.APIError](err); ok && apiErr.Status == http.StatusNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if response == nil || response.Status != http.StatusOK {
		return false, errors.New("trigger label could not be consumed")
	}
	return true, nil
}

func (t *thread) start(ctx context.Context, flowName, run, label string) {
	t.commentID = t.write(ctx, 0, fmt.Sprintf("Mint started flow `%s` (run `%s`). If this run is interrupted, re-apply the `%s` label to start again.",
		flowName, run, label))
}

func (t *thread) finish(ctx context.Context, flowName, label, state string, err error) {
	var text string
	switch state {
	case "done":
		text = fmt.Sprintf("Mint finished flow `%s`.", flowName)
		if t.pullRequest != "" {
			text += " Draft pull request: " + t.pullRequest
		}
	case "needs_input":
		text = fmt.Sprintf("Mint needs more information to continue flow `%s`. Update the thread, then re-apply the `%s` label.", flowName, label)
	case "stopped":
		text = fmt.Sprintf("Mint stopped flow `%s` (stop label, hold label or shutdown). Re-apply the `%s` label to start again.", flowName, label)
	default:
		reason := "unknown error"
		if err != nil {
			reason = secretfilter.Redact(err.Error(), t.secrets)
			if len(reason) > 500 {
				reason = reason[:500] + "..."
			}
		}
		text = fmt.Sprintf("Mint stopped flow `%s` with an error: %s\n\nRe-apply the `%s` label to retry.", flowName, reason, label)
	}
	t.commentID = t.write(ctx, t.commentID, text)
}

// write creates the status comment, or edits it when id is set. A failure to report never fails the run.
func (t *thread) write(ctx context.Context, id int64, text string) int64 {
	if id != 0 {
		path := "/repos/" + t.repo + "/issues/comments/" + strconv.FormatInt(id, 10)
		if response, err := t.api.Request(ctx, http.MethodPatch, path, map[string]string{"body": text}); err == nil && response != nil {
			return id
		}
	}
	response, err := t.api.Request(ctx, http.MethodPost, t.path("/comments"), map[string]string{"body": text})
	if err != nil || response == nil {
		return id
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(response.Body, &created) != nil || created.ID <= 0 {
		return id
	}
	return created.ID
}

// workflowActions are the only publication actions the daemon trusts. An agent never holds a GitHub credential:
// Mint validates the checked workspace and pushes it itself.
type workflowActions struct {
	binding     ProjectBinding
	config      *config.Config
	thread      *thread
	project     string
	repo        string
	baseSHA     string
	pullRequest string
	secrets     []core.Secret
}

func (a *workflowActions) Preflight(_ context.Context, request flow.ActionRequest) error {
	if request.Stage.Wait != "" {
		return errors.New("daemon flows have no wait stages")
	}
	if request.Stage.Action != "github.open-pr" && request.Stage.Action != "comment" {
		return errors.New("daemon trusted action is unsupported")
	}
	for key, value := range request.Stage.With {
		if key != "title" && key != "base" && key != "body" {
			return errors.New("daemon trusted action parameter is unsupported")
		}
		if len(value) > 64<<10 || secretfilter.Redact(value, a.secrets) != value {
			return errors.New("daemon action contains oversized text or a protected credential")
		}
	}
	return nil
}

func (a *workflowActions) Run(ctx context.Context, request flow.ActionRequest) (flow.ActionResult, error) {
	if request.CheckedDigest == "" {
		return flow.ActionResult{}, errors.New("daemon publication requires exact offline check evidence")
	}
	if request.Stage.Action == "comment" {
		body := request.Stage.With["body"]
		if body == "" || len(body) > 64<<10 {
			return flow.ActionResult{}, errors.New("comment action requires explicit bounded text")
		}
		_, err := a.binding.API.Request(ctx, http.MethodPost, a.thread.path("/comments"), map[string]string{"body": body})
		return flow.ActionResult{Summary: "Mint posted the configured source comment.", Data: []byte(`{}`)}, err
	}
	current, err := flow.Snapshot(request.Workspace)
	if err != nil || flow.SnapshotDigest(current) != request.CheckedDigest {
		return flow.ActionResult{}, errors.New("draft publication workspace changed after offline checks")
	}
	policy := a.config.Output
	if project := a.config.Projects[a.project]; project.Output != nil {
		policy = *project.Output
	}
	changed, err := githubaction.ValidateDiff(request.Baseline, current, policy, a.secrets)
	if err != nil {
		return flow.ActionResult{}, err
	}
	if len(changed) == 0 {
		return flow.ActionResult{}, errors.New("the run produced no changes to publish")
	}
	changes := make(map[string]publish.File)
	var removed []string
	for _, path := range changed {
		file, exists := current[path]
		if !exists {
			removed = append(removed, path)
			continue
		}
		mode := "100644"
		if file.Mode&0o111 != 0 {
			mode = "100755"
		}
		changes[path] = publish.File{Data: file.Data, Mode: mode}
	}
	base := request.Stage.With["base"]
	if base == "" {
		if base, err = a.binding.Source.DefaultBranch(ctx); err != nil {
			return flow.ActionResult{}, err
		}
	}
	branch := publish.BranchPrefix + request.Run
	title := request.Stage.With["title"]
	if title == "" {
		title = "Mint: " + request.Run
	}
	if len(title) > 256 || strings.ContainsAny(title, "\x00\r\n") {
		return flow.ActionResult{}, errors.New("draft title exceeds its text budget")
	}
	head, err := publish.Push(ctx, a.binding.API, a.repo, branch, a.baseSHA, title, changes, removed)
	if err != nil {
		return flow.ActionResult{}, err
	}
	published, err := a.openPullRequest(ctx, branch, base, title)
	if err != nil {
		return flow.ActionResult{}, err
	}
	a.pullRequest = published.URL
	data, _ := json.Marshal(map[string]any{"number": published.Number, "url": published.URL, "head": head})
	return flow.ActionResult{Summary: "Mint opened the checked draft pull request.", Data: data}, nil
}

type pullRequest struct {
	URL    string `json:"html_url"`
	Number int    `json:"number"`
}

// openPullRequest reuses the open pull request for the run branch, which follows the branch when it is moved, or
// opens a draft one.
func (a *workflowActions) openPullRequest(ctx context.Context, branch, base, title string) (pullRequest, error) {
	prefix := "/repos/" + a.repo
	target := prefix + "/pulls?state=open&head=" + url.QueryEscape(strings.Split(a.repo, "/")[0]+":"+branch) + "&base=" + url.QueryEscape(base)
	response, err := a.binding.API.Request(ctx, http.MethodGet, target, nil)
	if err != nil {
		return pullRequest{}, err
	}
	var existing []pullRequest
	if response == nil || json.Unmarshal(response.Body, &existing) != nil || len(existing) > 1 {
		return pullRequest{}, errors.New("run branch has ambiguous pull request publication")
	}
	published := pullRequest{}
	if len(existing) == 1 {
		published = existing[0]
	} else {
		response, err = a.binding.API.Request(ctx, http.MethodPost, prefix+"/pulls", map[string]any{
			"title": title, "head": branch, "base": base, "draft": true,
			"body": "Mint checked this workspace offline. Human review and native checks are required before merge.",
		})
		if err != nil {
			return pullRequest{}, err
		}
		if response == nil || json.Unmarshal(response.Body, &published) != nil {
			return pullRequest{}, errors.New("draft publication response is malformed")
		}
	}
	if published.Number <= 0 || published.URL != fmt.Sprintf("https://github.com/%s/pull/%d", a.repo, published.Number) {
		return pullRequest{}, errors.New("draft publication has an invalid repository identity")
	}
	return published, nil
}
