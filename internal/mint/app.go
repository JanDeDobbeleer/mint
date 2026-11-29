package mint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	daemonconfig "github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/identity"
	"github.com/JanDeDobbeleer/mint/internal/vault"
)

const appHelp = `mint app enroll stores a GitHub App private key in the encrypted vault.

Usage:
  mint app enroll [--config PATH] [--password-stdin]

The version 2 configuration requires github_app.issuer, github_app.installation_id,
and a positive repository_id for each project. These identifiers are not secrets.
Paste the RSA private key at the hidden prompt, ending with its PEM END line.
Keys must be unencrypted PKCS1/PKCS8 RSA private keys of at least 2048 bits.
The master password is entered once, or read from stdin with --password-stdin.
Existing keys are replaced only after confirmation. No configuration is rewritten.
Secret values and private-key contents are never accepted as arguments.

Enrolment validates the key locally; it does not contact GitHub or authenticate
the App installation/permissions. PAT-backed flows remain unchanged.
`

var errAppArgument = errors.New("app enrolment never accepts secret values as arguments; enter the key at the hidden prompt")

func appCommand(args []string, e credsEnv) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		_, _ = fmt.Fprint(e.stderr, appHelp)
		return nil
	}
	if args[0] != "enroll" {
		return errors.New("unknown App command; run 'mint app --help'")
	}
	configPath := daemonconfig.DefaultPath(e.dir)
	passwordStdin, configured := false, false
	for i := 1; i < len(args); i++ {
		option, value, assigned := strings.Cut(args[i], "=")
		switch option {
		case "--help", "-h":
			if assigned {
				return errAppArgument
			}
			_, _ = fmt.Fprint(e.stderr, appHelp)
			return nil
		case "--password-stdin":
			if assigned || passwordStdin {
				return errAppArgument
			}
			passwordStdin = true
		case "--config":
			if configured {
				return errors.New("app configuration can only be specified once")
			}
			if !assigned {
				i++
				if i >= len(args) {
					return errors.New("app enrolment requires a configuration path")
				}
				value = args[i]
			}
			if !filepath.IsAbs(value) || strings.ContainsAny(value, "\x00\r\n") {
				return errors.New("app configuration path must be absolute")
			}
			configPath, configured = value, true
		default:
			return errAppArgument
		}
	}
	data, err := readRunFile(configPath, 1<<20)
	if err != nil {
		return errors.New("cannot read the App configuration")
	}
	cfg, err := daemonconfig.Parse(data, "mint.yaml", daemonconfig.Options{Daemon: true})
	if err != nil {
		return err
	}
	if cfg.GitHubApp == nil {
		return errors.New("app enrolment requires configured github_app identifiers and project repository IDs")
	}
	add := []string{vault.GitHubAppPrivateKey}
	if passwordStdin {
		add = append(add, "--password-stdin")
	}
	if err := e.addChecked(add, func(key core.Secret) error {
		app, err := identity.NewApp(cfg.GitHubApp.Issuer, cfg.GitHubApp.InstallationID, key)
		if err != nil {
			return err
		}
		return app.Close(context.Background())
	}); err != nil {
		return err
	}
	return newTerminalUI(e.stderr).status("+", "App key stored. Installation and permissions have not been authenticated.")
}

func runApp(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	dir, err := configDirectory()
	if err != nil {
		return err
	}
	return appCommand(args, credsEnv{
		prompts: terminalPrompter{stdin: stdin, stderr: stderr},
		stdin:   stdin, stdout: stdout, stderr: stderr, dir: dir,
	})
}
