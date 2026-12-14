#pragma once

#include <chrono>
#include <optional>
#include <string>
#include <variant>
#include <vector>

namespace dbgeng_rest
{

enum class SessionState {
    Starting,
    Attached,
    Disconnected,
    Failed,
    Detached,
};

enum class TargetState {
    Running,
    Stopped,
    // A break-in provably failed to reach the target (interrupt timed out
    // with no event ever delivered). Latched until a real target event or a
    // session-state transition clears it; bookkeeping status refreshes must
    // not promote it back to Running.
    Unresponsive,
    Unknown,
};

struct Status {
    SessionState session_state{SessionState::Detached};
    TargetState  target_state{TargetState::Unknown};
    std::string  last_stop_reason{};
    std::string  last_event{};
    std::optional<std::chrono::system_clock::time_point> last_transition_at{};
    // Wire-verified reachability, reported separately from session_state.
    // session_state describes local DbgEng ownership: AttachKernel arms the
    // KDNET transport and reports "attached" without a single packet having
    // reached the target, and GetExecutionStatus then answers GO from cache.
    // target_reachable is only true once the target itself has answered
    // (a delivered event or a break-in that landed) and goes false again as
    // soon as a probe times out or the session transitions. Consumers that
    // need "the debuggee is really executing" must read this, not the pair
    // attached/running.
    bool target_reachable{false};
    // When the target last proved itself on the wire.
    std::optional<std::chrono::system_clock::time_point> last_wire_event_at{};
};

struct CommandResult {
    std::string output{};
    TargetState target_state_before{TargetState::Unknown};
    TargetState target_state_after{TargetState::Unknown};
    bool        timed_out{false};
};

struct HealthStatus {
    double                                uptime_seconds{0.0};
    std::chrono::system_clock::time_point started_at{};
    std::string                           goos{"windows"};
    std::string                           goarch{"amd64"};
    SessionState                          session_state{SessionState::Detached};
    TargetState                           target_state{TargetState::Unknown};
};

struct TimeoutRequest {
    int timeout_ms{0};
};

struct CommandRequest {
    std::string command{};
    int         timeout_ms{0};
};

// Attach carries no options: attach is always non-breaking. The struct is kept
// so the route handler has a request type, but the body is ignored.
struct AttachRequest {
};

inline constexpr const char* kRouteAttach          = "/attach";
inline constexpr const char* kRouteDetach          = "/detach";
inline constexpr const char* kRouteReset           = "/reset";
inline constexpr const char* kRouteTargetStatus    = "/target/status";
inline constexpr const char* kRouteTargetInterrupt = "/target/interrupt";
inline constexpr const char* kRouteTargetResume    = "/target/resume";
inline constexpr const char* kRouteCommand         = "/command";
inline constexpr const char* kRouteStep            = "/step";
inline constexpr const char* kRouteHealth          = "/health";

inline constexpr const char* kErrInvalidJson        = "INVALID_JSON";
inline constexpr const char* kErrAttachFailed       = "ATTACH_FAILED";
inline constexpr const char* kErrDetachFailed       = "DETACH_FAILED";
inline constexpr const char* kErrResetFailed        = "RESET_FAILED";
inline constexpr const char* kErrInterruptFailed    = "INTERRUPT_FAILED";
inline constexpr const char* kErrResumeFailed       = "RESUME_FAILED";
inline constexpr const char* kErrCommandFailed      = "COMMAND_FAILED";
inline constexpr const char* kErrSessionNotReady    = "SESSION_NOT_READY";
inline constexpr const char* kErrTargetNotStopped   = "TARGET_NOT_STOPPED";
inline constexpr const char* kErrCommandRejected    = "COMMAND_REJECTED";
inline constexpr const char* kErrTargetUnresponsive = "TARGET_UNRESPONSIVE";
inline constexpr const char* kErrWorkerUnresponsive = "WORKER_UNRESPONSIVE";

enum class EngineErrorKind {
    Generic,
    SessionNotReady,
    TargetNotStopped,
    CommandRejected,
    // A break-in was requested but no event was ever delivered before the
    // timeout: the target is not answering on the kernel transport.
    TargetUnresponsive,
    // A bounded native/session worker wait expired. The operation may still
    // be running and its outcome is unknown; the debugger session is poisoned
    // until the helper is replaced.
    WorkerUnresponsive,
};

struct EngineError {
    EngineErrorKind kind{EngineErrorKind::Generic};
    std::string     message{};
};

struct ApiError {
    int         http_status{500};
    std::string code{};
    std::string message{};
};

template <typename T> using EngineResult = std::variant<T, EngineError>;

template <typename T> using ApiResult = std::variant<T, ApiError>;

struct EngineSessionOptions {
    std::string               kernel_connection{};
    std::string               symbol_path{};
    std::string               extension_path{};
    std::chrono::milliseconds startup_timeout{std::chrono::minutes(10)};
    std::chrono::milliseconds command_timeout{std::chrono::minutes(3)};
    // AttachKernel over KDNET succeeds without ever exchanging a packet with
    // the target, so attach alone proves nothing about the debuggee. When
    // positive, attach makes one advisory liveness probe: it breaks in (bounded
    // by this timeout) and resumes right away to confirm the target is alive. A
    // probe that never lands does NOT fail the attach: arming the transport is
    // the connection and a running target may just be mid-resync; the session
    // stays attached and a dead transport surfaces on the first real
    // operation. Zero/negative disables the probe entirely, which is the
    // default: breaking into a target nobody asked to stop strands a guest that
    // is still booting, and Status::target_reachable carries the liveness
    // answer the probe would otherwise guess at.
    std::chrono::milliseconds verify_timeout{std::chrono::milliseconds(0)};
    // Extra slack the session worker wait gets on top of an operation's own
    // timeout before declaring the worker wedged. Small values are only for
    // tests; the margin must exceed the engine-level watchdog overhead.
    std::chrono::milliseconds worker_bound_margin{std::chrono::seconds(30)};
};

std::string to_string(SessionState state);
std::string to_string(TargetState state);
std::string
format_timestamp_utc(const std::chrono::system_clock::time_point& tp);

} // namespace dbgeng_rest
