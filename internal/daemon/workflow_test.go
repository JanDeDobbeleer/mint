package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
)

func TestRunConsumesTheTriggerLabelBeforeAnyAgentThenPublishesADraftPullRequest(t *testing.T) {
	h := newHarness(t)
	executor := &offlineExecutor{}
	var eventsBeforeFirstAgent []string
	runner := runStageRunner(t, func() { _, eventsBeforeFirstAgent = h.snapshot() })
	worker := h.workflows(executor, runner)
	status, err := worker.Run(t.Context(), h.job())
	require.NoError(t, err)
	require.Equal(t, "done", status)

	require.Equal(t, []string{"claim:mint", "comment:1"}, eventsBeforeFirstAgent,
		"the label is consumed and the status comment posted before any agent runs")
	labels, events := h.snapshot()
	require.Empty(t, labels, "the trigger label stays consumed")
	require.Equal(t, []string{"claim:mint", "comment:1", "pull", "edit:1"}, events)

	branch := "mint/" + runKey(h.job().Key)
	head, ok := h.git.Ref(branch)
	require.True(t, ok, "the run branch exists")
	main, _ := h.git.Ref("main")
	commit, _ := h.git.Commit(head)
	require.Equal(t, []string{main}, commit.Parents, "the branch commit sits directly on the default branch")
	files, err := h.git.Files(head)
	require.NoError(t, err)
	require.Equal(t, "implemented", string(files["result.txt"].Data), "the agent's change is published")
	require.Equal(t, "source", string(files["source.txt"].Data), "untouched files carry over")
	require.Len(t, h.pulls, 1)
	require.Equal(t, branch, h.pulls[0]["head"])
	require.Equal(t, true, h.pulls[0]["draft"], "Mint opens a draft for human review")

	require.Contains(t, h.comment(1), "Draft pull request: https://github.com/acme/mint/pull/8", "the status comment is updated in place")
	for _, request := range executor.requests {
		require.Equal(t, core.NetworkDisabled, request.Policy.Network)
		require.NotContains(t, request.Command.Env, "COPILOT_GITHUB_TOKEN")
	}
	entries, err := os.ReadDir(worker.options.StateDirectory)
	require.NoError(t, err)
	require.Empty(t, entries, "controller storage is removed after a verified shutdown")
}

func TestRunDoesNothingWhenTheTriggerLabelIsAlreadyGone(t *testing.T) {
	h := newHarness(t)
	h.labels = nil
	called := false
	worker := h.workflows(&offlineExecutor{}, workflowRunner(func(context.Context, flow.AgentRequest) (*a2a.Message, error) {
		called = true
		return nil, errors.New("must not run")
	}))
	status, err := worker.Run(t.Context(), h.job())
	require.NoError(t, err)
	require.Equal(t, "stopped", status, "a later event for a claimed thread no longer matches the flow")
	require.False(t, called)
	_, events := h.snapshot()
	require.Empty(t, events, "nothing is consumed or posted")
}

func TestRunStopsForAStopHoldOrClosedThread(t *testing.T) {
	for name, setup := range map[string]func(*harness){
		"stop label": func(h *harness) { h.labels = []string{triggerLabel, "mint:stop"} },
		"hold label": func(h *harness) { h.labels = []string{triggerLabel, "mint:hold"} },
		"closed":     func(h *harness) { h.state = "closed" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			setup(h)
			called := false
			worker := h.workflows(&offlineExecutor{}, workflowRunner(func(context.Context, flow.AgentRequest) (*a2a.Message, error) {
				called = true
				return nil, errors.New("must not run")
			}))
			status, err := worker.Run(t.Context(), h.job())
			require.NoError(t, err)
			require.Equal(t, "stopped", status)
			require.False(t, called)
			labels, events := h.snapshot()
			require.Contains(t, labels, triggerLabel, "the label is not consumed for a run that never started")
			require.Empty(t, events)
		})
	}
}

func TestRunThatLosesTheClaimRaceDoesNothing(t *testing.T) {
	h := newHarness(t)
	h.claimError = githubapi.APIError{Status: http.StatusNotFound}
	called := false
	worker := h.workflows(&offlineExecutor{}, workflowRunner(func(context.Context, flow.AgentRequest) (*a2a.Message, error) {
		called = true
		return nil, errors.New("must not run")
	}))
	status, err := worker.Run(t.Context(), h.job())
	require.NoError(t, err)
	require.Equal(t, "stopped", status, "another worker or the maintainer consumed the label first")
	require.False(t, called)
	_, events := h.snapshot()
	require.Empty(t, events, "the loser posts no comment")
}

func TestTransientErrorsBeforeTheClaimAreRetriedWithoutConsumingTheLabel(t *testing.T) {
	for name, setup := range map[string]func(*harness){
		"reading the thread":  func(h *harness) { h.threadError = githubapi.APIError{Status: http.StatusBadGateway} },
		"consuming the label": func(h *harness) { h.claimError = githubapi.APIError{Status: http.StatusServiceUnavailable} },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			setup(h)
			worker := h.workflows(&offlineExecutor{}, workflowRunner(func(context.Context, flow.AgentRequest) (*a2a.Message, error) {
				return nil, errors.New("must not run")
			}))
			status, err := worker.Run(t.Context(), h.job())
			require.Error(t, err)
			require.Equal(t, "retry", status)
			labels, events := h.snapshot()
			require.Equal(t, []string{triggerLabel}, labels, "the label survives so the retry still has its trigger")
			require.Empty(t, events)
		})
	}
}

func TestFailureAfterTheClaimIsTerminalAndReportedWithoutSecrets(t *testing.T) {
	h := newHarness(t)
	secret := core.NewSecretString("hunter2-credential")
	defer secret.Destroy()
	worker := h.workflows(&offlineExecutor{}, workflowRunner(func(context.Context, flow.AgentRequest) (*a2a.Message, error) {
		return nil, errors.New("agent exploded using hunter2-credential")
	}), secret)
	status, err := worker.Run(t.Context(), h.job())
	require.Error(t, err)
	require.Equal(t, "failed", status, "once the label is consumed nothing is retried automatically")
	labels, events := h.snapshot()
	require.Empty(t, labels)
	require.Equal(t, []string{"claim:mint", "comment:1", "edit:1"}, events)
	final := h.comment(1)
	require.Contains(t, final, "with an error")
	require.Contains(t, final, "Re-apply the `mint` label to retry")
	require.NotContains(t, final, "hunter2-credential", "a protected value never reaches a public comment")
	require.Empty(t, h.pulls)
	_, ok := h.git.Ref("mint/" + runKey(h.job().Key))
	require.False(t, ok, "a failed run publishes nothing")
}

func TestAnAgentThatNeedsInformationIsReportedNotParked(t *testing.T) {
	h := newHarness(t)
	worker := h.workflows(&offlineExecutor{}, workflowRunner(func(_ context.Context, request flow.AgentRequest) (*a2a.Message, error) {
		data, err := json.Marshal(handoff.Payload{
			SchemaVersion: handoff.SchemaVersion, Kind: handoff.KindContextRequest, Summary: "Need a staged dependency.",
			Requests: []handoff.ContextRequest{{Source: "dependency:example-module", Reason: "Not available offline."}},
		})
		require.NoError(t, err)
		return request.Broker.Finish(request.Binding, "needs-input", data, request.ExpectedKind, handoff.NewValidator())
	}))
	status, err := worker.Run(t.Context(), h.job())
	require.NoError(t, err)
	require.Equal(t, "needs_input", status)
	require.Contains(t, h.comment(1), "needs more information")
	require.Contains(t, h.comment(1), "re-apply the `mint` label")
	require.Empty(t, h.pulls)
}

func TestACanceledRunReportsThatItStoppedEvenThoughItsContextIsDone(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	worker := h.workflows(&offlineExecutor{}, workflowRunner(func(context.Context, flow.AgentRequest) (*a2a.Message, error) {
		cancel()
		return nil, errors.New("interrupted")
	}))
	status, err := worker.Run(ctx, h.job())
	require.NoError(t, err)
	require.Equal(t, "stopped", status)
	require.Contains(t, h.comment(1), "stopped flow", "the final comment is written with a fresh context")
	require.Contains(t, h.comment(1), "Re-apply the `mint` label")
}

func TestRunRefusesAFlowWithoutATriggerLabelAndUnverifiedJobs(t *testing.T) {
	h := newHarness(t)
	graph := h.cfg.Flows["issue-to-pr"]
	graph.On.Label = ""
	h.cfg.Flows["issue-to-pr"] = graph
	worker := h.workflows(&offlineExecutor{}, workflowRunner(func(context.Context, flow.AgentRequest) (*a2a.Message, error) { return nil, nil }))
	status, err := worker.Run(t.Context(), h.job())
	require.ErrorContains(t, err, "no trigger label")
	require.Equal(t, "failed", status)

	h = newHarness(t)
	worker = h.workflows(&offlineExecutor{}, workflowRunner(func(context.Context, flow.AgentRequest) (*a2a.Message, error) { return nil, nil }))
	for name, mutate := range map[string]func(*Job){
		"unverified":      func(j *Job) { j.Event.Verified = false },
		"other source":    func(j *Job) { j.Event.Source = "cron" },
		"bad thread":      func(j *Job) { j.Event.Thread.Key = "abc" },
		"zero thread":     func(j *Job) { j.Event.Thread.Key = "0" },
		"unknown project": func(j *Job) { j.Project = "other" },
	} {
		job := h.job()
		mutate(&job)
		status, err := worker.Run(t.Context(), job)
		require.Error(t, err, name)
		require.Equal(t, "failed", status, name)
	}
	_, events := h.snapshot()
	require.Empty(t, events)
}

func TestFailureStateOnlyRetriesTransientErrors(t *testing.T) {
	for name, c := range map[string]struct {
		err   error
		state string
	}{
		"unavailable":          {githubapi.APIError{Status: 503}, "retry"},
		"rate limited":         {core.ErrRateLimited{RetryAfter: time.Second}, "retry"},
		"invalid":              {errors.New("invalid source"), "attention"},
		"cleanup failure":      {errors.Join(core.ErrRateLimited{RetryAfter: time.Second}, githubapi.CredentialCleanupError{}), "attention"},
		"non-retryable status": {githubapi.APIError{Status: 404}, "attention"},
	} {
		t.Run(name, func(t *testing.T) { require.Equal(t, c.state, failureState(c.err)) })
	}
	require.True(t, slices.Contains([]string{"retry", "attention"}, failureState(nil)))
}
