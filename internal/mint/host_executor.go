package mint

import (
	daemonconfig "github.com/JanDeDobbeleer/mint/internal/config"
	rt "github.com/JanDeDobbeleer/mint/internal/runtime"
	"github.com/JanDeDobbeleer/mint/internal/runtime/mxc"
)

// newHostExecutor builds the executor for `runs_on: windows` checks, or returns nil when the configuration has no
// execution.host block. The host container shares the host kernel, so the block must carry an explicit acceptance,
// which configuration validation already requires.
func newHostExecutor(cfg *daemonconfig.Config, helper string) (rt.Executor, error) {
	if cfg.Execution.Host == nil {
		return nil, nil
	}
	executor, err := mxc.New(mxc.Config{
		Helper: helper, Backend: "processcontainer", AcceptHostIsolation: cfg.Execution.Host.AcceptHostIsolation,
	})
	if err != nil {
		return nil, err
	}
	return executor, nil
}
