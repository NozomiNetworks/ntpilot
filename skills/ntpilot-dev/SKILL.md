---
name: "ntpilot-dev"
description: "Build, run, test and debug the NTPilot monorepo (MCP server, Portal, Windows guest services), and maintain the live Windows kernel-debug lab. Use when running test suites, changing the MCP or portal, deploying guest binaries, recreating snapshots, or diagnosing lab infrastructure failures."
metadata:
  author: "ntpilot"
---

# Developing the NTPilot lab

This skill is about the lab itself: building it, testing it, and diagnosing it when it misbehaves.

Three things live here, and they are debugged differently:

| Component | Where | Language |
|---|---|---|
| **MCP server** | `tools/` | Go, runs on this host |
| **Portal** | `portal/server/server.js` | Node, runs on the **VM host** |
| **Guest services** | `C:\lab\bin` on each Windows VM | Go (`winexecutor`, `windbgremote`, `watchdog`) + C++ (`dbgeng-rest`) |

## Topology

| VM | Role | IP | WinExecutor | WinDBGRemote |
|---|---|---|---|---|
| `win10-debugger` | debugger (runs `windbgremote` + `dbgeng-rest.exe`) | `192.168.100.100` | `:8443` | `:5500` |
| `win10-debuggee` | kernel target | `192.168.100.24` | `:8443` | — |
| `win11-debuggee` | kernel target (spare) | dhcp | `:8443` | — |

The portal manages the QEMU guests at `:8443`. **Reach it at `https://172.17.0.1:8443` from inside a dev container**, `https://127.0.0.1:8443` on the VM host itself.

**Credentials everywhere:** `nozomi:nozomi` (HTTP Basic). All TLS is self-signed, so always use `-k` / `verify_ssl: false`. Kernel transport is KDNET: the debuggee sends to `net:port=50000,key=1.2.3.4` on the debugger (UDP 50000).

The debugger is a two-tier stack: `windbgremote` (Go, terminates TLS/auth on `:5500`) **launches and supervises** `dbgeng-rest.exe` on loopback `:5007`, which drives `dbgeng.dll` over KDNET. `dbgeng-rest` is not reachable off-box by design.

## Everything goes through the Portal

The MCP **never** addresses a guest directly and holds no guest credentials. It talks only to the Portal, which resolves VM names against its own inventory and substitutes the guest credentials it owns:

```
/api/vms/:name/services/winexecutor/...     (health, files/*, process/*, reset)
/api/vms/:name/services/windbgremote/...    (health, attach, detach, target/*, command, step, reset)
```

Only explicitly registered routes are reachable. There is no "direct mode": a config with guest URLs is rejected. For direct-to-guest work use the CLIs below; they are separate tools and exist precisely for that.

## Credentials

Every secret the **portal** uses lives in `config/portal.yaml`: both what callers present to reach the portal, and what the portal presents to the guest services:

```yaml
portal:
  username: nozomi
  password: nozomi
services:
  winexecutor:  { username: nozomi, password: nozomi, port: 8443 }
  windbgremote: { username: nozomi, password: nozomi, port: 5500, timeout_ms: 60000 }
```

A copyable sample with every field documented lives at `docs/configs/portal-config-sample.yaml`. The file is created with defaults on first start, written mode `600`, and never committed (`/config/` is gitignored). It owns VM metadata, VM and ISO directory paths, and guest-service settings. Edit it and restart the portal, or use the unified configuration APIs. Select another file with `bin/vm-server start --config <file>` or `make portal-start VM_MANAGER_CONFIG=<file>`; setting `PORTAL_CONFIG`, `PORTAL_USER`, or `PORTAL_PASS` is a startup error rather than a silent downgrade.

Two things it deliberately does **not** cover:

- **The CLIs** read their own `WINEXEC_PASS` / `WINDBG_PASS` (or `-pass`); only the user defaults to `nozomi`. Those names are also what the portal used to read, so the portal warns (but still starts) when it sees them, since exporting one for a CLI and then restarting the portal from the same shell is normal.
- **The MCP's** `config/live.yaml` carries its own `vm_manager.username`/`password` for reaching the portal. Those must match `portal.username`/`password` above; nothing enforces it, and a mismatch shows up as 401s from every proxied call.

## Config

`config/` is gitignored; `config/live.yaml` is the working lab config. There is no `mode:` key: the decoder is strict (`KnownFields(true)`), so an unknown key is a hard error.

```yaml
vm_manager:
  url: "https://172.17.0.1:8443"
  username: nozomi
  password: nozomi
  verify_ssl: false
  debugger_vm: win10-debugger
  debuggee_vm: win10-debuggee
  debugger_snapshot: clean
  debuggee_snapshot: clean
```

An optional `lab:` block overrides guest paths (`simulator_dir`, `usbip_exe`, …); defaults are the standard `C:\lab` layout. The debugger's USB/IP address is discovered from the Portal at runtime, never pinned in config.

## Build and run

```bash
make build            # everything
make ntpilot-mcp              # just the MCP binaries
make busbip-sample    # the USB/IP simulator the live tests need
make fmt vet          # fmt covers Go, C++ (clang-format) and JS (prettier)
make fmt-check        # what CI runs: reports drift without rewriting
```

Formatting is configured at the repository root: `.clang-format` for
`tools/native/dbgeng-rest`, and `.prettierrc.json` / `.prettierignore` for the
portal's JavaScript. `make fmt-cpp` skips with a warning when `clang-format` is
absent; `make fmt-check` fails instead, because a check that silently skips is
worse than no check.

Run the MCP:

```bash
./tools/build/ntpilot-mcp-linux-x64 -config config/live.yaml -http-addr 127.0.0.1:8747 -http-path /mcp
# add -usb to expose the USB/simulator tool surface
```

## Test

```bash
make test              # Portal suite + MCP unit + MCP external (destructive)
make test-portal   # portal: node --check, npm test, bash -n, snapshot tests
make test-mcp-unit     # Go vet + unit tests (live tests skipped)
make test-mcp-external # live suite, restores snapshots first
```

Or drive the MCP suite directly; unknown flags are forwarded to `go test`:

```bash
tools/scripts/tests.sh --unit
tools/scripts/tests.sh --external --reset               # --reset = hard-reset bootstrap first
tools/scripts/tests.sh --external -run TestLiveSmokeTest
```

`--external` runs a preflight that checks the Portal endpoint, both WinExecutors and WinDBGRemote, attaches or resets a detached debugger session, and waits for the debuggee to answer (it resumes a target stopped at a boot break). A full `--external --reset` run is ~25 min: two snapshot restores for the bootstrap and `TestLiveRestoreLab`, plus four more VM lifecycle operations in the tool suite. It is **destructive** to lab state.

Portal tests alone:

```bash
cd portal/server && npm test
```

## Interacting with the lab

Two host-side CLIs wrap the guest services; prefer them over hand-rolled HTTP. Build with `make -C tools winexec-cli windbg-cli`.

### Drive the kernel debugger with `windbg-cli`

```bash
export WINDBG_PASS=nozomi          # WINDBG_USER defaults to nozomi
D=192.168.100.100:5500

windbg-cli $D health | status | attach | detach | reset
windbg-cli $D stop                 # break in (aliases: interrupt, break)
windbg-cli $D run k                # command while stopped
windbg-cli $D run !analyze -v
windbg-cli $D step pt              # p|t|pt|tt|pa|wt — resumes execution
windbg-cli $D resume
```

- **Attach is non-breaking and never fails on liveness.** It arms KDNET, reports `attached/running`, and leaves the target running so a later `stop` can break in. Riding through boot-time break-ins is the orchestrator's job.
- **`run` rejects resume-like commands** (`g`, `t`, `p`, `q`, …) with `COMMAND_REJECTED`; use `step` / `resume`.
- **`TARGET_UNRESPONSIVE`** = attached locally but the target is not answering on the transport (offline, rebooting, or parked at a post-dump bugcheck; `resume` there is unrecoverable without a power cycle).
- A session stuck at `starting`, or repeated failures, is a **diagnostic signal**: read the helper logs; don't paper over it.

Full REST contract: [dbgeng-api.md](../../docs/dbgeng-api.md).

### Run commands and files on the guests with `winexec-cli`

Processes run as `NT AUTHORITY\SYSTEM`. Remote paths are `host:port:path` (`C:\…`, `C:/…`, `/c/…`).

```bash
export WINEXEC_PASS=nozomi         # required; WINEXEC_USER defaults to nozomi

winexec-cli exec 192.168.100.24:8443 cmd /c "hostname & whoami"
winexec-cli ls '192.168.100.100:8443:/c/lab/logs'
winexec-cli cp '192.168.100.100:8443:/c/lab/logs/dbgeng-rest.log' ./
winexec-cli cp ./payload.exe '192.168.100.24:8443:C:/temp/payload.exe'
winexec-cli ps1 192.168.100.24:8443 ./apply.ps1 arg1      # -detach for long scripts
```

`findstr` treats spaces as multiple patterns and `dir /s C:\` can time out, so prefer targeted PowerShell. Default `exec` timeout is 30s (`-timeout`).

### Manage the VMs over the portal HTTP API

```bash
P='curl -sk -u nozomi:nozomi https://172.17.0.1:8443'
$P/api/vms | python3 -m json.tool                      # inventory: role, live IP, RUNNING/STOPPED
curl -sk -u nozomi:nozomi -X POST $URL/api/vms/win10-debuggee/{start,stop,reset}
$P/api/vms/win10-debuggee/snapshots
curl -sk -u nozomi:nozomi -X POST .../snapshots -d '{"snapshot":"before-test"}'
curl -sk -u nozomi:nozomi -X POST .../snapshots/before-test/restore
curl -sk -u nozomi:nozomi -X DELETE .../snapshots/before-test
```

`stop` SIGTERMs QEMU: a power cut from the guest's point of view, not a clean shutdown.

## Changing the portal

`server.js` runs on the VM host, started by `portal/bin/vm-server` (pid/log in `portal/server/`). **Editing the file changes nothing until it is restarted.** This has cost real debugging time:

```bash
make portal-restart      # or: portal/bin/vm-server restart
```

Confirm it took: the pid in `portal.pid` must be newer than `server.js`'s mtime. A dev container usually cannot signal the host process, so the restart may have to be run on the host.

**Moving or renaming the portal directory needs the same restart.** Node resolves `__dirname` once at load, so a running server keeps its loaded modules and old absolute paths until it is restarted.

VM inventory is cached ~1s (`VM_INVENTORY_TTL_MS`) because building it scans the process table and probes monitor sockets. Lifecycle handlers invalidate it explicitly. The WebSocket VNC allowlist deliberately bypasses the cache.

## Deploying new guest binaries

```bash
portal/bin/update-remotes --config config/portal.yaml --insecure --report report.json
# --roles debugger    limit scope
# --no-build          deploy existing tools/build/remote-update artifacts
```

The config is `portal.yaml`, the manager's authoritative machine and service database. The updater contacts watchdog directly with each machine's maintenance credentials; watchdog is not exposed through the manager proxy.

Needs `go`, `cmake`, and `x86_64-w64-mingw32-g++-posix`. It stages under `C:\lab\updates\<id>`, verifies hashes, swaps binaries via a temporary SYSTEM task, keeps a `backup`, and rolls back if unconfirmed. Services disconnect briefly and the debugger session is lost and re-attached. See `docs/remote-updates.md`.

**Then recreate the snapshots, or the update is silently undone.** The `clean` snapshots contain the old binaries, so the next `--external --reset` restores them and reverts everything:

1. Shut the guests down **from inside** (`shutdown /s /t 0` via WinExecutor), debuggee first. Check `powercfg /a` first; if hibernation were enabled, Fast Startup would make this a hibernate and change restore semantics from cold boot to resume. On this lab hibernation is off, so it is a true full shutdown and gives a cleaner disk than the portal's power-cut `stop`.
2. Wait for both to report `STOPPED`.
3. `DELETE` then re-`POST` the `clean` snapshot on each VM.
4. Start both, confirm the three services answer `/health`, then run the suite.

Snapshot type matters: created while the VM is **stopped** you get a disk-only snapshot (`vmSize: 0 B`), which is what the suite expects; created while **running** you get a live snapshot carrying RAM, which restores by resuming rather than cold-booting.

Verify what is actually deployed (Go binaries carry their build stamp):

```bash
go version -m tools/build/remote-update/windbgremote.exe | grep vcs.
# vcs.modified=true means it was built from a dirty tree and cannot be reconstructed
```

Then hash the guest copies and compare:

```bash
winexec-cli exec 192.168.100.100:8443 powershell -Command \
  "Get-ChildItem C:\lab\bin\*.exe | %{ (Get-FileHash \$_.FullName -Algorithm SHA256).Hash.ToLower() + '  ' + \$_.Name }"
```

## Diagnostics

Guest logs live in `C:\lab\logs`; the service list and launch flags are in `C:\lab\config\watchdog.yaml`.

| File | What it holds |
|---|---|
| `watchdog.log` | **windbgremote's own stdout**, timestamped and `windbgremote`-prefixed — including helper-restart reasons |
| `dbgeng-rest.log` | the helper's narrative log (windbgremote pipes it via `-helper-log`) |
| `dbgeng-rest-debug.log` | verbose engine trace |
| `watchdog-launcher.log` | watchdog startup |

```bash
winexec-cli exec 192.168.100.100:8443 powershell -Command \
  "Select-String -Path C:\lab\logs\watchdog.log -Pattern 'helper restart|session recovery' | Select -Last 10"
```

**Helper restarts are normal, not crashes.** windbgremote deliberately replaces `dbgeng-rest` and logs why. Two ordinary causes, both consequences of the debuggee going away; expect several per live run:

- `attached session became disconnected` — the debuggee rebooted (bugcheck or VM reset) and KDNET dropped.
- `worker unresponsive: engine worker did not respond within 9000ms; it is likely blocked in an un-preemptable transport wait` — the target was power-cut mid-operation and the DbgEng worker thread wedged; the process is replaced because the wait cannot be interrupted.

Neither surfaces as an error to the MCP, because neither is a failure.

## Gotchas

- **`attached/running` is not proof the target is alive.** A kernel attach arms KDNET without reaching the target, and DbgEng then answers GO from cache. Trust `target_reachable` + `last_wire_event_at`, and note that polling `/target/status` is a local read that generates **no** wire traffic: it can never turn a cached GO into evidence. Only an operation that crosses the wire (a break-in) can.
- **Timeouts must nest strictly outward.** Each layer has to outlast the one inside it, or the inner component's typed error is replaced by a meaningless transport error. For `dbg_cmd` with `timeout_ms = T`: helper watchdog `T` < windbgremote `T+30s` < portal proxy `T+35s` < MCP tool budget `T+60s`. Shrinking any margin below the one it wraps converts recoverable `WORKER_UNRESPONSIVE` into `SERVICE_UNREACHABLE` and hides managed recovery.
- **Node ≥19 gives `https.globalAgent` a 5s socket timeout.** Omitting `timeout` on a request does **not** mean unbounded: the socket inherits it and `req.on('timeout')` fires at 5s. The portal uses a dedicated agent (`timeout: 0`) for guest calls; any new outbound call must do the same or it silently caps at 5s.
- **Only one debugger can hold UDP 50000.** A leftover `dbgeng-rest.exe` blocks a new attach: `netstat -ano -p udp | findstr 50000`. The job object + stdin lifeline normally handle this when windbgremote exits.
- **State desync after heavy stepping.** DbgEng may reject commands with `Execute failed (hr=0x80040205)` though the cache says "stopped"; `windbg-cli $D reset` clears it. Consecutive stepping from the interrupt landing (`nt!DbgBreakPointWithStatus`) is pathological; set a breakpoint in real code and step there.
- **qcow2 bloat.** A debuggee with `CrashDumpEnabled=1` writes a ~RAM-sized `MEMORY.DMP` plus pagefile per bugcheck, and internal snapshots force copy-on-write, so the file only grows. Reclaim with the VM stopped: delete the snapshot, then `qemu-img convert` to a fresh qcow2. `qemu-img info --force-share` shows real vs virtual size. A small/kernel dump (`CrashDumpEnabled` 3/2) stops the bleeding.
