# Portal HTTP API reference

This document describes every endpoint exposed by the Node.js server at
[`server/server.js`](../portal/server/server.js).

---

## 1. Connection, TLS and authentication

| Property | Value |
| :--- | :--- |
| Base URL | `https://<Host-IP>:8443` |
| Port | `8443` by default, overridable via the `PORT` env var |
| TLS | Self-signed certificate, generated on first run into `server/certs/` and reused afterwards |
| Authentication | HTTP Basic auth on **every** route, including static files and the VNC WebSocket |
| Default credentials | `nozomi:nozomi` |
| Configuration | `config/portal.yaml`: the single file holding data-directory paths, the portal's own credentials, and per-machine guest-service connections. Created with defaults on first start, never committed, mode `660`. Select another file with `--config`. See [`portal-config-sample.yaml`](configs/portal-config-sample.yaml). |

Because the certificate is self-signed, HTTP clients must skip verification
(browsers show a one-time warning; `curl` needs `-k`):

```bash
curl -sk -u nozomi:nozomi https://localhost:8443/api/vms
```

Requests without valid credentials receive `401 Unauthorized` with a
`WWW-Authenticate: Basic realm="vnc-portal"` challenge.

Browsers send cached Basic credentials with requests that other sites start,
so the portal refuses any request other than `GET`/`HEAD` that a browser marks
as cross-site, with `403` and before the credential check. A request counts as
cross-site when `Sec-Fetch-Site` is anything but `same-origin` or `none`, or
when its `Origin` names a different host and port than its `Host` header.
Browsers derive both headers from the address bar, so reaching the portal
under another hostname or through an SSH-forwarded local port
(`ssh -L 9443:localhost:8443`, then `https://localhost:9443`) still works.
Clients that send neither header, such as the MCP server, the CLIs and
`curl`, are not affected. The portal sends no CORS headers.

### Data directories

The `paths` section controls where the server finds VM state and installation
media. Relative paths are resolved from the configuration file's directory:

```yaml
paths:
  vms: /srv/ntpilot/vms
  isos: ../install-media
```

Select the file through the launcher or Makefile:

```bash
portal/bin/vm-server start --config /etc/ntpilot/portal.yaml
make portal-start VM_MANAGER_CONFIG=/etc/ntpilot/portal.yaml
```

The defaults are `<repo>/vms` and `<repo>/ISOs`. Path changes take effect after
restarting the portal. HTTP handlers and operator CLIs use the same Node backend.

### Response envelope

Every JSON endpoint responds with a `success` boolean:

```json
{ "success": true,  ... }
{ "success": false, "error": "<human-readable message>" }
```

Unless noted otherwise, validation failures return HTTP `400` and internal
failures return HTTP `500`, both with `success: false`.

### Static content

| Path | Content |
| :--- | :--- |
| `/` | Dashboard single-page app (`server/public/`) |
| `/novnc/*` | noVNC client library served from `node_modules/@novnc/novnc` |

---

## 2. Virtual machines

### `GET /api/vms`

List all machines registered under `machines` in `portal.yaml` with live status.

```json
{
  "success": true,
  "vms": [
    {
      "id": "3b8c2d1e-4a56-4f61-9f2c-8e2e15d6b2a4",
      "name": "win10-debugger",
      "role": "debugger",
      "debuggerIp": "192.168.100.100",
      "status": "RUNNING",
      "pid": 804605,
      "vncDisplay": 1,
      "vncPort": 5901,
      "wsUrl": "/ws/vnc/5901",
      "ip": "192.168.100.100",
      "mac": "52:54:00:c1:ef:86",
      "cpu": 2,
      "ram": 4096,
      "diskBytes": 24905908224
    }
  ]
}
```

Field notes:

- `id` is the immutable VM identity used by the portal UI. API callers may use
  either this UUID or the unique mutable `name` in `:name` route parameters;
  names remain unique and are the preferred human-facing selector.

- `status`: `RUNNING` or `STOPPED`. Detected via `pgrep` on the QEMU process,
  with a fallback probe of the VM's `monitor.sock` (in that case `pid` is the
  string `"Host/Ext"` instead of a number).
- `ip`: the configured static IP, or the current DHCP
  lease for the VM's MAC, or `null` if no lease exists yet.
- `vncDisplay`/`vncPort`/`wsUrl`: `null` while the VM is stopped.
- `ram` is in MB, `diskBytes` is the qcow2 file size in bytes.

### `POST /api/vms/create`

Create and launch a new VM through the shared Node backend.

Request body:

```json
{
  "name": "win10-test",          // required; [A-Za-z0-9_-]+
  "iso": "Win10_22H2.iso",       // required; must exist in ISOs/ (see GET /api/isos)
  "role": "default",             // optional; e.g. default | debugger | debuggee
  "cpu": 2,                      // optional; 1-64
  "ram": 4096,                   // optional; MB, 512-131072
  "ip": "",                      // optional; "dhcp" or a dotted-quad static IP
  "debuggerIp": "",              // optional; debugger host IP (alias: debugger_ip)
  "audioDevice": "none"          // optional; none | intel-hda
}
```

Response: `{ "success": true, "message": "...", "output": "<vm-create stdout>" }`.

### `POST /api/vms/:name/start`
### `POST /api/vms/:name/stop`
### `POST /api/vms/:name/reset`

Lifecycle operations, delegated to `bin/vm-manager <action> <name>`. No request
body. Response: `{ "success": true, "message": "...", "output": "..." }`.
Errors: `400` for an invalid VM name, `500` with the tool's stderr on failure.

### `GET /api/vms/:name/config`

Return the effective host and guest-facing settings. `:name` accepts either the
immutable VM ID or its unique display name.

```json
{
  "success": true,
  "config": {
    "id": "3b8c2d1e-4a56-4f61-9f2c-8e2e15d6b2a4",
    "name": "win10-target",
    "ip": "192.168.100.42",
    "debuggerIp": "192.168.100.100",
    "audioDevice": "intel-hda"
  },
  "restartRequired": true,
  "debuggerRebootRequired": false
}
```

### `PATCH /api/vms/:name/config`

Update any subset of `name`, `ip` (`dhcp` or IPv4), `debuggerIp`, and
`audioDevice` (`none` or `intel-hda`). Renames are host/QEMU display-name
changes and do not rename Windows. Name and audio changes are host-only;
normal-IP and debugger-IP changes require a running, healthy WinExecutor and
are persisted only after guest-side verification. An audio change on a running
VM sets `restartRequired`; a verified debugger-IP change sets
`debuggerRebootRequired`. Network migrations can return
`outcome: "uncertain"` with old and requested addresses when verification is
lost; operators should recover through the VNC console rather than power-cycle
automatically. A debugger host change also requires guest read-back. If its
BCDEdit job times out or read-back fails, the API reports an uncertain outcome;
inspect `bcdedit /dbgsettings` in the debuggee before retrying.
Changing a debugger VM's own `ip` changes only that VM. Debuggee VMs keep their
configured `debuggerIp` until each is changed explicitly.
For a running debuggee, `GET /api/vms/:name/config?verifyGuest=1` also returns
`guestDebuggerIp` (or `null` if it cannot be read). If that differs from the
saved address, `PATCH` with `debuggerIp` and `forceDebuggerIp: true` reapplies
the requested address; the UI offers this through Save after showing the drift.

Validation failures return `400`, name/state conflicts `409`, definitive guest
failures `502`, and verification timeouts `504`.

---

## 3. Snapshots

Snapshot names must match `[A-Za-z0-9_.-]{1,128}`.

### `GET /api/vms/:name/snapshots`

List qcow2 internal snapshots (read asynchronously via `qemu-img info --output=json -U`).
The list shares the per-VM operation lock. A failed image query returns an error.

```json
{
  "success": true,
  "snapshots": [
    { "id": "1", "tag": "clean-install", "vmSize": "2.1 GiB", "vmStateSize": 2254857830,
      "date": "2026-07-10 14:02:11", "vmClock": "01:23:45.678" }
  ]
}
```

### `POST /api/vms/:name/snapshots`

Create a snapshot. Body: `{ "snapshot": "<name>" }`.
Delegates to `bin/vm-manager snapshot create <vm> <name>`.
An existing tag returns HTTP 409 for both running and stopped VMs.

### `POST /api/vms/:name/snapshots/:snap/restore`

Restore the named snapshot (`bin/vm-manager snapshot restore`). No body.
If the VM is stopped and the snapshot has saved VM state, restore starts QEMU
with `-loadvm`. A disk-only snapshot is applied to disk and leaves a stopped VM
stopped. Duplicate tags return HTTP 409 because the requested snapshot is
ambiguous.

### `DELETE /api/vms/:name/snapshots/:snap`

Delete the named snapshot (`bin/vm-manager snapshot delete`).
Duplicate tags return HTTP 409. The portal does not read MCP configuration or
protect snapshots named in it; deleting one may leave MCP restores unable to
find their configured snapshot.

### `DELETE /api/vms/:name/snapshots/id/:id`

Recover a duplicate tag by deleting its first listed entry while the VM is
stopped. The server checks that the selected ID is the one `qemu-img` will
delete by tag. Later duplicate IDs cannot be selected until earlier entries
have been removed.

Snapshot and lifecycle mutations use a per-VM `flock` under `paths.vms/.vm-locks`
to coordinate portal requests and direct `vm-manager` CLI processes. Live
`savevm` and `loadvm` use a 10-minute HMP timeout by default; set
`NTPILOT_SNAPSHOT_HMP_TIMEOUT_MS` to change it. A timeout reports an unknown
outcome rather than asserting that the operation failed.

---

## 4. Service connection settings

### `GET /api/vms/:name/config/services`

Return the selected machine's watchdog, WinExecutor, and (for debugger VMs)
WinDBGRemote connection settings. Passwords are never returned; `hasPassword`
only indicates whether one is stored.

```json
{
  "success": true,
  "services": {
    "watchdog": { "username": "nozomi", "port": 8444, "hasPassword": true },
    "winexecutor": { "username": "nozomi", "port": 8443, "hasPassword": true },
    "windbgremote": { "username": "nozomi", "port": 5500, "timeoutMs": 60000, "hasPassword": true }
  }
}
```

### `PATCH /api/vms/:name/config/services`

Rotate credentials or ports for one VM. The manager authenticates with that
VM's current watchdog record, applies and verifies the guest change, and then
atomically persists the new values under the VM's stable UUID in
`portal.yaml`. The VM must be running and its watchdog reachable. An omitted or
empty password preserves the current secret. WinDBGRemote `timeoutMs` is local
to the portal but is still stored on this machine record.

## 5. Debugger console (windbgremote proxy)

These endpoints proxy to the **windbgremote** service running inside a
`role: debugger` VM (HTTPS + Basic auth on the VM, self-signed cert). The
portal resolves the VM's IP itself; clients never talk to the VM directly.

**Error semantics are different here.** VM-level failures use HTTP status
codes, but once the proxy call is attempted the response is always HTTP `200`
and the client branches on the payload:

| Payload | Meaning |
| :--- | :--- |
| `{ "success": true, "result": ... }` | Command executed; `result` is windbgremote's result object |
| `{ "success": false, "code": "...", "error": "...", "httpStatus": n }` | windbgremote was reachable but returned an error (e.g. `AUTH_FAILED`, `COMMAND_REJECTED`) |
| `{ "success": false, "unreachable": true, "error": "host:port -- ..." }` | The service could not be contacted (VM booting, service down, timeout) |

Pre-proxy errors: `400` (invalid name / not a debugger VM), `404` (VM not
found), `409` (debugger VM has no known IP yet).

### `GET /api/vms/:name/debugger/status`

Target status (`/target/status` on windbgremote). Short 8 s timeout so an
offline VM fails fast.

### `POST /api/vms/:name/debugger/attach`
### `POST /api/vms/:name/debugger/detach`

Attach to / detach from the kernel target. No body. Timeouts: 45 s / 20 s.

### `POST /api/vms/:name/debugger/interrupt`
### `POST /api/vms/:name/debugger/resume`

Break into / resume the target. No body. Timeout: 25 s.

### `POST /api/vms/:name/debugger/command`

Execute a debugger command. Body: `{ "command": "!process 0 0" }`.
The configured `timeoutMs` is passed to windbgremote as its own budget; the
proxy waits `timeoutMs + 5000` so the debugger's timeout wins and returns a
clean error.

Step/trace commands (`t`, `p`, `pt`, `tt`, `pa`, `wt`) are rejected by
windbgremote with `code: "COMMAND_REJECTED"`; retry them on `/step`.

### `POST /api/vms/:name/debugger/step`

Execute a step/trace command that resumes target execution.
Body: `{ "command": "p" }`. Same timeout behavior as `/command`.

### `GET /api/debug-states`

Break-state overview used by the dashboard to flag a debuggee as **breaked**
(its target halted by the debugger). For every **running** debugger that has at
least one running debuggee whose `debuggerIp` matches, the portal queries that
debugger's windbgremote `/target/status` (short 3.5 s timeout, all in parallel)
and returns the result keyed by the debugger's IP:

```json
{
  "success": true,
  "debuggers": {
    "192.168.100.100": { "reachable": true, "session_state": "attached", "target_state": "stopped" }
  }
}
```

Per-debugger fields:

- `reachable: false`: windbgremote could not be contacted (offline / mid-attach / TLS); its debuggees fall back to their plain running status.
- `reachable: true` with `authFailed: true`: reached but Basic auth was rejected.
- `reachable: true` with `error: true`: reached but windbgremote returned an error envelope.
- otherwise `session_state` (`attached` / `detached` / ...) and `target_state` (`running` / `stopped` / `unresponsive` / `unknown`).

A debuggee is shown as **breaked** only when its debugger entry is
`reachable`, `session_state === "attached"`, **and** `target_state === "stopped"`.
This is inherently only knowable while a debug session is attached; with no
session attached the debuggee simply shows `RUNNING`. Debuggers not known to the
portal (external hosts) are not queried. The endpoint never fails the request;
a bad debugger only affects its own entry.

### `GET /api/service-states`

Guest-service reachability overview used by the dashboard to enable or disable
per-VM actions. For every running VM with a known IP, the portal probes
windbgremote `/health` (debugger role) and winexecutor `/health` (both roles) in
parallel with a 2 s timeout, using the credentials from its own `services`
configuration:

```json
{
  "success": true,
  "services": {
    "win10-debugger": { "debugger": true, "fileManager": true },
    "win10-debuggee": { "debugger": false, "fileManager": true }
  }
}
```

`debugger` is only ever true for a debugger-role VM. A stopped VM, an unknown
IP, or a failed probe yields `false` rather than an error: like
`/api/debug-states`, this endpoint never fails the request, and an inventory
failure returns `{ "success": true, "services": {} }`. Both flags mean "the
service answered a health check", never that a debug session is attached or a
target is running.

---

## 6. File manager (winexecutor proxy)

These endpoints proxy to the **winexecutor** service, which runs on **every** lab
VM (debugger *and* debuggee), listening on HTTPS with a self-signed cert and
Basic auth. The browser never contacts winexecutor directly; the portal makes
the call server-side, from the host, to the VM's own IP. Directory browsing runs
a small PowerShell listing script through winexecutor's `/process/run`; download,
upload, and delete map to its file/process APIs.

Pre-proxy errors: `400` (invalid VM name / bad arguments), `404` (VM not found),
`409` (the VM has no known IP yet). When winexecutor cannot be reached the JSON
body carries `unreachable: true` with an `error` string.

> A **breaked** debuggee is frozen by the debugger, so winexecutor cannot service
> requests. These endpoints still exist, but the dashboard disables the **Files**
> button for a debuggee while it is breaked (see [`GET /api/debug-states`](#get-apidebug-states));
> calls made against a halted target would simply time out as `unreachable`.

### `GET /api/vms/:name/files/list?path=<dir>`

List a directory. An empty/absent `path` lists the filesystem drives ("This PC").

```json
{
  "success": true,
  "path": "C:\\Windows\\Temp",
  "parent": "C:\\Windows",
  "entries": [
    { "name": "logs", "path": "C:\\Windows\\Temp\\logs", "is_dir": true,  "size": 0,   "modified_at": "2026-07-13T17:27:40.381Z" },
    { "name": "a.txt","path": "C:\\Windows\\Temp\\a.txt","is_dir": false, "size": 22,  "modified_at": "2026-07-13T17:27:53.696Z" }
  ]
}
```

`parent` is `""` for a drive root (its parent is the drives view) and `null`
when already at the drives view. Failures to read a folder return
`{ "success": false, "error": "..." }`.

### `GET /api/vms/:name/files/download?path=<file>`

Download a file. On success the response is the raw bytes with
`Content-Disposition: attachment` (not JSON). Errors are JSON: `404` when the
file is missing, `502` otherwise.

### `POST /api/vms/:name/files/upload`

Upload a file into a directory. Body:
`{ "path": "C:\\dest\\dir", "name": "file.bin", "content_base64": "...", "overwrite": true }`.
`name` must be a bare filename (no separators or `..`). Parent directories are
created as needed. Response: `{ "success": true, "result": { "path", "size", "sha256" } }`.

> The upload body carries the whole file as base64, so the server raises the
> JSON body limit to 256 MB for this route family.

### `POST /api/vms/:name/files/delete`

Delete a file or directory (recursive). Body: `{ "path": "C:\\dest\\dir" }`.
Response: `{ "success": true }`.

---

## 7. PowerShell console (winexecutor proxy)

A command runner for **every** winexecutor machine (debugger *and* debuggee),
over the same proxy as the file manager. Each command is a fresh
`powershell.exe -NoProfile -NonInteractive -EncodedCommand`, so nothing carries
over between commands: not the working directory, not variables, not imported
modules.

Commands are **started, polled and stopped** rather than awaited in a single
request. That is what lets a caller end a command that would otherwise run
forever, and it is why **no deadline is imposed**: the only bounds are the
process exiting or a `stop` call.

The command is run as typed, prefixed only with
`$ProgressPreference = 'SilentlyContinue'` so that progress records do not
appear on stderr and look like a failure.

Pre-proxy errors match the file manager: `400` (invalid VM name / bad
arguments), `404` (VM not found), `409` (IP not known yet).

### `GET /api/vms/:name/powershell/status`

winexecutor reachability, for the console's status pill. Short 5 s timeout so an
offline VM fails fast. `{ "success": true, "result": { ... } }`, or
`{ "success": false, "unreachable": true, "error": "..." }`.

### `POST /api/vms/:name/powershell/start`

Start a command. Body: `{ "command": "Get-ChildItem C:\\" }`. Returns the job
id to poll: `{ "success": true, "job_id": "job-1" }`. An empty command is `400`.

### `GET /api/vms/:name/powershell/job/:jobId`

Poll one job. A command that *fails* is still a successful call; the error is
reported in `stderr` and `exit_code`, not in `success`.

```json
{
  "success": true,
  "result": {
    "state": "exited",
    "running": false,
    "stdout": "...",
    "stderr": "...",
    "exit_code": 1,
    "truncated": false
  }
}
```

`running` is false for the terminal states `exited`, `failed`, `killed` and
`lost`. `truncated` reports winexecutor's per-job output cap. powershell.exe
serialises its error stream as CLIXML once stderr is redirected; the portal
unwraps it back into plain text, so `stderr` is what the user would have seen
at a console.

### `POST /api/vms/:name/powershell/stop/:jobId`

Stop a running command. No body. winexecutor kills the process and waits briefly
for it to die, so the returned job (same shape as `/job/:jobId`) reflects the
real state, including whatever the command printed before it was stopped.

> This kills `powershell.exe` itself. A native child process it spawned may
> outlive it.

---

## 8. MCP guest-service proxy

The MCP uses raw name-based proxy routes. Portal resolves the current guest
IP from inventory and injects its configured guest credentials. Requests are
accepted only while the VM is `RUNNING`, and only the routes listed below can
be reached. Upstream HTTP status codes and `{ "ok", "result", "error" }`
envelopes are preserved.

WinExecutor base: `/api/vms/:name/services/winexecutor`

- `GET /health`
- `POST /files/upload`, `/files/download`, `/files/delete`
- `POST /process/run`, `GET /process/list`
- `GET /process/status/:jobId`
- `POST /process/stop/:jobId`, `/process/kill/:jobId`
- `POST /reset`

WinDBGRemote base: `/api/vms/:name/services/windbgremote`

- `GET /health`, `GET /target/status`
- `POST /attach`, `/detach`, `/reset`
- `POST /target/interrupt`, `/target/resume`
- `POST /command`, `/step`

Proxy errors use the same guest envelope with codes such as `VM_NOT_FOUND`,
`VM_NOT_RUNNING`, `VM_IP_UNKNOWN`, `SERVICE_UNREACHABLE`, and
`INVALID_SERVICE_RESPONSE`. Long-running requests have no independent manager
deadline: client cancellation closes the guest request. For operations with a
guest `timeout_ms`, the proxy socket budget is that timeout plus a five-second
transport margin. Health probes retain a short fixed bound.

---

## 9. Host information

### `GET /api/isos`

List installer images available in `ISOs/`:

```json
{ "success": true, "isos": [ { "name": "Win10_22H2.iso", "sizeBytes": 5969248256 } ] }
```

### `GET /api/host-stats`

Host hardware/utilization stats from `bin/device-stats -j`:
`{ "success": true, "stats": { ... } }`. `500` if the tool fails or emits
invalid JSON.

### `GET /api/system`

Quick host summary: `{ "success": true, "memory": "<free -m output>", "uptime": "up 3 days, ..." }`.
Falls back to `{ "success": true, "uptime": "Online" }` if the commands fail.

---

## 10. VNC WebSocket proxy

### `GET /ws/vnc/:target` (WebSocket upgrade)

Bidirectional raw-byte proxy between the browser (noVNC/RFB) and a QEMU VNC
server. `:target` may be a **VM name**, a **VNC display number**, or a **VNC
port**: in every case it is resolved against the list of *running* VMs, never
trusted directly, so the proxy cannot be used as an open TCP tunnel.

- The upgrade request must carry the same Basic auth credentials as the rest
  of the portal (browsers reuse the page's credentials automatically);
  otherwise the socket is rejected with `401`.
- A handshake whose `Origin` or `Sec-Fetch-Site` marks it as cross-site is
  rejected with `403`, by the same rule as other requests (see section 1).
- If the target VM is not running or its VNC port is unknown, the WebSocket is
  closed with code `1008`.
- The QEMU endpoint is probed on `127.0.0.1` first, then the default gateway
  (for setups where QEMU runs outside the container).

The frontend uses the `wsUrl` field from `GET /api/vms` and picks `wss:`
automatically when the page is served over HTTPS.

---

## 11. VM screenshots (VNC)

### `GET /api/vms/:name/screenshot`

Capture the current display of a **running** VM straight from its QEMU VNC
server (noVNC/RFB, `raw` encoding). The VM is resolved by name against the
running-VM inventory, exactly like the WebSocket proxy: a stopped VM has no VNC
port and is rejected, and the caller can never supply its own host/port.

This does not go through the guest OS, so it works while the guest is hung,
stopped in WinDBG, or still installing; only the QEMU process has to be up.

**Query parameters** (all optional):

| Parameter | Default | Meaning |
|---|---|---|
| `scale` | `0.5` | Downscale factor, `0 < scale <= 1`. `1` is native resolution. |
| `max_width` | `0` (off) | Cap the delivered image width in pixels (aspect preserved). |
| `compress_level` | `9` | PNG deflate level, `0`-`9`. |

The image is always written as 8-bit RGB PNG (the opaque alpha channel is
dropped), which keeps a screenshot small enough to pass around.

**Response** `200 image/png`, `Cache-Control: no-store`, plus
`X-Screenshot-Width` / `X-Screenshot-Height` describing the delivered image.

**Errors** (JSON `{ "success": false, "error": "...", "code": "..." }`):

| Status | Code | Meaning |
|---|---|---|
| `400` | `INVALID_SCREENSHOT_OPTION` | An option was out of range or not a number |
| `404` | `VM_NOT_FOUND` | No configured VM with that name |
| `409` | `VM_NOT_RUNNING` | The VM is stopped, or its VNC port is unknown |
| `501` | `VNC_AUTH_REQUIRED` | The VNC server requires a password |
| `502` | `VNC_UNREACHABLE` / `VNC_PROTOCOL_ERROR` | The VNC connection failed or the protocol broke |
| `504` | `VNC_TIMEOUT` | No framebuffer arrived within the capture deadline (10 s) |

```bash
curl -su manager:secret -o shot.png \
  'https://portal.example:8443/api/vms/win10-debuggee/screenshot?scale=0.25'
```
