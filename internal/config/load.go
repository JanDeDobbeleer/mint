package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// FileName is the operator configuration file inside the Mint configuration directory.
const FileName = "mint.yaml"

const maxFileSize = 1 << 20

// Options name the extension points the configuration may refer to. The config package does not import agents
// (design principle 5); the caller passes the registered names. A nil field uses the built-ins.
type Options struct {
	Adapters []string
}

func (o Options) adapters() []string {
	if o.Adapters == nil {
		return []string{"copilot"}
	}
	return o.Adapters
}

// DefaultPath is where mint.yaml lives inside the configuration directory.
func DefaultPath(dir string) string { return filepath.Join(dir, FileName) }

// LoadFile reads, decodes and validates the file at path.
func LoadFile(path string, opts Options) (*Config, error) {
	data, err := readLimited(path)
	if err != nil {
		return nil, err
	}
	return Parse(data, filepath.Base(path), opts)
}

func readLimited(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", filepath.Base(path), unwrapPath(err))
	}
	if !info.Mode().IsRegular() || info.Size() > maxFileSize {
		return nil, fmt.Errorf("%s must be a regular file of at most %d bytes", filepath.Base(path), maxFileSize)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", filepath.Base(path), unwrapPath(err))
	}
	return data, nil
}

func unwrapPath(err error) error {
	if pe, ok := errors.AsType[*os.PathError](err); ok {
		return pe.Err
	}
	return err
}

// echoed matches the back-quoted values that yaml.v3 copies into its type errors.
var echoed = regexp.MustCompile("`[^`]*`")

// Parse decodes data strictly and validates it. name labels error messages. Errors carry a path such as
// "projects.acme.sandbox" or a line number, and never contain a configuration value that looks like a secret.
func Parse(data []byte, name string, opts Options) (*Config, error) {
	if len(data) > maxFileSize {
		return nil, fmt.Errorf("%s: file is too large", name)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %s", name, sanitize(err))
	}
	if problems := scanSecrets(&doc); len(problems) > 0 {
		return nil, joinProblems(name, problems)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: the file is empty", name)
		}
		return nil, fmt.Errorf("%s: %s", name, sanitize(err))
	}
	if err := decoder.Decode(new(Config)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: only one YAML document is allowed", name)
	}
	cfg.applyDefaults()
	if problems := cfg.validate(opts); len(problems) > 0 {
		return nil, joinProblems(name, problems)
	}
	return &cfg, nil
}

func sanitize(err error) string {
	return echoed.ReplaceAllString(strings.ReplaceAll(err.Error(), "\n", "; "), "`…`")
}

func joinProblems(name string, problems []error) error {
	var b strings.Builder
	b.WriteString(name + ": invalid configuration")
	for _, p := range problems {
		b.WriteString("\n  " + p.Error())
	}
	return errors.New(b.String())
}

// UnmarshalYAML lets a stage say `on_fail: notify` as well as `on_fail: {retry: x, max: 2}`.
func (o *OnFail) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		if n.Value != "notify" {
			return fmt.Errorf("line %d: on_fail must be \"notify\" or a mapping with retry and max", n.Line)
		}
		*o = OnFail{Notify: true}
		return nil
	}
	type plain OnFail
	return n.Decode((*plain)(o))
}

func (c *Config) applyDefaults() {
	if c.StallTimeout == 0 {
		c.StallTimeout = 5 * time.Minute
	}
	if c.Limits.MaxConcurrentRuns == 0 {
		c.Limits.MaxConcurrentRuns = 1
	}
	// Built-in sandbox profiles. Operators may redefine them under sandboxes.
	sandboxes := map[string]Sandbox{"default": {}, "readonly": {}}
	maps.Copy(sandboxes, c.Sandboxes)
	c.Sandboxes = sandboxes
	for name, p := range c.Projects {
		if p.Sandbox == "" {
			p.Sandbox = "default"
		}
		c.Projects[name] = p
	}
	for name, a := range c.Agents {
		if a.Sandbox == "" {
			a.Sandbox = "default"
		}
		c.Agents[name] = a
	}
}

// problems collects validation errors with config paths, in a stable order.
type problems []error

func (p *problems) add(path, format string, args ...any) {
	*p = append(*p, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, args...)))
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

func (c *Config) validate(opts Options) []error {
	var p problems
	if c.Version != SchemaVersion {
		p.add("version", "must be %d (got %d)", SchemaVersion, c.Version)
	}
	c.validateExecution(&p)
	c.validateGitHubApp(&p)
	c.validateSandboxes(&p)
	c.validateAgents(&p, opts)
	c.validateProjects(&p)
	c.validateFlows(&p)
	c.validateOperations(&p)
	return p
}

func nameOK(p *problems, path, name string) bool {
	if !namePattern.MatchString(name) {
		p.add(path, "%q is not a valid name (lower-case letters, digits, - and _, starting with a letter)", name)
		return false
	}
	return true
}

func (c *Config) validateSandboxes(p *problems) {
	for _, name := range sortedKeys(c.Sandboxes) {
		s := c.Sandboxes[name]
		path := "sandboxes." + name
		nameOK(p, path, name)
		for field, paths := range map[string][]string{"readonly": s.Filesystem.ReadOnly, "readwrite": s.Filesystem.ReadWrite, "denied": s.Filesystem.Denied} {
			for _, fp := range paths {
				if fp == "" || strings.Contains(fp, "\x00") {
					p.add(path+".filesystem."+field, "paths cannot be empty")
				}
			}
		}
		l := s.Limits
		if math.IsNaN(l.CPUs) || math.IsInf(l.CPUs, 0) || l.MemoryMB > math.MaxInt64>>20 ||
			l.CPUs < 0 || l.MemoryMB < 0 || l.PIDs < 0 || l.WallClock < 0 || l.StallTimeout < 0 {
			p.add(path+".limits", "limits cannot be negative")
		}
	}
}

func (c *Config) validateAgents(p *problems, opts Options) {
	for _, name := range sortedKeys(c.Agents) {
		a := c.Agents[name]
		path := "agents." + name
		nameOK(p, path, name)
		if !slices.Contains(opts.adapters(), a.Adapter) {
			p.add(path+".adapter", "unknown adapter %q (available: %s)", a.Adapter, strings.Join(opts.adapters(), ", "))
		}
		if a.Model == "" {
			p.add(path+".model", "a model is required: Mint never relies on a default model")
		}
		if a.Prompt == "" {
			p.add(path+".prompt", "a prompt name is required")
		}
		if _, ok := c.Sandboxes[a.Sandbox]; !ok {
			p.add(path+".sandbox", "unknown sandbox profile %q", a.Sandbox)
		}
		if a.Credential == "github-app-private-key" {
			p.add(path+".credential", "App private keys cannot be controller credentials")
		}
		if err := a.ToolPolicy().Validate(); err != nil {
			p.add(path, "%s", err)
		}
		if a.Credential != "" && !credentialKnown(a.Credential) {
			p.add(path+".credential", "unknown credential name %q", a.Credential)
		}
		if slices.Contains(a.Tools, "") {
			p.add(path, "tools cannot contain empty entries")
		}
		if a.Fallback != "" {
			if _, ok := c.Agents[a.Fallback]; !ok {
				p.add(path+".fallback", "unknown agent profile %q", a.Fallback)
			}
			c.checkFallbackCycle(p, name)
			fallback := c.Agents[a.Fallback]
			for _, tool := range fallback.Tools {
				if !a.ToolPolicy().Allows(tool) {
					p.add(path+".fallback", "fallback cannot add a capability")
					break
				}
			}
			if fallback.Network != a.Network || fallback.Workspace != a.Workspace {
				p.add(path+".fallback", "fallback must retain the network and workspace role")
			}
			if fallback.Sandbox != a.Sandbox {
				p.add(path+".fallback", "fallback must retain the offline execution sandbox")
			}
		}
	}
}

func (c *Config) checkFallbackCycle(p *problems, start string) {
	seen := map[string]bool{start: true}
	for next := c.Agents[start].Fallback; next != ""; next = c.Agents[next].Fallback {
		if seen[next] {
			p.add("agents."+start+".fallback", "fallback profiles form a cycle")
			return
		}
		seen[next] = true
	}
}

var (
	repoPattern   = regexp.MustCompile(`^github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	senderSchemes = []string{"github:", "github-id:", "email:", "whatsapp:"}
)

func (c *Config) validateProjects(p *problems) {
	repos := map[string]string{}
	ids := map[int64]string{}
	for _, name := range sortedKeys(c.Projects) {
		pr := c.Projects[name]
		path := "projects." + name
		nameOK(p, path, name)
		if pr.RepositoryID < 0 || (c.GitHubApp != nil && pr.RepositoryID == 0) {
			p.add(path+".repository_id", "App projects require a positive numeric repository ID")
		}
		if pr.RepositoryID > 0 {
			if other, exists := ids[pr.RepositoryID]; exists {
				p.add(path+".repository_id", "already used by project %q", other)
			}
			ids[pr.RepositoryID] = name
		}
		if !repoPattern.MatchString(pr.Repo) {
			p.add(path+".repo", "must look like github.com/owner/name")
		} else if other, dup := repos[strings.ToLower(pr.Repo)]; dup {
			p.add(path+".repo", "already used by project %q", other)
		} else {
			repos[strings.ToLower(pr.Repo)] = name
		}
		if _, ok := c.Sandboxes[pr.Sandbox]; !ok {
			p.add(path+".sandbox", "unknown sandbox profile %q", pr.Sandbox)
		}
		for i, s := range pr.Senders {
			sp := fmt.Sprintf("%s.senders[%d]", path, i)
			if !slices.ContainsFunc(senderSchemes, func(prefix string) bool { return len(s.Match) > len(prefix) && strings.HasPrefix(s.Match, prefix) }) {
				p.add(sp+".match", "must start with github:, github-id:, email: or whatsapp: followed by an identity")
			}
			if value, numeric := strings.CutPrefix(s.Match, "github-id:"); numeric {
				if id, err := strconv.ParseInt(value, 10, 64); err != nil || id <= 0 {
					p.add(sp+".match", "GitHub numeric identity must be positive")
				}
			}
			if s.Trust != "maintainer" && s.Trust != "customer" {
				p.add(sp+".trust", "must be maintainer or customer")
			}
		}
		for i, ch := range pr.Checks {
			cp := fmt.Sprintf("%s.checks[%d]", path, i)
			if ch.Name == "" || len(ch.Command) == 0 || slices.Contains(ch.Command, "") {
				p.add(cp, "a check needs a name and a command without empty arguments")
			}
			switch ch.RunsOn {
			case "", "linux":
			case "windows":
				if c.Execution.Host == nil {
					p.add(cp+".runs_on", "windows checks need execution.host with accept_host_isolation: true")
				}
				if slices.ContainsFunc(pr.Senders, func(s Sender) bool { return s.Trust != "maintainer" }) {
					p.add(cp+".runs_on", "windows checks run on the host, so the project may list maintainer senders only")
				}
			default:
				p.add(cp+".runs_on", "must be linux or windows")
			}
		}
		if len(pr.Prepare) > maxPrepareCommands {
			p.add(path+".prepare", "at most %d prepare commands are allowed", maxPrepareCommands)
		}
		if len(pr.Prepare) > 0 {
			if c.Execution.Host == nil {
				p.add(path+".prepare", "prepare commands run online on the host and need execution.host with accept_host_isolation: true")
			}
			if slices.ContainsFunc(pr.Senders, func(s Sender) bool { return s.Trust != "maintainer" }) {
				p.add(path+".prepare", "prepare commands run online on the host, so the project may list maintainer senders only")
			}
		}
		for i, pc := range pr.Prepare {
			pp := fmt.Sprintf("%s.prepare[%d]", path, i)
			if pc.Name == "" || len(pc.Command) == 0 || slices.Contains(pc.Command, "") {
				p.add(pp, "a prepare command needs a name and a command without empty arguments")
			}
			if pc.RunsOn != "" {
				p.add(pp+".runs_on", "prepare commands always run on the host; remove runs_on")
			}
		}
		if pr.Output != nil {
			validateOutput(p, path+".output", *pr.Output)
		}
	}
}

// maxPrepareCommands bounds the online commands one project may run before its offline stages.
const maxPrepareCommands = 16

var outputTypes = []string{"comment", "open-pr", "reply-draft", "label"}

func validateOutput(p *problems, path string, o OutputPolicy) {
	for _, t := range sortedKeys(o.Max) {
		if !slices.Contains(outputTypes, t) {
			p.add(path+".max."+t, "unknown output type (available: %s)", strings.Join(outputTypes, ", "))
		}
		if o.Max[t] < 0 {
			p.add(path+".max."+t, "cannot be negative")
		}
	}
	for _, t := range o.Targets {
		if t != "run-thread" && t != "run-branch" && t != "base" {
			p.add(path+".targets", "unknown target %q (run-thread, run-branch, base)", t)
		}
	}
	for _, g := range slices.Concat(o.LabelAllow, o.LabelBlock) {
		if _, err := filepath.Match(g, "x"); err != nil {
			p.add(path, "%q is not a valid label glob", g)
		}
	}
	for _, pp := range o.ProtectedPaths {
		if pp == "" || filepath.IsAbs(pp) || strings.HasPrefix(pp, "/") || strings.HasPrefix(pp, "\\") || filepath.VolumeName(pp) != "" || strings.Contains(pp, "..") {
			p.add(path+".protected_paths", "%q must be a relative path inside the repository", pp)
		}
	}
	if o.MaxPatchBytes < 0 {
		p.add(path+".max_patch_bytes", "cannot be negative")
	}
}

func (c *Config) validateFlows(p *problems) {
	for _, name := range sortedKeys(c.Flows) {
		f := c.Flows[name]
		path := "flows." + name
		nameOK(p, path, name)
		if f.On.Source == "" {
			p.add(path+".on", "a flow needs a source")
		}
		if f.On.Source == "github" && f.On.Label == "" {
			p.add(path+".on.label", "a GitHub flow needs a trigger label: Mint consumes it when it claims a run, and re-applying it starts a new run")
		}
		if len(f.Stages) == 0 {
			p.add(path+".stages", "a flow needs at least one stage")
			continue
		}
		referenced := map[string]bool{}
		for _, sn := range sortedKeys(f.Stages) {
			s := f.Stages[sn]
			sp := path + ".stages." + sn
			nameOK(p, sp, sn)
			kinds := 0
			for _, v := range []string{s.Agent, s.Action, s.Wait} {
				if v != "" {
					kinds++
				}
			}
			if kinds != 1 {
				p.add(sp, "exactly one of agent, action or wait is required")
			}
			if s.Agent != "" {
				if _, ok := c.Agents[s.Agent]; !ok {
					p.add(sp+".agent", "unknown agent profile %q", s.Agent)
				}
			}
			if s.Next != "" {
				if _, ok := f.Stages[s.Next]; !ok {
					p.add(sp+".next", "unknown stage %q", s.Next)
				}
				referenced[s.Next] = true
			}
			if s.OnFail != nil && !s.OnFail.Notify {
				if _, ok := f.Stages[s.OnFail.Retry]; !ok {
					p.add(sp+".on_fail.retry", "unknown stage %q", s.OnFail.Retry)
				}
				if s.OnFail.Max < 1 || s.OnFail.Max > 10 {
					p.add(sp+".on_fail.max", "a bounded retry needs max between 1 and 10")
				}
			}
			if s.Timeout < 0 {
				p.add(sp+".timeout", "cannot be negative")
			}
		}
		var entries []string
		for _, sn := range sortedKeys(f.Stages) {
			if !referenced[sn] {
				entries = append(entries, sn)
			}
		}
		if len(entries) != 1 {
			p.add(path+".stages", "a flow needs exactly one entry stage that no other stage names as next (found %d); loops go through on_fail with a max", len(entries))
		}
		for _, sn := range sortedKeys(f.Stages) {
			if hasNextCycle(f, sn) {
				p.add(path+".stages."+sn+".next", "next edges form a cycle; use on_fail with a max for loops")
				break
			}
		}
	}
}

func hasNextCycle(f Flow, start string) bool {
	seen := map[string]bool{}
	for cur := start; cur != ""; cur = f.Stages[cur].Next {
		if seen[cur] {
			return true
		}
		seen[cur] = true
	}
	return false
}

func (c *Config) validateOperations(p *problems) {
	if c.StallTimeout < 0 {
		p.add("stall_timeout", "cannot be negative")
	}
	l := c.Limits
	if l.MaxConcurrentRuns < 0 || l.PerRepo < 0 {
		p.add("limits", "limits cannot be negative")
	}
	for _, k := range sortedKeys(l.PerProject) {
		if _, ok := c.Projects[k]; !ok {
			p.add("limits.per_project."+k, "unknown project")
		}
		if l.PerProject[k] < 1 {
			p.add("limits.per_project."+k, "must be at least 1")
		}
	}
	validateOutput(p, "output", c.Output)
	sort.SliceStable(*p, func(i, j int) bool { return (*p)[i].Error() < (*p)[j].Error() })
}
