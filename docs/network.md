# Guest network architecture

This document explains the technical details, architecture, and management of
the virtual networking environment created for running the Windows lab VMs
inside a Linux container or host. It is the layer the
[Portal API](portal-api.md) sits on, and the reason guest addresses are
discovered rather than configured.

---

## 1. Architecture overview

So that virtual machines and the host can reach each other without relying on restricted port forwarding, the network uses a **Layer-2 Linux Virtual Bridge (`br-winlab0`)** paired with **Virtual TAP Interfaces (`tap-winlab0`-`tap-winlab7`)**.

```mermaid
graph TD
    subgraph Host / Container Environment
        BR[Linux Bridge: br-winlab0<br/>Gateway IP: 192.168.100.1/24]
        DNS[dnsmasq Server<br/>DHCP Range: .10 to .99]
        
        BR --- DNS
        
        TAP0[TAP Interface: tap-winlab0<br/>Virtual Port #1]
        TAP1[TAP Interface: tap-winlab1<br/>Virtual Port #2]
        
        BR --- TAP0
        BR --- TAP1
    end

    subgraph QEMU Virtual Machines
        WIN[Debugger VM<br/>Static IP: 192.168.100.100]
        VM2[Debuggee VM<br/>DHCP IP: 192.168.100.10-.99]
        
        TAP0 === WIN
        TAP1 === VM2
    end
```

### Key components
1. **Linux Bridge (`br-winlab0`)**: Acts as a virtual network switch. The host/container itself owns the IP address `192.168.100.1` on this bridge, serving as the default gateway for all connected virtual machines.
2. **TAP Interfaces (`tap-winlab0`-`tap-winlab7`)**: Virtual Ethernet cables. One end connects to the Linux virtual switch (`br-winlab0`), and the other end connects to the virtual network card of a QEMU guest. Eight are pre-created, so up to eight VMs can be attached concurrently.
3. **DHCP & DNS (`dnsmasq`)**: Lightweight service listening strictly on `br-winlab0`. When a QEMU VM boots, `dnsmasq` dynamically assigns it an IP address in the `192.168.100.10`-`192.168.100.99` range. The pool deliberately stops at `.99`: addresses `.100` and above are reserved for static assignments (e.g. the debugger VM at `192.168.100.100`), so a DHCP lease can never collide with a static IP. Leases go to `/var/lib/misc/ntpilot-dnsmasq.leases` rather than the distribution default, which other dnsmasq instances on the host may also write. The Portal reads the same file; `DNSMASQ_LEASES_FILE` changes the path for both. A network created before this file was introduced keeps writing the old one until `make network-up` runs again.
4. **NAT Masquerading (`iptables`)**: Translates packets originating from the private subnet (`192.168.100.0/24`), allowing VMs to access external networks through the host. The host's routing table selects the outgoing interface.
5. **Forwarding isolation (`iptables` and `ip6tables`)**: A managed `NTPILOT-FWD` chain is placed first in `FORWARD`. IPv4 permits connections initiated by VMs and their established/related replies; remaining traffic entering or leaving the VM bridge is dropped. Unrelated traffic returns to the existing host firewall, including Docker rules. IPv6 forwarding involving the VM bridge is blocked because this lab provides only IPv4 guest routing.

### Access policy

While the lab network is active:

| Traffic | Behavior |
| :--- | :--- |
| VM -> internet or another network reachable through the host | Allowed for new, established, and related IPv4 connections; NAT applies outside the lab subnet. |
| Reply to a VM's outbound connection | Allowed for established and related IPv4 traffic returning to the lab subnet. |
| LAN or another external network -> VM, starting a new connection | Blocked, even if the sender has a route through the host. |
| Local Docker container on a Docker bridge -> VM | New connections are blocked because this is forwarded traffic entering the VM bridge. |
| VM -> local Docker container | IPv4 connections are allowed if routing and the container firewall permit them; replies are allowed. |
| Docker container using `--network host` -> VM | Uses host `OUTPUT`, so ntpilot forwarding rules do not block it; existing host and guest firewall rules apply. |
| Traffic between other host networks, including Docker networks | Governed by existing host/Docker firewall rules; ntpilot returns unrelated traffic to them. |
| Host <-> VM | Direct traffic uses `OUTPUT`/`INPUT`, which this manager does not change. Existing host and guest firewall rules still apply. |
| VM <-> VM on the lab bridge | Remains available; guest firewalls still apply. |
| Forwarded IPv6 traffic entering or leaving the VM bridge | Blocked; other IPv6 traffic follows the existing host firewall. |

These rules are scoped to the VM bridge. Docker and VPN forwarding remain under
the existing host firewall policy. Blocking routing between other physical
networks requires separate host firewall rules. The manager does not change
the host's IPv4 or IPv6 `FORWARD` policy. It does not restrict VMs to internet-only
destinations: VMs can initiate IPv4 connections to other networks reachable by
the host. NAT is address translation; the stateful filter provides isolation.

The manager installs the forwarding policy before creating interfaces or enabling
IPv4 forwarding. A temporary `NTPILOT-GUARD` chain drops traffic entering or
leaving the VM bridge while the managed rules are rebuilt. A failed rebuild
leaves the guard for that protocol in place;
a successful retry removes it. Repeated starts restore the managed jump to the
first rule in `FORWARD` without duplicating it. Another firewall service that
subsequently inserts rules ahead of this jump can override the policy, so host
firewall management must preserve this ordering.

Teardown removes the managed filter chains and NAT rule. It leaves existing host
firewall rules and forwarding sysctls unchanged, and releases the lab-specific
forwarding restrictions.

---

## 2. The `net-manager` management script

### Supported guest configuration and IP migration

The private lab network is currently a `/24` rooted at `192.168.100.1`.
WinExecutor guest configuration uses `192.168.100.1` as both gateway and DNS.
The DHCP pool is `192.168.100.10` through `.99`; static addresses must be
validated numerically and must not collide with another configured VM, the
gateway, network/broadcast addresses, or an active lease.

Changing a VM's IP from the web UI or Portal is a guest-aware migration.
The VM must be running and WinExecutor healthy. The portal submits a delayed
PowerShell job, changes the selected adapter, then probes WinExecutor directly
at the requested address (or follows the preserved MAC in dnsmasq leases for
DHCP). Only after that probe succeeds is `IP_ADDR` persisted and inventory
invalidated. The old request may disconnect while the adapter changes; that is
expected and is not itself a failed migration.

If verification times out, the result is `outcome: "uncertain"` with the old
and requested addresses. The host configuration is not presented as confirmed;
the operator should use the VNC console to inspect or recover the adapter. The
portal does not automatically power-cycle the VM. Debugger-IP changes follow a
similar guest verification rule through `bcdedit`; KDNET remains UDP port
`50000` with key `1.2.3.4` and takes effect after a Windows reboot.

The portal applies service credential and port changes to each affected running
guest through the watchdog management API on port `8444`. Watchdog reloads changed
commands and firewall ports, and the portal saves its matching connection
settings only after the new endpoints authenticate successfully.

## 3. Using the `net-manager` script

The automated management script located at [`bin/net-manager`](../portal/bin/net-manager) provides three simple commands to handle the lifecycle of your virtual network:

```bash
bin/net-manager {status|create|delete}
```

### Subcommands

| Command | Function | Description |
| :--- | :--- | :--- |
| `status` | **Inspect** | Prints JSON with the state of `br-winlab0` and each TAP interface, whether the lab dnsmasq is running, IPv4 forwarding, and the NAT rule. DHCP leases are not included; see [Check active leases](#check-active-leases). Checking the NAT rule needs root: when `sudo -n` is refused, `nat` is `null` and `nat_error` holds the reason. |
| `create` | **Initialize** | Checks dependencies, installs forwarding isolation, (re)creates the `br-winlab0` bridge (`192.168.100.1/24`), creates TAP interfaces owned by the QEMU-running user, attaches them to the bridge, launches `dnsmasq`, and enables IPv4 forwarding with outbound-only VM access, NAT, and isolation scoped to the VM bridge. Requires `ip`, `dnsmasq`, `iptables`, and `ip6tables`, plus a `/dev/net/tun` the lab user can open. |
| `delete` | **Teardown** | Safely stops `dnsmasq`, removes managed IPv4/IPv6 forwarding chains and the POSTROUTING NAT rule, brings down and removes `tap-winlab0`-`tap-winlab7`, and deletes the `br-winlab0` bridge interface. |

The root Makefile exposes these operations as `make network-status`, `make network-up`, and `make network-down`. The defaults can be overridden consistently for all Portal commands with `NTPILOT_BRIDGE_DEV` and `NTPILOT_TAP_PREFIX`.

> **Migrating an existing lab:** remove the legacy network with the old `net-manager delete` before switching branches, or remove its interfaces manually. The updated teardown intentionally targets only the new names so it does not delete an unrelated host bridge.

---

## 4. Under the hood: what the script does

### A. Creating the interfaces (`create`)
When you run `bin/net-manager create`, the script executes the following core Linux network commands:

```bash
# 1. Create a virtual Ethernet switch (br-winlab0) and assign the gateway IP
sudo ip link add br-winlab0 type bridge
sudo ip addr add 192.168.100.1/24 dev br-winlab0
sudo ip link set br-winlab0 up

# 2. Create the TAP devices for the current QEMU user and enslave them to the bridge.
# QEMU runs unprivileged, so it must own each TAP interface.
for tap in tap-winlab0 tap-winlab1 tap-winlab2 tap-winlab3 tap-winlab4 tap-winlab5 tap-winlab6 tap-winlab7; do
    sudo ip tuntap add dev "$tap" mode tap user "$(id -u)"
    sudo ip link set "$tap" master br-winlab0
    sudo ip link set "$tap" up
done

# 3. Launch isolated DHCP server on br-winlab0 (pool ends at .99; .100+ stays static)
sudo dnsmasq \
    --conf-file=/dev/null \
    --interface=br-winlab0 \
    --dhcp-leasefile=/var/lib/misc/ntpilot-dnsmasq.leases \
    --bind-interfaces \
    --dhcp-range=192.168.100.10,192.168.100.99,12h \
    --dhcp-option=option:dns-server,8.8.8.8,1.1.1.1,192.168.100.1 \
    --listen-address=192.168.100.1 \
    --except-interface=lo

# 4. IPv4 filtering (shown for an initial setup)
# The manager installs filtering before creating the interfaces above.
sudo iptables -N NTPILOT-FWD
sudo iptables -A NTPILOT-FWD -i br-winlab0 -s 192.168.100.0/24 -m conntrack --ctstate NEW,ESTABLISHED,RELATED -j ACCEPT
sudo iptables -A NTPILOT-FWD -o br-winlab0 -d 192.168.100.0/24 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
sudo iptables -A NTPILOT-FWD -i br-winlab0 -j DROP
sudo iptables -A NTPILOT-FWD -o br-winlab0 -j DROP
sudo iptables -A NTPILOT-FWD -j RETURN
sudo iptables -I FORWARD 1 -j NTPILOT-FWD

# 5. Block IPv6 forwarding involving the VM bridge
sudo ip6tables -N NTPILOT-FWD
sudo ip6tables -A NTPILOT-FWD -i br-winlab0 -j DROP
sudo ip6tables -A NTPILOT-FWD -o br-winlab0 -j DROP
sudo ip6tables -A NTPILOT-FWD -j RETURN
sudo ip6tables -I FORWARD 1 -j NTPILOT-FWD

# 6. Enable IPv4 routing and masquerading
# The sysctl is written only when it reads 0; Docker hosts usually have it on already.
sudo sysctl -w net.ipv4.ip_forward=1
sudo iptables -t nat -A POSTROUTING -s 192.168.100.0/24 ! -d 192.168.100.0/24 -j MASQUERADE
```

### B. Deleting the interfaces (`delete`)
When you run `bin/net-manager delete`, the cleanup procedure removes the lab interfaces and NAT rule, then releases the managed forwarding policy. Other network devices and firewall rules are preserved:

```bash
# 1. Stop the lab DHCP server. net-manager finds it in /proc by its
#    --interface=br-winlab0 argument; other dnsmasq instances keep running.
sudo kill "$lab_dnsmasq_pid"

# 2. Remove NAT
sudo iptables -t nat -D POSTROUTING -s 192.168.100.0/24 ! -d 192.168.100.0/24 -j MASQUERADE

# 3. Destroy TAP devices
for tap in tap-winlab0 tap-winlab1 tap-winlab2 tap-winlab3 tap-winlab4 tap-winlab5 tap-winlab6 tap-winlab7; do
    sudo ip link delete "$tap"
done

# 4. Destroy the bridge
sudo ip link delete br-winlab0 type bridge

# 5. Release forwarding isolation after the lab interfaces are gone
sudo iptables -D FORWARD -j NTPILOT-FWD
sudo iptables -F NTPILOT-FWD
sudo iptables -X NTPILOT-FWD
sudo ip6tables -D FORWARD -j NTPILOT-FWD
sudo ip6tables -F NTPILOT-FWD
sudo ip6tables -X NTPILOT-FWD
# The manager also removes NTPILOT-GUARD if a failed setup left it behind.
```

---

## 5. Connecting QEMU to the virtual network

When launching your Windows 10 virtual machine, pass the following network arguments to bind the guest's NIC to our pre-configured `tap-winlab0` interface:

QEMU runs as the lab user that owns the TAP device, so it needs no `sudo` (see the [privilege model](#privilege-model)):

```bash
qemu-system-x86_64 \
    ... \
    -netdev tap,id=net0,ifname=tap-winlab0,script=no,downscript=no \
    -device e1000,netdev=net0,mac=52:54:00:11:22:33
```

### Why use `script=no,downscript=no`?
By default, QEMU tries to run `/etc/qemu-ifup` and `/etc/qemu-ifdown` scripts as root to dynamically create bridges and TAP interfaces at boot. In modern Linux and container environments, this often fails due to strict file permissions or missing helper scripts. Because our `net-manager` script **pre-creates** and configures `tap-winlab0`, passing `script=no,downscript=no` tells QEMU to use the existing interface as-is.

---

## 6. Container permissions and capability requirements

### Privilege model

Only `net-manager` needs elevated rights. The Portal server, `vm-server`, `device-stats` and the QEMU processes the Portal starts all run as the lab user. In the code, the single escalation point is `NetworkManager.privileged()` in [`host-tools.js`](../portal/server/lib/host-tools.js), and a test fails if anything outside `NetworkManager` calls it or runs `sudo`.

`net-manager` runs each privileged command directly when it is already root, and through `sudo -n` otherwise, so no single command prompts. Before `create` or `delete` changes anything, `net-manager` runs `sudo -n ip link show lo`. If that needs a password and `net-manager` is running in a terminal, it runs `sudo -v` once, which asks for the password and caches it for the commands that follow. When `net-manager` finishes, it runs `sudo -k` to clear that cache, so later commands in the same terminal cannot use it; credentials you cached yourself beforehand are left alone. Without a terminal it fails and says to run `sudo -v` first. `status` never asks.

`net-manager` does not look `sudo` up on `PATH`. It uses the first of `/usr/bin/sudo`, `/bin/sudo`, `/usr/local/bin/sudo` and `/run/wrappers/bin/sudo` that is a setuid file owned by root, in a directory only root can write. A `sudo` earlier on `PATH` would otherwise see the password, and could reuse the credentials that `sudo -v` caches.

| Command | Root is needed for |
| :--- | :--- |
| `create` | Creating the bridge and TAP devices, the `NTPILOT-*` filter chains and the NAT rule, starting dnsmasq, and setting `net.ipv4.ip_forward` when it is `0`. |
| `delete` | Stopping the lab dnsmasq and removing the same interfaces and rules. |
| `status` | The NAT rule check only. Everything else is read without privilege; if `sudo -n` is refused, `nat` is `null`. |

Creating a persistent TAP device requires `CAP_NET_ADMIN`; attaching to an existing one does not. `net-manager create` makes the user who runs it the owner of every TAP, so QEMU, running as that same user, attaches later without privilege.

Run `make network-up` as the lab user. Under `sudo make network-up` the whole process is root, the TAP devices end up owned by root, and the Portal's QEMU cannot attach to them. `sudo` also resets the environment by default, which drops `NTPILOT_BRIDGE_DEV`, `NTPILOT_TAP_PREFIX` and `DNSMASQ_LEASES_FILE`, so the network and the Portal could disagree on names and paths.

Running as the lab user means that user needs `sudo` rights for `ip`, `iptables`, `ip6tables`, `dnsmasq`, `sysctl` and `kill`. With a password, `net-manager` asks for it as described above. A passwordless entry also works, and it is the only option when nothing can answer a prompt. Treat a passwordless entry as root access: `sudo ip netns exec` runs any command as root, `sudo dnsmasq --dhcp-script=<file>` runs a script as root, and `sudo kill` can stop any process. Grant it only on a host dedicated to the lab.

Other setups move the privileged step instead of removing it. QEMU's setuid `qemu-bridge-helper` creates TAP devices when a VM starts, and `setcap cap_net_admin+ep` on a binary hands that capability to every user who can run it. Both need root to install, and the bridge, firewall rules and dnsmasq still come from `net-manager`.

### Why did `RTNETLINK answers: Operation not permitted` happen?
If you run `bin/net-manager create` inside a standard Docker, Podman, or LXC container, you may encounter an `Operation not permitted` error even when executing with `sudo`.

* **The Reason**: By default, container runtimes drop kernel Linux capabilities related to host networking administration (`CAP_NET_ADMIN`) to prevent a containerized process from altering the host's physical or virtual network stack.
* **The Solution**: To manage bridges (`br-winlab0`) and TAP devices (`tap-winlab0`) inside a container, the container **must** be launched with the network administration capability:
  ```bash
  # Docker / Podman
  docker run --cap-add=NET_ADMIN ...
  # OR run as privileged
  docker run --privileged ...
  ```
  The capability goes to root inside the container. A non-root lab user still gets it only through `sudo -n`, as described in the [privilege model](#privilege-model).

### Port 53 or 67 already in use

`net-manager create` fails with `dnsmasq: failed to create listening socket for 192.168.100.1: Address already in use` when another DNS or DHCP server on the host is bound to every address. The error lists the sockets it found, for example `udp 0.0.0.0:53`. On Debian and Ubuntu this is usually the service that comes with the `dnsmasq` package, which listens on all addresses by default. `net-manager` needs only the dnsmasq binary, which the `dnsmasq-base` package provides without a service.

If nothing else on the host uses that service, stop it:

```bash
sudo systemctl disable --now dnsmasq
```

To keep it, make it bind only to the interfaces it serves and skip the lab bridge, then restart it:

```bash
printf 'bind-dynamic\nexcept-interface=br-winlab0\n' | sudo tee /etc/dnsmasq.d/ntpilot.conf
sudo systemctl restart dnsmasq
```

Use the `NTPILOT_BRIDGE_DEV` value instead of `br-winlab0` if you changed it. Then run `make network-up` again.

### Device access for unprivileged QEMU

The Portal runs QEMU as its own user, so when that user is not root, QEMU must be able to open two host device nodes:

* `/dev/net/tun` — QEMU opens it to attach to the pre-created TAP interfaces. Expose it to the container (`--device /dev/net/tun`) and grant the lab user access, typically with the `tun` group or a udev rule. `net-manager create` checks this before changing any interface and refuses to run when the lab user cannot open the node.
* `/dev/kvm` — hardware acceleration, typically granted with the `kvm` group. Without the node, VMs fall back to much slower TCG emulation and the Portal says so when starting a VM; with the node but without permission, VM start fails immediately with the fix in the error message.

### Fallback: unprivileged user-mode socket networking
If you cannot restart your container with `--cap-add=NET_ADMIN`, you can still connect QEMU virtual machines together without root permissions using **QEMU Socket Networking**:
* **On VM #1 (Listen)**:
  ```bash
  qemu-system-x86_64 ... -netdev socket,id=net0,listen=:8010 -device e1000,netdev=net0
  ```
* **On VM #2 (Connect)**:
  ```bash
  qemu-system-x86_64 ... -netdev socket,id=net0,connect=127.0.0.1:8010 -device e1000,netdev=net0
  ```
*(Note: While socket networking connects VMs to each other, communicating between the host and VMs without root requires adding `-netdev user,id=net1,hostfwd=tcp::5901-:5901` for port forwarding).*

---

## 7. Verification and troubleshooting

### Check active leases
dnsmasq writes one line per lease: expiry time, MAC address, IP address, hostname and client ID. To see which address a VM received, read the file:
```bash
cat /var/lib/misc/ntpilot-dnsmasq.leases
```
Look for the VM's MAC address (for example `52:54:00:11:22:33`). The Portal reads the same file to show each VM's address on the dashboard.

### Testing connectivity from host to VM
Once Windows 10 boots and receives an IP:
```bash
# Ping Windows 10 from the Linux terminal
ping -c 4 192.168.100.10
```
*(Note: If ping fails initially, ensure Windows Firewall in Windows 10 is set to allow inbound ICMP Echo Requests).*

### Testing connectivity from VM to host and private VMs
Open Command Prompt (`cmd.exe`) or PowerShell inside Windows 10:
```cmd
:: Ping the Linux host gateway
ping 192.168.100.1

:: Ping the second VM attached to tap-winlab1
ping 192.168.100.11

:: Test outbound internet connectivity
ping 8.8.8.8
```
