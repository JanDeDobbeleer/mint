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

func TestNativeOfflineGate(t *testing.T) {
	helper := os.Getenv("MINT_MXC_SMOKE")
	if helper == "" {
		t.Skip("set MINT_MXC_SMOKE to an absolute helper path")
	}
	e, err := New(Config{Helper: helper, Backend: "processcontainer"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := e.Preflight(ctx, policy()); err == nil || !strings.Contains(err.Error(), "offline isolation is not certified") {
		t.Fatalf("preflight did not reject uncertified PSEC: %v", err)
	}
	command := core.Command{Path: filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), Args: []string{"/c", "exit", "42"}}
	if _, err := e.Exec(ctx, runtime.ExecRequest{Command: command, Policy: policy()}); err == nil || !strings.Contains(err.Error(), "offline isolation is not certified") {
		t.Fatalf("execution did not reject uncertified PSEC: %v", err)
	}
	for _, backend := range []string{"processcontainer", "wslc", "bubblewrap", "seatbelt"} {
		req := request{Version: protocolVersion, Operation: "exec", Backend: backend, Path: command.Path,
			Args: []string{}, Env: map[string]string{}, ReadOnly: []string{}, ReadWrite: []string{}, Denied: []string{}, Input: []byte{}}
		if _, err := e.exchange(ctx, req); err == nil || !strings.Contains(err.Error(), "offline isolation is not certified") {
			t.Errorf("%s helper did not reject before startup: %v", backend, err)
		}
	}
}
