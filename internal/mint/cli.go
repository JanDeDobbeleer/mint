package mint

import (
	"context"
	"errors"
	"io"
)

const help = `mint listens to GitHub issues and pull requests and runs each flow in isolated boundaries.

Usage:
  mint creds add|list|rm [NAME]
  mint app enroll [OPTIONS]
  mint run [OPTIONS]
  mint serve|status [OPTIONS]
  mint validate [--config PATH]

Credentials: 'mint creds --help' manages named credentials in the encrypted vault.
Configuration: see docs/mint.example.yaml.
`

// Run dispatches a command. Mint is a daemon: there is no interactive launch mode.
func Run(ctx context.Context, args []string, _ string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		_, _ = io.WriteString(stderr, help)
		return errors.New("a command is required")
	}
	switch args[0] {
	case "creds":
		return runCreds(args[1:], stdin, stdout, stderr)
	case "run":
		return runFlow(ctx, args[1:], stdin, stdout, stderr)
	case "app":
		return runApp(args[1:], stdin, stdout, stderr)
	case "serve", "status":
		return runServe(ctx, args[1:], args[0] == "status", stdin, stdout, stderr)
	case "validate":
		return runValidate(args[1:], stdout)
	case "help", "-h", "--help":
		_, _ = io.WriteString(stdout, help)
		return nil
	}
	_, _ = io.WriteString(stderr, help)
	return errors.New("unknown command " + args[0])
}
