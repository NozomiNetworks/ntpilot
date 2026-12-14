#pragma once

#include "dbgeng_rest/helper_api.h"

#include <string>

namespace dbgeng_rest
{

struct HttpResponse {
    int         status{200};
    std::string content_type{"application/json"};
    std::string body{};
};

class RouteDispatcher
{
  public:
    explicit RouteDispatcher(HelperApi& api);

    HttpResponse dispatch(const std::string& method, const std::string& path,
                          const std::string& body);

  private:
    HelperApi& api_;
};

} // namespace dbgeng_rest
