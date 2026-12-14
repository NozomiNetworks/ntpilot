#include "dbgeng_rest/engine_session.h"

#include <algorithm>
#include <cctype>
#include <chrono>
#include <iomanip>
#include <sstream>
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

std::chrono::milliseconds effective_timeout(std::chrono::milliseconds requested,
                                            std::chrono::milliseconds fallback)
{
    if (requested.count() <= 0) {
        return fallback;
    }
    return requested;
}

} // namespace

std::string to_string(SessionState state)
{
    switch (state) {
        case SessionState::Starting:
            return "starting";
        case SessionState::Attached:
            return "attached";
        case SessionState::Disconnected:
            return "disconnected";
        case SessionState::Failed:
            return "failed";
        case SessionState::Detached:
            return "detached";
    }
    return "detached";
}

std::string to_string(TargetState state)
{
    switch (state) {
        case TargetState::Running:
            return "running";
        case TargetState::Stopped:
            return "stopped";
        case TargetState::Unresponsive:
            return "unresponsive";
        case TargetState::Unknown:
            return "unknown";
    }
    return "unknown";
}

std::string
format_timestamp_utc(const std::chrono::system_clock::time_point& tp)
{
    const auto time = std::chrono::system_clock::to_time_t(tp);
    std::tm    tm{};
#if defined(_WIN32)
    gmtime_s(&tm, &time);
#else
    gmtime_r(&time, &tm);
#endif
    std::ostringstream out;
    out << std::put_time(&tm, "%Y-%m-%dT%H:%M:%SZ");
    return out.str();
}

EngineSession::EngineSession(EngineSessionOptions options,
                             DebugEngineFactory   factory)
    : options_(std::move(options)), engine_factory_(std::move(factory)),
      started_at_(std::chrono::system_clock::now())
{
    worker_ = std::thread(&EngineSession::worker_main, this);
    std::unique_lock<std::mutex> lock(mutex_);
    cv_.wait(lock, [this] { return worker_ready_; });
}

EngineSession::~EngineSession() { request_stop_and_join(); }

// Bound for a single control/command operation: the operation's own timeout
// plus the configured margin (which must absorb the engine-level watchdog
// overhead of a few seconds).
std::chrono::milliseconds
EngineSession::worker_bound(std::chrono::milliseconds op_timeout) const
{
    if (op_timeout == std::chrono::milliseconds::max() ||
        options_.worker_bound_margin == std::chrono::milliseconds::max()) {
        return std::chrono::milliseconds::max();
    }
    return op_timeout + options_.worker_bound_margin;
}

// Bound for attach-shaped operations (start/reset): non-breaking attach budget,
// a detach allowance for reset, the liveness probe (break-in plus resume), and
// the margin on top.
std::chrono::milliseconds EngineSession::lifecycle_bound() const
{
    if (options_.startup_timeout == std::chrono::milliseconds::max() ||
        options_.worker_bound_margin == std::chrono::milliseconds::max() ||
        options_.verify_timeout == std::chrono::milliseconds::max() ||
        options_.command_timeout == std::chrono::milliseconds::max()) {
        return std::chrono::milliseconds::max();
    }
    auto bound = options_.startup_timeout + std::chrono::seconds(30) +
                 std::chrono::seconds(60) + options_.worker_bound_margin;
    if (options_.verify_timeout.count() > 0) {
        bound += options_.verify_timeout + options_.command_timeout;
    }
    return bound;
}

EngineResult<Status>
EngineSession::start_session(const AttachRequest& /*request*/)
{
    if (worker_unresponsive()) {
        return worker_unresponsive_error();
    }
    return invoke_on_worker<EngineResult<Status>>(
        lifecycle_bound(), [this]() -> EngineResult<Status> {
            if (engine_ == nullptr) {
                return make_error(EngineErrorKind::Generic,
                                  "debug engine not initialized");
            }
            if (session_started_) {
                refresh_state_from_engine();
                return state_cache_.snapshot();
            }

            state_cache_.clear_stop_reason();
            state_cache_.set_session_state(
                SessionState::Starting,
                "DbgEng session startup initialized on engine thread");
            state_cache_.set_target_state(TargetState::Unknown);

            auto attached = engine_->attach_kernel(options_, *this);
            if (std::holds_alternative<EngineError>(attached)) {
                const auto& err = std::get<EngineError>(attached);
                observe_engine_error(err);
                state_cache_.set_session_state(SessionState::Failed,
                                               err.message);
                return err;
            }

            session_started_ = true;
            refresh_state_from_engine();
            verify_target_responds();
            if (worker_unresponsive()) {
                return worker_unresponsive_error();
            }
            return state_cache_.snapshot();
        });
}

EngineResult<Status> EngineSession::stop_session()
{
    if (worker_unresponsive()) {
        return worker_unresponsive_error();
    }
    // Pop the engine out of its transport wait with a real break-in before
    // detaching: with a running target the detach path's EXIT wake alone is
    // unreliable over KDNET (the in-flight WaitForEvent often ignores it and
    // EndSession then overruns any shutdown deadline), while an ACTIVE
    // break-in lands within seconds on a healthy transport. The subsequent
    // EndSession(ACTIVE_DETACH) resumes the target from the delivered stop,
    // so it is released running either way. Best effort only: on a wedged
    // transport the interrupt times out and the bounded detach below still
    // gets its attempt.
    {
        const auto st = state_cache_.snapshot();
        if (st.session_state == SessionState::Attached &&
            st.target_state == TargetState::Running) {
            (void)interrupt(std::chrono::seconds(10));
        }
    }
    return invoke_on_worker<EngineResult<Status>>(
        worker_bound(std::chrono::seconds(60)),
        [this]() -> EngineResult<Status> {
            if (!session_started_) {
                state_cache_.clear_stop_reason();
                state_cache_.set_session_state(SessionState::Detached,
                                               "session_detached");
                state_cache_.set_target_state(TargetState::Unknown);
                return state_cache_.snapshot();
            }
            if (engine_ == nullptr) {
                session_started_ = false;
                return make_error(EngineErrorKind::Generic,
                                  "debug engine not initialized");
            }

            auto detached    = engine_->detach(*this);
            session_started_ = false;
            if (std::holds_alternative<EngineError>(detached)) {
                observe_engine_error(std::get<EngineError>(detached));
                return std::get<EngineError>(detached);
            }
            state_cache_.clear_stop_reason();
            state_cache_.set_session_state(SessionState::Detached,
                                           "session_detached");
            state_cache_.set_target_state(TargetState::Unknown);
            return state_cache_.snapshot();
        });
}

EngineResult<Status> EngineSession::reset()
{
    if (worker_unresponsive()) {
        return worker_unresponsive_error();
    }
    return invoke_on_worker<EngineResult<Status>>(
        lifecycle_bound(), [this]() -> EngineResult<Status> {
            if (engine_ == nullptr) {
                return make_error(EngineErrorKind::Generic,
                                  "debug engine not initialized");
            }
            if (session_started_) {
                auto detached    = engine_->detach(*this);
                session_started_ = false;
                if (std::holds_alternative<EngineError>(detached)) {
                    observe_engine_error(std::get<EngineError>(detached));
                    return std::get<EngineError>(detached);
                }
            }
            state_cache_.clear_stop_reason();
            state_cache_.set_session_state(SessionState::Starting,
                                           "reset restarting session");
            state_cache_.set_target_state(TargetState::Unknown);
            auto attached = engine_->attach_kernel(options_, *this);
            if (std::holds_alternative<EngineError>(attached)) {
                const auto& err = std::get<EngineError>(attached);
                observe_engine_error(err);
                state_cache_.set_session_state(SessionState::Failed,
                                               err.message);
                return err;
            }
            session_started_ = true;
            refresh_state_from_engine();
            verify_target_responds();
            if (worker_unresponsive()) {
                return worker_unresponsive_error();
            }
            return state_cache_.snapshot();
        });
}

EngineResult<Status> EngineSession::interrupt(std::chrono::milliseconds timeout)
{
    if (worker_unresponsive()) {
        return worker_unresponsive_error();
    }
    if (state_cache_.snapshot().session_state != SessionState::Attached) {
        return make_error(EngineErrorKind::SessionNotReady,
                          "session not ready");
    }
    const auto op_timeout =
        effective_timeout(timeout, options_.command_timeout);
    return invoke_on_worker<EngineResult<Status>>(
        worker_bound(op_timeout), [this, op_timeout]() -> EngineResult<Status> {
            if (!session_started_) {
                return make_error(EngineErrorKind::SessionNotReady,
                                  "session not ready");
            }
            if (engine_ == nullptr) {
                return make_error(EngineErrorKind::Generic,
                                  "debug engine not initialized");
            }
            auto result = engine_->interrupt(op_timeout, *this);
            if (std::holds_alternative<EngineError>(result)) {
                const auto& err = std::get<EngineError>(result);
                observe_engine_error(err);
                if (err.kind == EngineErrorKind::TargetUnresponsive) {
                    // The break-in provably never reached the target. Stop
                    // reporting the assumed "running": latch unresponsive until
                    // a real target event or session transition says otherwise.
                    state_cache_.set_target_state(
                        TargetState::Unresponsive,
                        "break-in timed out; target unreachable");
                    state_cache_.mark_target_unreachable();
                }
                return err;
            }
            // The break-in landed: the target answered.
            state_cache_.mark_target_reachable();
            refresh_state_from_engine();
            return state_cache_.snapshot();
        });
}

EngineResult<Status> EngineSession::resume(std::chrono::milliseconds timeout)
{
    if (worker_unresponsive()) {
        return worker_unresponsive_error();
    }
    if (state_cache_.snapshot().session_state != SessionState::Attached) {
        return make_error(EngineErrorKind::SessionNotReady,
                          "session not ready");
    }
    const auto op_timeout =
        effective_timeout(timeout, options_.command_timeout);
    return invoke_on_worker<EngineResult<Status>>(
        worker_bound(op_timeout), [this, op_timeout]() -> EngineResult<Status> {
            if (!session_started_) {
                return make_error(EngineErrorKind::SessionNotReady,
                                  "session not ready");
            }
            if (engine_ == nullptr) {
                return make_error(EngineErrorKind::Generic,
                                  "debug engine not initialized");
            }
            auto result = engine_->resume(op_timeout, *this);
            if (std::holds_alternative<EngineError>(result)) {
                observe_engine_error(std::get<EngineError>(result));
                return std::get<EngineError>(result);
            }
            refresh_state_from_engine();
            return state_cache_.snapshot();
        });
}

EngineResult<CommandResult>
EngineSession::execute_command(const std::string&        command,
                               std::chrono::milliseconds timeout)
{
    if (worker_unresponsive()) {
        return worker_unresponsive_error();
    }
    if (state_cache_.snapshot().session_state != SessionState::Attached) {
        return make_error(EngineErrorKind::SessionNotReady,
                          "session not ready");
    }
    const auto op_timeout =
        effective_timeout(timeout, options_.command_timeout);
    return invoke_on_worker<EngineResult<CommandResult>>(
        worker_bound(op_timeout),
        [this, command, op_timeout]() -> EngineResult<CommandResult> {
            auto current = state_cache_.snapshot();
            if (!session_started_ ||
                current.session_state != SessionState::Attached) {
                return make_error(EngineErrorKind::SessionNotReady,
                                  "session not ready");
            }
            if (current.target_state != TargetState::Stopped) {
                return make_error(EngineErrorKind::TargetNotStopped,
                                  "target not stopped");
            }
            if (engine_ == nullptr) {
                return make_error(EngineErrorKind::Generic,
                                  "debug engine not initialized");
            }
            if (is_resume_like_command(command) || is_step_command(command)) {
                return make_error(EngineErrorKind::CommandRejected,
                                  "command rejected: execution-resuming "
                                  "commands must use /target/resume or /step");
            }

            command_capture_.begin();
            auto response        = engine_->execute(command, op_timeout, *this);
            auto captured_output = command_capture_.finish();
            if (std::holds_alternative<EngineError>(response)) {
                observe_engine_error(std::get<EngineError>(response));
                return std::get<EngineError>(response);
            }

            auto execute = std::get<ExecuteResponse>(response);
            if (captured_output.empty()) {
                captured_output = execute.output;
            }
            on_execution_status(execute.status_after,
                                execute.timed_out ? "command timed out"
                                                  : "command completed");
            if (!execute.stop_event.stop_reason.empty() ||
                !execute.stop_event.summary.empty()) {
                on_stop_event(execute.stop_event);
            }
            refresh_state_from_engine();

            return CommandResult{
                .output              = captured_output,
                .target_state_before = current.target_state,
                .target_state_after  = state_cache_.snapshot().target_state,
                .timed_out           = execute.timed_out,
            };
        });
}

EngineResult<CommandResult>
EngineSession::step_command(const std::string&        command,
                            std::chrono::milliseconds timeout)
{
    if (worker_unresponsive()) {
        return worker_unresponsive_error();
    }
    if (state_cache_.snapshot().session_state != SessionState::Attached) {
        return make_error(EngineErrorKind::SessionNotReady,
                          "session not ready");
    }
    const auto op_timeout =
        effective_timeout(timeout, options_.command_timeout);
    return invoke_on_worker<EngineResult<CommandResult>>(
        worker_bound(op_timeout),
        [this, command, op_timeout]() -> EngineResult<CommandResult> {
            auto current = state_cache_.snapshot();
            if (!session_started_ ||
                current.session_state != SessionState::Attached) {
                return make_error(EngineErrorKind::SessionNotReady,
                                  "session not ready");
            }
            if (current.target_state != TargetState::Stopped) {
                return make_error(EngineErrorKind::TargetNotStopped,
                                  "target not stopped");
            }
            if (engine_ == nullptr) {
                return make_error(EngineErrorKind::Generic,
                                  "debug engine not initialized");
            }
            if (!is_step_command(command)) {
                return make_error(EngineErrorKind::CommandRejected,
                                  "command rejected: StepCommand only accepts "
                                  "t, p, pt, tt, pa, wt");
            }

            command_capture_.begin();
            auto response        = engine_->step(command, op_timeout, *this);
            auto captured_output = command_capture_.finish();
            if (std::holds_alternative<EngineError>(response)) {
                observe_engine_error(std::get<EngineError>(response));
                return std::get<EngineError>(response);
            }

            auto execute = std::get<ExecuteResponse>(response);
            if (captured_output.empty()) {
                captured_output = execute.output;
            }
            on_execution_status(execute.status_after, execute.timed_out
                                                          ? "step timed out"
                                                          : "step completed");
            if (!execute.stop_event.stop_reason.empty() ||
                !execute.stop_event.summary.empty()) {
                on_stop_event(execute.stop_event);
            }
            refresh_state_from_engine();

            return CommandResult{
                .output              = captured_output,
                .target_state_before = current.target_state,
                .target_state_after  = state_cache_.snapshot().target_state,
                .timed_out           = execute.timed_out,
            };
        });
}

Status EngineSession::visible_status() const
{
    std::lock_guard<std::mutex> lock(state_mutex_);
    auto                        current = state_cache_.snapshot();
    if (worker_unresponsive_.load(std::memory_order_acquire)) {
        current.session_state = SessionState::Failed;
        current.target_state  = TargetState::Unknown;
        current.last_event    = worker_failure_message_;
        current.last_stop_reason.clear();
        current.target_reachable = false;
    }
    return current;
}

Status EngineSession::status() { return visible_status(); }

HealthStatus EngineSession::health() const
{
    const auto current = visible_status();
    return HealthStatus{
        .uptime_seconds = std::chrono::duration<double>(
                              std::chrono::system_clock::now() - started_at_)
                              .count(),
        .started_at    = started_at_,
        .goos          = "windows",
        .goarch        = "amd64",
        .session_state = current.session_state,
        .target_state  = current.target_state,
    };
}

bool EngineSession::worker_unresponsive() const
{
    return worker_unresponsive_.load(std::memory_order_acquire);
}

EngineError EngineSession::worker_unresponsive_error() const
{
    std::lock_guard<std::mutex> lock(state_mutex_);
    return EngineError{
        EngineErrorKind::WorkerUnresponsive,
        worker_failure_message_.empty()
            ? "debugger worker is unresponsive; replace the helper"
            : worker_failure_message_};
}

void EngineSession::mark_worker_unresponsive(const std::string& message)
{
    std::lock_guard<std::mutex> lock(state_mutex_);
    if (!worker_unresponsive_.exchange(true, std::memory_order_acq_rel)) {
        worker_failure_message_ = message;
    }
    const auto& first = worker_failure_message_;
    state_cache_.set_session_state(SessionState::Failed, first);
    state_cache_.set_target_state(TargetState::Unknown);
}

void EngineSession::observe_engine_error(const EngineError& error)
{
    if (error.kind == EngineErrorKind::WorkerUnresponsive) {
        mark_worker_unresponsive(error.message);
    }
}

void EngineSession::worker_main()
{
    {
        std::lock_guard<std::mutex> lock(mutex_);
        engine_ = engine_factory_ ? engine_factory_() : make_debug_engine();
        worker_ready_ = true;
    }
    cv_.notify_all();

    for (;;) {
        std::function<void()> task;
        {
            std::unique_lock<std::mutex> lock(mutex_);
            cv_.wait(lock,
                     [this] { return stop_requested_ || !tasks_.empty(); });
            if (stop_requested_ && tasks_.empty()) {
                break;
            }
            task = std::move(tasks_.front());
            tasks_.pop_front();
        }
        task();
    }

    if (engine_ != nullptr && session_started_) {
        (void)engine_->detach(*this);
        session_started_ = false;
    }
    engine_.reset();
}

void EngineSession::request_stop_and_join()
{
    {
        std::lock_guard<std::mutex> lock(mutex_);
        if (!worker_.joinable()) {
            return;
        }
        stop_requested_ = true;
    }
    cv_.notify_all();
    worker_.join();
}

void EngineSession::refresh_state_from_engine()
{
    if (engine_ == nullptr) {
        state_cache_.set_target_state(TargetState::Unknown, "no debug engine");
        return;
    }
    auto result = engine_->query_execution_status();
    if (std::holds_alternative<EngineError>(result)) {
        const auto& err = std::get<EngineError>(result);
        observe_engine_error(err);
        if (worker_unresponsive()) {
            return;
        }
        state_cache_.set_session_state(SessionState::Failed, err.message);
        state_cache_.set_target_state(TargetState::Unknown);
        return;
    }
    const auto status = std::get<ExecutionStatus>(result);
    // Deliberately no session-state promotion here: a queryable execution
    // status is engine bookkeeping and can read GO/BREAK while a rebooted
    // target is still frozen at its early-boot break. Ready is set by the
    // engine during attach/reacquisition after it has either observed a
    // running non-breaking attach or delivered a stop event through
    // WaitForEvent.
    on_execution_status(status, "execution status refreshed");
}

// Best-effort liveness confirmation run at the tail of the attach/reset worker
// task. It is advisory: it never vetoes the attach and never tears the session
// down. AttachKernel arming the KDNET transport IS the connection; whether a
// running target answers a break-in promptly depends on transport-resync timing
// and the target's current state, not on whether the debuggee exists. Real
// WinDbg connects and lets you keep trying to break in rather than refusing the
// session. So the probe only ever confirms liveness: a break-in that lands is
// resumed right away (proving the target is alive and leaving it running), and
// a real event delivered during attach (boot break, bugcheck) is surfaced for
// the caller to inspect. A break-in that does not land within verify_timeout is
// left as-is: dbgeng's interrupt timeout has already abandoned it, so the
// target keeps running and the session stays attached exactly as a non-probing
// attach would report. A dead transport then surfaces on the first real control
// operation (latched TargetState::Unresponsive) or via the engine's reacquire
// thread, not by failing attach, which only churned the helper.
void EngineSession::verify_target_responds()
{
    if (options_.verify_timeout.count() <= 0 || engine_ == nullptr) {
        return;
    }
    if (state_cache_.snapshot().target_state == TargetState::Stopped) {
        // A real target event was already delivered during attach (pending
        // boot break or bugcheck): the debuggee has proven it is alive. Leave
        // it stopped for the caller to inspect.
        return;
    }

    auto probed = engine_->interrupt(options_.verify_timeout, *this);
    if (std::holds_alternative<EngineError>(probed)) {
        observe_engine_error(std::get<EngineError>(probed));
        if (worker_unresponsive()) {
            return;
        }
        // The break-in did not land in time. Do not fail the attach or detach:
        // the transport is armed and the target may just be mid-resync. Report
        // whatever the engine now reads (still running), but not as wire-
        // verified: an attach whose probe timed out has proven nothing.
        state_cache_.mark_target_unreachable();
        refresh_state_from_engine();
        return;
    }
    refresh_state_from_engine();

    const auto current = state_cache_.snapshot();
    if (current.target_state == TargetState::Stopped &&
        current.last_stop_reason != "interrupt") {
        // The stop that answered the probe is a real target event (boot
        // break, breakpoint, bugcheck): surface it instead of resuming.
        return;
    }
    // Release the target from the probe break-in. If the resume fails, leave it
    // at the stop for the caller to resume/reset rather than tearing the
    // session down (a detach here fights the transport and wedges the worker);
    // the session stays attached and inspectable.
    (void)engine_->resume(options_.command_timeout, *this);
    refresh_state_from_engine();
}

bool EngineSession::is_step_command(const std::string& command)
{
    const auto normalized = normalize_command(command);
    for (const auto* allowed : {"t", "p", "pt", "tt", "pa", "wt"}) {
        const std::string prefix = std::string(allowed) + " ";
        if (normalized == allowed || normalized.rfind(prefix, 0) == 0) {
            return true;
        }
    }
    return false;
}

bool EngineSession::is_resume_like_command(const std::string& command)
{
    // DbgEng runs every `;`-separated segment, so each one is judged on its
    // own. Matching the whole string let "r; g" and "g;" through, and the
    // caller's next status read found a target it never asked to resume.
    const auto normalized = normalize_command(command);
    for (std::size_t start = 0; start <= normalized.size();) {
        const auto end     = normalized.find(';', start);
        const auto segment = trim(normalized.substr(
            start, end == std::string::npos ? std::string::npos : end - start));
        for (const auto* rejected :
             {"g", "gc", "gu", "q", "qq", "qd", ".server"}) {
            const std::string prefix = std::string(rejected) + " ";
            if (segment == rejected || segment.rfind(prefix, 0) == 0) {
                return true;
            }
        }
        if (end == std::string::npos) {
            break;
        }
        start = end + 1;
    }
    return false;
}

std::string EngineSession::normalize_command(const std::string& command)
{
    std::string normalized = trim(command);
    std::transform(
        normalized.begin(), normalized.end(), normalized.begin(),
        [](unsigned char c) { return static_cast<char>(std::tolower(c)); });
    return normalized;
}

void EngineSession::on_session_state(SessionState       state,
                                     const std::string& event)
{
    std::lock_guard<std::mutex> lock(state_mutex_);
    if (worker_unresponsive_.load(std::memory_order_acquire)) {
        return;
    }
    state_cache_.set_session_state(state, event);
    switch (state) {
        case SessionState::Starting:
        case SessionState::Disconnected:
        case SessionState::Failed:
            state_cache_.set_target_state(TargetState::Unknown, "");
            state_cache_.mark_target_unreachable();
            break;
        case SessionState::Detached:
            state_cache_.clear_stop_reason();
            state_cache_.set_target_state(TargetState::Unknown, "");
            state_cache_.mark_target_unreachable();
            break;
        case SessionState::Attached:
            // Deliberately not reachable: AttachKernel arms the transport
            // without exchanging a packet, and the optimistic GO that follows
            // is engine bookkeeping. Only a delivered event or a landed
            // break-in earns reachability.
            break;
    }
}

void EngineSession::on_execution_status(ExecutionStatus    status,
                                        const std::string& event)
{
    std::lock_guard<std::mutex> lock(state_mutex_);
    if (worker_unresponsive_.load(std::memory_order_acquire)) {
        return;
    }
    const auto mapped  = map_execution_status(status);
    const auto current = state_cache_.snapshot();
    if (current.session_state != SessionState::Attached) {
        state_cache_.set_target_state(TargetState::Unknown, "");
        return;
    }
    // GetExecutionStatus keeps reading GO for a target the engine has never
    // heard from, so a bookkeeping refresh must not lift an unresponsive
    // latch back to "running". Only a real engine notification (a delivered
    // event) or a session-state transition clears it.
    if (current.target_state == TargetState::Unresponsive &&
        mapped == TargetState::Running &&
        event == "execution status refreshed") {
        return;
    }
    if (mapped == TargetState::Stopped &&
        event == "execution status refreshed" &&
        !current.last_stop_reason.empty()) {
        state_cache_.set_target_state(mapped, "");
        return;
    }
    // Symmetrically, a refresh must never retire a recorded stop. GO is
    // requested state, not observed state: SetExecutionStatus(GO) makes
    // GetExecutionStatus read GO immediately, while "actual execution will not
    // occur until the next time WaitForEvent is called", and the helper answers
    // status from that cached GO without touching the wire while the pump is
    // armed. Believing it latches a bugchecked target as attached/running
    // with its stop reason erased, and every recovery path then short-circuits
    // on that lie with no way back. Only a delivered event or an
    // explicit control transition may clear a stop.
    if (current.target_state == TargetState::Stopped &&
        mapped == TargetState::Running &&
        event == "execution status refreshed" &&
        !current.last_stop_reason.empty()) {
        return;
    }
    state_cache_.set_target_state(mapped, event);
    if (mapped == TargetState::Running) {
        state_cache_.clear_stop_reason();
    }
}

void EngineSession::on_stop_event(const DebugEvent& event)
{
    std::lock_guard<std::mutex> lock(state_mutex_);
    if (worker_unresponsive_.load(std::memory_order_acquire)) {
        return;
    }
    state_cache_.record_stop(event.stop_reason.empty() ? "stop_detected"
                                                       : event.stop_reason,
                             event.summary);
    // A stop event only exists because the engine delivered one through
    // WaitForEvent: the target has answered on the wire.
    state_cache_.mark_target_reachable();
}

void EngineSession::on_output_chunk(const std::string& chunk)
{
    command_capture_.append(chunk);
}

} // namespace dbgeng_rest
