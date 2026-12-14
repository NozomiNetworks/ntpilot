# NTPilot

[![CI](https://github.com/NozomiNetworks/secres-ntpilot/actions/workflows/ci.yml/badge.svg)](https://github.com/NozomiNetworks/secres-ntpilot/actions/workflows/ci.yml)

> The NTPilot Portal is tested on Debian 13 (KVM required). The
> MCP server can run on any other system that reaches the Portal server over HTTPS.

NTPilot is an agent-driven Windows kernel-driver analysis lab. It combines a
server to manage QEMU vms, a debugger/debuggee VM pair, guest execution services,
kernel-debugger automation, and an MCP server. USB drivers also get a
USB/IP device-simulation workflow.

The debugger VM owns the WinDbg/KDNET session and optional USB simulator. The
debuggee runs the driver and test programs. `ntpilot-mcp` reaches both machines
through the authenticated Portal API.

![NTPilot WebUI](./docs/imgs/ntpilot-webui.png)

## Start here

- [Documentation index](docs/index.md)
- [Quick start](docs/quick-start.md)
- [Overall architecture](docs/architecture.md)
- [Component and implementation guide](docs/components.md)
- [Configuration](docs/configuration.md)
- [MCP tools](docs/mcp-tools.md)
- [Guest and Portal HTTP APIs](docs/guest-api.md)

For a fresh checkout:

```bash
make init
make network-up
make portal-start
```

Run `make help` for build, test, VM, and network commands. Generated VM disks,
ISOs, local configuration, and build artifacts are intentionally not committed.

That sequence leaves the lab without machines. To get a working pair:

1. Put a supported Windows 10 or 11 x86-64 ISO in `ISOs/`; both machines
   install from it.
2. Create at least two machines: one `debugger` and one `debuggee`.
3. Create a snapshot for `debugger` and `debuggee` machines.

Creation is a Portal action, so the **Create VM** button in the web UI at
`https://127.0.0.1:8443` and the CLI both work;
[create the Windows pair](docs/quick-start.md#3-create-the-windows-pair) shows
the CLI form.

To connect an agent to the lab:

1. Compile the MCP server:

   ```bash
   make ntpilot-mcp
   ```

2. Write its config (e.g., in `config/live.yaml`). With the MCP on the same machine as the
   Portal, the sample reduces to:

   ```yaml
   vm_manager:
     url: "https://127.0.0.1:8443"
     username: nozomi
     password: <portal-password>   # the Portal credentials from config/portal.yaml
     verify_ssl: false
     debugger_vm: win10-debugger
     debuggee_vm: win10-debuggee
     debugger_snapshot: clean-debugger
     debuggee_snapshot: clean-debuggee
   ```

3. Start the server with streamable HTTP enabled:

   ```bash
   ./tools/build/ntpilot-mcp-linux-x64 \
     -config config/live.yaml \
     -http-addr 127.0.0.1:8747 \
     -http-path /mcp \
     -usb
   ```

   Register `http://127.0.0.1:8747/mcp` in the MCP client. The full field
   reference is in [MCP compilation and configuration](docs/mcp-setup.md).

`ntpilot-cli` drives the same lab from a terminal, without an agent. It reads
the same `config/live.yaml` as `ntpilot-mcp`; the command groups are in
[NTPilot CLI](docs/components.md#ntpilot-cli).

```bash
make ntpilot-cli
./tools/build/ntpilot-cli -config config/live.yaml vm list
./tools/build/ntpilot-cli -config config/live.yaml dbg status
./tools/build/ntpilot-cli -config config/live.yaml dbg attach
./tools/build/ntpilot-cli -config config/live.yaml exec debuggee whoami
./tools/build/ntpilot-cli -config config/live.yaml dbg stop
./tools/build/ntpilot-cli -config config/live.yaml dbg run k
```

## Repository map

- `portal/`: QEMU lifecycle, networking, unattended VM creation, and web API
- `tools/`: MCP server, Windows agents, debugger proxy, CLIs, and tests
- `docs/`: operator and implementation documentation
- `skills/`: agent operating and development guidance
- `external/busbip/`: USB/IP simulator library
