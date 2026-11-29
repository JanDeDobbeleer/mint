package mint

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"path/filepath"

	daemonconfig "github.com/JanDeDobbeleer/mint/internal/config"
)

func runValidate(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var path string
	flags.StringVar(&path, "config", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return errors.New("usage: mint validate [--config ABSOLUTE_PATH]")
	}
	if path == "" {
		directory, err := configDirectory()
		if err != nil {
			return err
		}
		path = daemonconfig.DefaultPath(directory)
	}
	if !filepath.IsAbs(path) {
		return errors.New("configuration path must be absolute")
	}
	data, err := readRunFile(path, 1<<20)
	if err != nil {
		return err
	}
	cfg, err := daemonconfig.Parse(data, "mint.yaml", daemonconfig.Options{Daemon: true})
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(map[string]any{"valid": true, "version": cfg.Version,
		"projects": len(cfg.Projects), "backend": cfg.Execution.Backend, "app_configured": cfg.GitHubApp != nil})
}
