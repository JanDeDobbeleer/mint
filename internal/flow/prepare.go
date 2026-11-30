package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
)

// prepare runs the project's operator-authored prepare commands (for example `go mod download`) online on the
// host, before the offline stages. It is deterministic and agent-free: the commands come from Mint's own
// configuration, never from a repository, an agent or an issue. Only this stage can request network access, and
// it goes through a broker that no agent ever receives. Any failing command fails the stage closed.
//
// Caches live under the workspace's .mint-cache, which snapshots and publication skip. Whatever else a command
// writes into the workspace (for example `go mod vendor`) is absorbed into the baseline afterwards, so it is never
// published as the agent's change.
func (e *Engine) prepare(ctx context.Context, name string, stage config.Stage, attempt int) (*a2a.Message, error) {
	if e.options.HostExecutor == nil {
		return nil, errors.New("a prepare stage needs the host executor, which is not configured")
	}
	binding := e.binding(name, "mint", stage.Next, attempt)
	policy, err := e.executionPolicy(e.project.Sandbox)
	if err != nil {
		return nil, err
	}
	cache := filepath.Join(e.options.Workspace, ".mint-cache")
	environment := map[string]string{
		"GOENV": "off", "GOTOOLCHAIN": "local", "CGO_ENABLED": "0",
		"GOCACHE": filepath.Join(cache, "build"), "GOPATH": filepath.Join(cache, "gopath"),
		"GOTMPDIR": filepath.Join(cache, "temp"), "TEMP": filepath.Join(cache, "temp"),
		"TMP": filepath.Join(cache, "temp"), "LOCALAPPDATA": filepath.Join(cache, "temp"),
	}
	b, err := e.assembleBroker(core.ToolPolicy{
		Network: core.NetworkDisabled, Workspace: core.WorkspaceReadWrite,
		Tools: []string{core.ToolExec, core.ToolFinish},
	}, binding, e.options.HostExecutor, policy, nil, environment, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = b.Close() }()

	results := make(map[string]rt.ExecResult)
	facts := []handoff.Fact{}
	requested := []string{}
	failed := false
	for _, command := range e.project.Prepare {
		data, err := json.Marshal(map[string]any{
			"command": command.Command[0], "args": command.Command[1:], "directory": ".", "revision": b.Revision(),
		})
		if err != nil {
			return nil, errors.New("invalid configured prepare command")
		}
		result, err := b.Invoke(ctx, core.ToolExec, data)
		if err != nil {
			return nil, errors.New("prepare command could not execute")
		}
		var output rt.ExecResult
		if err := json.Unmarshal(result, &output); err != nil {
			return nil, errors.New("prepare command returned an invalid result")
		}
		results[command.Name] = output
		requested = append(requested, command.Name)
		facts = append(facts, handoff.Fact{Statement: fmt.Sprintf("Prepare command %s exited with code %d.", command.Name, output.ExitCode)})
		failed = failed || output.ExitCode != 0 || output.Truncated
		if failed {
			break
		}
	}
	data, err := json.Marshal(results)
	if err != nil {
		return nil, errors.New("cannot serialize prepare evidence")
	}
	artifact, err := b.AddArtifact("prepare/"+name, data)
	if err != nil {
		return nil, err
	}
	for i := range facts {
		facts[i].EvidenceRefs = []string{artifact.ID}
	}
	summary := "Prepare commands succeeded."
	if failed {
		summary = "A prepare command failed or produced incomplete output."
	}
	data, _ = json.Marshal(handoff.Payload{
		SchemaVersion: handoff.SchemaVersion, Kind: handoff.KindCheckResult,
		Summary: summary, Facts: facts, RequestedChecks: requested,
	})
	message, err := b.Finish(binding, fmt.Sprintf("%s-prepare-%d", e.result.Run, binding.Sequence), data,
		handoff.KindCheckResult, handoff.NewValidator())
	if err != nil {
		return nil, err
	}
	if _, err := e.accept(b, binding, message); err != nil {
		return nil, err
	}
	if failed {
		return message, errors.New("prepare commands did not succeed")
	}
	// Anything a prepare command wrote into the workspace is now part of the starting point, not an agent change.
	baseline, err := Snapshot(e.options.Workspace)
	if err != nil {
		return nil, err
	}
	e.baseline = baseline
	return message, nil
}
