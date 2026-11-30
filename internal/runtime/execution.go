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
	// Online grants internet egress for this one command. Only Mint's own prepare stage sets it, never an agent
	// tool, and only the host processcontainer can honour it; every other executor refuses.
	Online bool
}

type ExecResult struct {
	Output    string `json:"output"`
	Error     string `json:"error,omitempty"`
	ExitCode  int    `json:"exitCode"`
	Truncated bool   `json:"truncated,omitempty"`
}
