package flow

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
)

func (e *Engine) hook(ctx context.Context, hook *config.Hook, stage string) error {
	if hook == nil || !e.options.Durable {
		return nil
	}
	if len(hook.Command) == 0 {
		return errors.New("offline lifecycle hook has no approved command")
	}
	if hook.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, hook.Timeout)
		defer cancel()
	}
	binding := handoff.Binding{Run: e.result.Run, TaskID: e.result.Run, ContextID: e.result.Task.ContextID,
		Stage: stage + "-hook", Sender: "mint", Recipient: "mint", Attempt: 1, Sequence: e.result.Sequence + 1}
	b, err := e.newBroker(core.ToolPolicy{Network: core.NetworkDisabled, Workspace: core.WorkspaceReadWrite,
		Tools: []string{core.ToolExec}}, e.project.Sandbox, binding)
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()
	data, _ := json.Marshal(map[string]any{"command": hook.Command[0], "args": hook.Command[1:],
		"directory": ".", "revision": b.Revision()})
	output, err := b.Invoke(ctx, core.ToolExec, data)
	if err != nil {
		return errors.New("offline lifecycle hook could not execute")
	}
	var result rt.ExecResult
	if json.Unmarshal(output, &result) != nil || result.ExitCode != 0 || result.Truncated {
		return errors.New("offline lifecycle hook failed or returned incomplete output")
	}
	return nil
}
