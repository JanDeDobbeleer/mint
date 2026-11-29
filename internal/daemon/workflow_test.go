package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/cleanup"
	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	"github.com/JanDeDobbeleer/mint/internal/integration"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/journal/journaltest"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/source"
	"github.com/JanDeDobbeleer/mint/internal/state"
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

func TestWorkflowRecoversMergedActionOnlyForResumedStage(t *testing.T) {
	run, head, merged := strings.Repeat("a", 32), strings.Repeat("b", 40), strings.Repeat("c", 40)
	project := config.Project{Repo: "github.com/acme/mint", RepositoryID: 1,
		Integration: config.Integration{Strategy: "merge", Method: "merge", Where: config.Where{Base: "main"}}}
	git := journaltest.New(t)
	writes := 0
	git.SetHook(func(_ context.Context, method, target string, _ any) (*githubapi.Response, error, bool) {
		if method != "GET" {
			writes++
			return nil, errors.New("unexpected write"), true
		}
		if !strings.HasSuffix(target, "/pulls/8") {
			return nil, errors.New("unexpected read"), true
		}
		return journaltest.JSON(200, map[string]any{"number": 8, "state": "closed", "merged": true,
			"merge_commit_sha": merged, "head": map[string]any{"sha": head, "ref": "mint/" + run,
				"repo": map[string]int{"id": 1}}, "base": map[string]any{"ref": "main", "repo": map[string]int{"id": 1}}}), nil, true
	})
	gate, err := integration.New(git, project, []int64{7})
	require.NoError(t, err)
	action := workflowActions{record: &journal.Record{Head: head}, mu: &sync.Mutex{},
		config: &config.Config{Projects: map[string]config.Project{"example": project}}, project: "example",
		binding: ProjectBinding{Integration: gate}, prNumber: 8, resumeStage: "merge"}
	request := flow.ActionRequest{Run: run, CheckedDigest: "checked", Binding: handoff.Binding{Stage: "merge"},
		Stage: config.Stage{Action: "github.merge"}}
	result, err := action.Run(t.Context(), request)
	require.NoError(t, err)
	require.JSONEq(t, `{"head":"`+merged+`"}`, string(result.Data))
	require.Zero(t, writes)
	action.resumeStage = "other"
	_, err = action.Run(t.Context(), request)
	require.ErrorIs(t, err, integration.ErrNotReady)
	require.Zero(t, writes)
}

func TestWorkflowPublishesParksAndRecoversSignedMultiStageCheckpoint(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "mint.example.yaml"))
	require.NoError(t, err)
	cfg, err := config.Parse(data, "mint.yaml", config.Options{Daemon: true})
	require.NoError(t, err)
	project := cfg.Projects["example"]
	project.Repo, project.RepositoryID = "github.com/acme/mint", 1
	project.Integration = config.Integration{Strategy: "merge", Method: "merge",
		Where: config.Where{Base: "main", ChecksGreen: true}}
	cfg.Projects["example"] = project
	graph := cfg.Flows["issue-to-pr"]
	stage := graph.Stages["publish"]
	stage.Next = "approval"
	graph.Stages["publish"] = stage
	graph.Stages["approval"] = config.Stage{Wait: "approval", Next: "merge"}
	graph.Stages["merge"] = config.Stage{Action: "github.merge"}
	cfg.Flows["issue-to-pr"] = graph
	git := journaltest.New(t)
	_, err = git.SetDefaultFiles(map[string]journaltest.File{"source.txt": {Mode: "100644", Data: []byte("source")}})
	require.NoError(t, err)
	ready, merged, published, merges := false, false, 0, 0
	head := ""
	git.SetHook(func(_ context.Context, method, target string, input any) (*githubapi.Response, error, bool) {
		u, _ := url.Parse(target)
		path := strings.TrimPrefix(u.Path, "/repos/acme/mint")
		switch {
		case path == "/issues/3":
			return journaltest.JSON(200, map[string]any{"id": 33, "number": 3, "state": "open", "title": "task", "body": "implement",
				"user": map[string]any{"login": "reader", "id": 7}, "labels": []any{map[string]string{"name": "mint"}}}), nil, true
		case method == "GET" && path == "/pulls":
			items := []any{}
			if published > 0 {
				items = append(items, map[string]any{"number": 8, "html_url": "https://github.com/acme/mint/pull/8",
					"head": map[string]string{"sha": head}, "draft": !ready})
			}
			return journaltest.JSON(200, items), nil, true
		case method == "POST" && path == "/pulls":
			branch := input.(map[string]any)["head"].(string)
			var exists bool
			head, exists = git.Ref("refs/heads/" + branch)
			if !exists {
				return nil, errors.New("publication has no persisted code branch"), true
			}
			published++
			return nil, githubapi.RequestError{}, true
		case path == "/pulls/8" && method == "GET":
			state := "open"
			if merged {
				state = "closed"
			}
			return journaltest.JSON(200, map[string]any{"number": 8, "state": state, "merged": merged, "merge_commit_sha": head, "draft": !ready, "mergeable_state": "clean",
				"head": map[string]any{"sha": head, "ref": "mint/" + journal.RunKey("example:issue-to-pr:3"), "repo": map[string]int{"id": 1}},
				"base": map[string]any{"ref": "main", "repo": map[string]int{"id": 1}}}), nil, true
		case strings.HasSuffix(path, "/reviews"):
			return journaltest.JSON(200, []any{map[string]any{"id": 12, "user": map[string]int{"id": 7},
				"commit_id": head, "state": "APPROVED"}}), nil, true
		case strings.HasSuffix(path, "/check-runs"):
			return journaltest.JSON(200, map[string]any{"check_runs": []any{map[string]any{"id": 8, "app": map[string]int{"id": 1},
				"name": "test", "status": "completed", "conclusion": "success"}}}), nil, true
		case strings.HasSuffix(path, "/status"):
			return journaltest.JSON(200, map[string]any{"state": "success", "statuses": []any{}}), nil, true
		case method == "PUT" && path == "/pulls/8/merge":
			require.Equal(t, head, input.(map[string]string)["sha"])
			merges++
			merged = true
			return nil, githubapi.RequestError{}, true
		}
		return nil, nil, false
	})
	key := core.NewSecretString("workflow-test-signing-key")
	defer key.Destroy()
	log, err := journal.New(git, "acme/mint", state.Author{UserID: 42, AppID: 99}, key, "worker")
	require.NoError(t, err)
	defer log.Close()
	reader, err := source.NewGitHub(git, "acme/mint", 1)
	require.NoError(t, err)
	gate, err := integration.New(git, project, []int64{7})
	require.NoError(t, err)
	executor := &offlineExecutor{}
	calls := []string{}
	options := WorkflowOptions{Config: cfg, Signing: key, ConfigDigest: strings.Repeat("c", 64),
		StateDirectory: t.TempDir(), Owner: "worker", Executor: executor,
		Bindings: map[string]ProjectBinding{"example": {Source: reader, Journal: log, API: git, Integration: gate}}}
	if goruntime.GOOS == "windows" {
		manager, err := cleanup.New(options.StateDirectory, os.TempDir(), []byte(strings.Repeat("x", 32)))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, manager.Close()) })
		options.Cleanup = manager
	}
	options.Runner = workflowRunner(func(ctx context.Context, request flow.AgentRequest) (*a2a.Message, error) {
		calls = append(calls, request.Name)
		if request.Name == "analyst" {
			require.Contains(t, request.Prompt, "implement")
			require.Contains(t, request.Prompt, "task")
		}
		payload := handoff.Payload{SchemaVersion: handoff.SchemaVersion, Kind: request.ExpectedKind, Summary: "Completed."}
		var arguments map[string]any
		tool := core.ToolRead
		if request.Name == "analyst" {
			require.False(t, request.Broker.Policy().Allows(core.ToolExec))
			require.False(t, request.Broker.Policy().Allows(core.ToolEdit))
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
	})
	job := Job{Key: "example:issue-to-pr:3", Project: "example", Flow: "issue-to-pr",
		Event: core.Event{ID: "reconcile:claimed", Source: "github", Verified: true, Thread: core.ThreadRef{Source: "github", Key: "3"}}}
	initial, err := reader.DefaultSnapshot(t.Context())
	require.NoError(t, err)
	_, err = log.Claim(t.Context(), journal.RunKey(job.Key), initial.Head, 3, job.Flow, options.ConfigDigest)
	require.NoError(t, err)
	worker, err := NewWorkflows(options)
	require.NoError(t, err)
	status, err := worker.Run(t.Context(), job)
	require.ErrorIs(t, err, flow.ErrRetry)
	require.Equal(t, "retry", status)
	require.Equal(t, 1, published)
	time.Sleep(1100 * time.Millisecond)
	worker, err = NewWorkflows(options)
	require.NoError(t, err)
	status, err = worker.Run(t.Context(), job)
	require.NoError(t, err)
	require.Equal(t, "input_required", status)
	require.Equal(t, []string{"analyst", "coder"}, calls)
	require.Equal(t, 1, published)
	record, err := log.Load(t.Context(), journal.RunKey(job.Key), 3, options.ConfigDigest)
	require.NoError(t, err)
	require.Equal(t, head, record.Head)
	require.NotEmpty(t, record.Checkpoint)
	require.NotContains(t, string(record.Checkpoint), options.StateDirectory)
	ready = true
	recovered, err := NewWorkflows(options)
	require.NoError(t, err)
	status, err = recovered.Run(t.Context(), job)
	require.ErrorIs(t, err, flow.ErrRetry)
	require.Equal(t, "retry", status)
	require.Equal(t, 1, merges)
	time.Sleep(1100 * time.Millisecond)
	recovered, err = NewWorkflows(options)
	require.NoError(t, err)
	status, err = recovered.Run(t.Context(), job)
	require.NoError(t, err)
	require.Equal(t, "done", status)
	require.Equal(t, []string{"analyst", "coder"}, calls)
	require.Equal(t, 1, published)
	require.Equal(t, 1, merges)
	record, err = log.Load(t.Context(), journal.RunKey(job.Key), 3, options.ConfigDigest)
	require.NoError(t, err)
	require.Equal(t, head, record.Head)
	require.Equal(t, "done", record.State.Stage)
	for _, request := range executor.requests {
		require.Equal(t, core.NetworkDisabled, request.Policy.Network)
		require.NotContains(t, request.Command.Env, "COPILOT_GITHUB_TOKEN")
	}
	entries, err := os.ReadDir(options.StateDirectory)
	require.NoError(t, err)
	if options.Cleanup != nil {
		require.Len(t, entries, 1)
		require.Equal(t, "cleanup-ledger-v2", entries[0].Name())
		ledger, err := os.ReadDir(filepath.Join(options.StateDirectory, "cleanup-ledger-v2"))
		require.NoError(t, err)
		require.Len(t, ledger, 1)
		require.Equal(t, "sweep.lock", ledger[0].Name())
	} else {
		require.Empty(t, entries)
	}
}
