#include "dbgeng_rest/helper_api.h"

#include <chrono>
#include <utility>

namespace dbgeng_rest
{

HelperApi::HelperApi(EngineSession& engine) : engine_(engine) {}

ApiResult<Status> HelperApi::attach(const AttachRequest& request)
{
    const auto result = engine_.start_session(request);
    if (std::holds_alternative<EngineError>(result)) {
        return map_status_error(std::get<EngineError>(result), kErrAttachFailed,
                                500);
    }
    return std::get<Status>(result);
}

ApiResult<Status> HelperApi::detach()
{
    const auto result = engine_.stop_session();
    if (std::holds_alternative<EngineError>(result)) {
        return map_status_error(std::get<EngineError>(result), kErrDetachFailed,
                                500);
    }
    return std::get<Status>(result);
}

ApiResult<Status> HelperApi::reset()
{
    const auto result = engine_.reset();
    if (std::holds_alternative<EngineError>(result)) {
        return map_status_error(std::get<EngineError>(result), kErrResetFailed,
                                500);
    }
    return std::get<Status>(result);
}

ApiResult<Status> HelperApi::target_status() { return engine_.status(); }

ApiResult<Status> HelperApi::target_interrupt(const TimeoutRequest& request)
{
    const auto result =
        engine_.interrupt(std::chrono::milliseconds(request.timeout_ms));
    if (std::holds_alternative<EngineError>(result)) {
        return map_status_error(std::get<EngineError>(result),
                                kErrInterruptFailed, 409);
    }
    return std::get<Status>(result);
}

ApiResult<Status> HelperApi::target_resume(const TimeoutRequest& request)
{
    const auto result =
        engine_.resume(std::chrono::milliseconds(request.timeout_ms));
    if (std::holds_alternative<EngineError>(result)) {
        return map_status_error(std::get<EngineError>(result), kErrResumeFailed,
                                409);
    }
    return std::get<Status>(result);
}

ApiResult<CommandResult> HelperApi::command(const CommandRequest& request)
{
    const auto result = engine_.execute_command(
        request.command, std::chrono::milliseconds(request.timeout_ms));
    if (std::holds_alternative<EngineError>(result)) {
        return map_command_error(std::get<EngineError>(result));
    }
    return std::get<CommandResult>(result);
}

ApiResult<CommandResult> HelperApi::step(const CommandRequest& request)
{
    const auto result = engine_.step_command(
        request.command, std::chrono::milliseconds(request.timeout_ms));
    if (std::holds_alternative<EngineError>(result)) {
        return map_command_error(std::get<EngineError>(result));
    }
    return std::get<CommandResult>(result);
}

ApiResult<HealthStatus> HelperApi::health() { return engine_.health(); }

ApiError HelperApi::map_status_error(const EngineError& error,
                                     const char*        generic_code,
                                     int                generic_http_status)
{
    switch (error.kind) {
        case EngineErrorKind::SessionNotReady:
            return ApiError{409, kErrSessionNotReady, error.message};
        case EngineErrorKind::TargetNotStopped:
            return ApiError{409, kErrTargetNotStopped, error.message};
        case EngineErrorKind::CommandRejected:
            return ApiError{400, kErrCommandRejected, error.message};
        case EngineErrorKind::TargetUnresponsive:
            return ApiError{409, kErrTargetUnresponsive, error.message};
        case EngineErrorKind::WorkerUnresponsive:
            return ApiError{409, kErrWorkerUnresponsive, error.message};
        case EngineErrorKind::Generic:
        default:
            return ApiError{generic_http_status, generic_code, error.message};
    }
}

ApiError HelperApi::map_command_error(const EngineError& error)
{
    switch (error.kind) {
        case EngineErrorKind::SessionNotReady:
            return ApiError{409, kErrSessionNotReady, error.message};
        case EngineErrorKind::TargetNotStopped:
            return ApiError{409, kErrTargetNotStopped, error.message};
        case EngineErrorKind::CommandRejected:
            return ApiError{400, kErrCommandRejected, error.message};
        case EngineErrorKind::TargetUnresponsive:
            return ApiError{409, kErrTargetUnresponsive, error.message};
        case EngineErrorKind::WorkerUnresponsive:
            return ApiError{409, kErrWorkerUnresponsive, error.message};
        case EngineErrorKind::Generic:
        default:
            return ApiError{409, kErrCommandFailed, error.message};
    }
}

} // namespace dbgeng_rest
