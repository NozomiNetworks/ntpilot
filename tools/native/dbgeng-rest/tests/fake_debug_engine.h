#pragma once

#include "dbgeng_rest/debug_engine.h"

#include <chrono>
#include <deque>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <utility>

namespace dbgeng_rest::tests
{

struct FakeEngineState {
    mutable std::mutex mu;

    SessionState    session_state{SessionState::Attached};
    ExecutionStatus exec_status{ExecutionStatus::Go};
    DebugEvent      last_event{};

    bool        fail_query{false};
    std::string fail_query_message{"query failed"};

    bool        fail_attach{false};
    std::string fail_attach_message{"attach failed"};

    bool            fail_interrupt{false};
    EngineErrorKind fail_interrupt_kind{EngineErrorKind::Generic};
    std::string     fail_interrupt_message{"interrupt failed"};
    // Simulates a break-in waiting on an unresponsive transport: interrupt
    // blocks this long before completing (sleeps without holding the lock).
    std::chrono::milliseconds interrupt_delay{0};

    bool            fail_resume{false};
    EngineErrorKind fail_resume_kind{EngineErrorKind::Generic};
    std::string     fail_resume_message{"resume failed"};
    // Simulates an engine wedged in an un-preemptable wait: resume blocks
    // this long before completing (sleeps without holding the state lock).
    std::chrono::milliseconds resume_delay{0};

    bool            fail_execute{false};
    EngineErrorKind fail_execute_kind{EngineErrorKind::Generic};
    std::string     fail_execute_message{"execute failed"};

    bool            fail_step{false};
    EngineErrorKind fail_step_kind{EngineErrorKind::Generic};
    std::string     fail_step_message{"step failed"};

    bool        execute_timeout{false};
    DebugEvent  execute_event{"bugcheck", "BugCheck 0x7e"};
    std::string execute_output{"fake execute output\n"};

    bool        step_timeout{false};
    DebugEvent  step_event{"breakpoint", "single step complete"};
    std::string step_output{"fake step output\n"};

    // Simulates a detach fighting a dead transport: detach blocks this long
    // before completing (sleeps without holding the lock).
    std::chrono::milliseconds detach_delay{0};

    int attach_count{0};
    int detach_count{0};
    int interrupt_count{0};
    int resume_count{0};
    int query_count{0};
    int execute_count{0};
    int step_count{0};
};

class FakeDebugEngine final : public DebugEngine
{
  public:
    explicit FakeDebugEngine(std::shared_ptr<FakeEngineState> state)
        : state_(std::move(state))
    {
    }

    EngineResult<Status> attach_kernel(const EngineSessionOptions& /*options*/,
                                       DebugEventSink& sink) override
    {
        std::lock_guard<std::mutex> lock(state_->mu);
        state_->attach_count++;
        if (state_->fail_attach) {
            return EngineError{EngineErrorKind::Generic,
                               state_->fail_attach_message};
        }
        // Attach is always non-breaking: the target is left running.
        state_->session_state = SessionState::Attached;
        state_->exec_status   = ExecutionStatus::Go;
        state_->last_event    = DebugEvent{};
        sink.on_session_state(state_->session_state, "fake attach");
        sink.on_execution_status(state_->exec_status, "fake attach running");
        return Status{
            state_->session_state, map_execution_status(state_->exec_status),
            state_->last_event.stop_reason,
            state_->last_event.summary.empty() ? "fake attach"
                                               : state_->last_event.summary,
            std::chrono::system_clock::now()};
    }

    EngineResult<Status> detach(DebugEventSink& sink) override
    {
        std::chrono::milliseconds delay{0};
        {
            std::lock_guard<std::mutex> lock(state_->mu);
            delay = state_->detach_delay;
        }
        if (delay.count() > 0) {
            std::this_thread::sleep_for(delay);
        }
        std::lock_guard<std::mutex> lock(state_->mu);
        state_->detach_count++;
        state_->session_state = SessionState::Detached;
        state_->exec_status   = ExecutionStatus::NoDebuggee;
        sink.on_session_state(SessionState::Detached, "fake detach");
        sink.on_execution_status(ExecutionStatus::NoDebuggee, "fake detach");
        return Status{SessionState::Detached,
                      TargetState::Unknown,
                      {},
                      "fake detach",
                      std::chrono::system_clock::now()};
    }

    EngineResult<Status> interrupt(std::chrono::milliseconds,
                                   DebugEventSink& sink) override
    {
        std::chrono::milliseconds delay{0};
        {
            std::lock_guard<std::mutex> lock(state_->mu);
            delay = state_->interrupt_delay;
        }
        if (delay.count() > 0) {
            std::this_thread::sleep_for(delay);
        }
        std::lock_guard<std::mutex> lock(state_->mu);
        state_->interrupt_count++;
        if (state_->fail_interrupt) {
            return EngineError{state_->fail_interrupt_kind,
                               state_->fail_interrupt_message};
        }
        state_->exec_status = ExecutionStatus::Break;
        state_->last_event  = DebugEvent{"interrupt", "fake interrupt stop"};
        sink.on_execution_status(state_->exec_status,
                                 state_->last_event.summary);
        sink.on_stop_event(state_->last_event);
        return Status{state_->session_state, TargetState::Stopped,
                      state_->last_event.stop_reason,
                      state_->last_event.summary,
                      std::chrono::system_clock::now()};
    }

    EngineResult<Status> resume(std::chrono::milliseconds,
                                DebugEventSink& sink) override
    {
        std::chrono::milliseconds delay{0};
        {
            std::lock_guard<std::mutex> lock(state_->mu);
            delay = state_->resume_delay;
        }
        if (delay.count() > 0) {
            std::this_thread::sleep_for(delay);
        }
        std::lock_guard<std::mutex> lock(state_->mu);
        state_->resume_count++;
        if (state_->fail_resume) {
            return EngineError{state_->fail_resume_kind,
                               state_->fail_resume_message};
        }
        state_->exec_status = ExecutionStatus::Go;
        state_->last_event  = {};
        sink.on_execution_status(state_->exec_status, "fake resume");
        return Status{state_->session_state,
                      TargetState::Running,
                      {},
                      "fake resume",
                      std::chrono::system_clock::now()};
    }

    EngineResult<ExecutionStatus> query_execution_status() override
    {
        std::lock_guard<std::mutex> lock(state_->mu);
        state_->query_count++;
        if (state_->fail_query) {
            return EngineError{EngineErrorKind::Generic,
                               state_->fail_query_message};
        }
        return state_->exec_status;
    }

    EngineResult<ExecuteResponse> execute(const std::string&,
                                          std::chrono::milliseconds,
                                          DebugEventSink& sink) override
    {
        std::lock_guard<std::mutex> lock(state_->mu);
        state_->execute_count++;
        if (state_->fail_execute) {
            return EngineError{state_->fail_execute_kind,
                               state_->fail_execute_message};
        }
        state_->exec_status = ExecutionStatus::Break;
        state_->last_event  = state_->execute_event;
        sink.on_output_chunk(state_->execute_output);
        sink.on_execution_status(state_->exec_status,
                                 state_->execute_event.summary);
        sink.on_stop_event(state_->last_event);
        return ExecuteResponse{state_->execute_output, state_->exec_status,
                               state_->execute_timeout, state_->last_event};
    }

    EngineResult<ExecuteResponse> step(const std::string&,
                                       std::chrono::milliseconds,
                                       DebugEventSink& sink) override
    {
        std::lock_guard<std::mutex> lock(state_->mu);
        state_->step_count++;
        if (state_->fail_step) {
            return EngineError{state_->fail_step_kind,
                               state_->fail_step_message};
        }
        state_->exec_status = ExecutionStatus::Break;
        state_->last_event  = state_->step_event;
        sink.on_output_chunk(state_->step_output);
        sink.on_execution_status(state_->exec_status,
                                 state_->step_event.summary);
        sink.on_stop_event(state_->last_event);
        return ExecuteResponse{state_->step_output, state_->exec_status,
                               state_->step_timeout, state_->last_event};
    }

  private:
    std::shared_ptr<FakeEngineState> state_;
};

inline EngineSession::DebugEngineFactory
make_fake_engine_factory(const std::shared_ptr<FakeEngineState>& state)
{
    return [state]() { return std::make_unique<FakeDebugEngine>(state); };
}

enum class ScriptMethod {
    Attach,
    Detach,
    Interrupt,
    Resume,
    Query,
    Execute,
    Step,
};

struct ScriptedAction {
    ScriptMethod method{ScriptMethod::Query};

    bool            has_error{false};
    EngineErrorKind error_kind{EngineErrorKind::Generic};
    std::string     error_message{"scripted error"};

    bool         emit_session_event{false};
    SessionState session_state{SessionState::Attached};
    std::string  session_event{"scripted session event"};

    bool            emit_execution_event{false};
    ExecutionStatus execution_status{ExecutionStatus::Unknown};
    std::string     execution_event{"scripted execution event"};

    bool       emit_stop_event{false};
    DebugEvent stop_event{};

    std::string output{};
    bool        timed_out{false};
};

struct ScriptedEngineState {
    mutable std::mutex         mu;
    std::deque<ScriptedAction> actions;

    SessionState    session_state{SessionState::Detached};
    ExecutionStatus execution_status{ExecutionStatus::NoDebuggee};
    DebugEvent      last_stop_event{};

    int attach_count{0};
    int detach_count{0};
    int interrupt_count{0};
    int resume_count{0};
    int query_count{0};
    int execute_count{0};
    int step_count{0};
};

class ScriptedDebugEngine final : public DebugEngine
{
  public:
    explicit ScriptedDebugEngine(std::shared_ptr<ScriptedEngineState> state)
        : state_(std::move(state))
    {
    }

    EngineResult<Status> attach_kernel(const EngineSessionOptions&,
                                       DebugEventSink& sink) override
    {
        return apply_status(ScriptMethod::Attach, sink,
                            &ScriptedEngineState::attach_count);
    }

    EngineResult<Status> detach(DebugEventSink& sink) override
    {
        return apply_status(ScriptMethod::Detach, sink,
                            &ScriptedEngineState::detach_count);
    }

    EngineResult<Status> interrupt(std::chrono::milliseconds,
                                   DebugEventSink& sink) override
    {
        return apply_status(ScriptMethod::Interrupt, sink,
                            &ScriptedEngineState::interrupt_count);
    }

    EngineResult<Status> resume(std::chrono::milliseconds,
                                DebugEventSink& sink) override
    {
        return apply_status(ScriptMethod::Resume, sink,
                            &ScriptedEngineState::resume_count);
    }

    EngineResult<ExecutionStatus> query_execution_status() override
    {
        std::lock_guard<std::mutex> lock(state_->mu);
        state_->query_count++;
        if (!state_->actions.empty() &&
            state_->actions.front().method == ScriptMethod::Query) {
            const auto action = state_->actions.front();
            state_->actions.pop_front();
            if (action.has_error) {
                return EngineError{action.error_kind, action.error_message};
            }
            if (action.emit_session_event) {
                state_->session_state = action.session_state;
            }
            if (action.emit_execution_event) {
                state_->execution_status = action.execution_status;
            } else {
                state_->execution_status = action.execution_status;
            }
            if (action.emit_stop_event) {
                state_->last_stop_event = action.stop_event;
            }
        }
        return state_->execution_status;
    }

    EngineResult<ExecuteResponse> execute(const std::string&,
                                          std::chrono::milliseconds,
                                          DebugEventSink& sink) override
    {
        return apply_execute(ScriptMethod::Execute, sink,
                             &ScriptedEngineState::execute_count);
    }

    EngineResult<ExecuteResponse> step(const std::string&,
                                       std::chrono::milliseconds,
                                       DebugEventSink& sink) override
    {
        return apply_execute(ScriptMethod::Step, sink,
                             &ScriptedEngineState::step_count);
    }

  private:
    using CounterPtr = int ScriptedEngineState::*;

    EngineResult<Status> apply_status(ScriptMethod method, DebugEventSink& sink,
                                      CounterPtr counter)
    {
        std::lock_guard<std::mutex> lock(state_->mu);
        ((*state_).*counter) += 1;
        auto action = next_locked(method);
        if (action.has_error) {
            return EngineError{action.error_kind, action.error_message};
        }
        apply_events_locked(action, sink);
        return Status{state_->session_state,
                      map_execution_status(state_->execution_status),
                      state_->last_stop_event.stop_reason,
                      state_->last_stop_event.summary.empty()
                          ? action.execution_event
                          : state_->last_stop_event.summary,
                      std::chrono::system_clock::now()};
    }

    EngineResult<ExecuteResponse>
    apply_execute(ScriptMethod method, DebugEventSink& sink, CounterPtr counter)
    {
        std::lock_guard<std::mutex> lock(state_->mu);
        ((*state_).*counter) += 1;
        auto action = next_locked(method);
        if (action.has_error) {
            return EngineError{action.error_kind, action.error_message};
        }
        if (!action.output.empty()) {
            sink.on_output_chunk(action.output);
        }
        apply_events_locked(action, sink);
        return ExecuteResponse{action.output, state_->execution_status,
                               action.timed_out, state_->last_stop_event};
    }

    ScriptedAction next_locked(ScriptMethod method)
    {
        if (state_->actions.empty()) {
            ScriptedAction fallback;
            fallback.method               = method;
            fallback.emit_session_event   = false;
            fallback.emit_execution_event = false;
            fallback.emit_stop_event      = false;
            return fallback;
        }
        const auto action = state_->actions.front();
        if (action.method != method) {
            return ScriptedAction{method};
        }
        state_->actions.pop_front();
        return action;
    }

    void apply_events_locked(const ScriptedAction& action, DebugEventSink& sink)
    {
        if (action.emit_session_event) {
            state_->session_state = action.session_state;
            sink.on_session_state(action.session_state, action.session_event);
        }
        if (action.emit_execution_event) {
            state_->execution_status = action.execution_status;
            sink.on_execution_status(action.execution_status,
                                     action.execution_event);
        }
        if (action.emit_stop_event) {
            state_->last_stop_event = action.stop_event;
            sink.on_stop_event(action.stop_event);
        }
    }

    std::shared_ptr<ScriptedEngineState> state_;
};

inline EngineSession::DebugEngineFactory
make_scripted_engine_factory(const std::shared_ptr<ScriptedEngineState>& state)
{
    return [state]() { return std::make_unique<ScriptedDebugEngine>(state); };
}

} // namespace dbgeng_rest::tests
