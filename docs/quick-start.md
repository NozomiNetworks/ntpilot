# Quick start

This path creates the standard single-host lab: one Linux/QEMU host, one
Windows debugger VM, one Windows debuggee VM, and `ntpilot-mcp` on the host.
Most of the VM management actions (e.g. VM creation) can be done through the
Portal web UI at `https://127.0.0.1:8443` (after starting the Portal).

## 1. Prepare the host

Required build tools are Git, Go, Node.js 22.12 or newer with npm, CMake,
MinGW-w64, curl, and Python 3. Running VMs also requires QEMU/KVM.
Use your package manager to install any tools that `make init` reports as missing.

```bash
git clone --recurse-submodules <repository-url> ntpilot
cd ntpilot
make init
```

Place a supported x86-64 Windows 10 or 11 ISO in `ISOs/`; both VMs install
from the same image. This directory, VM disks, local configuration, and build
output are ignored by Git.

Download the ISO only from Microsoft, never from third-party mirrors:

- Windows 11: <https://www.microsoft.com/software-download/windows11>
- Windows 10: <https://www.microsoft.com/software-download/windows10>. A
  non-Windows browser gets the ISO directly; on Windows, use the Media
  Creation Tool the page offers
- without a license, the [Microsoft Evaluation
  Center](https://www.microsoft.com/evalcenter/) serves Windows 10/11
  Enterprise evaluation ISOs that run unactivated for 90 days

## 2. Configure and start the Portal

Create the host bridge, then start the manager:

```bash
make network-up
make portal-start
```

The first start creates `config/portal.yaml` with development credentials.
Replace all passwords, then restart:

```bash
make portal-restart
```

The web UI and API are now at `https://127.0.0.1:8443` unless `PORT` changes
the listen port. The browser will warn about the generated self-signed
certificate. Configuration details are in
[configuration.md](configuration.md#portal).

Most of the actions in this guide (creating and starting VMs, snapshots,
inventory and health checks) can also be performed in the web UI. The guide
shows the CLI commands because they script well and work over SSH.

## 3. Create the Windows pair

The role-specific unattended installers are embedded into the VM installation
media by `vm-create`. Use the debugger's default static address and tell the
debuggee where KDNET should connect:

```bash
make vm-create NAME=win10-debugger \
  ISO=ISOs/your-windows-x64.iso ROLE=debugger

make vm-create NAME=win10-debuggee \
  ISO=ISOs/your-windows-x64.iso ROLE=debuggee \
  VM_ARGS='--debugger-ip 192.168.100.100'
```

Wait for unattended installation and the role installer to finish. In the web
UI, confirm that both VMs are running and that these proxied health endpoints
return HTTP 200:

```bash
curl -sku '<manager-user>:<manager-pass>' \
  https://127.0.0.1:8443/api/vms/win10-debugger/services/winexecutor/health
curl -sku '<manager-user>:<manager-pass>' \
  https://127.0.0.1:8443/api/vms/win10-debugger/services/windbgremote/health
curl -sku '<manager-user>:<manager-pass>' \
  https://127.0.0.1:8443/api/vms/win10-debuggee/services/winexecutor/health
```

Guest-service credentials in `config/portal.yaml` must match those written by
the Windows installers. The MCP never receives those credentials.

## 4. Create recoverable snapshots

After verifying the clean installation, stop each VM and create disk-only
snapshots. These names become MCP policy and are mandatory even if you normally
use in-place resets.

```bash
portal/bin/vm-manager stop win10-debugger
portal/bin/vm-manager snapshot create win10-debugger clean-debugger
portal/bin/vm-manager start win10-debugger

portal/bin/vm-manager stop win10-debuggee
portal/bin/vm-manager snapshot create win10-debuggee clean-debuggee
portal/bin/vm-manager start win10-debuggee
```

You can perform the same operations in the web UI.

## 5. Configure and run MCP

```bash
cp docs/configs/ntpilot-mcp-config-sample.yaml config/live.yaml
```

Edit `config/live.yaml`. Set the Portal URL and its `portal` credentials,
the exact inventory names, and the snapshot names created above. Then build and
start the streamable HTTP service:

```bash
make ntpilot-mcp

./tools/build/ntpilot-mcp-linux-x64 \
  -config config/live.yaml \
  -http-addr 127.0.0.1:8747 \
  -http-path /mcp \
  -usb
```

Startup reconciliation must complete before the MCP endpoint is served. Check
the process logs and `curl http://127.0.0.1:8747/healthz`. Register
`http://127.0.0.1:8747/mcp` in the MCP client.

## 6. First workflow

Check the lab from the terminal with `ntpilot-cli`. It talks to the Portal
directly, so the commands below work with or without the MCP server from
step 5:

```bash
make ntpilot-cli
./tools/build/ntpilot-cli -config config/live.yaml vm list
./tools/build/ntpilot-cli -config config/live.yaml dbg status
./tools/build/ntpilot-cli -config config/live.yaml exec debuggee whoami
```

`vm list` confirms the inventory, `dbg status` shows the debugger session and
the target state, and `exec` proves the debuggee guest service answers. The
same client covers the rest of the lab: `exec async run`, `status`, and
`kill` for long-running programs, `dbg stop`, `cmd`, and `resume` for the
debugger console, and `vm reset` or `vm restore both` to get back to a clean
baseline. The full command reference, exit codes, and state rules are in
[components.md](components.md#ntpilot-cli).
