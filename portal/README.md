# NTPilot Portal

Automated creation and lifecycle management of Windows VMs on QEMU/KVM, driven by
unattended (`autounattend.xml`) installs. Supports `debugger` / `debuggee` / `default`
roles for kernel-debugging labs, plus a web portal for point-and-click management.

## Layout

- `bin/`: CLI tools:
  - `net-manager {status|create|delete}`: `br-winlab0` bridge, dnsmasq DHCP, and NAT.
  - `vm-create <name> <iso> [vnc] [--role ...] [--cpu N] [--ram MB] [--ip ...] [--debugger-ip ...] [--audio none|intel-hda]`: create a disk, render the answer file, and boot the installer.
  - `vm-clone <source> <new-name>`: clone a stopped VM, including qcow2 snapshots and supporting assets, into a new UUID-backed VM.
  - `vm-manager {status|start|stop|snapshot|list|restore|delete|config}`: VM lifecycle and validated configuration.
  - `device-stats`: host resource usage.
  - `update-remotes`: build and transactionally update guest services using machine records from `portal.yaml`.
- `autounattend/`: answer-file templates (`autounattend.xml`, `-debugger`, `-debuggee`); the source of truth.
- `installers/`: per-role payload zips attached to the VM at install time.
- `server/`: Node/Express web UI + noVNC (default port `8443`).
- `../ISOs/`: Windows install media at the monorepo root.
- `../vms/`: generated per-VM data at the monorepo root (git-ignored).
- `../docs/portal-api.md` and `../docs/network.md`: API and networking documentation.

## Quick start

```bash
make network-up
make installers
make portal-start
make vm-create NAME=win10-debugger ISO=ISOs/Win10_22H2.iso ROLE=debugger
```

Existing machines can be inspected or changed with the same settings exposed by
the portal:

```bash
portal/bin/vm-manager config show win10-debugger --json
portal/bin/vm-manager config set win10-debugger --audio intel-hda
portal/bin/vm-manager config set win10-debugger --name win10-target
```

Guest IP and debugger-IP changes go through the portal API/UI because they
must update and verify Windows before the YAML database is committed.

Clone a stopped DHCP VM with a fresh UUID and MAC:

```bash
portal/bin/vm-clone win10-debuggee win10-debuggee-copy
# Equivalent Make target:
make vm-clone SOURCE=win10-debuggee NAME=win10-debuggee-copy
```

Every clone receives a new MAC. Static-IP clones retain the existing IP and
print a warning because the source and clone must not run concurrently on the
same network. Cloning does not rename the Windows hostname.

`name` is a unique human-facing display/QEMU name; inventories also expose
an immutable UUID which is also the VM directory and qcow2 basename and which
the portal uses to keep a selection stable across a rename. Unique name
selectors remain supported. Renaming is host-only and does
not rename Windows; it is allowed while stopped and external `config/live.yaml`
references are not rewritten. Audio changes are applied on the next VM restart.
Normal-IP and debugger-IP changes are guest-aware migrations and require a
running, reachable WinExecutor. If the portal cannot verify the resulting
address, it reports an uncertain outcome instead of claiming that the YAML
record is confirmed.

The portal's **Configuration -> Services** tab edits the selected machine's
watchdog, WinExecutor, and (for debugger VMs) WinDBGRemote settings. The tab is
writable while that VM is running and its watchdog is reachable. Credential and
port changes are applied through that watchdog and saved only after verification.
Passwords are write-only; leaving a password blank retains the stored value.

VMs install fully unattended (OOBE runs offline), auto-login as `Admin`, and provision
their role tools on first logon.

## Custom data directories

The Portal reads its paths and credentials from one YAML file. Select that
file when starting it:

```bash
make portal-start VM_MANAGER_CONFIG=/etc/ntpilot/portal.yaml
```

Configure the storage locations inside that file:

```yaml
paths:
  vms: /srv/ntpilot/vms
  isos: /srv/ntpilot/isos
```

Relative directory paths are resolved from the configuration file's directory.
Use the same `VM_MANAGER_CONFIG` value with `portal-restart`. When invoking
the launcher directly, use `bin/vm-server start --config /path/to/portal.yaml`.
