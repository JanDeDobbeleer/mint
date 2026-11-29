# Implementation plan

Read [design.md](design.md) first (v5, online controllers/offline commands),
[S12](spikes/S12-offline-execution-and-agent-protocol.md), [S11-mxc.md](spikes/S11-mxc.md), and
[research-spikes.md](research-spikes.md) for the status of each spike and the hands-on tests still required. This plan
is written so a fresh session can execute it milestone by milestone. **The hands-on tests in M0 can still change later
milestones; update this file when a decision lands.** Decision D-1 (design 5.5) is closed: Mint's GitHub App is the bypass
actor on `main` and no agent ever holds a GitHub token (Mint always pushes).

## Rules for the executing session

- **Delivery flow.** `daemon` is the long-lived integration branch for all daemon work (it started as a copy of
  `claude/zealous-carson-m2zlqt`; the name `next` is avoided because design 5.5 uses `next` for the nightly branch).
  Branch each milestone (or each reviewable slice of one) from `daemon` as `feat/daemon-<slice>`, open a PR with base
  `daemon`, and stop for review. Never push to `daemon` or `main` directly. Stack a dependent slice on the previous
  slice branch (base = that branch) and retarget it to `daemon` once the earlier PR merges. Merge into `daemon` with a
  merge commit, not squash, so stacked branches stay valid. When the operator says the daemon is ready, a single PR
  `daemon` to `main` ships it; keep `daemon` merged up with `main` meanwhile. Record each milestone's status and any
  deviation in this file in the same PR. Commit with Conventional Commits (CI runs
  commitlint): `feat(core): ...`, `refactor(session): ...`, `docs: ...`, `test: ...`.
- The interactive `mint` command and `mint setup` must keep working and keep their tests green at every commit. Milestone
  1 is behaviour-preserving.
- Checks before every commit (from the README):
  `modernize ./...`, `fieldalignment ./...`, `go test ./...`, `go vet ./...`, `golangci-lint run`, and
  `go build -trimpath -o mint.exe .`. CI also runs on Windows and macOS: no Unix-only code without build tags.
- Go 1.27.4 remains the orchestration language. The MXC runtime adds a narrowly scoped Rust helper using an exactly
  pinned certified public `mxc-sdk` build and committed lockfile, not a rewrite. Copilot Go SDK and A2A Go models are
  justified controller/protocol dependencies, added only when implementing M3c. Avoid other new dependencies; each needs
  a stated reason. `go.yaml.in/yaml/v3` is already indirect and is the expected YAML library.
- Tests use local HTTP servers (`httptest`) and helper subprocesses, never live GitHub or Copilot. Follow the existing
  style in `internal/mint/*_test.go`. Every extension point (Source, Runtime, Agent, Action) gets a reusable
  conformance test.
- Never log, print, or put secrets in errors. Add a test whenever a new type holds a secret.
- Keep repo-owned inputs (`.mint/*`) read from the default branch only (design principle 2).
- Prefer small interfaces defined where they are consumed. No Copilot-specific names outside `internal/agent/copilot`
  and `internal/runtime/hostsandbox` after Milestone 1. MXC-specific policy/SDK details stay in
  `internal/runtime/mxc` and the helper; the helper does not own flows, vault storage, GitHub identity or publishing.

## Where today's code lives (for refactors)

| File | Responsibility | Destination |
|---|---|---|
| `internal/mint/cli.go` | `Run`, `setup`, launch orchestration | stays as CLI wiring; calls new packages |
| `internal/mint/session.go` | `runWithToken`, `childEnvironment`, `checkSandboxCredentials`, `projectConfiguration`, `checkCopilot`, `checkLaunchArgs` | split: env filtering and project-config checks to `internal/runtime/hostsandbox`; Copilot launch/version/policy to `internal/agent/copilot` |
| `internal/mint/sandbox_config.go` | `applySandboxSettings` | `internal/agent/copilot` (policy compiler) |
| `internal/mint/token_store.go`, `master_password.go` | PBKDF2 + AES-GCM store, master password | `internal/vault` (generalized to named credentials) |
| `internal/mint/github.go` | token validation, HTTP client | `internal/source/github` + a shared client |
| `internal/mint/repository.go` | remote parsing, `protectPaths` | `internal/core` + runtime |
| `internal/mint/git-instructions.md` | Copilot session instructions | stays with the Copilot agent package |
| `internal/mint/ui*.go`, `prompt.go` | terminal UI and hidden prompts | unchanged |

## Target package layout

```
main.go
internal/mint/            CLI wiring (setup, interactive launch, run, serve, image, creds, status)
internal/core/            Event, Identity, ThreadRef, Policy, Secret, Outcome, errors
internal/config/          mint.yaml loader, validation, reload
internal/vault/           encrypted named credentials, unlock sources
internal/identity/        GitHub App JWT + installation tokens by role (orchestrator, push, merge); PAT provider for `mint run`
internal/broker/          scoped inert fetch/read/edit tools; role checks; offline execution dispatch
internal/handoff/         A2A canonical models + versioned Mint JSON schemas, validation and routing
internal/flow/            engine, stages, hooks, budgets, state-comment codec (HMAC)
internal/action/          checks, git.push, github.* actions
internal/router/          verification, dedupe, sender->project, triggers
internal/source/          Source interface + github/ (email/, whatsapp/ later), cron/
internal/runtime/         Runtime/boundary interfaces + mxc/, hostsandbox/ (interactive compatibility)
internal/agent/           Agent interface + copilot/ (claude/ later)
internal/environment/     approved descriptor/artifact verification, stage, update, prune; no Docker commands
native/mint-mxc/          small Rust public-SDK helper, versioned private IPC, pinned Cargo.lock
```

---

## M0. Spikes (blocking decisions)

The documentation research is **done** (files in `docs/spikes/`). What remains in M0 is hands-on verification that needs
real tools, listed per spike in the spike files and summarized in [research-spikes.md](research-spikes.md):

- Copilot: S12 Go SDK custom-only tools, role checks, config/hooks/LSP/subagent denial, structured completion
  and resume. S1's launcher/token findings remain useful; its prompt-flag sentinel is not the daemon transport.
- MXC: S11/S12 secret-free Go/executor spike, offline filesystem/networking, resource limits, repeated-command
  persistence, cancellation, cleanup and release-build checks. No provider-auth path in command workloads.
- WSLC: isolated released topology on WSL 3.0.5+, socket/DNS/IPv6/host-loopback denial and check execution.
  No Docker runtime, online custom-proxy feature, gateway image or S3 Docker test gate.
- Protocol: A2A/Mint schema validation, correlation, artifacts, stale/replayed results and cancellation (S12).
- A scratch repo with the GitHub App installed: tests in `S5-S6-S8-github-platform.md` (token narrowing, ETag stability,
  merge and ruleset behaviour, claim race, `next` dry run).
- S7 remains relevant to the existing interactive path; it does not certify MXC or authorize a daemon fallback.
- A read of the Copilot unattended-use terms (and, for confirmation, test T6/T13 on ruleset bypass behaviour).

**Done when**: each hands-on result is recorded in its spike file with a decision, and `design.md` (sections 5.2, 6.1,
7, 15) and this plan are updated. M1/M2 are done; M3's existing compilers remain compatibility code until M3b.
Mint always runs its
own runners; gh-aw and Actions-hosted execution are out of scope.

---

## M1. Extract interfaces without behaviour change

**Status: done.** Deviations from the text below: the environment allowlist lives in `internal/hostenv` (the Copilot adapter
needs it for its own probes, and an agent package must not import a runtime); `AgentInfo`, `RuntimeInfo`, `Command`,
`SessionResult` and `AgentOutcome` live in `internal/core` to avoid an import cycle; `RuntimeInfo` carries the workspace
and inherited environment because the Copilot preflight needs them; `RepoConfigPolicy` already drives the project
settings scan (design 12 planned that for M5); `Agent.ParseResult` fails closed with `errors.ErrUnsupported` until M4;
the policy compiler is still M3. The `--sync-session`, `--session-id`, `--max-ai-credits` and `--output-format` flag
names are checked by an opt-in test against the installed CLI (`MINT_TEST_COPILOT`), not assumed.

**Goal**: introduce `core`, `agent`, `runtime` and move Copilot and Windows-sandbox specifics behind them.

**Tasks**
1. Create `internal/core` with `Policy`, `Identity`, `ThreadRef`, `Event`, `Outcome`, and `Secret`
   (redacting `String`, `GoString`, `Format`, `MarshalJSON`, `MarshalText`, zeroize on `Destroy`).
2. Define `agent.Agent` (with `AgentCaps`, `AgentRequest.SessionID`, `RepoConfigPolicy`) and `runtime.Runtime` (design
   4.2). Implement `agent/copilot` (version check with a recorded tested version, currently 1.0.114; args builder with
   `--sandbox`, `--disable-builtin-mcps`, `--secret-env-vars`, deny-tool flags, instruction injection, policy compile,
   `CredentialEnv`; the builder must also support `-p`, `-s`, `--no-ask-user`, `--no-auto-update`, `--session-id`,
   `--resume=<id>`, `--output-format json`, `--max-ai-credits`, `--allow-tool/--deny-tool/--available-tools/
   --excluded-tools`, `--sync-session=off`, `--model`, and must refuse bare `--resume`/`--continue`) and `runtime/hostsandbox` (env allowlist, isolated `GH_CONFIG_DIR`, project settings checks, MCP
   disablement, process launch with TTY passthrough).
3. Rewire `Run` in `cli.go` to call the interactive path through these packages.
4. Move tests with the code; keep all existing assertions.

**Acceptance**
- `go test ./...` passes with no deleted or weakened assertions; byte-for-byte same child environment and args in the
  existing session tests.
- `grep -ri copilot internal/ --include=*.go -l` lists only `internal/agent/copilot`, `internal/runtime/hostsandbox`,
  tests, and CLI wiring.
- New `Secret` tests: never appears via `fmt` verbs (`%v %+v %#v %s %q`), `json`, `slog`, or error wrapping.

---

## M2. Vault and credentials

**Status: done.** Deviations: the vault root is the config directory itself (not a `vault/` subdirectory), so existing
`master.enc` and `tokens/` files stay valid; named credentials are in `credentials/<name>.enc`. `mint creds list` and `rm`
need no unlock. The per-use HKDF key is `Vault.StateSigningKey` (info `mint:state-hmac:v1`). `github-operator-pat` can be
stored but the interactive launcher still uses per-repository tokens.

**Goal**: named encrypted credentials unlocked once; no secret values in flags.

**Tasks**
1. Generalize `token_store.go` into `internal/vault`: store key in `master.enc`, per-credential files with associated
   data bound to credential name (and repo for repo tokens). Keep the file format backward compatible with existing
   `MINTPAT1` tokens (migration test).
2. Unlock sources: hidden prompt (default), `--password-stdin`. Reject any flag that would carry a secret value.
3. `mint creds add|list|rm <name>` with hidden prompts. `list` shows names and metadata only.
4. Derive an HMAC key from the vault with HKDF for state signing (used in M4).
5. Add a **runtime write path**: atomic re-encryption of one credential file while the vault is unlocked (OAuth
   refresh tokens rotate). Define the credential names in design section 8.

**Acceptance**: existing token-store tests pass unchanged; wrong password never replaces data; `mint creds` prints no
secret; fuzz or table tests for tamper detection (wrong associated data fails).

---

## M3. Operator configuration and policy model

**Status: implemented (pending review).** `docs/mint.example.yaml` is the reference configuration and is loaded by the tests, so
it can not drift from the schema. Deviations: `internal/config` takes the registered adapter and runtime names as
`Options` instead of importing them (principle 5); `Copilot` filesystem policy is refused by `CompilePolicy` because
the path keys are undocumented (express it as tool patterns); `allowLocalNetwork` is emitted only for a known version
at or above `AllowLocalNetworkSince` (`MinimumVersion`, because `mint setup` already relies on it); the Docker compiler
refuses read-only host paths and credentials in v1; the default `copilot` network bundle is UNVERIFIED and operator
overridable. `mint run`, `mint serve`, and `mint validate` load the version 2 configuration; daemon hot reload is not
implemented.

**Goal**: `mint.yaml` with projects, senders, triggers, flows, agent profiles, sandbox profiles; generic `Policy`
compilers.

**Tasks**
1. `internal/config`: strict YAML decode (unknown keys error), validation (references resolve, no secrets, no
   forbidden fields), version field, error messages with paths.
2. Dynamic reload with a validation gate: a bad file keeps the last good config and reports the error.
3. Policy compilers: Copilot (`sandbox.userPolicy`, `injectHosts`, `allowLocalNetwork`) in `agent/copilot`; Docker
   (mounts, tmpfs, limits, allowed hosts for the proxy) stubbed with tests in `runtime/docker`.
4. Reject, at load time, any secret-looking value (high-entropy token patterns, `ghp_`, `github_pat_`, PEM blocks).
5. Config for the new operational rules: `limits` (global, per-project, per-runtime, per-repo), `stall_timeout`, retry
   policy, hooks with timeouts, output policy (`max`, targets, label globs, protected paths), `staged`,
   network bundles (`github`, `go`, `node`, `python`, `copilot`) with `blocked` overriding allowed, profile `fallback`.
6. Copilot policy compiler golden tests cover only the documented keys (`sandbox.enabled`,
   `sandbox.userPolicy.network.allowedHosts/blockedHosts`, `sandbox.credentials.envVars.<NAME>.injectHosts`);
   `allowLocalNetwork` and project-configuration keys are version-gated.

**Acceptance**: golden tests for config decode and compile; reload tests; secret-pattern rejection tests.

---

## M3b. MXC offline execution boundary

**Status: local slice implemented.** S12 records the confined Windows ARM64 WSLC certification.
Other backend profiles, release packaging and CI asset inventory remain unfinished.
M3's reference YAML and existing Copilot/Docker compilers are historical compatibility paths, not MXC configuration.
The daemon must not register the legacy Docker compiler as a backend.
Update that schema and its tested example together when implementing this milestone.

**Goal**: add offline command containment without rewriting Go or changing the interactive launcher.
S12 supersedes S11's online whole-agent/custom-proxy profile.

**Tasks**
1. Run S11's secret-free upstream-executor spike from Go on the target Windows host. Pin the runtime, test request
   validation/probing, argument encoding, streams, exit codes, timeout and descendant cleanup.
   Do not install/update WSL or machine policies as an incidental test step.
2. Extend the generic runtime contract with workspace-bound containment, capability/requirement validation,
   command execution, structured results, cancellation and cleanup. Support ephemeral per-command boundaries
   as well as optional persistent resources; add reusable conformance tests.
3. Extend strict config/policy with concrete backend/toolchain selection, denials, hard-coded offline networking,
   UI restrictions and required resource limits. Reject protected-root overlap, raw MXC JSON and unenforceable
   restrictions. No command network enable/proxy override. Update the reference YAML and decode/compiler tests.
4. Add `native/mint-mxc` with pinned certified public `mxc-sdk`, lockfile, and a versioned bounded private-pipe protocol.
   Keep control frames separate from workload streams. No credentials in the helper or command workload;
   no secret argv, helper environment inheritance, plaintext credential files or request-body logs.
   Serialize SDK process control, drain output concurrently, handle owner EOF and cleanup failures.
5. Add `internal/runtime/mxc`: trusted absolute helper resolution, version handshake, policy compilation/validation,
   workspace/cache grants, command execution, typed launch/timeout/cancel/cleanup results.
   Add a recoverable resource-ownership ledger for non-ephemeral resources without creating a workflow database.
6. Execution request types contain command/argv/cwd/non-secret env, offline policy and owner, not agent/provider
   configuration. No controller home mount. Preserve the interactive Runtime adapter and tests.
7. Certify all external networking disabled: raw sockets, DNS, IPv4/IPv6, host/LAN/metadata and proxy variables.
   No network floor relaxation for dependencies, missing tools or a failed check.
8. Run S11/S12 repeated-command/check and synthetic-secret tests. Reject unenforceable requirements.
   WSLC is deny/deny/deny isolated create-and-run without networkProxy or port mappings.
9. Add helper build/provenance and asset inventory to CI before shipping it. Keep end-user machines free from
   Rust/compiler requirements. Choose and document the routed/non-routed Windows telemetry build.
10. WSLC packaging/version gate: SDK/build identity and matching DLL in the handshake. Released v1.1.0 documents
    isolated networking; no post-release custom-proxy or gateway tar dependency. Probe WSL, never auto-update it.

**Acceptance**: fake-helper conformance/negative tests pass; real S11 tests certify at least the selected
Windows-native command profile; commands/checks execute offline and retain workspace/cache across invocations.
Unsupported policy aborts before workload start; helper failure stops the command.
The interactive launcher keeps its existing environment, args, config/token formats and tests.

---

## M3c. Broker-only agent controllers and structured handoffs

**Prerequisite**: M3 config/core interfaces and the S12 controller spike. Independent of M3b's backend implementation;
integrated execution requires both. **Status: local slice implemented**, including native custom-only controller
probes and canonical A2A validation. Automatic daemon integration remains later work.

**Tasks**
1. Pin the official Copilot Go SDK/runtime pair. Prove empty-mode, explicit custom-only tools, no config discovery,
   hooks, LSPs, plugins or internal/nested execution on create/resume. Unsupported managed hooks reject the profile.
   No prompt-only instructions or built-in-shell fallback. Keep the current interactive adapter unchanged.
2. Add operator-owned binary `network: enabled | disabled` and role capabilities: enabled readers have fetch/read
   but no execute/edit; disabled writers have workspace tools/offline exec but no fetch. Model access is separately
   scoped to the controller. Validate unknown tools, inherited config and fallback escalation.
3. `internal/broker`: role/run-bound inert fetch and read/search/edit handlers with path/revision checks; typed
   authenticated GitHub reads; SSRF/redirect/header/size/budget validation. No shell-based read/search or parsing.
   Bind `mint_exec` to M3b's offline runtime, never host execution or an online broker socket in a command.
4. Isolate controller home/cache/cwd from command workspace, vault and ordinary auth stores. Provider auth goes
   only to the controller; GitHub App credentials stay in Mint. Do not load workspace configuration automatically.
5. `internal/handoff`: official A2A v1.0 canonical models, with versioned per-kind `mint.handoff.v1` JSON Schemas.
   Mint assigns identity/correlation/revision and validates schemas, artifacts, allowed transitions, replay and size.
   Route in process initially; no agent mesh/public server or second workflow database.
6. `mint_finish`/supported structured completion maps A2A status to flow outcomes. No required agent-written
   sentinel, prose parsing or claimed check success. Context/dependency requests yield to Mint's analyst/staging
   stage without granting fetch to a coder.
7. Fakes and conformance tests: analyst execute/edit denial; coder fetch denial; stale/missing/wrong-run artifacts;
   malformed/unknown versions; duplicate IDs; pending tools; cancellation, resume and credential isolation.

**Acceptance**: fake transports prove role and schema enforcement, and a real pinned controller exposes only Mint's
handlers after create/resume. No model-requested commands run on the host. Integrated command tests remain offline.
ACP is an optional future adapter, not a requirement or an assumed shell-redirection guarantee.

---

## M4. Flow engine, PR state, and `mint run`

**Prerequisite**: M3b, M3c and the selected backend's S11/S12 gates. No weaker host-sandbox or built-in-shell fallback.

**Shared GitHub client foundation: implemented.** `internal/githubapi` provides repository-scoped JSON
requests with no inherited proxy or authenticated redirects. GET representations and pagination metadata are
persisted in an AES-GCM cache under operator-owned storage, using the vault's independent
`mint:github-http-cache:v1` derived key. Cache identity includes the URL, repository, token value and generation;
generation counter reuse across App instances cannot reuse another token's representation. Cache contents are
only returned after an authenticated 304, never as an offline or unauthorized fallback. Corrupt, expired or
wrong-key entries trigger an unconditional authenticated read. `no-store` responses discard existing entries.
Requests are serialized per client; writes are spaced by one second and are never automatically retried.
Retry-After/primary-limit cooldowns and per-generation rate metrics are exposed to the future dispatcher.
Local fixtures cover persistence, scope and redirect denial, cache tampering, budgets, write cancellation and
rate limits. Source polling, shared daemon dispatch, cache pruning, App authentication and action-client migration
remain separate slices; no live GitHub behavior is certified by these fixtures.

**Goal**: execute `issue-to-pr` once against a real or fake GitHub using the MXC runtime and a host-side PAT. First
usable end-to-end milestone.

**Tasks**
1. `internal/flow`: stage graph, outcomes, budgets, hooks, retries with bounded loops, cancellation, idempotent stage
   execution. Engine uses only interfaces.
2. State-comment codec: hidden marker plus signed JSON (HMAC from M2) carrying `kid`, run key, `seq`, head SHA. Verify
   author by numeric `user.id` (and `performed_via_github_app.id` if present) and the signature on read. Hard 8 KB state
   budget; large analysis is committed as a file. Property tests for tamper, replay, deletion, and size limits.
3. GitHub client: issues, PRs (draft), comments (create/update), labels, refs (atomic branch create as claim: 201 won,
   422 lost), reviews, check runs and commit statuses. **Conditional requests are a hard requirement**: ETag cache keyed
   by (URL, token generation), persisted; handle secondary limits (403/429, `Retry-After`, serialized writes, concurrency
   well below 100); per-token `X-RateLimit-*` metrics. Extract from `github.go`; keep redirect refusal and validation
   behaviour.
4. Actions: `checks` (run commands in the runtime; feed failures back to the agent), `git.push` (**Mint pushes**: it
   validates the diff for size, protected paths and secrets, then pushes using the `--config-env` header pattern from
   `git-instructions.md`, no token in remote URLs), `github.open-pr` (state comment, trailers), `comment`.
   Add the output-request pipeline (design 5.7): typed requests validated against the output policy, sanitized, secret
   scanned, `staged` mode, optional judge stage; unknown/failed checkers count as unknown, not clean.
   Add input sanitization (design 5.8) with injection fixtures.
5. Workspace manager: clone the PR/default branch into a per-run directory, separate controller home, narrow MXC grants,
   cleanup and ownership recovery. No shared host auth home or repo bootstrap outside the boundary.
6. Prompt rendering: issue and comment text quoted as untrusted data in a fixed template; unit tests that injected
   text cannot close the quote block.
7. `mint run <issue>`: online broker-only Copilot controller plus offline MXC commands. No credentials or controller
   home in WSLC; remount workspace/cache per command. Do not mount parents containing secrets or sibling runs.
8. Completion contract: M3c's validated A2A/Mint result, session ID and checkpoint; map states explicitly.
   Resume the controller independently of commands. Route structured analysis/context/dependency handoffs
   through Mint with provenance and revision checks, not an agent-written sentinel or raw tool-output instructions.
9. Operations (design 5.6): stall detection, retry/backoff with timer replacement, concurrency caps and dispatch order,
   hook semantics, `needs_input` parking with timeout, startup cleanup and workspace path containment.
10. Fakes for tests: fake GitHub (`httptest`, real status codes including 422 and 304), fake controller/structured
    tool transport (results, stalls, missing-session failure), fake offline runtime.

**Acceptance**: with fakes, a full run produces branch, commits with trailers, draft PR, signed state comment; killing
the process mid-stage and re-running resumes from the checkpoint; a tampered state comment is rejected; `checks`
failure feeds output to the agent and stops at `max`.

---

## M5. Docker-free WSLC environments and persistence

**Prerequisite**: M3b's WSLC helper and M3c's brokers. M4 and M5 can proceed independently after both;
the combined Linux-on-Windows flow is accepted only when both pass.

**Goal**: Linux-image command execution through offline MXC WSLC containers, with no credentials or network,
persistent workspace/cache and separately retained online controller sessions. No Docker dependency.
Native Windows MXC work does not depend on this milestone; Linux-on-Windows projects do.

**Tasks**
1. `internal/environment`: read `.mint/environment.yaml` from default branch; descriptor/digest approval records;
   local approved image/rootfs archive first; `mint image stage|update|prune`. Verify architecture, content digest,
   provenance and safe archive handling. No Dockerfile, Docker CLI, daemon/socket or untrusted host build commands.
   Automatic registry staging is a separate slice with correct layers/whiteouts and traversal rejection.
2. Stage/import artifacts before launching deny-egress workloads, including private artifacts obtained by the
   trusted side. Do not loosen workload egress for a cache miss or put registry credentials in workload config.
   Document Docker-free rootfs/environment provisioning and include `/bin/sh` and toolchains, not an agent CLI.
3. WSLC runtime profile in `runtime/mxc`: isolated create-and-run, deny/deny/deny networking, no direct rules,
   networkProxy, port mappings, gateway image or host broker socket.
4. Per-run workspace and writable caches live outside vault/config/controller roots and are individually mounted
   with stable guest paths. Retain one writer and a fixed environment digest. Rootfs state disappears at exit.
   Approved shared caches are read-only; package installs needing persistence use per-run storage or approved artifacts.
5. Verified dependency bundles before execution: fetch/archive validation through trusted broker transport,
   installation scripts/builds only offline. No host package-manager commands, network enable on cache miss or
   provider credentials. Reject requests for external-service tests or use explicit local mocks.
6. Full policy harness on compatible Windows/WSL: raw IP sockets, IPv4/IPv6, UDP/TCP DNS, host-loopback/LAN/metadata
   attempts fail. Command-provided proxy env cannot regain network. Fixtures use controlled responders.
7. Execute repeated commands in fresh containers with the same mounted workspace/cache; resume the separate
   controller session. Run checks under the same effective policy
   in separate one-shot boundaries; temporary server/database processes live within their check invocation.
   Prove persistent files survive but unmounted rootfs edits do not.
8. Cancellation, crash and orphan cleanup for owned workload/store resources, no persistent daemon required.
   Record mounted-workspace performance, VM-level CPU/memory semantics and unsupported required-quota rejection.
   Serialize per image store or use independent worker `storagePath` stores; prewarm each and test exclusivity.
9. Verify controller home/credentials are never mounted, environment inherited or broker endpoints exposed.
   Host-side fetching/import cannot execute a repo hook or package script.

**Acceptance**: real WSLC integration on certified MXC and WSL 3.0.5+ proves no external networking or credentials,
fresh-command persistence/checks and cleanup. Artifact stage/update/prune works
on a Docker-free host. These are release gates for this profile, not claims satisfied by source review alone.

---

## M6. GitHub source, router, App identity, `mint serve`

**Prerequisite**: M4. M5 is additionally required for projects selecting Linux-on-Windows WSLC.

**Status: identity foundation and offline enrolment implemented.** `internal/identity` signs RS256 JWTs using the standard library
and accepts a vault-loaded private key, explicit issuer and installation ID. Installation tokens are narrowed
to one numeric repository ID and a fixed orchestrator/push/merge permission set. Active same-scope operations
share leases; tokens rotate before expiry and are revoked when the last lease finishes. Failed revocations stay
owned for shutdown retries. Token generations support future conditional-request cache keys.
Local HTTP fixtures cover scope expansion, redirects, malformed responses, expiry, concurrent minting,
revocation retries and secret redaction. No live App permissions, bot identity or ruleset bypass is certified.
`mint app enroll` validates optional non-secret `github_app` configuration and unique positive project repository
IDs, reads the RSA key through the existing hidden credential prompts, and stores it in the encrypted vault
without changing configuration. It confirms replacement and refuses weak keys before changing a stored credential.
The command never contacts GitHub; App ownership/installation and endpoint permissions remain unverified.
App keys cannot be selected as controller credentials or as the local flow's PAT.
App authentication/client wiring, source polling, claims, reconciliation and `mint serve` are not implemented.
The PAT-backed local flow and interactive launcher remain unchanged.

**Goal**: the daemon reacts to GitHub activity end to end.

**Tasks**
1. `internal/identity`: GitHub App JWT signing (stdlib), installation tokens narrowed per repo and permission set per role
   (orchestrator, push, merge), `DELETE /installation/token` after use, expiry margin, tolerant token format (no length
   assumptions), an expiry-aware cache; the App private key is loaded from the vault; PAT provider for `mint run`.
   Tests for narrowing (repos and permissions in the request body). Mint's own events are recognised by the App's
   identity. No agent-side GitHub credentials exist by construction (Mint always pushes). Add an enrolment flow for the
   App (private key, App id, installation id) behind the master password.
1a. Approval: use GitHub's native review. An approval counts when the reviewer is in `approvers` and the review's
   `commit_id` equals the current head SHA; changes-requested reviews and approver review comments start `pr-feedback`;
   merges pass the approved head SHA.
2. `source/github`: reconcile through repo-wide `issues/comments?since`, the open-PR list, and the label list, all
   conditional; no per-PR polling; search only for cross-repo discovery within a 30/min budget; emit `Event`s with
   `Verified` set from the authenticated API, including `ci_completed` and `run_failed`; optional webhook receiver later.
3. `internal/router`: dedupe by `Event.ID` (in-memory plus GitHub-side markers), sender→project→trust tier, trigger
   matching, loop prevention (ignore Mint's own events), operator-listed approvers only.
4. Flow `pr-feedback`; the `integration.strategy: merge` watcher (interval tick; collect approved PRs by listed
   approvers on the current head SHA; config validation that a strategy is exclusive and mandatory when enabled);
   `github.request-review`, `github.merge` (match head SHA, require checks,
   honour branch protection).
5. Reconciler: on start and each tick, list open PRs with Mint markers and stage != done, resume them; each tick also
   refreshes running Runs (design 5.6: closed/merged stops and cleans, unlabelled/`mint:stop`/stale approval stops and
   keeps the workspace).
6. `mint serve`: unlock vault once, concurrency caps, graceful shutdown (stop dispatch, checkpoint, kill, revoke
   tokens), structured logs, `mint status`.
7. Budgets and `mint:stop`.

**Acceptance**: with a fake GitHub, issue → PR → changes-requested review → fix → re-review request → approval → merge,
including a daemon restart between every step; stale approval (new push) does not merge; events by the bot itself do not
retrigger; two daemons cannot claim the same issue.

---

## M7. Cron trigger and nightly `next` integration

**Prerequisite**: the S8 dry run (T13) and a protected `main` on a scratch repo with the App as a ruleset bypass actor.

**Tasks**: cron source (timezone aware, in-process scheduler); actions `github.collect-prs` (records PR and head SHA
pairs), `git.integrate` (true merges of head SHAs, resume by recorded `next` tip), `github.open-pr` for `next`,
`wait: checks_green` queried via check runs and combined status including the required-check list (woken by
`ci_completed`), final per-PR head re-check, merge method `merge`, `github.dispatch-workflow` (optional); date-keyed
idempotency; conflict handling per S8.

**Acceptance**: dry run with a fake GitHub and real git repos: three approved PRs, one conflicting → `next` contains two,
conflicting PR gets a comment, a PR pushed after the build is left open and excluded, merge happens only when checks are
green, a second fire the same day is a no-op.

---

## M8. MXC platform certification and `runs-on`

**Tasks**: certify each enabled Windows/Linux/macOS backend against the S11/S12 offline harness; concrete backend and installed
toolchain resolution; operator-only selection from project config and labels; per-backend resource limits and
aggregate concurrency budgets; narrow workspace/cache grants; backend-owned process-tree termination and recoverable
resource cleanup; platform-native CI coverage. WSLC requires M5's certified isolated command profile.
No Docker, experimental, unrestricted-network or interactive-host fallback.
Retain sender trust and plan approval gates independently of containment.

**Acceptance**: unit tests for selection logic (label alone cannot escalate); Windows CI job runs the host runtime tests
for interactive compatibility and the helper protocol tests with fakes. Backend-enabled integration jobs and
documented manual tests prove real filesystem/network denial, timeout, cancellation and recovery (S11/S12).

---

## M9a. Email source (IMAP, read-only first)

**Goal**: prove the source, router, trust, and tracking-issue loop with the lowest-risk external source.

**Tasks**
1. `source/email`: IMAP IDLE plus poll backstop behind an internal wrapper (pin `go-imap/v2` to an exact beta tag);
   `Message-ID` as `Event.ID`; threading via `Message-ID`/`In-Reply-To`/`References`; provider-added mailbox label as
   handled-state through the optional `Acker`.
2. Verification: accept only `dmarc=pass` (aligned) from an `Authentication-Results` header whose `authserv-id` matches
   the configured `trusted_authserv` and that sits in the provider-added block; ignore ARC; map identity on the `From`
   address-spec only. Fixture set of raw `.eml` files with genuine and forged headers.
3. Tracking-issue creation with `mint-source-id:`; dedupe by search; per-sender rate caps; attachments are metadata only.
4. Vault credentials `email-imap-password` or the OAuth trio, with the runtime write path from M2.
5. Then approval-gated replies (drafts the operator approves; `Reply` only after approval).

**Acceptance**: conformance suite passes with a fake mailbox; forged-sender fixtures are dropped; duplicates are
deduped across restarts; hands-on IDLE and `UIDVALIDITY` check against the operator's real provider.

## M9b. WhatsApp relay (later, optional)

Public HTTPS endpoint through `cloudflared` or a buffering relay; `X-Hub-Signature-256` verification on the raw body;
dedupe on `wamid`; 24-hour window handling (`ErrWindowClosed`, approved templates); credentials in the vault. Blocked
on reading Meta's current business terms and the AI-provider policy.

## M9. Extensibility proof

**Tasks**: add an `email` source skeleton and a `claude` agent skeleton, both behind the registries, with the shared
conformance suites and no core changes (any needed core change is a design bug: fix the design). Write
`docs/extending.md`. Optionally a build tag that omits Copilot to prove removability.

**Acceptance**: `go build` and tests pass with the Copilot packages excluded by build tag; the email skeleton passes the
Source conformance tests using a fake mailbox.

---

## M10. Hardening and release

**Tasks**: threat-model tests (prompt-injection fixtures, forged approvals, tampered state, broker/role bypass,
handoff replay/stale results, command network denial, devcontainer
`runArgs` rejection, environment descriptor/digest change requires approval); budget enforcement tests; log redaction test over all
packages; README and `docs/` updates (new commands, config reference, security notes); release pipeline updated to
include the signed/build-matched Rust helper and required native assets per architecture (WSLC DLL and approved
environment artifacts if M5 ships, no gateway tar); verify DLL loading, controller/runtime/protocol provenance,
licenses and SDK/schema pins,
telemetry build and safe updates;
update `SECURITY.md`.

**Acceptance**: all checks green on Windows, macOS, and Linux CI; a documented manual end-to-end walkthrough on
Windows with the certified MXC backend; a Docker-free WSLC walkthrough if M5 ships.

---

## Dependency order

```
M1 ─► M2 ─► M3 ─► M3b (S11/S12 offline MXC gate)
              └─► M3c (S12 controller/broker/A2A gate)
M3b + M3c ─► M4 ─► M6 ─► M7
M3b + M3c ─► M5 (WSLC environment/persistence gate)
M3b + M3c ─► M8 (additional backend certification)
M5 ─► M4 acceptance/M6/M8 for Linux-on-Windows WSLC
M6 ─► M9a ─► M9b ─► M9 ─► M10
```

M1/M2 are done; M3's compiler/config work does not implement split-plane execution.
M3b and M3c are independent runtime/controller slices after M3 and their respective spike gates.
M5 and M4 follow both. M4's Linux-on-Windows acceptance requires M5; native Windows does not.
M7 needs the S8 dry run; M10 includes certification for every shipped daemon backend.

## Implemented local split-plane slice

M3b/M3c contracts are implemented in the Go broker/controller/flow packages, canonical A2A handoffs and the pinned
Rust MXC helper. `mint run` supplies version 2 validation, private byte-copy staging, deterministic offline checks,
bounded context relay/retries, signed nonterminal local resume and trusted draft PR publication. The existing
interactive launcher and version 1 compilers remain compatibility paths, not fallbacks for local flows.

The authenticated daemon uses repository-scoped App credentials, signed GitHub journals, polling,
scheduled integration, native approval gates and explicitly approved local environment assets.
Publication requires successful offline checks on the same workspace snapshot. Local manual checkpoints remain
separate from the daemon's durable journal.

Controller native capability probes pass for online readers and offline-tool coders without model calls.
Protocol, broker, publication and checkpoint integration tests use fakes/local fixtures. The confined Windows ARM64
WSLC profile also passed actual offline command/Go, filesystem, network, IPC and cancellation probes, plus a real
flow/broker Go-check fixture and the `mint run` capability preflight. That result is pinned to its image/DLL hashes,
WSL/kernel and SDK contract. **WSLC execution is currently disabled:** the pinned SDK can report a successful
process wait after container teardown fails without exposing that failure through its warning API.
The [pinned WSLC wait](https://github.com/microsoft/mxc/blob/c66201839d63cae2239db5e92f1f1d6076cf5181/src/mxc-sdk/src/backends/wslc/common/sandbox.rs#L672-L676)
records the teardown failure internally, while its diagnostic does not use the
[warning channel](https://github.com/microsoft/mxc/blob/c66201839d63cae2239db5e92f1f1d6076cf5181/src/mxc-sdk/src/core/mxc_common/logger.rs#L534-L543).
Until that is fixed and re-certified, Mint cannot safely conclude that descendants have stopped or that a workspace is stable.
The Copilot SDK likewise confirms the direct CLI process exit, not the exit of every descendant. Mint therefore
retains controller resources and reports an unverified shutdown after real controller sessions until process-tree
ownership and shutdown are verifiable.
A live App test approved and merged an exact-head PR into a temporary scratch branch.
A separate live analyst/coder run completed its offline checks and published a draft in
[`JanDeDobbeleer/test#3`](https://github.com/JanDeDobbeleer/test/pull/3), without merging it.
These results do not certify other images, Linux or macOS.

Release packaging of the helper, matching DLL, rootfs and third-party notices remains unfinished. The rootfs includes
GPL-licensed Alpine packages, including BusyBox and apk-tools, so redistribution also needs their corresponding source
and build materials. Durable retries, recovery and cleanup also need further verification before release.
Scheduled claims now preserve their original trigger in signed state; older claims without it still require operator
attention if interrupted before their first checkpoint. On Windows, Mint tracks its workspace and controller
directories in a signed local ledger. After verified shutdown it removes them immediately or retries at startup and
every 15 minutes; collectors verify directory identity and use a shared lock. Active entries, unconfirmed shutdowns,
untracked leftovers and entries with changed identities are retained for inspection. Abrupt termination can leave
active entries behind, and a crash before registration can leave an empty untracked directory. Do not automatically
delete these until ownership, process-tree liveness and exclusive cleanup can be verified without relying on directory
names or reusable PIDs. The original `cleanup-ledger` is retained and never swept by the new
`cleanup-ledger-v2`, because it may contain ready records issued before the SDK teardown flaw was identified.
A Windows Job Object alone cannot prove that a WSLC guest has stopped.

## Starting prompt for the implementation session

> You are implementing the Mint daemon in the repository `JanDeDobbeleer/mint`. Work on a branch created from `daemon`
> (the integration branch; it contains the design) and open a pull request with base `daemon` for each milestone or
> slice, following the delivery flow in "Rules for the executing session". Do not push to `daemon`, `main` or any other
> existing branch.
>
> **Read first, in this order:** `docs/design.md` (v5, the source of truth),
> `docs/spikes/S12-offline-execution-and-agent-protocol.md`, `docs/spikes/S11-mxc.md`,
> `docs/implementation-plan.md` (milestones and
> the "Rules for the executing session"), `docs/research-spikes.md` (status of each spike), then the findings in
> `docs/spikes/`. The documentation research is finished: do not redo it, and do not evaluate or adopt GitHub Agentic
> Workflows or a merge queue (Mint always runs its own runners and uses the `merge` / `next-branch` strategies).
>
> **Settled decisions you must not reopen:** GitHub App identity for all roles with per-use installation tokens; Mint
> always pushes and the agent never holds a GitHub credential; approval is GitHub's native review on the current head SHA;
> integration is a per-project strategy (`merge` or `next-branch`) and is the only merge path; GitHub is the durable
> authority for signed run journals, with no run database. Restart uses fresh controllers and signed checkpoints;
> Go keeps the online controller/model connection
> and role-bound read/fetch/edit/finish tools, while every shell/build/test runs in offline MXC through a small Rust helper.
> Analysts can fetch/read but never execute/edit; coders can edit and request offline commands but cannot fetch.
> All credentials/controller homes stay outside commands. No Docker, custom-proxy or gateway requirement.
> Use A2A canonical task/message/artifact models and versioned Mint payloads with in-process routing, not an agent mesh.
> Linux on Windows uses isolated WSLC commands with retained workspace/cache. The interactive sandbox stays unchanged;
> the first source after GitHub is email over IMAP; secrets are never in
> config files or flag values.
>
> **Next implementation slices when authorized:** finish durable retry, recovery and cleanup,
> then package and verify the runtime and its notices. The previously tested Windows ARM64 WSLC profile is gated until
> teardown attestation is fixed and re-certified; other hosts remain gated. App authentication, signed journals,
> routing and native integration gates are implemented.
> M1/M2 are done; do not repeat their extraction. Keep the existing launcher behaviour and assertions.
> Record which requests the actual host can enforce, not just which fields the schema accepts.
>
> **Do not start** production runtime/controller work until the respective spikes pass; do not start M4 until M3b/M3c's
> offline execution and broker-only controller gates pass. Scratch GitHub identity, exact-head merge and a live draft workflow
> have been exercised; M5's WSLC gates apply to Linux-on-Windows projects. Where the design marks
> something `[U]` (unverified), add a test or a version gate instead of assuming it.
>
> **Conventions:** Go 1.27.4; Conventional Commits (CI runs commitlint); before each commit run `modernize ./...`,
> `fieldalignment ./...`, `go test ./...`, `go vet ./...`, `golangci-lint run`, and
> `go build -trimpath -o mint.exe .`; keep Windows, macOS and Linux building (no Unix-only code without build tags); no new
> dependencies without a reason in the commit message; never log or print secrets and add a test for every new
> secret-holding type; tests use `httptest` servers and helper subprocesses, never live GitHub or Copilot. Commit in
> small steps and push the branch when each milestone is done.
