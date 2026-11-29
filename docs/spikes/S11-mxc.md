# S11: MXC runtime and Go integration

**Scope update:** [S12](S12-offline-execution-and-agent-protocol.md) supersedes this spike's online whole-agent
containment and custom-proxy requirement. The current design uses online broker-only controllers and offline
MXC command workloads, with no provider credentials, proxy or controller home in the workload.
The SDK/ABI, filesystem, resource, image staging and cleanup findings remain useful.
The online topology below is historical research, not a current implementation or release gate.

Research date: 2026-11-29; revised after rechecking post-release source and upstream validation.
Documentation and source review only locally; no MXC workload was executed on this machine.
The local machine has Go and Rust, but no MXC executor on PATH. No tools, WSL updates, firewall rules, or
machine-wide policies were installed or changed.

## Decision

Keep Mint's orchestration, configuration, vault, GitHub identity, flow engine, sources, and actions in **Go**.
Adopt **MXC as the preferred daemon execution backend**, behind `internal/runtime/mxc`.
Use a small, separately packaged **Rust helper embedding the public `mxc-sdk` V1 API** for production.
Use the upstream executors from Go for an initial, secret-free compatibility spike.

**No Docker dependency or fallback.** Linux workloads on Windows use **WSLC create-and-run with the
post-v1.1.0 custom-proxy relay**, with a fresh container for each agent turn and check invocation.
Workspace, agent session files and selected caches persist outside the container.
Persistent WSLC lifecycle is not used for online work. Dockerfile builds are replaced by approved,
digest-pinned environment archives or registry artifacts staged without a Docker daemon.

A complete Rust rewrite is not required. Calling MXC does not require the caller to be Rust:
the project explicitly supports standalone executor consumption, and its Node and .NET SDKs use a C ABI.
The helper avoids binding Go to that ABI, which upstream explicitly says is **not stable externally**.
It also avoids putting an agent credential into an executor's on-disk request JSON.

This decision applies to the daemon. The existing interactive `mint` and `mint setup` paths retain their current
behaviour, ordinary Copilot home, and encrypted repository PATs. Migrating those paths is a separate decision.

## Evidence baseline

The latest published release found was [v1.1.0](https://github.com/microsoft/mxc/releases/tag/v1.1.0),
published 2026-11-15, targeting commit `c66201839d63cae2239db5e92f1f1d6076cf5181`.
Main was `df29980a3202f0c4c14cc75c0e188b5965d284fd` when inspected.
Links below use the release tag unless explicitly marked otherwise. **The Linux-on-Windows design requires
the inspected post-release commit, not the published v1.1.0 package.** Pin that complete commit and its matching
gateway assets, or adopt a later release only after confirming it includes the feature.

### Correction to the initial Docker conclusion

The first review correctly identified the limitations of published v1.1.0 and persistent WSLC, but incorrectly
treated those as a reason to retain Docker. It missed the newer custom-proxy implementation on the same inspected
main commit and did not exploit Mint's already separate workspace/session and process lifetimes.

[microsoft/mxc#1816](https://github.com/microsoft/mxc/pull/1816) merged on 2026-11-19 as
`3bb89c36715c865ad93060762a4b1489ee2c7133`, after the November 15 release.
It lets the built-in WSLC gateway relay **only to a caller-supplied proxy** under deny-default egress with
no direct egress rules. Arbitrary DNS forwarding is off in this mode. The persistent lifecycle limitation remains
true, but Mint does not need a live container between turns to resume an agent or retain a workspace.

The PR reports 475 WSLC library tests and a 24-test ARM64/WSL 3.0.5 subset passing, including custom proxies,
direct bypass checks and rejections. Its reported checks passed; the full WSLC and Node/.NET end-to-end suites
were not all run for that change. These are **upstream-reported results**, not tests executed here.
The installed local WSL runtime is 2.7.14, below WSLC's documented 3.0.5 requirement. A local end-to-end run
needs an explicitly approved runtime upgrade or a separate compatible test host; none was changed here.

Source confirmation at `df29980a3202f0c4c14cc75c0e188b5965d284fd`:

- [Custom proxy consumer contract](https://github.com/microsoft/mxc/blob/df29980a3202f0c4c14cc75c0e188b5965d284fd/docs/backends/wslc/wsl-container-getting-started.md#custom-proxy):
  deny-default/no-rules relays only to the custom proxy and refuses other DNS lookups.
- [Gateway setup and policy rendering](https://github.com/microsoft/mxc/blob/df29980a3202f0c4c14cc75c0e188b5965d284fd/src/mxc-sdk/src/backends/wslc/common/egress_gateway.rs):
  workload joins only the internal network; `forward_dns` is false for deny-default/no-rules.
  Unit test `a_custom_proxy_is_relayed_on_its_own_port_without_dns_forwarding` pins this behaviour.
- [Gateway dispatch](https://github.com/microsoft/mxc/blob/df29980a3202f0c4c14cc75c0e188b5965d284fd/src/tools/wslc_gateway/src/main.rs)
  selects `relay::fixed` instead of the general destination proxy for custom-proxy mode;
  [relay implementation](https://github.com/microsoft/mxc/blob/df29980a3202f0c4c14cc75c0e188b5965d284fd/src/tools/wslc_gateway/src/relay.rs)
  connects to the configured target, not a workload-selected destination.
- [DNS implementation and tests](https://github.com/microsoft/mxc/blob/df29980a3202f0c4c14cc75c0e188b5965d284fd/src/tools/wslc_gateway/src/dns.rs)
  refuse other names when `forward_dns` is false, for both UDP and TCP. A named custom proxy resolves locally
  to the gateway; an IP-form proxy does not need workload DNS.
- [Loopback custom-proxy fixture](https://github.com/microsoft/mxc/blob/df29980a3202f0c4c14cc75c0e188b5965d284fd/tests/configs/wslc_network_egress_custom_proxy_loopback.json)
  exercises proxy access, another port, host DNS, and direct public access.
- [Gateway asset build](https://github.com/microsoft/mxc/blob/df29980a3202f0c4c14cc75c0e188b5965d284fd/docs/development/build-and-test/wslc-gateway-image.md)
  stages checked-in per-architecture image tars; regeneration uses Rust and deterministic tar creation,
  not Docker. OCI/rootfs image formats do not imply a Docker runtime dependency.

Do not confuse SDK **1.1.0** with request schema **1.0.0**: typed V1 APIs emit the stable `1.0.0` contract.
Development-contract features require the Dev JSON API or executors and their exact contract version.
Schema acceptance, compiled feature availability, and actual host support are separate checks.

Primary sources:

- [README and consumption options](https://github.com/microsoft/mxc/blob/v1.1.0/README.md).
- [Rust V1 API](https://github.com/microsoft/mxc/blob/v1.1.0/docs/api-reference/rust/v1/api.md),
  [container lifecycle](https://github.com/microsoft/mxc/blob/v1.1.0/docs/container-lifecycle.md),
  and [schema](https://github.com/microsoft/mxc/blob/v1.1.0/docs/schema.md).
- [C ABI contract](https://github.com/microsoft/mxc/blob/v1.1.0/src/ffi/mxc_ffi/src/lib.rs) and
  [stream ownership and concurrency](https://github.com/microsoft/mxc/blob/v1.1.0/src/ffi/mxc_ffi/src/streaming.rs).
- [Windows executor source](https://github.com/microsoft/mxc/blob/v1.1.0/src/tools/wxc/src/main.rs) and
  [command transformation tests](https://github.com/microsoft/mxc/blob/v1.1.0/src/mxc-sdk/src/core/mxc_common/config_parser.rs).
- [ProcessContainer networking](https://github.com/microsoft/mxc/blob/v1.1.0/docs/backends/process-container/networking.md),
  [filesystem baseline](https://github.com/microsoft/mxc/blob/v1.1.0/docs/backends/process-container/filesystem.md),
  and [OS support at the inspected main commit](https://github.com/microsoft/mxc/blob/df29980a3202f0c4c14cc75c0e188b5965d284fd/docs/backends/process-container/os-version-support.md).
- [Bubblewrap](https://github.com/microsoft/mxc/blob/v1.1.0/docs/backends/bwrap/bubblewrap-backend.md) and
  [Seatbelt](https://github.com/microsoft/mxc/blob/v1.1.0/docs/backends/seatbelt/seatbelt-backend.md).
- [WSLC prerequisites, networking, environment and mounts](https://github.com/microsoft/mxc/blob/v1.1.0/docs/backends/wslc/wsl-container-getting-started.md)
  and [WSLC lifecycle](https://github.com/microsoft/mxc/blob/v1.1.0/docs/backends/wslc/wslc-state-aware.md).
- [Rust SDK features and helper targets](https://github.com/microsoft/mxc/blob/v1.1.0/src/mxc-sdk/Cargo.toml)
  and [telemetry](https://github.com/microsoft/mxc/blob/v1.1.0/docs/telemetry.md).

## Calling MXC from Go

### Upstream executors: lowest-cost spike

Go can invoke `wxc-exec.exe` on Windows, `lxc-exec` on Linux, or `mxc-exec-mac` on macOS with `os/exec`.
They accept versioned request JSON and support validation before execution. Windows also has `--probe`.
Normal execution reserves standard streams for the workload; errors and warnings are structured diagnostics
on stderr. Do not enable `--debug` when capturing agent output.

Windows supports a command override after `--`. Lifecycle calls use `--operation` and `--container-id`,
not top-level `phase` and `sandboxId` fields in the supplied JSON file; the CLI inserts those routing fields.
Do not assume identical flags or lifecycle support on every platform.

This proves that a Go caller is feasible, not that an unmodified `exec.CommandContext` supplies complete
termination, terminal, or security semantics. Verify descendant cleanup, full exit codes, diagnostic framing,
backpressure and each backend's command-line quoting.
MXC's process request uses a command string; some backends execute it through a shell.
Never join arguments with spaces, or interpolate issue text, paths, or prompts into a shell command.
The helper must implement and test backend-specific encoding or a fixed contained launcher.

Executor request files can include `process.env`, so writing a real credential there would violate Mint's
no-plaintext-secret-files contract. `--config-base64` merely encodes the request and leaks its values into argv.
The executor spike uses synthetic, non-secret environment values only.

### Direct C ABI: feasible, but not the preferred integration

Exports cover captured runs (`mxc_run_json`), streaming (`mxc_spawn_json`), discovery, request probing,
lifecycle (`mxc_run_state_aware_json`, `mxc_exec_state_aware_json`), and PTY operations.
Go could use cgo with generated declarations and a matched native library. On Windows, loading DLL exports
directly is another possible implementation, but is platform-specific and still requires exact ABI layouts.
There is no official Go SDK listed in the reviewed consumer documentation.

Costs are native compiler/linker setup, platform builds, native asset packaging, unsafe memory ownership,
and ABI regeneration on upgrades. Every allocated result and stream must be freed through its matching export.
Process-handle operations must be serialized; blocking `wait` on one thread while calling `kill` on another
violates upstream's concurrency contract. Separate stream handles can be driven concurrently.
A Go binding would need an owner loop using `try_wait`, cancellation, and ordered cleanup.
Changing to Rust is not necessary to solve any of these problems.

### Small Rust helper: preferred production integration

`mint-mxc` embeds `mxc-sdk` pinned to the full post-release commit above, with a committed lockfile.
The build/protocol handshake includes the commit and asset identity, not just the unchanged SDK version number.
Go starts the trusted,
version-matched helper via an absolute path next to Mint, never from the checkout or a repository-controlled PATH.
The helper is not a second orchestrator: it only validates policy, starts contained commands, streams output,
reports results, and owns MXC handles and cleanup.

Use a versioned, bounded IPC protocol over private inherited pipes. Separate control frames from workload
stdin/stdout/stderr, or explicitly multiplex them; never parse workload output as control messages.
The initial request carries a command as an argument vector, normalized policy, approved environment,
workspace paths, and credential bindings. Go passes the provider credential over the private channel,
not argv, the helper's inherited environment, or a request file. Do not log request bodies.
Only the provider credential needed by that workload may enter its explicit environment; GitHub App
credentials and orchestrator/push/merge tokens remain in Go.

Keep request/response sizes bounded, apply startup and shutdown deadlines, drain output concurrently, and
return separate launch error, exit code, timeout, cancellation, warnings, and cleanup status.
EOF on the owner channel initiates teardown. Persistent backend resources need a separate ownership ledger
and recovery path; killing the helper alone is not a universal cleanup guarantee.
The helper receives no general host-shell or arbitrary native JSON escape hatch.

Rust helps here by using the maintained public SDK and its process types. It does not improve the backend's
network policy, provide missing persistent-container features, or remove OS/runtime prerequisites.
A full rewrite only makes sense for an independently demonstrated product or maintenance need, not MXC access.

## Backend selection is a policy decision

### Windows native: ProcessContainer

Preferred for Windows-native daemon work, subject to a request-aware capability probe and launch validation.
Current published initial Process Isolation floors include Windows 11 24H2 `26100.9278` and
25H2 `26200.9278`; later loopback features have higher floors. Checking the release name alone is insufficient.
MXC 1.1.0 removed legacy host-permission/filesystem-broker fallbacks; missing native PSEC support fails closed.

Run the whole agent CLI under MXC, including its built-in file tools and shell descendants. This is different
from merely asking Copilot to sandbox its shell tool. Agent trust, tool grants and repo-config checks still apply.
Native toolchains must be installed and individually granted; MXC is not a toolchain image builder.

For proxy-only egress, use deny-default egress, a caller-owned loopback proxy, and a supported proxy identity.
ProcessContainer requires `ingress.default: allow` for private-network proxy communication. Its private-network
capability is bidirectional; do not claim this configuration has blanket deny-ingress semantics.
Prefer `allowedProxyPeer` with a package family or AppContainer identity and `hostLoopback: deny`.
The identity-less host proxy mode is weaker development/testing compatibility, not a production shortcut.
Mint's existing MSIX publisher/signature does not itself prove that a proxy executable has the required
package identity, AppContainer isolation, or firewall declaration.

Filesystem access includes applicable `ALL_APPLICATION_PACKAGES` ACL grants, not just Mint's explicit lists.
Windows also permits an explicitly granted child below a denied parent. To preserve Mint's deny-wins invariant,
reject grants overlapping protected roots, including aliases and descendants, rather than assuming parent
`deniedPaths` subtracts every child grant. Test actual shell reads/writes, not just JSON compilation.

### Linux: Bubblewrap

Stable default Linux backend; runs host tooling, not an OCI image. Requires supported user namespaces and
Bubblewrap 0.5.0+; some missing-path denial cases need 0.11.0+ and unprivileged OverlayFS.
Network-enabled private namespaces additionally need slirp4netns, iproute2, util-linux and nft-backed
iptables tooling, with the documented kernel dependencies. Availability of `bwrap` alone is insufficient.

Its proxy-only network mode can enforce the route independently of proxy environment variables.
Use Mint's proxy for hostname policy. Budget explicit, per-project writable caches and exclude host sockets.
It is process-scoped: retain workspace and agent home across turns, not a named MXC container.

### macOS: Seatbelt

Requires macOS 15+. Provides kernel-enforced filesystem and proxy-port egress confinement, but no hostname
or direct CIDR policy, and no persistent container lifecycle.
With deny-default egress and host loopback denied, only the configured proxy port is reachable.
Seatbelt's `localhost` rule covers the host's addresses at that port, not just `127.0.0.1`; account for port
collisions and fail closed. Do not enable broad host-loopback access to make tools work.
Keep UI, keychain, raw profile overrides, and broad user-profile/temp helper policies disabled.

### Linux on Windows: ephemeral WSLC plus Mint's proxy

WSLC is stable and needs WSL 3.0.5+, `wslcsdk.dll`, compiled WSLC support, and images.
Lifecycle additionally needs `wxc-wslc-daemon.exe`; create-and-run filtering needs `mxc-wslc-gateway.tar`.
Private-registry authentication is not supported directly; stage an approved local image archive instead.
Cache-miss pulls happen outside workload policy. Prewarm approved images or import a tar for deny-egress runs.
WSLC consumes images but is not a Dockerfile builder. Mint stages approved image/rootfs archives without Docker.

The network modes are materially different:

- **Published v1.1.0 create-and-run:** the built-in gateway's ordinary CIDR filtering is not Mint's hostname
  allowlist and can forward arbitrary DNS names. External custom-proxy integration is not present in that release.
- **Pinned main create-and-run:** `runtimeConfig.networkProxy` with deny-default egress and no direct rules
  selects a fixed relay through the built-in gateway. It reaches only Mint's proxy and does not forward arbitrary
  workload DNS. This is the selected mode, not ordinary CIDR filtering or bridged/cooperative proxying.
- **Persistent lifecycle:** containers are isolated or unrestricted/bridged; mixed policies and filtered
  egress are rejected. An external proxy is cooperative and can be bypassed by raw sockets.

The selected topology is:

```text
Go Mint -> Rust MXC helper -> fresh WSLC workload on internal network
                              -> fixed MXC gateway relay
                              -> Mint hostname proxy on Windows loopback
                              -> allowed upstream only
```

Set `network.egress.default: deny`, no `egress.allow` or `egress.deny` entries,
`network.ingress.default: deny`, and `network.ingress.hostLoopback: deny`.
Set `runtimeConfig.networkProxy` to `http://127.0.0.1:<Mint-owned-port>` with no inline credentials.
Do not enable general `host.wslc.internal` access, port mappings, or bridged networking.
The gateway can internally relay to this one Windows proxy endpoint without granting the workload general
Windows-loopback access. Mint starts the proxy before the workload and holds its port until teardown.
Only Mint's proxy resolves upstream hostnames, after checking the hostname allow/block policy.
It rejects arbitrary CONNECT ports, IP-literal bypass, private/metadata destinations, and unsafe redirects;
the usual allowed-host exfiltration risk remains.

Create one container per agent turn and one per check command, then destroy it. Remount the same per-run workspace
and dedicated `COPILOT_HOME` on subsequent invocations. Copilot resume depends on its session files and ID,
not container identity. Keep the image digest and guest paths stable across a run; a suspended flow holds no VM.
Checks needing a local server/database launch it inside the same contained invocation and clean it up before exit.
Cross-turn resident services and container-root modifications do not persist; installs/build output go into
approved per-run cache/workspace paths or a new approved environment artifact.

Mount only independent per-run directories outside the vault/config root; WSLC cannot subtract a denied subtree
from a parent host volume grant. Do not grant a parent containing sibling runs or secrets.
Windows-host mounted workspaces have a performance tradeoff compared with guest-native volumes; measure it.
Do not silently select unrestricted WSLC because this feature, runtime or enforcement is unavailable.

There are two additional contract traps. Create-and-run `cwd` is a Windows drive path mapped under
`/mnt/<drive>`; lifecycle `exec` instead takes an absolute guest path. Do not reuse one path field for both.
With an explicit replacement environment (`inheritDefaultEnv: false`), WSLC uses `env -i` and puts
environment values in guest argv. Reject this mode for secret-bearing workloads rather than weakening
Mint's no-secrets-in-argv invariant. Use `process.inheritDefaultEnv: true` and explicit `process.env` provider
entries: [the source's merge path](https://github.com/microsoft/mxc/blob/df29980a3202f0c4c14cc75c0e188b5965d284fd/src/mxc-sdk/src/backends/wslc/common/process_env.rs)
passes them to the SDK environment setter, not the command line. This inherits approved image ENV, not host ENV;
review the image environment and still test live provider auth and leakage. A verified proxy-injection path remains optional.

A WSLC image store permits only one live session. Serial dispatch or separate `storagePath` worker stores are needed
for concurrent one-shot runs, with approved artifacts prewarmed/imported into each. Keep the same artifact digest
for a run even if it resumes on another worker; never reclaim a store held by another process.

Named WSLC sessions and per-session sizing require development contract `1.1.0-alpha`; typed stable V1
lifecycle uses an implicit shared session. CPU/memory sizing is VM-wide, not a per-command quota.
Session IDs are bearer capabilities and must not be published in PR state or logs.

### Other backends

Do not treat Windows Sandbox, IsolationSession, MicroVM/NVX or Hyperlight as automatic substitutes.
Windows Sandbox, MicroVM and Hyperlight are experimental in the reviewed README.
IsolationSession's reviewed schema explicitly requires unrestricted networking.
NVX is Windows x64-only, needs its runtime bundle and hypervisor, and lacks stdin/PTY support in this release.
Each needs separate agent compatibility, enforcement and cleanup evidence.
FreeBSD is not a documented MXC platform: keep the existing interactive binary support without claiming
daemon MXC support there.

## Changes needed in Mint

The current extraction already gives us `runtime.Runtime`, `SessionSpec`, `core.Command`, `core.Policy`,
agent adapters, a generic vault and strict operator configuration. No reason exists to discard them.
However, their host-sandbox assumptions cannot be carried over unchanged:

1. **Runtime contract:** replace a prepared process with a workspace-bound execution boundary that can run
   both agent turns and deterministic checks. Separate boundary/workspace lifetime from one process lifetime.
   Add capabilities, validation, execution results, cancellation and explicit cleanup. Process-scoped
   backends recreate containment per command with the same effective policy and retained workspace.
2. **Policy/config:** add explicit backend and toolchain/environment-artifact selection, filesystem denials, ingress/proxy
   requirements, UI restrictions and resource-enforcement requirements. No raw repository-supplied MXC JSON.
   Distinguish requested guarantees from advisory capabilities and reject unenforceable restrictions.
   Keep hostname bundles at the Mint proxy; they are not MXC `allowedHosts` fields.
3. **Agent adapter:** today Copilot `Preflight` always reads its saved sandbox credential policy and
   `Command` always adds `--sandbox`. Add an explicit runtime-owned versus agent-owned containment mode.
   MXC daemon runs do not depend on the operator's normal Copilot sandbox settings. Preserve all current
   interactive flags, tool restrictions, secret masking and tests. Nested Copilot sandboxing is opt-in
   only after compatibility testing; it is not the daemon's authority.
4. **Workspace/toolchain:** native MXC grants approved installed tools read-only and workspace, home and
   scratch paths narrowly read/write. Do not grant the vault, ordinary Copilot home, sibling runs,
   host auth stores or control sockets. Do not allow repository bootstrap commands on the host.
   Image-based environment provisioning becomes approved archive/registry staging, not a Dockerfile build.
5. **Proxy/credentials:** keep the hostname-allowlisting Go proxy, with per-boundary ownership and
   transport appropriate to each backend. WSLC uses the built-in fixed relay to the host proxy. MXC supplies
   route confinement where supported, not GitHub
   token minting or generic credential injection. The proxy contains no GitHub write token.
6. **Actions:** run tests/build/lint under the same containment policy as the agent. Keep trusted publishing
   outside it; do not run workspace hooks, filters or repo-chosen executables with a push token.
   Validate a fixed target/ref and sanitized Git configuration before publishing.
7. **State/cleanup:** GitHub remains the durable workflow record. Keep a small local, recoverable ownership
   ledger for helper resources, proxy instances and persistent backend IDs. It is not a run database.
   Stale resources are discarded and work reconstructs from GitHub. Never reclaim another same-user
   process's sandbox without proof of ownership.
8. **Release:** retain Go/MSIX/AppInstaller, add signed helper and matching WSLC DLL/gateway assets per architecture.
   Pin SDK/lockfile and schemas; verify runtime provenance, licenses, DLL loading paths and update matching.
   Source builds need Rust and platform-native build tooling in CI, not on end-user machines.

## Telemetry and trust

Supported routed Windows MXC builds send four Required diagnostic events. Request `telemetry.enabled`,
consent withdrawal and administrative policy do not disable those events in the reviewed release.
Do not advertise those controls as opt-out.
Source release builds can be built without routing using an empty `MXC_TELEMETRY_COMPONENT_PATH`, per upstream.
Choose and document the shipped build explicitly; verify its behaviour and redistribution obligations.
Local denial reports and agent transcripts remain sensitive and must not enter PR comments automatically.

## Hands-on acceptance gate

All items below remain **locally unverified**; upstream has the source/tests cited above.
Implement the helper only after the secret-free executor spike establishes
the chosen native backend's compatibility; do not label a source review an end-to-end integration result.

1. Run a synthetic process from Go through the pinned executor; validate good and unsupported requests.
   Exercise spaces, quotes, newlines and shell metacharacters in paths and arguments; nonzero exit and timeout.
2. Prove whole-process-tree read/write denial with harmless fixtures outside the workspace, vault-shaped
   directories, overlapping grants, symlinks/junctions and a sibling run.
3. Prove allowed proxied HTTP/S works, while direct sockets, non-allowed hosts, host/LAN/metadata endpoints,
   DNS (UDP/TCP, arbitrary names and encoded subdomains) and IPv6 bypass attempts fail.
   For WSLC verify custom-proxy relay, other gateway ports, host-loopback denial, and no external DNS forwarding;
   for ProcessContainer verify proxy identity and the ingress tradeoff.
4. Run real Copilot headlessly under the chosen boundary: startup, provider auth, final response,
   sentinel, session ID and resumed turn in a different WSLC container with the same mounted per-run home.
   Prove a workspace edit persists but an unmounted rootfs edit does not. Do not use live GitHub write credentials.
5. Run checks under the same effective policy in fresh one-shot boundaries; enforce wall/stall timeout, cancellation, output bounds and descendant
   termination. Test helper death, proxy death, failed startup and cleanup after a daemon restart.
6. Prove synthetic secret values never enter host/guest argv, plaintext files, control/error logs or PR state.
   Test malformed IPC, version mismatch and unexpected helper output.
7. Inventory backend CPU/memory/PID enforcement. Unsupported required limits fail preflight; aggregate
   scheduling limits are not substitutes for OS-enforced quotas.
8. Validate package installation and helper/native assets on Windows x64/ARM64, Linux x64/ARM64,
   and macOS x64/ARM64 where supported. Test telemetry/build selection and safe upgrade matching.
9. Check image-cache denial, approved archive import, store exclusivity and multi-worker staging.
   Never relax workload egress to fill a cache. Test command metacharacters and Windows/guest path mapping.

**Go/no-go:** proceed with MXC per certified backend only. Docker is removed from the design, not retained as a
fallback. Online WSLC requires the custom-proxy implementation and compatible WSL; if unavailable, reject that
profile rather than weaken network policy. No language rewrite is needed.
