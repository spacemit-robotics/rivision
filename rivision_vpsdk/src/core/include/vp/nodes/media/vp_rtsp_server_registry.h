#pragma once

#include <map>
#include <memory>
#include <mutex>

#include "vp/nodes/media/vp_rtsp_server.h"

/*
* ############################################################################
* vp_rtsp_server_registry.h
*
* the registry of the rtsp servers of the process, shared by every
* destination node that publishes a stream.
*
* why:
*
* a listening socket can only be bound once. two destination nodes that
* publish on the same port must therefore SHARE the same server object,
* otherwise the second bind fails and the second stream is never published.
*
* the registry used to live inside the implementation of a destination
* node, as a file local static. that made it unreachable for the other
* destination nodes: every one of them had to grow its OWN copy of the same
* logic, and the copies drifted (the native one and another one did not
* even share the same server type).
*
* the registry is now a standalone object:
*
*   - it is INDEPENDENT of the codec of the stream: the server publishes
*     elementary streams, it does not encode anything. the destination node
*     that uses it may encode with the hardware encoder of the
*     board, or not encode at all.
*
*   - it is INDEPENDENT of the encoder: the registry never touches the
*     pixels, it only owns the sockets and the rtp state.
*
* the ownership is by REFERENCE COUNT: every node that acquires the server of
* a port counts as one user. the server is stopped and the port is freed when
* the last user releases it, so that the port is really free when a node binds
* it again.
*
* the registry is COPYABLE and the copies SHARE their servers: a node that
* receives a copy of the registry works on the same servers as the node that
* gave it the copy. that is what makes it usable as a member of a node: the
* node is built with a copy of the process wide registry (see
* vp_rtsp_server_registry::default_registry()).
* ############################################################################
*/
namespace vp_media {

    // the registry of the rtsp servers, indexed by the port they listen on.
    class vp_rtsp_server_registry {
    public:
        // the server of a port and the number of the nodes that use it.
        //
        // the reference count is what makes the sharing of the port safe: the
        // server is stopped and the port is freed when the LAST node releases
        // it.
        struct vp_registry_entry {
            std::shared_ptr<vp_rtsp_server> server;
            int users = 0;
        };

        vp_rtsp_server_registry() = default;
        ~vp_rtsp_server_registry() = default;

        vp_rtsp_server_registry(const vp_rtsp_server_registry&) = default;
        vp_rtsp_server_registry& operator=(const vp_rtsp_server_registry&) = default;

        // the registry of the process.
        //
        // the nodes that publish a stream with the native rtsp server share
        // it: they end up on the same server when they use the same port.
        static vp_rtsp_server_registry& default_registry();

        // the server listening on the port of the configuration, created when
        // it does not exist yet.
        //
        // the registry counts the users of the server: every acquire must be
        // followed by a release. the server is stopped and the port is freed
        // when the last user releases it.
        std::shared_ptr<vp_rtsp_server> acquire(const vp_rtsp_server_config& config);

        // give the server back to the registry.
        //
        // the entry is removed only when the server given is the one the
        // registry holds: a node that releases a server it does not own (it
        // has been replaced by another one) does not remove the entry of the
        // new server.
        void release(int port, const std::shared_ptr<vp_rtsp_server>& server);

        // the server listening on the port, null when there is none.
        //
        // it does NOT create it.
        std::shared_ptr<vp_rtsp_server> find(int port) const;

        // the number of servers in the registry.
        size_t size() const;

    private:
        // the state of the registry.
        //
        // it is held by a shared pointer so that the COPIES of the registry
        // share it: the mutex it holds stays unique, and the servers are
        // shared by every copy.
        struct vp_registry_state {
            mutable std::mutex mutex;
            std::map<int, vp_registry_entry> servers;
        };

        std::shared_ptr<vp_registry_state> m_state =
            std::make_shared<vp_registry_state>();
    };
}
