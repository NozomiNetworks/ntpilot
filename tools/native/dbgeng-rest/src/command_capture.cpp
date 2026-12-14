#include "dbgeng_rest/command_capture.h"

#include <utility>

namespace dbgeng_rest
{

void CommandCapture::begin()
{
    std::lock_guard<std::mutex> lock(mutex_);
    active_ = true;
    buffer_.clear();
}

void CommandCapture::append(const std::string& chunk)
{
    std::lock_guard<std::mutex> lock(mutex_);
    if (!active_) {
        return;
    }
    buffer_ += chunk;
}

std::string CommandCapture::finish()
{
    std::lock_guard<std::mutex> lock(mutex_);
    active_ = false;
    return std::exchange(buffer_, {});
}

bool CommandCapture::active() const
{
    std::lock_guard<std::mutex> lock(mutex_);
    return active_;
}

void CommandCapture::clear()
{
    std::lock_guard<std::mutex> lock(mutex_);
    active_ = false;
    buffer_.clear();
}

} // namespace dbgeng_rest
