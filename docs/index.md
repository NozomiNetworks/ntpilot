# NTPilot documentation

Every page lives in this directory. The set is organized as: get it running,
understand how it works, then look up an exact interface.

## First use

1. [Quick start](quick-start.md): prepare a checkout, create the two VMs, and
   start the MCP service.
2. [MCP compilation and configuration](mcp-setup.md): build `ntpilot-mcp`,
   write its YAML config, run it, and register it with an agent.
3. [Configuration reference](configuration.md): Portal, MCP, WinExecutor,
   WinDBGRemote, helper, watchdog, and runtime settings.

## Understand the system

- [Overall architecture](architecture.md): machines, trust boundaries,
  control/data paths, state ownership, and reset behavior.
- [Components and implementation](components.md): every runtime component,
  starting with its exposed interface and continuing into its implementation,
  concurrency, and failure handling.
- [Guest network architecture](network.md): bridge, TAP, DHCP, NAT, and how
  QEMU attaches to it.
- [USB simulation path](architecture.md#usb-simulation-path): simulator
  upload, USB/IP attachment, and PnP enumeration on the debuggee; the
  `external/busbip` library documentation is in the submodule.

## Interface references

| Interface | Reference |
|---|---|
| MCP tools an agent calls | [MCP tool reference](mcp-tools.md) |
| WinExecutor and WinDBGRemote HTTP services | [Guest API reference](guest-api.md) |
| Portal lifecycle, snapshots, UI helpers, and guest proxy | [Portal HTTP API](portal-api.md) |
| WinDBGRemote <-> native DbgEng helper | [DbgEng API](dbgeng-api.md) |

## Operations and maintenance

- [Installation and deployment](installation.md): a guide for **manual
  installation** only. Machines built through the Portal with `make
  vm-create` skip the Windows setup and need [MCP setup](mcp-setup.md) on
  top.
- [Testing](testing.md): how to run the suites, what CI runs, and which tests
  require the live lab.
- [Remote Windows-tool updates](remote-updates.md): rebuild and replace guest
  binaries in place, with verification and rollback.
- [NTPilot Portal overview](../portal/README.md)
- [NTPilot Portal web operation](../portal/server/README.md)

## Copyable configuration

- [MCP production sample](configs/ntpilot-mcp-config-sample.yaml)
- [Portal sample](configs/portal-config-sample.yaml)

The Windows installer scripts that these documents refer to are build inputs
rather than documentation: they live in
[`tools/scripts/installers/`](../tools/scripts/installers) and are packaged
into the debugger/debuggee installer archives by `make installers`.

## Agent workflows

- [`ntpilot-cli` skill](../skills/ntpilot-cli/SKILL.md): scripted and one-shot
  lab operations with `ntpilot-cli`.
- [`ntpilot-dev` skill](../skills/ntpilot-dev/SKILL.md): developing and
  maintaining the lab.
