#pragma once

#include <mutex>
#include <string>

namespace dbgeng_rest
{

class CommandCapture
{
  public:
    void        begin();
    void        append(const std::string& chunk);
    std::string finish();
    bool        active() const;
    void        clear();

  private:
    mutable std::mutex mutex_;
    bool               active_{false};
    std::string        buffer_;
};

} // namespace dbgeng_rest
