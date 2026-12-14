---
name: ntpilot-cli
description: Drive the NTPilot lab from the shell with ntpilot-cli. Use for scripted or one-shot lab operations; covers VM lifecycle, snapshots, screenshots, guest command execution, and WinDbg control, with flags, exit codes, and state rules.
metadata:
  author: ntpilot
---

# NTPilot CLI

`ntpilot-cli` is the config-aware command-line client for the NTPilot lab. It
loads the same YAML configuration as `ntpilot-mcp`, talks to the Portal, and
runs the orchestrator code paths that back the MCP tools.

Typical uses are scripted sequences (loops, pipes, retries) and one-shot
operations that do not need a running MCP server.

## Build and configuration

```bash
make ntpilot-cli                        # builds tools/build/ntpilot-cli
```

Every invocation needs the MCP YAML configuration:

```bash
CLI=./tools/build/ntpilot-cli
$CLI -config config/live.yaml vm list   # explicit config
export MCP_CONFIG=config/live.yaml      # or set it once for the session
$CLI vm list
```

Global flags: `-config <path>` (or `MCP_CONFIG`), and `-json` to print
structured results as JSON instead of human-readable text.

Confirm the setup with `vm list`: it prints `NAME`, `ROLE`, `STATUS`, and `IP`
from Portal inventory. A failure here usually means a wrong URL or credential
in the config, or the Portal is not running.

## Machine selectors

- `debugger` and `debuggee` resolve to the configured VM names.
- `vm` subcommands also accept any literal VM name from the inventory.
- `dbg` commands take no machine argument: they always act on the debugger
  session.

## Command reference

### VM lifecycle and snapshots

| Command | Effect |
|---|---|
| `vm list` | Inventory of all machines with role, status, and IP |
| `vm status <vm>` | One VM's full record (use `-json` to parse it) |
| `vm start\|stop <vm>` | Power the VM on or off |
| `vm reset <debugger\|debuggee>` | In-place reboot, preserving the disk |
| `vm restore <debugger\|debuggee\|both>` | Replay the snapshot named in the config; `both` restores the debuggee first |
| `vm snapshot list <vm>` | List snapshots; `CONFIGURED` marks the one restore uses |
| `vm snapshot create <vm> <snapshot>` | Create a snapshot (never edits the config) |
| `vm snapshot restore <debugger\|debuggee> <snapshot>` | Restore an explicit snapshot |
| `vm snapshot delete [-force] <vm> <snapshot>` | Delete; the snapshot configured for a machine needs `-force` |
| `vm screenshot [-o path] [-scale f] [-max-width px] [-compress-level 0-9] <vm>` | Capture the display; default output `screenshot-<vm>.png`, `-o -` writes the PNG to stdout |

`reset`, `restore`, and `snapshot restore` wait for the same post-operation
reconciliation before returning.

### Guest execution

| Command | Effect |
|---|---|
| `exec [-timeout duration] <machine> <command> [args...]` | Run to completion (default 30s, also the guest runtime limit) and print captured output |
| `exec async run [-cwd path] [-env KEY=VALUE]... <machine> <command> [args...]` | Start without waiting; returns a `job_id` |
| `exec async status <machine> <job-id>` | Poll state and captured output |
| `exec async kill <machine> <job-id>` | Stop a job; killing an already-exited job is a successful no-op |

Use `exec async run` for anything long-running (a PoC, a fuzzer, a service),
then poll `exec async status`. On the debuggee, a kernel crash during startup
is reported in the run result as a `warning` with `bsod_detected`.

### Debugger console (WinDbg)

| Command | Effect |
|---|---|
| `dbg status` | Target state, stop reason, and hint |
| `dbg stop` | Break into the target |
| `dbg attach\|detach` | Attach or release the kernel session |
| `dbg resume [-wait duration]` | Resume; `-wait` (0 to 10m) blocks until the next stop |
| `dbg cmd [-timeout duration] <WinDbg command>` | Run one WinDbg command (default 3m); requires a stopped target |

`dbg cmd` rejects execution-resuming commands (`g`, `gc`, `gu`) and Windows
shell commands. Use `dbg resume` and `exec` for those.

## Exit codes and output

- `0`: success.
- `1`: API or operation error; the message usually carries a stable code such
  as `DEBUGGEE_STOPPED` or `JOB_NOT_FOUND`.
- `2`: usage error.
- `exec` propagates the guest command's exit code; `124` when it times out.
- Warnings and command stderr go to stderr, so stdout stays parseable.
  `-json` makes stdout machine-readable for scripted checks.

## State rules

- A CLI invocation runs no startup reconciliation or smoke test; it executes
  the requested command immediately. Check `dbg status` first when
  lab state is uncertain.
- Job IDs belong to WinExecutor: they stay valid across separate CLI
  invocations and are lost when that WinExecutor or its VM restarts. Always
  pass the originating machine with a job ID.
- A stopped target makes debuggee guest services unreachable; debuggee
  commands fail fast with `DEBUGGEE_STOPPED`. Resume with `dbg resume` first.
- A debuggee job polled while the kernel is halted reports
  `frozen_at_breakpoint`; cross-check `dbg status`, resume, then poll again.
- A snapshot taken from a running VM includes memory and device state; stop
  the VM first for a disk-only baseline. Restoring the snapshot configured for
  a machine destroys everything written after it.

## Typical sequences

Check the lab, run a PoC, and collect its output:

```bash
CLI=./tools/build/ntpilot-cli
$CLI vm list
$CLI dbg status
$CLI exec async run debuggee 'C:\Temp\poc.exe'
$CLI exec async status debuggee job-7
$CLI exec async kill debuggee job-7
```

Reset to a clean baseline between tests, then confirm the target runs:

```bash
$CLI vm restore both
$CLI dbg status
```

Take a screenshot as evidence:

```bash
$CLI vm screenshot -o /tmp/debuggee.png debuggee
```

## References

- [Components: NTPilot CLI](../../docs/components.md): behavior details and
  reconciliation semantics (section "NTPilot CLI").
- [MCP compilation and configuration](../../docs/mcp-setup.md): the YAML this
  tool reads.
- [MCP tool reference](../../docs/mcp-tools.md): the stable error codes CLI
  operations can surface.
