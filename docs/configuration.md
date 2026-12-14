# Configuration reference

This is the canonical configuration reference. NTPilot has two host-side YAML
files plus one watchdog YAML on each Windows VM:

| File | Owner | Contains |
|---|---|---|
| `config/portal.yaml` | Portal | Host paths, portal credentials, and all mutable per-VM metadata and service connections |
| `config/live.yaml` | `ntpilot-mcp` | Manager URL/credentials, VM identities, snapshot policy, lab path overrides |
| `C:\lab\config\watchdog.yaml` | Windows watchdog | Commands used to start guest services |

Keep these files private. The checked-in files under `docs/` are templates,
not production secrets.

## Portal

Select the configuration when starting the manager:

```bash
make portal-start VM_MANAGER_CONFIG=/path/to/portal.yaml
# or
portal/bin/vm-server start --config /path/to/portal.yaml
```

There is deliberately no credential environment-variable fallback. Relative
`paths` values resolve from the YAML file's directory.

```yaml
paths:
  vms: ../vms
  isos: ../ISOs

portal:
  address: 127.0.0.1
  port: 8443
  username: nozomi
  password: change-me-manager

machines:
  00000000-0000-4000-8000-000000000001:
    name: win10-debugger
    role: debugger
    ip: 192.168.100.100
    debugger_ip: 192.168.100.100
    audio_device: none
    mac: 52:54:00:00:00:01
    ram_mb: 8192
    vcpus: 4
    services:
      watchdog:
        username: nozomi
        password: change-me-debugger-watchdog
        port: 8444
      winexecutor:
        username: nozomi
        password: change-me-debugger-winexecutor
        port: 8443
      windbgremote:
        username: nozomi
        password: change-me-debugger-windbgremote
        port: 5500
        timeout_ms: 60000
```

| Field | Default | Meaning |
|---|---|---|
| `paths.vms` | repository `vms/` | UUID directories containing disks, install assets, and runtime sockets |
| `paths.isos` | repository `ISOs/` | ISO inventory exposed by the UI |
| `portal.address` | `127.0.0.1` | HTTPS listen address; set explicitly to expose the portal beyond the local host |
| `portal.port` | `8443` | HTTPS listen port |
| `portal.username/password` | `nozomi/nozomi` | Credentials presented by browser, API clients, and MCP |
| `machines.<uuid>.{name,role,ip,debugger_ip,audio_device,mac,ram_mb,vcpus}` | - | Authoritative mutable VM metadata |
| `machines.<uuid>.services.*` | development credentials/standard ports on creation | Credentials and ports the Portal uses for this specific VM |
| `machines.<uuid>.services.windbgremote.timeout_ms` | 60000 | Manager budget for debugger commands on this VM |

On first start the manager creates the file with mode 0660 so its owner and the
shared operations group can update it. It reloads edits by mtime. The UI's
Configuration -> Services panel edits only the selected machine and is enabled
while that VM and its watchdog are reachable. Credential and port changes go
through the watchdog before being saved. Path changes determine startup constants
and require a manager restart.

Relevant process environment:

The `PORT` environment variable remains available as a backwards-compatible
runtime override for development and test harnesses. Normal deployments should
set `portal.port` in the YAML file.

| Variable | Default | Purpose |
|---|---|---|
| `PORT` | value of `portal.port` | HTTPS listen-port override |
| `PORTAL_CERTS_DIR` | `portal/server/certs` | Certificate/key directory |
| `DNSMASQ_LEASES_FILE` | `/var/lib/misc/ntpilot-dnsmasq.leases` | DHCP discovery source; `net-manager` also passes it to dnsmasq, so set the same value for both |
| `NTPILOT_ROOT` | repository root inferred from launcher | Repository root used by the server |

`PORTAL_CONFIG`, `PORTAL_USER`, and `PORTAL_PASS` are rejected rather than
silently ignored. Use the selected YAML file.

## NTPilot MCP

Start with the [production sample](configs/ntpilot-mcp-config-sample.yaml):

```bash
cp docs/configs/ntpilot-mcp-config-sample.yaml config/live.yaml
```

The decoder rejects unknown YAML fields.

```yaml
vm_manager:
  url: "https://127.0.0.1:8443"
  username: "nozomi"
  password: "change-me-manager"
  verify_ssl: false
  debugger_vm: "win10-debugger"
  debuggee_vm: "win10-debuggee"
  debugger_snapshot: "clean-debugger"
  debuggee_snapshot: "clean-debuggee"

lab:
  simulator_dir: 'C:\lab\simulator'
  simulator_listen_addr: '0.0.0.0:3240'
  simulator_bus_id: '1-1'
  usbip_exe: 'C:\Program Files\USBip\usbip.exe'
  usbip_server_port: 3240
```

All `vm_manager` fields are required. Snapshot names are workflow policy for
`vm_restore_async`, even if a deployment normally uses only in-place resets.
`username/password` must match the Portal's `portal` section, not its
`services` section.

The `lab` block is optional; shown values are defaults. It describes the
simulator's guest layout only; programs started with `vm_exec_async_run` live
wherever `vm_upload` put them, so there is no configured program directory. The debugger address is
not configurable here: MCP discovers the current address from the Portal when
the debuggee must connect to the debugger's USB/IP service.

There is a single config template; there is no separate test configuration.
The live test suites (`make test-mcp`, `tools/scripts/tests.sh --external`, and
the Go live tests) read `NTPILOT_LIVE_CONFIG` and default to
`config/live.yaml`. Point that variable at another YAML built from the same
sample when the destructive live tests should run against a different lab
instead of the working one.

### MCP flags and environment

| Flag | Environment | Default | Meaning |
|---|---|---|---|
| `-config` | `MCP_CONFIG` | required | MCP YAML path |
| `-http-addr` | `MCP_HTTP_ADDR` | empty | Streamable HTTP listen address; empty selects stdio |
| `-http-path` | `MCP_HTTP_PATH` | `/mcp` | Streamable HTTP path |
| `-usb` | non-empty `MCP_USB` | false | Register USB simulator and PnP tools |
| `-no-smoke` | - | false | Skip the post-reconciliation startup smoke test |

The HTTP transport also exposes `/healthz` on the same listener. It has no
built-in authentication; bind to loopback or place it behind an authenticated
trusted proxy. The HTTP server allows long responses, but accepted VM mutation
tools detach their work and return an operation ID immediately.

## WinExecutor

WinExecutor is configured entirely by flags written into watchdog's command
array by the installers.

| Flag | Default | Meaning |
|---|---|---|
| `-listen` | `0.0.0.0:8443` | HTTPS listen address |
| `-cert`, `-key` | generated in memory | Certificate/key; both must be supplied together |
| `-basic-user` | generated setup resolves to `nozomi` | Basic-auth username |
| `-basic-pass` | random 32 characters when omitted | Basic-auth password |
| `-storage-root` | current directory | Base for relative file paths; absolute paths remain absolute |
| `-job-output-limit-bytes` | `1048576` | Independent capture limit for stdout and stderr |
| `-shutdown-timeout` | `10s` | Graceful HTTP shutdown budget |

When both auth flags are omitted, startup logs a generated credential. The
installers always pass explicit `nozomi` credentials; ensure those match the
Portal's `services.winexecutor` entry.

## WinDBGRemote and DbgEng helper

### Public service flags

| Flag | Default | Meaning |
|---|---|---|
| `-listen` | `0.0.0.0:5006` | Public HTTPS address; installers use port 5500 |
| `-cert`, `-key` | generated in memory | Certificate/key pair |
| `-basic-user` | `nozomi` when omitted | Basic-auth username |
| `-basic-pass` | random when omitted | Basic-auth password |
| `-shutdown-timeout` | `10s` | HTTP/helper shutdown budget |

### Managed helper flags

| Flag | Default | Meaning |
|---|---|---|
| `-manage-helper` | `true` | Launch and supervise `dbgeng-rest` |
| `-helper-exe` | sibling `dbgeng-rest.exe` | Native helper path |
| `-helper-listen` | `127.0.0.1:5007` | Loopback helper address |
| `-helper-log` | empty | File receiving helper stdout/stderr |
| `-kernel-connection` | empty | DbgEng connection, e.g. `net:port=50000,key=1.2.3.4` |
| `-symbol-path` | empty | Symbol path passed to the helper |
| `-extension-path` | helper default | WinDbg extension search path |
| `-startup-timeout` | `10m` | Kernel-session startup budget |
| `-command-timeout` | `3m` | Default command budget |

The installer uses `0.0.0.0:5500`, a loopback helper on 5007, a helper log in
`C:\lab\logs`, and `_NT_SYMBOL_PATH` in watchdog's child environment.

### External helper mode

For development, set `-manage-helper=false` and provide:

| Flag | Meaning |
|---|---|
| `-backend-url` | Base URL of an independently managed helper |
| `-backend-basic-user` | Optional helper Basic-auth username |
| `-backend-basic-pass` | Optional helper Basic-auth password |

Do not expose the normal managed helper externally; it intentionally binds
loopback and relies on WinDBGRemote for TLS, authentication, and recovery.

## Watchdog

```yaml
check_interval_sec: 15
api:
  listen: "0.0.0.0:8444"
  basic_user: "nozomi"
  basic_pass: "secret"
  install_dir: 'C:\lab'
  task_name: "NTPilot-Watchdog"
services:
  - name: winexecutor
    command:
      - 'C:\lab\bin\winexecutor.exe'
      - '-listen'
      - '0.0.0.0:8443'
      - '-basic-user'
      - 'nozomi'
      - '-basic-pass'
      - 'secret'
    cwd: 'C:\lab'
    env: {}
    max_restarts: 0
```

| Field | Default | Meaning |
|---|---|---|
| `check_interval_sec` | `10` | Child-process check interval |
| `api.listen` | `0.0.0.0:8444` | Management API address; the watchdog opens the matching firewall rule |
| `api.basic_user` / `api.basic_pass` | `nozomi` / `nozomi` | Management API Basic credentials |
| `api.cert_file` / `api.key_file` | generated self-signed | Management API TLS material |
| `api.install_dir` | `C:\lab` | Installation root holding `bin`, `config`, and `updates` |
| `api.task_name` | `NTPilot-Watchdog` | Scheduled task the update helper ends and restarts |
| `services[].name` | required operationally | Unique log/map name |
| `services[].command` | required | Executable and argv array; no shell parsing |
| `services[].cwd` | inherited | Working directory |
| `services[].env` | inherited plus entries | Child environment additions |
| `services[].max_restarts` | `0` | Maximum restarts; zero means unlimited |
| `services[].health_url/user/pass` | parsed but not acted upon | Reserved fields; current watchdog uses process exit only |

Run with `watchdog.exe -config C:\lab\config\watchdog.yaml`. The role
installers generate this file and an `NTPilot-Watchdog` SYSTEM scheduled task.
An installation whose YAML has no `api:` block still starts: every field above
falls back to its default. The management API serves the portal's service
settings and the [remote updater](remote-updates.md).

## Installer inputs

The debugger batch installer accepts positional values:

```text
install-debugger.bat [WINEXEC_PASSWORD] [WINDBG_PASSWORD]
                     [KERNEL_CONNECTION] [SYMBOL_PATH]
```

The debuggee installer accepts the WinExecutor password as its first argument
and reads KDNET settings from `NTPILOT_HOSTIP`, `NTPILOT_PORT`, and
`NTPILOT_KEY`. Set these in the unattended creation environment or before a
manual install. The currently scripted fallback host IP is `192.168.1.108`;
the standard QEMU debugger address is `192.168.100.100`, so deployments should
pass it explicitly rather than rely on the fallback.

## Host VM/network variables

The Node backend also accepts implementation-level overrides useful for custom
hosts:

| Variable | Typical default | Consumer |
|---|---|---|
| `NTPILOT_BRIDGE_DEV` | `br-winlab0` | VM/network backend |
| `NTPILOT_TAP_PREFIX` | `tap-winlab` | VM/network backend |
| `NTPILOT_VNC_BIND` | `127.0.0.1` | QEMU launcher |
| `NTPILOT_VNC_OPTS` | `lossy=on` | QEMU VNC encoding options |
| `QEMU_IMG_BIN` | `qemu-img` | VM creation and snapshots |
| `QEMU_SYSTEM_BIN` | `qemu-system-x86_64` | VM lifecycle |

Prefer the YAML files and Make targets for normal deployments. These variables
exist for split-host/container setups and test harnesses.
