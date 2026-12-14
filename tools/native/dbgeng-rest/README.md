# dbgeng-rest

A native Windows helper that preserves the WinDBGRemote REST contract while
driving `dbgeng.dll` internally. It is meant to be launched and supervised by
`windbgremote` (the Go TLS terminator), bound to a loopback-only address.

## Role in the two-tier stack

```
client ──TLS+auth──▶ windbgremote (Go)  ──loopback HTTP──▶ dbgeng-rest.exe ──▶ dbgeng.dll ──▶ kernel target
```

`windbgremote` terminates TLS/auth and proxies the REST routes; `dbgeng-rest`
owns COM/DbgEng and the kernel-debug session. `windbgremote` launches the helper
as a sibling binary and ties its lifetime to itself via a Windows job object.

## What it implements

- dynamic `dbgeng.dll` load and `IDebugClient` / `IDebugControl` creation,
- kernel attach (`AttachKernel`) with output and event callbacks,
- a dedicated engine worker thread that serializes all DbgEng work,
- an HTTP listener that serves the WinDBGRemote routes immediately while the
  initial attach runs on a background thread,
- `/target/status`, `/target/interrupt`, `/target/resume`, `/command`, `/step`,
  `/reset`, `/session/*`, `/health`,
- per-command output capture with WinDbg syntax preserved,
- stop-reason classification (`interrupt`, `breakpoint`, `exception`,
  `bugcheck`) and stop-context preservation across later status refreshes,
- a thread-safe state cache mapping DbgEng execution state to the REST schema,
- a stub backend for host (non-Windows) builds and tests.

## Intended architecture

- `EngineSession`: owns the future DbgEng engine thread and session lifecycle.
- `StateCache`: thread-safe cache for `session_state`, `target_state`, stop reason, and last event.
- `HelperApi`: typed route-handler layer that maps engine results to the established WinDBGRemote error/status model.
- `main.cpp`: process entrypoint and lifetime wiring.

## Build notes

This helper is expected to be built on Windows.

The repository build scripts use this CMake project for the Windows helper;
host builds provide the stub backend for offline validation.

Example local build on Linux for host validation:

```bash
cmake -S native/dbgeng-rest -B /tmp/dbgeng-rest-build
cmake --build /tmp/dbgeng-rest-build -j
ctest --test-dir /tmp/dbgeng-rest-build --output-on-failure
```

Example MinGW cross-build for a Windows-targeted skeleton binary:

```bash
cmake -S native/dbgeng-rest -B /tmp/dbgeng-rest-win \
  -DCMAKE_SYSTEM_NAME=Windows \
  -DCMAKE_CXX_COMPILER=x86_64-w64-mingw32-g++-posix
cmake --build /tmp/dbgeng-rest-win -j
```

Use the `-posix` MinGW compiler variant here. The plain `-win32` toolchain in this environment does not provide working `std::mutex` / `std::condition_variable` support for this code.

## Test infrastructure

There is a native test target:

- `dbgeng-rest-tests`

It exercises:

- `EngineSession` lifecycle on the host-side stub engine,
- `HelperApi` and `RouteDispatcher`,
- stop-state preservation across later `/target/status` refreshes,
- command and step validation,
- a loopback HTTP integration path through `HttpServer`,
- an injected fake `DebugEngine` test double for bugcheck, timeout, disconnect, query-failure, reset, and operation-failure scenarios,
- and a scripted fake engine that can replay ordered debugger-state transitions across multiple operations, including reconnect/reboot-style recovery and failure-then-reset recovery paths.

`EngineSession` accepts an injectable `DebugEngine` factory, which makes it possible to test most debugger-state transitions without needing a live Windows kernel target.

The test runner executes a small scenario matrix with named cases, which makes failures easier to localize as the suite grows. Each case is registered with CTest as its own entry (`dbgeng-rest-tests.<case>`), so `ctest -R <case>` runs a single case and CI failures pinpoint the exact scenario. Passing an unknown case name to the runner exits non-zero, which keeps the CTest list in `CMakeLists.txt` honest. The fake-engine helpers under `tests/fake_debug_engine.h` support both:

- **stateful fakes** for broad behavior overrides, and
- **scripted action sequences** for precise transition ordering.

Current scripted scenarios explicitly cover:

- reconnect / reboot-like recovery windows,
- failure followed by reset recovery,
- bugcheck preservation across later status refreshes,
- and stale stop-reason clearing on session teardown.

The suite exercises the stub/fake engines and names their factories explicitly,
so it passes on a host build and on the cross-built `dbgeng-rest-tests.exe` run
on a Windows guest alike. The real DbgEng path is not covered there; it needs a
live kernel target over KDNET, and is validated against the lab debugger.
Production TLS/auth is handled by `windbgremote` in front of this helper, so the
helper itself binds a loopback HTTP port.

## Deployment

`dbgeng-rest.exe` is deployed alongside `windbgremote.exe` (e.g. `C:\lab\bin`)
and is normally started by `windbgremote`, not directly. Example flags when run
standalone for debugging:

```
dbgeng-rest.exe --listen 127.0.0.1:5007 \
  --kernel-connection net:port=50000,key=1.2.3.4 \
  --extension-path "C:\Program Files (x86)\Windows Kits\10\Debuggers\x64\winext;C:\Program Files (x86)\Windows Kits\10\Debuggers\x64"
```

Attach is always non-breaking (there is no `--initial-break`): the helper attaches
to KDNET and leaves the target running; break in later via `/target/interrupt`.

### Which `dbgeng.dll` gets loaded

The helper loads the first engine it finds, in this order:

1. `NTPILOT_DBGENG_DLL`, if set: an explicit override.
2. `<install root>\windbg\dbgeng.dll`, resolved next to the helper's own
   directory (`C:\lab\windbg` for a `C:\lab\bin\dbgeng-rest.exe`), then the
   literal `C:\lab\windbg\dbgeng.dll`.
3. The WDK engine under `Windows Kits\10\Debuggers\x64`.
4. Bare `dbgeng.dll`, via the loader's own search order.

Provisioning stages the modern WinDbg engine at (2); see
`InstallModernWinDbg.ps1` in the answer files. Prefer it: the WDK engine stalls
the KDNET transport on extension commands (`!drvobj`, `!devobj`, `!object`)
against drivers with no PDB, wedging the session until the helper is restarted,
whereas the modern engine answers them. It is a staged copy rather than the MSIX
install location because the latter is version-stamped and not readable by the
LocalSystem account the helper runs under.

If `--extension-path` is omitted, the helper derives the standard extension
directories from the loaded `dbgeng.dll` location and puts the Debugging Tools
directory ahead of System32 for extension DLL dependencies such as `dbghelp.dll`.
If `--symbol-path` is omitted, the helper uses `_NT_ALT_SYMBOL_PATH` and
`_NT_SYMBOL_PATH` from its process environment. If neither is set, it defaults
to `SRV*c:\Symbols*https://msdl.microsoft.com/download/symbols`.

## Remaining work

- integration tests for attach-time bugcheck and reconnect/reboot windows,
- richer bugcheck decoding (bugcheck code + arguments in `last_event`).
