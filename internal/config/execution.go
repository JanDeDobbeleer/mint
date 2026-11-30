package config

import (
	"errors"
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

func (c *Config) ExecutionPolicy(sandbox string) (core.ExecutionPolicy, error) {
	if c.Version != DaemonVersion {
		return core.ExecutionPolicy{}, errors.New("legacy policy cannot authorize daemon execution")
	}
	policy, err := c.Policy(sandbox)
	if err != nil {
		return core.ExecutionPolicy{}, err
	}
	if len(policy.Credentials) != 0 || len(policy.Network.Bundles) != 0 ||
		len(policy.Network.AllowedHosts) != 0 || len(policy.Network.BlockedHosts) != 0 {
		return core.ExecutionPolicy{}, errors.New("offline execution cannot have credentials or network rules")
	}
	result := core.ExecutionPolicy{
		Filesystem: policy.Filesystem,
		Limits:     policy.Limits,
		Network:    core.NetworkDisabled,
	}
	return result, result.Validate()
}

func (c *Config) validateExecution(p *problems) {
	if len(c.NetworkBundles) != 0 {
		p.add("network_bundles", "split-plane roles use binary tool networking, not hostname bundles")
	}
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
	for _, hook := range []*Hook{c.Hooks.BeforeStage, c.Hooks.AfterStage, c.Hooks.OnFail, c.Hooks.OnDone, c.Hooks.BeforeRemove} {
		if hook != nil {
			p.add("hooks", "split-plane execution does not enable host hooks")
			break
		}
	}
}

func (c *Config) AgentPolicy(name string) (core.ToolPolicy, error) {
	profile, ok := c.Agents[name]
	if !ok {
		return core.ToolPolicy{}, fmt.Errorf("unknown agent profile %q", name)
	}
	if c.Version != DaemonVersion {
		return core.ToolPolicy{}, errors.New("legacy agent cannot authorize a daemon controller")
	}
	policy := profile.ToolPolicy()
	return policy, policy.Validate()
}
