# MCP compilation and configuration

The `ntpilot-mcp` server connects an agent to the lab: it turns agent tool
calls into Portal requests. This page covers building it, writing its config,
and running it. The machines themselves are set up in the
[installation guide](installation.md).

## 1. Build the MCP binary

From the repo root:

```bash
make ntpilot-mcp
```

This creates the Linux MCP binaries under `tools/build/`.

## 2. What the Linux host must reach

The Linux MCP machine needs network access only to
`https://<vm-manager-host>:8443`. The Portal itself must reach WinExecutor and
WinDBGRemote on the guest network.

## 3. MCP YAML configuration

Create the ignored local config by copying
`docs/configs/ntpilot-mcp-config-sample.yaml` to
`config/live.yaml`.

For the **full schema and all field descriptions**, use the canonical reference in [`configuration.md`](configuration.md).

The production config contains:

- **vm_manager.url** + portal credentials
- **vm_manager.debugger_vm** / **vm_manager.debuggee_vm** (inventory names)
- **vm_manager.debugger_snapshot** / **vm_manager.debuggee_snapshot** (snapshot names)

### Important notes

- the `vm_manager:` block is **mandatory**
- both snapshot names are required and must exactly match snapshots on their VMs
- the Portal dynamically supplies the debugger IP used by USB/IP
- use [ntpilot-mcp-config-sample.yaml](configs/ntpilot-mcp-config-sample.yaml) as the starting template, not an ad-hoc file from scratch
- there is no guest address or guest credential in this file; the Portal owns both

## 4. Run the MCP server

Run the MCP server with **streamable HTTP enabled**:

```bash
./tools/build/ntpilot-mcp-linux-x64 \
  -config config/live.yaml \
  -http-addr 127.0.0.1:8747 \
  -http-path /mcp \
  -usb
```

The smoke test runs automatically at startup. Use `-no-smoke` only if you
intentionally want to bypass that startup validation.

The tools the server then exposes are listed in the
[MCP tool reference](mcp-tools.md).

For agent integrations, register `ntpilot` through the **streamable HTTP**
endpoint:

```text
http://127.0.0.1:8747/mcp
```

Do **not** use the stdio backend for the normal deployment.

## 5. Verify

After deployment, verify the guest services through the Portal (see the
[verification checklist](installation.md#verification-checklist) for the full
list). The smoke test has already run during the startup in section 4: check
the server's log output for:

```text
running smoke test...
smoke test passed
```

`smoke test failed` lists the checks that did not pass, usually a wrong Portal
URL or credential in `config/live.yaml`, or a guest service that is not
reachable.
