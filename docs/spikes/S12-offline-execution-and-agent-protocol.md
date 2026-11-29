# S12: offline execution, online readers and structured agent handoffs

Research date: 2026-11-29. Source review followed by implementation and secret-free local probes.
This decision supersedes S11's whole-agent online containment and custom-proxy requirement for the daemon.
S11's Go/Rust integration, offline backend prerequisites, filesystem, resource and cleanup findings still apply.

## Decision

Keep Go orchestration and a small Rust MXC helper. Split the daemon into an online control plane and an
offline execution plane. The user confirmed that cloud model calls stay online and execution may edit the
workspace, but shell/build/test containers cannot communicate outside their boundary.

- **Analyst/researcher:** model access plus Mint's read-only repository and fetch tools. No shell, writes,
  arbitrary MCP servers, scripts, LSPs, browser JavaScript or autonomous subagent delegation.
- **Coder/fixer:** model access plus scoped workspace read/edit tools and `mint_exec`, which always invokes MXC
  with networking disabled. No fetch tool or generic network proxy. Further research uses a structured request
  routed by Mint to a separate analyst stage, not a live socket from the command.
- **Checks:** Mint starts deterministic commands in the same offline execution profile. No agent CLI is
  required in the command image. Test servers may use the container's own loopback within that invocation.
- **Broker:** Mint alone owns fetch, dependency/image staging, provider authentication and trusted GitHub writes.
  No credentials, proxy sockets or live broker endpoints are exposed to execution containers.

The model/controller is intentionally online; it is not the offline command workload.
Process creation needed to start a trusted agent runtime is not an analyst shell capability. The runtime must
not expose any path that runs repository/downloaded instructions on the host.
An adapter that cannot prove exclusive use of Mint's tools is unsupported for daemon use, not a reason to
fall back to the current unrestricted CLI behaviour.

## Binary network policy

Expose one operator-owned `network: enabled | disabled` setting for agent *tool access*:

- `enabled` permits the fetch broker but implies no command execution and no workspace edits.
- `disabled` permits no fetch operations; writable profiles may edit the workspace and request offline execution.
- Every MXC command profile is hard-coded to disabled. A request cannot override it.
- Model API connectivity is a separately scoped controller capability, present for both profiles. It is not
  granted to the command workload and is not an escape hatch for a worker's arbitrary HTTP requests.

Validate both capabilities, not just a Boolean: reject enabled + execute/write and any shell/tool path that
bypasses the broker. The binary setting removes per-container hostname lists, proxy injection and DNS relay
from the initial execution design. Destination/read scopes still belong to Mint's online broker.

For WSLC use isolated networking: all egress, ingress and host-loopback defaults deny, no direct rules,
no `runtimeConfig.networkProxy`, no port mappings. Released MXC v1.1.0 already documents this topology:
the workload has only its own loopback and cannot reach anything outside itself.
The post-release custom-proxy feature and gateway tar are no longer required for this profile.
WSL 3.0.5+, a compatible `wslcsdk.dll`, supported image and runtime still are.
The development host initially had WSL 2.7.14. After explicit operator approval, the official updater installed
WSL 3.0.5; its Microsoft elevation prompt required operator confirmation. This update is a prerequisite,
not proof that a WSLC workload is contained.

Keep ephemeral command containers initially, with individual workspace/cache mounts. The agent home and provider
credential stay on the controller side, never mounted into the command. Offline persistent WSLC may be evaluated
later but is not needed for v1. Pin a certified MXC build and matching assets; no main-branch-only proxy dependency.

## Reads are data, not a blanket safety guarantee

Reading a page does not require executing its scripts, but it can still leak information through its URL,
contact private services, consume resources, or introduce prompt injection. The broker must:

1. Fetch bounded HTTP(S) responses with timeouts, redirect revalidation and private/loopback/link-local/metadata
   refusal. No arbitrary headers, credentials, URL schemes or automatic subresource loads.
2. Use typed read-only GitHub endpoints for authenticated reads, scoped to the run/project; never expose App
   tokens to the model or allow an arbitrary authenticated URL.
3. Return inert text/bytes with source ID, URL, content digest and retrieval time. No browser JavaScript,
   document macros, imported plugins, package scripts or shell-based fetching/parsing.
4. Treat downloaded text, code, attachments and command output as untrusted. Never execute a quoted example,
   fetch a URL printed by a test, or grant a capability just because a handoff requests it.
5. Bound request/response sizes, redirects and fetch budget; keep secrets out of URLs, logs and handoffs.
   Private-network reads require a separately reviewed operator exception, not `network: enabled` alone.

Offline execution is not complete information-flow isolation. Workspace snippets and command results deliberately
return to the online model. An agent may be influenced by malicious data; Mint must not automatically turn
command output into an arbitrary outbound request. This design prevents direct network access by executed code,
not every possible exfiltration through a controller or an allowed read.

## Dependencies and service-dependent tests

Prepare a pinned toolchain image and verified dependency bundle before execution. Fetch/import happens through
trusted transport code, without running repository package-manager commands on the host. Installation scripts,
generators and builds run only inside the offline boundary.
Read-only shared caches and writable per-run caches are explicit grants. Missing artifacts return a structured
context/dependency request; they never cause a temporary network enable or automatic host `npm install`/equivalent.
Registry fetches are broker operations, not analyst command privileges; content digests/provenance require approval.

Tests that genuinely require external services cannot run under this guarantee. Use fixtures/mocks or mark
them blocked/unsupported. Co-locate required local servers/databases in the same command invocation.

## Which standard?

**Agent2Agent (A2A)** is the inter-agent task/message/artifact standard. **Agent Client Protocol (ACP)** is a
different protocol for a client controlling an agent session and optionally providing filesystem/terminal tools.
Neither standard enforces sandboxing or makes received content trustworthy.

Use A2A v1.0's canonical task/message/artifact model for handoffs. The current specification release is v1.0.1;
the official Go SDK v2.9.0 supports protocol v1.0 and uses `github.com/a2aproject/a2a-go/v2`.
Protocol and SDK versions are distinct.
Start with in-process Mint routing using the canonical models, not a public agent server or agent mesh.
This is a data-model integration, not a claim to implement every A2A wire operation.
If an external A2A endpoint is later needed, use the official transport/authorization implementation and certify it
separately. No worker gets access to that endpoint.

Use the supported Copilot Go SDK for controller/tool integration, initially with `ModeEmpty`, explicit custom-only
`AvailableTools`, no config discovery, skills/plugins or third-party MCPs, and a deny-default permission handler.
The released v2.0.4 source contains empty-mode explicit tool-filter validation and skill defaults.
Do not confuse `SetTools([])` with disabling all tools: it removes only that client's custom tools.
Probe effective tools, inherited/managed hooks, LSPs, startup/resume paths, subagents and background execution.
A managed hook that executes commands on the controller invalidates this profile.

ACP is an optional adapter, not an additional required layer. Its v1 terminal methods let Mint own
command creation, output, cancellation and release. With `clientCapabilities.terminal` false/absent, an agent
must not call terminal methods, but this does not establish that it has no internal shell tool.
Do not select ACP merely because an agent advertises protocol support; prove broker-only tool routing.

## Mint's structured payload

A2A supplies the envelope, correlation IDs, task status and artifact parts. It does not prescribe the content of an
analysis or an implementation result. Define a versioned JSON Schema for the `Part.data` payload, for example:

```json
{
  "schemaVersion": "mint.handoff.v1",
  "kind": "analysis",
  "summary": "Implement the parser change without altering the public API.",
  "facts": [
    { "statement": "The parser handles quoted keys.", "evidenceRefs": ["source-1"] }
  ],
  "constraints": ["Preserve existing error messages."],
  "requestedChecks": ["parser-tests"],
  "artifactRefs": []
}
```

This is a Mint payload, not a new A2A wire specification. Kinds include analysis, context-request,
implementation, review and check-result; each has its own allowed fields and required evidence/output references.
Mint attaches sender/recipient identity, run/stage/attempt, task/context/message IDs, workspace base/revision and
artifact digests outside model-authored assertions. A model cannot mint identity, trust or approval.

Mint validates the schema, scope, size, references, revision and allowed transition before routing.
Reject unknown versions/fields, wrong-run references, stale edits and duplicate message IDs; do not execute strings
in a payload. Preserve provenance and untrusted-data labels across handoffs.
Use a custom `mint_finish` tool or supported structured response, not free-form prose or a workspace-written
sentinel as authority. Successful model completion does not imply passing checks or approved publication.
A2A `COMPLETED`, `INPUT_REQUIRED`, `FAILED`, `CANCELED`, `REJECTED` map explicitly to flow outcomes;
`AUTH_REQUIRED` is an operator failure, never permission to hand a worker a credential.
Retry/stall policies remain Mint's, not inferred from a protocol status.

GitHub remains the automatic daemon's durable workflow record. Persist only compact checkpoints and approved artifacts as before;
bind accepted handoffs to the checkpoint sequence/stage/attempt so replay rejection survives a daemon restart.
Runtime task/session state is recoverable local state. The separately invoked `mint run` command also supports
explicit signed local checkpoints for nonterminal, nonpublishing flows. They bind exact configuration/workspace
digests, budget counters and replay snapshots, and create fresh controllers after resume. They do not claim
automatic daemon recovery, rollback protection against the local storage owner, or a second authoritative A2A database.
No peer-to-peer delegation: Mint routes every handoff and authorizes every tool call from the bound role.
If exposed over IPC later, use bounded frames and authenticated owner channels; keep this distinct from helper IPC.

## Evidence and implementation gates

- [A2A v1.0.1 specification](https://github.com/a2aproject/A2A/blob/v1.0.1/docs/specification.md)
  and [canonical protobuf](https://github.com/a2aproject/A2A/blob/v1.0.1/specification/a2a.proto).
- [Official Go A2A SDK v2.9.0](https://github.com/a2aproject/a2a-go/tree/v2.9.0):
  canonical models and transport support; README explicitly identifies protocol v1.0.
- [Published Copilot Go SDK v2.0.4](https://pkg.go.dev/github.com/microsoft/copilot-sdk/go/v2@v2.0.4).
  The module is `github.com/microsoft/copilot-sdk/go/v2`; older examples use obsolete flat session options.
- [Copilot SDK source and guidance](https://github.com/microsoft/copilot-sdk).
- [ACP v1 terminals](https://github.com/agentclientprotocol/agent-client-protocol/blob/main/docs/protocol/v1/terminals.mdx):
  optional client capability and client-owned command validation; pin the tested spec revision during implementation.
- [Released WSLC networking](https://github.com/microsoft/mxc/blob/v1.1.0/docs/backends/wslc/wsl-container-getting-started.md#networking):
  isolated deny/deny/deny profile requires no custom proxy.

Acceptance must prove analyst execution/write denial, coder fetch denial, broker-only routing after resume,
offline IPv4/IPv6/DNS/host-loopback and child-process confinement, safe dependency staging, and controller/worker
credential separation. Add protocol-negative tests for schema, correlation, replay, stale workspaces,
out-of-order results, cancellation and invalid artifact references.
## Implemented slice

`mint run` now connects the Go flow engine, custom-only Copilot SDK controllers, role-enforcing brokers,
canonical A2A messages/tasks/artifacts, and the Rust MXC executor. Version 1 remains compatibility configuration;
version 2 rejects online execution, worker credentials, host hooks and ambient tool surfaces.

Fake/in-process tests cover role denial, bounded strict JSON, stale edits, frozen completion, context relay,
fixed offline checks/retries, credential redaction, scoped private reads, validated artifact references,
signed checkpoint tampering and replay rejection after restart. Trusted GitHub REST publication is tested with
local HTTP fixtures: pinned source, protected/secret changes, successful checks, a draft PR, a signed state comment
and in-process retry reuse. No real model calls or live GitHub writes were used in verification.

The installed Copilot executable passed secret-free native capability probes for both reader and coder profiles.
Explicit executable resolution is required when the SDK's embedded runtime bundle is absent. Discovery rejects
active hooks, policy helpers, plugins, skills, LSPs, subagents and MCP servers. The CLI's explicitly disabled built-in
GitHub MCP entries are tolerated only by exact name and disabled state.

Native PSEC commands and a privately staged stdlib Go test ran successfully, and socket/UNC probes denied the
tested traffic. However, a parent and child could access an owned host device pipe despite an SDK deny rule.
The SDK rejects LPAC for PSEC. Mint therefore disables PSEC rather than treating network-capability absence as
complete confinement. Other backends remain unavailable until their actual containment profile is certified.
The operator selected WSLC as the next Docker-free boundary.

The confined ARM64 WSLC profile passed live command, stdlib Go, filesystem, IPv4/IPv6/DNS, host-IPC and cancellation
probes on WSL 3.0.5 and kernel 6.18.58.1-1. A separate secret-free Go flow fixture exercised the actual
analyst/coder broker routing and deterministic `go test -mod=vendor` through that executor. This enables the
certified profile, not arbitrary images or other hosts. The confined rootfs is a separately staged artifact;
no Docker daemon, Dockerfile or Docker CLI was used. Native PSEC, Bubblewrap and Seatbelt remain gated.

Host `C:\work\repo` mounts at `/mnt/c/work/repo`. Commands use guest absolute paths such as `/bin/sh`
or `/usr/local/go/bin/go`; `Command.Dir` remains the host workspace path and the helper maps it.
Use guest `GOROOT`/`PATH`; private workspace/cache environment paths are mapped into the guest.

Missing dependencies yield structured input-required requests, not downloads or host scripts. Workspace snapshots
reject links/special files and protect original source/control roots. Exact and common encoded known-secret values,
PAT patterns and private-key blocks are filtered; this is not a claim of complete information-flow isolation or DLP.

Full daemon polling/scheduling, App installation identity, native-review approval, merge/reconciliation, environment
descriptor provisioning, cross-machine recovery and public A2A transport remain later milestones. Local draft
publication uses an explicitly named fine-grained PAT, not the future daemon's App-token lifecycle.
