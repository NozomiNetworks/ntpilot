#pragma once

#include "dbgeng_rest/service_types.h"

#include <chrono>
#include <memory>
#include <string>

namespace dbgeng_rest
{

enum class ExecutionStatus {
    Break,
    Go,
    StepBranch,
    StepInto,
    StepOver,
    NoDebuggee,
    Unknown,
};

struct DebugEvent {
    std::string stop_reason{};
    std::string summary{};
    // A bugcheck stop delivered *after* the crash dump was written
    // (DBG_STATUS_BUGCHECK_SECOND): the kernel is parked in an infinite break
    // loop and no continue can ever proceed; only a power-cycle recovers.
    bool bugcheck_parked{false};
};

struct ExecuteResponse {
    std::string     output{};
    ExecutionStatus status_after{ExecutionStatus::Unknown};
    bool            timed_out{false};
    DebugEvent      stop_event{};
};

class DebugEventSink
{
  public:
    virtual ~DebugEventSink() = default;

    virtual void on_session_state(SessionState       state,
                                  const std::string& event)    = 0;
    virtual void on_execution_status(ExecutionStatus    status,
                                     const std::string& event) = 0;
    virtual void on_stop_event(const DebugEvent& event)        = 0;
    virtual void on_output_chunk(const std::string& chunk)     = 0;
};

class DebugEngine
{
  public:
    virtual ~DebugEngine() = default;

    virtual EngineResult<Status>
    attach_kernel(const EngineSessionOptions& options,
                  DebugEventSink&             sink)                            = 0;
    virtual EngineResult<Status> detach(DebugEventSink& sink)      = 0;
    virtual EngineResult<Status> interrupt(std::chrono::milliseconds timeout,
                                           DebugEventSink&           sink)   = 0;
    virtual EngineResult<Status> resume(std::chrono::milliseconds timeout,
                                        DebugEventSink&           sink)      = 0;
    virtual EngineResult<ExecutionStatus> query_execution_status() = 0;
    virtual EngineResult<ExecuteResponse>
    execute(const std::string& command, std::chrono::milliseconds timeout,
            DebugEventSink& sink) = 0;
    virtual EngineResult<ExecuteResponse>
    step(const std::string& command, std::chrono::milliseconds timeout,
         DebugEventSink& sink) = 0;
};

std::unique_ptr<DebugEngine> make_debug_engine();

// The in-process stub engine, built on every platform so that tests covering
// session/dispatcher behaviour can run anywhere. make_debug_engine() returns it
// only on non-Windows hosts; a Windows build drives the real DbgEng engine and
// would need a live kernel target, so those tests name this factory explicitly.
std::unique_ptr<DebugEngine> make_stub_debug_engine();
TargetState                  map_execution_status(ExecutionStatus status);

} // namespace dbgeng_rest
