#pragma once

#include "dbgeng_rest/debug_engine.h"

namespace dbgeng_rest
{

// Placeholder for future DbgEng callback glue.
//
// Phase 4 introduces this type so the eventual native implementation has a
// clear seam where IDebugEventCallbacks / IDebugOutputCallbacks integration can
// feed the shared DebugEventSink abstraction without changing the higher-level
// REST logic.
class DbgEngCallbacks
{
  public:
    explicit DbgEngCallbacks(DebugEventSink& sink) : sink_(sink) {}

    DebugEventSink& sink() { return sink_; }

  private:
    DebugEventSink& sink_;
};

} // namespace dbgeng_rest
