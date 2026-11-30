package mxc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JanDeDobbeleer/mint/internal/core"
	runtime "github.com/JanDeDobbeleer/mint/internal/runtime"
)

const (
	protocolVersion = "mint-mxc-v3"
	sdkRevision     = "c66201839d63cae2239db5e92f1f1d6076cf5181"
	wslcImageSHA256 = "a3c18d2887d3d692d8b5fadedc543d6784e3e1dd722f2805a0ef7d9ea4443636"
	wslcImageName   = "mint-wslc-offline:" + wslcImageSHA256
	maxFrame        = 2 * 1024 * 1024
)

type Config struct {
	Helper, Backend, Image, ImageTar, StoragePath string
	// Path is the trusted PATH used to find host tools for the processcontainer backend. It defaults to the
	// daemon's own PATH and must never come from a repository or an agent.
	Path string
	// AcceptHostIsolation acknowledges that processcontainer shares the host kernel and does not attest denial
	// of device paths. The helper refuses that backend without it.
	AcceptHostIsolation bool
}

type Executor struct {
	helper string
	config Config
}

var _ runtime.Executor = (*Executor)(nil)

func New(config Config) (*Executor, error) {
	switch config.Backend {
	case "processcontainer", "wslc", "bubblewrap", "seatbelt":
	default:
		return nil, errors.New("mxc: unsupported backend")
	}
	if !filepath.IsAbs(config.Helper) {
		return nil, errors.New("mxc: helper must be an absolute trusted path")
	}
	helper, err := canonical(config.Helper)
	if err != nil {
		return nil, fmt.Errorf("mxc: helper: %w", err)
	}
	info, err := os.Stat(helper)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("mxc: helper is not a regular file")
	}
	for _, root := range protectedRoots() {
		if overlap(helper, root) {
			return nil, errors.New("mxc: helper is inside a protected root")
		}
	}
	if config.Backend != "wslc" && (config.Image != "" || config.ImageTar != "" || config.StoragePath != "") {
		return nil, errors.New("mxc: image configuration is only supported for wslc")
	}
	if config.Backend == "wslc" && (config.Image == "" || !filepath.IsAbs(config.ImageTar) || !filepath.IsAbs(config.StoragePath)) {
		return nil, errors.New("mxc: wslc requires a staged image, absolute image tar and storage path")
	}
	if config.Backend == "wslc" {
		if goruntime.GOOS != "windows" || goruntime.GOARCH != "arm64" {
			return nil, errors.New("mxc: certified wslc profile requires Windows ARM64")
		}
		if config.Image != wslcImageName {
			return nil, errors.New("mxc: wslc image name does not match the certified image")
		}
		tar, err := canonical(config.ImageTar)
		if err != nil {
			return nil, fmt.Errorf("mxc: staged image: %w", err)
		}
		info, err := os.Stat(tar)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("mxc: staged image is not a regular file")
		}
		image, err := os.Open(tar)
		if err != nil {
			return nil, fmt.Errorf("mxc: open image: %w", err)
		}
		hash := sha256.New()
		_, hashErr := io.Copy(hash, image)
		closeErr := image.Close()
		if hashErr != nil || closeErr != nil || fmt.Sprintf("%x", hash.Sum(nil)) != wslcImageSHA256 {
			return nil, errors.New("mxc: wslc image does not match the certified SHA-256")
		}
		storage, err := canonical(config.StoragePath)
		if err != nil {
			return nil, fmt.Errorf("mxc: image storage: %w", err)
		}
		info, err = os.Stat(storage)
		if err != nil || !info.IsDir() {
			return nil, errors.New("mxc: image storage is not a directory")
		}
		if err := localPath(storage, true); err != nil {
			return nil, fmt.Errorf("mxc: image storage: %w", err)
		}
		config.ImageTar, config.StoragePath = tar, storage
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, fmt.Errorf("mxc: cannot allocate a private image name: %w", err)
		}
		config.Image = fmt.Sprintf("%s-%x", wslcImageName, nonce)
	}
	return &Executor{config: config, helper: helper}, nil
}

func (e *Executor) Name() string { return "mxc" }

type request struct {
	Env         map[string]string `json:"env"`
	Dir         string            `json:"dir"`
	Backend     string            `json:"backend"`
	Image       string            `json:"image"`
	ImageTar    string            `json:"image_tar"`
	StoragePath string            `json:"storage_path"`
	Path        string            `json:"path"`
	Operation   string            `json:"operation"`
	Version     string            `json:"version"`
	ReadWrite   []string          `json:"readwrite"`
	Args        []string          `json:"args"`
	ReadOnly    []string          `json:"readonly"`
	Denied      []string          `json:"denied"`
	Input       []byte            `json:"input"`
	WallMS      uint64            `json:"wall_ms"`
	StallMS     uint64            `json:"stall_ms"`
	MemoryMB    uint64            `json:"memory_mb"`
	CPUs        uint32            `json:"cpus"`
	// AcceptHostIsolation is sent only for processcontainer.
	AcceptHostIsolation bool `json:"accept_host_isolation"`
	// Online is sent only for a prepare command on processcontainer.
	Online bool `json:"online"`
}

type response struct {
	Error       *string `json:"error"`
	Version     string  `json:"version"`
	SDKRevision string  `json:"sdk_revision"`
	Stage       string  `json:"stage"`
	Stdout      []byte  `json:"stdout"`
	Stderr      []byte  `json:"stderr"`
	ExitCode    int     `json:"exit_code"`
	Truncated   bool    `json:"truncated"`
}

// Failure identifies an infrastructure or policy failure, not a command exit.
type Failure struct{ Message string }

func (e *Failure) Error() string { return "mxc: " + e.Message }

func (e *Executor) Preflight(ctx context.Context, policy core.ExecutionPolicy) error {
	req, err := e.prepare(policy)
	if err != nil {
		return err
	}
	req.Operation = "probe"
	if e.config.Backend == "processcontainer" {
		req.Path = `C:\Windows\System32\cmd.exe`
	} else {
		req.Path = "/bin/true"
	}
	timeout := 30 * time.Second
	if e.config.Backend == "wslc" {
		timeout = 3 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err = e.exchange(ctx, req)
	return err
}

func (e *Executor) Exec(ctx context.Context, in runtime.ExecRequest) (runtime.ExecResult, error) {
	req, err := e.prepare(in.Policy)
	if err != nil {
		return runtime.ExecResult{}, err
	}
	if len(in.Command.Files) != 0 {
		return runtime.ExecResult{}, &Failure{"command files are not supported"}
	}
	if in.Online {
		if e.config.Backend != "processcontainer" || !e.config.AcceptHostIsolation {
			return runtime.ExecResult{}, &Failure{"online execution needs the host processcontainer with accepted host isolation"}
		}
		req.Online = true
	}
	if e.config.Backend == "wslc" {
		env, err := mapWSLCEnvironment(in.Command.Env, req.ReadOnly, req.ReadWrite)
		if err != nil {
			return runtime.ExecResult{}, err
		}
		in.Command.Env = env
	}
	if e.config.Backend == "processcontainer" {
		// Host tools are found on the trusted PATH and their install location is granted read-only, so a flow
		// can name `go` without anyone listing where it lives.
		deny := append(append(append([]string{}, req.ReadWrite...), req.Denied...), filepath.Dir(e.helper))
		pathList := e.config.Path
		if pathList == "" {
			pathList = os.Getenv("PATH")
		}
		exe, grants, err := resolveTool(in.Command.Path, pathList, deny)
		if err != nil {
			return runtime.ExecResult{}, &Failure{"cannot resolve host tool: " + err.Error()}
		}
		in.Command.Path = exe
		req.ReadOnly = addGrants(req.ReadOnly, grants)
	}
	if err := validateCommand(in.Command, e.config.Backend); err != nil {
		return runtime.ExecResult{}, err
	}
	if e.config.Backend == "wslc" && in.Command.Dir != "" {
		dir, err := canonical(in.Command.Dir)
		if err != nil {
			return runtime.ExecResult{}, &Failure{"invalid WSLC host working directory"}
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return runtime.ExecResult{}, &Failure{"WSLC working directory must be a directory"}
		}
		covered := false
		for _, grant := range append(append([]string{}, req.ReadOnly...), req.ReadWrite...) {
			rel, err := filepath.Rel(grant, dir)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				covered = true
				break
			}
		}
		if !covered {
			return runtime.ExecResult{}, &Failure{"WSLC working directory must be covered by a filesystem grant"}
		}
		in.Command.Dir = dir
	}
	req.Operation, req.Path, req.Args, req.Dir, req.Env, req.Input =
		"exec", in.Command.Path, in.Command.Args, in.Command.Dir, in.Command.Env, in.Input
	if req.Input == nil {
		req.Input = []byte{}
	}
	if req.Args == nil {
		req.Args = []string{}
	}
	if req.Env == nil {
		req.Env = map[string]string{}
	}
	if e.config.Backend == "processcontainer" {
		env := make(map[string]string, len(req.Env)+2)
		hasRoot, hasLocal := false, false
		for k, v := range req.Env {
			env[k] = v
			hasRoot = hasRoot || strings.EqualFold(k, "SystemRoot")
			hasLocal = hasLocal || strings.EqualFold(k, "LOCALAPPDATA")
		}
		if !hasRoot {
			env["SystemRoot"] = os.Getenv("SystemRoot")
		}
		if !hasLocal {
			env["LOCALAPPDATA"] = ""
		}
		req.Env = env
	}
	if err := validateEnvironmentPaths(req.Env, e.config.Backend); err != nil {
		return runtime.ExecResult{}, err
	}
	if in.Policy.Limits.WallClock > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, in.Policy.Limits.WallClock)
		defer cancel()
	}
	res, err := e.exchange(ctx, req)
	if err != nil {
		return runtime.ExecResult{}, err
	}
	return runtime.ExecResult{Output: string(res.Stdout), Error: string(res.Stderr), ExitCode: res.ExitCode, Truncated: res.Truncated}, nil
}

func (e *Executor) prepare(policy core.ExecutionPolicy) (request, error) {
	if err := policy.Validate(); err != nil {
		return request{}, &Failure{err.Error()}
	}
	if math.IsNaN(policy.Limits.CPUs) || math.IsInf(policy.Limits.CPUs, 0) || policy.Limits.PIDs != 0 {
		return request{}, &Failure{"CPU, memory and PID quotas are not supported"}
	}
	if e.config.Backend != "wslc" && (policy.Limits.CPUs != 0 || policy.Limits.MemoryBytes != 0) {
		return request{}, &Failure{"CPU and memory quotas are not supported by this backend"}
	}
	if e.config.Backend == "wslc" && (policy.Limits.CPUs > math.MaxUint32 || math.Trunc(policy.Limits.CPUs) != policy.Limits.CPUs || policy.Limits.MemoryBytes%(1024*1024) != 0 || policy.Limits.MemoryBytes/(1024*1024) > math.MaxUint32) {
		return request{}, &Failure{"WSLC requires whole CPUs and whole MiB of memory"}
	}
	for _, path := range append(append([]string{}, policy.Filesystem.ReadOnly...), policy.Filesystem.ReadWrite...) {
		if err := localPath(path, true); err != nil {
			return request{}, &Failure{"filesystem path is not local: " + err.Error()}
		}
	}
	for _, path := range policy.Filesystem.Denied {
		if err := localPath(path, false); err != nil {
			return request{}, &Failure{"filesystem path is not local: " + err.Error()}
		}
	}
	for _, grant := range append(append([]string{}, policy.Filesystem.ReadOnly...), policy.Filesystem.ReadWrite...) {
		for _, denied := range append(append([]string{e.config.Helper}, policy.Filesystem.Denied...), protectedRoots()...) {
			if filepath.IsAbs(grant) && filepath.IsAbs(denied) && overlap(filepath.Clean(grant), filepath.Clean(denied)) {
				return request{}, &Failure{"filesystem grant overlaps a denied or protected path"}
			}
		}
		for _, grant := range policy.Filesystem.ReadWrite {
			if filepath.IsAbs(grant) && overlap(filepath.Clean(grant), filepath.Dir(e.helper)) {
				return request{}, &Failure{"writable grant overlaps trusted helper directory"}
			}
		}
	}
	req := request{Version: protocolVersion, Backend: e.config.Backend, Image: e.config.Image,
		ImageTar: e.config.ImageTar, StoragePath: e.config.StoragePath,
		Args: []string{}, Env: map[string]string{}, ReadOnly: []string{}, ReadWrite: []string{}, Denied: []string{}, Input: []byte{},
		WallMS: durationMS(policy.Limits.WallClock), StallMS: durationMS(policy.Limits.StallTimeout),
		AcceptHostIsolation: e.config.Backend == "processcontainer" && e.config.AcceptHostIsolation}
	req.CPUs = uint32(policy.Limits.CPUs)
	req.MemoryMB = uint64(policy.Limits.MemoryBytes / (1024 * 1024))
	var err error
	if req.ReadOnly, err = canonicalPaths(policy.Filesystem.ReadOnly, true); err != nil {
		return request{}, err
	}
	if req.ReadWrite, err = canonicalPaths(policy.Filesystem.ReadWrite, true); err != nil {
		return request{}, err
	}
	if e.config.Backend == "wslc" {
		for _, grant := range append(append([]string{}, req.ReadOnly...), req.ReadWrite...) {
			info, err := os.Stat(grant)
			if err != nil || !info.IsDir() {
				return request{}, &Failure{"WSLC filesystem grants must be directories"}
			}
		}
	}
	if req.Denied, err = canonicalPaths(policy.Filesystem.Denied, false); err != nil {
		return request{}, err
	}
	protected := append([]string{e.helper}, protectedRoots()...)
	if e.config.Backend == "wslc" && e.config.ImageTar != "" && e.config.StoragePath != "" {
		protected = append(protected, e.config.ImageTar, e.config.StoragePath)
	}
	for _, path := range protected {
		if _, err := os.Stat(path); err == nil {
			req.Denied = append(req.Denied, path)
		}
	}
	protected = append(protected, req.Denied...)
	for _, grant := range append(append([]string{}, req.ReadOnly...), req.ReadWrite...) {
		for _, deny := range protected {
			if overlap(grant, deny) {
				return request{}, &Failure{"filesystem grant overlaps a denied or protected path"}
			}
		}
		for _, grant := range req.ReadWrite {
			if overlap(grant, filepath.Dir(e.helper)) {
				return request{}, &Failure{"writable grant overlaps trusted helper directory"}
			}
		}
	}
	return req, nil
}

func protectedRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	root, err := canonical(home)
	if err != nil {
		return nil
	}
	var paths []string
	for _, name := range []string{".ssh", ".aws", ".azure", ".gnupg", ".config", ".copilot", ".mint"} {
		path := filepath.Join(root, name)
		paths = append(paths, path)
		if resolved, err := canonical(path); err == nil && resolved != path {
			paths = append(paths, resolved)
		}
	}
	return paths
}

func durationMS(d time.Duration) uint64 {
	if d <= 0 {
		return 0
	}
	return uint64((d-1)/time.Millisecond) + 1
}

func canonical(path string) (string, error) {
	if !filepath.IsAbs(path) || !utf8.ValidString(path) || strings.ContainsRune(path, 0) {
		return "", errors.New("path must be absolute")
	}
	if err := localPath(path, false); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	resolved = filepath.Clean(resolved)
	if err := localPath(resolved, false); err != nil {
		return "", err
	}
	return resolved, nil
}

func canonicalPaths(paths []string, descendants bool) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		p, err := canonical(path)
		if err != nil {
			return nil, &Failure{"filesystem paths must be existing absolute paths without unresolved aliases"}
		}
		if err := localPath(p, descendants); err != nil {
			return nil, &Failure{"filesystem path is not local: " + err.Error()}
		}
		out = append(out, p)
	}
	return out, nil
}

func overlap(a, b string) bool {
	if ai, err := os.Stat(a); err == nil {
		if bi, err := os.Stat(b); err == nil && os.SameFile(ai, bi) {
			return true
		}
	}
	if goruntime.GOOS == "windows" {
		a, b = strings.ToLower(a), strings.ToLower(b)
	}
	within := func(a, b string) bool {
		rel, err := filepath.Rel(a, b)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return within(a, b) || within(b, a)
}

func validateCommand(c core.Command, backend string) error {
	isAbs := filepath.IsAbs
	if backend == "wslc" {
		isAbs = func(path string) bool { return strings.HasPrefix(path, "/") }
	}
	if c.Path == "" || !utf8.ValidString(c.Path) || strings.ContainsRune(c.Path, 0) || !isAbs(c.Path) {
		return &Failure{"command path must be absolute and valid UTF-8"}
	}
	if goruntime.GOOS == "windows" && (strings.HasSuffix(strings.ToLower(c.Path), ".bat") || strings.HasSuffix(strings.ToLower(c.Path), ".cmd")) {
		return &Failure{"batch files are unsupported"}
	}
	if strings.ContainsRune(c.Dir, 0) || !utf8.ValidString(c.Dir) || (c.Dir != "" && !filepath.IsAbs(c.Dir)) {
		return &Failure{"invalid working directory"}
	}
	for _, path := range []string{c.Path, c.Dir} {
		if path == "" {
			continue
		}
		if err := rejectWindowsRemoteSyntax(path); err != nil {
			return &Failure{"unsafe command path: " + err.Error()}
		}
		if backend == "wslc" && path == c.Path {
			if err := guestPath(path); err != nil {
				return &Failure{"unsafe command path: " + err.Error()}
			}
		} else {
			if err := inspectLocalPath(path); err != nil {
				return &Failure{"unsafe command path: " + err.Error()}
			}
		}
	}
	for _, arg := range c.Args {
		if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return &Failure{"invalid argument"}
		}
	}
	for key, value := range c.Env {
		if !validEnv(key) || (backend == "wslc" && !validWSLCEnv(key)) || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return &Failure{"unsafe environment"}
		}
	}
	return validateEnvironmentPaths(c.Env, backend)
}

func validWSLCEnv(key string) bool {
	switch key {
	case "PATH", "TMP", "TEMP", "TMPDIR", "GOROOT", "GOCACHE", "GOPATH", "GOMODCACHE", "GOTMPDIR",
		"GOENV", "GOWORK", "GOTOOLCHAIN", "GOSUMDB", "GOFLAGS", "GOOS", "GOARCH", "CGO_ENABLED",
		"LANG", "LC_ALL", "LC_CTYPE", "TERM", "NO_COLOR", "CI", "TZ":
		return true
	default:
		return false
	}
}

func mapWSLCEnvironment(env map[string]string, readonly, readwrite []string) (map[string]string, error) {
	mapped := make(map[string]string, len(env))
	for key, value := range env {
		mapped[key] = value
		if goruntime.GOOS != "windows" || !filepath.IsAbs(value) || len(filepath.VolumeName(value)) != 2 {
			continue
		}
		switch key {
		case "GOCACHE", "GOPATH", "GOMODCACHE", "GOTMPDIR", "TMP", "TEMP", "TMPDIR", "GOROOT":
		default:
			continue
		}
		if err := inspectLocalPath(value); err != nil {
			return nil, &Failure{"unsafe WSLC environment path: " + err.Error()}
		}
		candidate := filepath.Clean(value)
		tail := []string{}
		for {
			resolved, err := canonical(candidate)
			if err == nil {
				candidate = filepath.Join(append([]string{resolved}, tail...)...)
				break
			}
			if !os.IsNotExist(err) || filepath.Dir(candidate) == candidate {
				return nil, &Failure{"cannot resolve WSLC environment path"}
			}
			tail = append([]string{filepath.Base(candidate)}, tail...)
			candidate = filepath.Dir(candidate)
		}
		grants := readwrite
		if key == "GOROOT" {
			grants = append(append([]string{}, readonly...), readwrite...)
		}
		covered := false
		for _, grant := range grants {
			rel, err := filepath.Rel(grant, candidate)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				covered = true
				break
			}
		}
		if !covered {
			return nil, &Failure{"WSLC environment path is outside its filesystem grants"}
		}
		path := filepath.ToSlash(candidate)
		mapped[key] = "/mnt/" + strings.ToLower(path[:1]) + path[2:]
	}
	return mapped, nil
}

func validEnv(key string) bool {
	if key == "" {
		return false
	}
	for i, c := range key {
		if c != '_' && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	k := strings.ToUpper(key)
	for _, s := range []string{"PROXY", "TOKEN", "SECRET", "CREDENTIAL", "PASSWORD", "_KEY", "AWS_", "AZURE_", "GOOGLE_", "GITHUB_", "GH_", "OPENAI_", "ANTHROPIC_", "COPILOT_"} {
		if strings.Contains(k, s) {
			return false
		}
	}
	switch k {
	case "HOME", "USERPROFILE", "SSH_AUTH_SOCK", "GIT_ASKPASS", "SSH_ASKPASS", "KUBECONFIG":
		return false
	}
	return true
}

func (e *Executor) exchange(ctx context.Context, req request) (response, error) {
	var zero response
	body, err := json.Marshal(req)
	if err != nil || len(body) > maxFrame {
		return zero, &Failure{"request frame too large or invalid"}
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	cmd := exec.Command(e.helper)
	cmd.Env = []string{}
	if goruntime.GOOS == "windows" {
		root := os.Getenv("SystemRoot")
		cmd.Env = []string{"SystemRoot=" + root, "WINDIR=" + root, "PATH=" + filepath.Join(root, "System32")}
	} else {
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return zero, &Failure{err.Error()}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return zero, &Failure{err.Error()}
	}
	cmd.Stderr = io.Discard
	if err = cmd.Start(); err != nil {
		return zero, &Failure{err.Error()}
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = stdin.Close()
		case <-done:
		}
	}()
	frame := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(body)))
	copy(frame[4:], body)
	wrote := make(chan error, 1)
	go func() { _, err := io.Copy(stdin, bytes.NewReader(frame)); wrote <- err }()
	type result struct {
		err  error
		data response
	}
	received := make(chan result, 1)
	go func() {
		send := func(r result) bool {
			select {
			case received <- r:
				return true
			case <-done:
				return false
			}
		}
		for {
			var header [4]byte
			_, err := io.ReadFull(stdout, header[:])
			if err != nil {
				send(result{err: err})
				return
			}
			n := binary.BigEndian.Uint32(header[:])
			if n == 0 || n > maxFrame {
				send(result{err: errors.New("invalid response size")})
				return
			}
			data := make([]byte, n)
			if _, err = io.ReadFull(stdout, data); err != nil {
				send(result{err: err})
				return
			}
			var resp response
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()
			if err = dec.Decode(&resp); err == nil {
				var trailing any
				if err = dec.Decode(&trailing); err == io.EOF {
					err = nil
				} else if err == nil {
					err = errors.New("trailing response data")
				}
			}
			if err != nil {
				send(result{err: err})
				return
			}
			if !send(result{data: resp}) {
				return
			}
			if resp.Stage != "started" && resp.Stage != "ready" {
				return
			}
		}
	}()
	var res result
	startupDuration := 30 * time.Second
	if req.Backend == "wslc" {
		startupDuration = 3 * time.Minute
	}
	startup := time.NewTimer(startupDuration)
	defer startup.Stop()
	startupTimeout := startup.C
	started := false
	ready := false
loop:
	for {
		select {
		case res = <-received:
			if res.err != nil {
				break loop
			}
			if res.data.Version != protocolVersion || res.data.SDKRevision != sdkRevision {
				res.err = errors.New("helper protocol or SDK version mismatch")
				break loop
			}
			if res.data.Stage == "ready" {
				if ready || req.Operation != "exec" || ctx.Err() != nil {
					res.err = errors.New("unexpected readiness frame")
					break loop
				}
				ready = true
				if _, err := stdin.Write([]byte{0xa5}); err != nil {
					res.err = errors.New("helper acknowledgement failed")
					break loop
				}
				continue
			}
			if res.data.Stage == "started" {
				if !ready || started || req.Operation != "exec" {
					res.err = errors.New("unexpected startup frame")
					break loop
				}
				started = true
				startup.Stop()
				startupTimeout = nil
				continue
			}
			if res.data.Stage != "result" || (req.Operation == "exec" && !started && res.data.Error == nil) {
				res.err = errors.New("invalid response stage")
			}
			break loop
		case <-ctx.Done():
			res.err = ctx.Err()
			break loop
		case <-startupTimeout:
			res.err = errors.New("helper startup timeout")
			break loop
		}
	}
	if res.err != nil {
		_ = stdin.Close()
		if ctx.Err() != nil {
			timer := time.NewTimer(10 * time.Second)
		cleanup:
			for {
				select {
				case event := <-received:
					if event.err != nil {
						res.err = errors.New("owner cancellation cleanup was not confirmed")
						break cleanup
					}
					if event.data.Stage != "result" {
						continue
					}
					if event.data.Version != protocolVersion || event.data.SDKRevision != sdkRevision {
						res.err = errors.New("cleanup response version mismatch")
					} else if event.data.Error != nil && *event.data.Error != "owner disconnected" && *event.data.Error != "owner disconnected before start" {
						res.err = errors.New("cleanup failed: " + *event.data.Error)
					}
					break cleanup
				case <-timer.C:
					_ = cmd.Process.Kill()
					res.err = errors.New("owner cancellation cleanup timed out")
					break cleanup
				}
			}
			timer.Stop()
		}
	}
	close(done)
	_ = stdin.Close()
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-waited:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		waitErr = <-waited
		if res.err == nil {
			res.err = errors.New("helper cleanup timeout")
		}
	}
	writeErr := <-wrote
	unverified := func(err error) error {
		if req.Operation == "exec" && ready {
			return errors.Join(err, core.ErrUnverifiedShutdown)
		}
		return err
	}
	if res.err != nil {
		if ctx.Err() != nil && errors.Is(res.err, ctx.Err()) {
			return zero, ctx.Err()
		}
		return zero, unverified(&Failure{"helper protocol: " + res.err.Error()})
	}
	if writeErr != nil || waitErr != nil {
		return zero, unverified(&Failure{"helper exited or protocol write failed"})
	}
	if res.data.Version != protocolVersion || res.data.SDKRevision != sdkRevision {
		return zero, unverified(&Failure{"helper protocol or SDK version mismatch"})
	}
	if res.data.Error != nil {
		return zero, unverified(&Failure{*res.data.Error})
	}
	return res.data, nil
}
