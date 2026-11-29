package mint

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/broker"
	"github.com/JanDeDobbeleer/mint/internal/cleanup"
	daemonconfig "github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/daemon"
	"github.com/JanDeDobbeleer/mint/internal/environment"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/integration"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/runtime/mxc"
	"github.com/JanDeDobbeleer/mint/internal/secretfilter"
	"github.com/JanDeDobbeleer/mint/internal/source"
	"github.com/JanDeDobbeleer/mint/internal/state"
	"github.com/JanDeDobbeleer/mint/internal/vault"
)

const serveHelp = `mint serve runs authenticated split-plane workflows without Docker.

Usage:
  mint serve --config PATH [--copilot PATH] [--once] [--password-stdin]
  mint status --config PATH [--password-stdin]

The App key and provider credentials stay in Mint/controller storage.
Online readers never execute; workspace commands always use certified offline MXC.
GitHub signed journals are durable authority. Local queues and status are disposable.
Ctrl+C cancels work; the next launch reconstructs signed checkpoints with fresh controllers.
Approved default-branch environment descriptors never certify a new runtime image.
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

func runServe(ctx context.Context, args []string, statusOnly bool, stdin io.Reader, stdout, stderr io.Writer) (returned error) {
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
	digest := sha256.Sum256(data)
	configDigest := hex.EncodeToString(digest[:])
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
	signing, err := store.StateSigningKey()
	if err != nil {
		return err
	}
	defer signing.Destroy()
	cacheKey, err := store.DeriveKey(githubapi.CacheKeyInfo, 32)
	if err != nil {
		return err
	}
	defer cacheKey.Destroy()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return errors.New("cannot allocate daemon lease owner")
	}
	owner := hex.EncodeToString(nonce[:])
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
		principal, err := client.app.Principal(ctx)
		if err != nil {
			return err
		}
		github, err := source.NewGitHub(client.client, project.Repo, project.RepositoryID)
		if err != nil {
			return err
		}
		log, err := journal.New(client.client, strings.TrimPrefix(project.Repo, "github.com/"),
			state.Author{UserID: principal.UserID, AppID: principal.AppID}, signing, owner)
		if err != nil {
			return err
		}
		defer log.Close()
		ids, err := client.app.ApproverIDs(ctx, project.Integration.Approvers)
		if err != nil {
			return err
		}
		gate, err := integration.New(client.client, project, ids)
		if err != nil {
			return err
		}
		bindings[name] = daemon.ProjectBinding{Source: github, Journal: log, API: client.client, Integration: gate,
			FetchCredentials: []broker.FetchCredential{{Host: "api.github.com",
				PathPrefix: "/repos/" + strings.TrimPrefix(project.Repo, "github.com/"), Read: client.Fetch}}}
		providers[name] = github
	}
	if statusOnly {
		records := make(map[string][]journal.Record)
		for project, binding := range bindings {
			list, err := binding.Journal.List(ctx, configDigest)
			if err != nil {
				return fmt.Errorf("read project %s signed journals: %w", project, err)
			}
			for index := range list {
				list[index].Checkpoint = nil
			}
			records[project] = list
		}
		return json.NewEncoder(stdout).Encode(records)
	}
	runner := localAgentRunner{runtimePath: options.copilot, credentials: make(map[string]core.Secret)}
	secrets := []core.Secret{key, signing, cacheKey}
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
	stateRoot := cfg.StateDirectory
	if stateRoot == "" {
		stateRoot = filepath.Join(directory, "runs")
	}
	stateRoot, err = filepath.Abs(stateRoot)
	if err != nil {
		return errors.New("cannot resolve private controller storage")
	}
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		return errors.New("cannot initialize private controller storage")
	}
	var reporting sync.Mutex
	var cleanupManager *cleanup.Manager
	if runtime.GOOS == "windows" {
		cleanupSecret, err := store.DeriveKey("mint:cleanup-ledger:v1", 32)
		if err != nil {
			return err
		}
		defer cleanupSecret.Destroy()
		cleanupKey := []byte(cleanupSecret.Reveal())
		cleanupManager, err = cleanup.New(stateRoot, os.TempDir(), cleanupKey)
		clear(cleanupKey)
		if err != nil {
			return fmt.Errorf("initialize cleanup ledger: %w", err)
		}
		cleanupCtx, stopCleanup := context.WithCancel(ctx)
		cleanupDone := make(chan struct{})
		go func() {
			defer close(cleanupDone)
			ticker := time.NewTicker(15 * time.Minute)
			defer ticker.Stop()
			for {
				if err := cleanupManager.Sweep(); err != nil {
					reporting.Lock()
					_, _ = fmt.Fprintf(stderr, "mint: cleanup: %s\n", secretfilter.Redact(err.Error(), secrets))
					reporting.Unlock()
				}
				select {
				case <-cleanupCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		defer func() {
			stopCleanup()
			<-cleanupDone
			returned = errors.Join(returned, cleanupManager.Close())
		}()
	}
	approvalKey, err := store.DeriveKey(environmentKeyInfo, 32)
	if err != nil {
		return err
	}
	defer approvalKey.Destroy()
	keyBytes := []byte(approvalKey.Reveal())
	images, err := openEnvironmentStore(directory, keyBytes)
	clear(keyBytes)
	if err != nil {
		return err
	}
	defer func() { returned = errors.Join(returned, images.Close()) }()
	denied := []string{directory, stateRoot, options.config}
	if home, err := os.UserHomeDir(); err == nil {
		denied = append(denied, filepath.Join(home, ".copilot"))
	}
	if home := os.Getenv("COPILOT_HOME"); filepath.IsAbs(home) {
		denied = append(denied, home)
	}
	worker, err := daemon.NewWorkflows(daemon.WorkflowOptions{
		Config: cfg, Runner: runner, Executor: executor, Bindings: bindings, Cleanup: cleanupManager,
		Signing: signing, ConfigDigest: configDigest, StateDirectory: stateRoot,
		Owner: owner, Secrets: secrets, DeniedPaths: denied,
		Prepare: func(_ context.Context, _ string, files map[string]source.File, workspace string) error {
			file, exists := files[".mint/environment.yaml"]
			if !exists {
				return errors.New("offline daemon execution requires an approved default-branch environment descriptor")
			}
			descriptor, err := environment.ParseDescriptor(bytes.NewReader(file.Data))
			if err != nil {
				return err
			}
			if descriptor.Architecture != runtime.GOARCH || cfg.Execution.Image != "mint-wslc-offline:"+descriptor.RootfsSHA256 {
				return errors.New("approved environment does not match the independently certified runtime image")
			}
			resolved, err := images.Resolve(descriptor)
			if err != nil {
				return err
			}
			defer func() { _ = resolved.Close() }()
			return stageDependencies(workspace, resolved)
		},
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
	var integrationMu sync.Mutex
	lastIntegration := make(map[string]time.Time)
	var initial []daemon.Job
	for project, binding := range bindings {
		records, err := binding.Journal.List(ctx, configDigest)
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.State.Stage == "done" || record.State.Flow == "integration" {
				continue
			}
			if _, exists := cfg.Flows[record.State.Flow]; !exists {
				return errors.New("durable run refers to an unavailable configured flow")
			}
			job, err := recoveryJob(project, record)
			if err != nil {
				return err
			}
			initial = append(initial, job)
		}
	}
	supervisor, err := daemon.New(daemon.Options{Config: cfg, Worker: worker, Sources: providers, Initial: initial,
		Reconcile: func(ctx context.Context, project string) error {
			settings := cfg.Projects[project].Integration
			binding := bindings[project]
			switch settings.Strategy {
			case "merge":
				integrationMu.Lock()
				last := lastIntegration[project]
				if time.Since(last) < settings.Interval {
					integrationMu.Unlock()
					return nil
				}
				lastIntegration[project] = time.Now()
				integrationMu.Unlock()
				return binding.Integration.Sweep(ctx)
			case "next-branch":
				_, err := binding.Integration.Next(ctx, binding.Journal, configDigest, time.Now())
				return err
			default:
				return nil
			}
		},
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

func recoveryJob(project string, record journal.Record) (daemon.Job, error) {
	key := project + ":" + record.State.Flow + ":" + record.State.Issue
	eventSource := "github"
	if record.State.Issue == "0" {
		eventSource = "cron"
		key = project + ":" + record.State.Flow + ":" + record.State.Run
		if record.State.ScheduledAt != "" {
			key = project + ":" + record.State.Flow + ":" + record.State.ScheduledAt
			if journal.RunKey(key) != record.State.Run {
				return daemon.Job{}, errors.New("scheduled run trigger does not match its signed claim")
			}
		}
	}
	return daemon.Job{Key: key, Run: record.State.Run, Project: project, Flow: record.State.Flow,
		Event: core.Event{ID: "reconcile:" + record.State.Run, Source: eventSource, Verified: true,
			Thread: core.ThreadRef{Source: eventSource, Key: record.State.Issue}}}, nil
}

func stageDependencies(workspace string, resolved *environment.Resolved) error {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return errors.New("cannot open dependency staging workspace")
	}
	defer func() { _ = root.Close() }()
	total := int64(0)
	for _, dependency := range resolved.Descriptor.Dependencies {
		file := resolved.Assets[dependency.SHA256]
		if file == nil {
			return errors.New("approved dependency archive is unavailable")
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return errors.New("cannot rewind approved dependency")
		}
		archive := tar.NewReader(file)
		for {
			header, err := archive.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil || !filepath.IsLocal(filepath.FromSlash(header.Name)) || strings.ContainsAny(header.Name, "\\:\x00") {
				return errors.New("approved dependency archive contains an unsafe path")
			}
			name := filepath.Join(".mint-cache", "dependencies", dependency.Name, filepath.FromSlash(header.Name))
			switch header.Typeflag {
			case tar.TypeDir:
				if err := root.MkdirAll(name, 0o700); err != nil {
					return errors.New("cannot stage dependency directory")
				}
			case tar.TypeReg:
				total += header.Size
				if header.Size < 0 || header.Size > 64<<20 || total > 512<<20 {
					return errors.New("approved dependencies exceed their staging budget")
				}
				if err := root.MkdirAll(filepath.Dir(name), 0o700); err != nil {
					return errors.New("cannot stage dependency directory")
				}
				output, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				if err != nil {
					return errors.New("cannot stage approved dependency")
				}
				_, copyErr := io.CopyN(output, archive, header.Size)
				closeErr := output.Close()
				if copyErr != nil || closeErr != nil {
					return errors.New("cannot persist approved dependency")
				}
			default:
				return errors.New("dependency staging refuses links and special files")
			}
		}
	}
	return nil
}
