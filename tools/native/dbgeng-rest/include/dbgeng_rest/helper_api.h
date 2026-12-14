#pragma once

#include "dbgeng_rest/engine_session.h"

namespace dbgeng_rest
{

class HelperApi
{
  public:
    explicit HelperApi(EngineSession& engine);

    ApiResult<Status>        attach(const AttachRequest& request = {});
    ApiResult<Status>        detach();
    ApiResult<Status>        reset();
    ApiResult<Status>        target_status();
    ApiResult<Status>        target_interrupt(const TimeoutRequest& request);
    ApiResult<Status>        target_resume(const TimeoutRequest& request);
    ApiResult<CommandResult> command(const CommandRequest& request);
    ApiResult<CommandResult> step(const CommandRequest& request);
    ApiResult<HealthStatus>  health();

  private:
    static ApiError map_status_error(const EngineError& error,
                                     const char*        generic_code,
                                     int                generic_http_status);
    static ApiError map_command_error(const EngineError& error);

    EngineSession& engine_;
};

} // namespace dbgeng_rest
