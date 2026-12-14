# Installation and deployment guide

For the shortest supported path, use the [quick start](quick-start.md).
For existing Windows installations, use the [remote update script](remote-updates.md) to build and deploy current tools while preserving configuration and retaining rollback backups.

> **This guide documents manual installation.** Machines created through the
> Portal with `make vm-create` need none of the Windows setup below: the
> role-specific unattended installer runs at first logon and already enables
> kernel debugging and installs every guest service. With those machines you
> only need the Linux-side steps: Portal setup, then
> [MCP compilation and configuration](mcp-setup.md). The Windows sections
> below serve as reference for what the installers did.

This guide documents the **current recommended setup** for this project:

- **one Linux host running the Portal and QEMU**
- **two Windows VMs** managed as one lab:
  - a **debugger** Windows VM
  - a **debuggee** Windows VM
- the Linux host also builds and runs `ntpilot-mcp`

The MCP workflow assumes **clean qcow2 snapshots exist for both VMs**. Those
snapshots are what `vm_restore_async` replays, so they are required even in a
lab that normally uses in-place resets.

## Table of contents

1. [Overview](#overview)
2. [Lab topology](#lab-topology)
3. [What the user must do](#what-the-user-must-do)
4. [Host prerequisites and initialization](#host-prerequisites-and-initialization)
5. [Portal and network setup](#portal-and-network-setup)
6. [VM creation and clean snapshots](#vm-creation-and-clean-snapshots)
7. [Build artifacts and installers](#build-artifacts-and-installers)
8. [Debuggee machine setup](#debuggee-machine-setup)
9. [Debugger machine setup](#debugger-machine-setup)
10. [Verification checklist](#verification-checklist)
11. [Troubleshooting](#troubleshooting)
12. [Handling reboots](#handling-reboots)
13. [Automated installation scripts](#automated-installation-scripts)
14. [Service persistence options](#service-persistence-options)
15. [Uninstallation](#uninstallation)

---

## Overview

### Current recommended deployment

The current setup is:

- **Portal** manages the Windows lab VMs, guest-service proxying, lifecycle, and snapshots
- **Debugger VM** runs:
  - `winexecutor.exe`
  - `windbgremote.exe`
  - `dbgeng-rest.exe` (managed by WinDBGRemote)
  - `watchdog.exe`
- **Debuggee VM** runs:
  - `winexecutor.exe`
  - `watchdog.exe`
  - USB/IP client
  - Windows kernel debugging enabled
- **Linux/QEMU host**:
  - runs the Portal
  - builds and runs `ntpilot-mcp`
  - stores the YAML config containing Portal access plus debugger/debuggee VM and snapshot names

### Why the Portal matters

The MCP server reaches WinDBG and WinExecutor through the Portal, which also owns VM lifecycle:

- **`vm_reset_async`** with `machine=debugger` or `machine=debuggee`: start an
  in-place VM reboot without restoring a snapshot
- **`vm_restore_async`** with `machine=debugger`, `debuggee`, or `both`: start
  restoring those VMs to the snapshots named in the MCP config and power them
  back on

Both mutation tools return an operation ID immediately. Poll
`vm_operation_status` until it reports `succeeded` or `failed`; the background
operation includes service readiness and debugger reconciliation.

Because of that, the **`vm_manager:` block is mandatory** in the MCP YAML config.

### Standard Windows directory layout

Both Windows VMs use:

```text
C:\lab\
+-- bin\         Executables
+-- config\      YAML configuration files
+-- logs\        Service logs
+-- simulator\   Simulator binaries (debugger, configured in the MCP YAML)
+-- poc\         Scratch directory the debuggee installer creates for test
|                binaries; a convention, not MCP configuration
`-- updates\     Staged tool updates and rollback backups
```

`vm_upload` writes wherever it is told, so `C:\lab\poc` is only a convenient
default for programs started with `vm_exec_async_run`.

---

## Lab topology

A typical deployment looks like this:

```text
Linux/QEMU Host
+-- Debugger VM (Windows)
|   +-- WinExecutor      https://<debugger-ip>:8443
|   `-- WinDBGRemote     https://<debugger-ip>:5500
`-- Debuggee VM (Windows)
    `-- WinExecutor      https://<debuggee-ip>:8443

Portal
+-- Controls QEMU lifecycle and qcow2 snapshots
+-- Discovers and proxies debugger/debuggee guest services
`-- Receives requests from ntpilot-mcp
```

The debugger and debuggee must be able to communicate for **kernel debugging** and for **USB/IP-based simulator attach**.

---

## What the user must do

For a working lab, the user must complete all of the following:

1. **Create the debugger and debuggee VMs with the Portal**
2. **Create clean snapshots** for both VMs
3. **Set up Windows kernel debugging** between the debugger and debuggee
   (automatic with `make vm-create`; manual steps below)
4. **Build the repo artifacts** so the Windows installers and Linux MCP binaries exist in `tools/build/`
5. **Install the generated debugger/debuggee installers** on the Windows VMs
   (automatic with `make vm-create`; manual steps below)
6. **Build `ntpilot-mcp` on the Linux host** with `make ntpilot-mcp`
7. **Fill in the MCP YAML file** with the Portal URL, credentials, VM names, and snapshot names
8. **Run the MCP server over streamable HTTP**

Steps 6-8 (building, configuring, and running the MCP server) are covered in
[MCP compilation and configuration](mcp-setup.md).

---

## Host prerequisites and initialization

The build requires Git, Go, Node.js 22.12 or newer with npm, CMake, a
POSIX-thread MinGW-w64 C++ compiler, curl, and Python 3. To run VMs, you also
need `qemu-img`, `qemu-system-x86_64`, KVM access, `ip`, dnsmasq, and permission to
create TAP/bridge devices and firewall/NAT rules. On Debian and Ubuntu, install
dnsmasq from `dnsmasq-base`: the `dnsmasq` package also starts a system service
that takes port 53 on every address and stops the lab network from starting
(see [Port 53 or 67 already in use](network.md#port-53-or-67-already-in-use)).

On a fresh clone:

```bash
make init
```

This checks tools, initializes submodules, runs `npm ci`, creates ignored data
directories, builds missing guest installer archives, and builds the sample
USB simulator. It deliberately does not install host packages, create a
privileged network, or download Windows installation media.

Put an x86-64 Windows 10 or Windows 11 ISO under `ISOs/`. Keep the repository
and especially `config/`, `vms/`, and generated certificates on storage
accessible only to lab administrators.

---

## Portal and network setup

Create the isolated bridge/TAP network:

```bash
make network-up
make network-status
```

Run these as the lab user, not under `sudo`: `net-manager` calls `sudo -n` for
the commands that need root, and the TAP devices it creates belong to whoever
runs it. The [privilege model](network.md#privilege-model) explains why and
what the required sudoers entry allows.

The standard bridge is `br-winlab0` on `192.168.100.0/24`. dnsmasq leases
debuggee addresses below `.100`; the debugger defaults to the static
`192.168.100.100`. The script enables outbound IPv4 VM access and NAT, blocks
new inbound VM connections, and blocks IPv6 forwarding involving the VM bridge.
Other traffic follows the existing host/Docker firewall rules.
It requires both `iptables` and `ip6tables`; direct host-to-VM access is preserved. Review the
[network guide](network.md) before changing these assumptions.

Start the Portal:

```bash
make portal-start
```

Its first start creates `config/portal.yaml` with development credentials.
Edit that file to set unique portal and guest-service passwords, then restart:

```bash
make portal-restart
```

If configuration or VM/ISO storage belongs elsewhere, copy the
[Portal sample](configs/portal-config-sample.yaml) and use:

```bash
make portal-start VM_MANAGER_CONFIG=/absolute/path/portal.yaml
```

The web UI is normally `https://127.0.0.1:8443`. The generated certificate is
self-signed. See the [configuration reference](configuration.md#portal)
for every field and reload rule.

---

## VM creation and clean snapshots

Build/stage installers before creating VMs; `make init` already does this when
the ZIPs are absent:

```bash
make installers
```

Create the role pair:

```bash
make vm-create NAME=win10-debugger \
  ISO=ISOs/your-windows-x64.iso ROLE=debugger

make vm-create NAME=win10-debuggee \
  ISO=ISOs/your-windows-x64.iso ROLE=debuggee \
  VM_ARGS='--debugger-ip 192.168.100.100'
```

`vm-create` renders a role-specific unattend file, attaches the corresponding
installer payload, creates a 64 GiB qcow2 disk, and starts installation. VM
names may contain letters, digits, underscore, and dash. Use `VM_ARGS` for
`--cpu`, `--ram`, `--ip`, `--debugger-ip`, or an explicit VNC display.

Wait for Windows setup, first-logon provisioning, service startup, and any
required reboot. Verify the three guest services through the Portal before
capturing the baseline. Then create offline clean snapshots:

```bash
portal/bin/vm-manager stop win10-debugger
portal/bin/vm-manager snapshot create win10-debugger clean-debugger
portal/bin/vm-manager start win10-debugger

portal/bin/vm-manager stop win10-debuggee
portal/bin/vm-manager snapshot create win10-debuggee clean-debuggee
portal/bin/vm-manager start win10-debuggee
```

Snapshot names must exactly match the later MCP YAML. Stopping first creates a
disk-only baseline rather than capturing transient RAM/debugger state. The web
UI exposes equivalent operations.

---

## Build artifacts and installers

From the repo root:

```bash
make build
```

This populates `tools/build/` and stages the unattended payloads under `portal/installers/`:

- `portal/installers/debugger-installer.zip`
- `portal/installers/debuggee-installer.zip`
- `tools/build/winexecutor.exe`
- `tools/build/windbgremote.exe`
- `tools/build/dbgeng-rest.exe`
- `tools/build/watchdog.exe`
- `tools/build/ntpilot-mcp-linux-x64`
- `tools/build/ntpilot-mcp-linux-arm64`
- `tools/build/ntpilot-cli`

The two installer ZIPs are the normal way to provision the Windows machines.

### What to install on each Windows VM

- On the **debugger VM**, use `portal/installers/debugger-installer.zip`
- On the **debuggee VM**, use `portal/installers/debuggee-installer.zip`

Unzip each archive on the target machine and run the included `.bat` installer as **Administrator**.

---

## Debuggee machine setup

> Manual installation only; see the note at the top of this guide.

### 1. Enable kernel debugging

Open an **elevated** command prompt:

```cmd
bcdedit /debug on
bcdedit /dbgsettings net hostip:<DEBUGGER_IP> port:50000 key:1.2.3.4
bcdedit /set testsigning on
```

Replace `<DEBUGGER_IP>` with the debugger VM's IP address.

Reboot the machine after applying these settings.

> After enabling kernel debugging, the debuggee can stop during boot until the debugger resumes it. This is expected.

The automated `install-debuggee.bat` script also configures the kernel debugger endpoint. Its scripted fallback values are:

- `NTPILOT_HOSTIP=192.168.1.108`
- `NTPILOT_PORT=50000`
- `NTPILOT_KEY=1.2.3.4`

The standard QEMU debugger address is `192.168.100.100`, so pass
`NTPILOT_HOSTIP` explicitly (the role-specific unattended setup does this)
rather than relying on the legacy fallback.

### 2. Install the debuggee installer

Use the generated debuggee installer package:

- unzip `portal/installers/debuggee-installer.zip`
- run `install-debuggee.bat` as **Administrator**

This installs:

- `winexecutor.exe`
- `watchdog.exe`
- optional `notmyfaultc64.exe` when present
- optional `USBip-0.9.7.7-x64.exe` when present
- watchdog scheduled task and config

### 3. Verify USB/IP

The default expected USB/IP client path is:

```text
C:\Program Files\USBip\usbip.exe
```

Verify:

```cmd
"C:\Program Files\USBip\usbip.exe" --help
```

### 4. Verify WinExecutor

```cmd
curl -sk -u nozomi:YOUR_PASSWORD_HERE https://localhost:8443/health
```

---

## Debugger machine setup

> Manual installation only; see the note at the top of this guide.

### 1. Install Windows debugging tools

Install the **Windows SDK** and select **Debugging Tools for Windows**.
Verify `dbgeng.dll` exists:

```cmd
dir "C:\Program Files\Windows Kits\10\Debuggers\x64\dbgeng.dll"
```

### 2. Ensure kernel debugging matches the debuggee

The debugger-side kernel connection string must match the debuggee's `bcdedit /dbgsettings` values. For example:

```text
net:port=50000,key=1.2.3.4
```

### 3. Install the debugger installer

Use the generated debugger installer package:

- unzip `portal/installers/debugger-installer.zip`
- run `install-debugger.bat` as **Administrator**

This installs:

- `winexecutor.exe`
- `windbgremote.exe`
- `dbgeng-rest.exe`
- `watchdog.exe`
- watchdog scheduled task and config

### 4. Verify services

```cmd
curl -sk -u nozomi:YOUR_PASSWORD_HERE https://localhost:8443/health
curl -sk -u nozomi:YOUR_WINDBG_PASSWORD https://localhost:5500/health
```

---

## Verification checklist

After deployment, verify each service:

1. **Debugger WinExecutor through the Portal**: `curl -sk -u manager:pass https://<manager>:8443/api/vms/<debugger-name>/services/winexecutor/health` -> `job_storage_ok: true`
2. **Debuggee WinExecutor through the Portal**: `curl -sk -u manager:pass https://<manager>:8443/api/vms/<debuggee-name>/services/winexecutor/health` -> `job_storage_ok: true`
3. **WinDBGRemote through the Portal**: `curl -sk -u manager:pass https://<manager>:8443/api/vms/<debugger-name>/services/windbgremote/health` -> `session_state: attached`
4. **Kernel connection**: WinDBGRemote `target_state` should be `running` or `stopped`
5. **USB/IP**: on the debuggee, `usbip.exe --help` should print usage
6. **MCP smoke test**: `./tools/build/ntpilot-mcp-linux-x64 -config config/live.yaml` should pass all checks (see [MCP compilation and configuration](mcp-setup.md))

---

## Troubleshooting

| Problem | Cause | Fix |
|---------|-------|-----|
| WinDBGRemote shows `session_state: failed` | The DbgEng helper cannot connect to KDNET | Check kernel debug settings on the debuggee and verify network connectivity |
| `DEBUGGEE_UNREACHABLE` | Debuggee is stopped in WinDBG | Use `dbg_resume` to resume |
| `ATTACH_FAILED` | Simulator not running or port blocked | Check firewall rules and verify the simulator started |
| Smoke test fails on USB/IP | `usbip.exe` not installed on debuggee | Install the USB/IP client stack |

---

## Handling reboots

Reboots are the most critical operational scenario.

### Debuggee reboot sequence

1. The debuggee shuts down and reboots.
2. Windows hits the kernel debugger break during boot.
3. The DbgEng helper on the debugger catches the break.
4. WinExecutor on the debuggee is not yet reachable.
5. WinDBGRemote reports the target as stopped.

### What the MCP user sees

When the debuggee is stopped in WinDBG, `dbg_status` reports the target as
`stopped` with a hint to resume, and lists debuggee jobs as
`frozen_at_breakpoint` with a warning explaining that a rebooted job no longer
exists. The full response shape is in the
[debugger console section](mcp-tools.md#debugger-console) of the MCP tool
reference (`usb_status` adds the simulator section).

### Recovery flow

1. Call `dbg_resume`
2. Let Windows finish booting
3. Wait for watchdog to restart WinExecutor
4. Retry operations once the debuggee is reachable again

### Snapshot recovery

If the lab state is badly corrupted or you need a clean baseline, use
`vm_restore_async` with `machine=both`. That replays the snapshots configured in
MCP for the debugger and debuggee VMs. Poll the returned operation ID with
`vm_operation_status` until it reaches a terminal state.

---

## Automated installation scripts

The generated installer archives contain the Windows installation scripts:

- `install-debuggee.bat`: installs WinExecutor + Watchdog on the debuggee, enables kernel debugging, configures `bcdedit /dbgsettings`, and optionally installs the bundled USB/IP package
- `install-debugger.bat`: installs WinExecutor + WinDBGRemote + Watchdog on the debugger and configures the watchdog task

Run them as **Administrator** on their respective VMs.

---

## Service persistence options

### Option 1: scheduled task (recommended)

Used by the install scripts. Runs as SYSTEM at boot, no login required.

**Pros**: simple, already automated, no extra dependencies.
**Cons**: less ergonomic than a full Windows service manager.

### Option 2: NSSM

[NSSM](https://nssm.cc/) can wrap the watchdog as a proper Windows service:

```cmd
nssm install NTPilot-Watchdog "C:\lab\bin\watchdog.exe" "-config" "C:\lab\config\watchdog.yaml"
nssm set NTPilot-Watchdog AppStdout "C:\lab\logs\watchdog-stdout.log"
nssm set NTPilot-Watchdog AppStderr "C:\lab\logs\watchdog-stderr.log"
nssm set NTPilot-Watchdog Start SERVICE_AUTO_START
nssm start NTPilot-Watchdog
```

---

## Uninstallation

### Remove the scheduled task

```cmd
schtasks /delete /tn "NTPilot-Watchdog" /f
```

### Remove files

```cmd
rmdir /s /q C:\lab
```

### Disable kernel debugging (debuggee only)

```cmd
bcdedit /debug off
```
