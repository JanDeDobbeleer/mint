package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
)

func (e *Engine) checks(ctx context.Context, name string, stage config.Stage, attempt int) (*a2a.Message, error) {
	binding := e.binding(name, "mint", stage.Next, attempt)
	b, err := e.newBroker(core.ToolPolicy{
		Network: core.NetworkDisabled, Workspace: core.WorkspaceReadWrite,
		Tools: []string{core.ToolExec, core.ToolFinish},
	}, e.project.Sandbox, binding)
	if err != nil {
		return nil, err
	}
	defer func() { _ = b.Close() }()
	results := make(map[string]rt.ExecResult)
	facts := []handoff.Fact{}
	requested := []string{}
	failed := false
	for _, check := range e.project.Checks {
		data, err := json.Marshal(map[string]any{
			"command": check.Command[0], "args": check.Command[1:], "directory": ".", "revision": b.Revision(),
		})
		if err != nil {
			return nil, errors.New("invalid configured check")
		}
		result, err := b.Invoke(ctx, core.ToolExec, data)
		if err != nil {
			return nil, errors.New("offline check could not execute")
		}
		var output rt.ExecResult
		if err := json.Unmarshal(result, &output); err != nil {
			return nil, errors.New("offline check returned an invalid result")
		}
		results[check.Name] = output
		requested = append(requested, check.Name)
		facts = append(facts, handoff.Fact{Statement: fmt.Sprintf("Check %s exited with code %d.", check.Name, output.ExitCode)})
		failed = failed || output.ExitCode != 0 || output.Truncated
	}
	data, err := json.Marshal(results)
	if err != nil {
		return nil, errors.New("cannot serialize offline check evidence")
	}
	artifact, err := b.AddArtifact("checks/"+name, data)
	if err != nil {
		return nil, err
	}
	for i := range facts {
		facts[i].EvidenceRefs = []string{artifact.ID}
	}
	summary := "Configured offline checks passed."
	if failed {
		summary = "Configured offline checks failed or produced incomplete output."
	}
	data, _ = json.Marshal(handoff.Payload{
		SchemaVersion: handoff.SchemaVersion, Kind: handoff.KindCheckResult,
		Summary: summary, Facts: facts, RequestedChecks: requested,
	})
	message, err := b.Finish(binding, fmt.Sprintf("%s-checks-%d", e.result.Run, binding.Sequence), data,
		handoff.KindCheckResult, handoff.NewValidator())
	if err != nil {
		return nil, err
	}
	if _, err := e.accept(b, binding, message); err != nil {
		return nil, err
	}
	if failed {
		return message, errors.New("configured offline checks did not pass")
	}
	e.checked, err = WorkspaceDigest(e.options.Workspace)
	if err != nil {
		return nil, err
	}
	return message, nil
}

func (e *Engine) action(ctx context.Context, name string, stage config.Stage, attempt int) (*a2a.Message, error) {
	digest, err := WorkspaceDigest(e.options.Workspace)
	if err != nil || e.checked == "" || digest != e.checked {
		return nil, errors.New("publication requires successful offline checks on the current workspace")
	}
	binding := e.binding(name, "mint", stage.Next, attempt)
	b, err := e.newBroker(core.ToolPolicy{
		Network: core.NetworkDisabled, Workspace: core.WorkspaceReadOnly, Tools: []string{core.ToolFinish},
	}, e.project.Sandbox, binding)
	if err != nil {
		return nil, err
	}
	defer func() { _ = b.Close() }()
	request := e.actionRequest(stage)
	request.Binding = binding
	request.CheckedDigest = e.checked
	output, err := e.options.Actions.Run(ctx, request)
	if err != nil {
		return nil, err
	}
	artifact, err := b.AddArtifact(stage.Action, output.Data)
	if err != nil {
		return nil, err
	}
	data, _ := json.Marshal(handoff.Payload{
		SchemaVersion: handoff.SchemaVersion, Kind: handoff.KindImplementation, Summary: output.Summary,
		ArtifactRefs: []string{artifact.ID},
	})
	message, err := b.Finish(binding, fmt.Sprintf("%s-action-%d", e.result.Run, binding.Sequence), data,
		handoff.KindImplementation, handoff.NewValidator())
	if err != nil {
		return nil, err
	}
	_, err = e.accept(b, binding, message)
	return message, err
}
