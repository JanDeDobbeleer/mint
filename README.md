<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/mint-logo-dark.svg">
    <img src="assets/mint-logo.svg" alt="Mint" width="200">
  </picture>
</p>

# mint

Mint listens to GitHub issues and pull requests and, when you label one, runs the matching flow in isolated
boundaries: an analysis, or a predefined sequence of stages. It reports on the thread and opens a draft pull request.
Nothing more.

```powershell
mint serve --config C:\mint\mint.yaml
```

## How a run works

1. **Trigger.** Mint polls your repositories. A flow starts when an issue or pull request carries the flow's trigger
   label, from a sender you listed in `senders`.
2. **Claim.** Mint removes the trigger label and posts one status comment. The label is the claim: later events for the
   thread no longer match, so Mint never needs a local database. If a run is interrupted, **re-apply the label to start
   again**. A run in flight is not resumed after a restart. The labels `mint:stop` and `mint:hold` cancel a run.
3. **Stages.** A flow is a graph of stages: `agent` stages (an online read-only analyst, then an offline coder that can
   edit files and request commands), the built-in `prepare` and `checks` actions, and a trusted publish action.
4. **Report.** Mint edits its status comment with the result: the draft pull request link, or a redacted error. It never
   merges.

Example configuration: [docs/mint.example.yaml](docs/mint.example.yaml). Check yours with `mint validate`.

## Isolation

- The **analyst** is online but read-only and can only read, fetch inert text and finish. The **coder** works offline
  and cannot fetch. Agents exchange validated, structured handoffs (A2A), never free-form messages.
- Commands run in confined **WSLC** containers with no network, through a small Rust helper embedding MXC. Docker is not
  used. An agent never holds a GitHub token: Mint validates the checked workspace and pushes it to a `mint/<run>` branch
  itself, then opens a draft pull request.
- **`prepare`** runs operator-authored commands, such as `go mod download`, online before the offline stages, so
  dependencies are fetched once. Only internet egress is allowed; your private network and host loopback stay blocked.
- **`checks`** run deterministic commands after an agent stage. A check with `runs_on: windows` runs on the host in an
  MXC process container over a read-only workspace.
- The host process container shares the host kernel and cannot prove it denies every device path, so `prepare` and
  Windows checks require `execution.host.accept_host_isolation: true` and maintainer-only senders. See
  [docs/trimmed-layout.md](docs/trimmed-layout.md) for what was measured and what is accepted.

## Requirements

- Windows 11 ARM64 is the certified host. The certified Linux image runs on WSL 3.0.5 or later.
- A GitHub App installed on the repositories, and a Copilot-capable credential for the controllers.

Only GitHub.com is supported.

## Install

On Windows, install the matching `.appinstaller` file from the latest
[GitHub release](https://github.com/JanDeDobbeleer/gh-mint/releases) for automatic updates. You can also install
the signed MSIX package directly:

```powershell
Add-AppxPackage .\mint-windows-amd64.msix
mint --help
```

The package installs the `mint.exe` command alias. Choose the file matching your processor architecture.
On macOS, Linux, and FreeBSD, download the matching standalone binary from the same release and place it on `PATH`.
The WSLC and host backends run on Windows only.

## Set up

```powershell
cargo build --locked --features wslc --manifest-path native\mint-mxc\Cargo.toml
mint creds add copilot-token
mint app enroll --config C:\mint\mint.yaml
mint validate --config C:\mint\mint.yaml
mint serve --config C:\mint\mint.yaml
```

Stage the certified confined rootfs using the [native helper instructions](native/mint-mxc/README.md), keep the
matching `wslcsdk.dll` beside `mint-mxc.exe`, and create the configured private image-storage directory first. The
certified profile pins its image and DLL hashes, SDK contract, WSL 3.0.5 and kernel 6.18.58.1-1; a different image, DLL
or runtime needs certification rather than a silent downgrade.

`mint run` runs one flow locally against a prepared workspace, which is useful for a capability preflight (`--preflight`)
before serving. `mint serve --once` polls once and runs what it finds.

### GitHub App enrolment

Configure `github_app.issuer` (App client ID or application ID) and `github_app.installation_id` in the YAML. Each
project also needs a positive, unique `repository_id`. These are public identifiers; the private key never appears in
YAML, flags or arguments.

```powershell
mint app enroll --config C:\mint\mint.yaml
```

Paste the RSA PEM key at the hidden prompt. Enrolment accepts unencrypted PKCS1/PKCS8 keys of at least 2048 bits, stores
`github-app-private-key` in the encrypted vault, and asks before replacing an existing key. It never rewrites
configuration or contacts GitHub. `--password-stdin` reads only the master password from stdin.

## Credentials

Mint keeps named credentials in an encrypted store under one master password:

```powershell
mint creds add copilot-token
mint creds add webhook-secret --password-stdin   # master password from the first line of standard input
mint creds list
mint creds rm webhook-secret
```

Values are typed at a hidden prompt and are never accepted as flags or arguments, which would leak into process lists
and shell history; Mint rejects such options without echoing them. `--password-stdin` only supplies the master
password. `mint creds list` shows names and last-changed times, never values, and needs no password. Each credential
file is bound to its name, so copying one file over another fails to decrypt. `mint creds --help` lists the supported
names. The daemon reads the GitHub App key and the controller credentials from this store.

## Development

Use Go 1.27.4 or later. Install the pinned analysis tools:

```powershell
go install golang.org/x/tools/go/analysis/passes/modernize/cmd/modernize@v0.52.0 golang.org/x/tools/go/analysis/passes/fieldalignment/cmd/fieldalignment@v0.52.0
```

Run the checks:

```powershell
pwsh -NoProfile -File .\.github\scripts\test-release-version.ps1
modernize ./...
fieldalignment ./...
go test ./...
go vet ./...
golangci-lint run
go build -trimpath -o mint.exe .
```

Tests use local HTTP servers and helper subprocesses. They verify repository-token validation and encryption,
redirect refusal, argument/environment forwarding, configuration-directory guardrails, and exit-status propagation
without live GitHub credentials.

CI checks Windows, Linux, and macOS. Every push to protected `main` automatically builds standalone macOS, Linux, and FreeBSD
binaries, architecture-specific Windows MSIX packages, and matching AppInstaller manifests. Windows executables
and MSIX packages are Authenticode signed with Azure Artifact Signing using the existing release signing setup.
Signatures must be valid and timestamped before publication. Other platform binaries are not Authenticode signed.
GitHub build provenance attestations cover the final release assets.

Before merging a release workflow change, configure the `AZURE_TENANT_ID`, `AZURE_CLIENT_ID`, and `AZURE_CLIENT_SECRET`
secrets in the protected GitHub `release` environment using the existing oh-my-posh signing identity. Remove any
repository-level copies: otherwise a different workflow could bypass the environment's approval gate.
That identity needs the Artifact Signing Certificate Profile Signer role for the configured profile in the signing account at
`https://weu.codesigning.azure.net`. Missing credentials or failed signing abort the release; unsigned Windows
executables or MSIX packages are never published as a fallback. The MSIX publisher in its manifest is
`CN=Jan Joris De Dobbeleer, O=Jan Joris De Dobbeleer, L=Diest, C=BE`.

Keep the `release` environment restricted to the `main` branch so workflows running from other branches or tags
cannot access signing credentials. Main's required pull request checks are the release gate; the release workflow
does not rerun tests. Conventional commits determine the next version: breaking changes increase the major version,
features increase the minor version, and other changes increase the patch version.
Version calculation uses the repository's PowerShell script, not a third-party action. It selects the highest
reachable stable `vMAJOR.MINOR.PATCH` tag, ignores prerelease and noncanonical tags, and reuses a tag already on the
current commit. A repository without a stable tag starts at `v0.1.0`. Complete Git history is required.

Versioning and build/sign jobs have only `contents: read`, and checkouts never retain Git credentials. A separate
publication job receives signed binaries by immutable artifact ID; it alone has repository-write, OIDC, and attestation
permissions, and it has no Azure credentials or source checkout. Release tags are created for the exact merged commit.
Release tags are created automatically; only administrators may update or delete them. Tag pushes do not trigger
release jobs. Repository administrators remain trusted to manage these controls.

Workflow actions are pinned to commit SHAs.

Use [Conventional Commits](https://www.conventionalcommits.org/) for commit messages, for example
`feat: add a launcher option` or `fix(config): validate the remote`. CI checks every commit in pull requests
and pushes to `main`, not pull request titles.

## License

MIT.
