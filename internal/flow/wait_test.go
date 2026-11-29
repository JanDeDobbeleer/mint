package flow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/a2aproject/a2a-go/v2/a2a"
)

type waitFixture bool

func (waitFixture) Preflight(context.Context, ActionRequest) error       { return nil }
func (w waitFixture) Ready(context.Context, ActionRequest) (bool, error) { return bool(w), nil }

func TestDurableWaitParksAndResumesTheClaimedRun(t *testing.T) {
	options := flowOptions(t)
	options.Config.Flows["local"] = config.Flow{Stages: map[string]config.Stage{"approve": {Wait: "approval"}}}
	options.Run = strings.Repeat("a", 32)
	options.Waiter = waitFixture(false)
	options.Durable = true
	engine, err := New(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}

	result, err := engine.Run(t.Context())
	if !errors.Is(err, ErrInputRequired) || result.Run != options.Run ||
		result.Task.Status.State != a2a.TaskStateInputRequired || result.Attempts["approve"] != 0 {
		t.Fatal("waiting exhausted attempts or lost the claimed run")
	}
	replay, err := engine.ReplaySnapshot()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := WorkspaceDigest(options.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	options.Resume = &Checkpoint{Result: result, Replay: replay, WorkspaceDigest: digest}
	options.Waiter = waitFixture(true)
	resumed, err := New(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	result, err = resumed.Run(t.Context())
	if err != nil || result.Run != options.Run || result.Task.Status.State != a2a.TaskStateCompleted {
		t.Fatal("satisfied wait did not resume the same claimed run")
	}
}

func TestAfterStageHookFailureFailsCompletedWait(t *testing.T) {
	options := flowOptions(t)
	options.Config.Flows["local"] = config.Flow{Stages: map[string]config.Stage{"approve": {Wait: "approval"}}}
	options.Config.Hooks.AfterStage = &config.Hook{Command: []string{"go"}}
	options.Run = strings.Repeat("a", 32)
	options.Waiter = waitFixture(true)
	options.Durable = true
	executor := options.Executor.(*checkExecutor)
	executor.fail = 1
	engine, err := New(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	result, err := engine.Run(t.Context())
	if err == nil || result.Task.Status.State != a2a.TaskStateFailed {
		t.Fatal("failing after-stage hook was ignored")
	}
}
