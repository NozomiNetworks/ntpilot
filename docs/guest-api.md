# Guest service HTTP API reference

This document covers the two HTTP services that run inside the Windows VMs:
**WinExecutor** (both machines) and **WinDBGRemote** (debugger only). They are
the primitives every MCP tool is built from.

- The agent-facing surface is the [MCP tool reference](mcp-tools.md).
- The manager that proxies these services is the
  [Portal API](portal-api.md).
- Their internals are described in [components](components.md).

In production, callers reach these routes through the Portal's guest-service
proxy at `/api/vms/<name>/services/{winexecutor,windbgremote}/<route>`, which
substitutes the guest credentials it owns. The routes, bodies, and envelopes
below are identical either way.

All HTTP APIs use JSON request/response bodies, HTTPS, and HTTP Basic authentication. The standard response envelope is:

```json
{ "ok": true, "result": { ... } }
{ "ok": false, "error": { "code": "ERROR_CODE", "message": "..." } }
```

---

## WinExecutor API

Runs on both debugger and debuggee machines. Generic file and process operations.

### `GET /health`

Returns server health.

**Response:**
```json
{
  "uptime_seconds": 3600.0,
  "started_at": "2026-04-10T12:00:00Z",
  "goos": "windows",
  "goarch": "amd64",
  "job_storage_ok": true
}
```

### `POST /files/upload`

Uploads a file to a path on the machine.

**Request:**
```json
{
  "path": "C:\\lab\\test.exe",
  "content_base64": "<base64>",
  "overwrite": true,
  "create_dirs": true
}
```

**Response:** `{ "path": "...", "size": 12345, "sha256": "..." }`

### `POST /files/download`

Downloads a file.

**Request:** `{ "path": "C:\\lab\\logs\\output.txt" }`

**Response:** `{ "path": "...", "content_base64": "<base64>", "size": 4096, "sha256": "..." }`

### `POST /files/delete`

Deletes a file.

**Request:** `{ "path": "C:\\lab\\old.exe", "missing_ok": true }`

### `POST /process/run`

Starts an asynchronous process.

**Request:**
```json
{
  "command": ["C:\\lab\\poc.exe", "--flag"],
  "cwd": "C:\\lab",
  "env": { "FOO": "bar" },
  "request_id": "assessment-step-17",
  "timeout_ms": 90000,
  "stdout_mode": "capture",
  "stderr_mode": "capture"
}
```

**Response:** `{ "job_id": "job-1", "state": "running", "pid": 1234, ... }`

`request_id` is optional and accepts 1-128 ASCII letters, digits, underscores,
or hyphens. Repeating the same request ID with identical command, cwd, env, and
timeout returns the existing job; changing any of them returns
`REQUEST_ID_CONFLICT`. `timeout_ms` is an optional guest runtime limit (maximum
24 hours); on expiry WinExecutor kills the process and reports `timed_out: true`.
The request ID mapping survives MCP restarts while WinExecutor remains running.

### `GET /process/by-request/{requestID}`

Returns the same job status as `/process/status/{jobID}`. Use it after the
`/process/run` response was lost. `JOB_NOT_FOUND` means this WinExecutor
instance has no matching request ID; mappings do not survive a guest service
restart.

### `GET /process/status/{jobID}`

Returns job state, captured stdout/stderr.

**Job states:** `pending`, `starting`, `running`, `exited`, `failed`, `killed`, `lost`

### `POST /process/stop/{jobID}`

Graceful stop. **Request:** `{ "timeout_ms": 5000 }`

### `POST /process/kill/{jobID}`

Force-terminates the process.

### `GET /process/list`

Lists all known jobs.

**Response:** Array of job status objects.

### `POST /reset`

Bulk cleanup used by MCP startup and post-reset reconciliation. Every field is
optional, so a caller decides how much to sweep.

**Request:**
```json
{
  "kill_all_jobs": true,
  "kill_path_prefixes": ["C:\\lab\\poc.exe"],
  "cleanup_commands": [["powershell", "-NoProfile", "-Command", "..."]]
}
```

**Response:** `{ "killed_job_ids": [...], "killed_path_process_ids": [...], "cleanup_command_results": [...] }`

`kill_all_jobs` terminates the jobs this service started. `kill_path_prefixes`
also terminates any process whose executable path starts with one of the
given prefixes (case-insensitive, Windows only); this catches a copy a job
re-launched outside job tracking. `cleanup_commands` are argv arrays run without
a shell, each reporting its exit code and output.

---

## WinDBGRemote API

Runs on the debugger machine only. Controls one kernel-debug session.

WinDBGRemote terminates TLS/auth and supervises a local DbgEng-backed helper. The same API shape is documented in the [DbgEng helper contract](dbgeng-api.md).

### `GET /health`

**Response:** Includes `session_state`, `target_state`, uptime.

All WinDBGRemote-compatible backends must preserve the same route, JSON envelope, and field meanings.

### `POST /attach`

Starts the debugger session and kernel connection. `windbgremote` starts in a
detached state; this route is the first operation that attaches to KDNET. On a
managed windbgremote it also spawns the supervised `dbgeng-rest` helper if it is
not running after a `/detach`. Idempotent when a session is already active.

Attach is **always non-breaking**: it mirrors WinDbg's `-k` behavior. Once the
kernel connection is up the target is left `running`, and you break in on demand
via `/target/interrupt` (or `dbg_stop`). There is no attach-and-break mode.
The request body is ignored. Skipping the kernel's own boot-time break-ins is
handled by the MCP orchestrator (`dbg_resume` rides through them), not the
helper.

Attach also makes an **advisory liveness probe**: arming the KDNET transport
succeeds even against an offline machine, so the helper breaks in and resumes
immediately (bounded by `--verify-timeout-ms`, default 15s) to confirm the
target answers. The probe never fails the attach: arming the transport is the
connection, and a running target may just be mid-resync, so a probe that does
not land is ignored and `/attach` still returns `attached/running` (a dead
transport surfaces on the first real control operation as
`target_state: unresponsive`). A probe answered by a real target event (boot
break, breakpoint, bugcheck) leaves the target stopped at that event rather
than resuming past it.

### `POST /detach`

Detaches the debugger session and, on a managed windbgremote, kills the
supervised `dbgeng-rest` helper, releasing the kernel transport (UDP 50000)
until the next `/attach`. Idempotent.

### `GET /target/status`

Returns the debugger session and target execution state.

**Response:**
```json
{
  "session_state": "attached",
  "target_state": "running",
  "last_stop_reason": "breakpoint",
  "last_event": "Breakpoint 0 hit",
  "last_transition_at": "2026-04-10T13:00:00Z"
}
```

**Session states:** `starting`, `attached`, `detached`, `disconnected`, `failed`

**Target states:** `running`, `stopped`, `unresponsive`, `unknown`

`unresponsive` is latched when a break-in times out without any event
delivery: the debugger is attached locally but the target is not answering on
the kernel transport (e.g. wedged at a completed bugcheck). A real target
event or a session restart clears it; usually the debuggee needs a
power-cycle.

### `POST /target/interrupt`

Breaks into the debugger. Idempotent. **Request:** `{ "timeout_ms": 15000 }`
Fails with `TARGET_UNRESPONSIVE` (HTTP 409) when the break-in provably never
reached the target; the reported `target_state` switches to `unresponsive`.

### `POST /target/resume`

Resumes execution (`g`). Idempotent. **Request:** `{ "timeout_ms": 5000 }`

Resuming the first-chance bugcheck break works (the target writes its crash
dump and, with `CrashControl\AutoReboot=1`, reboots into a reacquired session).
At the *post-dump* bugcheck park (the kernel's infinite break loop, reported
with `dump complete; target parked until power-cycle` in `last_event`), resume
fails with `TARGET_UNRESPONSIVE` (HTTP 409): only power-cycling the debuggee
recovers it. The target keeps reading `stopped` there and `/command` still
works (e.g. `!analyze -v`).

### `POST /command`

Runs a debugger command while the target is stopped. Rejects commands that resume execution (`g`, `gc`, `gu`, `t`, `p`, `q`, `qq`, `qd`, etc.).

**Request:** `{ "command": "!analyze -v", "timeout_ms": 180000 }` (`timeout_ms` defaults to three minutes)

**Response:**
```json
{
  "output": "...",
  "target_state_before": "stopped",
  "target_state_after": "stopped",
  "timed_out": false
}
```

### `POST /step`

Executes a single-step command (`t`, `p`, `pt`, `tt`, `pa`, `wt`). The target resumes for one instruction/line and breaks again. Same request/response format as `POST /command`. Rejects non-step commands.

### `POST /reset`

Stops the current attached debugger session and restarts it. A detached
WinDBGRemote must be started with `/attach` first; reset is a recovery operation
for an existing session, not the initial attach path.

**Notes:**
- This is a destructive operation: any in-progress command output is lost.
- The new session re-attaches non-breaking and reloads symbols/extensions from the configured `--symbol-path`/`--extension-path`.

### Timeout behavior

When a `POST /command` times out:

1. The helper requests an interrupt to abort the running debugger operation.
2. The helper waits for DbgEng to return control or for its bounded command watchdog to expire.
3. Subsequent commands are serialized behind the debugger worker, so stale command output cannot be interleaved with a later request.
4. If the engine returns control, the response includes `"timed_out": true`.

If the worker itself cannot return within its bounded wait, the helper instead
returns HTTP 409 with `WORKER_UNRESPONSIVE`. The command outcome is unknown;
the session becomes `failed` and the target state `unknown`. A managed
WinDBGRemote replaces and reattaches the helper, then verifies the target is
reachable; an external helper needs
recovery by its owner. Replacement loses debugger-session state such as
breakpoints. The failed command is never automatically replayed. Clients must
wait for recovery and inspect target state before issuing new operations.
`/target/resume` waits for an in-progress managed recovery before using the
replacement session.

Failed workers reject new control work until replacement, preventing later requests from accumulating behind an unusable worker.

---

## Guest error codes

Both services use the same `{ "ok": false, "error": { "code", "message" } }`
envelope. The codes are stable; MCP either preserves them or translates them
into its own [tool error codes](mcp-tools.md#error-codes).

**WinExecutor**

| Code | HTTP | Meaning |
|---|---|---|
| `INVALID_JSON` | 400 | The request body could not be decoded |
| `INVALID_STDOUT_MODE` / `INVALID_STDERR_MODE` | 400 | Unsupported capture mode |
| `FILE_NOT_FOUND` | 404 | The requested file does not exist |
| `FILE_EXISTS` | 409 | Upload destination exists and `overwrite` was false |
| `MKDIR_FAILED` / `WRITE_FAILED` / `READ_FAILED` / `DELETE_FAILED` | 500 | The filesystem operation failed |
| `JOB_NOT_FOUND` | 404 | No such job id in this service's memory |
| `JOB_START_FAILED` / `JOB_STOP_FAILED` / `JOB_KILL_FAILED` | 500 | The process operation failed |
| `RESET_FAILED` | 500 | Bulk cleanup failed |

**WinDBGRemote**

| Code | HTTP | Meaning |
|---|---|---|
| `SESSION_NOT_READY` | 409 | No attached session; attach first |
| `TARGET_NOT_STOPPED` | 409 | The command needs a stopped target |
| `TARGET_UNRESPONSIVE` | 409 | The target is not answering on the kernel transport |
| `COMMAND_REJECTED` | 400 | Execution-resuming or step command sent to the wrong route |
| `WORKER_UNRESPONSIVE` | 409 | The engine worker did not return; the outcome is unknown and is not retried |
| `ATTACH_FAILED` / `DETACH_FAILED` / `RESET_FAILED` | 500 | The session lifecycle operation failed |
| `INTERRUPT_FAILED` / `RESUME_FAILED` / `COMMAND_FAILED` | 500 | The control operation failed |

---

## Where these routes are used

| Route group | MCP tools built on it |
|---|---|
| `/files/*` | `vm_upload`, `vm_download`, `usb_simulator_upload`, `debuggee_driver_install`, `pnp_install_driver` |
| `/process/*` | `vm_exec`, `vm_exec_async_*`, `usb_simulator_*`, `pnp_*`, driver installation |
| `/reset` | Startup and post-reset reconciliation |
| `/attach`, `/detach`, `/reset` | `dbg_attach`, `dbg_detach`, reconciliation |
| `/target/*`, `/command`, `/step` | `dbg_status`, `dbg_stop`, `dbg_resume`, `dbg_cmd`, `dbg_breakpoint` |

See the [MCP tool reference](mcp-tools.md) for the preconditions and error
codes the orchestrator layers on top of them.
