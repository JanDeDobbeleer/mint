package core

import (
	"errors"
	"math"
	"slices"
)

type NetworkMode string

const (
	NetworkEnabled  NetworkMode = "enabled"
	NetworkDisabled NetworkMode = "disabled"
)

type WorkspaceMode string

const (
	WorkspaceReadOnly  WorkspaceMode = "readonly"
	WorkspaceReadWrite WorkspaceMode = "readwrite"
)

const (
	ToolRead   = "mint_read"
	ToolFetch  = "mint_fetch"
	ToolEdit   = "mint_edit"
	ToolExec   = "mint_exec"
	ToolFinish = "mint_finish"
)

// ToolPolicy bounds the tools exposed by an online controller, not its model connection.
type ToolPolicy struct {
	Network   NetworkMode
	Workspace WorkspaceMode
	Tools     []string
}

func (p ToolPolicy) Validate() error {
	if p.Network != NetworkEnabled && p.Network != NetworkDisabled {
		return errors.New("controller network must be enabled or disabled")
	}
	if p.Workspace != WorkspaceReadOnly && p.Workspace != WorkspaceReadWrite {
		return errors.New("controller workspace must be readonly or readwrite")
	}
	if p.Network == NetworkEnabled && p.Workspace != WorkspaceReadOnly {
		return errors.New("network-enabled controllers must have a readonly workspace")
	}
	seen := make(map[string]bool, len(p.Tools))
	for _, tool := range p.Tools {
		if seen[tool] {
			return errors.New("controller tools must be unique")
		}
		seen[tool] = true
		switch tool {
		case ToolRead, ToolFinish:
		case ToolFetch:
			if p.Network != NetworkEnabled {
				return errors.New("offline controllers cannot fetch")
			}
		case ToolEdit, ToolExec:
			if p.Network != NetworkDisabled || p.Workspace != WorkspaceReadWrite {
				return errors.New("execution and edits require an offline writable profile")
			}
		default:
			return errors.New("controller contains an unsupported tool")
		}
	}
	if !seen[ToolFinish] {
		return errors.New("controller requires structured completion")
	}
	return nil
}

func (p ToolPolicy) Allows(tool string) bool {
	return p.Validate() == nil && slices.Contains(p.Tools, tool)
}

// ExecutionPolicy contains no credentials or network escape hatch.
type ExecutionPolicy struct {
	Network    NetworkMode
	Filesystem FSPolicy
	Limits     Limits
}

func (p ExecutionPolicy) Validate() error {
	if p.Network != NetworkDisabled {
		return errors.New("command execution requires disabled networking")
	}
	if math.IsNaN(p.Limits.CPUs) || math.IsInf(p.Limits.CPUs, 0) ||
		p.Limits.CPUs < 0 || p.Limits.MemoryBytes < 0 || p.Limits.PIDs < 0 ||
		p.Limits.WallClock < 0 || p.Limits.StallTimeout < 0 {
		return errors.New("execution limits cannot be negative")
	}
	return nil
}
