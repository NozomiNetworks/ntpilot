#include "dbgeng_rest/engine_session.h"
#include "dbgeng_rest/helper_api.h"
#include "dbgeng_rest/http_contract.h"
#include "dbgeng_rest/http_server.h"

#include <chrono>
#include <csignal>
#include <cstdio>
#include <cstdlib>
#include <ctime>
#include <iomanip>
#include <iostream>
#include <sstream>
#include <string>
#include <thread>
#include <vector>

namespace
{
std::sig_atomic_t g_running = 1;

// UTC wall-clock timestamp for the narrative log (stderr, captured by
// windbgremote into dbgeng-rest.log). Same convention as the engine trace
// in debug_engine_dbgeng_windows.cpp: without it, correlating this log with
// watchdog.log or an incident timeline after the fact is guesswork.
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

void log_line(const std::string& message)
{
    std::fprintf(stderr, "[dbgeng-rest] %s %s\n", log_timestamp_utc().c_str(),
                 message.c_str());
    std::fflush(stderr);
}

void on_signal(int) { g_running = 0; }

// Lifeline watcher for supervised mode (--exit-with-parent): windbgremote
// hands us a stdin pipe and holds the write end without ever writing, so EOF
// means the parent is gone, whether it exited, crashed, or was hard-killed
// (TerminateProcess closes its handle table). Route that through the same
// shutdown path as SIGTERM so main performs detach() and the kernel
// target is released running via EndSession(ACTIVE_DETACH). The hard exit
// bounds the cleanup: an engine wedged in a transport wait must not leave
// this orphan holding the KDNET port and the helper listen address.
void start_parent_lifeline()
{
    std::thread([] {
        while (std::fgetc(stdin) != EOF) {
        }
        log_line("dbgeng-rest: stdin lifeline closed (parent exited); "
                 "detaching kernel session");
        g_running = 0;
        // Budget for the full clean path: break-in (bounded at 10s) plus the
        // detach itself. Past that the transport is wedged and waiting longer
        // only keeps the port hostage.
        std::this_thread::sleep_for(std::chrono::seconds(30));
        log_line("dbgeng-rest: clean detach did not finish within 30s of "
                 "parent exit; hard exit");
        std::_Exit(3);
    }).detach();
}

} // namespace

int main(int argc, char** argv)
{
    std::string                       listen           = "127.0.0.1:5007";
    bool                              exit_with_parent = false;
    dbgeng_rest::EngineSessionOptions options;
    // No attach-time break-in probe by default. The probe existed to guess
    // whether the debuggee was alive, but attach is not the place to answer
    // that: it stops a target nobody asked to stop, and on a freshly booted
    // guest (exactly when something reattaches, e.g. while recovering from a
    // bugcheck) it parks Windows at a "user break-in" before any caller is
    // waiting to release it, so the guest never finishes booting. Reachability
    // is reported as its own field, earned by delivered events and explicit
    // break-ins, so callers that need proof ask for it with /target/interrupt
    // instead of paying for it on every attach. Pass --verify-timeout-ms to
    // restore the probe.
    options.verify_timeout = std::chrono::milliseconds(0);
    for (int i = 1; i < argc; ++i) {
        const std::string arg = argv[i];
        if (arg == "--listen" && i + 1 < argc) {
            listen = argv[++i];
            continue;
        }
        if (arg == "--kernel-connection" && i + 1 < argc) {
            options.kernel_connection = argv[++i];
            continue;
        }
        if (arg == "--symbol-path" && i + 1 < argc) {
            options.symbol_path = argv[++i];
            continue;
        }
        if (arg == "--extension-path" && i + 1 < argc) {
            options.extension_path = argv[++i];
            continue;
        }
        if (arg == "--startup-timeout-ms" && i + 1 < argc) {
            options.startup_timeout =
                std::chrono::milliseconds(std::strtoll(argv[++i], nullptr, 10));
            continue;
        }
        if (arg == "--command-timeout-ms" && i + 1 < argc) {
            options.command_timeout =
                std::chrono::milliseconds(std::strtoll(argv[++i], nullptr, 10));
            continue;
        }
        if (arg == "--verify-timeout-ms" && i + 1 < argc) {
            options.verify_timeout =
                std::chrono::milliseconds(std::strtoll(argv[++i], nullptr, 10));
            continue;
        }
        if (arg == "--exit-with-parent") {
            exit_with_parent = true;
            continue;
        }
    }

    std::signal(SIGINT, on_signal);
    std::signal(SIGTERM, on_signal);
    if (exit_with_parent) {
        start_parent_lifeline();
    }

    dbgeng_rest::EngineSession   engine(options);
    dbgeng_rest::HelperApi       api(engine);
    dbgeng_rest::RouteDispatcher dispatcher(api);
    dbgeng_rest::HttpServer      server(dispatcher,
                                        dbgeng_rest::parse_listen_address(listen));

    log_line("dbgeng-rest listening on " + listen +
             " (detached; POST /attach to start a session)");

    int rc = 0;
    try {
        server.run([] { return g_running == 0; });
    } catch (const std::exception& ex) {
        log_line(std::string("dbgeng-rest server failed: ") + ex.what());
        g_running = 0;
        rc        = 1;
    }

    const auto stop_result = api.detach();
    if (std::holds_alternative<dbgeng_rest::ApiError>(stop_result)) {
        const auto& err = std::get<dbgeng_rest::ApiError>(stop_result);
        log_line("dbgeng-rest shutdown warning: [" + err.code + "] " +
                 err.message);
    }

    return rc;
}
