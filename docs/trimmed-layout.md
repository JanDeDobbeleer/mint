# Trimmed target layout (proposal)

Status: **decisions settled. Windows checks run on the host in an MXC ProcessContainer (maintainer-gated); the helper opt-in, host tool resolution, the named-pipe measurement and `runs_on` are implemented and verified. The prepare stage is implemented and verified. Four of the seven deletions are done; `journal`, `integration` and `schedule` wait on a durability decision.**

## Scope

Mint does three things:

1. **Listen** to GitHub issues and pull requests.
2. **Route** an event to the right flow: an analysis, or a predefined sequence of stages.
3. **Run** each stage in an isolated boundary of the right type (Linux or Windows), then report back on GitHub.

Kept on purpose: the **split plane** (online read-only analyst, offline implementer), **A2A structured handoffs**, the **broker**, **MXC/WSLC** for Linux work, and **MXC ProcessContainer** for Windows checks.

Out of scope: schedules/cron triggers, durable crash replay, signed journals, orphan-cleanup ledgers, interactive launch, Docker, staged-environment machinery.

Line counts below are non-test Go, measured on `feat/daemon-core` before the cleanup revert. Keep/cut calls are based on package names and import graph; **I have not read every package**, so each cut needs a quick read before deletion.

## Flow

```
GitHub issue/PR event
  -> source/github        poll (ETag) or webhook; verify sender
  -> daemon/router        sender trust + project + flow match (flows read from default branch only)
  -> flow engine          stage 1 -> stage 2 -> ... ; each stage has a runtime profile
       analyst stage      online controller, read-only workspace, broker tools only, emits A2A handoff
       implement stage    offline controller, read/write workspace, broker tools -> Executor
       check stage        Executor runs predefined commands
  -> actions              push branch / open PR / comment (Mint holds the token, never an agent)
  -> report               one status comment, updated in place; resume marker inside it
```

The controller (Copilot SDK process) runs on the host with only broker tools. The boundary runs **commands**, not the agent. So the runtime question is "where do the commands run", which is already the `runtime.Executor` seam.

## Package decisions

| Package | LOC | Decision | Why |
|---|---|---|---|
| `core` | 311 | KEEP | Types shared by everything. |
| `strictjson`, `secretfilter`, `hostenv` | 143 | KEEP | Tiny, security-relevant. |
| `handoff` | 702 | KEEP | A2A models and schema validation. |
| `broker` | 883 | KEEP | Scoped tools, role checks, dispatch to Executor. |
| `agent` + `agent/copilot` | 1225 | KEEP | Controller adapter. |
| `githubapi` | 679 | KEEP | HTTP client. |
| `identity` | 576 | KEEP, trim | GitHub App role tokens. Drop the PAT provider. |
| `source` | 419 | KEEP | The listener. |
| `runtime/mxc` + `native/mint-mxc` | 766 + Rust | KEEP | Linux/WSLC executor. |
| `runtime/mxc` (processcontainer) | small | EXTEND | Windows check runner. |
| `runtime/docker` | 78 | CUT | No Docker backend. |
| `runtime/hostsandbox` | 247 | CUT | Interactive-launch compatibility only. |
| `config` | 1328 | TRIM | Drop `schedule` and `vault` coupling; one YAML shape. |
| `flow` | 1405 | TRIM | Keep stages, budgets, handoff routing. Simplify checkpoint/resume to the comment marker. |
| `daemon` | 1301 | TRIM | Keep `router`, `supervisor`, `workflow`. Delete `cron.go`. |
| `action` | 504 | TRIM | Keep push, PR, comment, checks. |
| `state` | 253 | KEEP, shrink | Resume marker codec. |
| `vault` | 682 | TRIM | Named credentials only: App key, Copilot token. |
| `mint` (CLI) | 2542 | TRIM | Keep `serve`, `run`, `setup`/`creds`/`image`/`app`. |
| `journal` | 2423 | CUT | Largest package. Signed journals and retry/replay are not needed to listen-route-run-report. |
| `integration` | 858 | CUT | Depends on `journal`; end-to-end gates. Rebuild a small smoke test instead. |
| `schedule` | 111 | CUT | No cron triggers. |
| `environment` | 1057 | CUT | Replaced by a baked toolchain image plus the prepare stage. |

Estimated result: about **12k lines of Go** (down from about 20k), plus the existing Rust helper. This is more than the earlier "about 3k" estimate, which assumed the split plane, A2A and the broker were dropped. They are not.

## Windows: checks on the host via MXC ProcessContainer

**Workspaces and agents stay Linux (WSLC).** Windows is only a **check runner**, and it runs on the host in an MXC `processcontainer`, not in a VM.

How it works:

1. A flow check declares `runs_on: windows` (default `linux`), for example `{ name: win-test, runs_on: windows, command: [go, test, ./...] }`.
2. Mint runs the command in a `processcontainer` on the host. The workspace is already a host directory, so there is no copy and no sync: it is granted **read-only**, plus one scratch directory for build output and test reports.
3. The result returns as the existing `check_result` handoff. A failure goes to the implementer in the Linux workspace as feedback. Nothing flows from Windows into the workspace.

Why this is the simple version: no VM, no base image, no guest credential, no archive copy, no change to `runtime.Executor`. A Windows check is a stateless `Exec`, like the WSLC ones. The Windows toolchain lives on the host, installed once, and each command is granted read-only access to it. MXC does not install toolchains.

### Accepted risk (decided by the maintainer)

ProcessContainer is process-level isolation on the **host kernel**. A previous spike (S12) found that a contained parent and child could reach an owned **host device pipe** despite an SDK deny rule, and the helper notes PSEC "does not attest denial of synthesized UNC and device paths". The SDK also rejects LPAC for PSEC. Mint disabled the backend for that reason.

It is re-enabled only for Windows checks, under these conditions:

- **Execution is gated by the maintainer's label.** Nothing runs without it. External senders can never start a Windows check.
- Windows checks run for **maintainer trust only** (the existing `windows-sandbox` validation rule already says this).
- **No network** for the check, no secrets in its environment, and the workspace is read-only.
- The risk is stated here and in `SECURITY.md`: agent-written test code could reach named pipes your user can open, and a kernel exploit would reach the host. If external contributors ever need to trigger Windows checks, switch to a VM (see below).

### Toolchain from the host, resolved automatically

No toolchain paths are configured. For a host (`processcontainer`) check, the executor resolves the command itself:

- A bare name such as `go` is looked up on the **daemon's own PATH** (`Config.Path`, default `os.Getenv("PATH")`), never on one from a repository or an agent. Relative PATH entries are ignored, and only native executables are considered.
- The executable's directory is granted **read-only**, plus its parent when the directory is named `bin` (the install root, for example `C:\Program Files\Go`).
- It is refused if it resolves inside a writable grant (such as the workspace), a denied or protected path, or a volume root, or if the install-root grant would expose a denied sibling.
- Ecosystem environment stays in config, not in the resolver: `GOTOOLCHAIN=local`, `GOENV=off`, `GOCACHE`/`GOPATH`/`GOTMPDIR` under the scratch directory. The container remaps `TEMP`, so Go's work directory must be an explicit scratch path that already exists (`GOTMPDIR`).

### Spike results (this host: Windows 11 Pro ARM64, build 26300)

Verified:
- `processcontainer` **starts** here and runs a command in under 1 s.
- The workspace grant is read-only: a read works, a write returns "Access is denied". A write to the scratch directory works.
- `go test ./...` on a small module, with `go` found on the PATH and no explicit grants, **passes**; the workspace is unchanged afterwards (22 s on a cold cache, including compiling the standard library).
- Opt-in test: `MINT_MXC_SMOKE_HOST=<helper> go test -run TestHostToolchainSmoke ./internal/runtime/mxc`.
- Rules that surfaced and stay in force: the executor refuses `USERPROFILE`/`HOME` and secret-looking variables, and the container needs `LOCALAPPDATA` to be present.

Named-pipe reachability (the S12 gap), measured by opening every named pipe on the host for read+write and closing it at once, first as a normal user process and then inside the container (225 pipes, run once on 2026-11-30):
- A normal process reaches **202** (51 open, 151 busy). The container reaches **7**, and the other 218 return "Access is denied" before any busy check.
- The seven are `epmapper` (the RPC endpoint mapper) and six Chromium `crashpad_*` crash-handler pipes. Both are granted to all application packages by design.
- Denied inside the container, though a normal process opens them: `claude-mcp-browser-bridge-*`, the `PSHost.*` PowerShell hosts, and the vendor update agents. No credential or control channel was reachable. The behaviour is default-deny by ACL: only a pipe with an explicit all-application-packages grant is reachable, so a pipe Mint creates later with a default ACL stays unreachable.
- Residual: a hostile check could talk to those seven. A crash-handler pipe accepts crash reports from any client, which is a small attack surface and not a control channel. This is a snapshot of one machine at one time; rerun `pipeprobe` after installing new software that opens world-accessible pipes.
- Not measured here: the S12 case of a pipe the helper itself owns with an explicit SDK deny rule. Mint does not rely on that rule now.

Not yet verified:
- Whether a dedicated low-privilege Windows user for checks shrinks the exposure further. Probably unnecessary given the pipe result below; revisit only if the accepted risk changes.
- A vendored module (`-mod=vendor`) and a larger project under the read-only grant.
- The per-check policy: the flow engine currently adds the workspace as **writable** for every execution. A Windows check must pass it read-only.

### Fallback: disposable Hyper-V VM (not built)

Proven on this host and kept as the fallback if the risk stops being acceptable: read-only base VHDX, a differencing disk per check, no NIC, PowerShell Direct, 41-50 s per check, startup sweep of `mint-job-*`. It costs a maintained base image and a guest credential, which is why it is not the default.

## Linux backend (unchanged)

`runtime/mxc` + the pinned Rust helper, confined WSLC profile, offline commands. Cleanup: list and remove Mint-named WSLC containers at startup. The pinned MXC SDK can report a successful wait after teardown fails; treat that as a documented limitation, with a post-run leftover check as the cheap mitigation.

## Decisions (settled)

- **Listener: poll.** REST events with ETags, no public endpoint.
- **Dependencies: vendor, via a prepare stage.** The toolchain is baked into the image. Dependencies are fetched by a **prepare stage** that runs online before the offline implementer, filling a module cache under `.mint-cache` (or a `vendor/` tree, if the operator chooses `go mod vendor`); see below. `environment` is cut.
- **`vault`: keep, trimmed.**
- **Interactive `mint` command and `hostsandbox`: dropped.** `identity` loses its PAT path.
- **Windows scope:** checks only (`runs_on: windows`), run on the host in an MXC ProcessContainer, maintainer-label gated. Workspaces and agents stay Linux; the prepare stage also runs on the host (the only backend that can be online). VM is the unbuilt fallback.

## Prepare stage

The offline stages cannot fetch dependencies, so a deterministic online step runs first. It is implemented as the built-in action `prepare`, which sits in a flow like `checks` does: `prepare: { action: prepare, next: analyze }`.

- **Commands come from Mint's own configuration**, in `projects.<name>.prepare` (a list of `{ name, command }`, at most 16). Never from a repository, an agent or an issue text. That makes the operator's config the allowlist.
- **It runs on the host in the MXC `processcontainer`, not on WSLC.** The helper hard-codes an offline network for every backend, and an online WSLC would need the custom-proxy work that was never built, so the host container is the only backend that can do this. A new helper request field `online` grants **internet egress only** (`internetClient`); private-network and host-loopback traffic stay blocked. Measured on this host: the Go module proxy answers, a listener on host loopback and one on the host's LAN address are both unreachable from the container.
- **Only Mint's prepare stage can ask for the network.** `ExecutionPolicy.Validate` still forbids networking and is unchanged. The request travels as `ExecRequest.Online`, set from an internal `broker.Options.Online` that only the prepare stage's broker carries. Agent tool inputs reject an `online` key, and the executor refuses it unless the backend is `processcontainer` with `accept_host_isolation` set.
- **Config guards:** a project with `prepare` commands needs `execution.host` and maintainer-only senders, and a prepare command cannot set `runs_on`.
- **The workspace is read-write, the caches live under `.mint-cache`.** The environment points `GOPATH`, `GOCACHE` and `GOTMPDIR` there, which snapshots and publication already skip. `go mod download` therefore fills a module cache the offline stages read, with nothing large landing in the workspace. `go mod vendor` also works; whatever a command writes outside `.mint-cache` is absorbed into the baseline afterwards, so it is never published as the agent's change. Module checksums stay verified while online (`GOSUMDB` is not disabled).
- **It fails closed.** Any non-zero exit, or truncated output, fails the stage and the run stops before any agent runs. A missing host executor is rejected when the flow is created. On resume or retry it is simply run again (it is treated like `checks`, not like publishing).
- **Result:** a `check_result` handoff with one fact per command and the output as an artifact, the same shape as the checks stage.

Verified end to end on this host (opt-in test `TestPrepareStageEndToEndOnTheHost`, needs internet): the engine ran a `prepare` stage with `go mod tidy` and `go mod download` against the live module proxy, the module cache was filled under `.mint-cache`, and the same module then built **offline** in the container from that cache alone.

Limits, stated plainly:
- **Install scripts.** A command that runs install scripts (`npm install`, `pip install`, build scripts) executes that code inside the host container with internet access. Prefer fetch-only commands such as `go mod download`. The executor also refuses environment variables that look like proxies or credentials, so `GOPROXY` cannot be set per command.
- **Not verified:** the Linux (WSLC) offline stages consuming a module cache that the Windows host populated. The cache is plain files and should be portable, but I have not run it.
- **Snapshot budget:** a prepare command that writes a very large tree outside `.mint-cache` (for example a huge `vendor/`) can exceed the workspace snapshot budget (100,000 files, 512 MiB); the stage then fails rather than truncating.

## Order of work

1. **Done.** `runs_on: linux|windows` on a check (default `linux`) with validation: a Windows check needs `execution.host.accept_host_isolation: true` and maintainer-only senders. A Windows check runs through its own broker over the host executor, with a read-only workspace and a per-check scratch directory for caches. It fails closed when no host executor is configured, and a failure feeds the same bounded retry. Opt-in end-to-end test: `MINT_MXC_SMOKE_HOST=<helper> go test -run TestWindowsCheckEndToEndOnTheHost ./internal/flow`.
2. **Done.** Helper opt-in field `accept_host_isolation`, executor resolves host tools on the trusted PATH and grants them read-only, opt-in smoke test passes with a real `go test`, and the named-pipe probe is recorded above.
3. **Done.** The `prepare` action, with the online host container behind an explicit, Mint-only request flag (see above).
4. **Partly done.** Removed: `runtime/docker`, `runtime/hostsandbox`, the interactive launch mode (token store, `mint setup`, repository discovery), and `environment` (with `mint image` and the workflow Prepare hook). **Remaining and blocked on a decision:** `journal`, `integration` and `schedule`, which the daemon, scheduler and recovery path are built on. Removing them means choosing what restart and duplicate-run protection look like.
5. Slim the flow resume path and config.
6. Startup sweep for Mint-named WSLC containers.
7. Rewrite `docs/design.md` and `docs/implementation-plan.md` to match; delete the stale milestone text.
