package mxc

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
	runtime "github.com/JanDeDobbeleer/mint/internal/runtime"
)

func TestRemoteWindowsPathsRejected(t *testing.T) {
	old := getDriveType
	getDriveType = func(root string) uint32 {
		if strings.EqualFold(root, `Z:\`) {
			return 4
		}

		return old(root)
	}
	t.Cleanup(func() { getDriveType = old })
	e := fixture(t)
	for _, path := range []string{`\\server\share\file`, `\\?\C:\file`, `\??\C:\file`, `Z:\file`, `C:\NUL.txt`, `C:\file:stream`} {
		if err := localPath(path, false); err == nil {
			t.Errorf("accepted remote or device path %q", path)
		}
		p := policy()
		p.Filesystem.ReadOnly = []string{path}
		if _, err := e.prepare(p); err == nil {
			t.Errorf("accepted grant %q", path)
		}
		for _, command := range []core.Command{
			{Path: path},
			{Path: commandPath("ordinary"), Dir: path},
			{Path: commandPath("ordinary"), Env: map[string]string{"PATH": `C:\Windows;` + path}},
		} {
			if _, err := e.Exec(context.Background(), runtime.ExecRequest{Policy: policy(), Command: command}); err == nil {
				t.Errorf("accepted command %#v", command)
			}
		}
		if _, err := New(Config{Helper: path, Backend: "processcontainer"}); err == nil {
			t.Errorf("accepted helper %q", path)
		}
		if _, err := New(Config{Helper: e.helper, Backend: "wslc", Image: "staged", ImageTar: e.helper, StoragePath: path}); err == nil {
			t.Errorf("accepted storage %q", path)
		}
	}
	for _, path := range []string{"/mnt/z/tool", "/mnt/z/../z/tool"} {
		if err := validateCommand(core.Command{Path: path}, "wslc"); err == nil {
			t.Errorf("accepted mapped WSLC executable %q", path)
		}
		if err := validateEnvironmentPaths(map[string]string{"PATH": "/bin:/usr/bin:/usr/local/go/bin"}, "wslc"); err != nil {
			t.Fatalf("rejected guest PATH: %v", err)
		}
		if err := validateEnvironmentPaths(map[string]string{"PATH": `C:\Windows`}, "wslc"); err == nil {
			t.Fatal("accepted host PATH in WSLC environment")
		}
		if err := validateCommand(core.Command{Path: "/bin/true", Dir: path}, "wslc"); err == nil {
			t.Errorf("accepted mapped WSLC directory %q", path)
		}
		if err := validateEnvironmentPaths(map[string]string{"PATH": "/bin:" + path}, "wslc"); err == nil {
			t.Errorf("accepted mapped WSLC environment %q", path)
		}
	}
	if err := validateEnvironmentPaths(map[string]string{"PATH": `Z:relative`}, "processcontainer"); err == nil {
		t.Fatal("accepted drive-relative path")
	}
}

func TestWSLCEnvironmentHostPathMapping(t *testing.T) {
	root, err := os.MkdirTemp(".", "mint-mxc-env-mapping-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	tools := filepath.Join(root, "tools")
	for _, path := range []string{work, tools} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	input := map[string]string{
		"GOCACHE": filepath.Join(work, "not-yet-created"),
		"GOPATH":  work,
		"TMP":     work,
		"TEMP":    work,
		"GOROOT":  tools,
		"PATH":    "/usr/local/go/bin:/usr/bin:/bin",
	}
	mapped, err := mapWSLCEnvironment(input, []string{tools}, []string{work})
	if err != nil {
		t.Fatal(err)
	}
	guest := func(path string) string {
		path = filepath.ToSlash(path)
		return "/mnt/" + strings.ToLower(path[:1]) + path[2:]
	}
	for _, key := range []string{"GOCACHE", "GOPATH", "TMP", "TEMP", "GOROOT"} {
		if mapped[key] != guest(input[key]) {
			t.Errorf("%s mapped to %q", key, mapped[key])
		}
	}
	if mapped["PATH"] != input["PATH"] || input["GOCACHE"] != filepath.Join(work, "not-yet-created") {
		t.Fatal("mapping changed the caller environment or guest PATH")
	}
	if _, err := mapWSLCEnvironment(map[string]string{"TMP": tools}, []string{tools}, []string{work}); err == nil {
		t.Fatal("accepted writable environment path in read-only grant")
	}
	if _, err := mapWSLCEnvironment(map[string]string{"GOCACHE": root}, []string{tools}, []string{work}); err == nil {
		t.Fatal("accepted environment path outside grants")
	}
}

func TestReparsePointInGrant(t *testing.T) {
	dir := filepath.Join(".", "mint-mxc-reparse-"+time.Now().Format("150405.000000000"))
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	dir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := localPath(dir, true); err != nil {
		t.Fatalf("local directory rejected: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if err := localPath(dir, true); err == nil {
		t.Fatal("accepted directory containing a reparse point")
	}
	helper := os.Getenv("MINT_MXC_SMOKE")
	if helper == "" {
		return
	}
	e, err := New(Config{Helper: helper, Backend: "processcontainer"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := e.prepare(policy())
	if err != nil {
		t.Fatal(err)
	}
	req.Operation, req.Path, req.ReadOnly = "probe", filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), []string{dir}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := e.exchange(ctx, req); err == nil || (!strings.Contains(err.Error(), "reparse point") && !strings.Contains(err.Error(), "offline isolation is not certified")) {
		t.Fatalf("helper accepted reparse point: %v", err)
	}
}
