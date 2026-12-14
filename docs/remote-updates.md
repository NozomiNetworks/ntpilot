# Updating the Windows lab tools

This replaces the guest binaries on an already-installed lab in place, keeping
its configuration, credentials, and scheduled task. For a first installation,
use the [installation guide](installation.md) instead.

From the monorepo root:

```sh
portal/bin/update-remotes \
  --config config/portal.yaml --insecure \
  --report /tmp/remote-update-report.json
```

The updater uses the shared Node VM backend. Machine addresses and each
machine's watchdog, WinExecutor, and WinDBGRemote credentials come from
`portal.yaml`; there is no updater-specific live configuration. Watchdog is a
host-maintenance implementation detail: this command contacts it directly and
the Portal guest-service proxy deliberately exposes no watchdog route.

Building requires Go, CMake, and the `x86_64-w64-mingw32-g++-posix` compiler.
On Debian, install `cmake` and `g++-mingw-w64-x86-64-posix` in addition to Go.

Every guest must already serve the watchdog management API on `8444`; the guest drives its own update, so an installation that cannot accept the request is refused up front rather than updated from outside. Reinstall such a machine with its role installer.

It freshly builds the current working tree, then updates the debuggee followed by the debugger:

- Both machines: `winexecutor.exe` and `watchdog.exe`.
- Debugger also runs: `windbgremote.exe` and `dbgeng-rest.exe`.

Existing watchdog YAML, credentials, kernel connection, scheduled task, launcher, and firewall settings are preserved. The installation must already have its watchdog scheduled task registered and running, and the standard `C:\lab\bin` layout.

That scheduled task is a hard precondition, not a convention. The update helper stops every managed service and Task Scheduler is the only thing that starts them again, so it is verified twice before anything is lost: `POST /api/v1/updates` refuses with `409 TASK_NOT_REGISTERED` rather than let the watchdog stop its services and exit, and the helper checks again before its first destructive step. A guest whose task was deleted fails as a no-op instead of ending up with nothing running.

The task's name comes from the guest's own `api.task_name`. Re-register a missing task with the installer's own launcher, from an elevated shell. WinExecutor must run elevated to manage SYSTEM tasks, and an unelevated one fails this with `Access is denied`:

```text
schtasks /create /tn NTPilot-Watchdog /tr "cmd.exe /d /c C:\lab\bin\run-watchdog.cmd" ^
  /sc onstart /ru SYSTEM /rl HIGHEST /f
```

Starting the helper is verified too. The helper records its state before its
first destructive step, and `POST /api/v1/updates` waits for that record before
the watchdog stops its services and exits; a helper that never runs is reported
as `500 UPDATE_HELPER_SILENT` and the guest keeps running untouched.

Restarting it is verified rather than assumed. `schtasks /run` exits 0 even when Task Scheduler silently declines to start the task, typically because the previous instance ended moments earlier and has not been reaped, so the helper waits for a watchdog process to actually appear and retries the start if none does. Trusting the exit code here is what leaves a guest with every service stopped and an update that believes it succeeded.

Each update stages its files under a unique `C:\lab\updates\<id>` directory and checks their SHA-256 hashes before stopping services. A temporary `NTPilot-Update-<id>` SYSTEM task performs the replacement, retaining previous binaries in `backup`; the helper lives inside the staged `watchdog.exe`, so no updater binary or PowerShell script is installed on the guest. It restarts the existing watchdog and waits up to 180 seconds for confirmation from the caller. Before confirming, the caller re-reads the installed hashes from the guest through `GET /api/v1/binaries` and checks service health, debugger attachment, and running debuggee state. Unconfirmed updates restore the previous binaries and restart the watchdog.

The watchdog serves one update at a time: a second `POST /api/v1/updates` is refused with `409 UPDATE_IN_PROGRESS` while any staged update has not reached a terminal state. A stage records its state before the helper touches anything, so an update interrupted by a crash or a power cut is never replayed when Windows runs the leftover task at the next boot. Each watchdog start also deletes leftover `NTPilot-Update-*` tasks and prunes all but the five most recent finished stages.

Services briefly disconnect during replacement. The debugger is detached and reattached, so debugger-session state is lost; the updater resumes the target. Run it while the pair is available for maintenance. Automatic rollback needs the remote apply process and Windows to remain operational; it cannot recover a powered-off or crashed VM. After a debugger rollback, attachment/resume may require intervention.

Inspect `result.json` and `update.log` in the remote stage directory if the caller fails. States are `running`, `awaiting_confirmation`, `complete`, `rolled_back`, or `failed`; the last three are terminal. A stage that stops being written to is treated as abandoned after ten minutes, so an interrupted helper cannot wedge every later update. Staging errors are reported synchronously by `POST /api/v1/updates` before any service change. The optional local JSON report records successfully committed machines, backup paths, and hashes. Backups and staged artifacts are retained for inspection.

Useful options:

```sh
# Update only the debugger; still validates the connected debuggee.
portal/bin/update-remotes --config config/portal.yaml --insecure --roles debugger

# Deploy artifacts from an explicitly selected previous build.
portal/bin/update-remotes --config config/portal.yaml --insecure \
  --no-build --build-dir tools/build/remote-update

# Update explicitly selected machines instead of every machine with a role.
portal/bin/update-remotes --config config/portal.yaml --insecure \
  --machines win10-debugger win10-debuggee
```

This updater does not update the Portal, local MCP process, third-party
utilities, installer archives, or VM snapshots. Restoring an older snapshot
can restore older tool binaries; rerun the updater afterward.
