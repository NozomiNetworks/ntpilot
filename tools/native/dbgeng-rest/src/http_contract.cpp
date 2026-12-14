#include "dbgeng_rest/http_contract.h"

#include <stdexcept>
#include <string>

#include "nlohmann/json.hpp"

namespace dbgeng_rest
{
namespace
{

using json = nlohmann::json;

json status_to_json(const Status& status)
{
    json out;
    out["session_state"] = to_string(status.session_state);
    out["target_state"]  = to_string(status.target_state);
    if (!status.last_stop_reason.empty()) {
        out["last_stop_reason"] = status.last_stop_reason;
    }
    if (!status.last_event.empty()) {
        out["last_event"] = status.last_event;
    }
    if (status.last_transition_at.has_value()) {
        out["last_transition_at"] =
            format_timestamp_utc(*status.last_transition_at);
    }
    // Always emitted: consumers must be able to tell a helper that reports
    // reachability from one that does not.
    out["target_reachable"] = status.target_reachable;
    if (status.last_wire_event_at.has_value()) {
        out["last_wire_event_at"] =
            format_timestamp_utc(*status.last_wire_event_at);
    }
    return out;
}

json command_result_to_json(const CommandResult& result)
{
    return json{
        {"output", result.output},
        {"target_state_before", to_string(result.target_state_before)},
        {"target_state_after", to_string(result.target_state_after)},
        {"timed_out", result.timed_out},
    };
}

json health_to_json(const HealthStatus& health)
{
    return json{
        {"uptime_seconds", health.uptime_seconds},
        {"started_at", format_timestamp_utc(health.started_at)},
        {"goos", health.goos},
        {"goarch", health.goarch},
        {"session_state", to_string(health.session_state)},
        {"target_state", to_string(health.target_state)},
    };
}

std::string ok_envelope(const json& result)
{
    return json{{"ok", true}, {"result", result}}.dump();
}

std::string error_envelope(const ApiError& error)
{
    return json{{"ok", false},
                {"error", {{"code", error.code}, {"message", error.message}}}}
        .dump();
}

json parse_object(const std::string& body)
{
    if (body.empty()) {
        return json::object();
    }
    auto parsed =
        json::parse(body); // throws json::parse_error on malformed input
    if (!parsed.is_object()) {
        throw std::runtime_error("request body must be a JSON object");
    }
    return parsed;
}

int optional_timeout_ms(const json& body)
{
    if (const auto it = body.find("timeout_ms");
        it != body.end() && it->is_number()) {
        return it->get<int>();
    }
    return 0;
}

TimeoutRequest parse_timeout_request(const std::string& body)
{
    return TimeoutRequest{optional_timeout_ms(parse_object(body))};
}

AttachRequest parse_attach_request(const std::string& /*body*/)
{
    // Attach is always non-breaking; the request body carries no options.
    return AttachRequest{};
}

CommandRequest parse_command_request(const std::string& body)
{
    const auto parsed  = parse_object(body);
    const auto command = parsed.find("command");
    if (command == parsed.end() || !command->is_string()) {
        throw std::runtime_error("missing string field: command");
    }
    return CommandRequest{command->get<std::string>(),
                          optional_timeout_ms(parsed)};
}

HttpResponse make_response(int status, std::string body)
{
    return HttpResponse{status, "application/json", std::move(body)};
}

} // namespace

RouteDispatcher::RouteDispatcher(HelperApi& api) : api_(api) {}

HttpResponse RouteDispatcher::dispatch(const std::string& method,
                                       const std::string& path,
                                       const std::string& body)
{
    try {
        auto status_response = [](ApiResult<Status> result) {
            if (std::holds_alternative<ApiError>(result)) {
                const auto& err = std::get<ApiError>(result);
                return make_response(err.http_status, error_envelope(err));
            }
            return make_response(
                200, ok_envelope(status_to_json(std::get<Status>(result))));
        };

        if (method == "POST" && path == kRouteAttach) {
            return status_response(api_.attach(parse_attach_request(body)));
        }
        if (method == "POST" && path == kRouteDetach) {
            return status_response(api_.detach());
        }
        if (method == "POST" && path == kRouteReset) {
            return status_response(api_.reset());
        }
        if (method == "GET" && path == kRouteTargetStatus) {
            return status_response(api_.target_status());
        }
        if (method == "POST" && path == kRouteTargetInterrupt) {
            return status_response(
                api_.target_interrupt(parse_timeout_request(body)));
        }
        if (method == "POST" && path == kRouteTargetResume) {
            return status_response(
                api_.target_resume(parse_timeout_request(body)));
        }
        if (method == "POST" && path == kRouteCommand) {
            auto result = api_.command(parse_command_request(body));
            if (std::holds_alternative<ApiError>(result)) {
                const auto& err = std::get<ApiError>(result);
                return make_response(err.http_status, error_envelope(err));
            }
            return make_response(200, ok_envelope(command_result_to_json(
                                          std::get<CommandResult>(result))));
        }
        if (method == "POST" && path == kRouteStep) {
            auto result = api_.step(parse_command_request(body));
            if (std::holds_alternative<ApiError>(result)) {
                const auto& err = std::get<ApiError>(result);
                return make_response(err.http_status, error_envelope(err));
            }
            return make_response(200, ok_envelope(command_result_to_json(
                                          std::get<CommandResult>(result))));
        }
        if (method == "GET" && path == kRouteHealth) {
            auto result = api_.health();
            if (std::holds_alternative<ApiError>(result)) {
                const auto& err = std::get<ApiError>(result);
                return make_response(err.http_status, error_envelope(err));
            }
            return make_response(200, ok_envelope(health_to_json(
                                          std::get<HealthStatus>(result))));
        }
        return make_response(
            404, error_envelope(ApiError{404, "NOT_FOUND", "route not found"}));
    } catch (const std::exception& ex) {
        return make_response(
            400, error_envelope(ApiError{400, kErrInvalidJson, ex.what()}));
    }
}

} // namespace dbgeng_rest
