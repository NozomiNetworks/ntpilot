# MCP tool reference

`ntpilot-mcp` is the only interface an agent needs to drive the lab. This page
documents every tool it exposes: arguments, results, preconditions, timeout
budgets, and the error codes a caller must be able to act on.

- For the transports and flags that start the server, see
  [configuration](configuration.md#ntpilot-mcp).
- For the HTTP services these tools are built from, see the
  [guest API reference](guest-api.md).
- For how the orchestrator composes them, see
  [components](components.md#ntpilot-mcp).

The server registers **17 core tools** always, and **10 USB/PnP tools** only
when started with `-usb`. Every call reaches the guests through the Portal:
lifecycle calls use its native API, and debugger, execution, and file calls use
its name-based guest-service proxy. The MCP never connects to a guest directly.

## The `machine` argument

Tools that can act on either Windows VM take one `machine` argument instead of
existing twice under different names:

| Value | Meaning |
|---|---|
| `debugger` | The VM that owns the WinDbg/KDNET session and the USB simulator |
| `debuggee` | The VM that runs the driver under test and test programs |
| `both` | The whole lab (accepted by `vm_restore_async` only) |

An unknown value, or `both` on a tool that acts on one VM, returns
`INVALID_MACHINE` before any guest is contacted. The error names the tool that
does accept `both`, so a wrong choice is recoverable without guessing.

Debuggee-scoped work also requires a **running** target: while the
kernel is halted in WinDbg, the debuggee's WinExecutor cannot answer, so these
tools return `DEBUGGEE_STOPPED` immediately instead of waiting for a network
timeout. Resume with `dbg_resume` first.

`debuggee_driver_install` and the `pnp_*` tools are debuggee-only by
construction and take no `machine` argument.

## VM lifecycle

| Tool | Arguments | Result |
|---|---|---|
| `vm_restore_async` | `machine` (`debugger`\|`debuggee`\|`both`) | Accepted operation record |
| `vm_reset_async` | `machine` (`debugger`\|`debuggee`) | Accepted operation record |
| `vm_operation_status` | `operation_id` | Current phase, or terminal result/failure |

`vm_restore_async` replays the snapshot configured for that VM and powers it
back on. **Everything written since the snapshot is lost**, including installed
drivers, uploaded binaries, and registry changes. `machine=both` restores the
debuggee first, because a debuggee stopped at a boot breakpoint holds the
debugger session.

`vm_reset_async` reboots one VM in place and preserves its disk, which is the
right tool for a wedged guest, a driver that needs a reboot, or a debugger whose
session cannot be repaired. It does not accept `both`.

Both tools return as soon as the operation is **accepted**, before any portal
work starts:

```json
{
  "operation_id": "vmop-1789131737-1",
  "kind": "reset_debuggee",
  "state": "queued",
  "phase": "queued",
  "vm": "win10-debuggee",
  "created_at": "2026-09-17T09:12:17Z"
}
```

Poll `vm_operation_status` with that `operation_id` until `state` is
`succeeded` or `failed`. Operation kinds are `restore_lab`, `restore_debugger`,
`restore_debuggee`, `reset_debugger`, and `reset_debuggee`.

Rules that matter to a caller:

- Only one lifecycle operation runs at a time. An overlapping request fails
  with `VM_OPERATION_IN_PROGRESS`, naming the id, kind, and state of the
  operation already running, so the caller can poll that one instead of
  retrying blindly.
- The operation is detached from the MCP request that started it. A dropped
  connection, a client timeout, or a cancelled tool call does not abort it; the
  result stays retrievable from a bounded in-memory history (64 records) until
  the MCP process restarts.
- A failure that cannot be proven one way or the other sets
  `outcome_unknown: true`: the VM action may or may not have happened, so
  re-issuing it is a decision for the operator, not an automatic retry.

A succeeded single-VM operation carries its result under `result.vm`:

```json
{
  "operation_id": "vmop-1789131737-1",
  "kind": "reset_debuggee",
  "state": "succeeded",
  "phase": "complete",
  "result": {
    "vm": {
      "vm": "win10-debuggee",
      "action": "reset",
      "status": {
        "debuggee": { "state": "running" },
        "simulator": { "artifact": "missing", "job_state": "", "attachment_state": "detached" },
        "exec_jobs": []
      },
      "reconciliation": {
        "operation_id": "vmreset-1789131737-1",
        "debugger_service_ready": true,
        "debugger_session_attached": true,
        "debugger_target_running": true,
        "debuggee_service_ready": true,
        "debuggee_cleanup_done": true,
        "outcome": "ok",
        "duration_seconds": 41.2
      }
    }
  }
}
```

`action` is `reset` or `restore`; a restore also reports the `snapshot` it
replayed. A whole-lab restore reports `result.lab_restore` instead, with
`debugger_vm`, `debuggee_vm`, the same final `status`, and one reconciliation
report. See [VM-operation reconciliation](#vm-operation-reconciliation) for what
the report proves.

## VM screenshots

| Tool | Arguments | Result |
|---|---|---|
| `vm_screenshot` | `machine?`, `scale?`, `max_width?`, `compress_level?` | PNG image content plus a JSON size/byte summary |

`vm_screenshot` captures the current display of a lab VM by reading its QEMU
VNC framebuffer, and returns it as MCP **image content**. It defaults to
`machine=debuggee`; pass `machine=debugger` for the debugger VM. Because it
does not go through the guest OS, it works whenever the VM is powered on,
including a guest that is hung, stopped in WinDBG, or still installing, which
is exactly when a screenshot is most useful.

The delivered image is deliberately small: half resolution, 8-bit RGB, maximum
PNG compression. Raise `scale` (up to `1` for native pixels), cap `max_width`,
or lower `compress_level` when more detail is needed. A capture takes a few
hundred milliseconds and has its own 10-second deadline; a failure names the
reason (`VM_NOT_RUNNING`, `VNC_TIMEOUT`, `VNC_AUTH_REQUIRED`, ...).

## Debugger console

| Tool | Arguments | Purpose |
|---|---|---|
| `dbg_status` | - | Session and target state, reachability, stop reason, hints, and recent debuggee jobs |
| `dbg_attach` | - | Attach the kernel debugger (idempotent) |
| `dbg_detach` | - | Release the kernel transport; the debuggee keeps running |
| `dbg_stop` | - | Break into the target (idempotent) |
| `dbg_resume` | `wait_ms?` | Resume, optionally blocking until the next stop |
| `dbg_cmd` | `command`, `timeout_ms?` | Run one WinDbg command on a stopped target |
| `dbg_breakpoint` | `action`, `location?`, `hardware?`, `access?`, `size?`, `id?` | Structured breakpoint set/list/clear |

`dbg_status` is the routine entry point. It reports the debugger session, target, and
asynchronous debuggee jobs the orchestrator started, and nothing about the
simulator (use `usb_status` for that):

```json
{
  "debuggee": {
    "state": "stopped",
    "session_state": "attached",
    "target_reachable": true,
    "stop_reason": "breakpoint",
    "hint": "debuggee is paused in the kernel debugger; WinExecutor on the debuggee is unreachable while stopped. Use dbg_resume to resume."
  },
  "exec_jobs": [
    {
      "job_id": "job-7",
      "command": ["C:\\lab\\poc.exe", "--flag"],
      "state": "frozen_at_breakpoint",
      "warning": "debuggee is stopped in WinDBG; the process is frozen and its status cannot be reliably determined. If the debuggee rebooted, this job no longer exists -- start a new one with vm_exec_async_run after resuming."
    }
  ]
}
```

**`dbg_resume`** takes `wait_ms` (default `0`, max `600000`). With `0` it
resumes and returns immediately. With a positive value it resumes and blocks
until the target next stops, so a breakpoint does not have to be discovered by
polling. The response carries `stopped`, `target_state`, `stop_reason`,
`last_event`, and, on a crash, `bsod_detected` with `bugcheck_code`. When the
window elapses with the target still running, `stopped` is `false`; call again
or force a break with `dbg_stop`.

**`dbg_cmd`** requires a stopped target and accepts WinDbg syntax only.

- `timeout_ms` defaults to `180000` (three minutes). Short commands can set a
  smaller budget explicitly. Extensions such as `!drvobj` may spend over a
  minute resolving symbols before returning.
- When the command times out, the result sets `timed_out: true` and carries a
  `hint` naming the `timeout_ms` value that was used and suggesting a larger
  one; retry with a bigger `timeout_ms` if the command legitimately needs
  longer. The hint is only attached to this explicit timeout signal, not to
  worker/transport failures.
- Step and trace commands (`t`, `p`, `pt`, `tt`, `pa`, `wt`) are detected and
  re-issued through the single-step API; the result sets `ran_as_step: true`.
- Execution-resuming commands (`g`, `gc`, `gu`) are rejected with
  `DEBUGGER_RESUME_COMMAND` and a pointer to `dbg_resume`, so the orchestrator
  never loses track of target state.
- An obvious Windows shell command mixed into a debugger string is rejected
  with `DEBUGGER_SHELL_COMMAND` and a pointer to `vm_exec`.
- If the debugger worker stops answering, the failure is structured: it sets
  `outcome_unknown`, reports the bounded health probe's `recovery_state`, and
  the command is **never** replayed.

**`dbg_breakpoint`** replaces raw `bp`/`ba`/`bl`/`bc`:

| Argument | Applies to | Meaning |
|---|---|---|
| `action` | all | `set`, `list`, or `clear` |
| `location` | `set` | `module!symbol` (deferred `bu`, arms on module load) or an address (`bp`) |
| `hardware` | `set` | Use a `ba` hardware breakpoint; the address must resolve now |
| `access` | `set`+`hardware` | `e` (execute, default), `r`, `w`, or `i` |
| `size` | `set`+`hardware` | Watch length `1`, `2`, `4`, or `8` (default `1`) |
| `id` | `clear` | Breakpoint id from `list`, or `*` for all |

Every action returns the breakpoint list parsed from `bl` (`breakpoints[]` with
`id`, `enabled`, `deferred`, `address`, `location`, `raw`) plus the raw output.
Prefer a deferred or hardware breakpoint on a dynamically-loaded driver; see
[known limitations](#known-limitations).

## Machine execution and file transfer

| Tool | Arguments | Purpose |
|---|---|---|
| `vm_exec` | `machine`, `command[]`, `timeout_ms?`, `request_id?` | Return output if the job finishes promptly; otherwise return its job ID |
| `vm_exec_async_run` | `machine`, `command[]`, `cwd?`, `env?`, `request_id?` | Start a program without waiting |
| `vm_exec_async_status` | `machine`, `job_id?`, `request_id?` | Read a job's state and captured output |
| `vm_exec_async_kill` | `machine`, `job_id` | Stop a job and report its final state |
| `vm_upload` | `machine`, `local_path`, `remote_path`, `overwrite?` | MCP host -> machine |
| `vm_download` | `machine`, `remote_path`, `local_path`, `overwrite?` | Machine -> MCP host |

### `vm_exec`

Starts a guest job and waits up to 20 seconds for completion (25-second total
tool budget). A completed job returns
its output; a job still running returns `state: "running"` and `job_id` so
`vm_exec_async_status` can poll it. `timeout_ms` defaults to `30000` and is a
guest runtime limit even after `vm_exec` returns. WinExecutor kills a job that
exceeds it and sets `timed_out: true` in status. A longer `timeout_ms` does not
extend the MCP client's own transport deadline.

```json
{
  "job_id": "job-7",
  "state": "exited",
  "exit_code": 0,
  "stdout": "...",
  "stderr": "",
  "stdout_truncated": false,
  "stderr_truncated": false,
  "timed_out": false
}
```

For any command that could approach the client deadline, supply a unique
`request_id` (1-128 letters, digits, underscores, or hyphens). If the launch
response is lost, call `vm_exec_async_status` with `machine` and `request_id`
to obtain its `job_id` and status. Repeating the same launch request ID with
identical arguments returns the existing job; different arguments return
`REQUEST_ID_CONFLICT`. The mapping lives in WinExecutor and lasts until that
guest service restarts. If no request ID was supplied and the launch response
was lost, its outcome remains unknown; do not blindly replay the command.

Output is normalized: CRLF is folded and formatting-only blank-line runs are
collapsed, while indentation inside meaningful lines is preserved. A failure
returns the same structured streams plus `error`. Invoke PowerShell as one
command array (the executable, its flags, and a single `-Command` argument)
rather than mixing `cmd /c` and PowerShell tokens. For `cmd.exe /c` and `/k`,
the command text after the switch is passed to `cmd.exe` without C-runtime
quote escaping, so embedded quotes in a single command-string element retain
their normal `cmd.exe` meaning.

### `vm_exec_async_run` and friends

This is the lifecycle for anything that is meant to keep running: a PoC, a
fuzzer, a service harness. Upload the binary with `vm_upload` first, then:

```json
{ "machine": "debuggee", "job_id": "job-7", "state": "running" }
```

The `job_id` is the handle. `request_id` also provides a lookup handle when
the launch response is lost. Several jobs can run at once, on either machine;
the orchestrator does not own "the" artifact.

- On the **debuggee**, the response reports a near-immediate debugger stop in
  `warning` and sets `bsod_detected: true` when WinDbg confirms a bugcheck. A
  program that crashes the kernel on startup is therefore visible in the start
  result itself.
- `vm_exec_async_status` returns `state`, `exit_code`, `stdout`, `stderr`, and
  the `stdout_truncated`/`stderr_truncated` flags. For a debuggee job while the
  kernel is halted it reports `state: "frozen_at_breakpoint"` with a warning
  rather than claiming the process exited; its real status cannot be queried
  while the target is stopped. Cross-reference `dbg_status`.
- `vm_exec_async_kill` stops the job and returns its resulting status. Killing
  a job that already exited is a successful no-op, so cleanup is safe to retry.
- An unknown `job_id` returns `JOB_NOT_FOUND`.

The orchestrator tracks the **debuggee** jobs it started (the 8 most recent) and
lists them in `dbg_status.exec_jobs`, so a lost `job_id` is recoverable.
Debugger-side jobs are deliberately not listed there: that view is about the
target under test. A reboot or reset clears the list, because those job ids do
not survive it.

### File transfer

`vm_upload` returns `{ "path", "size", "sha256" }`; `vm_download` returns
`{ "remote_path", "local_path", "size", "sha256" }`. Both take `overwrite`
(default `false`) and refuse to clobber an existing destination without it: an
upload fails with `FILE_UPLOAD_FAILED` wrapping the guest's `FILE_EXISTS`, and a
download fails with `LOCAL_FILE_EXISTS`. The SHA-256 is what lets a caller prove
which build is on the target.

Paths on the Windows side are absolute (`C:\lab\...`); relative paths resolve
under the guest service's storage root.

## Driver deployment

`debuggee_driver_install` deploys and installs a driver on the debuggee with an
explicit model, because the three models have different effects:

| `mode` | Required | What it does |
|---|---|---|
| `pnp_existing` | `inf_path` | Uploads the whole package directory and binds the INF to matching existing devices |
| `pnp_root` | `inf_path`, `hardware_id` (`root\...`) | Stages the package, creates a root devnode through SetupAPI, calls `UpdateDriverForPlugAndPlayDevices`, and verifies enumeration |
| `legacy_service` | `sys_path`, `service_name` | Uploads one `.sys`, creates/configures a demand-start kernel service, starts it (`start`, default `true`), and verifies SCM state |

Optional: `remote_dir` selects the upload directory; `display_name` names a
legacy service.

```json
{
  "mode": "legacy_service",
  "sys_path": "/workspace/build/example.sys",
  "service_name": "ExampleDriver",
  "start": true
}
```

Legacy mode runs `DriverEntry` only; it creates no PnP devnode and calls no
`AddDevice`, so a PnP attack surface does not exist merely because `sc start`
reported the image loaded. The result carries uploaded hashes, ordered steps,
service/devnode state, cleanup guidance, and `reboot_required` when Windows
defers a service deletion or otherwise demands a reboot.

## USB tools (`-usb` only)

| Tool | Arguments | Purpose |
|---|---|---|
| `usb_simulator_upload` | `file_path`, `filename?` | Upload the simulator to the debugger; stops and detaches any running one first |
| `usb_simulator_attach` | `env?` | Start the simulator and attach the device to the debuggee over USB/IP |
| `usb_simulator_detach` | - | Unplug the device, leaving the simulator process running |
| `usb_simulator_kill` | - | Detach and stop the simulator process |
| `usb_simulator_status` | - | Simulator artifact, job, attachment state, port, and captured output |
| `usb_status` | - | Target state + debuggee jobs + the full simulator status in one call |
| `pnp_enumerate` | `connected?`, `class_filter?`, `instance_id?`, `include_ids?`, `include_drivers?`, `interface_class_guid?`, `enabled_only?` | PnP devices **and** device-interface paths |
| `pnp_restart_device` | `instance_id` | Restart one device by exact instance ID |
| `pnp_list_drivers` | - | Third-party packages in the driver store |
| `pnp_install_driver` | `inf_path`, `remote_dir?`, `install?` | Upload a package directory and run `pnputil /add-driver` |

The simulator keeps its own artifact/attachment state because it is a
debugger-side helper with a USB/IP relationship to the debuggee, not an ordinary
job. `usb_simulator_attach` requires a running debuggee. Like a debuggee
`vm_exec_async_run`, it reports a target stop during the operation as a
`warning` and never auto-resumes; see [Result conventions](#result-conventions).

`pnp_enumerate` returns `devices[]` and `interfaces[]` in one response; use it
to get an exact instance ID or the runtime device path to open with
`CreateFile`, instead of ad-hoc PowerShell. `pnp_restart_device` reports exit
code 3010 as success with `reboot_required: true`.

## Result conventions

**Warnings.** `usb_simulator_attach` and a debuggee `vm_exec_async_run` report a
debugger stop that happened during the operation in a `warning` field, and set
`bsod_detected: true` when WinDbg confirms a bugcheck. Neither auto-resumes:

```json
{
  "machine": "debuggee",
  "job_id": "job-5",
  "state": "running",
  "warning": "BSOD_DETECTED: the debuggee bugchecked during vm_exec_async_run (bugcheck_code: 0x7e, reason: bugcheck); use dbg_cmd (for example !analyze -v) to investigate, then dbg_resume to resume",
  "bsod_detected": true
}
```

**Truncation.** Captured output is bounded per stream by the guest service's
`-job-output-limit-bytes`. Results that carry output also carry
`stdout_truncated` / `stderr_truncated`; treat a truncated stream as evidence
that the program was noisier than the buffer, not as the whole story.

**Errors.** A failed tool returns an MCP result with `IsError` set. The text is
a stable uppercase code, a colon, and a message that names the fix; structured failures
(debugger commands, driver installs, exec results) return JSON with the same
code inside.

## Reboot and state reconciliation

A stopped or rebooting debuggee is the normal case, not an exception:

- `dbg_status` reports `stop_reason`, a `hint`, and per-job warnings.
- `dbg_resume` verifies the post-resume state instead of trusting the immediate
  acknowledgment, and may warn that the target can stop again while a
  post-bugcheck reboot settles.
- `vm_exec*`, `vm_upload`, `vm_download`, `debuggee_driver_install`, `pnp_*`,
  `usb_simulator_attach`, and an attached-device `usb_simulator_detach` /
  `usb_simulator_kill` fail fast with `DEBUGGEE_STOPPED`.
- Stale state is invalidated: tracked debuggee job ids and the USB/IP
  attachment do not survive a reboot and are cleared.
- Files on disk do survive. An uploaded binary does not need re-uploading after
  an in-place reset, only after a snapshot restore.

## VM-operation reconciliation

Every lifecycle operation reconciles the lab in the background before reporting
success. That reconciliation is bounded and reporting rather than best-effort:

- One operation budget (15 minutes, with a 9-minute reconciliation budget)
  independent of the initiating MCP request; every health, status, and control
  request inside it still gets a short child deadline.
- Each phase failure names the component that failed (`debugger WinExecutor`,
  `WinDBGRemote`, `debuggee WinExecutor`) and preserves the underlying typed
  error, so a helper's `WORKER_UNRESPONSIVE` stays classifiable instead of being
  flattened into a generic resume failure.
- A known debugger-control failure ends the operation. Reconciliation never
  restarts the helper, re-attaches after an unknown outcome, issues a second
  resume, or replays a debugger command; recovery stays an explicit operator
  action.
- Readiness is asserted independently. A service answering `/health` proves
  transport reachability only: never an attached session, a running target, or
  a reachable debuggee.
- A reset must leave the target running. A stop the orchestrator itself recorded
  is reported as a diagnostic (`stop_recorded_by_orchestrator`), not as a reason
  to accept a stopped target or to blame the helper.

The terminal `reconciliation` object carries the operation id, the four
readiness assertions, whether the optional debuggee cleanup ran or was skipped
(with the reason), and one record per phase (`name`, `outcome`,
`start_offset_seconds`, `duration_seconds`). On failure the same report is
attached to the error.

## Error codes

| Code | Meaning |
|---|---|
| `INVALID_MACHINE` | Unknown `machine` value, or `both` on a tool that acts on one VM |
| `DEBUGGEE_STOPPED` | The debuggee is halted in the kernel debugger; resume before guest work |
| `DEBUGGEE_UNREACHABLE` | Debuggee WinExecutor is not configured or cannot be reached |
| `DEBUGGER_UNAVAILABLE` | Cannot reach WinDBGRemote, or it is not configured |
| `DEBUGGER_TARGET_RUNNING` | The target must be stopped for this operation |
| `DEBUGGER_TARGET_STATE_UNKNOWN` | The target is neither running nor stopped |
| `JOB_START_FAILED` | The process could not be started |
| `JOB_NOT_FOUND` | No such job on that machine |
| `JOB_STOP_FAILED` | The job could not be stopped or killed |
| `TIMEOUT` | A synchronous command exceeded its timeout |
| `ARTIFACT_MISSING` | No simulator uploaded yet |
| `ATTACH_FAILED` | USB/IP attach failed |
| `FILE_UPLOAD_FAILED` / `FILE_DOWNLOAD_FAILED` | The guest file operation failed |
| `LOCAL_READ_FAILED` / `LOCAL_WRITE_FAILED` / `LOCAL_FILE_EXISTS` | A file operation on the MCP host failed |
| `DEBUGGER_WORKER_UNRESPONSIVE` | A WinDBGRemote control request failed inside the worker boundary or did not answer; its outcome is unknown and is not retried |
| `DEBUGGER_RESUME_COMMAND` | `dbg_cmd` received `g`, `gc`, or `gu`; use `dbg_resume` |
| `DEBUGGER_SHELL_COMMAND` | `dbg_cmd` received a Windows shell command; use `vm_exec` |
| `DEBUGGER_SESSION_NOT_READY` | WinDBGRemote answers, but its session is detached/disconnected/failed |
| `DEBUGGER_TARGET_NOT_RUNNING` | An attached session stayed stopped after permitted boot-break handling |
| `DEBUGGER_SERVICE_UNREACHABLE` | A debugger-side service did not answer `/health` within its phase |
| `VM_OPERATION_UNAVAILABLE` | Portal is not configured |
| `VM_OPERATION_IN_PROGRESS` | Another lifecycle operation is queued or running |
| `VM_OPERATION_NOT_FOUND` | Unknown `operation_id`, or it aged out of the history |
| `VM_RESTORE_UNAVAILABLE` / `VM_RESTORE_FAILED` | Snapshot restore could not start, or failed |
| `VM_RESET_UNAVAILABLE` / `VM_RESET_FAILED` | In-place reset could not start, or failed |
| `VM_RESET_RECONCILE_TIMEOUT` | The reconciliation budget expired before the named phase finished |
| `VM_SCREENSHOT_UNAVAILABLE` | Portal is not configured for screenshots |
| `VM_NOT_FOUND` / `VM_NOT_RUNNING` | `vm_screenshot` was given an unknown or stopped VM |
| `VNC_TIMEOUT` / `VNC_AUTH_REQUIRED` / `VNC_UNREACHABLE` / `VNC_PROTOCOL_ERROR` | The VNC capture could not complete; the message says which stage failed |

## Known limitations

**Software breakpoints (`bp`).** A plain `bp` may not fire reliably on a
dynamically-loaded third-party driver: it patches the instruction byte with
`0xCC` and can miss a module that is not loaded yet. Prefer
`dbg_breakpoint action=set location=module!symbol`, which emits a deferred `bu`
breakpoint that arms on module load, or `hardware=true` for a `ba` execution
breakpoint when the address already resolves.

**USB/IP disconnects during a kernel halt.** While the target is stopped via
`dbg_stop`, USB/IP connections can time out and the simulated device can
disappear from the guest. After resuming, check `usb_status`; if the device is
gone, `usb_simulator_kill` followed by `usb_simulator_attach` reconnects it.
Keep debugger stops short.

**Extension commands can take minutes.** `!drvobj`, `!devobj`, `!object`, and
`!analyze` may spend substantial time resolving symbols or producing output.
The `dbg_cmd` default is three minutes. Keep USB/IP stops as short as the
inspection allows.

**KDNET breakpoint noise.** Under load, `kdnic.sys` can raise a first-chance
`0x80000003` in or near `nt!DbgBreakPointWithStatus`. That is not itself a
bugcheck. `dbg_status` adds a hint when the signature matches; inspect the event
before deciding to resume, and never classify an exception by its numeric code
alone.

**`sxe ld:<module>` timing.** The `sxe ld` event may miss a module that loads
and immediately unloads, for example when the USB stack rejects a device
configuration. Fall back to polling with `lm`.
