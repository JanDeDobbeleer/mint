package flow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/runtime/mxc"
)

// TestPrepareStageEndToEndOnTheHost runs a real prepare stage: the helper, the real Go toolchain and the live Go
// module proxy. It then proves the point of the stage by building the same module with no network at all.
// Opt in with MINT_MXC_SMOKE_HOST set to a helper built from this tree; it needs internet access.
func TestPrepareStageEndToEndOnTheHost(t *testing.T) {
	helper := os.Getenv("MINT_MXC_SMOKE_HOST")
	if helper == "" || runtime.GOOS != "windows" {
		t.Skip("opt-in Windows host prepare; set MINT_MXC_SMOKE_HOST to a helper built from this tree (needs internet)")
	}
	host, err := mxc.New(mxc.Config{Helper: helper, Backend: "processcontainer", AcceptHostIsolation: true})
	require.NoError(t, err)

	options := withPrepareStage(t, flowOptions(t), host)
	options.Flow = "prepare-only"
	options.Config.Flows["prepare-only"] = config.Flow{Stages: map[string]config.Stage{"prepare": {Action: "prepare"}}}
	options.Runner = runnerFunc(func(context.Context, AgentRequest) (*a2a.Message, error) {
		return nil, errors.New("agents are not used by this test")
	})
	for name, body := range map[string]string{
		"go.mod":  "module example.test/prep\n\ngo 1.21\n\nrequire github.com/google/uuid v1.6.0\n",
		"main.go": "package main\n\nimport (\n\t\"fmt\"\n\n\t\"github.com/google/uuid\"\n)\n\nfunc main() { fmt.Println(uuid.Nil.String()) }\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(options.Workspace, name), []byte(body), 0o600))
	}
	project := options.Config.Projects[options.Project]
	project.Prepare = []config.Check{
		{Name: "tidy", Command: []string{"go", "mod", "tidy"}},
		{Name: "modules", Command: []string{"go", "mod", "download"}},
	}
	options.Config.Projects[options.Project] = project

	engine, err := New(t.Context(), options)
	require.NoError(t, err)
	result, err := engine.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, a2a.TaskStateCompleted, result.Task.Status.State)

	modules := filepath.Join(options.Workspace, ".mint-cache", "gopath", "pkg", "mod", "github.com", "google")
	require.DirExists(t, modules, "the online prepare filled the module cache inside .mint-cache")
	require.NotContains(t, engine.baseline, ".mint-cache/gopath/pkg/mod/github.com/google/uuid@v1.6.0/uuid.go",
		"the cache is skipped by snapshots, so it can never be published")

	// The same module now builds with no network: the dependency comes only from the prepared cache.
	scratch := t.TempDir()
	for _, dir := range []string{"cache", "gotmp"} {
		require.NoError(t, os.MkdirAll(filepath.Join(scratch, dir), 0o700))
	}
	policy := core.ExecutionPolicy{Network: core.NetworkDisabled}
	policy.Filesystem.ReadOnly = []string{options.Workspace}
	policy.Filesystem.ReadWrite = []string{scratch}
	root := os.Getenv("SystemRoot")
	output, err := host.Exec(t.Context(), rt.ExecRequest{
		Policy: policy,
		Command: core.Command{
			Path: "go", Args: []string{"build", "-o", filepath.Join(scratch, "prep.exe"), "."}, Dir: options.Workspace,
			Env: map[string]string{
				"SystemRoot": root, "WINDIR": root, "LOCALAPPDATA": scratch, "TEMP": scratch, "TMP": scratch,
				"GOENV": "off", "GOTOOLCHAIN": "local", "CGO_ENABLED": "0", "GOFLAGS": "-mod=mod",
				"GOPATH":  filepath.Join(options.Workspace, ".mint-cache", "gopath"),
				"GOCACHE": filepath.Join(scratch, "cache"), "GOTMPDIR": filepath.Join(scratch, "gotmp"),
			},
		},
	})
	require.NoError(t, err)
	require.Zero(t, output.ExitCode, "offline build failed\noutput: %s\nstderr: %s", output.Output, output.Error)
	require.FileExists(t, filepath.Join(scratch, "prep.exe"))
}
