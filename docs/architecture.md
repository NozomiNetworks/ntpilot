# Overall architecture

NTPilot separates orchestration, virtual-machine ownership, guest execution,
and kernel-debugger ownership. That separation is deliberate: an MCP client
does not need guest addresses or guest credentials, and a debugger stall does
not block the Portal.

## Deployment topology

![Architecture](./imgs/architecture.drawio.png)

The normal deployment runs the Portal and `ntpilot-mcp` on the QEMU host, but
they may be separate machines if the MCP host can reach the Portal. Only
the Portal needs guest-network access.

## Architectural layers

### Host and virtualization layer

The Node modules under `portal/server/lib` create the bridge/TAP network,
render unattended Windows installation media, launch QEMU, and manage qcow2
snapshots. Thin Node entry points under `portal/bin` expose the same backend to
operators. The HTTPS server calls the backend in-process and discovers current
guest addresses from `portal.yaml` and DHCP leases rather than treating IP
addresses as stable identity.

### Guest control layer

WinExecutor runs on both Windows VMs. It provides authenticated file and
asynchronous process primitives; it knows nothing about MCP or debugging.
WinDBGRemote runs only on the debugger VM. It owns the public debugger API and
supervises a loopback-only native DbgEng helper.

The watchdog starts the Windows services and restarts a process after it exits.
It is intentionally not part of any request path.

### Orchestration layer

`ntpilot-mcp` converts low-level APIs into driver-analysis workflows. It owns
the relationship between the two VM roles, asynchronous guest jobs, the
uploaded simulator artifact, USB/IP attachment, debugger preconditions, and
reset reconciliation. It exposes core tools for every driver class and
registers USB/PnP tools only when started with `-usb`. Tools that can address
either VM take a `machine` argument instead of existing once per machine.

### Client layer

An MCP client sees tool schemas and structured results, not the guest REST
services. Operators can use the browser portal or diagnostic CLIs directly,
but those bypass orchestration state and are intended for setup or repair.

## Control and data paths

There are four distinct paths:

| Path | Route | Purpose |
|---|---|---|
| MCP control | client -> `ntpilot-mcp` | Tool discovery and calls |
| Manager control | `ntpilot-mcp` -> Portal | Inventory, VM lifecycle, snapshot policy |
| Guest proxy | `ntpilot-mcp` -> Portal -> guest service | File, process, PnP, and debugger operations |
| Lab protocols | debugger VM <-> debuggee VM | KDNET and optional USB/IP traffic |

Artifacts are base64-encoded through WinExecutor file calls. Process output is
captured in bounded job records. Debugger commands and status travel through
WinDBGRemote to `dbgeng-rest.exe`; raw DbgEng is never exposed to the network.

## Identity, authentication, and TLS

Three credential boundaries exist:

1. MCP transport access is controlled by the process binding and the MCP
   client's environment; the built-in HTTP endpoint does not add application
   authentication, so it defaults to loopback and should remain behind a
   trusted boundary.
2. The Portal requires HTTP Basic authentication and terminates HTTPS.
3. The Portal authenticates independently to WinExecutor and WinDBGRemote with
   credentials stored only in its configuration.

The MCP configuration contains manager credentials but no guest credentials.
Guest services and the Portal generate/use self-signed certificates by default;
production deployments should protect configuration files and either trust
their certificates or consciously set `verify_ssl: false`.

## State ownership

| State | Authority | Persistence |
|---|---|---|
| VM metadata and guest-service credentials | Portal | `config/portal.yaml` |
| VM power, disk, snapshot, observed DHCP address | Portal/QEMU | qcow2/runtime files and live state |
| WinExecutor jobs and captured output | One WinExecutor process | Memory; lost on service/VM restart |
| Debug session and target stop reason | DbgEng helper through WinDBGRemote | Helper/session lifetime |
| Uploaded files and installed drivers | Windows filesystem/registry/PnP | Survives reboot; snapshot restore may discard it |
| Asynchronous job IDs and USB attachment | `ntpilot-mcp` | MCP memory; invalidated after reboot |
| VM lifecycle operation records | `ntpilot-mcp` | Bounded in-memory history |

This is why status after a reboot still shows an uploaded file on disk while
its job ID is gone, and why a snapshot restore is more destructive than an
in-place reset: the reset preserves the filesystem the upload landed in.

## Startup and reset lifecycle

Before serving tools, MCP performs startup reconciliation: it reaches both
debugger-side services, settles the debugger session through transient boot
stops and transport reconnects, ensures the target is running before
contacting the debuggee, cleans stale guest jobs and simulator state, clears
MCP's transient records, and runs a three-service smoke test unless
`-no-smoke` was requested. The phased pipeline, budgets, and failure
reporting are specified in the
[component guide](components.md#startup-and-reset-reconciliation).

`vm_reset_async` and `vm_restore_async` run the same ideas in a detached
background operation. The initiating tool returns a `vmop-*` ID immediately;
the caller polls `vm_operation_status`. Only one lifecycle operation may run
because both VMs share one debugger relationship, even when the operation names
a single machine. A result distinguishes a known failure
from `outcome_unknown` when transport failure prevents proving the VM action's
outcome.

## Debugger containment

DbgEng is stateful and can block inside native calls. NTPilot contains it in a
separate helper process with one serialized engine worker. WinDBGRemote can
replace a failed helper, invalidates cached state across helper generations,
and does not blindly replay a command whose outcome is unknown. A stdin
lifeline and Windows job object arrange for the helper to detach the kernel
target when its parent exits.

Bugcheck reboot is a special case: KDNET disappears and returns as the guest
boots. WinDBGRemote remembers recent bugcheck state and gives that expected
disconnect a recovery window instead of immediately classifying it as an
ordinary helper failure.

## USB simulation path

The simulator is a Windows executable uploaded to the debugger VM. MCP starts
it through debugger WinExecutor, discovers the debugger's current IP from the
Portal, and invokes `usbip.exe attach` on the debuggee. Windows then
enumerates a real PnP devnode through the USB/IP client stack. A breakpoint or
bugcheck during enumeration is returned as a warning and is never silently
resumed.

The simulator implementation is the `external/busbip` submodule, which `make
init` checks out. Its [documentation](../external/busbip/docs/index.md) covers
descriptor handlers, USB/IP, and Raw Gadget separately from NTPilot
orchestration.

## Failure boundaries

- A stopped kernel target makes debuggee guest services unreachable in
  practice. MCP checks debugger state first and returns `DEBUGGEE_STOPPED`
  rather than waiting for network timeouts.
- Guest-service and debugger APIs use stable error codes inside JSON
  envelopes. MCP preserves or translates these into structured tool errors.
- Lifecycle requests are detached from the MCP request context and have their
  own 15-minute operation budget.
- Output buffers are bounded and carry explicit truncation flags.
- A restore replays configured snapshots and discards guest disk changes; an
  in-place reset preserves them.

## Source map

| Concern | Implementation |
|---|---|
| VM/network backend and operator entry points | `portal/server/lib/`, `portal/bin/` |
| Portal/API/UI | `portal/server/` |
| MCP entry point | `tools/cmd/ntpilot-mcp/` |
| MCP orchestration | `tools/internal/mcp/` |
| Portal Go client | `tools/internal/portal/` |
| WinExecutor | `tools/cmd/winexecutor/`, `tools/internal/winexecutor/` |
| WinDBGRemote | `tools/cmd/windbgremote/`, `tools/internal/windbgremote/` |
| Native helper | `tools/native/dbgeng-rest/` |
| Watchdog | `tools/cmd/watchdog/`, `tools/internal/watchdog/` |
| USB simulator library | `external/busbip/` |

Continue with the [component guide](components.md) for interfaces and internal
design, the [MCP tool reference](mcp-tools.md) for the agent-facing surface, or
the [guest API reference](guest-api.md) and
[Portal API](portal-api.md) for request and response schemas.
