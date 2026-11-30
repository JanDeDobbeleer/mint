package mint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/JanDeDobbeleer/mint/internal/agent/copilot"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
)

// controllerRunner runs one agent stage in an isolated Copilot controller that holds only certified Mint tools.
type controllerRunner struct {
	credentials map[string]core.Secret
	runtimePath string
}

func (r controllerRunner) Run(ctx context.Context, request flow.AgentRequest) (*a2a.Message, error) {
	if request.Profile.Adapter != "copilot" {
		return nil, errors.New("requested controller adapter is unavailable")
	}
	controller, err := copilot.NewController(copilot.ControllerOptions{
		Broker: request.Broker, Binding: request.Binding, ExpectedKind: request.ExpectedKind,
		Validator: handoff.NewValidator(), Model: request.Profile.Model,
		StateDirectory: request.StateDirectory, RuntimePath: r.runtimePath,
		SessionID:  fmt.Sprintf("mint-%s-%d", request.Binding.Run, request.Binding.Sequence),
		Credential: r.credentials[request.Profile.Credential],
	})
	if err != nil {
		return nil, err
	}
	return controller.Run(ctx, request.Prompt)
}

// readBoundedFile reads a regular file of at most limit bytes.
func readBoundedFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("input must be a bounded regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open input")
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("input exceeds its byte budget")
	}
	return data, nil
}
