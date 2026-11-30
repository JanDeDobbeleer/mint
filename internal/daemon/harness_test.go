package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/githubapi/githubtest"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/source"
)

type offlineExecutor struct{ requests []rt.ExecRequest }

func (*offlineExecutor) Name() string { return "fake-offline" }
func (*offlineExecutor) Preflight(_ context.Context, policy core.ExecutionPolicy) error {
	return policy.Validate()
}
func (e *offlineExecutor) Exec(_ context.Context, request rt.ExecRequest) (rt.ExecResult, error) {
	e.requests = append(e.requests, request)
	return rt.ExecResult{Output: "pass"}, nil
}

type workflowRunner func(context.Context, flow.AgentRequest) (*a2a.Message, error)

func (f workflowRunner) Run(ctx context.Context, request flow.AgentRequest) (*a2a.Message, error) {
	return f(ctx, request)
}

// harness is a fake GitHub repository (acme/mint) holding one issue, number 3, labelled for the issue-to-pr flow.
// It records the order of the calls that matter: the claim (the label DELETE), comments and pull requests.
type harness struct {
	threadError error
	claimError  error
	reader      *source.GitHub
	t           *testing.T
	comments    map[int64]string
	cfg         *config.Config
	git         *githubtest.Fixture
	state       string
	labels      []string
	events      []string
	pulls       []map[string]any
	nextComment int64
	mu          sync.Mutex
}

const triggerLabel = "mint"

func newHarness(t *testing.T) *harness {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "mint.example.yaml"))
	require.NoError(t, err)
	cfg, err := config.Parse(data, "mint.yaml", config.Options{Daemon: true})
	require.NoError(t, err)
	project := cfg.Projects["example"]
	project.Repo, project.RepositoryID = "github.com/acme/mint", 1
	cfg.Projects["example"] = project
	git := githubtest.New(t)
	_, err = git.SetDefaultFiles(map[string]githubtest.File{"source.txt": {Mode: "100644", Data: []byte("source")}})
	require.NoError(t, err)
	reader, err := source.NewGitHub(git, "acme/mint", 1)
	require.NoError(t, err)
	h := &harness{t: t, git: git, cfg: cfg, reader: reader, labels: []string{triggerLabel}, state: "open", comments: map[int64]string{}}
	git.SetHook(h.hook)
	return h
}

func (h *harness) log(event string) { h.events = append(h.events, event) }

func (h *harness) hook(_ context.Context, method, target string, input any) (*githubapi.Response, error, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	u, _ := url.Parse(target)
	path := strings.TrimPrefix(u.Path, "/repos/acme/mint")
	switch {
	case method == http.MethodGet && path == "/issues/3":
		if h.threadError != nil {
			return nil, h.threadError, true
		}
		labels := make([]map[string]string, 0, len(h.labels))
		for _, label := range h.labels {
			labels = append(labels, map[string]string{"name": label})
		}
		return githubtest.JSON(200, map[string]any{"id": 33, "number": 3, "state": h.state, "title": "task", "body": "implement",
			"user": map[string]any{"login": "reader", "id": 7}, "labels": labels}), nil, true
	case method == http.MethodDelete && strings.HasPrefix(path, "/issues/3/labels/"):
		if h.claimError != nil {
			return nil, h.claimError, true
		}
		label, _ := url.PathUnescape(strings.TrimPrefix(path, "/issues/3/labels/"))
		index := slices.Index(h.labels, label)
		if index < 0 {
			return nil, githubapi.APIError{Status: http.StatusNotFound}, true
		}
		h.labels = slices.Delete(h.labels, index, index+1)
		h.log("claim:" + label)
		return githubtest.JSON(200, []any{}), nil, true
	case method == http.MethodPost && path == "/issues/3/comments":
		h.nextComment++
		h.comments[h.nextComment] = input.(map[string]string)["body"]
		h.log("comment:" + strconv.FormatInt(h.nextComment, 10))
		return githubtest.JSON(201, map[string]any{"id": h.nextComment}), nil, true
	case method == http.MethodPatch && strings.HasPrefix(path, "/issues/comments/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(path, "/issues/comments/"), 10, 64)
		h.comments[id] = input.(map[string]string)["body"]
		h.log("edit:" + strconv.FormatInt(id, 10))
		return githubtest.JSON(200, map[string]any{"id": id}), nil, true
	case method == http.MethodGet && path == "/pulls":
		return githubtest.JSON(200, h.pulls), nil, true
	case method == http.MethodPost && path == "/pulls":
		body := input.(map[string]any)
		h.pulls = append(h.pulls, map[string]any{"number": 8, "html_url": "https://github.com/acme/mint/pull/8", "head": body["head"], "draft": body["draft"]})
		h.log("pull")
		return githubtest.JSON(201, map[string]any{"number": 8, "html_url": "https://github.com/acme/mint/pull/8"}), nil, true
	}
	return nil, nil, false
}

func (h *harness) job() Job {
	return Job{Key: "example:issue-to-pr:3", Project: "example", Flow: "issue-to-pr", Trust: "maintainer",
		Event: core.Event{ID: "github:1:issue:33", Source: "github", Verified: true, Subject: "task", Body: "implement",
			Thread: core.ThreadRef{Source: "github", Key: "3"}}}
}

func (h *harness) workflows(executor rt.Executor, runner flow.AgentRunner, secrets ...core.Secret) *Workflows {
	h.t.Helper()
	worker, err := NewWorkflows(WorkflowOptions{
		Config: h.cfg, Executor: executor, Runner: runner, StateDirectory: h.t.TempDir(), Secrets: secrets,
		Bindings: map[string]ProjectBinding{"example": {Source: h.reader, API: h.git}},
	})
	require.NoError(h.t, err)
	return worker
}

func (h *harness) snapshot() (labels, events []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.labels), slices.Clone(h.events)
}

func (h *harness) comment(id int64) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.comments[id]
}

// runStageRunner is a well-behaved agent: the analyst reads a file, the coder writes result.txt.
func runStageRunner(t *testing.T, onFirst func()) workflowRunner {
	first := true
	return func(ctx context.Context, request flow.AgentRequest) (*a2a.Message, error) {
		if first && onFirst != nil {
			onFirst()
		}
		first = false
		payload := handoff.Payload{SchemaVersion: handoff.SchemaVersion, Kind: request.ExpectedKind, Summary: "Completed."}
		var arguments map[string]any
		tool := core.ToolRead
		if request.Name == "analyst" {
			require.Contains(t, request.Prompt, "implement")
			require.False(t, request.Broker.Policy().Allows(core.ToolExec))
			arguments = map[string]any{"path": "source.txt"}
		} else {
			require.False(t, request.Broker.Policy().Allows(core.ToolFetch))
			tool = core.ToolEdit
			arguments = map[string]any{"path": "result.txt", "content": "implemented", "digest": "", "revision": request.Broker.Revision()}
		}
		body, err := json.Marshal(arguments)
		require.NoError(t, err)
		output, err := request.Broker.Invoke(ctx, tool, body)
		require.NoError(t, err)
		var artifact map[string]any
		require.NoError(t, json.Unmarshal(output, &artifact))
		if request.Name == "analyst" {
			payload.Facts = []handoff.Fact{{Statement: "Source is available.", EvidenceRefs: []string{artifact["artifactId"].(string)}}}
		} else {
			payload.ArtifactRefs = []string{artifact["artifactId"].(string)}
		}
		encoded, err := json.Marshal(payload)
		require.NoError(t, err)
		return request.Broker.Finish(request.Binding, request.Name+"-result", encoded, request.ExpectedKind, handoff.NewValidator())
	}
}

func githubtestJSON(value any) *githubapi.Response { return githubtest.JSON(200, value) }
