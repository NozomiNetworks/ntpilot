#pragma once

#include "dbgeng_rest/command_capture.h"
#include "dbgeng_rest/debug_engine.h"
#include "dbgeng_rest/service_types.h"
#include "dbgeng_rest/state_cache.h"

#include <atomic>
#include <condition_variable>
#include <cstdint>
#include <deque>
#include <functional>
#include <future>
#include <memory>
#include <mutex>
#include <thread>

namespace dbgeng_rest
{

class EngineSession : public DebugEventSink
{
  public:
    using DebugEngineFactory = std::function<std::unique_ptr<DebugEngine>()>;

    explicit EngineSession(EngineSessionOptions options = {},
                           DebugEngineFactory   factory = make_debug_engine);
    ~EngineSession() override;

    EngineResult<Status> start_session(const AttachRequest& request = {});
    EngineResult<Status> stop_session();
    EngineResult<Status> reset();
    EngineResult<Status> interrupt(std::chrono::milliseconds timeout);
    EngineResult<Status> resume(std::chrono::milliseconds timeout);
    EngineResult<CommandResult>
                                execute_command(const std::string&        command,
                                                std::chrono::milliseconds timeout);
    EngineResult<CommandResult> step_command(const std::string&        command,
                                             std::chrono::milliseconds timeout);

    Status       status();
    HealthStatus health() const;

  private:
    // Queues fn onto the session worker and waits up to `bound` for the
    // result. The engine's own waits are bounded below this, so an expiry
    // here means the worker is wedged (typically the debug engine stuck in an
    // un-preemptable KDNET transport wait): the task is marked abandoned so
    // it is skipped if it has not started yet, the cached session state flips
    // to Failed, and the caller gets an error instead of hanging forever.
    // Recovery is windbgremote's /reset, which escalates to a helper process
    // relaunch when the HTTP path fails.
    template <typename Result, typename Fn>
    Result invoke_on_worker(std::chrono::milliseconds bound, Fn&& fn)
    {
        if (worker_unresponsive()) {
            return Result{worker_unresponsive_error()};
        }
        auto promise   = std::make_shared<std::promise<Result>>();
        auto abandoned = std::make_shared<std::atomic<bool>>(false);
        auto future    = promise->get_future();
        {
            std::lock_guard<std::mutex> lock(mutex_);
            tasks_.emplace_back([this, promise, abandoned,
                                 fn = std::forward<Fn>(fn)]() mutable {
                if (abandoned->load(std::memory_order_acquire)) {
                    return;
                }
                try {
                    if (worker_unresponsive()) {
                        promise->set_value(Result{worker_unresponsive_error()});
                    } else {
                        auto result = fn();
                        promise->set_value(
                            worker_unresponsive()
                                ? Result{worker_unresponsive_error()}
                                : std::move(result));
                    }
                } catch (...) {
                    promise->set_exception(std::current_exception());
                }
            });
        }
        cv_.notify_one();
        if (bound == std::chrono::milliseconds::max() ||
            future.wait_for(bound) == std::future_status::ready) {
            return future.get();
        }
        abandoned->store(true, std::memory_order_release);
        std::string message = "helper worker did not respond within " +
                              std::to_string(bound.count()) +
                              "ms; the debug engine is likely wedged in an "
                              "un-preemptable transport wait";
        mark_worker_unresponsive(message);
        return Result{worker_unresponsive_error()};
    }

    std::chrono::milliseconds
    worker_bound(std::chrono::milliseconds op_timeout) const;
    std::chrono::milliseconds lifecycle_bound() const;

    void        worker_main();
    void        request_stop_and_join();
    void        refresh_state_from_engine();
    void        verify_target_responds();
    Status      visible_status() const;
    bool        worker_unresponsive() const;
    EngineError worker_unresponsive_error() const;
    void        mark_worker_unresponsive(const std::string& message);
    void        observe_engine_error(const EngineError& error);

    static bool        is_step_command(const std::string& command);
    static bool        is_resume_like_command(const std::string& command);
    static std::string normalize_command(const std::string& command);

    void on_session_state(SessionState       state,
                          const std::string& event) override;
    void on_execution_status(ExecutionStatus    status,
                             const std::string& event) override;
    void on_stop_event(const DebugEvent& event) override;
    void on_output_chunk(const std::string& chunk) override;

    EngineSessionOptions                  options_;
    DebugEngineFactory                    engine_factory_;
    StateCache                            state_cache_;
    CommandCapture                        command_capture_;
    std::chrono::system_clock::time_point started_at_;

    mutable std::mutex                mutex_;
    std::condition_variable           cv_;
    std::thread                       worker_;
    std::deque<std::function<void()>> tasks_;
    std::unique_ptr<DebugEngine>      engine_;
    bool                              stop_requested_{false};
    bool                              worker_ready_{false};
    bool                              session_started_{false};
    std::atomic<bool>                 worker_unresponsive_{false};
    mutable std::mutex                state_mutex_;
    std::string                       worker_failure_message_;
};

} // namespace dbgeng_rest
