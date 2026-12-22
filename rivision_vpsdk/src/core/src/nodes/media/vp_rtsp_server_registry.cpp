#include "vp/nodes/media/vp_rtsp_server_registry.h"

namespace vp_media {

    // the registry of the process.
    //
    // it is a function local static: it is created on the first use and it
    // lives until the process exits. the servers it holds are released when
    // the nodes that use them release them: the registry only holds weak
    // references, it never keeps a server alive.
    vp_rtsp_server_registry& vp_rtsp_server_registry::default_registry() {
        static vp_rtsp_server_registry registry;
        return registry;
    }

    std::shared_ptr<vp_rtsp_server> vp_rtsp_server_registry::acquire(
        const vp_rtsp_server_config& config) {
        std::lock_guard<std::mutex> guard(m_state->mutex);

        auto& servers = m_state->servers;
        auto found = servers.find(config.port);
        if (found != servers.end()) {
            // the server of the port is shared by the nodes that publish on
            // that port: the node that acquires it joins the users of the
            // running server.
            found->second.users++;
            return found->second.server;
        }

        vp_registry_entry entry;
        entry.server = std::make_shared<vp_rtsp_server>(config);
        entry.users = 1;
        servers.emplace(config.port, entry);
        return entry.server;
    }

    void vp_rtsp_server_registry::release(int port,
                                          const std::shared_ptr<vp_rtsp_server>& server) {
        if (!server) {
            return;
        }
        std::lock_guard<std::mutex> guard(m_state->mutex);

        auto& servers = m_state->servers;
        auto found = servers.find(port);
        if (found == servers.end()) {
            // the entry is already gone: the server was released by the other
            // users of the port.
            return;
        }

        if (found->second.server != server) {
            // the node releases a server that the registry does not hold: it
            // has been replaced by another one. the entry of the new server
            // must not be touched.
            return;
        }

        if (found->second.users > 0) {
            found->second.users--;
        }
        if (found->second.users > 0) {
            // the other nodes still use the server: it stays alive and keeps
            // listening on the port.
            return;
        }

        // the last user is gone: the server is stopped, the port is freed and
        // the entry is removed.
        //
        // the server is stopped HERE and not in the destructor of the node,
        // so that the port is released at a well defined moment: a node that
        // acquires the port later binds a socket that is really free.
        found->second.server->stop();
        servers.erase(found);
    }

    std::shared_ptr<vp_rtsp_server> vp_rtsp_server_registry::find(int port) const {
        std::lock_guard<std::mutex> guard(m_state->mutex);

        auto& servers = m_state->servers;
        auto found = servers.find(port);
        if (found == servers.end()) {
            return nullptr;
        }
        return found->second.server;
    }

    size_t vp_rtsp_server_registry::size() const {
        std::lock_guard<std::mutex> guard(m_state->mutex);
        return m_state->servers.size();
    }
}
