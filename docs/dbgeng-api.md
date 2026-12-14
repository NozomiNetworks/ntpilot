# WinDBGRemote DbgEng helper contract

This document is the **normative contract between `windbgremote` and the native
DbgEng helper it supervises**. The shipping helper is
`tools/native/dbgeng-rest/` (`dbgeng-rest.exe`), which WinDBGRemote starts on
loopback and proxies; this page defines what any implementation of that helper
must do, so the public HTTPS API and its user-facing semantics stay unchanged.

Read it when working on the helper itself, when replacing it, or when
diagnosing a debugger behavior that the [guest API reference](guest-api.md) and
[components](components.md#dbgeng-restexe) describe from the outside. The
requirements below use "must" in that normative sense: they are obligations on
the helper, not future work.

## Scope

The helper exposes the **same REST routes and JSON envelope** that
`windbgremote` serves publicly.

That is what lets the Go server proxy straight through to it without changing:

- MCP orchestrator behavior,
- client request formats,
- response schemas,
- or WinDbg command syntax.

## Transport requirements

- HTTP or HTTPS is acceptable between the Go proxy backend and the native helper.
- All responses use the standard envelope:

```json
{ "ok": true, "result": { ... } }
{ "ok": false, "error": { "code": "ERROR_CODE", "message": "..." } }
```

- Request and response bodies are JSON.
- If the helper is exposed over TCP, it should support HTTP Basic authentication so the proxy backend can pass through `backend-basic-user` / `backend-basic-pass`.

## Required routes

The helper must implement these routes exactly:

| Method | Route | Result type |
|--------|-------|-------------|
| `POST` | `/attach` | `Status` |
| `POST` | `/detach` | `Status` |
| `POST` | `/reset` | `Status` |
| `GET`  | `/target/status` | `Status` |
| `POST` | `/target/interrupt` | `Status` |
| `POST` | `/target/resume` | `Status` |
| `POST` | `/command` | `CommandResult` |
| `POST` | `/step` | `CommandResult` |
| `GET`  | `/health` | `HealthStatus` |

## Shared types

### `AttachRequest`

Accepted by `POST /attach`. Attach carries **no options** and any request body is
ignored: attach is always non-breaking. A helper must attach to the kernel
transport and leave the target running (mirroring WinDbg's `-k`); it must never
intentionally leave the target stopped at initial attach or early boot. Breaking
in is done afterward via `POST /target/interrupt`. Skipping the kernel's own
boot-time break-ins is the orchestrator's responsibility, not the helper's.

Attaching the kernel transport succeeds even when the debuggee is offline: KDNET
arms the transport lazily and never exchanges packets during `AttachKernel`. So
`/attach` returning `attached/running` is local bookkeeping and proves nothing
about the debuggee; read `target_reachable` for that, and break in explicitly
with `POST /target/interrupt` when proof is needed.

The helper makes **no** liveness probe of its own by default. It can be restored
with `--verify-timeout-ms` (a bounded break-in, resumed right away; `0`, the
default, disables it), but breaking into a target nobody asked to stop is
hazardous: on a freshly rebooted guest the probe parks Windows at a `user
break-in` with no caller waiting to release it, so the guest never finishes
booting. That was observed live on 2026-09-14 to defeat bugcheck recovery, where
reattaching after the crash reboot is routine. When the probe is enabled it stays
advisory: it never vetoes the attach, a probe answered by a real target event
(boot break, breakpoint, bugcheck) is surfaced as a stop rather than resumed
past, a target already stopped when attach delivers its pending event skips the
probe, and a probe that does not land is ignored.

### `Status`

```json
{
  "session_state": "attached",
  "target_state": "stopped",
  "last_stop_reason": "breakpoint",
  "last_event": "Breakpoint 0 hit",
  "last_transition_at": "2026-06-16T09:00:00Z",
  "target_reachable": true,
  "last_wire_event_at": "2026-06-16T09:00:00Z"
}
```

Fields:

- `session_state`: `starting`, `attached`, `disconnected`, `failed`, `detached`
- `target_state`: `running`, `stopped`, `unresponsive`, `unknown`
- `last_stop_reason`: optional machine-friendly reason string
- `last_event`: optional human-readable event summary
- `last_transition_at`: optional RFC3339 timestamp of last state transition
- `target_reachable`: always present; wire-verified reachability
- `last_wire_event_at`: optional RFC3339 timestamp of the last wire evidence

`session_state` and `target_reachable` answer different questions and must not be
conflated. `session_state` describes local DbgEng ownership of the transport;
`target_reachable` is true only once the target itself has answered (a delivered
event, or a break-in that landed) and goes false again when a probe times out or
the session transitions. `attached/running` on its own is satisfied by the
engine's cached `GO` for a debuggee that is not running at all, which is how a
harness once launched a crash at a target no debugger operation had ever reached.

Reachability does not expire on its own: a quiet, healthy target legitimately
produces no events, so a timeout would report every idle session as unreachable.
Consumers that need freshness compare `last_wire_event_at` against the event they
care about: evidence older than a reboot or a crash says nothing about the
target after it. A helper that omits `target_reachable` entirely predates this
contract, which is a different claim from reporting `false`.

### `CommandResult`

```json
{
  "output": "...",
  "target_state_before": "stopped",
  "target_state_after": "stopped",
  "timed_out": false
}
```

### `HealthStatus`

```json
{
  "uptime_seconds": 3600.0,
  "started_at": "2026-06-16T09:00:00Z",
  "goos": "windows",
  "goarch": "amd64",
  "session_state": "attached",
  "target_state": "running"
}
```

### Timeout request

Used by `/target/interrupt` and `/target/resume`:

```json
{ "timeout_ms": 15000 }
```

### Command request

Used by `/command` and `/step`:

```json
{ "command": "!analyze -v", "timeout_ms": 180000 }
```

## Required HTTP status codes and error codes

### Common request decode failure

- HTTP status: `400`
- error code: `INVALID_JSON`

### Session lifecycle failures

| Route | HTTP status | Error code |
|------|-------------|------------|
| `/attach` | `500` | `ATTACH_FAILED` |
| `/detach` | `500` | `DETACH_FAILED` |
| `/reset` | `500` | `RESET_FAILED` |

### Interrupt / resume failures

| Route | HTTP status | Error code |
|------|-------------|------------|
| `/target/interrupt` | `409` | `INTERRUPT_FAILED` |
| `/target/interrupt`, break-in timed out with no event ever delivered | `409` | `TARGET_UNRESPONSIVE` |
| `/target/resume` | `409` | `RESUME_FAILED` |
| `/target/resume` at a parked post-dump bugcheck break | `409` | `TARGET_UNRESPONSIVE` |

`TARGET_UNRESPONSIVE` means the debugger is attached locally but the target is
not answering on the kernel transport (e.g. wedged at a completed bugcheck).
The helper latches `target_state: "unresponsive"` when it returns this error
and fires a best-effort kernel transport resync; the latch clears only when a
real target event is delivered or the session restarts. Periodic execution
status refreshes (which read engine bookkeeping, not the wire) must not lift
it back to `running`. Recovery usually requires power-cycling the debuggee.

### Command / step failures

| Condition | HTTP status | Error code |
|----------|-------------|------------|
| target/session conflict, generic command failure | `409` | `COMMAND_FAILED` |
| debugger session not ready | `409` | `SESSION_NOT_READY` |
| target is not stopped | `409` | `TARGET_NOT_STOPPED` |
| syntactically rejected command | `400` | `COMMAND_REJECTED` |

If the helper's bounded native or session worker wait expires, every affected
route returns HTTP `409` with code `WORKER_UNRESPONSIVE`. This means the command
may still be running and its completion and side effects are unknown; the
response must not be represented as `timed_out: true` and clients must not
replay the command. The helper latches `session_state: "failed"` and
`target_state: "unknown"`, preserves the first failure message, and rejects
later control operations until a fresh helper lifecycle is attached. A managed
windbgremote replaces and reattaches the failed helper in the background;
external supervisors must perform that recovery themselves.

The normal command timeout remains a successful HTTP `200` `CommandResult` with
`timed_out: true`. It is used only when DbgEng returned control and the helper
has synchronized the resulting state.

### Notes on error messages

The helper should keep error messages human-readable and specific because the orchestrator surfaces them directly to higher-level tooling.

## WinDbg syntax compatibility

The helper must preserve **WinDbg command syntax** for both `/command` and `/step`.

Examples that must remain valid on `/command`:

- `r`
- `k`
- `u`
- `lm`
- `.bugcheck`
- `!analyze -v`
- `!drvobj`
- `!devobj`
- `dt nt!_EPROCESS`

Examples accepted on `/step`:

- `t`
- `p`
- `pt`
- `tt`
- `pa <addr>`
- `wt`

The helper may use DbgEng APIs internally, but the external command language remains WinDbg syntax.

## Command rejection rules

`/command` must reject execution-resuming commands because the REST surface already provides explicit execution-control endpoints.

At minimum, reject:

- `g`
- `gc`
- `gu`
- `t`
- `p`
- `q`
- `qq`
- `qd`
- `.server`

The error must be:

- HTTP `400`
- code `COMMAND_REJECTED`

## State mapping from DbgEng to REST

Internally, the helper can keep richer engine state, but it must map back to the existing REST schema.

### Session state mapping

| Internal / DbgEng condition | REST `session_state` |
|-----------------------------|----------------------|
| helper initializing or attaching | `starting` |
| client/control objects valid and target state queryable | `attached` |
| helper intentionally shut down / detached | `detached` |
| transport temporarily lost or target reconnect pending | `disconnected` |
| unrecoverable engine failure | `failed` |

### Target state mapping

| DbgEng execution state / condition | REST `target_state` |
|-----------------------------------|---------------------|
| `DEBUG_STATUS_GO`, `DEBUG_STATUS_STEP_*` in-flight, or equivalent executing state | `running` |
| `DEBUG_STATUS_BREAK` or any break-in / event-delivery state that leaves the debugger active at a stop | `stopped` |
| no debuggee, no valid execution state, detached, or ambiguous startup/teardown state | `unknown` |

## Stop-reason mapping guidance

The helper should classify at least these `last_stop_reason` values when possible:

- `interrupt`
- `breakpoint`
- `exception`
- `bugcheck`
- `initial_prompt`
- `prompt_detected` (compatibility fallback)
- `stop_detected` (compatibility fallback)

### Classifying a bugcheck break-in

`KeBugCheck2`'s break and the kernel's spontaneous boot break are the same
instruction, so the event type cannot tell them apart and a helper that
auto-continues spontaneous break instructions will swallow real bugchecks.
`ReadBugCheckData` is authoritative when it returns a nonzero code, but it is
populated asynchronously during bugcheck entry, so its absence proves nothing;
deciding "not a bugcheck" from empty bugcheck data alone lost a live BSOD.

The `DbgBreakPointWithStatus` argument still in `rcx` at the break must therefore
participate: `DBG_STATUS_BUGCHECK_FIRST` (3) is the pre-dump break and is
resumable, `DBG_STATUS_BUGCHECK_SECOND` (4) is the post-dump parking loop that
re-breaks on every continue. A phase named by `rcx` is final; bugcheck data alone
still proves a bugcheck, just not which break it is. Neither is ever
auto-continued, and a break whose code is not yet readable is still reported as a
structured `bugcheck` stop rather than downgraded to a generic status change.

A stop at the second break must keep `/target/resume` returning
`TARGET_UNRESPONSIVE`: no continue can proceed and only a power cycle recovers.

When DbgEng provides richer event detail, prefer structured reasons like `bugcheck`, `breakpoint`, or `exception` over text-parser-style fallbacks.

## Bugcheck classification requirements

When the target stops because of a bugcheck, the helper should:

1. set `target_state` to `stopped`,
2. set `last_stop_reason` to `bugcheck`,
3. include a concise bugcheck summary in `last_event`, and
4. keep the target stopped until an explicit `/target/resume`.

The helper should not auto-resume after a bugcheck.

Resume semantics at a bugcheck (verified live against a KDNET target): the
stop delivered at the bluescreen is the kernel's *first-chance* bugcheck break
(`KiBugCheckDebugBreak(DBG_STATUS_BUGCHECK_FIRST)`), and a plain
`SetExecutionStatus(GO)` resumes it correctly. The target then spends one to
several minutes writing the crash dump (the bluescreen's percentage counter).
What happens next depends on the debuggee's `CrashControl\AutoReboot` setting
(cached at boot; flipping the registry value takes effect only after a clean
reboot), not on the helper:

- `AutoReboot=1`: the target reboots itself after the dump; the session drops
  to `disconnected` and windbgremote's session watcher reattaches. One
  `/target/resume` completes the whole crash -> dump -> reboot -> reattach cycle.
- `AutoReboot=0`: after the dump the kernel parks forever in
  `KiBugCheckDebugBreak(DBG_STATUS_BUGCHECK_SECOND)`, an infinite break loop
  that re-breaks instantly on every continue (real WinDbg behaves the same).
  Only a power-cycle recovers the target. The lab debuggee installer therefore
  forces `AutoReboot=1`.

The helper classifies the parked stop at delivery with the same `rcx` rule.
A parked stop gets `dump complete; target parked until power-cycle` appended
to `last_event`, and `/target/resume` there fails with `409` /
`TARGET_UNRESPONSIVE` instead of committing a GO that can only lie; the target
keeps reading `stopped` because it still answers on the transport (commands
like `!analyze -v` remain usable).

### Stopped-target liveness

A target that is power-cycled while the helper holds a delivered stop never
announces the transport drop on its own (the event pump is off at a stop).
The helper therefore probes a stopped target's liveness while idle (an
uncached one-byte read at the program counter every ~15 s) and after two
consecutive probe failures flips the session to `disconnected`, which hands
recovery to the normal reacquisition machinery (windbgremote's session
watcher restarts and re-attaches the helper). Without this, the session would
report the stale stop indefinitely until some operation happened to kick the
pump.

## Timeout semantics

For `/command` and `/step` timeouts:

- return HTTP `200` with a `CommandResult` when the request times out but the helper successfully converted the timeout into a bounded debugger interruption,
- set `timed_out: true`,
- return partial captured output if any,
- leave the session in a synchronized state for later requests.

If synchronization cannot be restored, the helper may instead return `COMMAND_FAILED` and rely on `/reset` recovery.

## Status freshness requirements

The helper must not derive `target_state` solely from console text.

Instead:

- use DbgEng execution state and event callbacks as the primary source of truth,
- maintain a thread-safe cached `Status`, and
- update that cache on session transitions, interrupt/resume requests, and engine callbacks.

## Recommended native design constraints

These are not wire-level requirements, but they are the intended implementation model:

- one dedicated engine thread owns COM initialization and DbgEng interfaces,
- debugger operations are serialized,
- output capture is scoped per command request,
- event callbacks feed a central state cache,
- `/target/status` returns the cached state plus any cheap refresh available from DbgEng.

## Compatibility rule

If a difference arises between:

- preserving the existing REST schema and behavior, and
- exposing richer native-only semantics,

the helper should preserve the existing REST contract first and keep the richer semantics internal until the outer API is intentionally revised.
