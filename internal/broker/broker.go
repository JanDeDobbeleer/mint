// Package broker owns role-bound, inert workspace/network tools and offline command dispatch.
package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/secretfilter"
	"github.com/JanDeDobbeleer/mint/internal/strictjson"
)

const maxToolBytes = 1 << 20

var ErrDenied = errors.New("tool operation denied by Mint policy")

type Options struct {
	Executor         rt.Executor
	Commands         map[string]string
	Environment      map[string]string
	Workspace        string
	Owner            string
	Revision         string
	Policy           core.ToolPolicy
	FetchCredentials []FetchCredential
	ProtectedPaths   []string
	Secrets          []core.Secret
	Execution        core.ExecutionPolicy
	FetchBudget      int
	// Online lets this broker's exec tool run commands with internet egress. Only Mint's prepare stage sets it;
	// brokers handed to agents never do, and the execution policy itself still requires disabled networking.
	Online bool
}

type Broker struct {
	root       *os.Root
	fetch      *fetcher
	artifacts  map[string]handoff.Artifact
	options    Options
	mu         sync.Mutex
	revision   uint64
	fetchCount int
	finished   bool
	closed     bool
}

func New(options Options) (*Broker, error) {
	if err := options.Policy.Validate(); err != nil {
		return nil, err
	}
	if err := options.Execution.Validate(); err != nil {
		return nil, err
	}
	if options.Owner == "" || options.Revision == "" {
		return nil, errors.New("broker requires a bound owner and workspace revision")
	}
	workspace, err := filepath.Abs(options.Workspace)
	if err != nil {
		return nil, errors.New("invalid workspace")
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		return nil, errors.New("cannot resolve broker workspace")
	}
	for _, denied := range options.Execution.Filesystem.Denied {
		resolved, err := filepath.Abs(denied)
		if err != nil {
			return nil, errors.New("invalid protected root")
		}
		if canonical, err := filepath.EvalSymlinks(resolved); err == nil {
			resolved = canonical
		}
		if overlaps(workspace, resolved) {
			return nil, errors.New("workspace overlaps a protected root")
		}
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, errors.New("cannot open broker workspace")
	}
	options.Workspace = workspace
	options.Policy.Tools = slices.Clone(options.Policy.Tools)
	options.Commands = maps.Clone(options.Commands)
	options.Environment = maps.Clone(options.Environment)
	options.FetchCredentials = slices.Clone(options.FetchCredentials)
	if len(options.FetchCredentials) != 0 && !options.Policy.Allows(core.ToolFetch) {
		_ = root.Close()
		return nil, errors.New("fetch credentials are restricted to online read/fetch profiles")
	}
	for _, credential := range options.FetchCredentials {
		if (credential.Secret.IsZero() && credential.Read == nil) || credential.Host == "" || credential.PathPrefix == "" {
			_ = root.Close()
			return nil, errors.New("fetch credentials require an explicit host and path scope")
		}
	}
	options.Secrets = slices.Clone(options.Secrets)
	for _, credential := range options.FetchCredentials {
		options.Secrets = append(options.Secrets, credential.Secret)
	}
	options.Execution.Filesystem.ReadOnly = slices.Clone(options.Execution.Filesystem.ReadOnly)
	options.Execution.Filesystem.ReadWrite = slices.Clone(options.Execution.Filesystem.ReadWrite)
	options.Execution.Filesystem.Denied = slices.Clone(options.Execution.Filesystem.Denied)
	options.ProtectedPaths = slices.Clone(options.ProtectedPaths)
	secrets := make([]core.Secret, len(options.Secrets))
	for i, secret := range options.Secrets {
		secrets[i] = core.NewSecretString(secret.Reveal())
	}
	options.Secrets = secrets
	for _, value := range options.Environment {
		if secretfilter.Redact(value, options.Secrets) != value {
			_ = root.Close()
			for _, value := range options.Secrets {
				value.Destroy()
			}
			return nil, errors.New("command environment contains a protected credential")
		}
	}
	if options.FetchBudget == 0 {
		options.FetchBudget = 32
	}
	if options.FetchBudget < 0 {
		_ = root.Close()
		for _, secret := range options.Secrets {
			secret.Destroy()
		}
		return nil, errors.New("fetch budget cannot be negative")
	}
	for i, credential := range options.FetchCredentials {
		options.FetchCredentials[i].Secret = core.NewSecretString(credential.Secret.Reveal())
	}
	return &Broker{root: root, options: options, fetch: newFetcher(options.FetchCredentials...), artifacts: make(map[string]handoff.Artifact)}, nil
}

func (b *Broker) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	for _, secret := range b.options.Secrets {
		secret.Destroy()
	}
	for _, credential := range b.options.FetchCredentials {
		credential.Secret.Destroy()
	}
	b.fetch.client.CloseIdleConnections()
	return b.root.Close()
}

func (b *Broker) Artifacts() map[string]handoff.Artifact {
	b.mu.Lock()
	defer b.mu.Unlock()
	result := make(map[string]handoff.Artifact)
	for id, artifact := range b.artifacts {
		if artifact.Revision == b.currentRevision() {
			artifact.Data = slices.Clone(artifact.Data)
			result[id] = artifact
		}
	}
	return result
}

func (b *Broker) Completed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.finished
}

func (b *Broker) AddArtifact(name string, data []byte) (handoff.Artifact, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished || b.closed || len(data) > handoff.MaxArtifact || !utf8.Valid(data) || secretfilter.Redact(string(data), b.options.Secrets) != string(data) {
		return handoff.Artifact{}, ErrDenied
	}
	return b.record("mint", name, data), nil
}

func (b *Broker) Finish(binding handoff.Binding, id string, data []byte, expected handoff.Kind, validator *handoff.Validator) (*a2a.Message, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished || b.closed || validator == nil || b.secretInJSON(data) {
		return nil, ErrDenied
	}
	payload, err := handoff.ParsePayload(data)
	if err != nil {
		return nil, err
	}
	if payload.Kind != expected && payload.Kind != handoff.KindContextRequest {
		return nil, errors.New("handoff kind does not match the assigned stage")
	}
	binding.Revision = b.currentRevision()
	message, err := handoff.Build(binding, id, payload)
	if err != nil {
		return nil, err
	}
	if _, err := validator.Accept(message, binding, b.artifacts); err != nil {
		return nil, err
	}
	b.finished = true
	return message, nil
}

func (b *Broker) record(prefix, identity string, data []byte) handoff.Artifact {
	sum := sha256.Sum256(data)
	id := sha256.Sum256([]byte(identity + "\x00" + hex.EncodeToString(sum[:]) + "\x00" + b.currentRevision()))
	artifact := handoff.Artifact{
		ID: prefix + "-" + hex.EncodeToString(id[:]), Revision: b.currentRevision(),
		Digest: hex.EncodeToString(sum[:]), Data: slices.Clone(data),
	}
	b.artifacts[artifact.ID] = artifact
	return artifact
}

func (b *Broker) Revision() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.currentRevision()
}

func (b *Broker) currentRevision() string {
	return fmt.Sprintf("%s:%d", b.options.Revision, b.revision)
}

func (b *Broker) Policy() core.ToolPolicy {
	policy := b.options.Policy
	policy.Tools = slices.Clone(policy.Tools)
	return policy
}

func (b *Broker) Workspace() string { return b.options.Workspace }

func (b *Broker) ProtectedRoots() []string {
	return slices.Clone(b.options.Execution.Filesystem.Denied)
}

func (b *Broker) WritableRoots() []string {
	return slices.Clone(b.options.Execution.Filesystem.ReadWrite)
}

func (b *Broker) Sanitize(value string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.redacted(value)
}

func (b *Broker) redacted(value string) string {
	return secretfilter.Redact(value, b.options.Secrets)
}

func (b *Broker) containsSecret(value string) bool {
	return b.redacted(value) != value
}

func overlaps(first, second string) bool {
	within := func(root, child string) bool {
		relative, err := filepath.Rel(root, child)
		return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
	}
	return within(first, second) || within(second, first)
}

func (b *Broker) secretInJSON(data []byte) bool {
	var value any
	if err := strictjson.Decode(data, maxToolBytes, &value); err != nil {
		return false
	}
	var contains func(any) bool
	contains = func(value any) bool {
		switch item := value.(type) {
		case string:
			return b.containsSecret(item)
		case []any:
			if slices.ContainsFunc(item, contains) {
				return true
			}
		case map[string]any:
			for _, child := range item {
				if contains(child) {
					return true
				}
			}
		}
		return false
	}
	return contains(value)
}

func (b *Broker) cleanJSON(value any) any {
	switch item := value.(type) {
	case string:
		return b.redacted(item)
	case []any:
		for i, child := range item {
			item[i] = b.cleanJSON(child)
		}
	case map[string]any:
		clean := make(map[string]any, len(item))
		for key, child := range item {
			clean[b.redacted(key)] = b.cleanJSON(child)
		}
		return clean
	}
	return value
}

// Invoke never interprets strings as host commands or grants capabilities from input fields.
func (b *Broker) Invoke(ctx context.Context, tool string, data []byte) (json.RawMessage, error) {
	b.mu.Lock()
	denied := b.finished || b.closed || !b.options.Policy.Allows(tool) || tool == core.ToolFinish || b.secretInJSON(data)
	b.mu.Unlock()
	if denied {
		return nil, ErrDenied
	}
	var result any
	var err error
	switch tool {
	case core.ToolRead:
		var input readInput
		if err = strictjson.Decode(data, maxToolBytes, &input); err == nil {
			result, err = b.read(input)
		}
	case core.ToolEdit:
		var input editInput
		if err = strictjson.Decode(data, maxToolBytes, &input); err == nil {
			result, err = b.edit(input)
		}
	case core.ToolExec:
		var input execInput
		if err = strictjson.Decode(data, maxToolBytes, &input); err == nil {
			result, err = b.exec(ctx, input)
		}
	case core.ToolFetch:
		var input fetchInput
		if err = strictjson.Decode(data, maxToolBytes, &input); err == nil {
			result, err = b.get(ctx, input)
		}
	}
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, errors.New("cannot encode tool result")
	}
	var value any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, errors.New("cannot inspect tool result")
	}
	encoded, err = json.Marshal(b.cleanJSON(value))
	if err != nil || len(encoded) > maxToolBytes+4096 {
		return nil, errors.New("tool result exceeds the bounded JSON budget")
	}
	return encoded, nil
}

type readInput struct {
	Path string `json:"path"`
}

type readResult struct {
	Path       string   `json:"path"`
	Content    string   `json:"content,omitempty"`
	Digest     string   `json:"digest,omitempty"`
	Revision   string   `json:"revision"`
	ArtifactID string   `json:"artifactId"`
	Entries    []string `json:"entries,omitempty"`
	Truncated  bool     `json:"truncated,omitempty"`
}

func relativePath(value string) (string, error) {
	if value == "" {
		return ".", nil
	}
	if strings.ContainsAny(value, "\\:\x00") || strings.HasPrefix(value, "/") {
		return "", ErrDenied
	}
	for component := range strings.SplitSeq(value, "/") {
		if component == "." {
			continue
		}
		if component == ".." || strings.EqualFold(component, ".git") ||
			strings.HasSuffix(component, ".") || strings.HasSuffix(component, " ") {
			return "", ErrDenied
		}
	}
	clean := path.Clean(value)
	if !fs.ValidPath(clean) {
		return "", ErrDenied
	}
	return filepath.FromSlash(clean), nil
}

func (b *Broker) noLinks(relative string) error {
	prefix := ""
	for component := range strings.SplitSeq(relative, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, component)
		info, err := b.root.Lstat(prefix)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return ErrDenied
		}
	}
	return nil
}

func (b *Broker) read(input readInput) (readResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished || b.closed {
		return readResult{}, ErrDenied
	}
	relative, err := relativePath(input.Path)
	if err != nil {
		return readResult{}, err
	}
	if err := b.noLinks(relative); err != nil {
		return readResult{}, err
	}
	file, err := b.root.Open(relative)
	if err != nil {
		return readResult{}, errors.New("cannot read the requested workspace path")
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return readResult{}, errors.New("cannot inspect the workspace path")
	}
	result := readResult{Path: filepath.ToSlash(relative), Revision: b.currentRevision()}
	if info.IsDir() {
		entries, err := file.ReadDir(1025)
		if err != nil && !errors.Is(err, io.EOF) {
			return readResult{}, errors.New("cannot list workspace directory")
		}
		for _, entry := range entries {
			if !strings.EqualFold(entry.Name(), ".git") {
				result.Entries = append(result.Entries, b.redacted(entry.Name()))
			}
			result.Truncated = len(entries) == 1025
		}
		slices.Sort(result.Entries)
		if len(result.Entries) > 1024 {
			result.Entries = result.Entries[:1024]
			result.Truncated = true
		}
		data, _ := json.Marshal(result.Entries)
		artifact := b.record("directory", result.Path, data)
		result.ArtifactID, result.Digest = artifact.ID, artifact.Digest
		return result, nil
	}
	if !info.Mode().IsRegular() || info.Size() > maxToolBytes {
		return readResult{}, errors.New("workspace read requires a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxToolBytes+1))
	if err != nil || len(data) > maxToolBytes || !utf8.Valid(data) {
		return readResult{}, errors.New("workspace read requires bounded UTF-8 text")
	}
	sum := sha256.Sum256(data)
	result.Content, result.Digest = b.redacted(string(data)), hex.EncodeToString(sum[:])
	result.ArtifactID = b.record("file", result.Path, []byte(result.Content)).ID
	return result, nil
}

type editInput struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	Digest   string `json:"digest"`
	Revision string `json:"revision"`
}

func (b *Broker) edit(input editInput) (readResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished || b.closed {
		return readResult{}, ErrDenied
	}
	relative, err := relativePath(input.Path)
	if err != nil || relative == "." || input.Revision != b.currentRevision() {
		return readResult{}, errors.New("edit path or workspace revision is invalid")
	}
	if err := b.noLinks(relative); err != nil {
		return readResult{}, err
	}
	slashPath := filepath.ToSlash(relative)
	for _, protected := range b.options.ProtectedPaths {
		name, protected := strings.ToLower(slashPath), strings.ToLower(protected)
		if name == protected || strings.HasPrefix(name, strings.TrimSuffix(protected, "/")+"/") {
			return readResult{}, ErrDenied
		}
	}
	file, err := b.root.OpenFile(relative, os.O_RDWR, 0o600)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return readResult{}, errors.New("cannot inspect the edit target")
	}
	if exists {
		info, statErr := file.Stat()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > maxToolBytes {
			_ = file.Close()
			return readResult{}, errors.New("edit target must be a bounded regular file")
		}
		data, readErr := io.ReadAll(io.LimitReader(file, maxToolBytes+1))
		sum := sha256.Sum256(data)
		if readErr != nil || len(data) > maxToolBytes || input.Digest != hex.EncodeToString(sum[:]) {
			_ = file.Close()
			return readResult{}, errors.New("edit target changed or its digest is missing")
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			_ = file.Close()
			return readResult{}, errors.New("cannot position the edit target")
		}
	} else if input.Digest != "" {
		return readResult{}, errors.New("new files must not have an old digest")
	}
	if !exists {
		file, err = b.root.OpenFile(relative, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return readResult{}, errors.New("cannot open the edit target")
		}
	}
	defer func() { _ = file.Close() }()
	if err := b.noLinks(relative); err != nil {
		return readResult{}, err
	}
	// Invalidate older evidence even if a write fails after changing the file.
	b.revision++
	if err := file.Truncate(0); err != nil {
		return readResult{}, errors.New("cannot replace the edit target")
	}
	if _, err := io.WriteString(file, input.Content); err != nil {
		return readResult{}, errors.New("cannot write the edit target")
	}
	if err := file.Sync(); err != nil {
		return readResult{}, errors.New("cannot persist the edit")
	}
	sum := sha256.Sum256([]byte(input.Content))
	artifact := b.record("file", slashPath, []byte(input.Content))
	return readResult{
		Path: slashPath, Digest: hex.EncodeToString(sum[:]), Revision: b.currentRevision(), ArtifactID: artifact.ID,
	}, nil
}

type execInput struct {
	Command   string   `json:"command"`
	Directory string   `json:"directory"`
	Input     string   `json:"input"`
	Revision  string   `json:"revision"`
	Args      []string `json:"args"`
}

type execResult struct {
	Revision   string `json:"revision"`
	ArtifactID string `json:"artifactId"`
	rt.ExecResult
}

func (b *Broker) exec(ctx context.Context, input execInput) (execResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished || b.closed {
		return execResult{}, ErrDenied
	}
	if b.options.Executor == nil || input.Command == "" ||
		strings.ContainsRune(input.Command, 0) || input.Revision != b.currentRevision() {
		return execResult{}, errors.New("offline execution is unavailable or its revision is stale")
	}
	for _, argument := range input.Args {
		if strings.ContainsRune(argument, 0) {
			return execResult{}, errors.New("command arguments cannot contain NUL")
		}
	}
	relative, err := relativePath(input.Directory)
	if err != nil {
		return execResult{}, err
	}
	if err := b.noLinks(relative); err != nil {
		return execResult{}, err
	}
	info, err := b.root.Stat(relative)
	if err != nil || !info.IsDir() {
		return execResult{}, errors.New("command working directory is unavailable")
	}
	if err := b.options.Executor.Preflight(ctx, b.options.Execution); err != nil {
		return execResult{}, errors.New("offline runtime preflight failed")
	}
	result, err := b.options.Executor.Exec(ctx, rt.ExecRequest{
		Command: core.Command{
			Path: b.command(input.Command),
			Args: slices.Clone(input.Args),
			Dir:  filepath.Join(b.options.Workspace, relative),
			Env:  maps.Clone(b.options.Environment),
		},
		Policy: b.options.Execution,
		Input:  []byte(input.Input),
		Owner:  b.options.Owner,
		Online: b.options.Online,
	})
	// A failed command can still change files.
	b.revision++
	if err != nil {
		return execResult{}, errors.New("offline command execution failed")
	}
	result.Output, result.Error = b.redacted(result.Output), b.redacted(result.Error)
	data, _ := json.Marshal(result)
	artifact := b.record("command", b.currentRevision(), data)
	return execResult{ExecResult: result, Revision: b.currentRevision(), ArtifactID: artifact.ID}, nil
}

func (b *Broker) command(name string) string {
	if path, ok := b.options.Commands[name]; ok {
		return path
	}
	return name
}

type fetchInput struct {
	URL string `json:"url"`
}

func (b *Broker) get(ctx context.Context, input fetchInput) (FetchResult, error) {
	b.mu.Lock()
	if b.finished || b.closed {
		b.mu.Unlock()
		return FetchResult{}, ErrDenied
	}
	if b.fetchCount >= b.options.FetchBudget {
		b.mu.Unlock()
		return FetchResult{}, errors.New("fetch request budget exceeded")
	}
	b.fetchCount++
	b.mu.Unlock()
	result, err := b.fetch.get(ctx, input.URL)
	if err != nil {
		return FetchResult{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished || b.closed {
		return FetchResult{}, ErrDenied
	}
	result.Text = b.redacted(result.Text)
	artifact := b.record("source", result.URL, []byte(result.Text))
	result.SourceID, result.Digest = artifact.ID, artifact.Digest
	return result, nil
}
