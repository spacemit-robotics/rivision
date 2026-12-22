#pragma once

#include <atomic>
#include <chrono>
#include <cstdint>
#include <memory>
#include <mutex>
#include <netinet/in.h>
#include <string>
#include <sys/socket.h>
#include <thread>
#include <vector>

#include "vp/nodes/media/vp_media_common.h"
#include "vp/nodes/media/vp_rtsp_message.h"

/*
* ############################################################################
* vp_rtsp_server.h
*
* an embedded rtsp server (rfc 2326) that publishes several elementary video
* streams on a single port.
*
* every stream is mounted on its own path, for example:
*   rtsp://<host>:<port>/live0
*   rtsp://<host>:<port>/live1
*
* the server is a plain RAII object:
*   vp_rtsp_server server(port);
*   server.mount("/live0", codec, width, height);
*   server.start();
*   server.write_packet(0, packet);
*   // the destructor stops the server.
* ############################################################################
*/

namespace vp_media {

// the configuration of the rtsp server.
struct vp_rtsp_server_config {
    // the tcp port to listen on.
    int port = 9000;
    // the maximum number of simultaneous clients.
    int max_clients = 16;
    // the maximum size of an rtp payload sent to the clients.
    int max_rtp_payload_size = 1400;
    // the timeout used when writing to a slow client, in milliseconds.
    // a client that cannot keep up is dropped instead of blocking the server.
    int send_timeout_ms = 200;
    // ----------------------------------------------------------------
    // the ABSOLUTE deadline of a write, in milliseconds (the P1 fix).
    // ----------------------------------------------------------------
    //
    // the timeout above applies while NOTHING has been written yet: the
    // access unit is then intact, and abandoning it costs the client ONE
    // picture.  once a part of the access unit has been written, the
    // framing of the interleaved transport is broken, and the write has to
    // be COMPLETED.
    //
    // the write happens in the thread of the ENCODER, so a client that
    // stops reading blocks the encoder of its camera, and the pipeline
    // stalls with it: the decoder never gets its output buffers back, it
    // stops consuming its input queue, and the stream dies.
    //
    // this deadline bounds the whole write: when it is over, the client is
    // dropped (its stream is damaged anyway) and the encoder goes on.
    //
    // it must be several frame periods long (the latency of the encoder is
    // a few frames), so that a client that is only late is not dropped.
    int send_absolute_timeout_ms = 2000;
    // the size of the buffer of the send queue of the accepted sockets.
    //
    // 0 means "the default of the kernel".
    int send_buffer_size = 512 * 1024;
};

// the statistics of one mounted stream.
struct vp_rtsp_stream_stat {
    uint64_t total_packets = 0;
    uint64_t total_bytes = 0;
    int active_clients = 0;
    // ----------------------------------------------------------------
    // THE ACCESS UNITS THAT WERE NOT DELIVERED.
    // ----------------------------------------------------------------
    //
    // an access unit is not delivered when the client did not read it in
    // time: its socket was full.  the session is kept, and the client
    // resumes with the next KEY FRAME: it therefore loses a whole gop of
    // pictures, and its rate is lower than the rate of the server.
    //
    // it is the explanation of a client that shows less frames per second
    // than the server encodes, on a network that has no loss at all.
    uint64_t undelivered_access_units = 0;
    // the number of the access units that were delivered.
    uint64_t delivered_access_units = 0;
};

// the outcome of a write to the socket of a client.
enum class vp_send_outcome {
    // the whole buffer was written.
    ok,
    // the client is too slow: the socket is full and the deadline expired.
    //
    // it is NOT a failure of the connection: the client is still there and
    // it will read the packets that are already in its receive buffer.
    // the CURRENT access unit is simply abandoned for that client.
    too_slow,
    // the connection is broken.
    failed
};

class vp_rtsp_server {
public:
    explicit vp_rtsp_server(const vp_rtsp_server_config& config = vp_rtsp_server_config());
    ~vp_rtsp_server();

    vp_rtsp_server(const vp_rtsp_server&) = delete;
    vp_rtsp_server& operator=(const vp_rtsp_server&) = delete;

    // mount a new stream on a path.
    // the path must start with a '/', for example "/live0".
    // returns false when the path is already used or invalid.
    bool mount(const std::string& path,
               vp_codec_type codec,
               int width,
               int height,
               int fps = 25,
               vp_sdp_track::vp_color_space color_space = vp_sdp_track::vp_color_space::UNSPECIFIED,
               bool full_range = false);

    // remove a mounted stream.
    void unmount(const std::string& path);

    // start the server (the listening thread).
    bool start();

    // stop the server and release every client.
    void stop();

    // true when the server is listening.
    bool is_running() const {
        std::lock_guard<std::mutex> guard(m_running_mutex);
        return m_running;
    }

    // update the parameter sets of a mounted stream.
    // the sets are used to build the sdp, a client joining later is able to
    // decode the stream from its very first packet.
    void update_param_sets(const std::string& path, const vp_param_sets& sets);

    // publish an access unit (annex-b) to the clients of a mounted stream.
    // returns the number of clients the packet was sent to.
    int write_packet(const std::string& path, const vp_media_packet& packet);

    // publish an access unit to a mounted stream.
    int write_packet(size_t stream_index, const vp_media_packet& packet);

    // enable or disable the injection of the parameter sets in band.
    // when enabled, the vps/sps/pps are inserted in front of every key frame,
    // so that a client joining the stream in the middle of a gop is able to
    // decode the stream from its very first packet.
    // it is enabled by default, it only adds a few bytes per key frame.
    void set_param_set_injection(bool enabled) { m_inject_param_sets = enabled; }

    // the statistics of a mounted stream.
    vp_rtsp_stream_stat stream_stat(const std::string& path) const;

    // the number of mounted streams.
    size_t stream_count() const;

    // the port the server listens on.
    int port() const { return m_config.port; }

private:
    // the internal representation of a mounted stream.
    struct vp_stream_entry {
        std::string path;
        vp_codec_type codec = vp_codec_type::unknown;
        int width = 0;
        int height = 0;
        int fps = 25;
        vp_param_sets param_sets;
        // the colour information of the pictures, it is declared in the sdp.
        vp_sdp_track::vp_color_space color_space = vp_sdp_track::vp_color_space::UNSPECIFIED;
        bool full_range = false;

        // the rtp state.
        uint16_t sequence = 0;
        uint32_t ssrc = 0;
        uint32_t timestamp = 0;

        // the origin of the rtp timeline: the publication of the first access
        // unit of the stream.
        //
        // the rtp timestamp of an access unit is the position of a virtual
        // clock that advances by one picture at every access unit and that is
        // pulled towards the wall clock. the timeline of the stream is
        // therefore the timeline of the publication, evenly spaced, and in
        // step with the real time: that is what a live client needs.
        std::chrono::steady_clock::time_point timestamp_origin;
        bool has_timestamp_origin = false;

        // true when the first access unit has been timestamped.
        bool has_timestamp = false;

        // the time of the last publication, it is used to measure the rate
        // of the publication.
        std::chrono::steady_clock::time_point last_publish_time;

        // the average of the intervals between the publications, in
        // microseconds.
        //
        // it is the REAL rate of the stream: the nominal frame rate that
        // comes from the source is not trusted, the source may declare a
        // rate it does not use. the client plays the pictures at the rate
        // the timeline describes, and the timeline must describe the rate
        // the pictures are really published at.
        uint64_t publish_interval_us = 0;

        uint64_t total_packets = 0;
        uint64_t total_bytes = 0;

        // the access units that were delivered to the clients, and the ones
        // that were not (a client that did not read them in time).
        //
        // they are the measurement of the "the client shows less frames per
        // second than the server encodes": the difference between the two
        // is the number of the access units that the client could not keep
        // up with.
        uint64_t delivered_access_units = 0;
        uint64_t undelivered_access_units = 0;

        // the clients subscribed to this stream.
        std::vector<int> clients;
    };

    // the internal representation of a client.
    struct vp_client_entry {
        bool used = false;
        int socket = -1;
        // the index of the stream the client is subscribed to.
        //
        // it is meaningful only when `subscribed` is true: a client that has
        // not sent a setup request yet is not subscribed to anything and it
        // must not receive any rtp packet.
        size_t stream_index = 0;
        // true when the client has completed a setup request and it may
        // receive the rtp packets of the stream.
        //
        // without this flag a client that only connects (or that only sends
        // an options request) would receive the whole stream: the default
        // value of `stream_index` is 0, which is the index of the first
        // mounted stream, so the check on the stream index alone does not
        // exclude the clients that never asked for the stream.
        bool subscribed = false;
        // true when the client has sent a play request.
        //
        // the rfc 2326 defines two states: a client that has sent a setup
        // request is subscribed to the stream, but the media is only
        // delivered after a play request. sending the packets between the
        // setup and the play fills the receive buffer of the client, and the
        // client may then drop the connection before it even sends the play
        // request.
        bool playing = false;
        // true when the client is waiting for the next key frame before the
        // delivery of the media starts.
        //
        // WHY:
        //
        // a client that joins a stream in the middle of a gop receives P
        // frames that reference pictures it does not have: the decoder of the
        // client reports "corrupt decoded frame" and conceals every macro
        // block of the pictures until the next key frame arrives.
        //
        // the standard behaviour of an rtsp server is to hold the delivery
        // of the media until the next key frame, so that the client starts
        // with a picture it can decode.
        bool waiting_key_frame = false;
        bool interleaved = true;
        int rtp_channel = 0;
        int rtcp_channel = 1;
        // the udp destination for the rtp packets.
        int udp_socket = -1;
        // the address of the peer, it is the destination of the udp packets.
        struct sockaddr_storage peer_addr;
        socklen_t peer_addr_len = 0;
        // the rtp and rtcp ports announced by the client (the `client_port`
        // parameter of the transport header), they are meaningful only for
        // the udp transport.
        int client_rtp_port = 0;
        int client_rtcp_port = 0;
        std::string session_id;
        // the generation of the client: it is the generation of the thread
        // that serves it. it is the guard against the stale joins (P14).
        uint64_t generation = 0;
    };

    // the listening and the client handling.
    void accept_loop();
    void client_loop(int client_index, uint64_t generation);
    // the body of the loop of a client: it is separated from client_loop
    // so that an exception cannot escape the thread (the P15 fix).
    void client_loop_body(int client_index, std::string& buffer);
    bool handle_client_request(vp_client_entry& client, const vp_rtsp_request& request,
                               std::string& response);
    void close_client(int client_index);

    // ------------------------------------------------------------------
    // the END of a client thread (the P14 fix).
    // ------------------------------------------------------------------
    //
    // it does THREE things, and they are ATOMIC (under the lock of the
    // clients):
    //
    //   1. it closes the client (the socket, the flags),
    //   2. it marks the slot of the thread as finished,
    //   3. it RELEASES the client slot, so that the accept loop can give
    //      it to another client.
    //
    // WHY THEY MUST BE ATOMIC (the race that CRASHED the sample):
    //
    // the old code did them in two steps, with the release of the client
    // slot in the middle:
    //
    //   close_client():  m_clients[i].used = false;      <- the slot is free
    //   ... the accept loop sees it, and it JOINS the thread ...
    //   m_client_threads[i].finished = true;              <- too late
    //
    // the accept loop joined a thread that was STILL RUNNING (it was the
    // one that was doing the marking), and the result was a std::terminate()
    // that killed the whole pipeline.
    //
    // the marking is done BEFORE the release of the client slot, and the
    // accept loop never joins a thread whose slot has been released: the
    // thread slot is reclaimed only when it is finished AND when it belongs
    // to the client that is being served.
    void finish_client(int client_index, uint64_t generation);

    // send the rtp packets to a client.
    vp_send_outcome send_packet_to_client(vp_client_entry& client,
                                          const std::vector<uint8_t>& rtp_packet);
    vp_send_outcome send_all(int socket, const void* data, size_t size);
    // the number of the bytes that are already queued in the send buffer of
    // the socket (-1 when it cannot be known).
    int queued_bytes(int socket) const;
    // the capacity of the send buffer of the socket (0 when it cannot be
    // known).
    int send_buffer_size(int socket) const;

    // build the rtp packets of an access unit.
    void packetize_access_unit(vp_stream_entry& stream, const vp_media_packet& packet,
                               std::vector<std::vector<uint8_t>>& out_packets);

    vp_rtsp_server_config m_config;

    // the state of the server (running or not, listening socket, accepting
    // thread).
    //
    // it is protected by a mutex because several destination nodes may
    // share the same server (they publish on the same port) and they start
    // it CONCURRENTLY, from their own threads: the check on `m_running` and
    // the binding of the port must be atomic.
    //
    // without this mutex, two nodes that publish on the same port both see
    // the server stopped and both try to bind the port: the second one
    // fails with EADDRINUSE and its stream is never published, although the
    // server of the port is perfectly fine.
    mutable std::mutex m_running_mutex;
    std::atomic<bool> m_running{false};
    int m_listen_socket = -1;
    std::thread m_accept_thread;

    // the mounted streams.
    mutable std::mutex m_streams_mutex;
    std::vector<vp_stream_entry> m_streams;

    // the clients.
    mutable std::mutex m_clients_mutex;
    std::vector<vp_client_entry> m_clients;

    // ------------------------------------------------------------------
    // THE THREADS OF THE CLIENTS (the P13 fix).
    // ------------------------------------------------------------------
    //
    // there is ONE thread per client, and the thread of a client that has
    // disconnected must be JOINED and its slot REUSED.
    //
    // WHY THE OLD CODE LEAKED:
    //
    // the threads were stored in a std::vector<std::thread> that was only
    // cleared in stop().  every connection appended a std::thread to it,
    // and the std::thread of a client that had disconnected was NEVER
    // joined and NEVER removed: the vector grew for ever.
    //
    // it is a small leak (a std::thread holds a few hundred bytes), but it
    // is a leak that grows with the number of connections, and the
    // connections of the clients of an rtsp server are frequent (every
    // player that is restarted is one).
    //
    // it is ALSO a resource leak: a std::thread that is not joined holds
    // the resources of the thread (its stack) until it is joined.
    //
    // the fix: the thread of a client is stored in the SLOT of the client,
    // and it is joined when the slot is reused.  the joining happens in
    // the thread of the NEXT connection (the accept loop), and not in the
    // thread of the client itself: a thread cannot join itself.
    // ------------------------------------------------------------------
    // the thread of a client.
    // ------------------------------------------------------------------
    //
    // THE SLOT OF THE THREAD IS NOT THE SLOT OF THE CLIENT (the P14 fix).
    //
    // WHY THEY MUST BE SEPARATED:
    //
    // the client and its thread have two DIFFERENT lifetimes:
    //
    //   - the CLIENT SLOT (m_clients) is freed when the client is closed:
    //     the slot can be given to another client,
    //   - the THREAD SLOT (m_client_threads) is freed when the THREAD
    //     itself has finished: it may still be running (it is the one
    //     that closes the client!), and its std::thread object can only
    //     be joined by ANOTHER thread.
    //
    // THE RACE OF THE OLD CODE (it CRASHED the sample):
    //
    //   1. the thread of the client 3 calls close_client(3): it sets
    //      m_clients[3].used = false,
    //   2. the accept loop sees the slot 3 free, and it OVERWRITES
    //      m_client_threads[3].thread with a new std::thread: the
    //      std::thread object of a RUNNING thread is destroyed, and the
    //      destructor of a joinable std::thread calls std::terminate(),
    //   3. the process DIES.
    //
    // the stack of the crash on the board:
    //
    //   terminate called without an active exception
    //   std::thread::join()
    //   vp_rtsp_server::accept_loop()
    //
    // THE FIX:
    //
    // the two pools are SEPARATE, and the thread pool only GROWS: a
    // thread slot is reused only when the thread that owned it has
    // REALLY finished (the flag is set by the thread itself, under the
    // lock, just before it returns).
    //
    // the accept loop NEVER destroys a joinable std::thread: it joins
    // the finished ones, and it creates a new slot when there is no
    // finished one.
    struct vp_client_thread {
        std::thread thread;
        // true when the thread has finished and its std::thread object can
        // be joined by the accept loop.
        bool finished = false;
        // the generation of the client that this thread served: it is the
        // identity of the client, and it makes the end of the thread
        // idempotent.
        uint64_t generation = 0;
    };
    std::vector<vp_client_thread> m_client_threads;
    // the number of the clients that the server has served: it is the
    // generation of the NEXT client.
    uint64_t m_client_generation = 0;

    // the mutexes that serialize the writes to the sockets of the clients.
    //
    // the rtsp responses and the interleaved rtp packets are written to the
    // same socket by two different threads (the client thread and the thread
    // that publishes the stream). without this mutex the writes may be
    // interleaved, and the header of an interleaved frame may be split in
    // the middle by a response: the client would then be unable to parse the
    // stream any more.
    //
    // the mutexes are held in a separate vector because the client entries
    // are resized (and therefore copied) when the server is constructed.
    std::vector<std::unique_ptr<std::mutex>> m_client_send_mutexes;

    // the counters used to generate the ssrc values.
    std::atomic<uint32_t> m_ssrc_counter{0x12345678};

    // inject the parameter sets in band in front of the key frames.
    bool m_inject_param_sets = true;
};

using vp_rtsp_server_ptr = std::shared_ptr<vp_rtsp_server>;

} // namespace vp_media
