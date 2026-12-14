# NTPilot Portal

A web portal and remote desktop hub for QEMU/KVM Windows virtual machines, built on `@novnc/novnc`, Express, and WebSockets.

## Features

- **Browser remote desktop**: connect to running Windows VM VNC sessions in the browser, no external plugins or clients. Automatic viewport scaling and fullscreen support.
- **VM control**: start, stop, and monitor QEMU VMs from the dashboard.
- **Unattended Windows installs**: launch new automated builds with custom names, profiles (default, debugger, debuggee), CPU cores, RAM, and ISO images.
- **Live DHCP tracking**: maps DHCP leases from `dnsmasq` to running VMs so each VM's assigned IP address is visible on the dashboard.
- **Dark-mode UI**: plain CSS with HSL colors and live status indicators.

## Usage

You can manage the service using the command-line utility located in `bin/vm-server`:

```bash
# Start the web portal service in the background
./bin/vm-server start

# Check the current status and URL
./bin/vm-server status

# Restart the service
./bin/vm-server restart

# Stop the service
./bin/vm-server stop
```

### Configuration file

Pass a configuration file to move the VM and ISO directories along with the
portal's credentials:

```bash
./bin/vm-server start --config /etc/ntpilot/portal.yaml
```

```yaml
paths:
  vms: /srv/ntpilot/vms
  isos: /srv/ntpilot/isos
portal:
  address: 127.0.0.1
  port: 8443
  username: nozomi
  password: change-me
```

The file also contains the `portal` credentials and each machine's own
`services` credentials and ports.
Relative `paths` values are resolved from the configuration file's directory.
Restart the portal after changing either path.

## Accessing the dashboard

By default the portal listens only on `127.0.0.1:8443`. Open it locally at:
```http
https://127.0.0.1:8443
```

To expose it on another interface, set `portal.address` explicitly. Use a
firewall and strong credentials when binding to a non-loopback address.
