#include "dbgeng_rest/http_server.h"

#include <chrono>
#include <stdexcept>
#include <string>
#include <thread>

#include "httplib.h"

namespace dbgeng_rest
{

ListenAddress parse_listen_address(const std::string& value)
{
    const auto pos = value.rfind(':');
    if (pos == std::string::npos || pos == 0 || pos + 1 >= value.size()) {
        throw std::runtime_error("listen address must have form host:port");
    }
    const auto host      = value.substr(0, pos);
    const auto port_text = value.substr(pos + 1);
    const auto parsed    = std::stoul(port_text);
    if (parsed > 65535) {
        throw std::runtime_error("listen port out of range");
    }
    return ListenAddress{host, static_cast<std::uint16_t>(parsed)};
}

HttpServer::HttpServer(RouteDispatcher& dispatcher, ListenAddress address)
    : dispatcher_(dispatcher), address_(std::move(address))
{
}

int HttpServer::run(const std::function<bool()>& should_stop)
{
    httplib::Server server;

    auto handle = [this](const httplib::Request& req, httplib::Response& res) {
        const auto out = dispatcher_.dispatch(req.method, req.path, req.body);
        res.status     = out.status;
        res.set_content(out.body, out.content_type.c_str());
    };

    // The dispatcher performs full method+path routing (and returns a JSON 404
    // envelope for unknown routes), so register catch-all handlers per method
    // and let it decide.
    server.Get(R"(.*)", handle);
    server.Post(R"(.*)", handle);

    if (!server.bind_to_port(address_.host.c_str(), address_.port)) {
        throw std::runtime_error("failed to bind listen socket");
    }

    std::thread listener([&server]() { server.listen_after_bind(); });

    // stop() is a no-op until the listener has entered its accept loop; a
    // should_stop that is already true (e.g. lifeline EOF at startup) would
    // otherwise race it and hang the join below.
    server.wait_until_ready();

    while (!should_stop()) {
        std::this_thread::sleep_for(std::chrono::milliseconds(200));
    }

    server.stop();
    if (listener.joinable()) {
        listener.join();
    }
    return 0;
}

} // namespace dbgeng_rest
