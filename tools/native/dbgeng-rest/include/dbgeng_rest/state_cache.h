#pragma once

#include "dbgeng_rest/service_types.h"

#include <mutex>
#include <string>

namespace dbgeng_rest
{

class StateCache
{
  public:
    StateCache();

    Status snapshot() const;

    void replace(Status status);
    void set_session_state(SessionState state, std::string event = {});
    void set_target_state(TargetState state, std::string event = {});
    void record_stop(std::string stop_reason, std::string event = {});
    void clear_stop_reason();
    // Wire-reachability evidence. mark_target_reachable records the moment the
    // target answered; mark_target_unreachable withdraws the claim without
    // discarding the timestamp of the last answer.
    void mark_target_reachable();
    void mark_target_unreachable();

  private:
    void touch_locked();

    mutable std::mutex mutex_;
    Status             status_;
};

} // namespace dbgeng_rest
