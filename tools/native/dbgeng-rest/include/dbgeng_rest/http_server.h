#pragma once

#include "dbgeng_rest/http_contract.h"

#include <cstdint>
#include <functional>
#include <string>

namespace dbgeng_rest
{

struct ListenAddress {
    std::string   host{"127.0.0.1"};
    std::uint16_t port{5007};
};

ListenAddress parse_listen_address(const std::string& value);

// Multi-threaded HTTP server (cpp-httplib) that dispatches the WinDBGRemote
// routes. Each request is served on its own worker thread, so a slow debugger
// operation on one request does not block status/health polling on others.
class HttpServer
{
  public:
    HttpServer(RouteDispatcher& dispatcher, ListenAddress address);

    // Serves requests until should_stop() returns true, then shuts down.
    int run(const std::function<bool()>& should_stop);

  private:
    RouteDispatcher& dispatcher_;
    ListenAddress    address_;
};

} // namespace dbgeng_rest
