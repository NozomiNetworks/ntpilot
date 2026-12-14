#if defined(_WIN32)

#define INITGUID
#include "dbgeng_rest/bugcheck_classification.h"
#include "dbgeng_rest/debug_engine.h"
#include "dbgeng_rest/dbgeng_callbacks.h"

#include <windows.h>
#include <dbgeng.h>
#include <objbase.h>

#include <algorithm>
#include <atomic>
#include <cctype>
#include <chrono>
#include <condition_variable>
#include <cstdio>
#include <ctime>
#include <cstdint>
#include <deque>
#include <functional>
#include <future>
#include <iomanip>
#include <limits>
#include <memory>
#include <mutex>
#include <optional>
#include <sstream>
#include <string>
#include <thread>
#include <utility>
#include <vector>

namespace dbgeng_rest
{
namespace
{

using DebugCreateFn = HRESULT(WINAPI*)(REFIID, PVOID*);

EngineError make_error(EngineErrorKind kind, std::string message)
{
    return EngineError{kind, std::move(message)};
}

std::string trim(std::string value)
{
    auto not_space = [](unsigned char c) { return !std::isspace(c); };
    value.erase(value.begin(),
                std::find_if(value.begin(), value.end(), not_space));
    value.erase(std::find_if(value.rbegin(), value.rend(), not_space).base(),
                value.end());
    return value;
}

std::string normalized_command(std::string value)
{
    value = trim(std::move(value));
    std::transform(
        value.begin(), value.end(), value.begin(),
        [](unsigned char c) { return static_cast<char>(std::tolower(c)); });
    return value;
}

constexpr auto kEventPollInterval = std::chrono::milliseconds(100);

using SteadyTimePoint = std::chrono::steady_clock::time_point;

SteadyTimePoint deadline_from_now(std::chrono::milliseconds timeout)
{
    if (timeout == std::chrono::milliseconds::max()) {
        return SteadyTimePoint::max();
    }
    return std::chrono::steady_clock::now() + timeout;
}

bool deadline_expired(SteadyTimePoint deadline)
{
    return deadline != SteadyTimePoint::max() &&
           std::chrono::steady_clock::now() >= deadline;
}

// Wait bound for the attach task: attach is always non-breaking, so the
// worker just runs AttachKernel and returns. startup_timeout plus margin is
// ample; anything beyond that budget means the worker is wedged, not working.
std::chrono::milliseconds
attach_invoke_bound(const EngineSessionOptions& options)
{
    if (options.startup_timeout == std::chrono::milliseconds::max()) {
        return std::chrono::milliseconds::max();
    }
    return options.startup_timeout + std::chrono::seconds(30);
}

std::optional<ULONG>
interrupt_timeout_seconds(std::chrono::milliseconds timeout)
{
    if (timeout.count() <= 0 || timeout == std::chrono::milliseconds::max()) {
        return std::nullopt;
    }
    const auto seconds = std::chrono::duration_cast<std::chrono::seconds>(
        timeout + std::chrono::milliseconds(999));
    return static_cast<ULONG>(std::max<long long>(1, seconds.count()));
}

// Full time remaining until the deadline. WaitForEvent on live kernel
// targets is always entered with INFINITE and bounded by an EXIT-interrupt
// guard, so there is no point slicing waits into poll intervals any more;
// each bounded pump costs one guard thread.
std::chrono::milliseconds next_wait_slice(SteadyTimePoint deadline)
{
    if (deadline == SteadyTimePoint::max()) {
        return std::chrono::milliseconds::max();
    }

    const auto now = std::chrono::steady_clock::now();
    if (now >= deadline) {
        return std::chrono::milliseconds(0);
    }

    return std::chrono::duration_cast<std::chrono::milliseconds>(deadline -
                                                                 now);
}

std::string hr_string(HRESULT hr, const char* where)
{
    std::ostringstream out;
    out << where << " failed (hr=0x" << std::hex << std::uppercase
        << static_cast<std::uint32_t>(hr) << ")";
    return out.str();
}

// UTC wall-clock timestamp, same convention as format_timestamp_utc() in
// engine_session.cpp plus milliseconds. Without it neither dbgeng-rest.log
// (stderr, captured by windbgremote) nor the debug trace can be correlated
// with watchdog.log or an incident timeline after the fact.
std::string log_timestamp_utc()
{
    const auto now  = std::chrono::system_clock::now();
    const auto time = std::chrono::system_clock::to_time_t(now);
    const auto ms   = std::chrono::duration_cast<std::chrono::milliseconds>(
                        now.time_since_epoch())
                        .count() %
                    1000;
    std::tm tm{};
#if defined(_WIN32)
    gmtime_s(&tm, &time);
#else
    gmtime_r(&time, &tm);
#endif
    std::ostringstream out;
    out << std::put_time(&tm, "%Y-%m-%dT%H:%M:%S") << '.' << std::setw(3)
        << std::setfill('0') << ms << 'Z';
    return out.str();
}

void debug_log(const std::string& message)
{
    const std::string stamped = log_timestamp_utc() + " " + message;
    std::fprintf(stderr, "[dbgeng-rest] %s\n", stamped.c_str());
    std::fflush(stderr);
    if (FILE* log = std::fopen(R"(C:\lab\logs\dbgeng-rest-debug.log)", "a");
        log != nullptr) {
        std::fprintf(log, "%s\n", stamped.c_str());
        std::fclose(log);
    }
}

std::string getenv_string(const char* name)
{
    if (name == nullptr || *name == '\0') {
        return {};
    }
    char       buffer[4096] = {};
    const auto len          = GetEnvironmentVariableA(
        name, buffer, static_cast<DWORD>(sizeof(buffer)));
    if (len == 0 || len >= sizeof(buffer)) {
        return {};
    }
    return std::string(buffer, buffer + len);
}

std::string dirname(std::string path)
{
    const auto pos = path.find_last_of("\\/");
    if (pos == std::string::npos) {
        return {};
    }
    return path.substr(0, pos);
}

std::string path_join(const std::string& base, const std::string& child)
{
    if (base.empty()) {
        return child;
    }
    const char last = base.back();
    if (last == '\\' || last == '/') {
        return base + child;
    }
    return base + "\\" + child;
}

std::string join_path_list(const std::vector<std::string>& paths)
{
    std::ostringstream out;
    bool               first = true;
    for (const auto& path : paths) {
        if (path.empty()) {
            continue;
        }
        if (!first) {
            out << ';';
        }
        out << path;
        first = false;
    }
    return out.str();
}

std::string module_directory(HMODULE module)
{
    char       buffer[MAX_PATH] = {};
    const auto len =
        GetModuleFileNameA(module, buffer, static_cast<DWORD>(sizeof(buffer)));
    if (len == 0 || len >= sizeof(buffer)) {
        return {};
    }
    return dirname(std::string(buffer, buffer + len));
}

bool file_exists(const std::string& path)
{
    const auto attributes = GetFileAttributesA(path.c_str());
    return attributes != INVALID_FILE_ATTRIBUTES &&
           (attributes & FILE_ATTRIBUTE_DIRECTORY) == 0;
}

// Where to look for the DbgEng engine, best first.
//
// The modern WinDbg engine resolves extension commands (!drvobj, !devobj,
// !object) against drivers with no PDB instead of stalling the way the WDK
// engine does, so prefer it. It ships as an MSIX whose install location under
// WindowsApps is both version-stamped and ACL-restricted, which a service
// account cannot rely on; provisioning therefore stages the engine's amd64
// payload beside the helper, in <install root>\windbg (C:\lab\windbg in the
// lab). Fall back to the WDK engine, which is all an unprovisioned box has.
std::vector<std::string> dbgeng_candidates()
{
    std::vector<std::string> candidates;
    const auto               add = [&candidates](std::string path) {
        if (path.empty()) {
            return;
        }
        const auto same_path = [&path](const std::string& existing) {
            return existing.size() == path.size() &&
                   std::equal(
                       existing.begin(), existing.end(), path.begin(),
                       [](char a, char b) {
                           return std::tolower(static_cast<unsigned char>(a)) ==
                                  std::tolower(static_cast<unsigned char>(b));
                       });
        };
        if (std::any_of(candidates.begin(), candidates.end(), same_path)) {
            return;
        }
        candidates.push_back(std::move(path));
    };

    add(getenv_string("NTPILOT_DBGENG_DLL"));
    if (const auto bin_dir = module_directory(nullptr); !bin_dir.empty()) {
        add(path_join(path_join(dirname(bin_dir), "windbg"), "dbgeng.dll"));
    }
    add(R"(C:\lab\windbg\dbgeng.dll)");
    add(R"(C:\Program Files (x86)\Windows Kits\10\Debuggers\x64\dbgeng.dll)");
    add(R"(C:\Program Files\Windows Kits\10\Debuggers\x64\dbgeng.dll)");
    // Last resort: whatever the loader's own search order turns up.
    add("dbgeng.dll");
    return candidates;
}

std::vector<std::string>
default_extension_dirs(const std::string& debugger_root)
{
    if (debugger_root.empty()) {
        return {};
    }
    return {
        path_join(debugger_root, "winext"),
        path_join(debugger_root, "winxp"),
        path_join(debugger_root, "exts"),
        debugger_root,
    };
}

std::string default_extension_path(const std::string& debugger_root)
{
    if (const auto env = getenv_string("NTPILOT_WINDBG_EXTENSION_PATH");
        !env.empty()) {
        return env;
    }
    return join_path_list(default_extension_dirs(debugger_root));
}

std::string default_symbol_path()
{
    const auto alt = getenv_string("_NT_ALT_SYMBOL_PATH");
    const auto sym = getenv_string("_NT_SYMBOL_PATH");
    if (!alt.empty() && !sym.empty()) {
        return alt + ";" + sym;
    }
    if (!alt.empty()) {
        return alt;
    }
    if (!sym.empty()) {
        return sym;
    }
    return R"(SRV*c:\Symbols*https://msdl.microsoft.com/download/symbols)";
}

void prepend_process_path(const std::vector<std::string>& paths)
{
    if (paths.empty()) {
        return;
    }
    const auto prefix = join_path_list(paths);
    if (prefix.empty()) {
        return;
    }
    const auto current = getenv_string("PATH");
    const auto next    = current.empty() ? prefix : prefix + ";" + current;
    SetEnvironmentVariableA("PATH", next.c_str());
}

void configure_debugger_dll_search(const std::string& debugger_root)
{
    if (debugger_root.empty()) {
        return;
    }
    if (!SetDllDirectoryA(debugger_root.c_str())) {
        debug_log("SetDllDirectoryA(" + debugger_root + ") failed");
    }
    auto dll_dirs = default_extension_dirs(debugger_root);
    dll_dirs.insert(dll_dirs.begin(), debugger_root);
    prepend_process_path(dll_dirs);
    debug_log("debugger tools directory set to " + debugger_root);
}

ExecutionStatus from_dbg_status(ULONG status)
{
    switch (status & DEBUG_STATUS_MASK) {
        case DEBUG_STATUS_GO:
        case DEBUG_STATUS_GO_HANDLED:
        case DEBUG_STATUS_GO_NOT_HANDLED:
            return ExecutionStatus::Go;
        case DEBUG_STATUS_STEP_BRANCH:
            return ExecutionStatus::StepBranch;
        case DEBUG_STATUS_STEP_INTO:
            return ExecutionStatus::StepInto;
        case DEBUG_STATUS_STEP_OVER:
            return ExecutionStatus::StepOver;
        case DEBUG_STATUS_BREAK:
            return ExecutionStatus::Break;
        case DEBUG_STATUS_NO_DEBUGGEE:
            return ExecutionStatus::NoDebuggee;
        default:
            return ExecutionStatus::Unknown;
    }
}

const char* execution_status_name(ExecutionStatus status)
{
    switch (status) {
        case ExecutionStatus::Break:
            return "break";
        case ExecutionStatus::Go:
            return "go";
        case ExecutionStatus::StepBranch:
            return "step_branch";
        case ExecutionStatus::StepInto:
            return "step_into";
        case ExecutionStatus::StepOver:
            return "step_over";
        case ExecutionStatus::NoDebuggee:
            return "no_debuggee";
        case ExecutionStatus::Unknown:
            return "unknown";
    }
    return "unknown";
}

HRESULT set_interrupt_cross_thread(
    PDEBUG_CLIENT root_client, PDEBUG_CONTROL fallback_control,
    ULONG interrupt_kind, const char* label,
    std::optional<ULONG> interrupt_timeout_seconds = std::nullopt)
{
    PDEBUG_CLIENT  thread_client = nullptr;
    PDEBUG_CONTROL control       = nullptr;
    const auto     co_hr = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
    const bool     co_initialized = SUCCEEDED(co_hr);
    HRESULT        client_hr      = E_NOINTERFACE;
    if (root_client != nullptr) {
        client_hr = root_client->CreateClient(&thread_client);
        if (SUCCEEDED(client_hr) && thread_client != nullptr) {
            client_hr = thread_client->QueryInterface(
                IID_IDebugControl, reinterpret_cast<void**>(&control));
        }
    }
    if (control == nullptr) {
        control = fallback_control;
    }
    if (control == nullptr) {
        if (thread_client != nullptr) {
            thread_client->Release();
        }
        if (co_initialized) {
            CoUninitialize();
        }
        return E_POINTER;
    }
    HRESULT timeout_hr = S_OK;
    if (interrupt_timeout_seconds.has_value()) {
        timeout_hr = control->SetInterruptTimeout(*interrupt_timeout_seconds);
    }
    const auto hr = control->SetInterrupt(interrupt_kind);
    {
        std::ostringstream out;
        out << label << " SetInterrupt("
            << (interrupt_kind == DEBUG_INTERRUPT_EXIT ? "EXIT" : "ACTIVE")
            << ") hr=0x" << std::hex << std::uppercase
            << static_cast<std::uint32_t>(hr);
        if (interrupt_timeout_seconds.has_value()) {
            out << " interrupt_timeout_s=" << std::dec
                << *interrupt_timeout_seconds << " timeout_hr=0x" << std::hex
                << std::uppercase << static_cast<std::uint32_t>(timeout_hr);
        }
        if (FAILED(client_hr) && root_client != nullptr) {
            out << " create_client_hr=0x" << std::hex << std::uppercase
                << static_cast<std::uint32_t>(client_hr);
        }
        if (FAILED(co_hr) && co_hr != RPC_E_CHANGED_MODE) {
            out << " coinit_hr=0x" << std::hex << std::uppercase
                << static_cast<std::uint32_t>(co_hr);
        }
        debug_log(out.str());
    }
    if (control != nullptr && control != fallback_control) {
        control->Release();
    }
    if (thread_client != nullptr) {
        thread_client->Release();
    }
    if (co_initialized) {
        CoUninitialize();
    }
    return hr;
}

struct NativeStepCommand {
    ULONG           debug_status{DEBUG_STATUS_BREAK};
    ExecutionStatus execution_status{ExecutionStatus::Unknown};
    const char*     label{nullptr};
};

std::optional<NativeStepCommand> native_step_command(const std::string& command)
{
    const auto normalized = normalized_command(command);
    if (normalized == "p") {
        return NativeStepCommand{DEBUG_STATUS_STEP_OVER,
                                 ExecutionStatus::StepOver,
                                 "step-over requested"};
    }
    if (normalized == "t") {
        return NativeStepCommand{DEBUG_STATUS_STEP_INTO,
                                 ExecutionStatus::StepInto, "trace requested"};
    }
    return std::nullopt;
}

SessionState session_state_from_dbg(ULONG status)
{
    switch (status) {
        case DEBUG_SESSION_ACTIVE:
            return SessionState::Attached;
        case DEBUG_SESSION_END:
        case DEBUG_SESSION_END_SESSION_ACTIVE_DETACH:
        case DEBUG_SESSION_END_SESSION_ACTIVE_TERMINATE:
        case DEBUG_SESSION_END_SESSION_PASSIVE:
            return SessionState::Detached;
        case DEBUG_SESSION_REBOOT:
        case DEBUG_SESSION_HIBERNATE:
            return SessionState::Disconnected;
        case DEBUG_SESSION_FAILURE:
            return SessionState::Failed;
        default:
            return SessionState::Disconnected;
    }
}

std::optional<ULONG64> read_register_u64(PDEBUG_CONTROL control,
                                         const char*    name)
{
    if (control == nullptr) {
        return std::nullopt;
    }
    PDEBUG_REGISTERS registers = nullptr;
    if (FAILED(control->QueryInterface(IID_IDebugRegisters,
                                       reinterpret_cast<void**>(&registers))) ||
        registers == nullptr) {
        return std::nullopt;
    }
    std::optional<ULONG64> value;
    ULONG                  index = 0;
    DEBUG_VALUE            reg{};
    if (SUCCEEDED(registers->GetIndexByName(name, &index)) &&
        SUCCEEDED(registers->GetValue(index, &reg)) &&
        reg.Type == DEBUG_VALUE_INT64) {
        value = reg.I64;
    }
    registers->Release();
    return value;
}

// Returns a "BugCheck 0x<code> (arg1, arg2, arg3, arg4)" summary when the
// target is sitting at a bugcheck, or empty when it is not. A nonzero code
// from ReadBugCheckData is the authoritative bugcheck signal: the break-in
// event itself usually reports as a plain exception (KeBugCheck2's break
// instruction), so event type alone cannot classify a BSOD.
std::string bugcheck_summary(PDEBUG_CONTROL control)
{
    ULONG   code = 0;
    ULONG64 a1 = 0, a2 = 0, a3 = 0, a4 = 0;
    if (control == nullptr ||
        FAILED(control->ReadBugCheckData(&code, &a1, &a2, &a3, &a4)) ||
        code == 0) {
        return {};
    }
    std::ostringstream out;
    out << "BugCheck 0x" << std::hex << std::nouppercase << code << " (0x" << a1
        << ", 0x" << a2 << ", 0x" << a3 << ", 0x" << a4 << ")";
    return out.str();
}

// Settles a break-in classification at stop-delivery time. `stashed` is what
// EventCallbacks::Exception could see when the break first arrived; by the time
// the engine delivers the stop, ReadBugCheckData may have become readable (or
// the registers may now be). A phase named by rcx is final: the kernel passed
// it to DbgBreakPointWithStatus and it cannot change, so it is never re-read;
// everything else is re-derived from current evidence and only falls back to
// the stashed class when the fresh read learns nothing.
BreakInClass resolve_break_in_class(PDEBUG_CONTROL              control,
                                    std::optional<BreakInClass> stashed,
                                    bool bugcheck_data_available)
{
    if (stashed.has_value() && (*stashed == BreakInClass::BugcheckFirst ||
                                *stashed == BreakInClass::BugcheckSecond)) {
        return *stashed;
    }
    const auto fresh = classify_break_in(BreakInEvidence{
        bugcheck_data_available, read_register_u64(control, "rcx")});
    if (fresh != BreakInClass::Ordinary) {
        return fresh;
    }
    return stashed.value_or(BreakInClass::Ordinary);
}

// stashed_class carries the classification EventCallbacks::Exception made when
// the break-in arrived, so a bugcheck proven by the DbgBreakPointWithStatus
// argument is still reported as a bugcheck when ReadBugCheckData has not caught
// up, rather than being downgraded to a generic breakpoint/exception stop.
DebugEvent
fetch_last_event(PDEBUG_CONTROL              control,
                 std::optional<BreakInClass> stashed_class = std::nullopt)
{
    if (control == nullptr) {
        return DebugEvent{"stop_detected", "no control interface"};
    }

    ULONG      type              = 0;
    ULONG      process_id        = 0;
    ULONG      thread_id         = 0;
    char       description[1024] = {};
    ULONG      description_used  = 0;
    const auto hr                = control->GetLastEventInformation(
        &type, &process_id, &thread_id, nullptr, 0, nullptr, description,
        static_cast<ULONG>(sizeof(description)), &description_used);
    if (FAILED(hr)) {
        return DebugEvent{"stop_detected",
                          hr_string(hr, "GetLastEventInformation")};
    }

    std::string summary =
        description_used > 0 ? std::string(description) : std::string{};
    auto bugcheck = bugcheck_summary(control);
    // A bugcheck is suspected when either source of evidence says so: the
    // bugcheck data itself, or the classification already made at the break.
    if (!bugcheck.empty() ||
        (stashed_class.has_value() && is_bugcheck_class(*stashed_class))) {
        // At a bugcheck stop the target sits on the int 3 inside
        // nt!DbgBreakPointWithStatus and rcx still holds the call's status
        // argument: DBG_STATUS_BUGCHECK_FIRST (3) before the crash dump is
        // written (resumable) or DBG_STATUS_BUGCHECK_SECOND (4), the
        // kernel's post-dump parking loop that re-breaks instantly on every
        // continue (real WinDbg cannot resume past it either).
        const auto klass =
            resolve_break_in_class(control, stashed_class, !bugcheck.empty());
        if (bugcheck.empty()) {
            // Structured bugcheck stop with an unreadable code: the phase is
            // proven, the code is not yet. Reporting it as a bugcheck with an
            // unknown code beats downgrading it to a generic status change.
            bugcheck = std::string("BugCheck (code not readable yet; ") +
                       break_in_class_name(klass) + ")";
        }
        if (!summary.empty()) {
            bugcheck += " — " + summary;
        }
        DebugEvent event{"bugcheck", std::move(bugcheck)};
        if (is_parked_bugcheck_class(klass)) {
            event.bugcheck_parked = true;
            event.summary +=
                " — dump complete; target parked until power-cycle";
        }
        return event;
    }
    switch (type) {
        case DEBUG_EVENT_BREAKPOINT:
            return DebugEvent{"breakpoint",
                              summary.empty() ? "breakpoint" : summary};
        case DEBUG_EVENT_EXCEPTION:
            return DebugEvent{"exception",
                              summary.empty() ? "exception" : summary};
        case DEBUG_EVENT_SYSTEM_ERROR:
            return DebugEvent{"bugcheck",
                              summary.empty() ? "system error" : summary};
        case DEBUG_EVENT_LOAD_MODULE:
            return DebugEvent{"module_load",
                              summary.empty() ? "module load" : summary};
        default:
            return DebugEvent{"stop_detected",
                              summary.empty() ? "stopped" : summary};
    }
}

// Symbolic name for the common NTSTATUS exception codes so the trace is
// readable without a lookup table. Empty for anything unrecognized; the raw
// hex code is always logged alongside.
std::string exception_code_name(DWORD code)
{
    switch (code) {
        case 0x80000002:
            return "DATATYPE_MISALIGNMENT";
        case 0x80000003:
            return "BREAKPOINT";
        case 0x80000004:
            return "SINGLE_STEP";
        case 0xC0000005:
            return "ACCESS_VIOLATION";
        case 0xC0000006:
            return "IN_PAGE_ERROR";
        case 0xC000001D:
            return "ILLEGAL_INSTRUCTION";
        case 0xC0000025:
            return "NONCONTINUABLE_EXCEPTION";
        case 0xC000008C:
            return "ARRAY_BOUNDS_EXCEEDED";
        case 0xC0000094:
            return "INTEGER_DIVIDE_BY_ZERO";
        case 0xC0000096:
            return "PRIVILEGED_INSTRUCTION";
        case 0xC00000FD:
            return "STACK_OVERFLOW";
        case 0xC0000409:
            return "STACK_BUFFER_OVERRUN";
        case 0xC0000602:
            return "FAIL_FAST";
        default:
            return {};
    }
}

// Renders an exception event for the trace: first/second chance, code (with
// symbolic name), faulting instruction address, non-continuable flag, and,
// for access violations, the access kind and target address carried in the
// exception parameters.
std::string format_exception_detail(const EXCEPTION_RECORD64* record,
                                    ULONG                     first_chance)
{
    std::ostringstream out;
    out << (first_chance != 0 ? "first-chance" : "second-chance");
    if (record == nullptr) {
        out << " (no record)";
        return out.str();
    }
    const auto code = record->ExceptionCode;
    out << " code=0x" << std::hex << std::uppercase
        << static_cast<std::uint32_t>(code);
    if (const auto name = exception_code_name(code); !name.empty()) {
        out << " (" << name << ")";
    }
    out << " at 0x" << static_cast<std::uint64_t>(record->ExceptionAddress);
    if ((record->ExceptionFlags & EXCEPTION_NONCONTINUABLE) != 0) {
        out << " non-continuable";
    }
    if (code == 0xC0000005 && record->NumberParameters >= 2) {
        const auto  access = record->ExceptionInformation[0];
        const char* kind   = access == 0   ? "read"
                             : access == 1 ? "write"
                             : access == 8 ? "execute"
                                           : "access";
        out << " (" << kind << " 0x"
            << static_cast<std::uint64_t>(record->ExceptionInformation[1])
            << ")";
    }
    return out.str();
}

class OutputCallbacks final : public IDebugOutputCallbacks
{
  public:
    explicit OutputCallbacks(DebugEventSink& sink) : sink_(sink) {}

    STDMETHOD(QueryInterface)(REFIID iid, PVOID* iface) override
    {
        if (iface == nullptr)
            return E_POINTER;
        *iface = nullptr;
        if (IsEqualIID(iid, IID_IUnknown) ||
            IsEqualIID(iid, IID_IDebugOutputCallbacks)) {
            *iface = static_cast<IDebugOutputCallbacks*>(this);
            AddRef();
            return S_OK;
        }
        return E_NOINTERFACE;
    }
    STDMETHOD_(ULONG, AddRef)() override { return ++refs_; }
    STDMETHOD_(ULONG, Release)() override
    {
        const auto refs = --refs_;
        if (refs == 0)
            delete this;
        return refs;
    }
    STDMETHOD(Output)(ULONG, PCSTR text) override
    {
        sink_.on_output_chunk(text == nullptr ? std::string{}
                                              : std::string{text});
        return S_OK;
    }

  private:
    std::atomic<ULONG> refs_{1};
    DebugEventSink&    sink_;
};

class DbgEngEngine;

class EventCallbacks final : public DebugBaseEventCallbacks
{
  public:
    EventCallbacks(DebugEventSink& sink, DbgEngEngine& owner,
                   PDEBUG_CONTROL control)
        : sink_(sink), owner_(owner), control_(control)
    {
    }

    STDMETHOD_(ULONG, AddRef)() override { return ++refs_; }
    STDMETHOD_(ULONG, Release)() override
    {
        const auto refs = --refs_;
        if (refs == 0)
            delete this;
        return refs;
    }
    STDMETHOD(GetInterestMask)(PULONG mask) override
    {
        if (mask == nullptr)
            return E_POINTER;
        *mask = DEBUG_EVENT_BREAKPOINT | DEBUG_EVENT_EXCEPTION |
                DEBUG_EVENT_LOAD_MODULE | DEBUG_EVENT_SYSTEM_ERROR |
                DEBUG_EVENT_SESSION_STATUS | DEBUG_EVENT_CHANGE_ENGINE_STATE;
        return S_OK;
    }
    STDMETHOD(Breakpoint)(PDEBUG_BREAKPOINT) override;
    STDMETHOD(Exception)(PEXCEPTION_RECORD64, ULONG) override;
    STDMETHOD(LoadModule)
    (ULONG64, ULONG64, ULONG, PCSTR, PCSTR, ULONG, ULONG) override;
    STDMETHOD(SystemError)(ULONG, ULONG) override;
    STDMETHOD(SessionStatus)(ULONG status) override;
    STDMETHOD(ChangeEngineState)(ULONG flags, ULONG64 argument) override;

  private:
    std::atomic<ULONG> refs_{1};
    DebugEventSink&    sink_;
    DbgEngEngine&      owner_;
    PDEBUG_CONTROL     control_{nullptr};
};

// Fires a SetInterrupt after `timeout` unless finish() is called first.
// With DEBUG_INTERRUPT_ACTIVE this requests a target break-in (used to bound
// long-running commands). With DEBUG_INTERRUPT_EXIT it forces an in-flight
// WaitForEvent to return E_PENDING without any target cooperation: the only
// way to bound WaitForEvent on a live kernel target, where finite timeouts
// are not implemented (E_NOTIMPL) and INFINITE must be passed.
//
// The worker thread is detached, never joined: CreateClient/SetInterrupt can
// block on the engine lock while the engine sits in a KDNET transport wait,
// and a finish() that joined would hang the caller (a pump slice's guard
// stuck in CreateClient would wedge the whole engine worker. The
// thread owns shared state and COM references, so it can safely outlive both
// the watchdog object and the debug session; it wakes and exits when the
// engine lock frees or the process ends.
class InterruptWatchdog
{
    struct Shared {
        std::mutex              mutex;
        std::condition_variable cv;
        bool                    done{false};
        std::atomic<bool>       fired{false};
    };

  public:
    InterruptWatchdog(PDEBUG_CLIENT client, PDEBUG_CONTROL control,
                      std::chrono::milliseconds timeout,
                      ULONG interrupt_kind = DEBUG_INTERRUPT_ACTIVE)
        : shared_(std::make_shared<Shared>())
    {
        if (control == nullptr || timeout.count() <= 0 ||
            timeout == std::chrono::milliseconds::max()) {
            return;
        }
        if (client != nullptr) {
            client->AddRef();
        }
        control->AddRef();
        armed_ = true;
        std::thread([shared = shared_, client, control, timeout,
                     interrupt_kind]() {
            const auto co_hr = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
            const bool co_initialized = SUCCEEDED(co_hr);
            {
                std::unique_lock<std::mutex> lock(shared->mutex);
                bool                         completed = shared->cv.wait_for(
                    lock, timeout, [&shared] { return shared->done; });
                while (!completed) {
                    shared->fired.store(true, std::memory_order_release);
                    lock.unlock();
                    set_interrupt_cross_thread(client, control, interrupt_kind,
                                               "watchdog");
                    lock.lock();
                    if (interrupt_kind != DEBUG_INTERRUPT_EXIT) {
                        break;
                    }
                    // An exit interrupt is dropped if it lands while the engine
                    // is between waits, so keep re-firing until cancelled to
                    // guarantee the next WaitForEvent returns E_PENDING.
                    completed = shared->cv.wait_for(
                        lock, std::chrono::milliseconds(500),
                        [&shared] { return shared->done; });
                }
            }
            control->Release();
            if (client != nullptr) {
                client->Release();
            }
            if (co_initialized) {
                CoUninitialize();
            }
        }).detach();
    }

    ~InterruptWatchdog() { finish(); }

    void finish()
    {
        if (!armed_) {
            return;
        }
        {
            std::lock_guard<std::mutex> lock(shared_->mutex);
            shared_->done = true;
        }
        shared_->cv.notify_all();
    }

    bool fired() const
    {
        return shared_->fired.load(std::memory_order_acquire);
    }

  private:
    std::shared_ptr<Shared> shared_;
    bool                    armed_{false};
};

// One-shot interrupt from a disposable detached thread. Engine calls from a
// caller thread can block on the engine lock (transport waits), so paths that
// must stay bounded (queued-task wake, detach, shutdown, reconnect wakes)
// fire the interrupt asynchronously and proceed immediately.
void fire_interrupt_async(PDEBUG_CLIENT client, PDEBUG_CONTROL control,
                          ULONG interrupt_kind, const char* label)
{
    if (control == nullptr) {
        return;
    }
    if (client != nullptr) {
        client->AddRef();
    }
    control->AddRef();
    std::thread([client, control, interrupt_kind,
                 label = std::string(label)]() {
        const auto co_hr = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
        set_interrupt_cross_thread(client, control, interrupt_kind,
                                   label.c_str());
        control->Release();
        if (client != nullptr) {
            client->Release();
        }
        if (SUCCEEDED(co_hr)) {
            CoUninitialize();
        }
    }).detach();
}

void fire_exit_interrupt_async(PDEBUG_CLIENT client, PDEBUG_CONTROL control,
                               const char* label)
{
    fire_interrupt_async(client, control, DEBUG_INTERRUPT_EXIT, label);
}

// One-shot kernel transport resync (WinDbg's Ctrl+R) from a disposable
// detached thread. Fired when a break-in provably failed to reach the target
// as a best-effort nudge: if the transport recovers, the still-latched
// break-in is delivered through the pump and the next status reflects it.
void fire_kernel_resync_async(PDEBUG_CLIENT client, const char* label)
{
    if (client == nullptr) {
        return;
    }
    client->AddRef();
    std::thread([client, label = std::string(label)]() {
        const auto    co_hr = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
        PDEBUG_CLIENT thread_client = nullptr;
        auto*         target        = client;
        if (SUCCEEDED(client->CreateClient(&thread_client)) &&
            thread_client != nullptr) {
            target = thread_client;
        }
        const auto hr = target->SetKernelConnectionOptions("resync");
        {
            std::ostringstream out;
            out << label << " SetKernelConnectionOptions(resync) hr=0x"
                << std::hex << std::uppercase << static_cast<std::uint32_t>(hr);
            debug_log(out.str());
        }
        if (thread_client != nullptr) {
            thread_client->Release();
        }
        client->Release();
        if (SUCCEEDED(co_hr)) {
            CoUninitialize();
        }
    }).detach();
}

class DbgEngEngine final : public DebugEngine
{
  public:
    DbgEngEngine()
    {
        worker_ = std::thread(&DbgEngEngine::worker_main, this);
        {
            std::unique_lock<std::mutex> lock(mutex_);
            cv_.wait(lock, [this] { return worker_ready_; });
        }
        reacquire_thread_ = std::thread(&DbgEngEngine::reacquire_main, this);
    }

    ~DbgEngEngine() override { shutdown(); }

    EngineResult<Status> attach_kernel(const EngineSessionOptions& options,
                                       DebugEventSink& sink) override
    {
        return invoke<EngineResult<Status>>(
            attach_invoke_bound(options), [this, options, &sink] {
                return attach_kernel_worker(options, sink);
            });
    }

    EngineResult<Status> detach(DebugEventSink&) override
    {
        if (control_ != nullptr && waiting_for_event()) {
            fire_exit_interrupt_async(client_, control_, "detach");
        }
        return invoke<EngineResult<Status>>(std::chrono::seconds(60), [this] {
            close_runtime();
            return current_status_cached();
        });
    }

    EngineResult<Status> interrupt(std::chrono::milliseconds timeout,
                                   DebugEventSink&           sink) override
    {
        // Signal the break-in from the caller thread so the engine worker's
        // in-flight WaitForEvent returns and can service the posted task. Only
        // flag it as a user break-in when the target is actually running, so an
        // interrupt issued at an existing stop (e.g. a bugcheck) is not
        // relabelled.
        if (control_ != nullptr &&
            map_execution_status(execution_status()) != TargetState::Stopped) {
            interrupt_break_pending_.store(true);
            const auto timeout_seconds = interrupt_timeout_seconds(timeout);
            const auto hr              = set_interrupt_cross_thread(
                client_, control_, DEBUG_INTERRUPT_ACTIVE, "interrupt caller",
                timeout_seconds);
            if (FAILED(hr)) {
                interrupt_break_pending_.store(false);
                return make_error(EngineErrorKind::Generic,
                                  hr_string(hr, "SetInterrupt(ACTIVE)"));
            }
            if (waiting_for_event()) {
                return finish_interrupt(
                    wait_for_pumped_interrupt(timeout, sink));
            }
        }
        return finish_interrupt(invoke_with_exit_guard<EngineResult<Status>>(
            timeout, [this, timeout, &sink] {
                return interrupt_worker(timeout, sink);
            }));
    }

    // On an unresponsive verdict, nudge the transport with a resync
    // (WinDbg's Ctrl+R) on the way out. If the target answers, the pump
    // delivers the still-latched break-in and the next status is truthful.
    EngineResult<Status> finish_interrupt(EngineResult<Status> result)
    {
        if (std::holds_alternative<EngineError>(result) &&
            std::get<EngineError>(result).kind ==
                EngineErrorKind::TargetUnresponsive) {
            fire_kernel_resync_async(client_, "interrupt unresponsive");
        }
        return result;
    }

    EngineResult<Status> resume(std::chrono::milliseconds timeout,
                                DebugEventSink&           sink) override
    {
        // Already running: answer from cache on this thread. The worker may be
        // blocked in WaitForEvent(INFINITE); queueing would stall the caller.
        if (waiting_for_event() &&
            map_execution_status(execution_status()) == TargetState::Running) {
            return current_status_cached();
        }
        return invoke_with_exit_guard<EngineResult<Status>>(
            timeout,
            [this, timeout, &sink] { return resume_worker(timeout, sink); });
    }

    EngineResult<ExecutionStatus> query_execution_status() override
    {
        if (waiting_for_event()) {
            return execution_status();
        }
        return invoke<EngineResult<ExecutionStatus>>(
            std::chrono::seconds(30),
            [this] { return query_execution_status_worker(); });
    }

    EngineResult<ExecuteResponse> execute(const std::string&        command,
                                          std::chrono::milliseconds timeout,
                                          DebugEventSink& sink) override
    {
        // Reject on this thread while the target runs; the worker may be
        // blocked in WaitForEvent(INFINITE) and cannot serve the task.
        if (waiting_for_event() &&
            map_execution_status(execution_status()) == TargetState::Running) {
            return make_error(EngineErrorKind::TargetNotStopped,
                              "target not stopped");
        }
        return invoke_with_exit_guard<EngineResult<ExecuteResponse>>(
            timeout, [this, command, timeout, &sink] {
                return execute_worker(command, timeout, sink);
            });
    }

    EngineResult<ExecuteResponse> step(const std::string&        command,
                                       std::chrono::milliseconds timeout,
                                       DebugEventSink&           sink) override
    {
        if (waiting_for_event() &&
            map_execution_status(execution_status()) == TargetState::Running) {
            return make_error(EngineErrorKind::TargetNotStopped,
                              "target not stopped");
        }
        return invoke_with_exit_guard<EngineResult<ExecuteResponse>>(
            timeout, [this, command, timeout, &sink] {
                return step_worker(command, timeout, sink);
            });
    }

    void record_session_state(SessionState state)
    {
        session_state_ = state;
        if (state == SessionState::Detached) {
            set_waiting_for_event(false);
            set_execution_status(ExecutionStatus::NoDebuggee);
            last_stop_event_ = {};
        }
        if (state == SessionState::Disconnected && attached_ &&
            control_ != nullptr) {
            // Bounce any in-flight WaitForEvent immediately: it predates the
            // transport drop and cannot observe the reconnect; a fresh wait
            // can (and mid-boot it still catches module-load events).
            fire_exit_interrupt_async(client_, control_, "reconnect wake");
        }
    }

    // Promotes an acquiring/reconnecting session to Ready and pushes the
    // transition to the REST state cache. Without the sink notification a
    // mid-session reacquisition (e.g. reboot after a bugcheck) leaves the
    // cached session_state stuck at disconnected even though the engine is
    // usable again, and resume preflights fail with SESSION_NOT_READY.
    void promote_session_ready()
    {
        // Stopped sessions are ready only once an event has actually been
        // delivered by WaitForEvent (session accessibility). A running
        // non-breaking attach is promoted separately immediately after
        // AttachKernel returns.
        // This protects reacquisition after a transport drop: a bookkeeping
        // BREAK/GO can arrive while the rebooted target is still frozen at its
        // early-boot break, and promoting on it reports ready/running for a
        // target that is stuck until the pump delivers the boot-break event
        // and a resume commits.
        const bool promotable =
            (session_state_ == SessionState::Starting ||
             session_state_ == SessionState::Disconnected) &&
            session_accessible();
        if (attached_ && promotable) {
            session_state_ = SessionState::Attached;
            debug_log("session promoted to ready");
            if (sink_ != nullptr) {
                sink_->on_session_state(SessionState::Attached,
                                        "kernel session reacquired");
            }
        }
    }

    void record_execution_status(ExecutionStatus status)
    {
        const auto prior = execution_status();
        set_execution_status(status);
        // Stamp when the current continuous stop began (0 while not stopped);
        // the stopped-target liveness probe only pokes stops old enough that
        // no interactive caller is working them.
        if (map_execution_status(status) == TargetState::Stopped) {
            if (map_execution_status(prior) != TargetState::Stopped ||
                stopped_since_.load(std::memory_order_acquire) == 0) {
                stopped_since_.store(
                    std::chrono::steady_clock::now().time_since_epoch().count(),
                    std::memory_order_release);
            }
        } else {
            stopped_since_.store(0, std::memory_order_release);
        }
        switch (status) {
            case ExecutionStatus::Break:
                // Only stop pumping once the break event has actually been
                // delivered by WaitForEvent. A BREAK read from
                // GetExecutionStatus alone means the event is still pending;
                // the pump must keep running or it never gets delivered and
                // the session never becomes accessible.
                if (session_accessible()) {
                    set_waiting_for_event(false);
                } else {
                    set_waiting_for_event(true);
                }
                promote_session_ready();
                break;
            case ExecutionStatus::Go:
                // SetExecutionStatus(GO) only *requests* execution: "Actual
                // execution will not occur until the next time WaitForEvent is
                // called" (IDebugControl::SetExecutionStatus). The pump must
                // re-enter WaitForEvent to commit the GO and to receive the
                // next event; without it the target stays frozen while the
                // engine reports DEBUG_STATUS_GO.
                set_waiting_for_event(true);
                set_session_accessible(false);
                promote_session_ready();
                break;
            case ExecutionStatus::StepBranch:
            case ExecutionStatus::StepInto:
            case ExecutionStatus::StepOver:
                set_waiting_for_event(true);
                set_session_accessible(false);
                promote_session_ready();
                break;
            case ExecutionStatus::NoDebuggee:
                if (attached_) {
                    set_waiting_for_event(true);
                    if (session_state_ != SessionState::Failed &&
                        session_state_.exchange(SessionState::Disconnected) !=
                            SessionState::Disconnected) {
                        // Keep the REST cache in step with this bookkeeping
                        // disconnect. Without the sink notification the cache
                        // keeps reading attached/running after a mid-boot KD
                        // re-init (engine reports NO_DEBUGGEE), windbgremote's
                        // session watcher never re-attaches, and the engine's
                        // reacquire thread would request break-ins forever on a
                        // transport that has no debuggee.
                        debug_log("execution status reports no debuggee; "
                                  "session disconnected pending reattach");
                        if (sink_ != nullptr) {
                            sink_->on_session_state(
                                SessionState::Disconnected,
                                "kernel transport lost the debuggee");
                        }
                    }
                }
                break;
            case ExecutionStatus::Unknown:
                break;
        }
    }

    bool acquiring_initial_event() const
    {
        return attached_ && waiting_for_event() &&
               (session_state_ == SessionState::Starting ||
                session_state_ == SessionState::Disconnected);
    }

    void record_stop_event(const DebugEvent& event)
    {
        last_stop_event_ = event;
    }

    bool interrupt_break_pending() const
    {
        return interrupt_break_pending_.load(std::memory_order_acquire);
    }

    // Reflects the engine's initial-breakpoint specific event filter (sx
    // alias ibp), which client init defaults to ignore. Queried live so
    // 'sxe ibp' / 'sxi ibp' issued through the command endpoint take effect
    // on the next boot-phase breakpoint.
    bool initial_breakpoint_ignored() const
    {
        if (control_ == nullptr) {
            return true;
        }
        DEBUG_SPECIFIC_FILTER_PARAMETERS params{};
        if (FAILED(control_->GetSpecificFilterParameters(
                DEBUG_FILTER_INITIAL_BREAKPOINT, 1, &params))) {
            return true; // unqueryable: keep the no-wedge default
        }
        return params.ExecutionOption == DEBUG_FILTER_IGNORE;
    }

    void note_pending_exception_detail(std::string detail)
    {
        std::lock_guard<std::mutex> lock(pending_exception_mutex_);
        pending_exception_detail_ = std::move(detail);
    }

    std::string take_pending_exception_detail()
    {
        std::lock_guard<std::mutex> lock(pending_exception_mutex_);
        return std::exchange(pending_exception_detail_, {});
    }

    void note_pending_bugcheck_class(BreakInClass klass)
    {
        std::lock_guard<std::mutex> lock(pending_exception_mutex_);
        pending_bugcheck_class_ = klass;
    }

    std::optional<BreakInClass> take_pending_bugcheck_class()
    {
        std::lock_guard<std::mutex> lock(pending_exception_mutex_);
        return std::exchange(pending_bugcheck_class_, std::nullopt);
    }

    // Builds and delivers the stop event for a stop the engine's own filters
    // decided, from whatever EventCallbacks::Exception stashed for it. Returns
    // the delivered summary, or an empty string when nothing was pending.
    std::string deliver_pending_stop_event(DebugEventSink* sink)
    {
        const auto detail = take_pending_exception_detail();
        const auto klass  = take_pending_bugcheck_class();
        if (detail.empty() && !klass.has_value()) {
            return {};
        }
        auto event = fetch_last_event(control_, klass);
        if (!detail.empty()) {
            event.summary =
                event.summary.empty() ? detail : event.summary + " — " + detail;
        }
        record_stop_event(event);
        if (sink != nullptr) {
            sink->on_stop_event(event);
        }
        return event.summary;
    }

    // Authoritative execution-status tracking driven by the engine's
    // ChangeEngineState(DEBUG_CES_EXECUTION_STATUS) notification (see
    // "Monitoring Events"). This covers transitions the explicit call sites
    // cannot see, e.g. the engine auto-continuing after a filtered event
    // (status carries DEBUG_STATUS_INSIDE_WAIT while WaitForEvent is pending).
    void record_engine_execution_status(ULONG64 argument)
    {
        const auto raw = static_cast<ULONG>(argument & DEBUG_STATUS_MASK);
        const bool inside_wait = (argument & DEBUG_STATUS_INSIDE_WAIT) != 0;
        const auto mapped      = from_dbg_status(raw);
        {
            std::ostringstream out;
            out << "engine state change: execution status raw=0x" << std::hex
                << std::uppercase << static_cast<std::uint32_t>(raw)
                << (inside_wait ? " (inside wait)" : "");
            debug_log(out.str());
        }
        if (mapped == ExecutionStatus::Unknown) {
            return;
        }
        last_dbg_status_ = raw;
        const auto prior = execution_status();
        record_execution_status(mapped);
        std::string reason = "engine execution-status change";
        if (mapped == ExecutionStatus::Break) {
            // A stop decided inside the engine (its exception filters, after
            // EventCallbacks::Exception returned NO_CHANGE) has no explicit
            // call site to record it; promote what the Exception callback
            // stashed (the detail and, for a bugcheck break, its phase)
            // into the stop event.
            if (auto summary = deliver_pending_stop_event(sink_);
                !summary.empty()) {
                reason = std::move(summary);
            }
        } else {
            // The engine continued past the event (filter said go); the
            // stashed evidence no longer describes a stop.
            (void)take_pending_exception_detail();
            (void)take_pending_bugcheck_class();
        }
        if (mapped != prior && sink_ != nullptr) {
            sink_->on_execution_status(mapped, reason);
        }
    }

  private:
    // invoke() with an EXIT-interrupt guard: if the worker is blocked in an
    // unbounded WaitForEvent when the task is queued (e.g. a break event is
    // still pending delivery), the guard pulls it out shortly after the
    // caller's deadline so the request fails bounded instead of hanging.
    template <typename Result, typename Fn>
    Result invoke_with_exit_guard(std::chrono::milliseconds timeout, Fn&& fn)
    {
        const auto guard_timeout = timeout == std::chrono::milliseconds::max()
                                       ? timeout
                                       : timeout + std::chrono::seconds(2);
        // The EXIT guard cannot preempt a KDNET transport wait; if it fails
        // to free the worker, give up shortly after the guard deadline
        // instead of blocking the caller forever.
        const auto bound = guard_timeout == std::chrono::milliseconds::max()
                               ? guard_timeout
                               : guard_timeout + std::chrono::seconds(5);
        InterruptWatchdog exit_guard(client_, control_, guard_timeout,
                                     DEBUG_INTERRUPT_EXIT);
        auto              result = invoke<Result>(bound, std::forward<Fn>(fn));
        exit_guard.finish();
        return result;
    }

    // Queues fn onto the engine worker and waits up to `bound` for the
    // result. On expiry the task is marked abandoned and an error returns to
    // the caller: a task that has not started yet is skipped when the worker
    // eventually drains the queue, so a stale control operation (resume,
    // step) cannot fire at a surprising time after a wedged worker recovers.
    // A task that already started keeps running; only the wait is bounded.
    template <typename Result, typename Fn>
    Result invoke(std::chrono::milliseconds bound, Fn&& fn)
    {
        auto promise   = std::make_shared<std::promise<Result>>();
        auto abandoned = std::make_shared<std::atomic<bool>>(false);
        auto future    = promise->get_future();
        {
            std::lock_guard<std::mutex> lock(mutex_);
            tasks_.emplace_back(
                [promise, abandoned, fn = std::forward<Fn>(fn)]() mutable {
                    if (abandoned->load(std::memory_order_acquire)) {
                        return;
                    }
                    try {
                        promise->set_value(fn());
                    } catch (...) {
                        promise->set_exception(std::current_exception());
                    }
                });
        }
        cv_.notify_one();
        if (control_ != nullptr && waiting_for_event()) {
            fire_exit_interrupt_async(client_, control_, "queued task wake");
        }
        if (bound == std::chrono::milliseconds::max() ||
            future.wait_for(bound) == std::future_status::ready) {
            return future.get();
        }
        abandoned->store(true, std::memory_order_release);
        std::ostringstream out;
        out << "engine worker did not respond within " << bound.count()
            << "ms; it is likely blocked in an un-preemptable transport wait "
               "(EXIT interrupt ignored)";
        debug_log(out.str());
        return Result{
            make_error(EngineErrorKind::WorkerUnresponsive, out.str())};
    }

    bool waiting_for_event() const
    {
        return waiting_for_event_.load(std::memory_order_acquire);
    }

    void set_waiting_for_event(bool waiting)
    {
        waiting_for_event_.store(waiting, std::memory_order_release);
    }

    // DbgEng session accessibility (see "Debugging Session and Execution
    // Model"): the engine can only examine/manipulate the target after
    // WaitForEvent has delivered an event and returned. GetExecutionStatus
    // reporting BREAK is not sufficient: the session stays inaccessible (and
    // Execute fails with 0x80040205) until the pending event is pumped.
    bool session_accessible() const
    {
        return session_accessible_.load(std::memory_order_acquire);
    }

    void set_session_accessible(bool accessible)
    {
        if (session_accessible_.exchange(
                accessible, std::memory_order_acq_rel) != accessible) {
            debug_log(accessible
                          ? "session accessible (event delivered)"
                          : "session inaccessible (execution initiated)");
        }
    }

    ExecutionStatus execution_status() const
    {
        return execution_status_.load(std::memory_order_acquire);
    }

    void set_execution_status(ExecutionStatus status)
    {
        execution_status_.store(status, std::memory_order_release);
    }

    void worker_main()
    {
        {
            std::lock_guard<std::mutex> lock(mutex_);
            worker_ready_ = true;
        }
        cv_.notify_all();

        for (;;) {
            std::function<void()> task;
            bool                  idle = false;
            {
                std::unique_lock<std::mutex> lock(mutex_);
                if (stop_requested_ && tasks_.empty()) {
                    break;
                }
                if (!tasks_.empty()) {
                    task = std::move(tasks_.front());
                    tasks_.pop_front();
                } else if (!waiting_for_event()) {
                    cv_.wait_for(lock, std::chrono::milliseconds(100), [this] {
                        return stop_requested_ || !tasks_.empty() ||
                               waiting_for_event();
                    });
                    idle = tasks_.empty() && !stop_requested_ &&
                           !waiting_for_event();
                }
            }

            if (task) {
                task();
                continue;
            }
            if (idle) {
                probe_stopped_target_liveness();
                continue;
            }

            if (waiting_for_event()) {
                // Unbounded background pump: blocks in WaitForEvent(INFINITE)
                // until a target event, a break-in, or an exit interrupt
                // (deadline guards, shutdown, detach) arrives. Operations that
                // need the worker while the target is running are rejected or
                // served from cache on the caller thread instead of queueing
                // behind this wait.
                const auto err =
                    pump_wait_for_event_once(std::chrono::milliseconds::max());
                if (err.has_value()) {
                    session_state_ = SessionState::Failed;
                    set_waiting_for_event(false);
                    last_error_ = err->message;
                    debug_log(err->message);
                }
            }
        }

        close_runtime();
    }

    // A target power-cycled while the engine holds a delivered stop never
    // announces the transport drop on its own: the pump is off at a stop and
    // nothing else touches the wire, so the session would keep reporting the
    // stale stop forever. While the worker idles at a stop that is at least
    // 30s old, probe
    // liveness with an uncached one-byte read at the program counter,
    // bypassing dbgeng's break-state memory cache so the read must answer on
    // the wire. Against a dead or rebooting target the read fails within
    // seconds (verified live), and two consecutive failures flip the session
    // to Disconnected so the normal reacquisition machinery (reacquire thread
    // + windbgremote's session watcher) takes over.
    //
    // The read runs single-flight on a detached thread and the worker only
    // collects its outcome: ReadVirtualUncached was observed to block
    // *indefinitely* at some perfectly healthy stops (a plain break-in stop;
    // parked bugcheck stops answer fine), and an in-worker read wedged the
    // whole helper. A probe that never returns is treated as inconclusive,
    // never as a dead target, since real drops fail fast; further
    // probing backs off so at most one read is ever outstanding.
    enum class ProbeOutcome : int { Idle = 0, Pending, Succeeded, Failed };

    // Shared with the detached probe thread; keeps the outcome slot alive
    // even if the engine is destroyed while a read is still parked inside
    // dbgeng (mirrors InterruptWatchdog's shared-state pattern).
    struct StoppedProbeShared {
        std::atomic<int> outcome{static_cast<int>(ProbeOutcome::Idle)};
        std::atomic<std::uint32_t> failed_hr{0};
    };

    void probe_stopped_target_liveness()
    {
        if (probe_shared_ == nullptr) {
            probe_shared_ = std::make_shared<StoppedProbeShared>();
        }
        const auto outcome = static_cast<ProbeOutcome>(
            probe_shared_->outcome.load(std::memory_order_acquire));
        if (!attached_ || data_spaces_ == nullptr || registers_ == nullptr ||
            session_state_.load() != SessionState::Attached ||
            !session_accessible() ||
            map_execution_status(execution_status()) != TargetState::Stopped) {
            return;
        }
        const auto now = std::chrono::steady_clock::now();
        // Failure strikes belong to one continuous stop; a fresh stop starts
        // clean. All probe bookkeeping is worker-thread confined.
        const auto epoch = stopped_since_.load(std::memory_order_acquire);
        if (epoch != probe_epoch_) {
            probe_epoch_            = epoch;
            stopped_probe_failures_ = 0;
            probe_overdue_logged_   = false;
        }
        switch (outcome) {
            case ProbeOutcome::Pending:
                if (now - probe_started_at_ >= std::chrono::seconds(6) &&
                    !probe_overdue_logged_) {
                    probe_overdue_logged_ = true;
                    debug_log("stopped-target liveness probe has not returned "
                              "in 6s; treating as inconclusive "
                              "(blocked reads at healthy stops are known); "
                              "probing stays single-flight");
                }
                return;
            case ProbeOutcome::Succeeded:
                stopped_probe_failures_ = 0;
                probe_shared_->outcome.store(
                    static_cast<int>(ProbeOutcome::Idle),
                    std::memory_order_release);
                break;
            case ProbeOutcome::Failed: {
                ++stopped_probe_failures_;
                probe_shared_->outcome.store(
                    static_cast<int>(ProbeOutcome::Idle),
                    std::memory_order_release);
                std::ostringstream out;
                out << "stopped-target liveness probe: ReadVirtualUncached "
                       "hr=0x"
                    << std::hex << std::uppercase
                    << probe_shared_->failed_hr.load(std::memory_order_acquire)
                    << std::dec
                    << " consecutive_failures=" << stopped_probe_failures_;
                debug_log(out.str());
                if (stopped_probe_failures_ >= 2) {
                    stopped_probe_failures_ = 0;
                    debug_log("stopped target no longer answers on the kernel "
                              "transport; treating session as "
                              "disconnected");
                    // Mirror a pump-detected drop (record_execution_status's
                    // NoDebuggee handling): the stale stop is gone, so re-arm
                    // the pump for the reconnected target's events while the
                    // reacquire thread requests break-ins and windbgremote's
                    // session watcher restarts the helper.
                    set_session_accessible(false);
                    set_waiting_for_event(true);
                    record_session_state(SessionState::Disconnected);
                    if (sink_ != nullptr) {
                        sink_->on_session_state(
                            SessionState::Disconnected,
                            "stopped target no longer answers; transport "
                            "presumed dropped");
                    }
                    return;
                }
                break;
            }
            case ProbeOutcome::Idle:
                break;
        }

        // Leave fresh stops alone: interactive callers hit a new stop with
        // commands right away, and staleness detection tolerates the delay.
        if (epoch == 0 ||
            now - SteadyTimePoint(SteadyTimePoint::duration(epoch)) <
                std::chrono::seconds(30)) {
            return;
        }
        // Once a probe went overdue at this stop the engine is known to park
        // reads here; retry rarely rather than stacking threads.
        const auto interval = probe_overdue_logged_ ? std::chrono::seconds(120)
                                                    : std::chrono::seconds(15);
        if (last_stopped_probe_ != SteadyTimePoint{} &&
            now - last_stopped_probe_ < interval) {
            return;
        }
        ULONG64 pc = 0;
        if (FAILED(registers_->GetInstructionOffset(&pc)) || pc == 0) {
            return;
        }
        last_stopped_probe_ = now;
        probe_started_at_   = now;
        probe_shared_->outcome.store(static_cast<int>(ProbeOutcome::Pending),
                                     std::memory_order_release);
        auto* data_spaces = data_spaces_;
        data_spaces->AddRef();
        std::thread([shared = probe_shared_, data_spaces, pc]() {
            const auto    co_hr = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
            unsigned char probe_byte = 0;
            ULONG         bytes_read = 0;
            const auto hr = data_spaces->ReadVirtualUncached(pc, &probe_byte, 1,
                                                             &bytes_read);
            if (SUCCEEDED(hr) && bytes_read == 1) {
                shared->outcome.store(static_cast<int>(ProbeOutcome::Succeeded),
                                      std::memory_order_release);
            } else {
                shared->failed_hr.store(static_cast<std::uint32_t>(hr),
                                        std::memory_order_release);
                shared->outcome.store(static_cast<int>(ProbeOutcome::Failed),
                                      std::memory_order_release);
            }
            data_spaces->Release();
            if (SUCCEEDED(co_hr)) {
                CoUninitialize();
            }
        }).detach();
    }

    void shutdown()
    {
        reacquire_stop_.store(true, std::memory_order_release);
        if (reacquire_thread_.joinable()) {
            reacquire_thread_.join();
        }
        if (control_ != nullptr && waiting_for_event()) {
            fire_exit_interrupt_async(client_, control_, "shutdown");
        }
        {
            std::lock_guard<std::mutex> lock(mutex_);
            stop_requested_ = true;
        }
        cv_.notify_all();
        if (worker_.joinable()) {
            worker_.join();
        }
    }

    // Watches for a mid-session transport drop and drives reacquisition.
    // Windows re-initializes KD as boot completes (and after real reboots):
    // the engine reports REBOOT/NO_DEBUGGEE, the target keeps running, and no
    // event ever arrives on its own, so the session would stay disconnected
    // forever. While disconnected, periodically request a break-in so the
    // reconnected target produces a deliverable event (promotion then happens
    // truthfully on delivery), and bounce any stale pre-drop WaitForEvent so
    // the pump re-enters on the fresh transport. Runs on its own thread and
    // only ever fires asynchronous interrupts, so it cannot get stuck on the
    // engine lock.
    void reacquire_main()
    {
        auto last_request = std::chrono::steady_clock::time_point{};
        while (!reacquire_stop_.load(std::memory_order_acquire)) {
            std::this_thread::sleep_for(std::chrono::seconds(1));
            if (session_state_.load() != SessionState::Disconnected ||
                session_accessible()) {
                continue;
            }
            const auto now = std::chrono::steady_clock::now();
            if (now - last_request < std::chrono::seconds(5)) {
                continue;
            }
            std::lock_guard<std::mutex> lock(client_lifetime_mutex_);
            if (!attached_.load(std::memory_order_acquire) ||
                client_ == nullptr || control_ == nullptr) {
                continue;
            }
            last_request = now;
            debug_log(
                "reconnect: requesting break-in to reacquire dropped session");
            fire_interrupt_async(client_, control_, DEBUG_INTERRUPT_ACTIVE,
                                 "reacquire");
            fire_exit_interrupt_async(client_, control_, "reconnect wake");
        }
    }

    std::optional<EngineError>
    configure_debugger_paths(const EngineSessionOptions& options)
    {
        if (control_ == nullptr || symbols_ == nullptr) {
            return make_error(EngineErrorKind::Generic,
                              "debugger interfaces are not initialized");
        }

        const auto engine_options_hr =
            control_->AddEngineOptions(DEBUG_ENGOPT_IGNORE_DBGHELP_VERSION |
                                       DEBUG_ENGOPT_IGNORE_EXTENSION_VERSIONS |
                                       DEBUG_ENGOPT_ALLOW_NETWORK_PATHS);
        if (FAILED(engine_options_hr)) {
            debug_log(hr_string(engine_options_hr,
                                "AddEngineOptions(extension compatibility)"));
        }

        // Exception events defer to the engine's per-code filters (kd parity;
        // see EventCallbacks::Exception). The one deliberate divergence from
        // kd's defaults is the boot-phase breakpoint of an unattended target:
        // it must not stop a session nobody is driving, and that policy is
        // expressed in the initial-breakpoint filter (sx alias ibp) so it
        // stays inspectable and reversible at runtime via sx/sxe/sxi through
        // the command endpoint.
        DEBUG_SPECIFIC_FILTER_PARAMETERS initial_bp{};
        initial_bp.ExecutionOption = DEBUG_FILTER_IGNORE;
        initial_bp.ContinueOption  = DEBUG_FILTER_GO_NOT_HANDLED;
        const auto ibp_hr          = control_->SetSpecificFilterParameters(
            DEBUG_FILTER_INITIAL_BREAKPOINT, 1, &initial_bp);
        if (FAILED(ibp_hr)) {
            debug_log(
                hr_string(ibp_hr, "SetSpecificFilterParameters(ibp=ignore)"));
        } else {
            debug_log("initial-breakpoint filter (ibp) defaulted to ignore; "
                      "'sxe ibp' re-enables the boot break");
        }

        const auto symbol_path = !options.symbol_path.empty()
                                     ? options.symbol_path
                                     : default_symbol_path();
        if (!symbol_path.empty()) {
            const auto sym_hr = symbols_->SetSymbolPath(symbol_path.c_str());
            if (FAILED(sym_hr)) {
                return make_error(EngineErrorKind::Generic,
                                  hr_string(sym_hr, "SetSymbolPath"));
            }
            debug_log("symbol path set to " + symbol_path);
        }

        const auto extension_path =
            !options.extension_path.empty()
                ? options.extension_path
                : default_extension_path(debugger_root_);
        if (!extension_path.empty()) {
            const auto command = ".extpath " + extension_path;
            const auto ext_hr  = control_->Execute(
                DEBUG_OUTCTL_IGNORE, command.c_str(), DEBUG_EXECUTE_NOT_LOGGED);
            if (FAILED(ext_hr)) {
                return make_error(EngineErrorKind::Generic,
                                  hr_string(ext_hr, "Execute(.extpath)"));
            }
            debug_log("extension path set to " + extension_path);
        }

        return std::nullopt;
    }

    EngineResult<Status>
    attach_kernel_worker(const EngineSessionOptions& options,
                         DebugEventSink&             sink)
    {
        if (options.kernel_connection.empty()) {
            return make_error(
                EngineErrorKind::Generic,
                "kernel connection string is required for dbgeng attach");
        }
        sink_ = &sink;
        if (FAILED(initialize_runtime())) {
            return make_error(EngineErrorKind::Generic, last_error_);
        }
        if (attached_) {
            return current_status_cached();
        }
        if (client_ == nullptr) {
            HRESULT hr = debug_create_(IID_IDebugClient,
                                       reinterpret_cast<void**>(&client_));
            if (FAILED(hr)) {
                return make_error(EngineErrorKind::Generic,
                                  hr_string(hr, "DebugCreate(IDebugClient)"));
            }
            hr = client_->QueryInterface(IID_IDebugControl,
                                         reinterpret_cast<void**>(&control_));
            if (FAILED(hr)) {
                return make_error(
                    EngineErrorKind::Generic,
                    hr_string(hr, "QueryInterface(IDebugControl)"));
            }
            hr = client_->QueryInterface(IID_IDebugSymbols,
                                         reinterpret_cast<void**>(&symbols_));
            if (FAILED(hr)) {
                return make_error(
                    EngineErrorKind::Generic,
                    hr_string(hr, "QueryInterface(IDebugSymbols)"));
            }
            // Registers are optional; used to disassemble the current
            // instruction for /step landing output.
            client_->QueryInterface(IID_IDebugRegisters,
                                    reinterpret_cast<void**>(&registers_));
            // Data spaces are optional; used by the stopped-target liveness
            // probe (uncached reads bypass dbgeng's break-state memory cache
            // and must answer on the wire).
            client_->QueryInterface(IID_IDebugDataSpaces,
                                    reinterpret_cast<void**>(&data_spaces_));
            output_callbacks_ = new OutputCallbacks(sink);
            event_callbacks_  = new EventCallbacks(sink, *this, control_);
            client_->SetOutputCallbacks(output_callbacks_);
            client_->SetEventCallbacks(event_callbacks_);
            client_->SetOutputMask(DEBUG_OUTPUT_NORMAL | DEBUG_OUTPUT_ERROR |
                                   DEBUG_OUTPUT_WARNING | DEBUG_OUTPUT_VERBOSE |
                                   DEBUG_OUTPUT_DEBUGGEE | DEBUG_OUTPUT_PROMPT |
                                   DEBUG_OUTPUT_PROMPT_REGISTERS |
                                   DEBUG_OUTPUT_EXTENSION_WARNING |
                                   DEBUG_OUTPUT_SYMBOLS);
        }
        if (const auto err = configure_debugger_paths(options);
            err.has_value()) {
            return *err;
        }

        const auto hr = client_->AttachKernel(
            DEBUG_ATTACH_KERNEL_CONNECTION, options.kernel_connection.c_str());
        if (FAILED(hr)) {
            return make_error(EngineErrorKind::Generic,
                              hr_string(hr, "AttachKernel"));
        }

        attached_      = true;
        session_state_ = SessionState::Starting;
        set_execution_status(ExecutionStatus::NoDebuggee);
        last_dbg_status_ = DEBUG_STATUS_NO_DEBUGGEE;
        last_stop_event_ = {};
        (void)take_pending_exception_detail();
        (void)take_pending_bugcheck_class();
        set_waiting_for_event(true);
        set_session_accessible(false);
        sink.on_session_state(SessionState::Starting,
                              "kernel attach initiated");

        // Attach is always non-breaking (mirrors WinDbg's -k): once
        // AttachKernel returns the target is left running, and debugger
        // commands that need target access stay unavailable until an event is
        // delivered. A background WaitForEvent(INFINITE) stays outstanding so
        // an explicit /target/interrupt can break in via SetInterrupt(ACTIVE).
        // Skipping the kernel's own boot-time break-ins is the MCP's policy,
        // not the helper's.
        set_execution_status(ExecutionStatus::Go);
        last_dbg_status_ = DEBUG_STATUS_GO;
        session_state_   = SessionState::Attached;
        debug_log("attach: non-breaking session attached; waiting for explicit "
                  "break or target event");
        sink.on_execution_status(ExecutionStatus::Go,
                                 "kernel session attached");
        sink.on_session_state(SessionState::Attached,
                              "kernel session attached");
        return current_status_cached();
    }

    EngineResult<Status> interrupt_worker(std::chrono::milliseconds timeout,
                                          DebugEventSink&           sink)
    {
        if (!attached_ || control_ == nullptr) {
            return make_error(EngineErrorKind::SessionNotReady,
                              "session not ready");
        }
        if (map_execution_status(execution_status()) != TargetState::Stopped) {
            interrupt_break_pending_.store(true);
            debug_log("interrupt: SetInterrupt(ACTIVE)");
            const auto timeout_seconds = interrupt_timeout_seconds(timeout);
            if (timeout_seconds.has_value()) {
                control_->SetInterruptTimeout(*timeout_seconds);
            }
            const auto interrupt_hr =
                control_->SetInterrupt(DEBUG_INTERRUPT_ACTIVE);
            {
                std::ostringstream out;
                out << "interrupt worker: SetInterrupt(ACTIVE) hr=0x"
                    << std::hex << std::uppercase
                    << static_cast<std::uint32_t>(interrupt_hr);
                if (timeout_seconds.has_value()) {
                    out << " interrupt_timeout_s=" << std::dec
                        << *timeout_seconds;
                }
                debug_log(out.str());
            }
            if (FAILED(interrupt_hr)) {
                interrupt_break_pending_.store(false);
                return make_error(
                    EngineErrorKind::Generic,
                    hr_string(interrupt_hr, "SetInterrupt(ACTIVE)"));
            }
            set_waiting_for_event(true);
            set_session_accessible(false);
        }
        const auto stopped = wait_for_stop(timeout);
        if (std::holds_alternative<EngineError>(stopped)) {
            return std::get<EngineError>(stopped);
        }
        // A running target that we deliberately broke into stops via a
        // synthetic break exception. Report it as an interrupt so the REST
        // contract distinguishes user break-ins from real exceptions.
        if (interrupt_break_pending_.exchange(false) &&
            map_execution_status(execution_status()) == TargetState::Stopped) {
            const DebugEvent event{"interrupt", "user break-in"};
            record_stop_event(event);
            sink.on_stop_event(event);
        }
        return current_status_cached();
    }

    EngineResult<Status>
    wait_for_pumped_interrupt(std::chrono::milliseconds timeout,
                              DebugEventSink&           sink)
    {
        if (!attached_ || control_ == nullptr) {
            return make_error(EngineErrorKind::SessionNotReady,
                              "session not ready");
        }
        const auto wait_timeout = timeout == std::chrono::milliseconds::max()
                                      ? timeout
                                      : timeout + std::chrono::seconds(3);
        const auto deadline     = deadline_from_now(wait_timeout);
        while (map_execution_status(execution_status()) !=
                   TargetState::Stopped ||
               !session_accessible()) {
            if (deadline_expired(deadline)) {
                interrupt_break_pending_.store(false);
                const bool         accessible = session_accessible();
                std::ostringstream out;
                out << "timed out waiting for target to stop after break-in "
                       "(execution_status="
                    << execution_status_name(execution_status())
                    << " accessible=" << (accessible ? "yes" : "no") << ")";
                // No event was ever delivered: the break-in never reached the
                // target, so it is unresponsive on the transport, not running.
                return make_error(accessible
                                      ? EngineErrorKind::Generic
                                      : EngineErrorKind::TargetUnresponsive,
                                  out.str());
            }
            std::this_thread::sleep_for(std::chrono::milliseconds(25));
        }
        if (interrupt_break_pending_.exchange(false)) {
            const DebugEvent event{"interrupt", "user break-in"};
            record_stop_event(event);
            sink.on_stop_event(event);
        }
        return current_status_cached();
    }

    EngineResult<Status> resume_worker(std::chrono::milliseconds,
                                       DebugEventSink& sink)
    {
        if (!attached_ || control_ == nullptr) {
            return make_error(EngineErrorKind::SessionNotReady,
                              "session not ready: debugger is not attached");
        }
        auto refreshed = refresh_execution_status_from_control();
        if (std::holds_alternative<EngineError>(refreshed)) {
            return std::get<EngineError>(refreshed);
        }
        auto target_state =
            map_execution_status(std::get<ExecutionStatus>(refreshed));
        if (target_state == TargetState::Running) {
            return current_status_cached();
        }
        if (target_state != TargetState::Stopped) {
            std::ostringstream out;
            out << "session not ready: target_state=" << to_string(target_state)
                << " execution_status="
                << execution_status_name(execution_status()) << " raw=0x"
                << std::hex << std::uppercase
                << static_cast<std::uint32_t>(last_dbg_status_);
            return make_error(EngineErrorKind::SessionNotReady, out.str());
        }
        if (const auto err = ensure_stop_delivered(); err.has_value()) {
            return *err;
        }
        if (last_stop_event_.stop_reason == "bugcheck" &&
            last_stop_event_.bugcheck_parked) {
            // The kernel is spinning in KiBugCheckDebugBreak's post-dump
            // parking loop; every continue re-breaks instantly, so committing
            // a GO would only report a running target that cannot run.
            return make_error(EngineErrorKind::TargetUnresponsive,
                              "bugcheck dump complete; target is parked at the "
                              "post-bugcheck break and cannot "
                              "resume — power-cycle the debuggee to recover");
        }
        const bool resuming_user_interrupt =
            last_stop_event_.stop_reason == "interrupt";
        if (resuming_user_interrupt) {
            const auto go_hr =
                control_->Execute(DEBUG_OUTCTL_IGNORE, "r @rip=@rip+1; g",
                                  DEBUG_EXECUTE_NOT_LOGGED);
            {
                std::ostringstream out;
                out << "resume: Execute(\"r @rip=@rip+1; g\") hr=0x" << std::hex
                    << std::uppercase << static_cast<std::uint32_t>(go_hr);
                debug_log(out.str());
            }
            if (FAILED(go_hr)) {
                return make_error(
                    EngineErrorKind::Generic,
                    hr_string(go_hr, "Execute(r @rip=@rip+1; g)"));
            }
            last_stop_event_ = {};
            record_execution_status(ExecutionStatus::Go);
            sink.on_execution_status(ExecutionStatus::Go, "resume requested");
            return current_status_cached();
        }

        const auto resume_status = DEBUG_STATUS_GO;
        const auto hr            = control_->SetExecutionStatus(resume_status);
        {
            std::ostringstream out;
            out << "resume: SetExecutionStatus("
                << (resume_status == DEBUG_STATUS_GO_HANDLED ? "GO_HANDLED"
                                                             : "GO")
                << ") hr=0x" << std::hex << std::uppercase
                << static_cast<std::uint32_t>(hr);
            debug_log(out.str());
        }
        if (FAILED(hr)) {
            return make_error(EngineErrorKind::Generic,
                              hr_string(hr, "SetExecutionStatus(resume)"));
        }
        last_stop_event_ = {};
        record_execution_status(ExecutionStatus::Go);
        sink.on_execution_status(ExecutionStatus::Go, "resume requested");
        return current_status_cached();
    }

    // The target reads as stopped, but if the break event has not been
    // delivered through WaitForEvent yet the session is still inaccessible
    // and DbgEng rejects commands with 0x80040205. Pump until the event is
    // actually delivered.
    std::optional<EngineError> ensure_stop_delivered()
    {
        if (session_accessible()) {
            return std::nullopt;
        }
        debug_log("stop recorded but event undelivered; pumping WaitForEvent");
        set_waiting_for_event(true);
        const auto stopped = wait_for_stop(std::chrono::seconds(10));
        if (std::holds_alternative<EngineError>(stopped)) {
            return std::get<EngineError>(stopped);
        }
        return std::nullopt;
    }

    EngineResult<ExecutionStatus> query_execution_status_worker()
    {
        if (!attached_) {
            return ExecutionStatus::NoDebuggee;
        }
        if (!waiting_for_event()) {
            const auto refreshed = refresh_execution_status_from_control();
            if (std::holds_alternative<EngineError>(refreshed)) {
                return std::get<EngineError>(refreshed);
            }
        }
        return execution_status();
    }

    EngineResult<ExecuteResponse>
    execute_worker(const std::string&        command,
                   std::chrono::milliseconds timeout, DebugEventSink& sink)
    {
        if (!attached_ || control_ == nullptr) {
            return make_error(EngineErrorKind::SessionNotReady,
                              "session not ready");
        }
        auto target_state = map_execution_status(execution_status());
        if (target_state != TargetState::Stopped) {
            const auto refreshed = refresh_execution_status_from_control();
            if (std::holds_alternative<EngineError>(refreshed)) {
                return std::get<EngineError>(refreshed);
            }
            target_state =
                map_execution_status(std::get<ExecutionStatus>(refreshed));
        }
        if (target_state != TargetState::Stopped) {
            return make_error(EngineErrorKind::TargetNotStopped,
                              "target not stopped");
        }
        if (const auto err = ensure_stop_delivered(); err.has_value()) {
            return *err;
        }

        InterruptWatchdog watchdog(client_, control_, timeout);
        const auto        hr = control_->Execute(
            DEBUG_OUTCTL_THIS_CLIENT | DEBUG_OUTCTL_NOT_LOGGED, command.c_str(),
            DEBUG_EXECUTE_DEFAULT);
        watchdog.finish();
        if (FAILED(hr)) {
            debug_log(hr_string(hr, ("Execute('" + command + "')").c_str()));
            return make_error(EngineErrorKind::Generic,
                              hr_string(hr, "Execute"));
        }

        const auto refreshed = refresh_execution_status_from_control();
        if (std::holds_alternative<EngineError>(refreshed)) {
            return std::get<EngineError>(refreshed);
        }

        bool timed_out = watchdog.fired();
        if (timed_out) {
            const auto stopped = wait_for_stop(std::chrono::seconds(5));
            if (std::holds_alternative<EngineError>(stopped)) {
                return std::get<EngineError>(stopped);
            }
        }

        DebugEvent stop{};
        if (map_execution_status(execution_status()) == TargetState::Stopped) {
            stop = fetch_last_event(control_);
            record_stop_event(stop);
            sink.on_stop_event(stop);
        }
        return ExecuteResponse{"", execution_status(), timed_out, stop};
    }

    EngineResult<ExecuteResponse> step_worker(const std::string&        command,
                                              std::chrono::milliseconds timeout,
                                              DebugEventSink&           sink)
    {
        if (!attached_ || control_ == nullptr) {
            return make_error(EngineErrorKind::SessionNotReady,
                              "session not ready");
        }
        auto target_state = map_execution_status(execution_status());
        if (target_state != TargetState::Stopped) {
            const auto refreshed = refresh_execution_status_from_control();
            if (std::holds_alternative<EngineError>(refreshed)) {
                return std::get<EngineError>(refreshed);
            }
            target_state =
                map_execution_status(std::get<ExecutionStatus>(refreshed));
        }
        if (target_state != TargetState::Stopped) {
            return make_error(EngineErrorKind::TargetNotStopped,
                              "target not stopped");
        }
        if (const auto err = ensure_stop_delivered(); err.has_value()) {
            return *err;
        }

        if (const auto native_step = native_step_command(command);
            native_step.has_value()) {
            InterruptWatchdog watchdog(client_, control_, timeout);
            const auto        hr =
                control_->SetExecutionStatus(native_step->debug_status);
            {
                std::ostringstream out;
                out << "step: SetExecutionStatus(" << native_step->label
                    << ") hr=0x" << std::hex << std::uppercase
                    << static_cast<std::uint32_t>(hr);
                debug_log(out.str());
            }
            if (FAILED(hr)) {
                watchdog.finish();
                return make_error(EngineErrorKind::Generic,
                                  hr_string(hr, "SetExecutionStatus(step)"));
            }
            last_stop_event_ = {};
            record_execution_status(native_step->execution_status);
            sink.on_execution_status(native_step->execution_status,
                                     native_step->label);

            bool       timed_out = false;
            const auto stopped   = wait_for_stop(timeout);
            timed_out            = std::holds_alternative<EngineError>(stopped);
            if (timed_out) {
                control_->SetInterrupt(DEBUG_INTERRUPT_ACTIVE);
                const auto recovered = wait_for_stop(std::chrono::seconds(5));
                watchdog.finish();
                if (std::holds_alternative<EngineError>(recovered)) {
                    return std::get<EngineError>(recovered);
                }
            }
            watchdog.finish();

            DebugEvent  stop{};
            std::string landing;
            if (map_execution_status(execution_status()) ==
                TargetState::Stopped) {
                landing = disassemble_current();
                stop    = fetch_last_event(control_);
                record_stop_event(stop);
                sink.on_stop_event(stop);
            }
            return ExecuteResponse{landing, execution_status(),
                                   timed_out || watchdog.fired(), stop};
        }

        InterruptWatchdog watchdog(client_, control_, timeout);
        const auto        hr = control_->Execute(
            DEBUG_OUTCTL_THIS_CLIENT | DEBUG_OUTCTL_NOT_LOGGED, command.c_str(),
            DEBUG_EXECUTE_DEFAULT);
        if (FAILED(hr)) {
            watchdog.finish();
            return make_error(EngineErrorKind::Generic,
                              hr_string(hr, "Execute(step)"));
        }

        auto refreshed = refresh_execution_status_from_control();
        if (std::holds_alternative<EngineError>(refreshed)) {
            watchdog.finish();
            return std::get<EngineError>(refreshed);
        }

        bool timed_out = false;
        if (map_execution_status(std::get<ExecutionStatus>(refreshed)) !=
            TargetState::Stopped) {
            const auto stopped = wait_for_stop(timeout);
            timed_out          = std::holds_alternative<EngineError>(stopped);
            if (timed_out) {
                control_->SetInterrupt(DEBUG_INTERRUPT_ACTIVE);
                const auto recovered = wait_for_stop(std::chrono::seconds(5));
                watchdog.finish();
                if (std::holds_alternative<EngineError>(recovered)) {
                    return std::get<EngineError>(recovered);
                }
            }
        }
        watchdog.finish();

        DebugEvent  stop{};
        std::string landing;
        if (map_execution_status(execution_status()) == TargetState::Stopped) {
            // WinDbg prints the landing instruction after a step; DbgEng's
            // Execute does not, and OutputCurrentState only emits reliably on
            // the first step after a break, so disassemble the current
            // instruction directly for consistent /step output parity.
            landing = disassemble_current();
            stop    = fetch_last_event(control_);
            record_stop_event(stop);
            sink.on_stop_event(stop);
        }
        return ExecuteResponse{landing, execution_status(),
                               timed_out || watchdog.fired(), stop};
    }

    // Disassembles the current instruction (program counter) into a single
    // WinDbg-style text line, e.g. "fffff805`74a06f81 c3  ret". Returns empty
    // if registers/disassembly are unavailable.
    std::string disassemble_current()
    {
        if (control_ == nullptr || registers_ == nullptr) {
            return {};
        }
        ULONG64 pc = 0;
        if (FAILED(registers_->GetInstructionOffset(&pc))) {
            return {};
        }
        char    buffer[512] = {};
        ULONG   used        = 0;
        ULONG64 end_offset  = 0;
        if (FAILED(control_->Disassemble(pc, 0, buffer,
                                         static_cast<ULONG>(sizeof(buffer)),
                                         &used, &end_offset))) {
            return {};
        }
        return std::string(buffer);
    }

    // Waits until the target is stopped AND the break event has been
    // delivered through WaitForEvent (session accessible). A cached/refreshed
    // BREAK status without event delivery is not a usable stop: commands
    // would fail with 0x80040205 and a pending GO would never commit.
    EngineResult<Status> wait_for_stop(std::chrono::milliseconds timeout)
    {
        const auto deadline = deadline_from_now(timeout);
        while (map_execution_status(execution_status()) !=
                   TargetState::Stopped ||
               !session_accessible()) {
            if (deadline_expired(deadline)) {
                const bool         accessible = session_accessible();
                std::ostringstream out;
                out << "timed out waiting for target to stop (execution_status="
                    << execution_status_name(execution_status())
                    << " accessible=" << (accessible ? "yes" : "no") << ")";
                return make_error(accessible
                                      ? EngineErrorKind::Generic
                                      : EngineErrorKind::TargetUnresponsive,
                                  out.str());
            }
            if (!waiting_for_event()) {
                const auto refreshed = refresh_execution_status_from_control();
                if (std::holds_alternative<EngineError>(refreshed)) {
                    return std::get<EngineError>(refreshed);
                }
                if (map_execution_status(execution_status()) ==
                        TargetState::Stopped &&
                    session_accessible()) {
                    break;
                }
                if (!waiting_for_event()) {
                    return make_error(
                        EngineErrorKind::Generic,
                        "target stopped waiting before reaching break state");
                }
                continue;
            }
            if (const auto err =
                    pump_wait_for_event_once(next_wait_slice(deadline));
                err.has_value()) {
                return *err;
            }
        }
        return current_status_cached();
    }

    std::optional<EngineError>
    pump_wait_for_event_once(std::chrono::milliseconds timeout)
    {
        if (!attached_ || control_ == nullptr || !waiting_for_event()) {
            return std::nullopt;
        }
        // Live kernel targets require Timeout=INFINITE (finite values fail
        // with E_NOTIMPL and nothing (including a pending SetExecutionStatus)
        // is committed). Bound the wait with an EXIT-interrupt guard
        // instead, which forces E_PENDING at the deadline.
        std::optional<InterruptWatchdog> deadline_guard;
        if (timeout != std::chrono::milliseconds::max()) {
            deadline_guard.emplace(
                client_, control_,
                std::max(timeout, std::chrono::milliseconds(1)),
                DEBUG_INTERRUPT_EXIT);
        }
        const auto hr = control_->WaitForEvent(DEBUG_WAIT_DEFAULT, INFINITE);
        if (deadline_guard.has_value()) {
            deadline_guard->finish();
        }
        // Log pump activity without spamming: results that repeat at poll
        // frequency (S_FALSE timeouts, E_NOTIMPL back-off) log on first
        // occurrence and then a heartbeat every ~10s; anything else (event
        // delivery, errors) always logs.
        const bool rate_limited = (hr == S_FALSE || hr == E_NOTIMPL);
        if (rate_limited && hr == pump_last_hr_) {
            if (++pump_repeat_streak_ % 100 == 0) {
                std::ostringstream out;
                out << "WaitForEvent hr=0x" << std::hex << std::uppercase
                    << static_cast<std::uint32_t>(hr) << std::dec
                    << " repeated x" << pump_repeat_streak_;
                debug_log(out.str());
            }
        } else {
            std::ostringstream out;
            out << "WaitForEvent hr=0x" << std::hex << std::uppercase
                << static_cast<std::uint32_t>(hr);
            if (pump_repeat_streak_ > 0) {
                out << std::dec << " (previous result repeated x"
                    << pump_repeat_streak_ << ")";
            }
            debug_log(out.str());
            pump_last_hr_       = hr;
            pump_repeat_streak_ = 0;
        }
        if (hr == S_FALSE) {
            return std::nullopt;
        }
        if (FAILED(hr)) {
            if (hr == E_PENDING) {
                // An exit interrupt broke the wait: either our deadline guard
                // (target still running, keep pumping eligibility) or
                // shutdown/detach (stop the pump so the worker can exit).
                if (stop_requested_.load(std::memory_order_acquire)) {
                    set_waiting_for_event(false);
                }
                return std::nullopt;
            }
            if (hr == E_NOTIMPL) {
                // The kernel transport has no debuggee to wait on yet.
                // WaitForEvent returns immediately regardless of the requested
                // timeout, so back off before retrying instead of hot-spinning
                // while disconnected.
                const auto refreshed = refresh_execution_status_from_control();
                if (std::holds_alternative<EngineError>(refreshed)) {
                    return std::get<EngineError>(refreshed);
                }
                std::this_thread::sleep_for(kEventPollInterval);
                return std::nullopt;
            }
            return make_error(EngineErrorKind::Generic,
                              hr_string(hr, "WaitForEvent"));
        }
        // An event was delivered and the engine broke in: the session is now
        // accessible. Mark it before refreshing so the Break recording keeps
        // the pump off (event fully delivered).
        set_session_accessible(true);
        const auto refreshed = refresh_execution_status_from_control();
        if (std::holds_alternative<EngineError>(refreshed)) {
            return std::get<EngineError>(refreshed);
        }
        // Filter-decided stops normally promote their exception detail in the
        // engine-state-change notification; if that was coalesced away, do it
        // here now that the event is fully delivered.
        if (map_execution_status(execution_status()) == TargetState::Stopped) {
            (void)deliver_pending_stop_event(sink_);
        }
        // Boot/reconnect break-ins now surface to the caller (the MCP decides
        // whether to ride through them); the helper no longer auto-resumes
        // them.
        return std::nullopt;
    }

    EngineResult<ExecutionStatus> refresh_execution_status_from_control()
    {
        if (!attached_ || control_ == nullptr) {
            set_execution_status(ExecutionStatus::NoDebuggee);
            return execution_status();
        }
        ULONG      raw = DEBUG_STATUS_NO_DEBUGGEE;
        const auto hr  = control_->GetExecutionStatus(&raw);
        if (FAILED(hr)) {
            return make_error(EngineErrorKind::Generic,
                              hr_string(hr, "GetExecutionStatus"));
        }
        if (raw != last_dbg_status_) {
            std::ostringstream out;
            out << "GetExecutionStatus raw=0x" << std::hex << std::uppercase
                << static_cast<std::uint32_t>(raw);
            debug_log(out.str());
        }
        last_dbg_status_ = raw;
        auto mapped      = from_dbg_status(raw);
        if (mapped == ExecutionStatus::Unknown &&
            ((raw & DEBUG_STATUS_MASK) == DEBUG_STATUS_NO_CHANGE ||
             (raw & DEBUG_STATUS_MASK) == DEBUG_STATUS_IGNORE_EVENT)) {
            mapped = execution_status();
        }
        const auto prior = execution_status();
        record_execution_status(mapped);
        // Keep the REST-facing state cache in sync with engine-side
        // transitions observed by refreshes (event callbacks are not the only
        // place state changes surface, e.g. a break-in seen after a pump).
        if (mapped != prior && sink_ != nullptr) {
            sink_->on_execution_status(mapped, "engine status refresh");
        }
        return mapped;
    }

    Status current_status_cached() const
    {
        Status out;
        out.session_state =
            attached_ ? session_state_.load() : SessionState::Detached;
        out.target_state       = out.session_state == SessionState::Attached
                                     ? map_execution_status(execution_status())
                                     : TargetState::Unknown;
        out.last_transition_at = std::chrono::system_clock::now();
        if (out.target_state == TargetState::Stopped &&
            !last_stop_event_.stop_reason.empty()) {
            out.last_stop_reason = last_stop_event_.stop_reason;
            out.last_event       = last_stop_event_.summary;
        } else if (out.target_state == TargetState::Unknown) {
            std::ostringstream event;
            event << "execution status raw=0x" << std::hex << std::uppercase
                  << static_cast<std::uint32_t>(last_dbg_status_);
            out.last_event = event.str();
        } else if (out.target_state == TargetState::Running) {
            out.last_event = "execution running";
        }
        return out;
    }

    HRESULT initialize_runtime()
    {
        if (runtime_ready_) {
            return S_OK;
        }
        const auto co_hr = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
        if (SUCCEEDED(co_hr) || co_hr == RPC_E_CHANGED_MODE) {
            co_initialized_ = SUCCEEDED(co_hr);
        } else {
            last_error_ = hr_string(co_hr, "CoInitializeEx");
            return co_hr;
        }

        for (const auto& candidate : dbgeng_candidates()) {
            const auto candidate_root = dirname(candidate);
            if (!candidate_root.empty()) {
                // Each attempt prepends its directory to PATH and to the DLL
                // search order, so skip the ones that are not installed rather
                // than teaching the loader about directories that do not exist.
                if (!file_exists(candidate)) {
                    debug_log("dbgeng.dll candidate not present: " + candidate);
                    continue;
                }
                configure_debugger_dll_search(candidate_root);
                if (dbghelp_module_ == nullptr) {
                    const auto dbghelp_path =
                        path_join(candidate_root, "dbghelp.dll");
                    dbghelp_module_ =
                        LoadLibraryExA(dbghelp_path.c_str(), nullptr,
                                       LOAD_WITH_ALTERED_SEARCH_PATH);
                    if (dbghelp_module_ != nullptr) {
                        debug_log("preloaded dbghelp.dll from " + dbghelp_path);
                    } else {
                        debug_log("LoadLibraryExA(" + dbghelp_path +
                                  ") failed");
                    }
                }
                module_ = LoadLibraryExA(candidate.c_str(), nullptr,
                                         LOAD_WITH_ALTERED_SEARCH_PATH);
            } else {
                module_ = LoadLibraryA(candidate.c_str());
            }
            if (module_ != nullptr) {
                debug_log("loaded dbgeng.dll from " + candidate);
                break;
            }
        }
        if (module_ == nullptr) {
            last_error_ = "LoadLibraryA(dbgeng.dll) failed";
            return HRESULT_FROM_WIN32(GetLastError());
        }
        debugger_root_ = module_directory(module_);
        if (!debugger_root_.empty()) {
            configure_debugger_dll_search(debugger_root_);
        }
        union ProcAddress {
            FARPROC       raw;
            DebugCreateFn debug_create;
        };
        ProcAddress proc{};
        proc.raw      = GetProcAddress(module_, "DebugCreate");
        debug_create_ = proc.debug_create;
        if (debug_create_ == nullptr) {
            last_error_ = "GetProcAddress(DebugCreate) failed";
            return HRESULT_FROM_WIN32(GetLastError());
        }
        runtime_ready_ = true;
        return S_OK;
    }

    void close_runtime()
    {
        std::lock_guard<std::mutex> lifetime_lock(client_lifetime_mutex_);
        attached_ = false;
        set_waiting_for_event(false);
        set_session_accessible(false);
        session_state_ = SessionState::Detached;
        set_execution_status(ExecutionStatus::NoDebuggee);
        last_dbg_status_ = DEBUG_STATUS_NO_DEBUGGEE;
        last_stop_event_ = {};
        if (client_ != nullptr) {
            client_->SetOutputCallbacks(nullptr);
            client_->SetEventCallbacks(nullptr);
        }
        if (event_callbacks_ != nullptr) {
            event_callbacks_->Release();
            event_callbacks_ = nullptr;
        }
        if (output_callbacks_ != nullptr) {
            output_callbacks_->Release();
            output_callbacks_ = nullptr;
        }
        if (data_spaces_ != nullptr) {
            data_spaces_->Release();
            data_spaces_ = nullptr;
        }
        if (registers_ != nullptr) {
            registers_->Release();
            registers_ = nullptr;
        }
        if (symbols_ != nullptr) {
            symbols_->Release();
            symbols_ = nullptr;
        }
        if (control_ != nullptr) {
            control_->Release();
            control_ = nullptr;
        }
        if (client_ != nullptr) {
            // ACTIVE_DETACH releases the target and lets it run. Committing a
            // manual GO before detach required another WaitForEvent, which
            // could wedge the worker when the target sat at an undelivered
            // break; a subsequent attach's startup machinery resumes a
            // broken-in target anyway.
            client_->EndSession(DEBUG_END_ACTIVE_DETACH);
            client_->Release();
            client_ = nullptr;
        }
        // dbgeng.dll stays mapped for the life of the process: detached
        // interrupt threads can be parked inside engine code on the engine
        // lock, and unmapping the module underneath them would crash on wake.
        // LoadLibrary refcounts, so a later attach reuses the same mapping.
        module_ = nullptr;
        if (co_initialized_) {
            CoUninitialize();
            co_initialized_ = false;
        }
        runtime_ready_ = false;
        sink_          = nullptr;
    }

    HMODULE            module_{nullptr};
    HMODULE            dbghelp_module_{nullptr};
    DebugCreateFn      debug_create_{nullptr};
    std::string        debugger_root_{};
    PDEBUG_CLIENT      client_{nullptr};
    PDEBUG_CONTROL     control_{nullptr};
    PDEBUG_SYMBOLS     symbols_{nullptr};
    PDEBUG_REGISTERS   registers_{nullptr};
    PDEBUG_DATA_SPACES data_spaces_{nullptr};
    DebugEventSink*    sink_{nullptr};
    OutputCallbacks*   output_callbacks_{nullptr};
    EventCallbacks*    event_callbacks_{nullptr};
    bool               runtime_ready_{false};
    std::atomic<bool>  attached_{false};
    // Serializes client_/control_ release (close_runtime, engine worker)
    // against the reacquire thread reading them to fire interrupts.
    std::mutex        client_lifetime_mutex_;
    std::atomic<bool> waiting_for_event_{false};
    std::atomic<bool> session_accessible_{false};
    HRESULT           pump_last_hr_{S_OK};
    unsigned          pump_repeat_streak_{0};
    // Stopped-target liveness probe state. stopped_since_ is written by
    // record_execution_status (any thread); everything else is worker-thread
    // confined except the shared outcome slot written by probe threads.
    std::atomic<SteadyTimePoint::rep>   stopped_since_{0};
    std::shared_ptr<StoppedProbeShared> probe_shared_{};
    SteadyTimePoint                     last_stopped_probe_{};
    SteadyTimePoint                     probe_started_at_{};
    SteadyTimePoint::rep                probe_epoch_{0};
    bool                                probe_overdue_logged_{false};
    unsigned                            stopped_probe_failures_{0};
    bool                                co_initialized_{false};
    std::atomic<bool>                   interrupt_break_pending_{false};
    std::string                         last_error_{};
    std::atomic<SessionState>           session_state_{SessionState::Detached};
    std::atomic<ExecutionStatus> execution_status_{ExecutionStatus::NoDebuggee};
    // Reacquisition after a mid-session transport drop (Windows re-inits KD
    // as boot completes; the engine reports REBOOT/NO_DEBUGGEE while the
    // target keeps running and no event ever arrives on its own).
    std::thread       reacquire_thread_{};
    std::atomic<bool> reacquire_stop_{false};
    ULONG             last_dbg_status_{DEBUG_STATUS_NO_DEBUGGEE};
    DebugEvent        last_stop_event_{};
    // Exception detail stashed by EventCallbacks::Exception for the stop the
    // engine's filters may decide; guarded because state-change notifications
    // can fire from whichever thread drives the engine.
    std::mutex  pending_exception_mutex_;
    std::string pending_exception_detail_{};
    // Bugcheck phase decided at the break-in, kept until the engine delivers
    // the stop it belongs to.
    std::optional<BreakInClass> pending_bugcheck_class_{};

    std::mutex                        mutex_;
    std::condition_variable           cv_;
    std::deque<std::function<void()>> tasks_;
    std::thread                       worker_{};
    bool                              worker_ready_{false};
    std::atomic<bool>                 stop_requested_{false};
};

STDMETHODIMP EventCallbacks::Breakpoint(PDEBUG_BREAKPOINT)
{
    debug_log("EventCallbacks::Breakpoint");
    const auto event = fetch_last_event(control_);
    owner_.record_execution_status(ExecutionStatus::Break);
    owner_.record_stop_event(event);
    sink_.on_execution_status(ExecutionStatus::Break, event.summary.empty()
                                                          ? "breakpoint"
                                                          : event.summary);
    sink_.on_stop_event(event);
    return DEBUG_STATUS_BREAK;
}

STDMETHODIMP EventCallbacks::Exception(PEXCEPTION_RECORD64 record,
                                       ULONG               first_chance)
{
    const std::string detail = format_exception_detail(record, first_chance);
    debug_log("EventCallbacks::Exception " + detail);

    // Spontaneous break instruction (kernel boot break): a freshly booted or
    // rebooted target raises a first-chance breakpoint from
    // nt!DbgBreakPointWithStatus once the debugger is connected. The engine
    // classifies it as a plain break
    // instruction (bpe), not as its initial breakpoint, so kd's ibp filter
    // never covers it, while our non-breaking, never-auto-resuming attach
    // means breaking there wedges an unattended, freshly-booted target with no
    // workload. Policy: the
    // initial-breakpoint filter (sx alias ibp, defaulted to ignore at client
    // init) governs these spontaneous break instructions too. While it reads
    // ignore, continue them not-handled: the raising code's own handler
    // absorbs that, validated live on this target; 'sxe ibp' through the
    // command endpoint restores kd-pure breaking. Requested break-ins
    // (interrupt pending), reacquisition break-ins (the reacquire thread's
    // interrupt arrives as this same exception and must be delivered, see
    // reacquire_main) and bugcheck stops (same break instruction, must be
    // preserved) always break.
    // Classify the break-in before any auto-continue decision. KeBugCheck2's
    // break and the kernel's spontaneous boot break are the same instruction,
    // and ReadBugCheckData is populated asynchronously during bugcheck entry;
    // deciding "not a bugcheck" from empty bugcheck data alone can swallow a
    // real BSOD. The
    // DbgBreakPointWithStatus argument still in rcx names the phase at the
    // instant of the break, so it participates in the decision and the two
    // sources together settle it.
    const bool break_instruction =
        record != nullptr && record->ExceptionCode == 0x80000003;
    auto break_class = BreakInClass::Ordinary;
    if (break_instruction) {
        // Log the evidence, not just the verdict. The phase comes from rcx,
        // which is only the DbgBreakPointWithStatus argument if the break
        // really came from that function, and boot breaks, requested break-ins
        // and bugcheck breaks are all the same int 3. Without the inputs on
        // record, a wrong phase is indistinguishable from a target that never
        // reached the phase, which is exactly the ambiguity that has made the
        // post-dump parked break impossible to confirm.
        const auto rcx           = read_register_u64(control_, "rcx");
        const auto rip           = read_register_u64(control_, "rip");
        const bool bugcheck_data = !bugcheck_summary(control_).empty();
        break_class = classify_break_in(BreakInEvidence{bugcheck_data, rcx});
        {
            std::ostringstream evidence;
            evidence << "EventCallbacks::Exception break-in evidence: rcx=";
            if (rcx.has_value()) {
                evidence << "0x" << std::hex << std::uppercase << *rcx
                         << std::dec;
            } else {
                evidence << "<unreadable>";
            }
            evidence << " rip=";
            if (rip.has_value()) {
                evidence << "0x" << std::hex << std::uppercase << *rip
                         << std::dec;
            } else {
                evidence << "<unreadable>";
            }
            evidence << " bugcheck_data=" << (bugcheck_data ? "yes" : "no")
                     << " first_chance=" << (first_chance != 0 ? "yes" : "no")
                     << " interrupt_pending="
                     << (owner_.interrupt_break_pending() ? "yes" : "no")
                     << " -> " << break_in_class_name(break_class);
            debug_log(evidence.str());
        }
    }
    if (is_bugcheck_class(break_class)) {
        // Never auto-continued, whatever the bugcheck data currently reads.
        // The phase rides with the stop so the delivery path reports a
        // structured bugcheck (and, for the second break, a parked one) even
        // if the code is still unreadable.
        debug_log(std::string("EventCallbacks::Exception bugcheck break-in (") +
                  break_in_class_name(break_class) +
                  "); delivering as a bugcheck stop");
        owner_.note_pending_bugcheck_class(break_class);
    } else if (first_chance != 0 && break_instruction &&
               !owner_.interrupt_break_pending() &&
               !owner_.acquiring_initial_event() &&
               owner_.initial_breakpoint_ignored()) {
        debug_log("EventCallbacks::Exception spontaneous break instruction; "
                  "auto-continuing ('sxe ibp' overrides)");
        return DEBUG_STATUS_GO_NOT_HANDLED;
    }

    // kd parity for everything else: NO_CHANGE defers to the engine's
    // per-exception-code event filters: the same table kd.exe uses, with the
    // same defaults (first-chance break on access violations and break
    // instructions, second-chance break for unrecognized codes) and the same
    // runtime knobs (sx/sxe/sxd/sxn/sxi via the command endpoint). When the
    // filter decides to break, the engine announces it through
    // ChangeEngineState(DEBUG_CES_EXECUTION_STATUS), where the detail stashed
    // here is promoted into the stop event.
    owner_.note_pending_exception_detail(detail);
    return DEBUG_STATUS_NO_CHANGE;
}

STDMETHODIMP EventCallbacks::LoadModule(ULONG64, ULONG64, ULONG,
                                        PCSTR module_name, PCSTR image_name,
                                        ULONG, ULONG)
{
    if (!owner_.acquiring_initial_event()) {
        return DEBUG_STATUS_NO_CHANGE;
    }
    std::ostringstream out;
    out << "EventCallbacks::LoadModule";
    if (module_name != nullptr && *module_name != '\0') {
        out << " " << module_name;
    } else if (image_name != nullptr && *image_name != '\0') {
        out << " " << image_name;
    }
    debug_log(out.str());
    const auto event = fetch_last_event(control_);
    owner_.record_execution_status(ExecutionStatus::Break);
    owner_.record_stop_event(event);
    sink_.on_execution_status(ExecutionStatus::Break, event.summary.empty()
                                                          ? "module load"
                                                          : event.summary);
    sink_.on_stop_event(event);
    return DEBUG_STATUS_BREAK;
}

STDMETHODIMP EventCallbacks::SystemError(ULONG, ULONG)
{
    debug_log("EventCallbacks::SystemError");
    const auto event = fetch_last_event(control_);
    owner_.record_execution_status(ExecutionStatus::Break);
    owner_.record_stop_event(event);
    sink_.on_execution_status(ExecutionStatus::Break, event.summary.empty()
                                                          ? "system error"
                                                          : event.summary);
    sink_.on_stop_event(event);
    return DEBUG_STATUS_BREAK;
}

STDMETHODIMP EventCallbacks::SessionStatus(ULONG status)
{
    {
        std::ostringstream out;
        out << "SessionStatus callback raw=0x" << std::hex << std::uppercase
            << static_cast<std::uint32_t>(status);
        debug_log(out.str());
    }
    if (status != DEBUG_SESSION_ACTIVE) {
        const auto mapped = session_state_from_dbg(status);
        owner_.record_session_state(mapped);
        sink_.on_session_state(mapped, "session status changed");
    }
    return DEBUG_STATUS_NO_CHANGE;
}

STDMETHODIMP EventCallbacks::ChangeEngineState(ULONG flags, ULONG64 argument)
{
    // Argument only carries the execution status when it is the sole flag set
    // (IDebugEventCallbacks::ChangeEngineState documentation).
    if (flags == DEBUG_CES_EXECUTION_STATUS) {
        owner_.record_engine_execution_status(argument);
    }
    return S_OK;
}

} // namespace

std::unique_ptr<DebugEngine> make_debug_engine()
{
    return std::make_unique<DbgEngEngine>();
}

TargetState map_execution_status(ExecutionStatus status)
{
    switch (status) {
        case ExecutionStatus::Go:
        case ExecutionStatus::StepBranch:
        case ExecutionStatus::StepInto:
        case ExecutionStatus::StepOver:
            return TargetState::Running;
        case ExecutionStatus::Break:
            return TargetState::Stopped;
        case ExecutionStatus::NoDebuggee:
        case ExecutionStatus::Unknown:
        default:
            return TargetState::Unknown;
    }
}

} // namespace dbgeng_rest

#endif
