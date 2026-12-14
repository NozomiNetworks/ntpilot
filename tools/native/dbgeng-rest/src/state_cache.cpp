#include "dbgeng_rest/state_cache.h"

#include <utility>

namespace dbgeng_rest
{

StateCache::StateCache()
{
    status_.session_state = SessionState::Detached;
    status_.target_state  = TargetState::Unknown;
}

Status StateCache::snapshot() const
{
    std::lock_guard<std::mutex> lock(mutex_);
    return status_;
}

void StateCache::replace(Status status)
{
    std::lock_guard<std::mutex> lock(mutex_);
    status_ = std::move(status);
    touch_locked();
}

void StateCache::set_session_state(SessionState state, std::string event)
{
    std::lock_guard<std::mutex> lock(mutex_);
    status_.session_state = state;
    if (!event.empty()) {
        status_.last_event = std::move(event);
    }
    touch_locked();
}

void StateCache::set_target_state(TargetState state, std::string event)
{
    std::lock_guard<std::mutex> lock(mutex_);
    status_.target_state = state;
    if (!event.empty()) {
        status_.last_event = std::move(event);
    }
    touch_locked();
}

void StateCache::record_stop(std::string stop_reason, std::string event)
{
    std::lock_guard<std::mutex> lock(mutex_);
    status_.target_state     = TargetState::Stopped;
    status_.last_stop_reason = std::move(stop_reason);
    if (!event.empty()) {
        status_.last_event = std::move(event);
    }
    touch_locked();
}

void StateCache::mark_target_reachable()
{
    std::lock_guard<std::mutex> lock(mutex_);
    status_.target_reachable   = true;
    status_.last_wire_event_at = std::chrono::system_clock::now();
    touch_locked();
}

void StateCache::mark_target_unreachable()
{
    std::lock_guard<std::mutex> lock(mutex_);
    status_.target_reachable = false;
    touch_locked();
}

void StateCache::clear_stop_reason()
{
    std::lock_guard<std::mutex> lock(mutex_);
    status_.last_stop_reason.clear();
    touch_locked();
}

void StateCache::touch_locked()
{
    status_.last_transition_at = std::chrono::system_clock::now();
}

} // namespace dbgeng_rest
