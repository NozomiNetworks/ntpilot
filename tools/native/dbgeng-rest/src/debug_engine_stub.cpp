#include "dbgeng_rest/debug_engine.h"

#include <algorithm>
#include <cctype>
#include <chrono>
#include <memory>
#include <string>
#include <utility>

namespace dbgeng_rest
{
namespace
{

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

class StubDebugEngine final : public DebugEngine
{
  public:
    EngineResult<Status> attach_kernel(const EngineSessionOptions& /*options*/,
                                       DebugEventSink& sink) override
    {
        // Attach is always non-breaking: the target is left running.
        attached_ = true;
        running_  = true;
        sink.on_session_state(
            SessionState::Attached,
            "TODO: replace stub attach with DbgEng kernel attach");
        sink.on_execution_status(ExecutionStatus::Go,
                                 "stub attached with target executing");
        return Status{SessionState::Attached, TargetState::Running, "",
                      "stub attached with target executing",
                      std::chrono::system_clock::now()};
    }

    EngineResult<Status> detach(DebugEventSink& sink) override
    {
        attached_ = false;
        running_  = false;
        sink.on_session_state(SessionState::Detached, "stub detached");
        sink.on_execution_status(ExecutionStatus::NoDebuggee, "stub detached");
        return Status{SessionState::Detached,
                      TargetState::Unknown,
                      {},
                      "stub detached",
                      std::chrono::system_clock::now()};
    }

    EngineResult<Status> interrupt(std::chrono::milliseconds,
                                   DebugEventSink& sink) override
    {
        if (!attached_) {
            return make_error(EngineErrorKind::SessionNotReady,
                              "session not ready");
        }
        if (!running_) {
            return Status{SessionState::Attached, TargetState::Stopped,
                          "interrupt", "stub interrupt already stopped",
                          std::chrono::system_clock::now()};
        }
        running_ = false;
        sink.on_execution_status(ExecutionStatus::Break, "stub interrupt");
        sink.on_stop_event(DebugEvent{"interrupt", "stub interrupt stop"});
        return Status{SessionState::Attached, TargetState::Stopped, "interrupt",
                      "stub interrupt stop", std::chrono::system_clock::now()};
    }

    EngineResult<Status> resume(std::chrono::milliseconds,
                                DebugEventSink& sink) override
    {
        if (!attached_) {
            return make_error(EngineErrorKind::SessionNotReady,
                              "session not ready");
        }
        running_ = true;
        sink.on_execution_status(ExecutionStatus::Go, "stub resume");
        return Status{SessionState::Attached,
                      TargetState::Running,
                      {},
                      "stub resume",
                      std::chrono::system_clock::now()};
    }

    EngineResult<ExecutionStatus> query_execution_status() override
    {
        if (!attached_) {
            return ExecutionStatus::NoDebuggee;
        }
        return running_ ? ExecutionStatus::Go : ExecutionStatus::Break;
    }

    EngineResult<ExecuteResponse> execute(const std::string& command,
                                          std::chrono::milliseconds,
                                          DebugEventSink& sink) override
    {
        if (!attached_) {
            return make_error(EngineErrorKind::SessionNotReady,
                              "session not ready");
        }
        if (running_) {
            return make_error(EngineErrorKind::TargetNotStopped,
                              "target not stopped");
        }
        const auto text = "TODO: DbgEng Execute: " + trim(command) + "\n";
        sink.on_output_chunk(text);
        return ExecuteResponse{.output       = text,
                               .status_after = ExecutionStatus::Break,
                               .timed_out    = false,
                               .stop_event   = {}};
    }

    EngineResult<ExecuteResponse> step(const std::string& command,
                                       std::chrono::milliseconds,
                                       DebugEventSink& sink) override
    {
        if (!attached_) {
            return make_error(EngineErrorKind::SessionNotReady,
                              "session not ready");
        }
        if (running_) {
            return make_error(EngineErrorKind::TargetNotStopped,
                              "target not stopped");
        }
        const auto text = "TODO: DbgEng Step: " + trim(command) + "\n";
        sink.on_output_chunk(text);
        sink.on_execution_status(ExecutionStatus::Break, "stub step completed");
        sink.on_stop_event(DebugEvent{"step", "stub single-step stop"});
        return ExecuteResponse{.output       = text,
                               .status_after = ExecutionStatus::Break,
                               .timed_out    = false,
                               .stop_event =
                                   DebugEvent{"step", "stub single-step stop"}};
    }

  private:
    bool attached_{false};
    bool running_{false};
};

} // namespace

std::unique_ptr<DebugEngine> make_stub_debug_engine()
{
    return std::make_unique<StubDebugEngine>();
}

#if !defined(_WIN32)

std::unique_ptr<DebugEngine> make_debug_engine()
{
    return make_stub_debug_engine();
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

#endif // !_WIN32

} // namespace dbgeng_rest
