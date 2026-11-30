package mint

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/broker"
	daemonconfig "github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/daemon"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/runtime/mxc"
	"github.com/JanDeDobbeleer/mint/internal/secretfilter"
	"github.com/JanDeDobbeleer/mint/internal/source"
	"github.com/JanDeDobbeleer/mint/internal/vault"
)

const serveHelp = `mint serve runs authenticated split-plane workflows without Docker.

Usage:
  mint serve --config PATH [--copilot PATH] [--once] [--password-stdin]

The App key and provider credentials stay in Mint/controller storage.
Online readers never execute; workspace commands always use certified offline MXC.
GitHub signed journals are durable authority. Local queues and status are disposable.
Ctrl+C cancels work; the next launch reconstructs signed checkpoints with fresh controllers.
`

type serveOptions struct {
	config        string
	copilot       string
	once          bool
	passwordStdin bool
}

func parseServeOptions(args []string) (serveOptions, error) {
	var options serveOptions
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&options.config, "config", "", "")
	flags.StringVar(&options.copilot, "copilot", "", "")
	flags.BoolVar(&options.once, "once", false, "")
	flags.BoolVar(&options.passwordStdin, "password-stdin", false, "")
	if flags.Parse(args) != nil || flags.NArg() != 0 ||
		(options.config != "" && !filepath.IsAbs(options.config)) ||
		(options.copilot != "" && !filepath.IsAbs(options.copilot)) {
		return options, errors.New("invalid daemon options; paths must be absolute")
	}
	return options, nil
}

func runServe(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (returned error) {
	for _, argument := range args {
		if argument == "--help" || argument == "-h" {
			_, err := io.WriteString(stdout, serveHelp)
			return err
		}
	}
	options, err := parseServeOptions(args)
	if err != nil {
		return err
	}
	directory, err := configDirectory()
	if err != nil {
		return err
	}
	if options.config == "" {
		options.config = daemonconfig.DefaultPath(directory)
	}
	data, err := readRunFile(options.config, 1<<20)
	if err != nil {
		return err
	}
	cfg, err := daemonconfig.Parse(data, "mint.yaml", daemonconfig.Options{Daemon: true})
	if err != nil {
		return err
	}
	if cfg.GitHubApp == nil {
		return errors.New("daemon operation requires enrolled GitHub App identifiers")
	}
	var password vault.Prompter = passwordPrompter{terminalPrompter{stdin: stdin, stderr: stderr}}
	if options.passwordStdin {
		source := vault.NewStdinPrompter(stdin)
		defer source.Close()
		password = source
	}
	store, err := vault.Unlock(directory, password)
	if err != nil {
		return err
	}
	defer store.Close()
	key, err := store.Get(vault.GitHubAppPrivateKey)
	if err != nil {
		return errors.New("daemon requires an enrolled App private key")
	}
	defer key.Destroy()
	cacheKey, err := store.DeriveKey(githubapi.CacheKeyInfo, 32)
	if err != nil {
		return err
	}
	defer cacheKey.Destroy()
	bindings := make(map[string]daemon.ProjectBinding)
	providers := make(map[string]source.Source)
	for name, project := range cfg.Projects {
		client, err := newRunGitHub(cfg, name, core.Secret{}, key, cacheKey, directory, true)
		if err != nil {
			return err
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			returned = errors.Join(returned, client.Close(cleanup))
		}()
		github, err := source.NewGitHub(client.client, project.Repo, project.RepositoryID)
		if err != nil {
			return err
		}
		bindings[name] = daemon.ProjectBinding{Source: github, API: client.client,
			FetchCredentials: []broker.FetchCredential{{Host: "api.github.com",
				PathPrefix: "/repos/" + strings.TrimPrefix(project.Repo, "github.com/"), Read: client.Fetch}}}
		providers[name] = github
	}
	runner := localAgentRunner{runtimePath: options.copilot, credentials: make(map[string]core.Secret)}
	secrets := []core.Secret{key, cacheKey}
	for name := range cfg.Flows {
		agents, err := flow.AgentNames(cfg, name)
		if err != nil {
			return err
		}
		for _, agent := range agents {
			credentialName := cfg.Agents[agent].Credential
			if _, exists := runner.credentials[credentialName]; exists {
				continue
			}
			if credentialName == "" {
				return errors.New("daemon controller profiles require named provider credentials")
			}
			credential, err := store.Get(credentialName)
			if err != nil {
				return errors.New("daemon provider credential is unavailable")
			}
			defer credential.Destroy()
			runner.credentials[credentialName] = credential
			secrets = append(secrets, credential)
		}
	}
	executor, err := mxc.New(mxc.Config{Helper: cfg.Execution.Helper, Backend: cfg.Execution.Backend,
		Image: cfg.Execution.Image, ImageTar: cfg.Execution.ImageTar, StoragePath: cfg.Execution.StoragePath})
	if err != nil {
		return err
	}
	hostExecutor, err := newHostExecutor(cfg, cfg.Execution.Helper)
	if err != nil {
		return err
	}
	stateRoot := cfg.StateDirectory
	if stateRoot == "" {
		stateRoot = filepath.Join(directory, "runs")
	}
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		return errors.New("cannot initialize private controller storage")
	}
	denied := []string{directory, stateRoot, options.config}
	if home, err := os.UserHomeDir(); err == nil {
		denied = append(denied, filepath.Join(home, ".copilot"))
	}
	if home := os.Getenv("COPILOT_HOME"); filepath.IsAbs(home) {
		denied = append(denied, home)
	}
	worker, err := daemon.NewWorkflows(daemon.WorkflowOptions{
		Config: cfg, Runner: runner, Executor: executor, HostExecutor: hostExecutor, Bindings: bindings,
		StateDirectory: stateRoot, Secrets: secrets, DeniedPaths: denied,
	})
	if err != nil {
		return err
	}
	if options.once {
		for project, provider := range providers {
			batch, err := provider.Poll(ctx)
			if err != nil {
				return err
			}
			for _, event := range batch.Events {
				jobs, err := daemon.Route(cfg, project, event)
				if err != nil {
					return err
				}
				for _, job := range jobs {
					state, err := worker.Run(ctx, job)
					if err != nil {
						return err
					}
					if err := json.NewEncoder(stdout).Encode(map[string]string{"run": job.Key, "state": state}); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	var reporting sync.Mutex
	supervisor, err := daemon.New(daemon.Options{Config: cfg, Worker: worker, Sources: providers,
		Report: func(project string, err error) {
			reporting.Lock()
			defer reporting.Unlock()
			_, _ = fmt.Fprintf(stderr, "mint: %s: %s\n", project, secretfilter.Redact(err.Error(), secrets))
		}})
	if err != nil {
		return err
	}
	return supervisor.Run(ctx)
}
