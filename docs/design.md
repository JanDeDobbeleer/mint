# Mint daemon: design

> **Superseded.** This document describes the earlier, larger design: a signed GitHub run journal with leases and
> crash-resume, scheduled and merge-integration flows, staged environment descriptors and an interactive launcher. Those
> were removed. [trimmed-layout.md](trimmed-layout.md) describes what Mint does now. Treat the sections below as
> background and history, not as a description of the current code.


Status: draft v5 with an implemented local split-plane slice (`mint run`, Go controllers, Rust MXC helper,
structured A2A handoffs and trusted draft publication). Backend enablement remains certification-gated;
see [S12](spikes/S12-offline-execution-and-agent-protocol.md) and
[S11-mxc.md](spikes/S11-mxc.md). Full daemon scheduling, App identity, approval and merge remain future milestones. Companion
documents: [research-spikes.md](research-spikes.md) (status of each spike and the hands-on tests still required) and
[implementation-plan.md](implementation-plan.md) (ordered milestones).

Evidence labels used below: **[V]** verified in documentation, **[I]** inferred, **[U]** unverified and needing a
hands-on test (tracked in the spike files). Several documentation hosts were blocked during research, so most facts
come from excerpts or raw repository sources, not full pages.

The explicit local `mint run` command additionally retains signed, configuration/workspace-bound manual checkpoints
for nonterminal nonpublishing flows. Resume restores replay/budget state and starts fresh isolated controllers,
not an ambient SDK session. This is a deliberate local workflow mode, not a replacement for the automatic daemon's
GitHub authority. Its optional draft publisher uses a named fine-grained PAT; the App-token lifecycle below is
still the target for the long-running daemon.

## 1. Purpose

Today `mint` launches an interactive GitHub Copilot CLI session in its local sandbox with a fine-grained PAT scoped to
the current repository. This design extends Mint with a long-running daemon (`mint serve`) that:

1. Listens for work (GitHub issues and PR events now; email next, WhatsApp later; schedules).
2. Maps each piece of work to a **project** and a **flow** (analyze, implement, simplify, verify, publish, review loop,
   merge).
3. Keeps model calls online, but runs **every shell/build/test command inside an offline MXC boundary**.
   Analysts can read/fetch through Mint but cannot execute commands or edit the workspace.
   Coders can edit and request offline commands, but cannot fetch.
   Docker and Docker Desktop are not dependencies or fallbacks.
4. Keeps all credentials outside command boundaries, mints narrowly scoped tokens for trusted actions, and applies
   external writes itself after validating them. Provider authentication and network reads belong to the control plane.
5. Treats GitHub as the only durable workflow state: local workspaces and resource-ownership records are recoverable,
   and the daemon is restartable at any moment.

Mint stays in Go; a small Rust helper embeds MXC's public SDK. This is not a full rewrite.
The interactive `mint` command and `mint setup` keep working unchanged. Mint always runs its own runners; GitHub Actions-hosted
execution and GitHub Agentic Workflows are out of scope.

### Non-goals (for now)

- Running on GitHub Actions or adopting GitHub Agentic Workflows. Mint owns its runners and execution.
- Replacing the interactive launcher.
- Windows containers, Kubernetes, or remote worker fleets (SSH workers).
- Docker runtime/daemon, Docker Desktop, and executing repository Dockerfiles.
- Implementing email, WhatsApp, or Claude adapters in the first milestones. The engine must allow them.
- Hosting a web UI. A read-only status command is enough.

## 2. Principles

1. **Two authorities.** The *repo* describes the environment and the task: optional `.mint/environment.yaml`, `.mint/workflow.md` and
   `.mint/prompts/` (prompts, default check commands). The *operator* owns trust: projects, sender mappings, egress,
   sandbox profiles, runtime/backend choice, approved installed toolchains or image artifacts, merge authority, hooks,
   credential names. Native MXC does not execute repository bootstrap commands on the host.
   A repo can never loosen operator policy.
   Hooks are operator configuration and are never read from the repo.
2. **Read repo-owned files from the default branch, never from an agent's workspace.** Otherwise a session can edit
   `.mint/environment.yaml` and get its own change fetched and run. Changes take effect after merge.
   A changed environment specification or artifact digest needs one-time operator approval.
3. **All inbound content is untrusted data.** Issue bodies, PR comments, emails, chat messages are sanitized and
   quoted into prompts (section 5.8), never treated as instructions. Trust comes from the *verified sender identity*.
4. **Secrets are a type, not a string.** Never in config files, argv or logs. GitHub credentials never enter agent
   environments. Provider authentication belongs only to the controller; commands and the MXC helper receive no
   credentials. Held in memory after a single unlock at daemon start.
5. **The core knows nothing about agents, sources, or runtimes.** It sees interfaces and registries. Each plugin can
   be deleted without touching the core. Copilot specifics live in `internal/agent/copilot` and
   `internal/runtime/hostsandbox` only. MXC specifics live in `internal/runtime/mxc` and the Rust helper.
6. **Fail closed.** Every runtime and agent has a preflight. Any doubt aborts the launch. A checker that errors counts
   as *unknown*, never as clean.
7. **GitHub is the system of record.** No run database. The daemon rebuilds its view from GitHub on every start.
8. **Programmatic work is Mint's, creative work is the agent's.** Tests, lint, push, PR creation, merge decisions are
   deterministic actions run by Mint. The agent never performs external writes (section 5.7).
9. **Idempotent, checkpointed stages.** A crash re-runs the current stage from the last pushed state.
10. **Every extension point ships a conformance test suite** so new sources, agents, and runtimes prove the contract.
11. **Separate reading from execution.** Online controllers expose only Mint-owned tools, not built-in shell,
    hooks, LSPs or arbitrary plugins. Every execution tool delegates to offline MXC. Role permissions are checked
    by Mint on every call; instructions and an agent's own permissions are not the boundary.
    The existing Copilot host-sandbox wrapper remains the interactive path, not the daemon default.
12. **Structured handoffs are data, not authority.** Mint validates versioned A2A payloads, identities,
    artifact references and workspace revisions before routing. Agents cannot grant each other capabilities.

## 3. Decisions log

| Decision | Reason |
|---|---|
| MXC is the offline command backend; select a certified concrete backend, with no silent downgrade | Contains every shell/build/test process and descendant. The online model/controller is separate and has only Mint's tools (S12). |
| Keep Go orchestration; embed the public Rust SDK in a small trusted `mint-mxc` helper | Go can invoke executors or native exports. The C ABI is not stable externally; a helper avoids cgo/ABI coupling and plaintext executor credential files. No complete rewrite is needed. |
| No Docker fallback; isolated WSLC commands with persistent workspace/cache, controller-owned session home | Published v1.1.0 already supports deny/deny/deny isolation. Online custom-proxy networking and its gateway tar are not needed (S12 supersedes that part of S11). |
| Binary agent tool-network option: enabled readers cannot execute/write; disabled writers may request offline execution | Model access stays on the control plane for both roles. Runtime networking is always disabled, not a user-overridable profile. |
| A2A canonical task/message/artifact model, with a versioned Mint JSON payload | Standardizes handoffs without building an agent mesh; Mint routes and authorizes every exchange. ACP is optional client-agent integration, not the handoff protocol (S12). |
| Copilot Go SDK custom-only controller tools, subject to capability certification | Empty mode and explicit tool filters are documented; no production fallback to a CLI with internal shell or startup hooks (S12). |
| **A GitHub App (a personal App installed only on the operator's repos) is the identity for all roles**; installation tokens are minted per use, narrowed to one repo and minimal permissions, and revoked afterwards | Short-lived, per-repo scoped tokens (no PAT expiry to manage, per-run revocation); commits and PRs are authored by the bot, so the operator can use GitHub's native review and Approve, and Mint recognises its own events by identity. The App's private key lives only in the vault. |
| No run store; PR state comment + branch name + commit trailers | The trigger always results in a PR, so GitHub already holds the record. |
| Copilot session ID is chosen by Mint (`--session-id <uuid>`), stored in the state comment before launch; resume is primary, context reconstruction the fallback | Documented flag [V]; removes ID discovery. |
| Credentials never in config; encrypted vault unlocked once; secret values are never accepted as flag values | Flags choose a *source* (prompt, stdin); values in argv leak via process lists and history. |
| Mint owns a typed read/fetch broker, not a command-egress proxy | Analysts receive inert scoped data. Arbitrary authenticated URLs, scripts and host package-manager commands are not read operations. |
| **Mint pushes, the agent never does** (not configurable): the agent commits locally, Mint validates the diff, then pushes with the push credential from the host side | The boundary holds no GitHub credential, including short-lived App tokens. Publishing uses trusted Git configuration without workspace hooks or filters. |
| Environment provisioning stages approved image/rootfs artifacts without Docker | WSLC imports image/rootfs archives. Gateway tars ship with MXC and build without Docker. Toolchain changes require an approved artifact, not arbitrary host bootstrap. |
| No provider MITM, proxy injection or credentials in execution containers | The controller makes model calls; offline commands need only approved environment/dependency artifacts. |
| Flow engine with typed stages (agent / action / wait) | Analyze, implement, simplify, test, publish, review loop, nightly integration share one shape. |
| Integration is a per-project strategy, `merge` (interval watcher) or `next-branch` (nightly), and is the only merge path; the gate is the original PR, with no approver on the `next` PR | Everything flowing into `next` was already approved; the merge account is a `main` bypass actor, safe because no agent holds any GitHub token (D-1 closed). A GitHub merge queue is not used: it is unavailable on personal-account repos. |
| First source after GitHub is email over IMAP, read-only first | No public endpoint, durable mailbox queue, lowest onboarding cost (S9). |

## 4. Architecture

```
Sources ──Event──► Router ──► Flow engine ──► Agent controller ──► Model API
(github, email,    (verify,    (stages, actions,    Mint-owned tools only
 whatsapp, cron)    dedupe,     waits, budgets,      │
                    trust)     output checks)      ├─ analyst: read/fetch broker
                                                   └─ coder: workspace broker + offline MXC
     ▲                                  │
     └──── Responder (comment, reply, draft) ◄────┘

Execution: Go broker ► private IPC ► Rust SDK helper ► offline MXC ► command/check process tree
Linux on Windows: fresh isolated WSLC command; remount workspace/cache, never controller home or credentials
Credential broker: vault ► per-action GitHub token minting ► trusted publish/merge (outside agent boundary)
Network: controller model calls + scoped inert fetches; no command proxy, DNS forwarding or host-loopback access
Handoffs: A2A canonical tasks/messages/artifacts + versioned JSON payload; routed and validated by Mint
Workflow state: GitHub (PR state comment, labels, branches, commit trailers)
Local recoverable resources: workspace/home and ownership ledger; never a second workflow database
```

### 4.1 Domain types (package `internal/core`)

```go
type Event struct {
    ID       string      // globally unique per source; dedupe key (email Message-ID, wamid, GitHub event id)
    Source   string      // "github", "email", "whatsapp", "cron"
    Kind     string      // "issue", "pr_review", "pr_comment", "message", "tick", "ci_completed", "run_failed"
    Sender   Identity    // verified principal
    Verified bool        // signature / dmarc=pass / authenticated GitHub event / delivered by Meta
    Thread   ThreadRef
    Subject  string
    Body     string      // untrusted
    Attrs    map[string]string
}

type Identity struct{ Scheme, ID, Display string } // "github:login", "email:a@b.c", "whatsapp:+32..."
type ThreadRef struct{ Source, Key string }
type Message struct{ Text string; Template string; Attrs map[string]string }

type Policy struct {                     // generic sandbox definition
    Filesystem  FSPolicy                 // readonly, readwrite, denied; protected-root overlap rejected
    Network     NetworkMode              // command runtime: always disabled
    Limits      Limits                   // cpu, memory, pids, wall clock, stall timeout; reject unsupported requirements
}

type Secret struct{ /* zeroizable; String/GoString/Format/MarshalJSON/MarshalText redact */ }
```

Typed errors in core: `ErrWindowClosed` (reply outside a messaging window), `ErrRateLimited{RetryAfter}`,
`ErrUnknownChecker`, among others.

### 4.2 Interfaces

The following interfaces record the initial extraction, not the final split-plane API.

```go
type Source interface {
    Name() string
    Run(ctx context.Context, emit func(Event)) error // owns cursor/polling/webhook
    Reply(ctx context.Context, t ThreadRef, m Message) error // called only after approval
}
type Acker interface { Ack(ctx context.Context, e Event) error } // optional, found by type assertion:
                                                                 // marks the source message handled

type Runtime interface {
    Name() string
    Preflight(ctx context.Context, p Policy, agent AgentInfo) error // may reject an agent (e.g. Claude on host)
    Start(ctx context.Context, spec SessionSpec) (Session, error)
}

type Agent interface {
    Name() string
    Preflight(ctx context.Context, rt RuntimeInfo) error     // version gate, token-type check, effective policy
    Command(req AgentRequest) (AgentCommand, error)          // rebuilds the FULL lockdown every turn
    CredentialEnv() map[string]string                        // credential name -> env var
    Capabilities() AgentCaps
    ParseResult(out SessionResult) (AgentOutcome, error)
    RepoConfigPolicy() RepoConfigPolicy                      // which repo files/keys to reject or neutralize
}
type AgentCaps struct {
    CanResume, ChooseSessionID, StructuredUsage, NeedsInputSignal, HostSandbox bool
    Transport string // "prompt-flag" | "acp"
    CostUnit  string // "ai-credits" | "usd"
}
type AgentRequest struct { Prompt string; Policy Policy; SessionID string; Resume bool; Model string /* ... */ }

type Action interface {
    Name() string
    Do(ctx context.Context, rc *RunContext, with map[string]any) (Outcome, error)
}
```

Registries (`RegisterSource`, `RegisterRuntime`, `RegisterAgent`, `RegisterAction`) populate the engine at startup.
Removing Copilot means deleting two packages and their registration lines.

**Split-plane contract adjustment (M3b/M3c).** The interface above describes the initial extraction, not the final daemon API.
The current `Session.Wait() error` cannot return structured execution/cleanup results or run checks.
Introduce a workspace-bound execution boundary with `Capabilities`, request-aware `Validate`, command `Exec`,
and idempotent `Close`, plus a cancellable process handle returning a `SessionResult`.
Keep controller sessions and role/tool policy separate from command containment. `mint_exec` starts only an offline
command, never an online agent CLI. Add read/edit/fetch/finish handlers bound to the authenticated run, stage and role;
ignore model-supplied claims about identity, network permission or filesystem grants.
Process-scoped backends recreate containment for each command with retained workspace; persistent lifecycle is optional.
Distinguish host paths from guest paths. Preserve the current interactive `Runtime` adapter while migrating daemon
call sites. Exact names are implementation-owned; guarantees and conformance tests are mandatory (S11/S12).

### 4.3 Structured communication between agents

Use A2A v1.0 canonical `Task`, `Message`, `Artifact` and structured `Part.data`, implemented through the official Go
models. Mint is the router: no peer-to-peer agent calls, public discovery server, push-notification mesh or
worker-accessible transport is needed initially. This is canonical data-model use, not full A2A wire-server support.
ACP controls an individual agent and is an optional adapter; it does not replace A2A handoffs or enforce isolation.

Define `mint.handoff.v1` JSON Schema payloads for analysis, context requests, implementation results, review and check
results. Include summary, facts/evidence references, constraints and artifact/check references where applicable.
Mint assigns run/stage/attempt, sender/recipient, message/task/context IDs and workspace revision; returned claims
do not establish authority. Reject unknown fields/versions, oversized payloads, wrong-run or missing references,
stale revisions and replayed IDs. Treat all content as untrusted across roles, including command output.
Map protocol states explicitly to flow outcomes; transport completion alone is not check success or approval.
GitHub remains the durable workflow record; no second authoritative task database.
See [S12](spikes/S12-offline-execution-and-agent-protocol.md) for standard versions, payload example and gates.

## 5. Flows, runs, and stages

- **Trigger**: matches an event (or cron tick) and starts or resumes a Run.
- **Flow**: a named graph of stages.
- **Run**: one execution of a flow, identified by the work-item key (for example `github:owner/repo#123`). The Run
  record is the PR (section 6).
- **Stage kinds**: `agent` (named profile does creative work), `action` (Mint does deterministic work), `wait` (park
  until an event arrives; no process stays alive).
- **Outcomes** select the next edge: `done`, `fail`, `retry`, `needs_input`, `stalled`, custom labels.

### 5.1 Agent profiles

```yaml
agents:
  analyst:    { adapter: copilot, prompt: analyze,        network: enabled,  workspace: readonly,
                tools: [mint_read, mint_fetch, mint_finish] }
  coder:      { adapter: copilot, prompt: implement,      network: disabled, workspace: readwrite,
                tools: [mint_read, mint_edit, mint_exec, mint_finish] }
  simplifier: { adapter: copilot, prompt: simplify,       network: disabled, workspace: readwrite,
                tools: [mint_read, mint_edit, mint_exec, mint_finish] }
  fixer:      { adapter: copilot, prompt: address-review, network: disabled, workspace: readwrite, resume: true,
                tools: [mint_read, mint_edit, mint_exec, mint_finish] }
  reviewer:   { adapter: copilot, prompt: review,         network: enabled, workspace: readonly,
                tools: [mint_read, mint_fetch, mint_finish], fallback: analyst }
```

A profile bundles adapter, model (always explicit), prompt, network/read-write role, offline execution policy, and an optional `fallback`
profile used when the provider returns a rate-limit error after retries. Prompts may come from `.mint/prompts/`
(default branch). Profiles and permissions are operator-owned. A `reviewer` profile may start on the implementer's
retained workspace read-only. The YAML above is proposed schema; migrate the strict loader/example together.
`network: enabled` grants only broker fetches and forbids execution/writes. `disabled` grants no fetch; command
profiles are always disabled. Cloud model access remains on the controller for both roles.
Unknown tools, permission escalation through fallback, hooks, built-in shell/file tools, LSPs, workspace MCPs,
plugins and nested subagents are rejected. A read/search handler must not invoke `rg`, a shell or an interpreter.

### 5.2 Agent completion and checks

The controller returns a schema-validated handoff through `mint_finish` or a supported structured-result API.
Mint owns the A2A task state and maps it to `done`, `needs_input`, `failed`, cancellation or rejection. An analyst
does not need a file-write capability to finish. The former workspace-written `result.json`/free-text CLI parsing
is not the daemon's authority; an optional diagnostic file is written by Mint, not trusted because it exists.
Require a valid payload and successful controller completion with no unresolved tool calls. Missing/malformed results
fail closed. Claimed check success is verified by Mint's check action, never accepted from an agent assertion.

After a `done`, Mint runs the `checks` action (test, lint, build commands) under the same offline execution policy and
workspace. Process-scoped MXC backends create a new contained process for each command. On
failure the output is fed back to the same agent session as a new turn, bounded by `max`. Check commands live in
project config; a repo may provide defaults in `.mint/workflow.yml`, but they only run inside the approved boundary,
never directly on the operator's host.

`needs_input` posts a structured marker comment and parks the Run (`wait`) with a timeout (default 7 days); on expiry
the Run fails with a notice. Agent approval prompts are never forwarded to a human: anything not pre-approved is
denied.

When implementation needs more context/dependencies, it emits a structured scoped request and yields.
Mint routes it to an analyst or approved artifact-staging action, then resumes the coder with validated inert data.
Never fetch URLs from raw command output or enable networking for a command. Prepare verified dependencies before
execution; tests requiring external services need mocks/fixtures or return blocked. Model-visible source/output is
still intentionally sent to the provider: offline commands do not imply complete information-flow isolation.

### 5.3 Flow: issue to PR

```yaml
flows:
  issue-to-pr:
    on: { source: github, kind: issue, label: mint }
    stages:
      analyze:   { agent: analyst,    next: implement }   # optional gate: plan approval
      implement: { agent: coder,      next: simplify }
      simplify:  { agent: simplifier, next: verify }
      verify:    { action: checks, on_fail: { retry: implement, max: 2 }, next: publish }
      publish:   { action: github.open-pr }               # PR carries the state comment
```

Analysis is a validated A2A artifact with a Mint schema. Store a compact checkpoint in the state comment
(or approved artifact when large), and pass its structured content with provenance to later stages as untrusted data.

### 5.4 Flow: PR feedback re-triggers the same Run

```yaml
  pr-feedback:
    on: { source: github, kind: pr_review, state: changes_requested, from: [<operator>], run: existing }
    stages:
      fix:       { agent: fixer, next: verify }
      verify:    { action: checks, on_fail: { retry: fix, max: 2 }, next: push }
      push:      { action: git.push, next: rerequest }
      rerequest: { action: github.request-review, from: [<operator>] }
```

PRs opened by others can start a different flow (an AI review, or nothing) through trigger conditions such as
`author:`. `github.merge` is a flow action and is never agent-requestable.

Approval does not trigger a per-PR merge flow. Merging is owned by the project's **integration strategy** (5.5), which
is the only path by which Mint merges anything.

Guards: approval authority is operator-defined (listed identities, current head SHA; a new push invalidates it);
events authored by Mint's own App identity are ignored; iterations per Run are capped; branch protection stays on.

### 5.5 Integration strategies: `merge` and `next-branch`

Merging is a per-project setting. When a project enables a strategy, **every approved PR goes through it**, and Mint
merges nothing outside it. The gate is always the **original pull request**: approved (see below) on its current head SHA, not a draft,
mergeable, and green. Nothing later in the pipeline asks for another
approver.

```yaml
projects:
  acme-api:
    integration:
      strategy: merge              # merge | next-branch | off
      approvers: [<operator>]      # whose native review approvals count
      where: { draft: false, base: main, not_labeled: hold, checks_green: true }
      # strategy: merge
      interval: 10m                # how often to look for approved PRs
      method: squash
      # strategy: next-branch
      schedule: "0 5 * * *"
      tz: Europe/Brussels
```

**Approval signal.** Approval is GitHub's native review. Because Mint's PRs are authored by the App, the operator can
approve them normally. An approval counts when its reviewer is in `approvers` and its `commit_id` equals the PR's
current head SHA; a new push therefore invalidates it (and the repo should also enable "dismiss stale approvals"). A
"changes requested" review, or a review comment from an approver, starts the `pr-feedback` flow. Merges pass the approved
head SHA, so a push after approval cannot merge.

**`merge`**: on every `interval` tick, collect PRs (any PR, not only Mint's) that satisfy the gate and merge each one
with the merge token, passing the approved head SHA so a push after approval cannot slip through. Ordering is oldest
approval first.

**`next-branch`**: a scheduled flow that collects the same set once, integrates it onto a branch, and merges that
branch:

```yaml
  nightly-next:
    on: { schedule: "0 5 * * *", tz: Europe/Brussels }
    stages:
      collect: { action: github.collect-prs, next: build }          # records (PR, head SHA) pairs
      build:   { action: git.integrate, branch: next, from: main,
                 strategy: sequential-merge, on_conflict: skip-and-comment, next: pr }
      pr:      { action: github.open-pr, head: next, base: main, next: ci }
      ci:      { wait: checks_green, timeout: 90m, on_fail: notify, next: merge }   # woken by ci_completed
      merge:   { action: github.merge, method: merge, recheck_heads: true }
```

- `next` is rebuilt from `main` each night and force-pushed; only Mint's identity should be able to update it.
- **No approver on the `next` PR.** Everything flowing in was already gated at its own PR, so the `next` → `main`
  merge is trusted by construction. The final merge still waits for the required checks on `next` to be green.
- Each source head SHA is merged with a true merge into `next`, and `next` reaches `main` with a **merge commit**
  (not squash or rebase). GitHub counts a PR as merged when its head is reachable from the base, so the source PRs
  flip to merged [V]; squash and rebase do not flip them [V]. Prerequisites: merge commits allowed and no
  linear-history rule on `main`.
- A PR that receives a push after `next` was built does not flip and stays open; the final head re-check
  (`recheck_heads`) excludes it, or aborts and rebuilds if the excluded PR breaks the build.
- Because this merge skips each source PR's own protections, the pre-merge re-verification of approval, head SHA, and
  checks at collect time and again just before the merge is mandatory.
- Conflicting PRs are excluded with a comment. An optional `resolve-conflicts` agent stage is future work.
- Mint does not create releases. Merging to `main` triggers the repo's release workflow (App-token pushes and merges
  do trigger workflows, unlike `GITHUB_TOKEN` [V]); optionally a `github.dispatch-workflow` action.
- The nightly Run is keyed by date (`next-YYYY-MM-DD` marker on its PR), so a double fire is a no-op.

**How `next` reaches a protected `main` (decision D-1, closed).** `main` keeps its protections; Mint's App is listed as a
ruleset **bypass actor on `main`** (Apps are supported bypass actors [V: S5]) and merges the `next` PR as the
orchestrator. This is acceptable because the agent session never holds any GitHub credential (Mint always pushes): only
Mint's own code ever uses the merge token. The remaining risk is a bug in Mint's merge action, which is why the
collect-time and pre-merge re-verification and the audit comment on each merged source PR are mandatory. Test T6/T13
still confirm the ruleset behaviour (bypass visible in the audit log, required checks on `next` enforced).

### 5.6 Operations: scheduling, retries, stalls, reconciliation

- **Concurrency.** `limits.max_concurrent_runs` (global) plus per-project, per-runtime and per-repo caps;
  `windows-sandbox` is capped at 1. Dispatch order: priority label, oldest event, then key. A Run is dispatched only
  if it is not already running or retry-queued in this daemon; the `mint/<key>` branch claim guards other daemons.
- **Stall detection.** Each agent stage has a `stall_timeout` (default 5 min, 0 disables) measured from the last
  agent event or output byte (or stage start). On expiry Mint kills the process tree, records `stalled`, and treats it
  as a retryable failure. Proxy buffering must not mask output (S10). Wall-clock and spend budgets apply in addition.
  Some agents can keep `-p` alive after the final answer; do not assume exit immediately follows the result.
- **Retries.** Failed attempts retry after `min(10s * 2^(attempt-1), 5m)`. A pending retry for a Run is replaced, not
  duplicated. When a retry fires Mint re-reads the work item; if it is closed, unlabelled or merged, the claim is
  released. Rate-limit and 5xx responses honour `Retry-After` first.
- **Reconciliation every tick**, before dispatch: refresh the state of every Run being executed. Closed or merged work
  item: stop the stage and clean the workspace. Label removed, `mint:stop` added, or approval invalidated: stop the
  stage, keep the workspace. A refresh failure leaves running stages untouched and retries next tick.
- **Budgets per Run**: max stages, wall clock, stall timeout, and spend. Spend is computed from the agent's absolute
  cumulative usage, never by summing deltas, and uses an abstract unit with per-agent conversion (Copilot: AI credits
  via `--max-ai-credits`, minimum 30, plus Mint-side turn budgets, because per-run usage is not reliably reported in
  `-p` output [U]; Claude: USD via `--max-budget-usd`).
- **Hooks** (`before_stage`, `after_stage`, `on_fail`, `on_done`, `before_remove`). `before_stage` failure fails the
  attempt; the others are logged and ignored; `after_stage` runs on success, failure, stall, timeout and cancel. Every
  hook has a timeout (default 60 s) and truncated, secret-redacted logs. Hooks never come from the repo.
- **Per-tick preflight.** A failed config reload keeps the last good config and emits an operator-visible error.
  Before each tick Mint re-validates credentials and config; a failure skips dispatch but never reconciliation or stop
  handling.

### 5.7 External effects: typed outputs checked by Mint ("safe outputs")

Agents never perform external writes. Borrowed from gh-aw's design (prior-art review S0), adapted:

- An agent emits typed **output requests** (`comment`, `open-pr`, `reply-draft`, `label`) to a file in the run
  directory. Mint validates each against the project's output policy: type enabled, `max` per Run, target limited to
  the Run's own thread/branch/base, label allow/block globs, length bounds, patch size and **protected paths**
  (`.github/workflows/`, `.mint/`, and operator-listed paths).
- Mint sanitizes each request (neutralize @mentions and closing keywords, URLs outside the allowlist, control
  characters), runs the output checks, and only then applies it with the orchestrator token.
- **Code reaches GitHub only via Mint** (this is not configurable). The agent commits locally; the `git.push`
  action validates the diff (size, protected paths, secret scan) and pushes with the push credential from the host
  side. The container holds no GitHub credential, so `gh` and authenticated `git` do not work inside it; everything the
  agent needs from GitHub (issue text, diff, review comments) is passed in through the prompt. Letting an agent
  push would require short-lived, per-repo minted tokens (for example from a GitHub App) and a new design decision; it is
  out of scope until then.
- **Never agent-requestable:** merge (a flow action) and customer email (an operator-approved draft whose recipients
  are fixed by Mint).
- **Layer 1 (always):** secret scan of patch and outputs against vault values and patterns; protected-path and size
  rules. **Layer 2 (optional):** a no-tools, no-credential judge profile returning `prompt_injection`, `secret_leak`,
  `malicious_patch`, `reasons`. On a hit: comments/PRs get a warning marker and a push becomes a draft PR; merges and
  outbound messages are dropped. A judge that errors counts as *unknown*, not clean. The judge is advisory; branch
  protection and the human gate remain the control.
- **Staged mode.** `staged: true` per project or flow renders every output request as a preview comment/log entry
  without applying it; used for the first runs of a new flow or sender tier.

### 5.8 Input sanitization

Before untrusted text is quoted into a prompt Mint neutralizes @mentions and bot triggers, strips control characters,
converts raw HTML, and caps size (default 0.5 MB and 65k lines). Attachments are metadata only and are never
auto-opened.

## 6. State lives in GitHub

- **Run identity and claim**: branch `mint/<key>` and the PR. Claim by `POST git/refs`: 201 means won, 422 "Reference
  already exists" means lost or resume [I: the 422 text is only third-party-seen; test T11]. Distinguish transient 422s.
- **State comment**: one comment on the PR (not the body, which humans edit) authored by Mint's identity, containing
  `flow`, `stage`, `attempt`, budget counters, issue link, `agent_session`, and `seq`. It is **HMAC-signed**
  (key derived from the vault with HKDF; payload includes `kid`, run key, `seq`, and head SHA). Accept a comment only
  if its author matches by numeric `user.id` (plus `performed_via_github_app.id` when present) *and* the HMAC
  verifies. Replay (lower `seq`) and deletion are handled by reconstructing from branch trailers and failing safe.
  Hard state budget 8 KB (GitHub's comment limit is ~64 KB); large analysis output is committed as a file under
  `.mint/runs/` on the run branch.
- **Checkpoints**: each stage updates the comment and pushes its commits (a commit per stage, e.g.
  `mint(simplify): ...`, with `Mint-Run:` trailers). Agent stages commit at their end; Mint pushes (5.7).
- **Before the first commit** there is no PR: open a draft PR early, or record the claim on the issue (label
  `mint:claimed` plus a signed comment). Analysis output goes into the state comment so it survives crashes.
- **Recovery**: at start and each tick, list open PRs with the Mint marker whose `stage` is not `done` and reconcile.
  Rebuild workspaces by cloning the PR branch. On start, remove workspaces, agent homes and backend resources
  of closed/merged Runs only after matching Mint's ownership records. Workspace names are sanitized to `[A-Za-z0-9._-]`, and the
  workspace path must resolve (after symlink evaluation) under the workspace root before every launch.
- **Cron**: no last-fire record; the date-keyed PR makes double fires harmless.
- **Non-GitHub sources**: the order is *emit → create tracking issue → `Ack` → mark handled*. The source message ID
  (email `Message-ID`, WhatsApp `wamid`) goes into a machine-readable field of the issue body (`mint-source-id:`);
  dedupe is a search for it. WhatsApp cannot be reconciled after downtime, so a buffering relay is advised.
- **API cost**: reconcile with conditional requests: repo-wide `issues/comments?since`, open-PR list, label list; no
  per-PR polling; the search API only for cross-repo discovery (30/min). 304 responses do not count against the primary
  limit [V]. ETags may change with token rotation [U, T4], so the ETag cache is keyed by (URL, token generation).
  Installation floor is 5,000 requests/hour; roughly 27 repos at a 60 s tick would exhaust it if ETags fail. Respect
  secondary limits (100 concurrent, 900 points/min), serialize writes, and honour `Retry-After`.
- **Stages must be idempotent**: a crash re-runs the current stage from the last pushed state.

### 6.1 Agent sessions and resume

Copilot stores sessions under `COPILOT_HOME/session-state/<id>/events.jsonl` [V]; the cache directory is not moved by
`COPILOT_HOME`. For daemon controllers Mint creates/resumes an explicit session through the supported SDK, recording
its ID before the first turn. Reapply role/tool restrictions on every resume; do not choose the most recent session.
The older `--session-id`/`--resume` prompt-flag research remains historical adapter evidence, not the daemon API.

- `COPILOT_HOME` is a deterministic per-run controller directory `<state dir>/runs/<run-key>/agent-home` on the host,
  never mounted into a command boundary; also isolate controller caches and disable remote session sync through
  the certified adapter. `events.jsonl` is a sensitive transcript.
- Never share the operator's normal Copilot home with daemon runs. Mint supplies runtime policy to MXC;
  controller settings do not grant or weaken command containment. Use an isolated controller working directory
  rather than opening the executable workspace with automatic repo configuration discovery.
- Delete a run's agent home when the PR is merged or closed; sweep orphans periodically.
- **Cross-machine resume is not a requirement:** the daemon runs on one Windows machine, so the stored session ID plus
  the local per-run agent home is the resume mechanism for review comments and later turns. No session data is stored
  on GitHub beyond the ID and state.
- If the session is missing locally (for example a wiped disk) or resume exits non-zero [U: behaviour unverified], fall back to a fresh session primed
  with the issue, stored analysis, current diff, and review comments, and note the fallback in the state comment.
- Resumed sessions keep untrusted content the agent read earlier; sandbox, token scope, and gates stay in force.
- Future adapters must rebuild the full broker-only lockdown on every resume. S10's Claude CLI flags alone
  do not certify it for split-plane daemon use.

## 7. Runtimes

### 7.0 MXC runtime (daemon boundary)

See [S12](spikes/S12-offline-execution-and-agent-protocol.md) for the active topology and
[S11](spikes/S11-mxc.md) for reusable SDK/backend evidence, limitations and acceptance
tests. These are design decisions, not a claim that an MXC integration already works.

- `internal/runtime/mxc` is Go. A trusted, version-matched Rust `mint-mxc` helper embeds pinned `mxc-sdk` V1,
  receiving approved command/policy bindings over private inherited pipes, never credentials, secret argv or
  plaintext request files. Separate control traffic from workload streams; bound sizes, deadlines and output.
  Start with a secret-free upstream-executor spike before building the production helper.
- Select concrete backends by operator policy and request-aware capability validation. Initial candidates:
  Windows ProcessContainer with native PSEC, one-shot WSLC on compatible WSL for Linux on Windows,
  Linux Bubblewrap with its network prerequisites, macOS 15+ Seatbelt.
  No unsupported-host fallback to plain execution, unrestricted networking or another trust tier.
  FreeBSD has no documented MXC support.
- MXC contains **every requested command and its descendants**, including build/test scripts. Controllers do not
  run arbitrary shell/file tools themselves; Mint's custom-tool handlers route execution here.
  Keep repo-config rejection, role permissions, sender trust, output validation and Mint-owned publishing.
  The daemon controller adapter is separate from the existing interactive `--sandbox` path.
- Grant approved installed toolchains read-only and each run's workspace/cache/scratch narrowly read/write.
  Deny the vault, ordinary auth stores, sibling runs and control sockets. Reject aliases/descendants that grant
  access below protected denials: Windows BaseContainer can grant a child below a denied parent.
  Do not enable SDK convenience policies that expose the broad user profile or host temp directory.
- All command networking is disabled: no proxy endpoint, network credential injection, host-loopback grant or
  host network socket. Verify DNS/raw sockets/IPv4/IPv6/host reachability cannot bypass it.
  Online reads and model API access are separate control-plane operations (7.3).
- Separate workspace and controller lifetime from contained command lifetime. Retain workspace/cache and the
  separate controller home for resume; recreate native containment or WSLC containers per command/check.
  Keep only a recoverable local ownership ledger for resources,
  never publish bearer session IDs to GitHub, and clean up only resources Mint can prove it owns.
- Require supported CPU/memory/PID enforcement when configured; scheduler concurrency and wall timeout alone
  do not establish those quotas. No raw MXC policy overrides, permissive capture/audit modes, UI/keychain grants,
  experimental backend selection, or repo-controlled helper arguments.
- **WSLC uses isolated create-and-run.** Published v1.1.0 supports deny/deny/deny networking without a proxy.
  The post-release custom-proxy feature is not a requirement. Reject bridged, proxy or direct-egress profiles.
- Native MXC does not build Dockerfiles. Installed toolchain approval and image/archive staging remain separate.
  Pin SDK, lockfile, schema and native assets, package/sign the helper, and choose the Windows telemetry build
  explicitly. Required events on routed builds cannot be disabled with request/consent settings.

### 7.1 Linux on Windows: ephemeral WSLC, persistent workspace

**Version gate [V]:** published MXC v1.1.0 documents isolated WSLC. Pin a certified SDK/runtime build and compatible
`wslcsdk.dll`; WSL 3.0.5+ is required. No custom-proxy main-branch feature or gateway image is required.
Never auto-update a shared host as a launch side effect. Local integration remains [U].

- **Network:** use `network.egress.default: deny`, no direct egress rules, ingress/host-loopback denied,
  no `runtimeConfig.networkProxy` and no port mappings. The workload has only its own loopback interface.
  No host/LAN/internet/DNS access, bridge, relay or controller socket. Loopback for co-located test services
  is local to the command boundary, not Windows host-loopback.
- **Lifetime:** every requested command/check gets a new create-and-run container. Mint keeps per-run workspace
  and approved caches in the state directory, separate from the vault and controller home.
  Remount exactly those command paths with stable guest names each time.
  Controller sessions resume independently of container identity. Waiting for feedback holds no container or VM.
- **Workspace:** use a standalone clone, not a worktree pointing back to another checkout. Mount the individual
  run directories, never their parent, sibling runs, Mint config/vault or ordinary auth homes. WSLC cannot
  mask a denied subtree under a mounted parent; reject such policy rather than silently omit the denial.
  Windows-host mounts are a performance tradeoff to measure, not equivalent to guest-native Docker volumes.
- **Environment:** approved image/rootfs artifacts provide `/bin/sh` and toolchains, not a cloud agent CLI. Keep the digest
  fixed during the run. Changes to container root are discarded; persistent installs/output must use explicitly
  mounted cache/workspace paths or a newly approved artifact. Repo devcontainer run arguments are not consumed.
  A check needing a local server or database starts and stops it within the same invocation; cross-turn services
  are not supported in v1.
- **Credentials:** none enter the workload/helper. Use a reviewed secret-free image environment and explicit
  non-secret command environment; do not inherit the host environment. No controller home, CA/proxy secrets,
  GitHub/provider tokens, registry credentials or auth-bearing IPC endpoints.
- **Environment staging:** replace `.mint/Dockerfile` with a default-branch environment descriptor referencing an
  operator-approved archive or registry artifact by digest. Mint verifies/stages it using registry/archive APIs,
  not `docker build`, `pull`, `save` or `export`. Start with local prebuilt rootfs/image archives; automatic registry
  staging must correctly handle architecture, layers/whiteouts, path traversal and digest verification.
  WSLC cache misses under deny-egress must be prewarmed or imported through `imageTarPath`.
  Dependencies are verified/staged before execution through trusted fetching, without running package-manager
  commands on the host. Install/build scripts run offline; a cache miss yields a structured request, not network access.
- **Stores/concurrency:** a WSLC image store admits only one live session. Mint serializes work per store or uses
  separate operator-sized worker `storagePath` stores, each prewarmed from the same approved artifact.
  Reuse stores after teardown; never delete a shared/system store or update its image while a worker holds it.
- **Limits:** CPU/memory sizing applies to the one-shot WSLC VM. Prove required process-count/other quotas or reject
  them; do not claim Docker's hardening switches have WSLC equivalents without evidence. Keep concurrency and
  aggregate budgets in Mint. Cleanup includes the workload and owned per-run store resources.

### 7.2 Existing interactive host runtime (`windows-sandbox`)

This is today's Copilot sandbox launch and remains the interactive path. It **supports Copilot only**.
Windows-native daemon work uses certified MXC ProcessContainer instead; until that certification passes, the
daemon does not silently use this weaker host path.

- Same preflight as today: sandbox policy check, project-settings checks, env allowlist, isolated `GH_CONFIG_DIR`,
  `--secret-env-vars`, MCP disablement. Preflight reads the *effective* settings (`copilot config`) and fails closed;
  a managed policy such as `sandbox.failIfUnavailable` or `permissions.disableBypassPermissionsMode` can change
  behaviour.
- Existing configuration/compiler support is retained for compatibility; it does not approve this path for daemon
  execution. Future labels may select only operator-approved MXC profiles. A label alone never escalates.
- The host process is not a strong boundary (README). Therefore: trusted senders only, concurrency 1, dedicated per-run
  Copilot home, and a plan/approval gate by default.
- The generic `Policy` compiles into Copilot settings: `sandbox.enabled`, `sandbox.userPolicy.network.allowedHosts` and
  `blockedHosts`, `sandbox.credentials.envVars.<NAME>.injectHosts` [V]. `allowLocalNetwork` (needed on Windows for the
  credential proxy) and the project-configuration key names are not in the official pages read [U]; gate them on the
  installed version. Built-in file tools are not OS-enforced, so combine with `--allow-tool` write patterns. Do not use
  `copilot sandbox ca trust` (OS-global).

### 7.3 Online controller, credential and read brokers

- **Identity: a GitHub App for all roles, no PATs.** A personal GitHub App installed only on the operator's repos. The
  App's private key is in the vault (the only long-lived GitHub secret). Per use, Mint signs a JWT (stdlib) and mints an
  installation token narrowed with `repositories` (one repo) and `permissions` (the role's minimal set); tokens last one
  hour, never exceed the App's own permissions [V], and are revoked after use (`DELETE /installation/token`). Do not
  assume token length or shape (a stateless `ghs_APPID_JWT` format may roll out); redact by exact value. Commits and PRs
  are authored by the App's bot identity, so the operator reviews and approves them natively, and events by that identity
  are Mint's own and ignored. The operator's own PAT remains supported only for `mint run` and the interactive launcher.
- **Three tokens by role** (per-endpoint permission mapping is unverified; confirm with `X-Accepted-GitHub-Permissions`;
  the full matrix is in `spikes/S5-S6-S8-github-platform.md`):
  - *Orchestrator token*: Issues write, Pull requests write, Contents read, Checks read, Commit statuses read. Polling,
    claiming labels, state comments, review requests. Never enters a sandbox.
  - *Push token*: Contents write + Pull requests write, one repo, minted for the `git.push`/`open-pr` actions and never
    given to an agent.
  - *Merge token*: Contents + Pull requests write, one repo, minted at merge time and used within the step, for the
    `merge` strategy per PR and the `next-branch` merge, where the App's bypass on `main` applies (5.5).
  - The agent session holds no GitHub credential. Nothing is granted Administration, Workflows, secrets, or members.
    Rulesets cannot restrict an App to `mint/*` and `next` by actor, so the enforceable controls are: the App's bypass on
    `main` is used only by Mint's merge action, required PR/reviews/checks on `main`, optional restrict-creations/updates
    rulesets on other refs with an operator admin bypass, and no `workflows` permission. Push rulesets (path rules)
    exist only on private/internal repos.
- **Rate limits.** Installation tokens have a 5,000 requests/hour floor per installation [V]; polling cost scales with
  repos. The ETag cache is keyed by (URL, token generation) because ETags may change when a token rotates [U, T4].
- **Controller:** use the supported Go Copilot SDK in empty mode with explicit custom-only tool filters, isolated
  storage, no repo config discovery or arbitrary skills/plugins/MCPs, and deny-default permission callbacks.
  Register only Mint's role-bound handlers. Managed/startup hooks, internal tools, LSP helpers and subagents that
  bypass these handlers invalidate the profile; prove create/resume/compaction behaviour before enabling it.
  An ACP adapter is optional and must prove the same restriction, not merely advertise terminal capabilities.
- **Model authentication:** provider credentials belong to the isolated controller connection/process, never
  to commands or the Rust helper. No GitHub App credential is inherited by the agent runtime. Bound controller
  connectivity to model/auth endpoints; arbitrary model-tool fetches must go through `mint_fetch`.
  This controller is part of the trusted computing base; tool filtering is not a sandbox for a compromised runtime.
- **Read broker:** `mint_fetch` provides bounded inert HTTP(S) data and typed read-only GitHub operations.
  Validate destinations, redirects, scheme, private/loopback/link-local/metadata ranges, headers and request budget.
  Do not execute page JavaScript, macros, code examples, package scripts or shell-based parsers.
  Attach provenance/source IDs, digests and timestamps. Reading can still cause SSRF, URL-based disclosure or
  prompt injection; network-enabled does not mean every read is safe.
- **Workspace broker:** bounded read/search/edit operations validate role, canonical paths, symlinks, protected
  roots and workspace revision. No host shell/LSP is used to implement a read/search, and no tool can reach vault,
  ordinary auth homes, sibling runs or the controller's credential-bearing state.
- **No command proxy:** there is no CONNECT service, MITM CA, runtime credential injection, or mounted broker socket
  for offline workloads. The earlier S4/S11 online-proxy design is historical, not a v1 prerequisite.
- **Information flow:** command output/source snippets return to the online model intentionally.
  Treat them as untrusted data; no automatic fetches from printed URLs or command-produced requests.
  This prevents direct network access by executed code, not all potential leaks through an online model/controller.

## 8. Credentials, vault, and unlock

- Config files contain credential *names* only. Config load rejects secret-looking values (`ghp_`, `github_pat_`, PEM
  blocks, high-entropy strings).
- The vault extends the existing design: random store key in `master.enc` under the master password; separate
  encrypted files per credential (PBKDF2 + AES-GCM with associated data bound to the credential name). The vault root is
  the config directory: `master.enc`, `tokens/` (per-repository tokens, unchanged) and `credentials/<name>.enc`. Named
  credentials: `github-app-private-key` (the App id and installation id are non-secret config), `github-operator-pat`
  (interactive and `mint run` only), `copilot-token`,
  `email-imap-password`, `email-oauth-refresh-token`, `email-oauth-client-secret`, `whatsapp-token`,
  `whatsapp-app-secret`, `whatsapp-verify-token`, `webhook-secret`.
- **The vault needs a runtime write path**: OAuth refresh tokens rotate, so the unlocked daemon must atomically
  re-encrypt a credential file.
- `mint serve` unlocks once and keeps secrets in memory as `Secret`. Unlock sources are flags that choose a *source*:
  hidden prompt (default), `--password-stdin`. A plain `--password=...` flag is rejected. Optionally later: OS credential
  store.
- `mint creds add|list|rm` manages credentials with hidden prompts; `list` shows names only.
- Secrets never reach argv, child env (except via the allowlisted injection path), logs, or error strings: enforced by
  the type and by tests.

## 9. Sources, routing, and trust

```yaml
projects:
  acme-api:
    repo: github.com/me/acme-api
    runs-on: container          # or windows-sandbox
    sandbox: default
    staged: false
    senders:
      - { match: "github:org/maintainers", trust: maintainer }
      - { match: "email:cto@acme.com",     trust: customer }
      - { match: "whatsapp:+32...",        trust: customer }
triggers:
  - { source: github, kind: issue,      label: mint,   project: auto }
  - { source: github, kind: pr_comment, mention: "@mint", project: auto }
  - { source: email,  to: support@me.dev, project: by-sender }
```

- **Router**: verify, dedupe on `Event.ID`, resolve sender → project → trust tier, match a trigger, enqueue. First
  implementation covers GitHub only.
- **Trust tiers map to capabilities.** `maintainer` can have branches pushed (by Mint) to `mint/*`. `customer` gets a
  read-only token and produces a *draft* reply that needs operator approval; the router calls `Reply` only after
  approval. Unknown senders are dropped. Rate caps limit tracking-issue creation per sender.
- **Event vocabulary** for triggers includes `ci_completed` (wakes `wait: checks_green` instead of polling) and
  `run_failed` (drives failure notification through the same flow engine).
- **Verification.**
  - GitHub: authenticated API calls (or signed webhooks).
  - Email: accept only `dmarc=pass` (aligned) in an `Authentication-Results` header whose `authserv-id` matches the
    configured `trusted_authserv` and which sits in the provider-added block; ignore ARC; map identity on the `From`
    address-spec only; `From` alone is spoofable.
  - WhatsApp: verify `X-Hub-Signature-256` on the raw body. `Verified` means "delivered by Meta"; the sender number is
    Meta-asserted. Replies outside the 24-hour window require an approved template (`ErrWindowClosed`).
- **Conversation continuity**: sessions are keyed by `ThreadRef`; follow-ups resume the same Run.
- **First source after GitHub: email over IMAP, read-only first**, then approval-gated replies (IDLE plus a poll
  backstop, `Message-ID` as `Event.ID`, provider-added mailbox label as handled-state; go-imap v2 is beta, so pin it
  behind an internal wrapper). WhatsApp comes later and needs a public HTTPS endpoint (tunnel or buffering relay) and
  has unresolved platform-policy risk for AI providers.

## 10. Configuration layout

| Location | Owner | Contents |
|---|---|---|
| `<config dir>/config.json` | existing | interactive launcher (remote, Copilot path) |
| `<config dir>/mint.yaml` | operator | projects, senders, triggers, flows, agent profiles, sandbox profiles, hooks, budgets, output policy |
| `<config dir>/master.enc`, `tokens/`, `credentials/` | operator | the vault: master key, per-repository tokens, named credentials |
| `<state dir>/runs/<key>/workspace`, `cache` | daemon | independent command roots outside config/vault; mounted separately |
| `<state dir>/runs/<key>/agent-home` | controller | isolated session state; never mounted into command containers |
| repo `.mint/environment.yaml` (optional) | repo | approved toolchain/image artifact descriptor; no host bootstrap commands |
| repo `.mint/workflow.md`, `.mint/prompts/` | repo | prompt templates, default checks |

The state directory must not overlap config/vault, ordinary auth homes or another protected root.
The current strict YAML schema/example is historical compatibility configuration: migrate it together with
validation/tests in M3b/M3c rather than accepting new fields silently.

All repo-owned files are read from the default branch. Operator config is validated on load (unknown keys are
errors). Dynamic reload of operator config and repo prompts is supported with a validation gate (a bad reload keeps the
last good config). A repo prompt changing under a running Run takes effect at the next stage.

## 11. CLI surface

- `mint [copilot args]`, `mint setup`: unchanged.
- `mint run <issue-url|number>`: one-shot Run of `issue-to-pr`; first usable milestone.
- `mint serve`: the daemon (prompts for the master password once).
- `mint image stage|update|prune`: verify/import approved artifacts, refresh only after approval, remove unused owned artifacts.
- `mint creds add|list|rm`.
- `mint status`: lists reconciled Runs from GitHub (and daemon health if running).

## 12. Security model

| Asset | Threat | Controls |
|---|---|---|
| Root credentials (App private key, Copilot token) | exfiltration by agent or repo code | vault + `Secret` type; App secrets/tokens never enter agent env; provider auth only on controller; no credentials in MXC helper/commands; installation tokens narrowed per use and revoked |
| Host filesystem and user profile | execution bypass or escape | broker-only controller tools, role/path/revision checks and offline MXC command-tree containment; no ordinary auth homes or control sockets |
| Repository | malicious push, workflow tampering | Mint validates and pushes; protected paths (`.github/workflows/`, `.mint/`); no `workflows` permission; rulesets; branch protection; merge only through the project's integration strategy, gated at the original PR; the App's `main` bypass is used only by Mint's merge action and no merge token ever enters a session |
| Run state | tampering with the state comment | author check by numeric id + HMAC with `seq` |
| Prompt injection via issues, PRs, email | agent follows attacker instructions | untrusted-data labels through structured handoffs; trust tiers; scoped inert fetches; no command networking/credentials; typed output requests; optional judge; approval-gated external writes |
| Approvals | forged or stale approval triggers merge | operator-listed identities; head-SHA match; ignore Mint's own events; branch protection retained; pre-merge re-verification for `next` |
| Environment artifacts / devcontainer / repo agent config | repo-controlled code execution | default-branch reads; descriptor/digest approval; no host bootstrap; broker-only controller with config discovery/hooks/LSP/plugins disabled; install/build scripts only offline |
| Fetch broker | SSRF, URL disclosure, unsafe content | scoped read APIs, inert bounded responses, redirect/address validation, no arbitrary auth headers or script execution; provenance and redacted logs |
| Agent handoff | forged identity, escalation, replay, stale output | Mint-owned correlation/role/revision, strict versioned schema, bounded data, artifact verification and transition/deduplication checks |
| Cost | runaway loops | per-Run budgets, stall timeout, iteration caps, `mint:stop` |
| Source spoofing | forged email or message | DMARC-pass from the trusted authserv; webhook signatures; sender allowlist |

Residual risks: containment escape and trust in the WSLC guest/host boundary (do not claim stronger isolation than
the certified backend provides), model/controller disclosure of source/output, scoped-fetch exfiltration and prompt injection,
controller and broker compromise,
malicious code pushed to a branch (rulesets, review), unknown Copilot unattended-use terms (section 15).

## 13. Observability and failure handling

- Structured logs per Run key (no secrets). Per-run controller transcript and fetch audit retained until cleanup;
  command logs remain untrusted data, never protocol frames or fetch instructions.
- Failures are reported on the PR/issue (and by an email responder when configured), naming the stage and cause, via the
  `run_failed` event.
- Retries and stalls follow section 5.6. A hung or failing checker, judge, or sink must not take down the daemon and is
  never read as success.
- Graceful shutdown: stop dispatching, let stages checkpoint, terminate owned MXC process trees/containers and
  controller sessions, confirm cleanup, and revoke installation tokens. Host-PID termination alone is insufficient for VM backends.

## 14. Windows specifics

- The primary daemon host is Windows. MXC ProcessContainer requires native PSEC and request-aware probing;
  Windows release names alone do not establish support. Linux-image work uses WSLC create-and-run on WSL 3.0.5+
  with isolated networking and a compatible pinned SDK/runtime. Docker Desktop is neither required nor used.
- Process-tree kill via Job Objects; long-path handling for workspaces.
- Webhook-based sources (WhatsApp, optional GitHub webhooks) need a loopback listener plus a tunnel or relay;
  `cloudflared` as a Windows service is the default, a cloud relay the resilient option.
- The existing `ui_windows.go`, MSIX packaging, and AppInstaller flow stay; the Go daemon ships in Mint, alongside
  its signed Rust helper and the selected backend's required native assets.
- CI already runs Linux, macOS, and Windows.

## 15. Open questions

1. Copilot terms for unattended or multi-user use of a seat, and `COPILOT_GITHUB_TOKEN` licensing. Docs endorse CI and
   headless use with env tokens; the terms text was not reached. A human must read it. Also Anthropic's terms for
   subscription tokens in an unattended service, and WhatsApp AI-provider terms.
2. Offline MXC backend certification, filesystem overlap and resource enforcement (S11/S12), including DNS/socket
   isolation, repeated-command persistence, mounted-workspace performance and environment/dependency staging.
3. Copilot SDK controller capability certification: effective custom-only tools, managed hooks, config discovery,
   resume, completion/cancellation and per-run usage (S12). Unsupported behaviour rejects this adapter.
4. A2A model/schema integration, state mapping, provenance, replay/stale revision handling and recovery (S12).
5. `allowLocalNetwork` and project-configuration key names for the Copilot sandbox on the installed version.
6. ETag stability across token rotation; per-endpoint App permission mapping; who can edit or delete others' comments;
   whether bot-authored PRs need the "approve and run workflows" gate; App bypass behaviour on `main` (spike S5, tests
   T1 to T17).
7. Gmail/Graph backend choice if the operator's mailbox lacks IMAP; Meta business-verification requirements and
   pricing; Graph subscription lifetimes.
8. "Update" scope: this design treats it as session-image refresh; Mint's own binary already updates via AppInstaller.
9. `go.yaml.in/yaml/v3` (already an indirect dependency) for `mint.yaml`.
10. Helper IPC/cleanup implementation, exact native toolchain grants and command encoding, provider authentication
    without exposing it to commands, and chosen MXC telemetry/distribution build (S11/S12).
    Isolated WSLC still needs local end-to-end certification on a compatible host, not a language rewrite.

## 16. Prior art and what we borrow

- **OpenAI Symphony spec** and the **Itervox** Go implementation: poll, per-issue workspace, reconcile, retry,
  stall detection, hook semantics, event vocabulary. Itervox runs Claude Code and Codex, skips permissions in
  high-trust setups, and does not manage scoped credentials; inspiration only.
- **GitHub Agentic Workflows (gh-aw)**: **not adopted**; Mint always runs its own runners. Borrowed: safe outputs
  (typed requests validated and applied by a separate trusted step), protected-path rules, optional threat-detection
  judge, network allowlist ergonomics, per-run egress log. Parts of gh-aw's docs were unreachable (S0), so its
  protected-files rules and agent-side emission mechanism are unverified.
- **GitHub Copilot coding agent**, **Claude Code GitHub Action**, **Open SWE**, **Composio Agent Orchestrator**,
  **Baton**: issue-to-PR automation of varying scope; none combine Copilot CLI, Windows-native sandbox sessions, scoped
  credential injection, multi-source triggers, and this flow model.

## 17. Research index

| Spike | File | Status |
|---|---|---|
| S0 prior art | [S0-prior-art.md](spikes/S0-prior-art.md) | documentation done; gh-aw second pass blocked by host |
| S1/S2 Copilot CLI, ACP | [S1-S2-copilot-cli.md](spikes/S1-S2-copilot-cli.md) | launcher/session evidence; daemon transport/completion superseded by S12 |
| S3/S4 historical Docker and proxy | [S3-S4-docker-and-proxy.md](spikes/S3-S4-docker-and-proxy.md) | Docker and command-proxy design superseded; not a daemon release gate |
| S5/S6/S8 GitHub platform | [S5-S6-S8-github-platform.md](spikes/S5-S6-S8-github-platform.md) | documentation done; T1 to T17 pending |
| S9 sources | [S9-sources.md](spikes/S9-sources.md) | documentation done; hands-on pending |
| S10 Claude adapter | [S10-claude-adapter.md](spikes/S10-claude-adapter.md) | documentation done; hands-on pending |
| S7 Windows host sandbox | (none) | hands-on only |
| S11 MXC and Go integration | [S11-mxc.md](spikes/S11-mxc.md) | Go/Rust helper and backend evidence; online whole-agent topology superseded by S12 |
| S12 offline execution and agent protocol | [S12-offline-execution-and-agent-protocol.md](spikes/S12-offline-execution-and-agent-protocol.md) | split-plane design; A2A and Copilot Go SDK source evidence; controller/runtime/protocol certification pending |
