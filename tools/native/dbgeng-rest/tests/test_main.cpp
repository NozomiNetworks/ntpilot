#include "dbgeng_rest/bugcheck_classification.h"
#include "dbgeng_rest/engine_session.h"
#include "dbgeng_rest/helper_api.h"
#include "dbgeng_rest/http_contract.h"
#include "dbgeng_rest/http_server.h"
#include "fake_debug_engine.h"

#include <algorithm>
#include <atomic>
#include <chrono>
#include <cstdlib>
#include <cstring>
#include <functional>
#include <iostream>
#include <optional>
#include <sstream>
#include <stdexcept>
#include <string>
#include <thread>
#include <vector>

#if defined(_WIN32)
#include <winsock2.h>
#include <ws2tcpip.h>
#if defined(_MSC_VER)
#pragma comment(lib, "ws2_32.lib")
#endif
#else
#include <arpa/inet.h>
#include <netdb.h>
#include <sys/socket.h>
#include <unistd.h>
#endif

namespace
{

using namespace dbgeng_rest;
using namespace dbgeng_rest::tests;

[[noreturn]] void fail(const std::string& message)
{
    throw std::runtime_error(message);
}

void expect(bool cond, const std::string& message)
{
    if (!cond)
        fail(message);
}

void expect_contains(const std::string& haystack, const std::string& needle,
                     const std::string& message)
{
    if (haystack.find(needle) == std::string::npos) {
        fail(message + " (missing: " + needle + ")\nactual: " + haystack);
    }
}

std::string route_body(RouteDispatcher& dispatcher, const std::string& method,
                       const std::string& path, const std::string& body)
{
    return dispatcher.dispatch(method, path, body).body;
}

std::string http_request(const std::string& host, int port,
                         const std::string& method, const std::string& path,
                         const std::string& body)
{
#if defined(_WIN32)
    WSADATA wsa_data{};
    if (WSAStartup(MAKEWORD(2, 2), &wsa_data) != 0)
        fail("WSAStartup failed in test client");
#endif

    addrinfo hints{};
    hints.ai_family      = AF_UNSPEC;
    hints.ai_socktype    = SOCK_STREAM;
    addrinfo*  result    = nullptr;
    const auto port_text = std::to_string(port);
    if (getaddrinfo(host.c_str(), port_text.c_str(), &hints, &result) != 0)
        fail("getaddrinfo failed in test client");

#if defined(_WIN32)
    SOCKET sock = INVALID_SOCKET;
#else
    int sock = -1;
#endif
    for (auto* ai = result; ai != nullptr; ai = ai->ai_next) {
        sock = socket(ai->ai_family, ai->ai_socktype, ai->ai_protocol);
#if defined(_WIN32)
        if (sock == INVALID_SOCKET)
            continue;
        if (connect(sock, ai->ai_addr, static_cast<int>(ai->ai_addrlen)) == 0)
            break;
        closesocket(sock);
        sock = INVALID_SOCKET;
#else
        if (sock < 0)
            continue;
        if (connect(sock, ai->ai_addr, ai->ai_addrlen) == 0)
            break;
        close(sock);
        sock = -1;
#endif
    }
    freeaddrinfo(result);
#if defined(_WIN32)
    if (sock == INVALID_SOCKET)
        fail("connect failed in test client");
#else
    if (sock < 0)
        fail("connect failed in test client");
#endif

    std::ostringstream request;
    request << method << ' ' << path << " HTTP/1.1\r\n"
            << "Host: " << host << ':' << port << "\r\n"
            << "Connection: close\r\n";
    if (!body.empty()) {
        request << "Content-Type: application/json\r\n"
                << "Content-Length: " << body.size() << "\r\n";
    }
    request << "\r\n" << body;
    const auto req = request.str();

#if defined(_WIN32)
    send(sock, req.data(), static_cast<int>(req.size()), 0);
#else
    send(sock, req.data(), req.size(), 0);
#endif

    std::string response;
    char        buffer[4096];
    for (;;) {
#if defined(_WIN32)
        const int received = recv(sock, buffer, sizeof(buffer), 0);
#else
        const ssize_t received = recv(sock, buffer, sizeof(buffer), 0);
#endif
        if (received <= 0)
            break;
        response.append(buffer, buffer + received);
    }

#if defined(_WIN32)
    closesocket(sock);
    WSACleanup();
#else
    close(sock);
#endif

    const auto body_pos = response.find("\r\n\r\n");
    if (body_pos == std::string::npos)
        fail("HTTP response missing header/body separator");
    return response.substr(body_pos + 4);
}

std::optional<int> reserve_loopback_port()
{
#if defined(_WIN32)
    WSADATA wsa_data{};
    if (WSAStartup(MAKEWORD(2, 2), &wsa_data) != 0)
        fail("WSAStartup failed while reserving test port");
#endif

    const auto sock = socket(AF_INET, SOCK_STREAM, 0);
#if defined(_WIN32)
    if (sock == INVALID_SOCKET)
        fail("socket failed while reserving test port");
#else
    if (sock < 0)
        fail("socket failed while reserving test port");
#endif

    sockaddr_in addr{};
    addr.sin_family      = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    addr.sin_port        = 0;
    if (bind(sock, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) != 0) {
#if defined(_WIN32)
        closesocket(sock);
        WSACleanup();
#else
        close(sock);
#endif
        return std::nullopt;
    }

#if defined(_WIN32)
    int len = sizeof(addr);
#else
    socklen_t len = sizeof(addr);
#endif
    if (getsockname(sock, reinterpret_cast<sockaddr*>(&addr), &len) != 0) {
#if defined(_WIN32)
        closesocket(sock);
        WSACleanup();
#else
        close(sock);
#endif
        fail("getsockname failed while reserving test port");
    }

    const int port = ntohs(addr.sin_port);
#if defined(_WIN32)
    closesocket(sock);
    WSACleanup();
#else
    close(sock);
#endif
    return port;
}

// DbgEng runs every `;`-separated segment, so the resume guard has to judge
// each one. Matching the whole command let "r; g" and "g;" reach the engine and
// resume a target the caller believed was still stopped.
void test_resume_guard_covers_compound_commands()
{
    EngineSession   engine({}, make_stub_debug_engine);
    HelperApi       api(engine);
    RouteDispatcher dispatcher(api);

    expect(std::holds_alternative<Status>(api.attach()),
           "attach should succeed");
    expect(std::holds_alternative<Status>(
               api.target_interrupt(TimeoutRequest{1000})),
           "interrupt should succeed");

    for (const auto* resuming :
         {"g", "g;", "r; g", ".echo probe; g", "k; gc", "u; q", "G;"}) {
        const auto body = std::string(R"({"command":")") + resuming +
                          R"(","timeout_ms":1000})";
        expect_contains(route_body(dispatcher, "POST", kRouteCommand, body),
                        "\"code\":\"COMMAND_REJECTED\"",
                        std::string("resume-like command was not rejected: ") +
                            resuming);
    }
    for (const auto* ordinary :
         {"r", "lm", "r rip; k", "dt nt!_EPROCESS", "!analyze -v; k"}) {
        const auto body = std::string(R"({"command":")") + ordinary +
                          R"(","timeout_ms":1000})";
        const auto out = route_body(dispatcher, "POST", kRouteCommand, body);
        expect(out.find("COMMAND_REJECTED") == std::string::npos,
               std::string("ordinary command was rejected as resume-like: ") +
                   ordinary);
    }
}

// Regressions for the pure break-in classifier. The live failure this exists to
// prevent is the fourth case: a real bugcheck whose ReadBugCheckData had not
// yet been populated was read as an ordinary spontaneous boot break and
// continued.
void test_break_in_classification()
{
    // An ordinary spontaneous boot break: no bugcheck data, and rcx holds
    // whatever the breaking code had there.
    expect(classify_break_in(BreakInEvidence{false, std::nullopt}) ==
               BreakInClass::Ordinary,
           "no evidence at all must classify as an ordinary break");
    expect(classify_break_in(
               BreakInEvidence{false, std::optional<std::uint64_t>{0}}) ==
               BreakInClass::Ordinary,
           "a zero break status is not a bugcheck");
    expect(classify_break_in(
               BreakInEvidence{false, std::optional<std::uint64_t>{1}}) ==
               BreakInClass::Ordinary,
           "an unrelated break status is not a bugcheck");
    expect(!is_bugcheck_class(BreakInClass::Ordinary),
           "an ordinary break is not a bugcheck");

    // Pre-dump bugcheck break, with and without bugcheck data: resumable.
    for (const bool data_available : {false, true}) {
        const auto klass = classify_break_in(BreakInEvidence{
            data_available,
            std::optional<std::uint64_t>{kDbgStatusBugCheckFirst}});
        expect(klass == BreakInClass::BugcheckFirst,
               "DBG_STATUS_BUGCHECK_FIRST must classify as bugcheck-first");
        expect(is_bugcheck_class(klass),
               "bugcheck-first must be delivered as a bugcheck");
        expect(!is_parked_bugcheck_class(klass),
               "bugcheck-first must stay resumable");
    }

    // Post-dump bugcheck break: parked, whatever the bugcheck data reads.
    for (const bool data_available : {false, true}) {
        const auto klass = classify_break_in(BreakInEvidence{
            data_available,
            std::optional<std::uint64_t>{kDbgStatusBugCheckSecond}});
        expect(klass == BreakInClass::BugcheckSecond,
               "DBG_STATUS_BUGCHECK_SECOND must classify as bugcheck-second");
        expect(is_bugcheck_class(klass),
               "bugcheck-second must be delivered as a bugcheck");
        expect(is_parked_bugcheck_class(klass),
               "bugcheck-second must be reported parked");
    }

    // Missing register data with bugcheck data present: still a bugcheck, phase
    // unknown, and therefore not parked; a resume is still worth attempting.
    const auto unreadable =
        classify_break_in(BreakInEvidence{true, std::nullopt});
    expect(
        unreadable == BreakInClass::BugcheckUnknownPhase,
        "bugcheck data without a readable break status must stay a bugcheck");
    expect(is_bugcheck_class(unreadable),
           "an unknown-phase bugcheck is still a bugcheck");
    expect(!is_parked_bugcheck_class(unreadable),
           "an unknown-phase bugcheck must not be reported parked");

    // Conflicting/late evidence: bugcheck data is momentarily empty while the
    // kernel enters the bugcheck, but rcx already names the phase. The break
    // status wins, which is what stops the break being auto-continued.
    expect(classify_break_in(BreakInEvidence{
               false, std::optional<std::uint64_t>{kDbgStatusBugCheckFirst}}) ==
               BreakInClass::BugcheckFirst,
           "an empty ReadBugCheckData must not override a bugcheck-first break "
           "status");
    expect(
        classify_break_in(BreakInEvidence{
            false, std::optional<std::uint64_t>{kDbgStatusBugCheckSecond}}) ==
            BreakInClass::BugcheckSecond,
        "an empty ReadBugCheckData must not override a bugcheck-second break "
        "status");
    // And a bugcheck data read that arrives with an unrelated rcx does not
    // demote the stop either.
    expect(classify_break_in(
               BreakInEvidence{true, std::optional<std::uint64_t>{0x1234}}) ==
               BreakInClass::BugcheckUnknownPhase,
           "bugcheck data with an unrelated break status must stay a bugcheck");

    expect(std::string(break_in_class_name(BreakInClass::BugcheckSecond)) ==
               "bugcheck-second",
           "class names are used in helper logs and must stay stable");
}

void test_stub_session_lifecycle_and_dispatcher()
{
    EngineSession   engine({}, make_stub_debug_engine);
    HelperApi       api(engine);
    RouteDispatcher dispatcher(api);

    auto start = api.attach();
    expect(std::holds_alternative<Status>(start), "attach should succeed");
    expect(std::get<Status>(start).target_state == TargetState::Running,
           "target should start running in stub backend");

    const auto cmd_while_running =
        route_body(dispatcher, "POST", kRouteCommand,
                   R"({"command":"r","timeout_ms":1000})");
    expect_contains(cmd_while_running, "\"code\":\"TARGET_NOT_STOPPED\"",
                    "command while running should fail");

    auto interrupt = api.target_interrupt(TimeoutRequest{1000});
    expect(std::holds_alternative<Status>(interrupt),
           "interrupt should succeed");
    expect(std::get<Status>(interrupt).target_state == TargetState::Stopped,
           "interrupt should stop target");

    auto status = api.target_status();
    expect(std::holds_alternative<Status>(status),
           "target_status should succeed");
    expect(std::get<Status>(status).target_state == TargetState::Stopped,
           "status should report stopped target");
    expect(std::get<Status>(status).last_stop_reason == "interrupt",
           "status should preserve stop reason");
    expect(std::get<Status>(status).last_event == "stub interrupt stop",
           "status should preserve stop event");

    const auto cmd_ok = route_body(dispatcher, "POST", kRouteCommand,
                                   R"({"command":"r","timeout_ms":1000})");
    expect_contains(cmd_ok, "TODO: DbgEng Execute: r",
                    "command while stopped should succeed");

    const auto step_bad = route_body(dispatcher, "POST", kRouteStep,
                                     R"({"command":"g","timeout_ms":1000})");
    expect_contains(step_bad, "\"code\":\"COMMAND_REJECTED\"",
                    "invalid step should be rejected");

    const auto step_ok = route_body(dispatcher, "POST", kRouteStep,
                                    R"({"command":"t","timeout_ms":1000})");
    expect_contains(step_ok, "TODO: DbgEng Step: t",
                    "step should succeed while stopped");

    auto resume = api.target_resume(TimeoutRequest{1000});
    expect(std::holds_alternative<Status>(resume), "resume should succeed");
    expect(std::get<Status>(resume).target_state == TargetState::Running,
           "resume should run target");
    expect(std::get<Status>(resume).last_stop_reason.empty(),
           "resume should clear stop reason");

    const auto invalid_json =
        dispatcher.dispatch("POST", kRouteCommand, R"({"timeout_ms":1000})");
    expect(invalid_json.status == 400,
           "missing command field should be invalid JSON for prototype parser");
    expect_contains(invalid_json.body, "\"code\":\"INVALID_JSON\"",
                    "invalid json error code should be returned");

    auto stop = api.detach();
    expect(std::holds_alternative<Status>(stop), "detach should succeed");
}

void test_fake_engine_bugcheck_timeout()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine({}, make_fake_engine_factory(state));
    HelperApi     api(engine);

    expect(std::holds_alternative<Status>(api.attach()),
           "fake attach should succeed");
    expect(std::holds_alternative<Status>(
               api.target_interrupt(TimeoutRequest{1000})),
           "fake interrupt should succeed");

    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->execute_timeout = true;
        state->execute_event   = DebugEvent{"bugcheck", "BugCheck 0x7e"};
        state->execute_output  = "bugcheck output\n";
    }
    auto exec = api.command(CommandRequest{"!analyze -v", 1000});
    expect(std::holds_alternative<CommandResult>(exec),
           "fake command should succeed");
    expect(std::get<CommandResult>(exec).timed_out,
           "fake command should report timeout");
    expect_contains(std::get<CommandResult>(exec).output, "bugcheck output",
                    "fake command output should propagate");

    auto status = api.target_status();
    expect(std::holds_alternative<Status>(status),
           "fake target_status should succeed");
    expect(std::get<Status>(status).last_stop_reason == "bugcheck",
           "bugcheck reason should be preserved");
    expect(std::get<Status>(status).last_event == "BugCheck 0x7e",
           "bugcheck event should be preserved");
}

void test_target_status_uses_cached_snapshot()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine({}, make_fake_engine_factory(state));
    HelperApi     api(engine);

    expect(std::holds_alternative<Status>(api.attach()),
           "fake attach should succeed");
    int queries_after_start = 0;
    {
        std::lock_guard<std::mutex> lock(state->mu);
        queries_after_start  = state->query_count;
        state->session_state = SessionState::Disconnected;
        state->exec_status   = ExecutionStatus::NoDebuggee;
        state->last_event    = DebugEvent{"disconnect", "waiting to reconnect"};
    }
    auto status = api.target_status();
    expect(std::holds_alternative<Status>(status),
           "cached target_status should succeed");
    expect(std::get<Status>(status).target_state == TargetState::Running,
           "target_status should return the cached target state");
    {
        std::lock_guard<std::mutex> lock(state->mu);
        expect(state->query_count == queries_after_start,
               "target_status should not query the debug engine");
    }
}

void test_fake_engine_query_failure_marks_session_failed()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine({}, make_fake_engine_factory(state));
    HelperApi     api(engine);

    expect(std::holds_alternative<Status>(api.attach()),
           "fake attach should succeed");
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->fail_query         = true;
        state->fail_query_message = "simulated query failure";
    }
    auto failed = api.target_interrupt(TimeoutRequest{1000});
    expect(std::holds_alternative<Status>(failed),
           "failed refresh should still return status snapshot");
    expect(std::get<Status>(failed).session_state == SessionState::Failed,
           "query failure should mark session failed");
    expect_contains(std::get<Status>(failed).last_event,
                    "simulated query failure",
                    "query failure should surface last event");
}

void test_fake_engine_reset_restarts_session()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine({}, make_fake_engine_factory(state));
    HelperApi     api(engine);

    expect(std::holds_alternative<Status>(api.attach()),
           "attach should succeed");
    expect(std::holds_alternative<Status>(api.reset()), "reset should succeed");

    std::lock_guard<std::mutex> lock(state->mu);
    expect(state->attach_count >= 2,
           "attach should have happened for start + reset");
    expect(state->detach_count >= 1, "detach should have happened for reset");
}

void test_detach_clears_stale_stop_reason()
{
    EngineSession engine({}, make_stub_debug_engine);
    HelperApi     api(engine);

    expect(std::holds_alternative<Status>(api.attach()),
           "attach should succeed");
    expect(std::holds_alternative<Status>(
               api.target_interrupt(TimeoutRequest{1000})),
           "interrupt should succeed");
    auto stopped = api.detach();
    expect(std::holds_alternative<Status>(stopped), "detach should succeed");
    expect(std::get<Status>(stopped).session_state == SessionState::Detached,
           "detach should set session detached");
    expect(std::get<Status>(stopped).target_state == TargetState::Unknown,
           "detach should set unknown target");
    expect(std::get<Status>(stopped).last_stop_reason.empty(),
           "detach should clear stale stop reason");
}

void test_fake_engine_failure_surfaces_on_operations()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine({}, make_fake_engine_factory(state));
    HelperApi     api(engine);

    expect(std::holds_alternative<Status>(api.attach()),
           "attach should succeed");
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->fail_interrupt         = true;
        state->fail_interrupt_message = "simulated interrupt failure";
    }
    auto interrupt = api.target_interrupt(TimeoutRequest{1000});
    expect(std::holds_alternative<ApiError>(interrupt),
           "interrupt should surface fake failure");
    expect_contains(std::get<ApiError>(interrupt).message,
                    "simulated interrupt failure",
                    "interrupt failure message should surface");
}

void test_unresponsive_interrupt_latches_until_real_event()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine({}, make_fake_engine_factory(state));
    HelperApi     api(engine);

    expect(std::holds_alternative<Status>(api.attach()),
           "attach should succeed");
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->fail_interrupt         = true;
        state->fail_interrupt_kind    = EngineErrorKind::TargetUnresponsive;
        state->fail_interrupt_message = "timed out waiting for target to stop "
                                        "after break-in (accessible=no)";
    }
    auto interrupt = api.target_interrupt(TimeoutRequest{1000});
    expect(std::holds_alternative<ApiError>(interrupt),
           "unresponsive interrupt should surface an error");
    expect(std::get<ApiError>(interrupt).code == kErrTargetUnresponsive,
           "unresponsive interrupt should map to TARGET_UNRESPONSIVE");

    auto status = api.target_status();
    expect(std::holds_alternative<Status>(status),
           "target_status should succeed");
    expect(std::get<Status>(status).target_state == TargetState::Unresponsive,
           "failed break-in should demote target_state to unresponsive");

    // A bookkeeping refresh reads GO from the engine; it must not lift the
    // latch back to "running" (attach on a started session refreshes).
    auto refreshed = api.attach();
    expect(std::holds_alternative<Status>(refreshed),
           "idempotent attach should succeed");
    expect(std::get<Status>(refreshed).target_state ==
               TargetState::Unresponsive,
           "execution-status refresh must not clear the unresponsive latch");

    // A delivered stop event (successful break-in) clears the latch.
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->fail_interrupt = false;
    }
    auto recovered = api.target_interrupt(TimeoutRequest{1000});
    expect(std::holds_alternative<Status>(recovered),
           "recovered interrupt should succeed");
    expect(std::get<Status>(recovered).target_state == TargetState::Stopped,
           "a delivered stop event should clear unresponsive to stopped");
}

// A resume rejected by the engine as TargetUnresponsive (the Windows engine
// does this at a parked post-dump bugcheck break) must surface as 409 /
// TARGET_UNRESPONSIVE while the cached state keeps reporting the stop: the
// target still answers on the transport, it just can never run again.
void test_parked_bugcheck_resume_maps_target_unresponsive()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine({}, make_fake_engine_factory(state));
    HelperApi     api(engine);

    expect(std::holds_alternative<Status>(api.attach()),
           "attach should succeed");
    expect(std::holds_alternative<Status>(
               api.target_interrupt(TimeoutRequest{1000})),
           "interrupt should succeed");
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->last_event = DebugEvent{
            "bugcheck",
            "BugCheck 0xd1 — dump complete; target parked until power-cycle",
            true};
        state->fail_resume         = true;
        state->fail_resume_kind    = EngineErrorKind::TargetUnresponsive;
        state->fail_resume_message = "bugcheck dump complete; target is parked "
                                     "at the post-bugcheck break";
    }

    auto resume = api.target_resume(TimeoutRequest{1000});
    expect(std::holds_alternative<ApiError>(resume),
           "parked resume should surface an error");
    expect(std::get<ApiError>(resume).code == kErrTargetUnresponsive,
           "parked resume should map to TARGET_UNRESPONSIVE");
    expect_contains(std::get<ApiError>(resume).message, "parked",
                    "parked resume message should explain the state");

    auto status = api.target_status();
    expect(std::holds_alternative<Status>(status),
           "target_status should succeed");
    expect(std::get<Status>(status).target_state == TargetState::Stopped,
           "a rejected parked resume must keep reporting the delivered stop");
}

void test_scripted_engine_sequence()
{
    auto state = std::make_shared<ScriptedEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        ScriptedAction              attach{};
        attach.method               = ScriptMethod::Attach;
        attach.emit_session_event   = true;
        attach.session_state        = SessionState::Attached;
        attach.session_event        = "script attach";
        attach.emit_execution_event = true;
        attach.execution_status     = ExecutionStatus::Go;
        attach.execution_event      = "script running";

        ScriptedAction interrupt{};
        interrupt.method               = ScriptMethod::Interrupt;
        interrupt.emit_execution_event = true;
        interrupt.execution_status     = ExecutionStatus::Break;
        interrupt.execution_event      = "script breakpoint";
        interrupt.emit_stop_event      = true;
        interrupt.stop_event = DebugEvent{"breakpoint", "scripted breakpoint"};

        ScriptedAction query_break_1{};
        query_break_1.method           = ScriptMethod::Query;
        query_break_1.execution_status = ExecutionStatus::Break;

        ScriptedAction execute{};
        execute.method               = ScriptMethod::Execute;
        execute.output               = "script execute output\n";
        execute.timed_out            = true;
        execute.emit_execution_event = true;
        execute.execution_status     = ExecutionStatus::Break;
        execute.execution_event      = "script bugcheck";
        execute.emit_stop_event      = true;
        execute.stop_event = DebugEvent{"bugcheck", "scripted bugcheck"};

        ScriptedAction query_break_2{};
        query_break_2.method           = ScriptMethod::Query;
        query_break_2.execution_status = ExecutionStatus::Break;

        ScriptedAction resume{};
        resume.method               = ScriptMethod::Resume;
        resume.emit_execution_event = true;
        resume.execution_status     = ExecutionStatus::Go;
        resume.execution_event      = "script resumed";

        ScriptedAction query_go{};
        query_go.method           = ScriptMethod::Query;
        query_go.execution_status = ExecutionStatus::Go;

        // detach on a running target delivers a break-in before
        // detaching (EndSession's EXIT wake alone is unreliable over KDNET).
        ScriptedAction stop_break{};
        stop_break.method               = ScriptMethod::Interrupt;
        stop_break.emit_execution_event = true;
        stop_break.execution_status     = ExecutionStatus::Break;
        stop_break.execution_event      = "script stop break-in";
        stop_break.emit_stop_event      = true;
        stop_break.stop_event =
            DebugEvent{"interrupt", "scripted stop break-in"};

        ScriptedAction query_break_3{};
        query_break_3.method           = ScriptMethod::Query;
        query_break_3.execution_status = ExecutionStatus::Break;

        ScriptedAction detach{};
        detach.method               = ScriptMethod::Detach;
        detach.emit_session_event   = true;
        detach.session_state        = SessionState::Detached;
        detach.session_event        = "script detach";
        detach.emit_execution_event = true;
        detach.execution_status     = ExecutionStatus::NoDebuggee;
        detach.execution_event      = "script detached";

        state->actions = {attach,        interrupt, query_break_1, execute,
                          query_break_2, resume,    query_go,      stop_break,
                          query_break_3, detach};
    }

    EngineSession engine({}, make_scripted_engine_factory(state));
    HelperApi     api(engine);

    expect(std::holds_alternative<Status>(api.attach()),
           "scripted attach should succeed");
    auto interrupt = api.target_interrupt(TimeoutRequest{1000});
    expect(std::holds_alternative<Status>(interrupt),
           "scripted interrupt should succeed");
    expect(std::get<Status>(interrupt).last_stop_reason == "breakpoint",
           "scripted interrupt should surface breakpoint");

    auto exec = api.command(CommandRequest{"!analyze -v", 1000});
    expect(std::holds_alternative<CommandResult>(exec),
           "scripted execute should succeed");
    expect(std::get<CommandResult>(exec).timed_out,
           "scripted execute should report timeout");
    auto stopped = api.target_status();
    expect(std::holds_alternative<Status>(stopped),
           "scripted stopped status should succeed");
    expect(std::get<Status>(stopped).last_stop_reason == "bugcheck",
           "scripted stopped status should surface bugcheck");
    expect(std::get<Status>(stopped).last_event == "scripted bugcheck",
           "scripted stopped status should preserve bugcheck event");

    auto resume = api.target_resume(TimeoutRequest{1000});
    expect(std::holds_alternative<Status>(resume),
           "scripted resume should succeed");
    expect(std::get<Status>(resume).target_state == TargetState::Running,
           "scripted resume should run target");

    auto cached_running = api.target_status();
    expect(std::holds_alternative<Status>(cached_running),
           "scripted cached running status should succeed");
    expect(std::get<Status>(cached_running).target_state ==
               TargetState::Running,
           "target_status should return cached state instead of consuming a "
           "scripted query");

    auto stop = api.detach();
    expect(std::holds_alternative<Status>(stop),
           "scripted detach should succeed");

    std::lock_guard<std::mutex> lock(state->mu);
    expect(state->attach_count == 1,
           "scripted engine attach count should be 1");
    expect(state->interrupt_count == 2,
           "scripted engine interrupt count should be 2 (one user, one "
           "stop-path break-in)");
    expect(state->execute_count == 1,
           "scripted engine execute count should be 1");
    expect(state->resume_count == 1,
           "scripted engine resume count should be 1");
    expect(state->detach_count == 1,
           "scripted engine detach count should be 1");
}

void test_scripted_reconnect_recovery_sequence()
{
    auto state = std::make_shared<ScriptedEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        ScriptedAction              attach{};
        attach.method               = ScriptMethod::Attach;
        attach.emit_session_event   = true;
        attach.session_state        = SessionState::Attached;
        attach.session_event        = "script attach";
        attach.emit_execution_event = true;
        attach.execution_status     = ExecutionStatus::Go;
        attach.execution_event      = "script running";

        ScriptedAction query_disconnected{};
        query_disconnected.method             = ScriptMethod::Query;
        query_disconnected.emit_session_event = true;
        query_disconnected.session_state      = SessionState::Disconnected;
        query_disconnected.session_event      = "waiting to reconnect";
        query_disconnected.execution_status   = ExecutionStatus::NoDebuggee;

        ScriptedAction interrupt_boot_break{};
        interrupt_boot_break.method               = ScriptMethod::Interrupt;
        interrupt_boot_break.emit_session_event   = true;
        interrupt_boot_break.session_state        = SessionState::Attached;
        interrupt_boot_break.session_event        = "reconnected";
        interrupt_boot_break.emit_execution_event = true;
        interrupt_boot_break.execution_status     = ExecutionStatus::Break;
        interrupt_boot_break.execution_event      = "boot breakpoint";
        interrupt_boot_break.emit_stop_event      = true;
        interrupt_boot_break.stop_event =
            DebugEvent{"breakpoint", "boot breakpoint"};

        ScriptedAction query_break{};
        query_break.method           = ScriptMethod::Query;
        query_break.execution_status = ExecutionStatus::Break;

        ScriptedAction resume{};
        resume.method               = ScriptMethod::Resume;
        resume.emit_execution_event = true;
        resume.execution_status     = ExecutionStatus::Go;
        resume.execution_event      = "boot resumed";

        ScriptedAction query_running{};
        query_running.method           = ScriptMethod::Query;
        query_running.execution_status = ExecutionStatus::Go;

        ScriptedAction detach{};
        detach.method               = ScriptMethod::Detach;
        detach.emit_session_event   = true;
        detach.session_state        = SessionState::Detached;
        detach.session_event        = "script detach";
        detach.emit_execution_event = true;
        detach.execution_status     = ExecutionStatus::NoDebuggee;

        state->actions = {attach,
                          query_disconnected,
                          interrupt_boot_break,
                          query_break,
                          resume,
                          query_running,
                          detach};
    }

    EngineSession engine({}, make_scripted_engine_factory(state));
    HelperApi     api(engine);
    expect(std::holds_alternative<Status>(api.attach()),
           "scripted reconnect attach should succeed");

    auto disconnected = api.target_status();
    expect(std::holds_alternative<Status>(disconnected),
           "disconnected status should succeed");
    expect(std::get<Status>(disconnected).target_state == TargetState::Unknown,
           "disconnected target should be unknown");

    auto boot_break = api.target_interrupt(TimeoutRequest{1000});
    expect(std::holds_alternative<Status>(boot_break),
           "boot breakpoint interrupt should succeed");
    expect(std::get<Status>(boot_break).target_state == TargetState::Stopped,
           "boot breakpoint should stop target");
    expect(std::get<Status>(boot_break).last_stop_reason == "breakpoint",
           "boot breakpoint reason should be preserved");
    expect(std::get<Status>(boot_break).last_event == "boot breakpoint",
           "boot breakpoint event should be preserved");

    auto resumed = api.target_resume(TimeoutRequest{1000});
    expect(std::holds_alternative<Status>(resumed),
           "resume after reconnect should succeed");
    expect(std::get<Status>(resumed).target_state == TargetState::Running,
           "resume after reconnect should run target");

    auto running = api.target_status();
    expect(std::holds_alternative<Status>(running),
           "running status should succeed");
    expect(std::get<Status>(running).target_state == TargetState::Running,
           "target should be running after reconnect recovery");

    expect(std::holds_alternative<Status>(api.detach()),
           "scripted reconnect detach should succeed");
}

void test_scripted_failure_then_reset_recovery()
{
    auto state = std::make_shared<ScriptedEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        ScriptedAction              attach_one{};
        attach_one.method               = ScriptMethod::Attach;
        attach_one.emit_session_event   = true;
        attach_one.session_state        = SessionState::Attached;
        attach_one.emit_execution_event = true;
        attach_one.execution_status     = ExecutionStatus::Go;
        attach_one.execution_event      = "first attach running";

        ScriptedAction failing_query{};
        failing_query.method        = ScriptMethod::Query;
        failing_query.has_error     = true;
        failing_query.error_kind    = EngineErrorKind::Generic;
        failing_query.error_message = "transport died";

        ScriptedAction interrupt_probe{};
        interrupt_probe.method               = ScriptMethod::Interrupt;
        interrupt_probe.emit_execution_event = true;
        interrupt_probe.execution_status     = ExecutionStatus::Break;
        interrupt_probe.execution_event      = "probe break";
        interrupt_probe.emit_stop_event      = true;
        interrupt_probe.stop_event = DebugEvent{"interrupt", "probe break"};

        ScriptedAction detach_reset{};
        detach_reset.method               = ScriptMethod::Detach;
        detach_reset.emit_session_event   = true;
        detach_reset.session_state        = SessionState::Detached;
        detach_reset.emit_execution_event = true;
        detach_reset.execution_status     = ExecutionStatus::NoDebuggee;

        ScriptedAction attach_two{};
        attach_two.method               = ScriptMethod::Attach;
        attach_two.emit_session_event   = true;
        attach_two.session_state        = SessionState::Attached;
        attach_two.emit_execution_event = true;
        attach_two.execution_status     = ExecutionStatus::Break;
        attach_two.execution_event      = "recovered attach";
        attach_two.emit_stop_event      = true;
        attach_two.stop_event = DebugEvent{"breakpoint", "recovered break"};

        ScriptedAction query_break{};
        query_break.method           = ScriptMethod::Query;
        query_break.execution_status = ExecutionStatus::Break;

        ScriptedAction detach_force{};
        detach_force.method               = ScriptMethod::Detach;
        detach_force.emit_session_event   = true;
        detach_force.session_state        = SessionState::Detached;
        detach_force.emit_execution_event = true;
        detach_force.execution_status     = ExecutionStatus::NoDebuggee;

        ScriptedAction attach_three{};
        attach_three.method               = ScriptMethod::Attach;
        attach_three.emit_session_event   = true;
        attach_three.session_state        = SessionState::Attached;
        attach_three.emit_execution_event = true;
        attach_three.execution_status     = ExecutionStatus::Go;
        attach_three.execution_event      = "second reset running";

        ScriptedAction query_go{};
        query_go.method           = ScriptMethod::Query;
        query_go.execution_status = ExecutionStatus::Go;

        ScriptedAction detach_final{};
        detach_final.method               = ScriptMethod::Detach;
        detach_final.emit_session_event   = true;
        detach_final.session_state        = SessionState::Detached;
        detach_final.emit_execution_event = true;
        detach_final.execution_status     = ExecutionStatus::NoDebuggee;

        state->actions = {attach_one,   interrupt_probe, failing_query,
                          detach_reset, attach_two,      query_break,
                          detach_force, attach_three,    query_go,
                          detach_final};
    }

    EngineSession engine({}, make_scripted_engine_factory(state));
    HelperApi     api(engine);
    expect(std::holds_alternative<Status>(api.attach()),
           "scripted failure attach should succeed");

    auto failed = api.target_interrupt(TimeoutRequest{1000});
    expect(std::holds_alternative<Status>(failed),
           "failed operation refresh should return snapshot");
    expect(std::get<Status>(failed).session_state == SessionState::Failed,
           "query failure should mark session failed");
    expect_contains(std::get<Status>(failed).last_event, "transport died",
                    "failure event should be preserved");

    auto reset = api.reset();
    expect(std::holds_alternative<Status>(reset),
           "reset should recover session");
    expect(std::get<Status>(reset).target_state == TargetState::Stopped,
           "reset should leave scripted recovered break stopped");
    expect(std::get<Status>(reset).last_event == "recovered break",
           "reset should surface recovered break event");

    auto second_reset = api.reset();
    expect(std::holds_alternative<Status>(second_reset),
           "second reset should recover session again");
    expect(std::get<Status>(second_reset).target_state == TargetState::Running,
           "second reset should restore running target");

    expect(std::holds_alternative<Status>(api.detach()),
           "scripted failure detach should succeed");
}

void test_starting_session_rejects_control_operations_without_worker_queueing()
{
    auto state = std::make_shared<ScriptedEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        ScriptedAction              attach{};
        attach.method               = ScriptMethod::Attach;
        attach.emit_session_event   = true;
        attach.session_state        = SessionState::Starting;
        attach.session_event        = "acquisition in progress";
        attach.emit_execution_event = true;
        attach.execution_status     = ExecutionStatus::Go;
        attach.execution_event      = "waiting for acquisition";

        ScriptedAction query{};
        query.method           = ScriptMethod::Query;
        query.execution_status = ExecutionStatus::Go;

        state->actions = {attach, query};
    }

    EngineSession engine({}, make_scripted_engine_factory(state));
    HelperApi     api(engine);

    auto start = api.attach();
    expect(std::holds_alternative<Status>(start),
           "starting attach should return a status snapshot");
    expect(std::get<Status>(start).session_state == SessionState::Starting,
           "session should remain starting until acquisition completes");
    expect(std::get<Status>(start).target_state == TargetState::Unknown,
           "starting session should not advertise a target execution state");

    auto resume = api.target_resume(TimeoutRequest{1000});
    expect(std::holds_alternative<ApiError>(resume),
           "resume should fail while acquisition is starting");
    expect(std::get<ApiError>(resume).code == kErrSessionNotReady,
           "resume should return SESSION_NOT_READY");

    auto interrupt = api.target_interrupt(TimeoutRequest{1000});
    expect(std::holds_alternative<ApiError>(interrupt),
           "interrupt should fail while acquisition is starting");
    expect(std::get<ApiError>(interrupt).code == kErrSessionNotReady,
           "interrupt should return SESSION_NOT_READY");

    auto command = api.command(CommandRequest{"r", 1000});
    expect(std::holds_alternative<ApiError>(command),
           "command should fail while acquisition is starting");
    expect(std::get<ApiError>(command).code == kErrSessionNotReady,
           "command should return SESSION_NOT_READY");

    std::lock_guard<std::mutex> lock(state->mu);
    expect(state->resume_count == 0,
           "resume should not queue to engine while session is starting");
    expect(state->interrupt_count == 0,
           "interrupt should not queue to engine while session is starting");
    expect(state->execute_count == 0,
           "command should not queue to engine while session is starting");
}

void test_wedged_worker_bounds_and_skips_stale_tasks()
{
    auto                 state = std::make_shared<FakeEngineState>();
    EngineSessionOptions options;
    options.command_timeout     = std::chrono::milliseconds(50);
    options.worker_bound_margin = std::chrono::milliseconds(300);
    EngineSession engine(options, make_fake_engine_factory(state));

    expect(std::holds_alternative<Status>(engine.start_session()),
           "fake attach should succeed");
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->resume_delay = std::chrono::milliseconds(2000);
    }

    // A second resume issued while the first still blocks the worker: it
    // queues, its caller gives up at the bound, and the abandoned task must
    // be skipped when the worker finally drains the queue.
    std::thread second([&engine]() {
        std::this_thread::sleep_for(std::chrono::milliseconds(100));
        (void)engine.resume(std::chrono::milliseconds(50));
    });

    const auto first = engine.resume(std::chrono::milliseconds(50));
    second.join();
    expect(std::holds_alternative<EngineError>(first),
           "wedged resume should fail bounded instead of hanging");
    expect_contains(std::get<EngineError>(first).message, "did not respond",
                    "bounded failure should say the worker is unresponsive");
    expect(engine.status().session_state == SessionState::Failed,
           "a wedge should mark the cached session failed");

    const auto gated =
        engine.execute_command("r rip", std::chrono::milliseconds(50));
    expect(std::holds_alternative<EngineError>(gated),
           "operations after a wedge should fail fast");
    expect(std::get<EngineError>(gated).kind ==
               EngineErrorKind::WorkerUnresponsive,
           "post-wedge operations should retain the worker failure");

    // Let the worker finish the in-flight resume and drain the queue: the
    // started task completes, the abandoned queued one is skipped.
    std::this_thread::sleep_for(std::chrono::milliseconds(2400));
    expect(engine.status().session_state == SessionState::Failed &&
               engine.status().target_state == TargetState::Unknown,
           "late completion must not overwrite failed/unknown state");
    std::lock_guard<std::mutex> lock(state->mu);
    expect(state->resume_count == 1, "the abandoned queued resume must be "
                                     "skipped; only the started one completes");
}

void test_inner_worker_unresponsive_is_sticky_and_unknown()
{
    auto state = std::make_shared<FakeEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->fail_execute      = true;
        state->fail_execute_kind = EngineErrorKind::WorkerUnresponsive;
        state->fail_execute_message =
            "inner engine worker expired while running .reload /f";
    }
    EngineSession engine({}, make_fake_engine_factory(state));
    HelperApi     api(engine);
    expect(std::holds_alternative<Status>(api.attach()),
           "inner worker test attach should succeed");
    // Put the fake target at a stop so /command reaches the injected engine
    // error instead of the target-state gate.
    expect(std::holds_alternative<Status>(
               api.target_interrupt(TimeoutRequest{1000})),
           "inner worker test interrupt should stop target");

    const auto failed = api.command(CommandRequest{".reload /f", 2000});
    expect(std::holds_alternative<ApiError>(failed),
           "inner worker expiry should return an API error");
    const auto& error = std::get<ApiError>(failed);
    expect(error.http_status == 409 && error.code == kErrWorkerUnresponsive,
           "inner worker expiry should map to WORKER_UNRESPONSIVE");

    auto& sink = static_cast<DebugEventSink&>(engine);
    sink.on_session_state(SessionState::Attached, "late attach");
    sink.on_execution_status(ExecutionStatus::Go, "late execution status");
    sink.on_stop_event(DebugEvent{"breakpoint", "late stop"});
    const auto poisoned = engine.status();
    expect(poisoned.session_state == SessionState::Failed,
           "inner worker expiry should fail the session");
    expect(poisoned.target_state == TargetState::Unknown,
           "inner worker expiry should make target state unknown");
    expect_contains(poisoned.last_event, "inner engine worker expired",
                    "first worker failure should be preserved");

    const auto later = api.target_resume(TimeoutRequest{1000});
    expect(std::holds_alternative<ApiError>(later),
           "controls after worker expiry should fail fast");
    expect(std::get<ApiError>(later).code == kErrWorkerUnresponsive,
           "controls after worker expiry should retain WORKER_UNRESPONSIVE");
    const auto after_late = engine.status();
    expect(after_late.session_state == SessionState::Failed &&
               after_late.target_state == TargetState::Unknown,
           "late callbacks must not make a poisoned session healthy");
    expect_contains(after_late.last_event, "inner engine worker expired",
                    "late callbacks must not overwrite failure");
}

void test_worker_unresponsive_command_route_is_distinct_from_timeout()
{
    auto state = std::make_shared<FakeEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->fail_execute         = true;
        state->fail_execute_kind    = EngineErrorKind::WorkerUnresponsive;
        state->fail_execute_message = "worker bound expired";
    }
    EngineSession   engine({}, make_fake_engine_factory(state));
    HelperApi       api(engine);
    RouteDispatcher dispatcher(api);
    expect(std::holds_alternative<Status>(api.attach()),
           "route worker test attach should succeed");
    expect(std::holds_alternative<Status>(
               api.target_interrupt(TimeoutRequest{1000})),
           "route worker test interrupt should stop target");
    const auto response = dispatcher.dispatch(
        "POST", kRouteCommand, R"({"command":".reload /f","timeout_ms":2000})");
    expect(response.status == 409, "worker route should return HTTP 409");
    expect_contains(response.body, "WORKER_UNRESPONSIVE",
                    "worker route should expose typed error");
    expect(response.body.find("timed_out") == std::string::npos,
           "worker route must not claim normal timed_out command completion");
}

// Reachability is reported separately from attachment. A non-breaking attach
// leaves the engine reading GO without a single packet having reached the
// target, so "attached/running" alone must never be presented as wire-verified
// execution; that is how a crash gets launched at an unreachable debuggee.
void test_attach_alone_is_not_wire_reachable()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine(EngineSessionOptions{},
                         make_fake_engine_factory(state));
    HelperApi     api(engine);

    auto start = api.attach(); // verify_timeout defaults to 0: no probe at all
    expect(std::holds_alternative<Status>(start), "attach should succeed");
    const auto attached = std::get<Status>(start);
    expect(attached.session_state == SessionState::Attached,
           "attach owns the local session");
    expect(attached.target_state == TargetState::Running,
           "the optimistic GO still reads running");
    expect(!attached.target_reachable,
           "an optimistic GO after attach is not wire-verified reachability");
    expect(!attached.last_wire_event_at.has_value(),
           "nothing has answered on the wire yet");

    auto refreshed = api.target_status();
    expect(std::holds_alternative<Status>(refreshed),
           "target_status should succeed");
    expect(!std::get<Status>(refreshed).target_reachable,
           "a bookkeeping status refresh must not manufacture reachability");
}

// A break-in that lands is proof: the target answered.
void test_landed_break_in_is_wire_reachable()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine(EngineSessionOptions{},
                         make_fake_engine_factory(state));
    HelperApi     api(engine);
    expect(std::holds_alternative<Status>(api.attach()),
           "attach should succeed");

    auto stopped = api.target_interrupt(TimeoutRequest{500});
    expect(std::holds_alternative<Status>(stopped),
           "break-in should land against a healthy fake target");
    const auto status = std::get<Status>(stopped);
    expect(status.target_state == TargetState::Stopped,
           "a landed break-in stops the target");
    expect(status.target_reachable,
           "a delivered stop proves the target is reachable");
    expect(status.last_wire_event_at.has_value(),
           "a delivered stop records when the target answered");

    // Resuming commits a cached GO; it does not invalidate the proof the
    // break-in just produced, and it does not manufacture a new one either.
    auto resumed = api.target_resume(TimeoutRequest{500});
    expect(std::holds_alternative<Status>(resumed), "resume should succeed");
    expect(std::get<Status>(resumed).target_reachable,
           "reachability survives the resume that follows a real stop");
    expect(std::get<Status>(resumed).last_wire_event_at ==
               status.last_wire_event_at,
           "a resume is not itself a wire event and must not restamp the "
           "evidence");
}

// A probe that never lands leaves the session attached but explicitly
// unreachable, so callers can tell a rebooting/parked target from a live one.
void test_failed_probe_is_not_wire_reachable()
{
    auto state = std::make_shared<FakeEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->fail_interrupt      = true;
        state->fail_interrupt_kind = EngineErrorKind::TargetUnresponsive;
        state->fail_interrupt_message =
            "timed out waiting for target to stop after break-in";
    }
    EngineSessionOptions options;
    options.verify_timeout = std::chrono::milliseconds(500);
    EngineSession engine(options, make_fake_engine_factory(state));
    HelperApi     api(engine);

    auto start = api.attach();
    expect(std::holds_alternative<Status>(start),
           "attach must survive an unanswered probe");
    expect(std::get<Status>(start).session_state == SessionState::Attached,
           "attachment is local and still holds");
    expect(!std::get<Status>(start).target_reachable,
           "a probe that timed out must report the target unreachable");

    // An explicit break-in that also fails keeps the claim withdrawn and
    // latches the unresponsive target state alongside it.
    auto probed = api.target_interrupt(TimeoutRequest{500});
    expect(std::holds_alternative<ApiError>(probed),
           "a failed break-in surfaces as an error");
    auto status = api.target_status();
    expect(std::holds_alternative<Status>(status),
           "target_status should still answer");
    expect(std::get<Status>(status).target_state == TargetState::Unresponsive,
           "the unresponsive latch still applies");
    expect(!std::get<Status>(status).target_reachable,
           "a failed probe leaves the target unreachable");
}

// Losing the transport withdraws reachability even though the last delivered
// event had earned it.
void test_session_transition_withdraws_wire_reachability()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine(EngineSessionOptions{},
                         make_fake_engine_factory(state));
    HelperApi     api(engine);
    expect(std::holds_alternative<Status>(api.attach()),
           "attach should succeed");
    expect(std::holds_alternative<Status>(
               api.target_interrupt(TimeoutRequest{500})),
           "break-in should land");

    auto detached = api.detach();
    expect(std::holds_alternative<Status>(detached), "detach should succeed");
    expect(!std::get<Status>(detached).target_reachable,
           "a detached session reaches nothing");

    auto status = api.target_status();
    expect(std::holds_alternative<Status>(status),
           "target_status should still answer");
    expect(!std::get<Status>(status).target_reachable,
           "reachability must not survive the session it was proven in");
}

// The JSON contract carries the field on every status response, so a consumer
// can tell "reports false" from "does not report it at all".
void test_status_json_always_reports_reachability()
{
    auto            state = std::make_shared<FakeEngineState>();
    EngineSession   engine(EngineSessionOptions{},
                           make_fake_engine_factory(state));
    HelperApi       api(engine);
    RouteDispatcher dispatcher(api);

    expect_contains(route_body(dispatcher, "POST", kRouteAttach, "{}"),
                    "\"target_reachable\":false",
                    "attach must report reachability explicitly");
    expect_contains(route_body(dispatcher, "GET", kRouteTargetStatus, ""),
                    "\"target_reachable\":false",
                    "status must report reachability explicitly");

    const auto interrupted = route_body(
        dispatcher, "POST", kRouteTargetInterrupt, R"({"timeout_ms":500})");
    expect_contains(interrupted, "\"target_reachable\":true",
                    "a landed break-in reports reachable");
    expect_contains(interrupted, "\"last_wire_event_at\"",
                    "a landed break-in stamps the wire evidence");
}

void test_attach_probe_verifies_debuggee_and_resumes()
{
    auto                 state = std::make_shared<FakeEngineState>();
    EngineSessionOptions options;
    options.verify_timeout = std::chrono::milliseconds(500);
    EngineSession engine(options, make_fake_engine_factory(state));
    HelperApi     api(engine);

    auto start = api.attach();
    expect(std::holds_alternative<Status>(start),
           "verified attach should succeed");
    expect(std::get<Status>(start).session_state == SessionState::Attached,
           "verified attach should report attached");
    expect(std::get<Status>(start).target_state == TargetState::Running,
           "probe must leave the target running");
    expect(std::get<Status>(start).last_stop_reason.empty(),
           "probe stop must not leak into the final status");

    std::lock_guard<std::mutex> lock(state->mu);
    expect(state->interrupt_count == 1,
           "attach should probe with exactly one break-in");
    expect(state->resume_count == 1,
           "attach should resume after the probe break-in");
}

// A break-in that never lands is advisory-only: arming the KDNET transport is
// the connection, so attach still succeeds and reports the target running. It
// must not fail the attach or tear the session down (the old fail+deferred
// detach wedged the engine worker on a live-but-slow transport and churned the
// helper on every attach).
void test_attach_probe_unresponsive_debuggee_still_attaches()
{
    auto state = std::make_shared<FakeEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->fail_interrupt      = true;
        state->fail_interrupt_kind = EngineErrorKind::TargetUnresponsive;
        state->fail_interrupt_message =
            "timed out waiting for target to stop after break-in";
    }
    EngineSessionOptions options;
    options.verify_timeout = std::chrono::milliseconds(500);
    EngineSession engine(options, make_fake_engine_factory(state));
    HelperApi     api(engine);

    auto start = api.attach();
    expect(std::holds_alternative<Status>(start),
           "attach must succeed even when the probe break-in never lands");
    expect(std::get<Status>(start).session_state == SessionState::Attached,
           "an unanswered probe must still report attached");
    expect(std::get<Status>(start).target_state == TargetState::Running,
           "an abandoned break-in leaves the target running");

    auto status = api.target_status();
    expect(std::holds_alternative<Status>(status),
           "target_status should succeed after an inconclusive probe");
    expect(
        std::get<Status>(status).session_state == SessionState::Attached,
        "the session stays attached, not failed, so the helper is not churned");

    std::lock_guard<std::mutex> lock(state->mu);
    expect(state->interrupt_count == 1,
           "attach should probe with exactly one break-in");
    expect(state->resume_count == 0,
           "an unlanded break-in has nothing to resume");
    expect(state->detach_count == 0,
           "an inconclusive probe must never tear the session down");
}

// If the probe break-in lands but the follow-up resume fails, the attach still
// succeeds and leaves the target at the stop for the caller to resume/reset.
// Tearing the session down here would fight the transport and wedge the worker.
void test_attach_probe_resume_failure_still_attaches()
{
    auto state = std::make_shared<FakeEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        state->fail_resume         = true;
        state->fail_resume_message = "simulated resume failure";
    }
    EngineSessionOptions options;
    options.verify_timeout = std::chrono::milliseconds(500);
    EngineSession engine(options, make_fake_engine_factory(state));
    HelperApi     api(engine);

    auto start = api.attach();
    expect(std::holds_alternative<Status>(start),
           "attach must succeed even when the probe cannot resume the target");
    expect(std::get<Status>(start).session_state == SessionState::Attached,
           "a failed probe resume must still report attached");
    expect(std::get<Status>(start).target_state == TargetState::Stopped,
           "a target left at the probe break-in reads as stopped");

    std::lock_guard<std::mutex> lock(state->mu);
    expect(state->interrupt_count == 1,
           "attach should probe with exactly one break-in");
    expect(state->resume_count == 1,
           "attach should attempt to resume after the probe break-in");
    expect(state->detach_count == 0,
           "a failed probe resume must never tear the session down");
}

void test_attach_probe_skipped_when_attach_delivers_stop()
{
    auto state = std::make_shared<ScriptedEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        ScriptedAction              attach{};
        attach.method               = ScriptMethod::Attach;
        attach.emit_session_event   = true;
        attach.session_state        = SessionState::Attached;
        attach.session_event        = "script attach";
        attach.emit_execution_event = true;
        attach.execution_status     = ExecutionStatus::Break;
        attach.execution_event      = "boot break";
        attach.emit_stop_event      = true;
        attach.stop_event           = DebugEvent{"breakpoint", "boot break"};

        ScriptedAction query_break{};
        query_break.method           = ScriptMethod::Query;
        query_break.execution_status = ExecutionStatus::Break;

        state->actions = {attach, query_break};
    }
    EngineSessionOptions options;
    options.verify_timeout = std::chrono::milliseconds(500);
    EngineSession engine(options, make_scripted_engine_factory(state));
    HelperApi     api(engine);

    auto start = api.attach();
    expect(std::holds_alternative<Status>(start),
           "attach that lands on a stop should succeed without probing");
    expect(std::get<Status>(start).target_state == TargetState::Stopped,
           "the stop delivered during attach should surface");
    expect(std::get<Status>(start).last_stop_reason == "breakpoint",
           "the delivered stop reason should be preserved");

    std::lock_guard<std::mutex> lock(state->mu);
    expect(state->interrupt_count == 0, "a delivered stop already proves the "
                                        "debuggee is alive; no probe break-in");
    expect(state->resume_count == 0,
           "nothing to resume when the probe is skipped");
}

void test_attach_probe_surfaces_real_stop_instead_of_resuming()
{
    auto state = std::make_shared<ScriptedEngineState>();
    {
        std::lock_guard<std::mutex> lock(state->mu);
        ScriptedAction              attach{};
        attach.method               = ScriptMethod::Attach;
        attach.emit_session_event   = true;
        attach.session_state        = SessionState::Attached;
        attach.session_event        = "script attach";
        attach.emit_execution_event = true;
        attach.execution_status     = ExecutionStatus::Go;
        attach.execution_event      = "script running";

        // The probe break-in races a real target event; the stop that answers
        // carries a real reason and must be surfaced, not resumed past.
        ScriptedAction interrupt{};
        interrupt.method               = ScriptMethod::Interrupt;
        interrupt.emit_execution_event = true;
        interrupt.execution_status     = ExecutionStatus::Break;
        interrupt.execution_event      = "boot breakpoint";
        interrupt.emit_stop_event      = true;
        interrupt.stop_event = DebugEvent{"breakpoint", "boot breakpoint"};

        ScriptedAction query_break{};
        query_break.method           = ScriptMethod::Query;
        query_break.execution_status = ExecutionStatus::Break;

        state->actions = {attach, interrupt, query_break};
    }
    EngineSessionOptions options;
    options.verify_timeout = std::chrono::milliseconds(500);
    EngineSession engine(options, make_scripted_engine_factory(state));
    HelperApi     api(engine);

    auto start = api.attach();
    expect(std::holds_alternative<Status>(start),
           "attach whose probe lands on a real stop should succeed");
    expect(std::get<Status>(start).target_state == TargetState::Stopped,
           "the real stop should surface");
    expect(std::get<Status>(start).last_stop_reason == "breakpoint",
           "the real stop reason should be preserved");

    std::lock_guard<std::mutex> lock(state->mu);
    expect(state->resume_count == 0,
           "a real stop must not be resumed past by the probe");
}

void test_attach_is_always_non_breaking()
{
    EngineSession engine({}, make_stub_debug_engine);
    HelperApi     api(engine);
    AttachRequest request;

    auto start = api.attach(request);
    expect(std::holds_alternative<Status>(start), "attach should succeed");
    expect(std::get<Status>(start).target_state == TargetState::Running,
           "attach is always non-breaking and must leave the target running");
}

void test_http_server_integration()
{
    EngineSession   engine({}, make_stub_debug_engine);
    HelperApi       api(engine);
    RouteDispatcher dispatcher(api);
    const auto      port = reserve_loopback_port();
    if (!port.has_value()) {
        std::cout << "[  SKIPPED ] http_server_integration: loopback bind "
                     "unavailable\n";
        return;
    }
    HttpServer server(
        dispatcher,
        ListenAddress{"127.0.0.1", static_cast<std::uint16_t>(*port)});
    std::atomic<bool> stop{false};

    std::thread server_thread(
        [&]() { server.run([&]() { return stop.load(); }); });
    std::this_thread::sleep_for(std::chrono::milliseconds(150));

    const auto initial_status =
        http_request("127.0.0.1", *port, "GET", kRouteTargetStatus, "");
    expect_contains(initial_status, "\"session_state\":\"detached\"",
                    "HTTP server should start detached");

    const auto start =
        http_request("127.0.0.1", *port, "POST", kRouteAttach, "{}");
    expect_contains(start, "\"target_state\":\"running\"",
                    "HTTP attach should succeed");

    const auto interrupt =
        http_request("127.0.0.1", *port, "POST", kRouteTargetInterrupt,
                     R"({"timeout_ms":1000})");
    expect_contains(interrupt, "\"target_state\":\"stopped\"",
                    "HTTP interrupt should stop target");

    const auto status =
        http_request("127.0.0.1", *port, "GET", kRouteTargetStatus, "");
    expect_contains(status, "\"last_stop_reason\":\"interrupt\"",
                    "HTTP status should preserve interrupt reason");
    expect_contains(status, "stub interrupt stop",
                    "HTTP status should preserve stop event");

    const auto cmd = http_request("127.0.0.1", *port, "POST", kRouteCommand,
                                  R"({"command":"r","timeout_ms":1000})");
    expect_contains(cmd, "TODO: DbgEng Execute: r",
                    "HTTP command should succeed while stopped");

    const auto health =
        http_request("127.0.0.1", *port, "GET", kRouteHealth, "");
    expect_contains(health, "\"session_state\":\"attached\"",
                    "HTTP health should show attached session");

    stop.store(true);
    server_thread.join();
}

// A polled refresh reports requested state, not observed state: after a resume
// GetExecutionStatus reads GO even though the target has not moved, and the
// helper answers from that cached GO while the pump is armed. Retiring a
// recorded stop on that evidence latches a bugchecked target as
// attached/running with its reason erased. Only a delivered event or an
// explicit control transition may clear a stop.
void test_status_refresh_cannot_retire_recorded_stop()
{
    auto          state = std::make_shared<FakeEngineState>();
    EngineSession engine({}, make_fake_engine_factory(state));
    HelperApi     api(engine);
    expect(std::holds_alternative<Status>(api.attach()),
           "refresh-latch test attach should succeed");

    auto& sink = static_cast<DebugEventSink&>(engine);
    sink.on_execution_status(ExecutionStatus::Break,
                             "engine execution-status change");
    sink.on_stop_event(DebugEvent{"bugcheck", "BugCheck 0xd1"});

    const auto stopped = engine.status();
    expect(stopped.target_state == TargetState::Stopped,
           "target should be stopped at the bugcheck");
    expect(stopped.last_stop_reason == "bugcheck",
           "bugcheck reason should be recorded");

    // The latch: a bookkeeping refresh carrying GO must not promote to running.
    sink.on_execution_status(ExecutionStatus::Go, "execution status refreshed");
    const auto refreshed = engine.status();
    expect(refreshed.target_state == TargetState::Stopped,
           "a status refresh must not promote a recorded stop to running");
    expect(refreshed.last_stop_reason == "bugcheck",
           "a status refresh must not erase the recorded stop reason");

    // A real control transition still retires the stop, so recovery works.
    sink.on_execution_status(ExecutionStatus::Go, "resume requested");
    const auto resumed = engine.status();
    expect(resumed.target_state == TargetState::Running,
           "an explicit resume should still report running");
    expect(resumed.last_stop_reason.empty(),
           "an explicit resume should clear the stop reason");

    // So does a delivered engine event.
    sink.on_execution_status(ExecutionStatus::Break,
                             "engine execution-status change");
    sink.on_stop_event(DebugEvent{"breakpoint", "Hit breakpoint 0"});
    sink.on_execution_status(ExecutionStatus::Go,
                             "engine execution-status change");
    const auto delivered = engine.status();
    expect(delivered.target_state == TargetState::Running,
           "a delivered engine event should still report running");
    expect(delivered.last_stop_reason.empty(),
           "a delivered engine event should clear the stop reason");
}

void run_test(const std::string& name, const std::function<void()>& fn)
{
    std::cout << "[ RUN      ] " << name << '\n';
    fn();
    std::cout << "[       OK ] " << name << '\n';
}

} // namespace

int main(int argc, char* argv[])
{
    try {
        const std::vector<std::pair<std::string, std::function<void()>>> tests = {
            {"resume_guard_covers_compound_commands",
             test_resume_guard_covers_compound_commands},
            {"break_in_classification", test_break_in_classification},
            {"stub_session_lifecycle_and_dispatcher",
             test_stub_session_lifecycle_and_dispatcher},
            {"fake_engine_bugcheck_timeout", test_fake_engine_bugcheck_timeout},
            {"target_status_uses_cached_snapshot",
             test_target_status_uses_cached_snapshot},
            {"fake_engine_query_failure_marks_session_failed",
             test_fake_engine_query_failure_marks_session_failed},
            {"fake_engine_reset_restarts_session",
             test_fake_engine_reset_restarts_session},
            {"detach_clears_stale_stop_reason",
             test_detach_clears_stale_stop_reason},
            {"fake_engine_failure_surfaces_on_operations",
             test_fake_engine_failure_surfaces_on_operations},
            {"unresponsive_interrupt_latches_until_real_event",
             test_unresponsive_interrupt_latches_until_real_event},
            {"parked_bugcheck_resume_maps_target_unresponsive",
             test_parked_bugcheck_resume_maps_target_unresponsive},
            {"scripted_engine_sequence", test_scripted_engine_sequence},
            {"scripted_reconnect_recovery_sequence",
             test_scripted_reconnect_recovery_sequence},
            {"scripted_failure_then_reset_recovery",
             test_scripted_failure_then_reset_recovery},
            {"starting_session_rejects_control_operations_without_worker_"
             "queueing",
             test_starting_session_rejects_control_operations_without_worker_queueing},
            {"wedged_worker_bounds_and_skips_stale_tasks",
             test_wedged_worker_bounds_and_skips_stale_tasks},
            {"inner_worker_unresponsive_is_sticky_and_unknown",
             test_inner_worker_unresponsive_is_sticky_and_unknown},
            {"worker_unresponsive_command_route_is_distinct_from_timeout",
             test_worker_unresponsive_command_route_is_distinct_from_timeout},
            {"attach_alone_is_not_wire_reachable",
             test_attach_alone_is_not_wire_reachable},
            {"landed_break_in_is_wire_reachable",
             test_landed_break_in_is_wire_reachable},
            {"failed_probe_is_not_wire_reachable",
             test_failed_probe_is_not_wire_reachable},
            {"session_transition_withdraws_wire_reachability",
             test_session_transition_withdraws_wire_reachability},
            {"status_json_always_reports_reachability",
             test_status_json_always_reports_reachability},
            {"attach_probe_verifies_debuggee_and_resumes",
             test_attach_probe_verifies_debuggee_and_resumes},
            {"attach_probe_unresponsive_debuggee_still_attaches",
             test_attach_probe_unresponsive_debuggee_still_attaches},
            {"attach_probe_resume_failure_still_attaches",
             test_attach_probe_resume_failure_still_attaches},
            {"attach_probe_skipped_when_attach_delivers_stop",
             test_attach_probe_skipped_when_attach_delivers_stop},
            {"attach_probe_surfaces_real_stop_instead_of_resuming",
             test_attach_probe_surfaces_real_stop_instead_of_resuming},
            {"attach_is_always_non_breaking",
             test_attach_is_always_non_breaking},
            {"status_refresh_cannot_retire_recorded_stop",
             test_status_refresh_cannot_retire_recorded_stop},
            {"http_server_integration", test_http_server_integration},
        };

        std::vector<std::string> selected;
        bool                     list_only = false;
        for (int i = 1; i < argc; ++i) {
            const std::string arg = argv[i];
            if (arg == "--list-tests") {
                list_only = true;
                continue;
            }
            selected.push_back(arg);
        }

        if (list_only) {
            for (const auto& [name, fn] : tests) {
                std::cout << name << '\n';
            }
            return 0;
        }

        for (const auto& want : selected) {
            bool found = false;
            for (const auto& [name, fn] : tests) {
                if (name == want) {
                    found = true;
                    break;
                }
            }
            if (!found) {
                std::cerr << "unknown test: " << want << "\navailable tests:\n";
                for (const auto& [name, fn] : tests) {
                    std::cerr << "  " << name << '\n';
                }
                return 2;
            }
        }

        std::size_t run = 0;
        for (const auto& [name, fn] : tests) {
            if (!selected.empty() && std::find(selected.begin(), selected.end(),
                                               name) == selected.end()) {
                continue;
            }
            ++run;
            run_test(name, fn);
        }
        std::cout << "dbgeng-rest tests passed (" << run << '/' << tests.size()
                  << ")\n";
        return 0;
    } catch (const std::exception& ex) {
        std::cerr << "dbgeng-rest tests failed: " << ex.what() << '\n';
        return 1;
    }
}
