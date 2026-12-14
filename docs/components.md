# Components and implementation

This guide describes each NTPilot component from the outside in: exposed
interface first, then responsibilities, implementation, state, and failure
behavior. Exact JSON schemas belong to the linked API references.

## Portal and web UI

### Exposed interface

The Portal is an HTTPS service, normally on port 8443, protected by HTTP Basic
authentication. It exposes:

- a browser UI and noVNC WebSocket proxy;
- VM inventory, create, start, stop, reset, and snapshot REST endpoints;
- debugger-console, file-manager, and PowerShell-oriented UI endpoints;
- an allowlisted raw proxy for WinExecutor and WinDBGRemote used by MCP;
- host, ISO, and service-state reporting.

The complete endpoint list and response envelopes are in the
[Portal API reference](portal-api.md). MCP primarily consumes
`GET /api/vms`, lifecycle/snapshot endpoints, and
`/api/vms/:name/services/{winexecutor,windbgremote}/...`.

### Implementation

`portal/server/server.js` is an Express HTTPS server. It loads one YAML
file containing storage paths, portal credentials, and each machine's own
guest-service credentials, ports, and debugger command budget. The file is created with mode 0660 on
first start, cached by modification time, and reloaded without restart. A bad
edit retains the last good live configuration; an invalid startup file is
fatal so the server cannot silently fall back to default credentials.

VM identity and mutable metadata come from `machines` in `portal.yaml`. A UUID
directory under `paths.vms` contains only its qcow2 disk, install assets, and
runtime sockets. The server combines YAML records, DHCP leases, one process-table scan,
and QEMU monitor sockets into the inventory. Results use a short generation-aware
cache: lifecycle mutations invalidate the generation, so an older concurrent
inventory scan cannot publish stale state afterward.

Each VM has an immutable UUID used by the portal for selection and a unique
mutable `MACHINE_NAME` used as its display/QEMU name. API and MCP callers may
continue to address a VM by that name; UUID selectors are useful when a rename
must not interrupt a client. The UUID is also the directory and qcow2 basename.
A rename changes host/QEMU identity only; it never
changes the Windows computer name.

Lifecycle, snapshot, creation, cloning, inventory, and configuration calls use
the shared Node backend in `portal/server/lib/vm-manager.js` directly. The
operator commands in `portal/bin` are thin Node entry points over that same
backend. Snapshot operations use QMP/HMP for running VMs and `qemu-img` for
stopped VMs. Disk-only snapshots are restored offline when QEMU cannot apply
them live. Host-only name/audio changes are persisted atomically in
`portal.yaml`; normal IP and debugger-IP changes are guest-aware WinExecutor
operations and are committed to that database only after verification. An unverified network migration
is reported as uncertain rather than as a successful host-only edit.

The shared backend makes a bit-for-bit copy of a stopped VM disk,
including internal qcow2 snapshots, and publishes it under a new UUID and
display name. Every clone receives a new MAC. Static clones retain their IP and
warn that the source and clone must not run concurrently on the same network.

The portal's service settings are global. Credential and port changes are
preflighted across every affected running VM, written atomically to each
guest's watchdog configuration through its watchdog management API, and
committed locally only after the restarted services answer with the new
settings. The WinDBGRemote
command timeout remains portal-only.

Guest proxying resolves the requested VM through inventory, selects its
current address, substitutes the relevant guest credential, and forwards only
registered method/path pairs. It does not provide an arbitrary network proxy.
Long debugger requests derive a transport budget from the configured or
request-level debugger timeout.

The VNC WebSocket endpoint similarly resolves only a known VM and its observed
VNC port. QEMU VNC listens on loopback by default; Portal provides the
authenticated remote boundary.

### Operator entry points

- `net-manager` creates/removes `br-winlab0`, TAP devices, dnsmasq DHCP, IP
  forwarding, and NAT. Its stateful firewall permits outbound IPv4 VM connections
  and their replies, blocks new inbound VM connections and VM IPv6 forwarding,
  and preserves direct host-to-VM access. Other forwarding follows the existing
  host/Docker firewall rules. It is the only operator tool that uses `sudo`; see
  [network architecture](network.md) and its
  [privilege model](network.md#privilege-model).
- `vm-create` creates the qcow2 disk, renders a role-specific unattended answer
  file, attaches the installer payload, assigns MAC/IP/VNC settings, and starts
  QEMU.
- `vm-manager` launches/stops/resets QEMU and manages snapshots through QMP or
  `qemu-img`.
- `vm-server` starts, stops, and reports the Node.js service.

These are thin Node entry points over modules in `portal/server/lib`; the HTTP
server imports the same modules rather than spawning the commands.

## `ntpilot-mcp`

### Exposed interface

The server supports two MCP transports:

- stdio, used when `-http-addr` is absent;
- stateless streamable HTTP at `-http-path` (normally `/mcp`) plus unauthenticated
  `GET /healthz`, normally bound to loopback.

It registers 17 core tools and, with `-usb`, ten additional USB/PnP tools. The
complete schemas, result examples, error codes, and state requirements are in
the [MCP tool reference](mcp-tools.md).

Core groups are VM lifecycle (`vm_restore_async`, `vm_reset_async`,
`vm_operation_status`), debugger control (`dbg_*`), machine execution and file
transfer (`vm_exec`, `vm_exec_async_run`/`_status`/`_kill`, `vm_upload`,
`vm_download`), and driver installation. Optional groups are USB simulator
lifecycle, combined USB status, and structured PnP actions.

Tools that can address either VM take one `machine` argument (`debugger` or
`debuggee`; `vm_restore_async` also accepts `both`) instead of existing twice
under different names. The value is validated in the tool layer, so a wrong
machine fails with `INVALID_MACHINE` before any guest is contacted, and adding
a machine role does not double the tool count.

### Implementation

`cmd/ntpilot-mcp` strictly loads YAML, constructs one `Orchestrator`, performs
startup reconciliation and an optional smoke test, initializes optional host
tools, registers MCP schemas, and starts the chosen transport. Logs go to
stderr because stdio stdout belongs to JSON-RPC.

`internal/mcp` contains four layers:

1. `client.go` implements the authenticated guest-service HTTP client and JSON
   envelope/error translation.
2. `orchestrator.go`, `driver_install.go`, and debugger/PnP helpers compose
   guest primitives into workflows and maintain transient state.
3. `reconcile.go` implements startup and post-VM-reset readiness phases.
4. `tools.go` declares MCP schemas, validates arguments, applies operation
   budgets, and converts results/errors to MCP content.

The MCP constructs guest URLs from the configured manager URL and VM names. A
portal client handles VM lifecycle. It never discovers or directly connects to
a guest address for REST traffic; USB/IP is the exception at the protocol
level, where the debuggee must connect to the debugger and MCP obtains that
current debugger address from manager inventory.

### State and concurrency

Four independent mutexes serialize the domains that cannot overlap:

| Mutex | Protects |
|---|---|
| `dbgMu` | Debugger session operations (attach, detach, stop, resume, commands) |
| `simMu` | Simulator lifecycle (upload, attach, detach, stop) |
| `execMu` | The tracked list of asynchronous debuggee jobs |
| `vmOpMu` | Accepted VM operations, active-operation exclusion, retained results |

Splitting them is what lets a job status check proceed while a WinDbg command is
executing. The orchestrator remembers the simulator artifact path/hash and job,
the USB/IP attachment port, the most recent debuggee job ids (bounded to eight),
and whether it initiated the current debugger stop. These are hints for workflow
composition, not durable truth: a reset clears the transient ids and every
status path re-queries the authoritative service.

Only debuggee jobs are tracked, because `dbg_status` describes the target under
test; a debugger-side job is still addressable by its `job_id`, and the
simulator keeps its own state. Job ids do not survive a reboot, so post-resume
reconciliation drops them while leaving uploaded files (which do survive) in
place. That asymmetry is why status after a reboot can show a file still present
and its job gone.

The two VM mutation tools create detached in-memory operations. Only one may run
at once, because both VMs share one debugger relationship even when an operation
names a single machine. The initiating MCP request's cancellation cannot abort
an accepted operation; it gets its own 15-minute context, and results stay in a
bounded history of 64 records until the process restarts.

### Startup and reset reconciliation

`reconcile.go` implements one bounded pipeline used both at startup and after a
VM operation:

1. Reset the debugger WinExecutor, clearing stale simulator processes under the
   configured simulator directory without killing unrelated jobs.
2. Reset WinDBGRemote and wait for the session to settle through transient
   reboot-time states.
3. Let the helper attach on DbgEng's terms: attach is always non-breaking and
   reports `attached/running` for a live target, while an explicit break uses
   `WaitForEvent` to deliver a real stop event.
4. Resume the debuggee if reconciliation ends with the target stopped, riding
   through boot-time breaks.
5. Reset the debuggee WinExecutor once the target runs, skipping the reset
   (and recording the skip with a reason) if the guest is still booting.
6. Clear the in-memory simulator, attachment, and debuggee-job records.
7. Run the three-service smoke test unless `-no-smoke` was given.

Each phase has its own deadline inside one 9-minute reconciliation budget, and
each probe gets a short child deadline. A failure names its component
(`debugger WinExecutor`, `WinDBGRemote`, `debuggee WinExecutor`) and preserves
the underlying typed cause, so a helper's `WORKER_UNRESPONSIVE` stays
classifiable. A known debugger-control failure ends the pipeline rather than
being swallowed, and the report states which of the four readiness assertions
actually held. Reconciliation never restarts a helper, re-attaches after an
unknown outcome, or replays a command.

### USB/IP flow

The simulator path crosses both machines and the kernel debugger, so the
orchestrator sequences it explicitly:

1. Start the simulator binary on the debugger through WinExecutor.
2. Resolve the debugger's current address from the Portal inventory, the one
   place MCP needs a guest address, because the debuggee must connect to it.
3. Run `usbip.exe attach` on the debuggee through WinExecutor.
4. Device arrival can break the kernel in (`nt!DbgBreakPointWithStatus`) or
   bugcheck it. MCP detects the stop through WinDBGRemote and returns it as a
   `warning` (with `bsod_detected` when confirmed) instead of auto-resuming.
5. The caller inspects the stop and resumes explicitly with `dbg_resume`.
6. Attachment state is re-verified afterwards, because a long halt can time the
   USB/IP connection out.

### Driver installation

`debuggee_driver_install` deliberately requires a model:

- `pnp_existing` uploads an INF package and asks Windows to bind matching
  existing devnodes;
- `pnp_root` stages the package, uploads a SetupAPI helper, creates a declared
  `ROOT\...` devnode, calls `UpdateDriverForPlugAndPlayDevices`, and verifies
  enumeration;
- `legacy_service` uploads one `.sys`, creates/configures an SCM kernel service,
  starts it when requested, and verifies service state.

Legacy mode executes `DriverEntry` but does not manufacture PnP enumeration or
call `AddDevice`. Cleanup reports deferred deletion/reboot requirements rather
than pretending a loaded kernel image disappeared.

### Debugger command policy

`dbg_cmd` accepts WinDbg syntax only while stopped. Step commands route to the
single-step API. Resume commands are rejected with a hint to use `dbg_resume`,
and obvious Windows shell commands point to `vm_exec`. If a worker stops
answering, MCP performs one bounded status/health diagnosis, reports
`outcome_unknown`, and never replays the command.

## WinExecutor

### Exposed interface

WinExecutor is an HTTPS + Basic-auth JSON service on both VMs. Its routes are:

| Method and route | Purpose |
|---|---|
| `GET /health` | Process uptime, platform, and job-storage health |
| `POST /files/upload` | Base64 file upload with overwrite/create-directory options |
| `POST /files/download` | Base64 file download with size and SHA-256 |
| `POST /files/delete` | Delete one file, optionally accepting absence |
| `POST /process/run` | Start an asynchronous captured-output job |
| `GET /process/list` | List active starting/running jobs |
| `GET /process/status/{jobID}` | Read state, exit code, output, and truncation flags |
| `POST /process/stop/{jobID}` | Stop and optionally wait for state change |
| `POST /process/kill/{jobID}` | Kill without a wait budget |
| `POST /reset` | Kill tracked jobs/path-matched processes and run cleanup commands |

Request and response fields are documented in the
[guest API reference](guest-api.md#winexecutor-api).

### Implementation

The Go HTTP server generates or loads TLS material, resolves Basic-auth
credentials, applies authentication and UTC request logging middleware, and
uses a common `{ok,result}` / `{ok,error}` JSON envelope.

File operations resolve relative paths under `storage-root`; absolute paths
are intentionally accepted as-is because this is a privileged lab agent, not
a tenant filesystem sandbox. Upload and download results include SHA-256 so
the orchestrator can record artifact identity.

The in-memory `JobManager` assigns monotonic process-local IDs, starts commands
without a shell, merges requested environment entries, and captures stdout and
stderr independently. Each stream is limited by `job-output-limit-bytes` and
publishes a truncation flag. A background waiter drains the pipes before
publishing terminal output, records timestamps and exit code, and retains the
job record until service restart.

`/reset` can kill all tracked jobs and, on Windows, uses a generated encoded
PowerShell script to terminate processes whose executable paths start with an
explicit prefix. Cleanup commands are argv arrays executed without a shell.
MCP uses this endpoint during reconciliation to remove its own stale work
without indiscriminately killing unrelated processes: the debugger sweep uses
the configured simulator directory, and the debuggee sweep uses the image paths
of the asynchronous jobs the orchestrator itself started.

## WinDBGRemote

### Exposed interface

WinDBGRemote is an HTTPS + Basic-auth service on the debugger VM. It exposes
`/attach`, `/detach`, `/reset`, `/target/status`, `/target/interrupt`,
`/target/resume`, `/command`, `/step`, and `/health`. Its public contract is in
the [guest API reference](guest-api.md#windbgremote-api).

Session state (`starting`, `attached`, `disconnected`, `failed`, `detached`) is
separate from target state (`running`, `stopped`, `unknown`). Attach is
non-breaking. Interrupt must observe a real stop, commands require a stopped
target, and resume may optionally wait for the next event.

### Implementation

The Go service normally starts `dbgeng-rest.exe` next to itself, waits for its
loopback health endpoint, and proxies the same REST contract. External-helper
mode exists for development. Public TLS/auth never reaches the helper.

Helper supervision includes:

- an inherited stdin lifeline; EOF asks the helper to detach and exit;
- a Windows job object so child lifetime follows the parent;
- serialized lifecycle operations so a stale watcher cannot undo an explicit
  detach or replace a newly started helper;
- generation-tagged status caching so responses from an old helper cannot
  overwrite a new lifecycle;
- a session watcher that replaces exited, failed, disconnected, or stuck
  helpers and separately verifies target liveness;
- a bugcheck-reboot grace window and bounded recovery retries.

The proxy assigns endpoint-specific deadlines. Command and step calls outlive
the requested debugger timeout by a transport margin; attach/reset use the
larger startup budget. A failed status refresh withdraws the cached
`target_reachable` claim while retaining useful last-known session metadata.

## `dbgeng-rest.exe`

### Exposed interface

The native helper binds loopback by default and implements the same debugger
routes consumed by WinDBGRemote. It is not a public lab service. The normative
types, codes, state mappings, syntax rules, and timeout behavior are in the
[helper contract](dbgeng-api.md).

### Implementation

The C++ helper loads DbgEng, owns one kernel-debug client/session, and funnels
engine work through one worker because DbgEng is stateful and not safe for
parallel command execution. Attach arms KDNET without forcing a break. Explicit
interrupt/resume/step operations use DbgEng event handling and map native
execution status into the REST state model.

Command timeouts are a containment boundary: a native call may have an unknown
outcome. The helper marks a non-responsive worker failed and refuses later
control work rather than starting concurrent DbgEng work. WinDBGRemote then
replaces the process. Stop metadata preserves exception/bugcheck details used
by MCP warnings and crash classification.

## Watchdog

### Exposed interface

Watchdog has no network API. It accepts one required flag,
`-config <watchdog.yaml>`, starts every configured command, logs child output,
and runs until interrupted.

### Implementation

The Go monitor stores one child record per service name. At each interval it
reloads an atomically replaced configuration file, restarts services whose
commands changed, and synchronizes the installer-owned Windows firewall rules
(`NTPilot-WinExecutor`, `NTPilot-WinDBGRemote`, `NTPilot-Watchdog`) with their
listen ports. It also checks whether a process exited and restarts
it unless `max_restarts` was reached. On shutdown it sends an interrupt, waits
five seconds, then kills a remaining child.

The YAML type currently accepts `health_url`, `health_user`, and `health_pass`,
but the implementation does not poll them; restart decisions are based on
process exit. Service-level health is instead checked by the Portal, MCP
startup reconciliation, and smoke tests. This distinction matters when a
process is alive but internally wedged.

Installers run watchdog through a scheduled task at Windows boot and direct
logs to `C:\lab\logs`.

## USB/IP simulator (`busbip`)

### Exposed interface

A simulator is a Windows PE program started as an asynchronous WinExecutor job
on the debugger. It listens on the configured USB/IP TCP address (normally
port 3240) and exports a bus ID (normally `1-1`). MCP controls the process and
attachment; it does not define a simulator-specific HTTP API.

### Implementation

The `external/busbip` Go library implements USB/IP export and device behavior.
Simulators provide descriptors and control/data handlers; the debuggee's
USB/IP client imports the device into the Windows PnP stack. Ready-made class
handlers and protocol internals are documented in the
[busbip documentation](../external/busbip/docs/index.md), which `make init`
checks out with the submodule.

## NTPilot CLI

`ntpilot-cli` is the operator-facing command-line client. It loads the same
YAML configuration as `ntpilot-mcp`, uses the configured Portal proxy and
credentials, and accepts `debugger` and `debuggee` as machine names.

```bash
./tools/build/ntpilot-cli -config config/live.yaml vm list
./tools/build/ntpilot-cli -config config/live.yaml exec debuggee whoami
./tools/build/ntpilot-cli -config config/live.yaml exec async run debuggee 'C:\Temp\poc.exe'
./tools/build/ntpilot-cli -config config/live.yaml exec async status debuggee job-1
./tools/build/ntpilot-cli -config config/live.yaml exec async kill debuggee job-1
./tools/build/ntpilot-cli -config config/live.yaml vm snapshot list debugger
./tools/build/ntpilot-cli -config config/live.yaml vm snapshot create debugger before-test
./tools/build/ntpilot-cli -config config/live.yaml vm snapshot restore debugger before-test
./tools/build/ntpilot-cli -config config/live.yaml dbg status
./tools/build/ntpilot-cli -config config/live.yaml dbg stop
./tools/build/ntpilot-cli -config config/live.yaml dbg cmd '!analyze -v'
./tools/build/ntpilot-cli -config config/live.yaml dbg resume
```

The `vm` group also provides `status`, `start`, `stop`, `reset`, and `restore`.
Reset and restore wait for the same post-operation reconciliation used by MCP;
restore uses the snapshots named in the configuration. Set `MCP_CONFIG` to
avoid repeating `-config`, and add `-json` for structured output. Unlike the
long-running MCP server, a CLI invocation does not run startup reconciliation
or a smoke test before executing the requested command.

Asynchronous execution supports `run`, `status`, and `kill`. `run` also accepts
`-cwd` and repeatable `-env KEY=VALUE` options. The job belongs to WinExecutor,
so its ID remains valid across separate CLI invocations but is lost when that
WinExecutor or its VM restarts. Always pass the originating machine with the
job ID because job IDs are local to each WinExecutor.

Snapshot management is available under `vm snapshot list|create|restore|delete`.
List, create, and delete accept a configured machine alias or a literal VM name.
Restore is limited to the configured debugger and debuggee so the CLI can boot
the restored machine when needed and run the same post-restore reconciliation
as MCP. `vm restore <machine>` continues to select the snapshot from the YAML;
`vm snapshot restore <machine> <snapshot>` selects one explicitly. Deleting a
configured snapshot requires `-force`, and creating a snapshot never rewrites
the configuration. A running VM produces a live snapshot including memory and
device state; a stopped VM produces a disk-only snapshot.

## Direct diagnostic CLIs

`winexec-cli` and `windbg-cli` talk directly to guest services with their own
environment-supplied credentials. They are useful before the Portal is working
or when isolating a proxy problem. They bypass MCP's precondition checks,
transient state, warnings, and reconciliation, so normal automated workflows
should use MCP.

```bash
WINEXEC_USER=nozomi WINEXEC_PASS='...' \
  ./tools/build/winexec-cli exec 192.168.100.100:8443 whoami

WINDBG_USER=nozomi WINDBG_PASS='...' WINDBG_ENDPOINT=192.168.100.100:5500 \
  ./tools/build/windbg-cli status
```

They require direct guest reachability and guest credentials, which normal MCP
operation does not. Use MCP for automation so stopped-target checks, warnings,
state invalidation, and reset reconciliation stay active.

## Installers and update tooling

`tools/scripts/build-installers.sh` cross-compiles the Windows Go binaries,
builds the MinGW DbgEng helper, downloads optional Sysinternals/USB-IP payloads,
and packages each role's binaries with its batch installer from
`tools/scripts/installers/` into a ZIP under `tools/build/`; `make installers`
then stages both archives in `portal/installers/`. Those batch files
install under `C:\lab`, write the watchdog configuration and its scheduled
task, and configure the debuggee's kernel debugging. `vm-create` attaches the
matching ZIP to the installation media, so an unattended install provisions
itself.

`portal/bin/update-remotes` updates an already-installed lab through the shared
Node backend and the per-machine records in `portal.yaml`: it rebuilds
the current tree, stages binaries under `C:\lab\updates\<id>` with hash
verification, swaps them through a temporary SYSTEM task, keeps the previous
binaries for rollback, and rolls back automatically if the caller does not
confirm a healthy lab. See [remote updates](remote-updates.md).

## Shared libraries

`internal/shared` centralizes TLS bootstrap, Basic-auth middleware, JSON
envelopes, HTTP logging, and middleware chaining. `internal/portal` is MCP's
small typed Portal client; its caller context is the timeout authority so
snapshot and reset operations are not accidentally truncated by a blanket
HTTP client timeout.
