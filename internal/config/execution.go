package config

import (
	"fmt"
	posixpath "path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

func (a Agent) ToolPolicy() core.ToolPolicy {
	return core.ToolPolicy{
		Network:   a.Network,
		Workspace: core.WorkspaceMode(a.Workspace),
		Tools:     slices.Clone(a.Tools),
	}
}

// ExecutionPolicy compiles a named sandbox into the policy for offline command execution. It has no network by
// construction.
func (c *Config) ExecutionPolicy(sandbox string) (core.ExecutionPolicy, error) {
	s, ok := c.Sandboxes[sandbox]
	if !ok {
		return core.ExecutionPolicy{}, fmt.Errorf("unknown sandbox profile %q", sandbox)
	}
	limits := core.Limits{
		CPUs:         s.Limits.CPUs,
		MemoryBytes:  int64(s.Limits.MemoryMB) << 20,
		PIDs:         s.Limits.PIDs,
		WallClock:    s.Limits.WallClock,
		StallTimeout: s.Limits.StallTimeout,
	}
	if limits.StallTimeout == 0 {
		limits.StallTimeout = c.StallTimeout
	}
	result := core.ExecutionPolicy{
		Filesystem: core.FSPolicy{ReadOnly: s.Filesystem.ReadOnly, ReadWrite: s.Filesystem.ReadWrite, Denied: s.Filesystem.Denied},
		Limits:     limits,
		Network:    core.NetworkDisabled,
	}
	return result, result.Validate()
}

func (c *Config) validateExecution(p *problems) {
	if !slices.Contains([]string{"processcontainer", "wslc", "bubblewrap", "seatbelt"}, c.Execution.Backend) {
		p.add("execution.backend", "must select a supported MXC backend")
	}
	for field, value := range map[string]string{
		"helper": c.Execution.Helper, "image": c.Execution.Image, "image_tar": c.Execution.ImageTar,
		"storage_path": c.Execution.StoragePath, "state_directory": c.StateDirectory,
	} {
		if strings.ContainsAny(value, "\x00\r\n") {
			p.add("execution."+field, "cannot contain control characters")
		}
	}
	if c.Execution.Backend == "wslc" && c.Execution.Image == "" && c.Execution.ImageTar == "" {
		p.add("execution.image", "WSLC requires a pre-staged image or approved local archive")
	}
	for name, path := range c.Execution.Commands {
		guestPath := c.Execution.Backend == "wslc" && posixpath.IsAbs(path) && posixpath.Clean(path) == path && !strings.ContainsAny(path, "\\:")
		approved := filepath.IsAbs(path) || strings.HasPrefix(path, "${workspace}")
		if c.Execution.Backend == "wslc" && strings.HasPrefix(path, "/") {
			approved = guestPath
		}
		if name == "" || strings.ContainsAny(name, "\\/: \x00\r\n") ||
			!approved || strings.ContainsAny(path, "\x00\r\n") {
			p.add("execution.commands", "commands need simple names and absolute approved executable paths")
		}
	}
	for name, value := range c.Execution.Environment {
		if name == "" || strings.ContainsAny(name, "=\x00\r\n") || strings.ContainsAny(value, "\x00\r\n") {
			p.add("execution.environment", "environment entries cannot contain control characters")
		}
	}
	if c.Execution.Host != nil && !c.Execution.Host.AcceptHostIsolation {
		p.add("execution.host.accept_host_isolation",
			"must be true: host checks share the host kernel and do not attest denial of device paths")
	}
}

func (c *Config) AgentPolicy(name string) (core.ToolPolicy, error) {
	profile, ok := c.Agents[name]
	if !ok {
		return core.ToolPolicy{}, fmt.Errorf("unknown agent profile %q", name)
	}
	policy := profile.ToolPolicy()
	return policy, policy.Validate()
}
