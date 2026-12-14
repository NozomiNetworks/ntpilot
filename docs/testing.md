# Testing

The repository has four test layers. Three run offline on any checkout; the
fourth drives the real lab and is never run by CI.

| Suite | Command | Needs the live lab |
|---|---|---|
| Portal (Node) | `make test-portal` | no |
| Go unit (offline) | `make test-mcp-unit` | no |
| dbgeng-rest (C++) | CTest, see below | no |
| Go live (MCP + tools) | `make test-mcp-external` | **yes** |

## How to run

`make test` runs `test-portal` and then `test-mcp`, which is `test-mcp-unit`
followed by the live layer. It therefore needs the lab and resets it.
`make test-portal test-mcp-unit` runs only the offline layers.

- **Portal**: `make test-portal` runs `node --check server.js`, the `node --test`
  suites under `portal/server/tests/`, and `bash -n` over every script in
  `portal/bin/`.
- **Go offline**: `make test-mcp-unit` runs `go vet ./...` plus `go test` with
  every `TestLive*` test skipped, and `bash -n` over `tools/scripts/*.sh`.
- **Go live**: `make test-mcp-external` is destructive, see
  [below](#tests-that-need-the-live-lab).
- **C++**: configure and run with CTest directly:

  ```bash
  cmake -S tools/native/dbgeng-rest -B build/dbgeng-rest -DCMAKE_BUILD_TYPE=Release
  cmake --build build/dbgeng-rest -j
  ctest --test-dir build/dbgeng-rest --output-on-failure
  ```

`tools/scripts/tests.sh` is the shared entry point behind the Go targets. It
takes two selectors, `--unit` and `--external` (the default is `--unit`), and
forwards every other argument to `go test`, so a single live test runs as
`./tools/scripts/tests.sh --external -run TestLiveSmokeTest`. `--reset`
requires `--external`.

## What CI runs

`.github/workflows/ci.yml` triggers on pushes that touch code (`docs/**` and
`**/*.md` are ignored) and on manual dispatch:

| Job | Runs |
|---|---|
| `fmt-check` | `make fmt-check`: prettier for the Portal, clang-format for dbgeng-rest |
| `go-unit` | `make test-mcp-unit`: `go vet`, offline Go tests, script syntax |
| `portal` | `make test-portal`: `server.js` syntax, Node tests, `bin/` script syntax |
| `cpp` | CMake build + CTest unit and lifeline tests for `tools/native/dbgeng-rest` |
| `build` | cross-compile everything: `make -C tools build` and `make installers-sync` |

`ci-ok` gates on all five. CI has no QEMU host and no Windows guests, so no
live test runs there; the live layer is the only thing a green CI does not
prove.

## Tests that need the live lab

Every Go test named `TestLive*` drives the actual deployment; the tests live
in `tools/internal/mcp/live_integration_test.go` and
`tools/internal/mcp/live_tools_test.go`:
smoke test, soft reset, snapshot restore (directly and through a tool call),
driver installation, PnP enumeration, USB/IP simulator attach/detach,
debugger stepping and breakpoints, continue-through-BSOD, timeout recovery,
and file round-trips across both VMs. Everything else runs offline.

Requirements for the live run:

- `config/live.yaml` (or `NTPILOT_LIVE_CONFIG`), filled in as in
  [MCP compilation and configuration](mcp-setup.md)
- the Portal running and both VMs up with all guest services healthy
- the USB simulator binary; the runner builds it via `make busbip-sample` if
  `tools/build/usbip-bulk.exe` (or `NTPILOT_SIMULATOR_PATH`) is missing
- the installed USB/IP third-party driver package with original INF
  `usbip2_filter.inf` on the debuggee, used as the default source for PnP
  package-restaging coverage. The tests export it to a temporary guest
  directory and download the complete package to a host temp directory. If a
  different suitable package is available, set
  `NTPILOT_LIVE_DRIVER_INF` to its host-local INF file; the INF's neighboring
  package files must also be present.

Run it with `make test-mcp-external`, which calls
`./tools/scripts/tests.sh --external --reset`:

1. `TestLiveRestoreLab` bootstraps a known-good state by restoring the
   configured snapshots first (20-minute budget). If that fails, the live
   suite refuses to run on a dirty lab.
2. A preflight checks the Portal endpoint, the proxied WinExecutor and
   WinDBGRemote health endpoints, attaches or resets the debugger session,
   and waits up to 180 s for the debuggee to answer (resuming a target
   stopped at a boot breakpoint).
3. `go test -p 1 -count=1 -timeout 45m -v -run 'TestLive'` runs the live
   suite across `./cmd/ntpilot-mcp` and `./internal/mcp`.

The run is **destructive**: the suite reboots and snapshot-restores both VMs
repeatedly, and four tool-suite lifecycle operations carry a 10-minute budget
each. A full `--external --reset` pass takes roughly 25 minutes. Use
`--external` without `--reset` to skip the bootstrap restore when the lab is
already in a known-good state.

The PnP tests exercise package upload, `pnputil` staging, and the MCP install
tool plumbing using an already-installed package. They do not test first-time
driver installation or prove that a device loaded the package. The default
fixture is the installed USB/IP package whose original INF is
`usbip2_filter.inf`; if it is absent, the tests fail with instructions to
install it or set `NTPILOT_LIVE_DRIVER_INF`. A configured but invalid INF path
is an error and never falls back to the default fixture. When `pnputil /install`
returns 259 because the target device already has an up-to-date driver, the
tool suite accepts only the structured `DRIVER_PNP_INSTALL_FAILED` result that
also confirms the package upload/add succeeded and the device was already
up-to-date. That expected no-op is not evidence of a driver update or device
load; a successful install result is also accepted for an explicit
INF override.

`TestLiveLegacyDriverInstall` is skipped unless `NTPILOT_LIVE_DRIVER_SYS` is
set to a readable host-local `.sys` file that supports the tested legacy
service loading lifecycle. An invalid configured path fails. Ordinary live
runs therefore do not prove legacy image loading unless this optional fixture
is supplied. The test still checks service start and cleanup when run.
