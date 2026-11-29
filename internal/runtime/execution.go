package runtime

import (
	"context"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

// Executor contains requested commands; it never hosts the online controller.
type Executor interface {
	Name() string
	Preflight(context.Context, core.ExecutionPolicy) error
	Exec(context.Context, ExecRequest) (ExecResult, error)
}

type ExecRequest struct {
	Owner   string
	Command core.Command
	Input   []byte
	Policy  core.ExecutionPolicy
}

type ExecResult struct {
	Output    string `json:"output"`
	Error     string `json:"error,omitempty"`
	ExitCode  int    `json:"exitCode"`
	Truncated bool   `json:"truncated,omitempty"`
}
