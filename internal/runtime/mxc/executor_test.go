package mxc

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
	runtime "github.com/JanDeDobbeleer/mint/internal/runtime"
)

func TestMain(m *testing.M) {
	if strings.HasPrefix(filepath.Base(os.Args[0]), "mint-mxc-fixture-") {
		var h [4]byte
		if _, err := io.ReadFull(os.Stdin, h[:]); err != nil {
			os.Exit(1)
		}
		body := make([]byte, binary.BigEndian.Uint32(h[:]))
		if _, err := io.ReadFull(os.Stdin, body); err != nil {
			os.Exit(1)
		}
		var req request
		if json.Unmarshal(body, &req) != nil {
			os.Exit(1)
		}
		if strings.Contains(req.Path, "bad-frame") {
			binary.BigEndian.PutUint32(h[:], maxFrame+1)
			_, _ = os.Stdout.Write(h[:])
			os.Exit(0)
		}
		resp := response{Version: protocolVersion, SDKRevision: sdkRevision, Stage: "result", Stdout: []byte("out"), Stderr: []byte("err"), ExitCode: 7}
		if strings.Contains(req.Path, "bad-version") {
			resp.Version = "bad"
		}
		if strings.Contains(req.Path, "online-echo") {
			resp.Stdout, resp.ExitCode = []byte(fmt.Sprintf("online=%v accept=%v", req.Online, req.AcceptHostIsolation)), 0
		}
		send := func(resp response) {
			out, _ := json.Marshal(resp)
			binary.BigEndian.PutUint32(h[:], uint32(len(out)))
			_, _ = os.Stdout.Write(h[:])
			_, _ = os.Stdout.Write(out)
		}
		if req.Operation == "exec" {
			start := resp
			start.Stage = "ready"
			send(start)
			var ack [1]byte
			if _, err := io.ReadFull(os.Stdin, ack[:]); err != nil || ack[0] != 0xa5 {
				os.Exit(1)
			}
			start.Stage = "started"
			send(start)
		}
		if strings.Contains(req.Path, "unverified-fixture") {
			os.Exit(0)
		}
		if strings.Contains(req.Path, "cancel-fixture") {
			_, _ = io.Copy(io.Discard, os.Stdin)
		}
		send(resp)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fixture(t *testing.T) *Executor {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "mint-mxc-fixture-"+time.Now().Format("150405.000000000"))
	if goruntime.GOOS == "windows" {
		target += ".exe"
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, data, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(target) })
	e, err := New(Config{Helper: target, Backend: "processcontainer"})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func policy() core.ExecutionPolicy { return core.ExecutionPolicy{Network: core.NetworkDisabled} }

// commandPath returns a real stub file whose name selects the fake helper's behaviour. Host commands are
// resolved on disk before they run, so the path must exist.
func commandPath(s string) string {
	dir := filepath.Join(os.TempDir(), "mint-mxc-test-tools")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		panic(err)
	}
	name := s
	if goruntime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if _, err := os.Stat(path); err != nil {
		if err := os.WriteFile(path, []byte("stub"), 0o755); err != nil {
			panic(err)
		}
	}
	return path
}

func TestProtocolAndResults(t *testing.T) {
	e := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.Preflight(ctx, policy()); err != nil {
		t.Fatal(err)
	}
	res, err := e.Exec(ctx, runtime.ExecRequest{Policy: policy(), Command: core.Command{Path: commandPath("ordinary")}})
	if err != nil || res.Output != "out" || res.Error != "err" || res.ExitCode != 7 {
		t.Fatalf("result %#v: %v", res, err)
	}
	_, err = e.Exec(ctx, runtime.ExecRequest{Policy: policy(), Command: core.Command{Path: commandPath("bad-version")}})
	if err == nil || !strings.Contains(err.Error(), "version mismatch") {
		t.Fatalf("mismatch: %v", err)
	}
	_, err = e.Exec(ctx, runtime.ExecRequest{Policy: policy(), Command: core.Command{Path: commandPath("bad-frame")}})
	if err == nil || !strings.Contains(err.Error(), "invalid response size") {
		t.Fatalf("oversized response: %v", err)
	}
}

func TestCancelClosesOwner(t *testing.T) {
	e := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := e.Exec(ctx, runtime.ExecRequest{Policy: policy(), Command: core.Command{Path: commandPath("cancel-fixture")}})
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestLostHelperResponseMarksShutdownUnverified(t *testing.T) {
	e := fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := e.Exec(ctx, runtime.ExecRequest{Policy: policy(), Command: core.Command{Path: commandPath("unverified-fixture")}})
	if !errors.Is(err, core.ErrUnverifiedShutdown) {
		t.Fatalf("lost response did not mark shutdown as unverified: %v", err)
	}
	_, err = e.Exec(ctx, runtime.ExecRequest{Policy: policy(), Command: core.Command{Path: commandPath("bad-frame")}})
	if errors.Is(err, core.ErrUnverifiedShutdown) {
		t.Fatalf("failure before readiness was incorrectly marked unverified: %v", err)
	}
}

func TestRejectUnsafe(t *testing.T) {
	e := fixture(t)
	for _, c := range []core.Command{
		{Path: "relative"},
		{Path: commandPath("exe"), Env: map[string]string{"HTTPS_PROXY": "x"}},
		{Path: commandPath("exe"), Args: []string{"\x00"}},
		{Path: commandPath("exe"), Files: map[string][]byte{"x": []byte("a")}},
	} {
		if _, err := e.Exec(context.Background(), runtime.ExecRequest{Policy: policy(), Command: c}); err == nil {
			t.Fatalf("accepted unsafe command %#v", c)
		}
	}
	p := policy()
	p.Limits.PIDs = 1
	if err := e.Preflight(context.Background(), p); err == nil {
		t.Fatal("accepted unsupported quota")
	}
	p = policy()
	p.Filesystem.ReadWrite = []string{filepath.Dir(e.helper)}
	p.Filesystem.Denied = []string{e.helper}
	if err := e.Preflight(context.Background(), p); err == nil {
		t.Fatal("accepted overlapping grant")
	}
	alias := e.helper + ".alias"
	if err := os.Link(e.helper, alias); err == nil {
		defer func() { _ = os.Remove(alias) }()
		p = policy()
		p.Filesystem.ReadOnly = []string{alias}
		if err := e.Preflight(context.Background(), p); err == nil {
			t.Fatal("accepted hard-link alias of helper")
		}
	}
}

func TestWritableGrantCannotTouchHelperDirectory(t *testing.T) {
	e := fixture(t)
	file, err := os.CreateTemp(filepath.Dir(e.helper), "mint-mxc-helper-asset-")
	if err != nil {
		t.Fatal(err)
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	p := policy()
	p.Filesystem.ReadOnly = []string{path}
	if _, err := e.prepare(p); err != nil {
		t.Fatalf("read-only sibling rejected: %v", err)
	}
	p.Filesystem.ReadOnly = nil
	p.Filesystem.ReadWrite = []string{path}
	if _, err := e.prepare(p); err == nil || !strings.Contains(err.Error(), "trusted helper directory") {
		t.Fatalf("writable helper sibling accepted: %v", err)
	}
}

func TestEnvironmentNames(t *testing.T) {
	for _, name := range []string{"PATH", "SystemRoot", "LOCALAPPDATA", "GOCACHE", "GOSUMDB", "_A1", "KEY"} {
		if !validEnv(name) {
			t.Errorf("rejected permitted name %q", name)
		}
	}
	for _, name := range []string{"", "1A", "A-B", "HOME", "USERPROFILE", "KUBECONFIG", "SSH_AUTH_SOCK", "GIT_ASKPASS", "SSH_ASKPASS", "GOPROXY", "MY_AWS_OPTION", "ACCESS_TOKEN", "API_KEY", "CREDENTIAL", "SECRET", "PASSWORD"} {
		if validEnv(name) {
			t.Errorf("accepted prohibited name %q", name)
		}
	}
}

func TestWSLCQuotaMapping(t *testing.T) {
	e := fixture(t)
	e.config.Backend = "wslc"
	p := policy()
	p.Limits.CPUs = 2
	p.Limits.MemoryBytes = 512 * 1024 * 1024
	req, err := e.prepare(p)
	if err != nil || req.CPUs != 2 || req.MemoryMB != 512 {
		t.Fatalf("quota request %#v: %v", req, err)
	}
	p.Limits.CPUs = 1.5
	if _, err := e.prepare(p); err == nil {
		t.Fatal("accepted fractional CPU")
	}
	p.Limits.CPUs = 1
	p.Limits.MemoryBytes++
	if _, err := e.prepare(p); err == nil {
		t.Fatal("accepted inexact memory")
	}
}

func TestWSLCRejectsUncertifiedImageAndEnvironment(t *testing.T) {
	if goruntime.GOOS != "windows" || goruntime.GOARCH != "arm64" {
		t.Skip("certified WSLC profile is Windows ARM64")
	}
	e := fixture(t)
	storage, err := os.MkdirTemp(".", "mint-mxc-wslc-store-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(storage) })
	storage, err = filepath.Abs(storage)
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range []string{"other:latest", wslcImageName} {
		if _, err := New(Config{Helper: e.helper, Backend: "wslc", Image: image, ImageTar: e.helper, StoragePath: storage}); err == nil {
			t.Fatalf("accepted uncertified image %q", image)
		}
	}
	for _, name := range []string{"LD_PRELOAD", "ENV", "BASH_ENV", "UNLISTED"} {
		err := validateCommand(core.Command{Path: "/bin/sh", Env: map[string]string{name: "x"}}, "wslc")
		if err == nil {
			t.Errorf("accepted unsafe guest startup environment %q", name)
		}
	}
}

func TestWSLCHostWorkingDirectoryAndGrants(t *testing.T) {
	e := fixture(t)
	e.config.Backend = "wslc"
	root, err := os.MkdirTemp(".", "mint-mxc-wslc-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	p := policy()
	p.Filesystem.ReadOnly = []string{work}
	req := runtime.ExecRequest{Policy: p, Command: core.Command{Path: "/bin/true", Dir: work}}
	if _, err := e.Exec(context.Background(), req); err != nil {
		t.Fatalf("valid host directory rejected: %v", err)
	}
	req.Command.Dir = root
	if _, err := e.Exec(context.Background(), req); err == nil {
		t.Fatal("accepted working directory outside grant")
	}
	req.Command.Dir = file
	if _, err := e.Exec(context.Background(), req); err == nil {
		t.Fatal("accepted a file as working directory")
	}
	p.Filesystem.ReadOnly = []string{file}
	if _, err := e.prepare(p); err == nil {
		t.Fatal("accepted a file grant")
	}
	if goruntime.GOOS == "windows" {
		req.Command.Dir = "/bin"
		if _, err := e.Exec(context.Background(), req); err == nil {
			t.Fatal("accepted guest path as host working directory")
		}
	}
}

func TestNativeSmoke(t *testing.T) {
	helper := os.Getenv("MINT_MXC_SMOKE")
	if helper == "" || goruntime.GOOS != "windows" {
		t.Skip("opt-in Windows PSEC smoke")
	}
	e, err := New(Config{Helper: helper, Backend: "processcontainer"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p := policy()
	if err := e.Preflight(ctx, p); err != nil {
		if strings.Contains(err.Error(), "offline isolation is not certified") {
			t.Skipf("offline execution is gated: %v", err)
		}
		t.Fatal(err)
	}
	root := os.Getenv("SystemRoot")
	c := core.Command{Path: filepath.Join(root, "System32", "cmd.exe"), Args: []string{"/d", "/c", "echo", "mint-smoke"}, Dir: filepath.Join(root, "System32"), Env: map[string]string{"SystemRoot": root, "WINDIR": root, "LOCALAPPDATA": root}}
	res, err := e.Exec(ctx, runtime.ExecRequest{Policy: p, Command: c})
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Output) == "" {
		t.Fatalf("smoke result %#v error %v", res, err)
	}
	c.Args = []string{"/d", "/c", "exit", "7"}
	res, err = e.Exec(ctx, runtime.ExecRequest{Policy: p, Command: c})
	if err != nil || res.ExitCode != 7 {
		t.Fatalf("nonzero result %#v error %v", res, err)
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	denied := filepath.Join(dir, "mint-mxc-denied-smoke.txt")
	f, err := os.OpenFile(denied, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("mint-denied-sentinel"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(denied) })
	p.Filesystem.Denied = []string{denied}
	c.Args = []string{"/d", "/c", "type", denied}
	res, err = e.Exec(ctx, runtime.ExecRequest{Policy: p, Command: c})
	if err != nil || res.ExitCode == 0 || strings.Contains(res.Output, "mint-denied-sentinel") {
		t.Fatalf("filesystem denial result %#v error %v", res, err)
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	curl := core.Command{Path: filepath.Join(root, "System32", "curl.exe"), Args: []string{"--version"}, Dir: c.Dir, Env: c.Env}
	res, err = e.Exec(ctx, runtime.ExecRequest{Policy: policy(), Command: curl})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("curl control result %#v error %v", res, err)
	}
	curl.Args = []string{"--connect-timeout", "2", "http://" + listener.Addr().String()}
	res, err = e.Exec(ctx, runtime.ExecRequest{Policy: policy(), Command: curl})
	if err != nil || res.ExitCode == 0 {
		t.Fatalf("network denial result %#v error %v", res, err)
	}
	c.Args = []string{"/d", "/c", "for", "/L", "%i", "in", "(1,1,50000)", "do", "@echo", "stream-test"}
	res, err = e.Exec(ctx, runtime.ExecRequest{Policy: policy(), Command: c})
	if err != nil || res.ExitCode != 0 || !res.Truncated {
		t.Fatalf("streaming result exit=%d truncated=%v error %v", res.ExitCode, res.Truncated, err)
	}
	c.Args[6] = "(1,1,100000000)"
	cancelCtx, stop := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer stop()
	_, err = e.Exec(cancelCtx, runtime.ExecRequest{Policy: policy(), Command: c})
	if err == nil {
		t.Fatal("long-running command was not cancelled")
	}
}

// TestHostToolchainSmoke runs `go test` from the host PATH in a processcontainer over a read-only workspace.
// Nothing in the policy names where Go lives: the executor resolves it and grants its install root read-only.
func TestHostToolchainSmoke(t *testing.T) {
	helper := os.Getenv("MINT_MXC_SMOKE_HOST")
	if helper == "" || goruntime.GOOS != "windows" {
		t.Skip("opt-in Windows host toolchain smoke; set MINT_MXC_SMOKE_HOST to a helper built from this tree")
	}
	e, err := New(Config{Helper: helper, Backend: "processcontainer", AcceptHostIsolation: true})
	if err != nil {
		t.Fatal(err)
	}
	workspace, scratch := t.TempDir(), t.TempDir()
	// The container remaps TEMP, so Go's work directory must be an explicit scratch path that already exists.
	if err := os.MkdirAll(filepath.Join(scratch, "gotmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"go.mod":        "module example.test/smoke\n\ngo 1.21\n",
		"smoke_test.go": "package smoke\n\nimport \"testing\"\n\nfunc TestOK(t *testing.T) {}\n",
	} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := core.ExecutionPolicy{Network: core.NetworkDisabled}
	p.Filesystem.ReadOnly = []string{workspace}
	p.Filesystem.ReadWrite = []string{scratch}
	root := os.Getenv("SystemRoot")
	env := map[string]string{
		"SystemRoot": root, "WINDIR": root, "LOCALAPPDATA": scratch,
		"GOENV": "off", "GOTOOLCHAIN": "local", "GOSUMDB": "off", "GOFLAGS": "-mod=mod", "CGO_ENABLED": "0",
		"GOCACHE": filepath.Join(scratch, "cache"), "GOPATH": filepath.Join(scratch, "gopath"),
		"TEMP": scratch, "TMP": scratch, "GOTMPDIR": filepath.Join(scratch, "gotmp"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	res, err := e.Exec(ctx, runtime.ExecRequest{Policy: p, Command: core.Command{Path: "go", Args: []string{"test", "./..."}, Dir: workspace, Env: env}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("go test failed: exit %d error %v\noutput: %s\nstderr: %s", res.ExitCode, err, res.Output, res.Error)
	}
	t.Logf("go test output: %s", strings.TrimSpace(res.Output))
	if entries, _ := os.ReadDir(workspace); len(entries) != 2 {
		t.Fatalf("workspace changed during a read-only run: %v", entries)
	}
}

func TestOnlineExecutionNeedsTheAcceptedHostProcessContainer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	exec := func(e *Executor, online bool) (runtime.ExecResult, error) {
		return e.Exec(ctx, runtime.ExecRequest{Policy: policy(), Online: online, Command: core.Command{Path: commandPath("online-echo")}})
	}

	accepted := fixture(t)
	accepted.config.AcceptHostIsolation = true
	res, err := exec(accepted, true)
	require.NoError(t, err)
	require.Equal(t, "online=true accept=true", res.Output, "the request reaches the helper with the flag set")
	res, err = exec(accepted, false)
	require.NoError(t, err)
	require.Equal(t, "online=false accept=true", res.Output, "ordinary commands stay offline")

	notAccepted := fixture(t)
	_, err = exec(notAccepted, true)
	require.ErrorContains(t, err, "online execution needs the host processcontainer")

	wslc := fixture(t)
	wslc.config.Backend, wslc.config.AcceptHostIsolation = "wslc", true
	_, err = exec(wslc, true)
	require.ErrorContains(t, err, "online execution needs the host processcontainer")
}
