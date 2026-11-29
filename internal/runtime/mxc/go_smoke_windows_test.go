package mxc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
	runtime "github.com/JanDeDobbeleer/mint/internal/runtime"
)

func TestNativeGoCheck(t *testing.T) {
	helper := os.Getenv("MINT_MXC_GO_SMOKE")
	if helper == "" {
		t.Skip("set MINT_MXC_GO_SMOKE to an absolute helper path")
	}
	e, err := New(Config{Helper: helper, Backend: "processcontainer"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	p := policy()
	if err := e.Preflight(ctx, p); err != nil {
		if strings.Contains(err.Error(), "offline isolation is not certified") {
			t.Skipf("offline execution is gated: %v", err)
		}
		t.Fatalf("PSEC preflight: %v", err)
	}
	source := os.Getenv("MINT_GO_ROOT")
	if !filepath.IsAbs(source) {
		t.Fatal("MINT_GO_ROOT must name an absolute trusted Go toolchain")
	}
	root, err := os.MkdirTemp("testdata", "mint-private-go-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	toolchain := filepath.Join(root, "goroot")
	if err := copyPrivateToolchain(source, toolchain); err != nil {
		t.Fatalf("copy Go toolchain: %v", err)
	}
	work, cache, temp, gopath := filepath.Join(root, "work"), filepath.Join(root, "cache"), filepath.Join(root, "temp"), filepath.Join(root, "gopath")
	for _, path := range []string{work, cache, temp, gopath} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"go.mod":        "module example.invalid/mint-smoke\n\ngo 1.20\n",
		"smoke_test.go": "package smoke\nimport \"testing\"\nfunc TestOffline(t *testing.T) { if 2+2 != 4 { t.Fatal(\"arithmetic\") } }\n",
	} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p.Filesystem.ReadOnly = []string{toolchain}
	p.Filesystem.ReadWrite = []string{work, cache, temp, gopath}
	p.Limits.WallClock = 4 * time.Minute
	system := os.Getenv("SystemRoot")
	command := core.Command{
		Path: filepath.Join(toolchain, "bin", "go.exe"),
		Args: []string{"test", "-mod=vendor", "-count=1", "-v", "."},
		Dir:  work,
		Env: map[string]string{
			"SystemRoot": system, "WINDIR": system, "PATH": filepath.Join(toolchain, "bin") + ";" + filepath.Join(system, "System32"),
			"LOCALAPPDATA": "", "GOROOT": toolchain, "GOCACHE": cache, "GOPATH": gopath,
			"GOTMPDIR": temp, "TMP": temp, "TEMP": temp,
			"GOENV": "off", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOSUMDB": "off", "CGO_ENABLED": "0",
		},
	}
	res, err := e.Exec(ctx, runtime.ExecRequest{Command: command, Policy: p})
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Output, "--- PASS: TestOffline") {
		t.Fatalf("offline Go test: result=%+v error=%v", res, err)
	}
	t.Logf("offline Go test succeeded: %s", strings.TrimSpace(res.Output))
}

func TestWSLCGoCheck(t *testing.T) {
	helper := os.Getenv("MINT_MXC_WSLC_HELPER")
	image := os.Getenv("MINT_WSLC_IMAGE_TAR")
	if helper == "" || image == "" {
		t.Skip("set MINT_MXC_WSLC_HELPER and MINT_WSLC_IMAGE_TAR")
	}
	root, err := os.MkdirTemp("testdata", "mint-private-wslc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	work, storage := filepath.Join(root, "work"), filepath.Join(root, "storage")
	for _, path := range []string{work, storage, filepath.Join(work, "cache"), filepath.Join(work, "temp"), filepath.Join(work, "gopath")} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"go.mod":        "module example.invalid/mint-wslc\n\ngo 1.20\n",
		"smoke_test.go": "package smoke\nimport \"testing\"\nfunc TestOffline(t *testing.T) {}\n",
	} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	e, err := New(Config{Helper: helper, Backend: "wslc", Image: wslcImageName, ImageTar: image, StoragePath: storage})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	p := policy()
	p.Filesystem.ReadWrite = []string{work}
	p.Limits.WallClock = 4 * time.Minute
	if err := e.Preflight(ctx, p); err != nil {
		if strings.Contains(err.Error(), "offline isolation is not certified") {
			t.Skipf("offline execution is gated: %v", err)
		}
		t.Fatalf("WSLC preflight: %v", err)
	}
	res, err := e.Exec(ctx, runtime.ExecRequest{
		Policy: p,
		Command: core.Command{
			Path: "/usr/local/go/bin/go",
			Args: []string{"test", "-mod=vendor", "-count=1", "-v", "."},
			Dir:  work,
			Env: map[string]string{
				"PATH": "/usr/local/go/bin:/usr/bin:/bin", "GOROOT": "/usr/local/go",
				"GOCACHE": filepath.Join(work, "cache"), "GOPATH": filepath.Join(work, "gopath"),
				"GOTMPDIR": filepath.Join(work, "temp"), "TMPDIR": filepath.Join(work, "temp"),
				"TMP": filepath.Join(work, "temp"), "TEMP": filepath.Join(work, "temp"),
				"GOENV": "off", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOSUMDB": "off", "CGO_ENABLED": "0",
			},
		},
	})
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Output, "--- PASS: TestOffline") {
		t.Fatalf("WSLC offline Go test: result=%+v error=%v", res, err)
	}
	childCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := e.Exec(childCtx, runtime.ExecRequest{
			Policy: p,
			Command: core.Command{
				Path: "/bin/sh",
				Args: []string{"-c", "(while :; do echo x >> heartbeat; sleep 1; done) & wait"},
				Dir:  work,
				Env:  map[string]string{"PATH": "/bin:/usr/bin"},
			},
		})
		done <- err
	}()
	heartbeat := filepath.Join(work, "heartbeat")
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(heartbeat); err == nil {
			break
		}
		select {
		case err := <-done:
			stop()
			t.Fatalf("cancellation fixture failed to start: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			stop()
			err := <-done
			t.Fatalf("cancellation fixture did not start: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("owner EOF cleanup was not confirmed: %v", err)
	}
	before, err := os.ReadFile(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	after, err := os.ReadFile(heartbeat)
	if err != nil || string(before) != string(after) {
		t.Fatalf("child survived owner EOF: %v", err)
	}
}

func copyPrivateToolchain(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(destination, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("toolchain contains unsupported file %s", rel)
		}
		if info.IsDir() {
			return os.Mkdir(dest, 0700)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}
