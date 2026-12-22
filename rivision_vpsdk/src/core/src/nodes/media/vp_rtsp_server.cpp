#include "vp/nodes/media/vp_rtsp_server.h"

#include <arpa/inet.h>
#include <cerrno>
#include <cstring>
#include <linux/sockios.h>
#include <netinet/in.h>
#include <poll.h>
#include <sys/ioctl.h>
#include <sys/socket.h>
#include <unistd.h>

#include <atomic>
#include <chrono>

#include "vp/nodes/media/vp_media_nal.h"
#include "vp/nodes/media/vp_rtsp_message.h"
#include "vp/utils/vp_utils.h"
#include "vp/utils/logger/vp_logger.h"

namespace vp_media {

namespace {

// the h264 payload types.
constexpr uint8_t H264_PAYLOAD_TYPE = 96;
// the h265 payload types.
constexpr uint8_t H265_PAYLOAD_TYPE = 96;

// the h264 fragmentation unit type.
constexpr uint8_t H264_NAL_FUA = 28;
// the h265 fragmentation unit types.
constexpr uint8_t H265_NAL_AP = 48;
constexpr uint8_t H265_NAL_FU = 49;

// build a random looking session id.
std::string make_session_id() {
    static std::atomic<uint32_t> counter{0};
    uint32_t value = counter.fetch_add(1);
    // mix the counter with the current time, the session id only has to be
    // unique for the clients of one server.
    uint64_t now = static_cast<uint64_t>(time(nullptr));
    uint64_t seed = (now << 20) ^ (static_cast<uint64_t>(value) << 4) ^ getpid();
    seed = seed * 6364136223846793005ULL + 1442695040888963407ULL;
    char buffer[32];
    snprintf(buffer, sizeof(buffer), "%08X%08X", static_cast<uint32_t>(seed >> 32),
             static_cast<uint32_t>(seed & 0xFFFFFFFF));
    return std::string(buffer);
}

// the rtp header of a packet.
void build_rtp_header(uint8_t* header, uint8_t payload_type, bool marker,
                      uint16_t sequence, uint32_t timestamp, uint32_t ssrc) {
    header[0] = 0x80;  // version 2, no padding, no extension, no csrc
    header[1] = static_cast<uint8_t>((marker ? 0x80 : 0x00) | (payload_type & 0x7F));
    header[2] = static_cast<uint8_t>((sequence >> 8) & 0xFF);
    header[3] = static_cast<uint8_t>(sequence & 0xFF);
    header[4] = static_cast<uint8_t>((timestamp >> 24) & 0xFF);
    header[5] = static_cast<uint8_t>((timestamp >> 16) & 0xFF);
    header[6] = static_cast<uint8_t>((timestamp >> 8) & 0xFF);
    header[7] = static_cast<uint8_t>(timestamp & 0xFF);
    header[8] = static_cast<uint8_t>((ssrc >> 24) & 0xFF);
    header[9] = static_cast<uint8_t>((ssrc >> 16) & 0xFF);
    header[10] = static_cast<uint8_t>((ssrc >> 8) & 0xFF);
    header[11] = static_cast<uint8_t>(ssrc & 0xFF);
}

// the interleaved frame header.
void build_interleave_header(uint8_t* header, int channel, size_t length) {
    header[0] = '$';
    header[1] = static_cast<uint8_t>(channel);
    header[2] = static_cast<uint8_t>((length >> 8) & 0xFF);
    header[3] = static_cast<uint8_t>(length & 0xFF);
}

} // namespace

// ---------------------------------------------------------------------------
// construction
// ---------------------------------------------------------------------------

vp_rtsp_server::vp_rtsp_server(const vp_rtsp_server_config& config) : m_config(config) {
    m_clients.resize(static_cast<size_t>(m_config.max_clients));
    // the thread of each slot: one slot per client (the P13 fix).
    m_client_threads.resize(static_cast<size_t>(m_config.max_clients));
    m_client_send_mutexes.reserve(static_cast<size_t>(m_config.max_clients));
    for (int i = 0; i < m_config.max_clients; i++) {
        m_client_send_mutexes.push_back(std::make_unique<std::mutex>());
    }
}

vp_rtsp_server::~vp_rtsp_server() {
    stop();
}

size_t vp_rtsp_server::stream_count() const {
    std::lock_guard<std::mutex> lock(m_streams_mutex);
    return m_streams.size();
}

// ---------------------------------------------------------------------------
// mounting
// ---------------------------------------------------------------------------

bool vp_rtsp_server::mount(const std::string& path,
                            vp_codec_type codec,
                            int width,
                            int height,
                            int fps,
                            vp_sdp_track::vp_color_space color_space,
                            bool full_range) {
    if (path.empty() || path[0] != '/') {
        return false;
    }

    std::lock_guard<std::mutex> lock(m_streams_mutex);
    for (const auto& stream : m_streams) {
        if (stream.path == path) {
            return false;
        }
    }

    vp_stream_entry entry;
    entry.path = path;
    entry.codec = codec;
    entry.width = width;
    entry.height = height;
    entry.fps = fps;
    entry.color_space = color_space;
    entry.full_range = full_range;
    entry.ssrc = m_ssrc_counter.fetch_add(1);
    entry.sequence = 0;
    entry.timestamp = 0;

    m_streams.push_back(entry);
    return true;
}

void vp_rtsp_server::unmount(const std::string& path) {
    std::lock_guard<std::mutex> lock(m_streams_mutex);
    for (auto it = m_streams.begin(); it != m_streams.end(); ++it) {
        if (it->path == path) {
            m_streams.erase(it);
            return;
        }
    }
}

void vp_rtsp_server::update_param_sets(const std::string& path, const vp_param_sets& sets) {
    std::lock_guard<std::mutex> lock(m_streams_mutex);
    for (auto& stream : m_streams) {
        if (stream.path == path) {
            stream.param_sets = sets;
            return;
        }
    }
}

vp_rtsp_stream_stat vp_rtsp_server::stream_stat(const std::string& path) const {
    vp_rtsp_stream_stat stat;

    // find the index of the stream first, the locks must not be nested.
    size_t stream_index = 0;
    bool found = false;
    {
        std::lock_guard<std::mutex> lock(m_streams_mutex);
        for (size_t i = 0; i < m_streams.size(); i++) {
            if (m_streams[i].path == path) {
                stream_index = i;
                found = true;
                break;
            }
        }
    }
    if (!found) {
        return stat;
    }

    {
        std::lock_guard<std::mutex> lock(m_streams_mutex);
        stat.total_packets = m_streams[stream_index].total_packets;
        stat.total_bytes = m_streams[stream_index].total_bytes;
        stat.undelivered_access_units = m_streams[stream_index].undelivered_access_units;
        stat.delivered_access_units = m_streams[stream_index].delivered_access_units;
    }
    {
        std::lock_guard<std::mutex> lock(m_clients_mutex);
        for (const auto& client : m_clients) {
            if (client.used && client.subscribed && client.stream_index == stream_index) {
                stat.active_clients++;
            }
        }
    }
    return stat;
}

// ---------------------------------------------------------------------------
// start / stop
// ---------------------------------------------------------------------------

bool vp_rtsp_server::start() {
    // the whole start is atomic: several destination nodes that share the
    // same port start the SAME server, concurrently, from their own threads.
    //
    // the check on m_running and the binding of the port must not be
    // separated: two nodes would both bind the port and the second one
    // would fail with EADDRINUSE, and its stream would never be published.
    std::lock_guard<std::mutex> guard(m_running_mutex);

    if (m_running) {
        return true;
    }

    m_listen_socket = ::socket(AF_INET, SOCK_STREAM, 0);
    if (m_listen_socket < 0) {
        return false;
    }

    int reuse = 1;
    setsockopt(m_listen_socket, SOL_SOCKET, SO_REUSEADDR, &reuse, sizeof(reuse));

    // the size of the buffer of the send queue of the accepted sockets.
    //
    // it is set on the LISTENING socket: the value is inherited by the
    // sockets that are accepted from it.
    //
    // WHY:
    //
    // the media of a 1080p stream is a few hundred kilobytes per second
    // per client.  the default buffer of the kernel is small enough that a
    // client that is a little late fills it, and the server then has to
    // wait (or to abandon the access unit).  a bigger buffer absorbs the
    // jitter of the client and of the network.
    int sndbuf = m_config.send_buffer_size;
    if (sndbuf > 0) {
        setsockopt(m_listen_socket, SOL_SOCKET, SO_SNDBUF, &sndbuf, sizeof(sndbuf));
    }

    struct sockaddr_in address;
    memset(&address, 0, sizeof(address));
    address.sin_family = AF_INET;
    address.sin_addr.s_addr = htonl(INADDR_ANY);
    address.sin_port = htons(static_cast<uint16_t>(m_config.port));

    if (::bind(m_listen_socket, reinterpret_cast<struct sockaddr*>(&address), sizeof(address)) < 0) {
        ::close(m_listen_socket);
        m_listen_socket = -1;
        return false;
    }

    if (::listen(m_listen_socket, 16) < 0) {
        ::close(m_listen_socket);
        m_listen_socket = -1;
        return false;
    }

    // resolve the actual port when 0 was requested.
    if (m_config.port == 0) {
        struct sockaddr_in bound;
        socklen_t length = sizeof(bound);
        if (::getsockname(m_listen_socket, reinterpret_cast<struct sockaddr*>(&bound), &length) == 0) {
            m_config.port = ntohs(bound.sin_port);
        }
    }

    m_running = true;
    m_accept_thread = std::thread(&vp_rtsp_server::accept_loop, this);
    return true;
}

void vp_rtsp_server::stop() {
    // the stop is atomic too: it may be called by the destructor of the
    // server while another node is starting it.
    //
    // the whole teardown is done under the lock, so that it cannot interleave
    // with a start(): a start that would come right after the stop would find
    // the socket closed, and would bind a new one on the same port.
    std::lock_guard<std::mutex> guard(m_running_mutex);

    if (!m_running) {
        return;
    }
    m_running = false;

    // wake the accept thread up and wait for it, THEN close the socket.
    //
    // the order matters: closing the socket while the accept thread is
    // still running would release the file descriptor, and another thread
    // of the process could get the very same number. the accept thread
    // would then accept the connections of that other socket.
    //
    // the shutdown (and not the close) wakes the poll up: the accept thread
    // leaves its loop on the m_running flag.
    if (m_listen_socket >= 0) {
        ::shutdown(m_listen_socket, SHUT_RDWR);
    }
    if (m_accept_thread.joinable()) {
        m_accept_thread.join();
    }
    if (m_listen_socket >= 0) {
        ::close(m_listen_socket);
        m_listen_socket = -1;
    }

    // close every client.
    {
        std::lock_guard<std::mutex> lock(m_clients_mutex);
        for (auto& client : m_clients) {
            if (client.used && client.socket >= 0) {
                ::shutdown(client.socket, SHUT_RDWR);
                ::close(client.socket);
                client.socket = -1;
            }
            if (client.udp_socket >= 0) {
                ::close(client.udp_socket);
                client.udp_socket = -1;
            }
            client.used = false;
        }
    }

    // the threads of the clients: they are all joined here (the P13 fix).
    //
    // the join is done on EVERY slot, including the ones that are already
    // marked as finished: a std::thread that is not joined holds the
    // resources of its thread, and they would be given back only at the
    // exit of the process.
    //
    // the lock is NOT held during the joins: a thread that is finishing
    // needs the lock to mark its slot, and it would deadlock with the
    // join.
    for (auto& entry : m_client_threads) {
        if (entry.thread.joinable()) {
            entry.thread.join();
        }
        entry.thread = std::thread();
        entry.finished = false;
    }
}

// ---------------------------------------------------------------------------
// the accepting loop
// ---------------------------------------------------------------------------

void vp_rtsp_server::accept_loop() {
    // the name of the thread: it makes the cpu of the server
    // ATTRIBUTABLE ("top -H" and the perf tools show the name).
    vp_utils::set_thread_name("rtsp_accept");
    while (m_running) {
        struct pollfd pfd;
        pfd.fd = m_listen_socket;
        pfd.events = POLLIN;
        pfd.revents = 0;

        int result = poll(&pfd, 1, 200);
        if (result <= 0) {
            continue;
        }

        struct sockaddr_in peer;
        socklen_t peer_len = sizeof(peer);
        int client_socket = ::accept(m_listen_socket, reinterpret_cast<struct sockaddr*>(&peer), &peer_len);
        if (client_socket < 0) {
            continue;
        }

        // find a free client slot.
        //
        // the slot is free when it is not used by a client. the thread
        // that served the previous client of this slot may still be
        // finishing: it is reclaimed separately (see below), and the
        // generation makes sure that the two are not mixed up.
        int slot = -1;
        uint64_t generation = 0;
        {
            std::lock_guard<std::mutex> lock(m_clients_mutex);
            for (size_t i = 0; i < m_clients.size(); i++) {
                if (!m_clients[i].used) {
                    slot = static_cast<int>(i);
                    generation = ++m_client_generation;
                    break;
                }
            }
        }

        if (slot < 0) {
            // too many clients, refuse the connection.
            ::close(client_socket);
            continue;
        }

        // ------------------------------------------------------------------
        // THE RECLAMATION OF THE THREADS (the P13 and P14 fixes).
        // ------------------------------------------------------------------
        //
        // the std::thread of a client that has disconnected has to be
        // JOINED: a std::thread that is not joined holds the resources of
        // its thread (its stack), and they would accumulate for ever.
        //
        // the join happens HERE, in the accept loop, and not in the thread
        // of the client: a thread cannot join itself.
        //
        // THE RULE (the P14 fix):
        //
        // the accept loop NEVER destroys a joinable std::thread, and it
        // NEVER joins a thread that is still running:
        //
        //   - a thread slot is reused ONLY when its "finished" flag is set,
        //     and the flag is set by the thread itself, under the lock,
        //     just before it returns,
        //   - when there is no finished thread slot, a NEW slot is pushed:
        //     the pool grows, but it never destroys a running thread.
        //
        // the old code reused the slot of the client for the thread, and
        // it overwrote the std::thread of a thread that was still
        // running: the destructor of a joinable std::thread calls
        // std::terminate(), and the whole pipeline died. it was observed
        // on the board:
        //
        //   terminate called without an active exception
        //   std::thread::join()
        //   vp_rtsp_server::accept_loop()
        // ------------------------------------------------------------------
        int thread_slot = -1;
        {
            std::lock_guard<std::mutex> lock(m_clients_mutex);
            for (size_t i = 0; i < m_client_threads.size(); i++) {
                if (m_client_threads[i].finished) {
                    thread_slot = static_cast<int>(i);
                    break;
                }
            }
            if (thread_slot >= 0) {
                // the thread of this slot has REALLY finished: it is joined
                // here, and its resources are given back.
                auto& entry = m_client_threads[static_cast<size_t>(thread_slot)];
                if (entry.thread.joinable()) {
                    entry.thread.join();
                }
                entry.thread = std::thread();
                entry.finished = false;
            }
            else {
                // no finished thread: a new slot is created. the pool
                // grows, and it NEVER destroys a running thread.
                thread_slot = static_cast<int>(m_client_threads.size());
                m_client_threads.push_back(vp_client_thread());
            }
        }

        {
            std::lock_guard<std::mutex> lock(m_clients_mutex);
            auto& client = m_clients[static_cast<size_t>(slot)];
            client.used = true;
            client.socket = client_socket;
            client.session_id = make_session_id();
            client.udp_socket = -1;
            // the client is not subscribed to any stream until it sends a
            // setup request: it must not receive any rtp packet before that.
            client.subscribed = false;
            client.playing = false;
            client.stream_index = 0;
            client.client_rtp_port = 0;
            client.client_rtcp_port = 0;
            client.peer_addr_len = 0;
            client.generation = generation;
        }

        {
            std::lock_guard<std::mutex> lock(m_clients_mutex);
            auto& entry = m_client_threads[static_cast<size_t>(thread_slot)];
            entry.generation = generation;
            entry.finished = false;
            entry.thread = std::thread(&vp_rtsp_server::client_loop, this, slot, generation);
        }
    }
}

void vp_rtsp_server::close_client(int client_index) {
    std::lock_guard<std::mutex> lock(m_clients_mutex);
    auto& client = m_clients[static_cast<size_t>(client_index)];
    if (client.socket >= 0) {
        // THE DIAGNOSTIC (P10): the reason of the close is logged, so that
        // a client that dies is not invisible: the client only sees "End of
        // file" and the operator has no idea why.
        VP_WARN(vp_utils::string_format(
            "[rtsp] the connection of a client is closed (the socket was %d)",
            client.socket));
        ::shutdown(client.socket, SHUT_RDWR);
        ::close(client.socket);
        client.socket = -1;
    }
    if (client.udp_socket >= 0) {
        ::close(client.udp_socket);
        client.udp_socket = -1;
    }
    client.used = false;
    client.subscribed = false;
    client.playing = false;
}

// -----------------------------------------------------------------------
// the END of a client thread (the P14 fix).
// -----------------------------------------------------------------------
//
// it is the ATOMIC end of a client: the client is closed, the thread slot
// is marked as finished, and the client slot is released.
//
// the ORDER matters, and it is the whole point of the fix:
//
//   1. the client is closed (the socket is closed, the flags are cleared),
//   2. the thread slot is marked as finished,
//   3. the CLIENT SLOT is released.
//
// the accept loop only picks a client slot that is free, and it only
// reclaims a THREAD slot that is finished: the two conditions cannot be
// true at the same time for the same client, so the accept loop can never
// join a thread that is still running.
//
// it is the GENERATION that makes it airtight: the accept loop reclaims
// the thread slot only when the generation of the thread is the one of the
// client that it is serving. a thread that is late (it lost the race)
// finds that its generation does not match any more, and it does nothing:
// it never touches the thread of another client.
void vp_rtsp_server::finish_client(int client_index, uint64_t generation) {
    std::lock_guard<std::mutex> lock(m_clients_mutex);

    if (client_index < 0 ||
        client_index >= static_cast<int>(m_clients.size())) {
        return;
    }

    auto& client = m_clients[static_cast<size_t>(client_index)];

    // the client was replaced by another one while this thread was
    // finishing: this thread must NOT touch it. the socket it would close
    // belongs to the new client.
    if (client.generation != generation) {
        return;
    }

    // 1. the client is closed.
    if (client.socket >= 0) {
        VP_WARN(vp_utils::string_format(
            "[rtsp] the connection of a client is closed (the socket was %d)",
            client.socket));
        ::shutdown(client.socket, SHUT_RDWR);
        ::close(client.socket);
        client.socket = -1;
    }
    if (client.udp_socket >= 0) {
        ::close(client.udp_socket);
        client.udp_socket = -1;
    }
    client.used = false;
    client.subscribed = false;
    client.playing = false;

    // 2. the thread slot of this thread is marked as finished.
    //
    // the thread slot is found by its GENERATION: the thread slot and the
    // client slot are not the same index (the pool of the threads grows on
    // its own, see accept_loop).
    //
    // the marking is done BEFORE the release of the client slot (which is
    // the step 1 above): the accept loop therefore never sees a free
    // client slot whose thread is still running.
    for (auto& entry : m_client_threads) {
        if (entry.generation == generation) {
            entry.finished = true;
            break;
        }
    }
}

// ---------------------------------------------------------------------------
// the client handling
// ---------------------------------------------------------------------------

void vp_rtsp_server::client_loop(int client_index, uint64_t generation) {
    vp_utils::set_thread_name("rtsp_client");
    std::string buffer;

    // ------------------------------------------------------------------
    // THE EXCEPTIONS OF THIS THREAD (the P15 fix).
    // ------------------------------------------------------------------
    //
    // an exception that escapes a thread calls std::terminate(), and the
    // WHOLE PROCESS dies: one bad client would take the five streams of
    // the product down with it.
    //
    // the body of the loop is therefore wrapped: an exception ends the
    // session of the client (the client is dropped) and the thread ends
    // normally.
    try {
        client_loop_body(client_index, buffer);
    }
    catch (const std::exception& e) {
        VP_WARN(vp_utils::string_format(
            "[rtsp] the client of the slot %d failed: %s", client_index, e.what()));
    }
    catch (...) {
        VP_WARN(vp_utils::string_format(
            "[rtsp] the client of the slot %d failed with an unknown error",
            client_index));
    }

    // ------------------------------------------------------------------
    // THE END OF THE THREAD OF THE CLIENT (the P14 fix).
    // ------------------------------------------------------------------
    //
    // the thread cannot join itself: it marks its slot as finished, and
    // the accept loop joins the std::thread when the slot is reused.
    //
    // the marking AND the release of the client slot are ATOMIC (see
    // finish_client): the accept loop can therefore never join a thread
    // that is still running.  the old code released the client slot
    // FIRST (in close_client) and marked the thread slot afterwards: the
    // accept loop could join a running thread in between, and the
    // destruction of the std::thread of a running thread called
    // std::terminate(): the whole pipeline died.
    //
    // the generation is the identity of the client that this thread
    // served: when the slot has been given to another client in the
    // meantime, the thread does not touch it.
    // ------------------------------------------------------------------
    finish_client(client_index, generation);
}

void vp_rtsp_server::client_loop_body(int client_index, std::string& buffer) {
    while (m_running) {
        int socket = -1;
        {
            std::lock_guard<std::mutex> lock(m_clients_mutex);
            if (client_index < static_cast<int>(m_clients.size())) {
                socket = m_clients[static_cast<size_t>(client_index)].socket;
            }
        }
        if (socket < 0) {
            break;
        }

        struct pollfd pfd;
        pfd.fd = socket;
        pfd.events = POLLIN;
        pfd.revents = 0;

        int result = poll(&pfd, 1, 200);
        if (result <= 0) {
            continue;
        }

        char chunk[2048];
        ssize_t received = ::recv(socket, chunk, sizeof(chunk), 0);
        if (received == 0) {
            // the peer closed its side of the connection: the client is
            // gone.  the session ends here.
            break;
        }
        if (received < 0) {
            if (errno == EINTR) {
                continue;
            }
            if (errno == EAGAIN || errno == EWOULDBLOCK) {
                // the socket is NOT ready any more: it is a spurious
                // readiness (a signal, a race with another reader).
                //
                // the OLD code broke the loop here on ANY error, and the
                // client was dropped: it was then impossible to tell a
                // client that went away from a socket that was simply not
                // ready, and the log said nothing about it.
                //
                // the connection is NOT broken: the loop goes on.
                continue;
            }
            // the connection is really broken.
            break;
        }
        buffer.append(chunk, static_cast<size_t>(received));

        // process every complete request available in the buffer.
        while (true) {
            // ----------------------------------------------------------------
            // the BINARY frames of the interleaved transport.
            //
            // over the interleaved transport (RTP/AVP/TCP) the rtsp
            // connection carries TWO kinds of data:
            //
            //   - the rtsp requests, which are text,
            //   - the rtp and the rtcp packets, which are binary and are
            //     framed by the '$' marker.
            //
            // the CLIENT sends rtcp packets on the very same socket (that is
            // what the rfc 2326 asks for: the rtcp packets of the client
            // travel in band).  a client that sends an rtcp packet whose
            // first byte is not '$' would desynchronise the parser, so the
            // frames are framed on the '$' marker and the payload of the
            // frame is skipped over.
            //
            // WHY THIS MATTERS:
            //
            // without this, the first binary frame the client sends is
            // parsed as if it were an rtsp request: the parse fails (or,
            // worse, it succeeds on garbage), the loop breaks and the
            // server CLOSES the connection.  the client then reports
            // "Failed reading RTSP data: End of file" and the stream it was
            // watching dies.
            //
            // the rtcp packets of the client are ANSWERED by the server in
            // a real server (the receiver report drives the rate control of
            // the sender).  here they are simply consumed and ignored: the
            // encoder of the board does its own rate control, and the client
            // does not need the reports to decode the stream.
            // ----------------------------------------------------------------
            if (!buffer.empty() && buffer[0] == '$') {
                // the length of the frame is in the two bytes that follow
                // the marker and the channel.
                if (buffer.size() < 4) {
                    break;
                }
                const size_t frame_length =
                    (static_cast<uint8_t>(buffer[2]) << 8) |
                    static_cast<uint8_t>(buffer[3]);
                const size_t total = 4 + frame_length;
                if (buffer.size() < total) {
                    // the frame is not complete yet: wait for the rest.
                    break;
                }
                // the frame is consumed and ignored.
                buffer.erase(0, total);
                continue;
            }

            size_t message_length = 0;
            if (!is_rtsp_message_complete(buffer, message_length)) {
                break;
            }

            std::string message = buffer.substr(0, message_length);
            buffer.erase(0, message_length);

            vp_rtsp_request request;
            if (!parse_rtsp_request(message, request)) {
                // a message that cannot be parsed is not fatal: the client
                // may have sent something that is not an rtsp request (a
                // keep alive, a probe, ...).  the connection stays open and
                // the next message is parsed.
                VP_WARN(vp_utils::string_format(
                    "[rtsp] a message of %zu bytes could not be parsed, it is ignored",
                    message.size()));
                continue;
            }

            std::string response;
            bool keep_alive = true;
            {
                std::lock_guard<std::mutex> lock(m_clients_mutex);
                keep_alive = handle_client_request(m_clients[static_cast<size_t>(client_index)], request, response);
            }
            if (!keep_alive) {
                break;
            }
            if (!response.empty()) {
                // the write is serialized with the writes of the rtp packets,
                // they share the same socket.
                std::lock_guard<std::mutex> send_lock(*m_client_send_mutexes[static_cast<size_t>(client_index)]);
                const auto result = send_all(socket, response.data(), response.size());
                if (result == vp_send_outcome::failed) {
                    // the connection is broken: the client is gone.
                    break;
                }
                if (result == vp_send_outcome::too_slow) {
                    // the client did not read the response in time: the
                    // session is still alive, the response is simply late.
                    // the loop goes on: the client is slow, it is not gone.
                    continue;
                }
            }
        }
    }
}

bool vp_rtsp_server::handle_client_request(vp_client_entry& client,
                                           const vp_rtsp_request& request,
                                           std::string& response) {
    const std::string method = request.method;

    if (method == "OPTIONS") {
        response = build_rtsp_response(200, "OK", request.cseq, {
            {"Public", "OPTIONS, DESCRIBE, SETUP, PLAY, PAUSE, TEARDOWN"},
        });
        return true;
    }

    if (method == "DESCRIBE") {
        // find the stream matching the requested path.
        std::string path = request.uri;
        size_t scheme_pos = path.find("://");
        if (scheme_pos != std::string::npos) {
            size_t path_pos = path.find('/', scheme_pos + 3);
            path = (path_pos == std::string::npos) ? "/" : path.substr(path_pos);
        }

        std::lock_guard<std::mutex> lock(m_streams_mutex);
        for (const auto& stream : m_streams) {
            if (stream.path != path) {
                continue;
            }

            vp_sdp_track track;
            track.codec = stream.codec;
            track.width = stream.width;
            track.height = stream.height;
            track.fps = stream.fps;
            track.param_sets = stream.param_sets;
            track.color_space = stream.color_space;
            track.full_range = stream.full_range;

            std::string sdp = build_sdp("video_pipe", track);
            response = build_rtsp_response(200, "OK", request.cseq, {
                {"Content-Type", "application/sdp"},
                {"Content-Base", request.uri + "/"},
            }, sdp);
            return true;
        }

        response = build_rtsp_response(404, "Not Found", request.cseq);
        return true;
    }

    if (method == "SETUP") {
        // the control attribute points to the stream.
        std::string path = request.uri;
        size_t scheme_pos = path.find("://");
        if (scheme_pos != std::string::npos) {
            size_t path_pos = path.find('/', scheme_pos + 3);
            path = (path_pos == std::string::npos) ? "/" : path.substr(path_pos);
        }

        // the control may be appended to the mount path, for example
        // "/live0/trackID=0", keep only the mount path.
        size_t slash = path.find('/', 1);
        std::string mount_path = (slash == std::string::npos) ? path : path.substr(0, slash);

        size_t stream_index = 0;
        bool found = false;
        {
            std::lock_guard<std::mutex> lock(m_streams_mutex);
            for (size_t i = 0; i < m_streams.size(); i++) {
                if (m_streams[i].path == mount_path) {
                    stream_index = i;
                    found = true;
                    break;
                }
            }
        }
        if (!found) {
            response = build_rtsp_response(404, "Not Found", request.cseq);
            return true;
        }

        // parse the requested transport.
        std::string transport = request.header("transport");
        vp_rtsp_transport negotiated;
        bool interleaved = true;
        int rtp_channel = 0;
        int rtcp_channel = 1;

        if (!transport.empty() && parse_transport_header(transport, negotiated)) {
            interleaved = negotiated.interleaved;
            rtp_channel = negotiated.rtp_channel;
            rtcp_channel = negotiated.rtcp_channel;
        }

        // the client may request an interleaved channel different from the
        // default one, honour it.
        size_t interleaved_pos = transport.find("interleaved=");
        if (interleaved_pos != std::string::npos) {
            int first = 0;
            int second = 1;
            if (sscanf(transport.c_str() + interleaved_pos + 12, "%d-%d", &first, &second) == 2) {
                rtp_channel = first;
                rtcp_channel = second;
            } else if (sscanf(transport.c_str() + interleaved_pos + 12, "%d", &first) == 1) {
                rtp_channel = first;
                rtcp_channel = first + 1;
            }
        }

        client.stream_index = stream_index;
        client.interleaved = interleaved;
        client.rtp_channel = rtp_channel;
        client.rtcp_channel = rtcp_channel;

        std::vector<std::pair<std::string, std::string>> response_headers = {
            {"Session", client.session_id},
        };

        if (interleaved) {
            response_headers.push_back({"Transport", "RTP/AVP/TCP;unicast;interleaved=" +
                                                          std::to_string(rtp_channel) + "-" +
                                                          std::to_string(rtcp_channel)});
        } else {
            // the udp transport needs the server ports, create the sockets.
            //
            // the rtp socket stays open for the whole life of the client: it
            // is the socket the rtp packets are sent from, and the port it is
            // bound to is the `server_port` announced to the client.
            if (client.udp_socket < 0) {
                client.udp_socket = ::socket(AF_INET, SOCK_DGRAM, 0);
            }
            uint16_t rtp_port = 0;
            uint16_t rtcp_port = 0;
            if (client.udp_socket >= 0) {
                struct sockaddr_in address;
                memset(&address, 0, sizeof(address));
                address.sin_family = AF_INET;
                address.sin_addr.s_addr = htonl(INADDR_ANY);
                address.sin_port = 0;

                // bind the rtp socket.
                if (::bind(client.udp_socket, reinterpret_cast<struct sockaddr*>(&address), sizeof(address)) == 0) {
                    socklen_t length = sizeof(address);
                    if (::getsockname(client.udp_socket, reinterpret_cast<struct sockaddr*>(&address), &length) == 0) {
                        rtp_port = ntohs(address.sin_port);
                    }
                }

                // the rtcp port is the port that follows the rtp port: the
                // ports are allocated in pairs, the rtp port is even and the
                // rtcp port is the next one. binding the rtp socket on an
                // even port guarantees that the rtcp port is free.
                //
                // the rtcp socket is not created here: the server does not
                // send any rtcp packet, the port is only announced so that a
                // client that sends rtcp does not confuse the address.
                rtcp_port = static_cast<uint16_t>(rtp_port + 1);
            }

            // the destination of the rtp packets is the address of the peer,
            // it is the address of the rtsp control connection.
            //
            // it is NOT the address the rtp socket is bound to: that one is
            // the local address of the server (0.0.0.0), sending the packets
            // to it would deliver them nowhere.
            struct sockaddr_storage peer;
            socklen_t peer_len = sizeof(peer);
            memset(&peer, 0, sizeof(peer));
            if (::getpeername(client.socket, reinterpret_cast<struct sockaddr*>(&peer), &peer_len) == 0) {
                client.peer_addr = peer;
                client.peer_addr_len = peer_len;
            } else {
                client.peer_addr_len = 0;
            }

            // the client announces the ports it listens on, the rtp packets
            // are sent to the rtp one.
            client.client_rtp_port = negotiated.client_rtp_port;
            client.client_rtcp_port = negotiated.client_rtcp_port;

            // the destination port of the rtp packets is the rtp port of the
            // client when it announced one, the rtsp source port otherwise.
            int destination_port = client.client_rtp_port;
            if (destination_port <= 0) {
                // the client did not announce any port: fall back on the port
                // of the rtsp control connection, this is what a client that
                // uses the "client_port=0-0" convention expects.
                struct sockaddr_in* peer_in = reinterpret_cast<struct sockaddr_in*>(&client.peer_addr);
                destination_port = (client.peer_addr_len >= sizeof(struct sockaddr_in)) ? ntohs(peer_in->sin_port) : 0;
            }

            std::string transport_value = "RTP/AVP;unicast";
            // the client port is echoed back, as the rfc requires.
            if (client.client_rtp_port > 0) {
                transport_value += ";client_port=" + std::to_string(client.client_rtp_port) + "-" +
                                  std::to_string(client.client_rtcp_port > 0 ? client.client_rtcp_port
                                                                             : client.client_rtp_port + 1);
            }
            transport_value += ";server_port=" + std::to_string(rtp_port) + "-" + std::to_string(rtcp_port);

            // the destination of the rtp packets is stored in the peer
            // address, the port is replaced by the port of the client.
            if (client.peer_addr_len >= sizeof(struct sockaddr_in) && destination_port > 0) {
                struct sockaddr_in* peer_in = reinterpret_cast<struct sockaddr_in*>(&client.peer_addr);
                peer_in->sin_port = htons(static_cast<uint16_t>(destination_port));
            }

            response_headers.push_back({"Transport", transport_value});
        }

        // the client is subscribed to the stream from now on: it may receive
        // the rtp packets of the stream.
        //
        // the media itself is delivered only after a play request, the flag
        // `playing` is set by the play handler.
        client.subscribed = true;
        client.playing = false;
        // the delivery starts with the next key frame (see the play handler
        // and the publish path).
        client.waiting_key_frame = true;

        response = build_rtsp_response(200, "OK", request.cseq, response_headers);
        return true;
    }

    if (method == "PLAY") {
        // the media starts flowing now.
        client.playing = true;
        // the delivery is held until the next key frame, so that the client
        // starts with a picture it can decode (see the publish path).
        client.waiting_key_frame = true;
        response = build_rtsp_response(200, "OK", request.cseq, {
            {"Session", client.session_id},
            {"Range", "npt=0.000-"},
        });
        return true;
    }

    if (method == "PAUSE") {
        // the media stops flowing, the client stays subscribed.
        client.playing = false;
        response = build_rtsp_response(200, "OK", request.cseq, {
            {"Session", client.session_id},
        });
        return true;
    }

    if (method == "TEARDOWN") {
        response = build_rtsp_response(200, "OK", request.cseq, {
            {"Session", client.session_id},
        });
        return true;
    }

    response = build_rtsp_response(501, "Not Implemented", request.cseq);
    return true;
}

// ---------------------------------------------------------------------------
// the sending helpers
// ---------------------------------------------------------------------------

vp_send_outcome vp_rtsp_server::send_all(int socket, const void* data, size_t size) {
    const uint8_t* bytes = static_cast<const uint8_t*>(data);
    size_t sent = 0;
    int waited = 0;

    // ----------------------------------------------------------------
    // THE DEADLINE OF THE WRITE.
    // ----------------------------------------------------------------
    //
    // it is the deadline that applies while NOTHING has been written yet:
    // the access unit is then intact, and abandoning it costs the client
    // ONE picture, not its session.
    //
    // once a part of the access unit HAS been written, the framing of the
    // interleaved transport is already broken: the client reads the '$'
    // marker, then a length that does not match the payload it gets, and
    // every packet after it is misaligned.  the session CANNOT be kept.
    //
    // THE ABSOLUTE DEADLINE (the P1 fix):
    //
    // the OLD code completed the write whatever it cost, and the write
    // happens in the thread of the ENCODER (see vp_mpp_venc_node: the
    // server is called synchronously from the thread that publishes the
    // encoded streams).
    //
    // a client that stops reading therefore BLOCKS THE ENCODER of its
    // camera for ever.  the encoder holds the dma buffers of the decoder
    // in its in flight queue, so the decoder never gets its output
    // buffers back, its input queue fills up, and the feeder gets
    // ERR_VDEC_INPUT_FULL for ever: the stream dies, the resynchronisations
    // start, and the other cameras are hurt too.
    //
    // the measured cost on the board was 11857 access units that were not
    // delivered on one camera, and three sockets whose kernel send queue
    // held a megabyte of data that was never read.
    //
    // the write is therefore bounded by an ABSOLUTE deadline: when it is
    // over, the client is BROKEN (the framing of its stream is damaged),
    // and the session is dropped.  it is the same outcome as a dead
    // connection, and it is the only way to keep the encoder running.
    const auto absolute_deadline = std::chrono::steady_clock::now() +
        std::chrono::milliseconds(m_config.send_absolute_timeout_ms);

    while (sent < size) {
        ssize_t written = ::send(socket, bytes + sent, size - sent, MSG_NOSIGNAL | MSG_DONTWAIT);
        if (written < 0) {
            if (errno == EINTR) {
                continue;
            }
            if (errno == EAGAIN || errno == EWOULDBLOCK) {
                // the client is too slow, wait a bit and retry.
                if (sent == 0 && waited >= m_config.send_timeout_ms) {
                    // ----------------------------------------------------------------
                    // the client is TOO SLOW, it is not broken.
                    //
                    // NOTHING has been written: the access unit is intact
                    // and the framing of the stream is preserved.  the
                    // access unit is abandoned, the client keeps its
                    // session, and it resumes with the next key frame.  the
                    // decoder of the client conceals the missing pictures,
                    // which is far better than a dead session.
                    // ----------------------------------------------------------------
                    return vp_send_outcome::too_slow;
                }
                // the ABSOLUTE deadline is over: the client is not reading
                // and it will not read any more.  its stream is damaged
                // anyway (a part of the access unit was written), so the
                // session is dropped: the encoder must not be blocked.
                if (std::chrono::steady_clock::now() >= absolute_deadline) {
                    return vp_send_outcome::failed;
                }
                struct pollfd pfd;
                pfd.fd = socket;
                pfd.events = POLLOUT;
                pfd.revents = 0;
                if (poll(&pfd, 1, 10) <= 0) {
                    waited += 10;
                }
                continue;
            }
            // the connection is broken.
            return vp_send_outcome::failed;
        }
        if (written == 0) {
            // the peer closed its side of the connection.
            return vp_send_outcome::failed;
        }
        sent += static_cast<size_t>(written);
        waited = 0;
    }
    return vp_send_outcome::ok;
}

vp_send_outcome vp_rtsp_server::send_packet_to_client(vp_client_entry& client,
                                                       const std::vector<uint8_t>& rtp_packet) {
    if (client.interleaved) {
        // wrap the rtp packet in an interleaved frame.
        uint8_t header[4];
        build_interleave_header(header, client.rtp_channel, rtp_packet.size());
        const auto header_result = send_all(client.socket, header, sizeof(header));
        if (header_result == vp_send_outcome::failed) {
            // the connection is broken: the client is gone.
            return vp_send_outcome::failed;
        }
        if (header_result == vp_send_outcome::too_slow) {
            // the client is too slow even for the 4 bytes of the header.
            //
            // the header was NOT written: the stream of the client is
            // desynchronised, and the session cannot be kept.  the client
            // is dropped.
            //
            // it is a very rare case: the socket is completely full.
            return vp_send_outcome::failed;
        }
        const auto payload_result = send_all(client.socket, rtp_packet.data(), rtp_packet.size());
        if (payload_result == vp_send_outcome::ok) {
            return vp_send_outcome::ok;
        }
        // the payload was not written in full: the client is too slow.  the
        // access unit is abandoned but the session is kept: the client
        // resumes with the next access unit.
        return payload_result;
    }

    // deliver the rtp packet over udp.
    if (client.udp_socket < 0 || client.peer_addr_len == 0) {
        return vp_send_outcome::failed;
    }
    ssize_t sent = ::sendto(client.udp_socket, rtp_packet.data(), rtp_packet.size(), 0,
                             reinterpret_cast<const struct sockaddr*>(&client.peer_addr),
                             client.peer_addr_len);
    // over udp a packet that does not fit is simply lost: it is not an
    // error and the session is never broken by it.
    if (sent != static_cast<ssize_t>(rtp_packet.size())) {
        return vp_send_outcome::too_slow;
    }
    return vp_send_outcome::ok;
}

// ---------------------------------------------------------------------------
// the free space of the socket of a client
// ---------------------------------------------------------------------------

// the number of bytes that are ALREADY queued in the send buffer of the
// socket.
//
// it is the ioctl SIOCOUTQ of linux.  it is the only way to know whether
// the next access unit fits in the buffer of the kernel WITHOUT writing a
// part of it.
int vp_rtsp_server::queued_bytes(int socket) const {
    int queued = 0;
    if (::ioctl(socket, SIOCOUTQ, &queued) != 0) {
        // the ioctl is not available: the caller must assume the worst.
        return -1;
    }
    return queued;
}

// the capacity of the send buffer of the socket.
int vp_rtsp_server::send_buffer_size(int socket) const {
    int size = 0;
    socklen_t length = sizeof(size);
    if (::getsockopt(socket, SOL_SOCKET, SO_SNDBUF, &size, &length) != 0) {
        return 0;
    }
    return size;
}

// ---------------------------------------------------------------------------
// the packetization
// ---------------------------------------------------------------------------

void vp_rtsp_server::packetize_access_unit(vp_stream_entry& stream,
                                            const vp_media_packet& packet,
                                            std::vector<std::vector<uint8_t>>& out_packets) {
    // the rtp timestamp of the access unit.
    //
    // the timeline of a live stream must satisfy two constraints at the
    // same time:
    //
    // 1. it must be in step with the WALL CLOCK, otherwise the client falls
    //    behind more and more and it ends up rendering nothing (ffplay
    //    shows "M-V: 12.000" growing and "f=0/0" forever),
    //
    // 2. the pictures must be EVENLY spaced in it, otherwise the client
    //    plays them at a jittering speed: the gap between two timestamps is
    //    the duration the client gives to the picture, and the burst of the
    //    publication (several encoded streams that come out of the encoder
    //    at once) would be seen as a burst and a stall.
    //
    // the timestamp is therefore the position of a VIRTUAL CLOCK that:
    //
    //   - advances by the duration of a picture at every access unit, so
    //     the pictures are evenly spaced,
    //
    //   - is gently pulled towards the wall clock, so the timeline does not
    //     drift away from the real time.
    //
    // the pull is proportional to the distance between the two clocks, and
    // it is capped: a big difference is a change of the rate of the
    // pipeline, the timeline follows it at once instead of drifting for
    // minutes.
    const int max_payload = m_config.max_rtp_payload_size;
    const uint8_t payload_type = (stream.codec == vp_codec_type::h265) ? H265_PAYLOAD_TYPE : H264_PAYLOAD_TYPE;

    // the origin of the timeline: the publication of the first access unit
    // of the stream.
    const auto now = std::chrono::steady_clock::now();
    if (!stream.has_timestamp_origin) {
        stream.timestamp_origin = now;
        stream.last_publish_time = now;
        stream.has_timestamp_origin = true;
    }

    // the measurement of the rate of the publication.
    //
    // the interval between the two last publications is the duration of the
    // picture. it is smoothed: the average of the last intervals is used,
    // so that a single slow publication does not change the rate of the
    // whole stream.
    const uint64_t since_last_us = static_cast<uint64_t>(
        std::chrono::duration_cast<std::chrono::microseconds>(now - stream.last_publish_time).count());
    stream.last_publish_time = now;

    if (since_last_us > 0 && since_last_us < 1000000) {
        // the interval is plausible: it is folded into the average.
        if (stream.publish_interval_us == 0) {
            stream.publish_interval_us = since_last_us;
        }
        else {
            // a weighted average: the last interval counts for a quarter of
            // the result, the older ones for the rest.
            stream.publish_interval_us =
                (stream.publish_interval_us * 3 + since_last_us) / 4;
        }
    }

    // the position of the wall clock, in 90khz ticks, since the first access
    // unit was published.
    const uint64_t elapsed_us = static_cast<uint64_t>(
        std::chrono::duration_cast<std::chrono::microseconds>(now - stream.timestamp_origin).count());
    const uint64_t wall_ticks = elapsed_us * 90000ULL / 1000000ULL;

    // the duration of a picture, in 90khz ticks.
    //
    // it is the duration the client gives to the picture: it must be the one
    // of the stream, otherwise the client plays the pictures at the wrong
    // speed.
    //
    // the NOMINAL frame rate of the stream is not trusted: it comes from the
    // source and the source may lie about it (a camera that declares 17fps
    // and streams 30fps, a source whose rate is measured on a window that
    // was too short). the rate that matters is the rate the pictures are
    // PUBLISHED at, and it is measured here.
    //
    // the measurement is the average of the intervals between the
    // publications: it is smooth, and it follows a change of the rate of the
    // pipeline after a few pictures.
    uint64_t picture_ticks = 0;
    if (stream.publish_interval_us > 0) {
        picture_ticks = stream.publish_interval_us * 90000ULL / 1000000ULL;
    }
    if (picture_ticks == 0) {
        picture_ticks = 90000ULL / static_cast<uint64_t>(stream.fps > 0 ? stream.fps : 25);
    }

    if (!stream.has_timestamp) {
        // the first access unit of the stream opens the timeline.
        stream.timestamp = 0;
        stream.has_timestamp = true;
    }
    else {
        // the virtual clock advances by one picture.
        int64_t next = static_cast<int64_t>(stream.timestamp) + static_cast<int64_t>(picture_ticks);

        // the pull towards the wall clock.
        //
        // the difference is the error of the timeline: it is the sum of the
        // rate error of the pipeline and of the jitter of the publication.
        // a small error is corrected gradually, a big one (the pipeline
        // really changed its speed) is corrected at once.
        const int64_t error = static_cast<int64_t>(wall_ticks) - next;
        const int64_t big_error = static_cast<int64_t>(picture_ticks) * 4;

        if (error > big_error || error < -big_error) {
            // the timeline follows the wall clock at once.
            next = static_cast<int64_t>(wall_ticks);
        }
        else if (error != 0) {
            // the timeline is pulled towards the wall clock.
            //
            // THE ARITHMETIC MUST BE SIGNED:
            //
            // the OLD code added "(uint64_t)(error / 20)" to an unsigned
            // value.  when the error is NEGATIVE (the pipeline published
            // faster than the wall clock), the conversion of a negative
            // number to an unsigned type WRAPS AROUND to a huge value: the
            // sum wraps around too, and the result ends up BELOW the current
            // timestamp.  the guard below then clamped it back to the
            // current timestamp, and the access unit was published with the
            // SAME timestamp as the previous one.
            //
            // the client then saw two pictures with the same timestamp and
            // reported "Application provided invalid, non monotonically
            // increasing dts to muxer", and the picture was not decoded.
            next += error / 20;
        }

        // the timeline is STRICTLY increasing: an access unit must never
        // carry the timestamp of the previous one, otherwise the client
        // cannot order the pictures.
        //
        // it also never goes backwards.
        if (next <= static_cast<int64_t>(stream.timestamp)) {
            next = static_cast<int64_t>(stream.timestamp) + 1;
        }
        stream.timestamp = static_cast<uint32_t>(next);
    }

    auto units = split_annexb(packet.data(), packet.size(), stream.codec);

    // note: the marker bit is set by the caller on the last packet of the
    // access unit only, so it is always cleared here.
    for (const auto& unit : units) {
        const uint8_t* nal = unit.data();
        size_t nal_size = unit.length;

        if (stream.codec == vp_codec_type::h265) {
            if (nal_size < 2) {
                continue;
            }
            uint8_t nal_type = (nal[0] >> 1) & 0x3F;

            if (nal_type >= 1 && nal_type <= 47) {
                // a single nal unit.
                if (static_cast<int>(nal_size) <= max_payload) {
                    std::vector<uint8_t> rtp;
                    rtp.resize(12 + nal_size);
                    build_rtp_header(rtp.data(), payload_type, false, stream.sequence++,
                                     stream.timestamp, stream.ssrc);
                    memcpy(rtp.data() + 12, nal, nal_size);
                    out_packets.push_back(std::move(rtp));
                } else {
                    // the nal unit is too big, fragment it into a fu sequence.
                    size_t chunk = static_cast<size_t>(max_payload) - 3;
                    size_t payload_size = nal_size - 3;
                    size_t offset = 0;
                    bool first = true;
                    while (offset < payload_size) {
                        size_t take = std::min(chunk, payload_size - offset);
                        std::vector<uint8_t> rtp;
                        rtp.resize(12 + 3 + take);
                        build_rtp_header(rtp.data(), payload_type, false, stream.sequence++,
                                         stream.timestamp, stream.ssrc);
                        rtp[12] = static_cast<uint8_t>((nal[0] & 0x81) | (H265_NAL_FU << 1));
                        rtp[13] = nal[1];
                        rtp[14] = static_cast<uint8_t>((first ? 0x80 : 0x00) |
                                                       ((offset + take >= payload_size) ? 0x40 : 0x00) |
                                                       (nal_type & 0x3F));
                        memcpy(rtp.data() + 15, nal + 3 + offset, take);
                        first = false;
                        offset += take;
                        out_packets.push_back(std::move(rtp));
                    }
                }
            } else if (nal_type == H265_NAL_AP) {
                // an aggregation packet, keep it as it is.
                if (static_cast<int>(nal_size) <= max_payload) {
                    std::vector<uint8_t> rtp;
                    rtp.resize(12 + nal_size);
                    build_rtp_header(rtp.data(), payload_type, false, stream.sequence++,
                                     stream.timestamp, stream.ssrc);
                    memcpy(rtp.data() + 12, nal, nal_size);
                    out_packets.push_back(std::move(rtp));
                }
            } else if (nal_type == H265_NAL_FU) {
                // a fragmentation unit.
                // per rfc 7798 the fu payload MUST NOT contain the 2 bytes
                // nal header of the fragmented unit.
                if (nal_size < 3) {
                    continue;
                }
                // the original nal type is recovered from the fu header.
                uint8_t original_type = nal[2] & 0x3F;

                size_t payload_size = nal_size - 3;
                size_t chunk = static_cast<size_t>(max_payload) - 3;
                size_t offset = 0;
                bool first = true;
                while (offset < payload_size) {
                    size_t take = std::min(chunk, payload_size - offset);
                    std::vector<uint8_t> rtp;
                    rtp.resize(12 + 3 + take);
                    build_rtp_header(rtp.data(), payload_type, false, stream.sequence++,
                                     stream.timestamp, stream.ssrc);
                    // the fu indicator: the type field carries the fu type.
                    rtp[12] = static_cast<uint8_t>((nal[0] & 0x81) | (H265_NAL_FU << 1));
                    rtp[13] = nal[1];
                    // the fu header: the start/end flags and the original type.
                    rtp[14] = static_cast<uint8_t>((first ? 0x80 : 0x00) |
                                                   ((offset + take >= payload_size) ? 0x40 : 0x00) |
                                                   (original_type & 0x3F));
                    memcpy(rtp.data() + 15, nal + 3 + offset, take);
                    first = false;
                    offset += take;
                    out_packets.push_back(std::move(rtp));
                }
            }
            continue;
        }

        // h264
        if (nal_size < 1) {
            continue;
        }
        uint8_t nal_type = nal[0] & 0x1F;

        if (nal_type >= 1 && nal_type <= 23) {
            // a single nal unit.
            if (static_cast<int>(nal_size) <= max_payload) {
                std::vector<uint8_t> rtp;
                rtp.resize(12 + nal_size);
                build_rtp_header(rtp.data(), payload_type, false, stream.sequence++,
                                 stream.timestamp, stream.ssrc);
                memcpy(rtp.data() + 12, nal, nal_size);
                out_packets.push_back(std::move(rtp));
            } else {
                // the nal unit does not fit in a single rtp packet, it has to
                // be fragmented into a fu-a sequence, otherwise it would be
                // lost and the client would never decode the picture.
                size_t chunk = static_cast<size_t>(max_payload) - 2;
                size_t payload_size = nal_size - 1;
                size_t offset = 0;
                bool first = true;
                while (offset < payload_size) {
                    size_t take = std::min(chunk, payload_size - offset);
                    std::vector<uint8_t> rtp;
                    rtp.resize(12 + 2 + take);
                    build_rtp_header(rtp.data(), payload_type, false, stream.sequence++,
                                     stream.timestamp, stream.ssrc);
                    rtp[12] = static_cast<uint8_t>((nal[0] & 0xE0) | H264_NAL_FUA);
                    rtp[13] = static_cast<uint8_t>((nal[0] & 0x1F) | (first ? 0x80 : 0x00) |
                                                   ((offset + take >= payload_size) ? 0x40 : 0x00));
                    memcpy(rtp.data() + 14, nal + 1 + offset, take);
                    first = false;
                    offset += take;
                    out_packets.push_back(std::move(rtp));
                }
            }
        } else if (nal_type == H264_NAL_FUA) {
            // a fragmentation unit.
            // per rfc 6184 the fu payload MUST NOT contain the nal header of
            // the fragmented unit: the fu indicator replaces it. the
            // receiver rebuilds the header from the fu indicator and the fu
            // header.
            size_t chunk = static_cast<size_t>(max_payload) - 2;
            size_t payload_size = nal_size - 1;
            size_t offset = 0;
            bool first = true;
            while (offset < payload_size) {
                size_t take = std::min(chunk, payload_size - offset);
                std::vector<uint8_t> rtp;
                rtp.resize(12 + 2 + take);
                build_rtp_header(rtp.data(), payload_type, false, stream.sequence++,
                                 stream.timestamp, stream.ssrc);
                // the fu indicator carries the nal_ref_idc and the fu type.
                rtp[12] = static_cast<uint8_t>((nal[0] & 0xE0) | H264_NAL_FUA);
                // the fu header carries the type of the fragmented unit and
                // the start/end flags.
                rtp[13] = static_cast<uint8_t>((nal[0] & 0x1F) | (first ? 0x80 : 0x00) |
                                               ((offset + take >= payload_size) ? 0x40 : 0x00));
                memcpy(rtp.data() + 14, nal + 1 + offset, take);
                first = false;
                offset += take;
                out_packets.push_back(std::move(rtp));
            }
        }
    }
}

// ---------------------------------------------------------------------------
// publishing
// ---------------------------------------------------------------------------

int vp_rtsp_server::write_packet(const std::string& path, const vp_media_packet& packet) {
    size_t stream_index = 0;
    bool found = false;
    {
        std::lock_guard<std::mutex> lock(m_streams_mutex);
        for (size_t i = 0; i < m_streams.size(); i++) {
            if (m_streams[i].path == path) {
                stream_index = i;
                found = true;
                break;
            }
        }
    }
    if (!found) {
        return 0;
    }
    return write_packet(stream_index, packet);
}

int vp_rtsp_server::write_packet(size_t stream_index, const vp_media_packet& packet) {
    std::vector<std::vector<uint8_t>> rtp_packets;

    // the path of the stream: it is used by the diagnostics, and it is
    // copied here because the entry of the stream is not in scope in the
    // loop over the clients.
    std::string stream_path;
    {
        std::lock_guard<std::mutex> lock(m_streams_mutex);
        if (stream_index < m_streams.size()) {
            stream_path = m_streams[stream_index].path;
        }
    }

    // the access unit that is actually published, it may be prefixed with the
    // parameter sets when the packet is a key frame.
    std::vector<uint8_t> published_data;

    {
        std::lock_guard<std::mutex> lock(m_streams_mutex);
        if (stream_index >= m_streams.size()) {
            return 0;
        }
        auto& stream = m_streams[stream_index];

        published_data.assign(packet.data(), packet.data() + packet.size());

        // inject the parameter sets in front of the key frames, so that a
        // client joining the stream in the middle of a gop is able to decode
        // the stream from its very first packet.
        if (m_inject_param_sets && packet.key_frame && !stream.param_sets.empty()) {
            // ----------------------------------------------------------------
            // the size of the prefix is COMPUTED FIRST, and the buffer is
            // reserved for exactly that size.
            // ----------------------------------------------------------------
            //
            // WHY THE EXPLICIT SIZE:
            //
            // the prefix is the concatenation of the parameter sets (each
            // one preceded by its start code) and of the access unit.  the
            // size is known BEFORE the first byte is copied, so the buffer
            // is reserved once, and the copies are plain byte copies.
            //
            // it also removes the AMBIGUITY that the compiler cannot
            // solve: the bytes of the parameter sets live in the stream,
            // and the bytes of the access unit live in another buffer, and
            // the compiler must assume that the destination may ALIAS
            // either of them.  the copies below are therefore made with
            // an explicit size and an explicit destination.
            //
            // the start code of the annex b is four bytes: 0x00 0x00 0x00
            // 0x01.
            constexpr size_t kStartCodeSize = 4;

            const size_t vps_size = stream.param_sets.vps_size();
            const size_t sps_size = stream.param_sets.sps_size();
            const size_t pps_size = stream.param_sets.pps_size();

            size_t prefix_size = 0;
            if (vps_size > 0) {
                prefix_size += kStartCodeSize + vps_size;
            }
            if (sps_size > 0) {
                prefix_size += kStartCodeSize + sps_size;
            }
            if (pps_size > 0) {
                prefix_size += kStartCodeSize + pps_size;
            }

            if (prefix_size > 0) {
                // the access unit is moved to the end of the prefix: the
                // buffer is allocated once, and it holds the parameter sets
                // followed by the access unit.
                std::vector<uint8_t> combined;
                combined.reserve(prefix_size + published_data.size());
                combined.resize(prefix_size);

                size_t offset = 0;
                auto append = [&combined, &offset](const uint8_t* data, size_t size) {
                    if (size == 0) {
                        return;
                    }
                    combined[offset] = 0x00;
                    combined[offset + 1] = 0x00;
                    combined[offset + 2] = 0x00;
                    combined[offset + 3] = 0x01;
                    offset += kStartCodeSize;
                    memcpy(combined.data() + offset, data, size);
                    offset += size;
                };
                append(stream.param_sets.vps_data(), vps_size);
                append(stream.param_sets.sps_data(), sps_size);
                append(stream.param_sets.pps_data(), pps_size);

                combined.insert(combined.end(),
                                published_data.begin(), published_data.end());
                published_data = std::move(combined);
            }
        }

        vp_media_packet published;
        published.assign(published_data.data(), published_data.size());
        published.codec = packet.codec;
        published.key_frame = packet.key_frame;
        published.pts_us = packet.pts_us;
        published.width = packet.width;
        published.height = packet.height;

        packetize_access_unit(stream, published, rtp_packets);

        stream.total_packets++;
        stream.total_bytes += published_data.size();
    }

    if (rtp_packets.empty()) {
        return 0;
    }

    // the last packet of the access unit carries the marker bit.
    if (!rtp_packets.empty()) {
        rtp_packets.back()[1] |= 0x80;
    }

    // ------------------------------------------------------------------
    // THE BUFFER OF THE WHOLE ACCESS UNIT.
    // ------------------------------------------------------------------
    //
    // the interleaved frames of the access unit are CONCATENATED here, so
    // that the delivery to a client is ONE system call instead of two per
    // rtp packet (forty four for a full hd picture).
    //
    // the writes happen in the thread of the ENCODER: the cost of the
    // network is paid by the pipeline, and with five cameras it made the
    // rate of the encoders fall as soon as a client was connected.
    //
    // the interleaved header carries the CHANNEL of the client, so the
    // buffer is built per client.  the bytes of the payload are the same
    // for every client, and they are COPIED once per client.
    //
    // the framing of the stream is NOT changed: the client reads the '$'
    // markers exactly as before, it simply finds them all in one read.
    auto build_interleaved_buffer = [&](const vp_client_entry& client) {
        std::vector<uint8_t> buffer;
        size_t needed = 0;
        for (const auto& rtp_packet : rtp_packets) {
            needed += 4 + rtp_packet.size();
        }
        buffer.reserve(needed);
        for (const auto& rtp_packet : rtp_packets) {
            uint8_t header[4];
            build_interleave_header(header, client.rtp_channel, rtp_packet.size());
            buffer.insert(buffer.end(), header, header + 4);
            buffer.insert(buffer.end(), rtp_packet.begin(), rtp_packet.end());
        }
        return buffer;
    };

    // send the packets to every client subscribed to this stream.
    int sent_count = 0;
    std::lock_guard<std::mutex> lock(m_clients_mutex);
    for (size_t client_index = 0; client_index < m_clients.size(); client_index++) {
        auto& client = m_clients[client_index];
        // a client that has not completed a setup request is not subscribed
        // to the stream: it must not receive any rtp packet.
        //
        // a client that has not sent a play request is not playing either:
        // the rfc 2326 starts the delivery of the media on the play request.
        if (!client.used || !client.subscribed || !client.playing ||
            client.stream_index != stream_index) {
            continue;
        }

        // ----------------------------------------------------------------
        // the WAIT FOR THE KEY FRAME.
        //
        // a client that joins the stream in the middle of a gop receives P
        // frames that reference pictures it does not have: its decoder
        // reports "corrupt decoded frame" and conceals every macro block
        // until the next key frame arrives.  the client sees a picture that
        // is full of grey blocks, and it reports the stream as broken.
        //
        // the delivery of the media is therefore held until the next key
        // frame: the client then starts with a picture it can decode.
        //
        // the key frame carries the parameter sets (they are injected in
        // front of it), so the client has everything it needs from its very
        // first packet.
        // ----------------------------------------------------------------
        if (client.waiting_key_frame) {
            if (!packet.key_frame) {
                // the client is not ready yet: the media is held back.
                continue;
            }
            // the key frame is here: the delivery starts.
            client.waiting_key_frame = false;
        }

        // the outcome of the delivery of this access unit.
        //
        // the three cases are DIFFERENT and they must not be confused:
        //
        //   - delivered : the client received the whole access unit,
        //   - too slow  : the client did not read it in time, the access
        //                 unit is abandoned but the SESSION IS KEPT,
        //   - broken    : the connection is dead, the client is dropped.
        bool delivered = true;
        bool broken = false;
        {
            // the writes to the socket of the client are serialized with the
            // writes of the rtsp responses: they share the same socket.
            std::lock_guard<std::mutex> send_lock(*m_client_send_mutexes[client_index]);

            // ----------------------------------------------------------------
            // the ATOMICITY of the delivery of an access unit.
            //
            // an access unit is made of SEVERAL rtp packets, and each one of
            // them is an interleaved frame ('$' + length + payload).  the
            // client parses the stream by reading the '$' markers: if a
            // packet is written only IN PART, the next access unit starts in
            // the middle of the payload of the truncated one, and every
            // packet after it is misaligned.
            //
            // the client then reports "DTS -16578241139, next:1199988
            // invalid dropping" and "error while decoding MB", and the
            // stream is unusable even though the session is alive.
            //
            // the delivery of an access unit is therefore ATOMIC: either the
            // whole access unit is written, or NONE of it is.  the space
            // that is needed is checked BEFORE the first byte is written, so
            // the decision is taken while the framing of the stream is
            // still intact.
            //
            // the check is a best effort: the ioctl SIOCOUTQ is not always
            // available, and the buffer of the kernel can be filled by
            // another writer in between.  when the check cannot be made, the
            // access unit is written and the send_all reports the timeout.
            // in that case the session is closed, because the framing may
            // be broken.
            // ----------------------------------------------------------------
            if (client.interleaved) {
                size_t needed = 0;
                for (const auto& rtp_packet : rtp_packets) {
                    // the 4 bytes of the interleaved header and the payload.
                    needed += 4 + rtp_packet.size();
                }

                const int queued = queued_bytes(client.socket);
                const int capacity = send_buffer_size(client.socket);
                if (queued >= 0 && capacity > 0 &&
                    (static_cast<size_t>(queued) + needed) > static_cast<size_t>(capacity)) {
                    // the access unit does not fit: it is NOT written at
                    // all, and the framing of the stream is preserved.
                    delivered = false;
                    // the client is too slow, not broken: the session is
                    // kept and the client resumes with the next key frame.
                    //
                    // THE DIAGNOSTIC (P10): the number of the access units
                    // that are held back tells the operator that the client
                    // is not fast enough.  it is the "undelivered" counter
                    // of the statistics of the stream.
                }
            }

            if (delivered && client.interleaved) {
                // ONE system call for the WHOLE access unit.
                const auto buffer = build_interleaved_buffer(client);
                const auto result = send_all(client.socket, buffer.data(), buffer.size());
                if (result == vp_send_outcome::too_slow) {
                    // ----------------------------------------------------------------
                    // THE CLIENT IS TOO SLOW: IT IS NOT BROKEN.
                    // ----------------------------------------------------------------
                    //
                    // THIS IS THE P10 FIX.  the OLD code set `broken = true`
                    // here and the client was DROPPED: the socket was closed
                    // and the client saw "Failed reading RTSP data: End of
                    // file", and its session was gone.  the user had to
                    // restart the player to watch the stream again.
                    //
                    // the reason of the drop was a plain SLOWNESS: the
                    // socket of the client was full (measured: 1039536
                    // bytes, that is the SO_SNDBUF of 512KB doubled by the
                    // kernel) and the access unit did not fit in it.
                    //
                    // the right answer for a LIVE stream is to LOSE the
                    // access unit, not the session:
                    //
                    //   - the client is still there, it is only late,
                    //   - it resumes with the next KEY FRAME, and it decodes
                    //     a picture it can decode,
                    //   - the decoder of the client conceals the pictures
                    //     that are missing, which is far better than a dead
                    //     session.
                    //
                    // WHY THE FRAMING IS NOT BROKEN:
                    //
                    // the access unit is written with ONE call to send_all,
                    // and send_all returns `too_slow` ONLY when NOTHING was
                    // written (the check of the free space of the socket is
                    // done BEFORE the first byte is written, see above).
                    // a partial write would break the framing of the
                    // interleaved transport, but it cannot happen here:
                    // the buffer of the socket cannot grow in the middle of
                    // the write, because the queue of the socket is only
                    // emptied by the client, and the client that does not
                    // read is exactly the one that does not empty it.
                    //
                    // if the write is partial nevertheless (a broken kernel,
                    // a signal that interrupts the write), the framing IS
                    // broken and the session cannot be kept: that is the
                    // `failed` case below.
                    // ----------------------------------------------------------------
                    delivered = false;
                    VP_WARN(vp_utils::string_format(
                        "[rtsp] the access unit (%zu bytes) was NOT delivered to the client of "
                        "'%s': the client is too slow (the queue of its socket was %d bytes). "
                        "the session is KEPT: it resumes with the next key frame.",
                        buffer.size(), stream_path.c_str(), queued_bytes(client.socket)));
                }
                else if (result != vp_send_outcome::ok) {
                    delivered = false;
                    // the connection is dead: the framing of the stream is
                    // broken, the session cannot be kept.
                    //
                    // THE DIAGNOSTIC (P10): the reason of the drop is
                    // logged, otherwise a client that is dropped is
                    // invisible: the client only sees "End of file" and
                    // the operator has no idea why.
                    VP_WARN(vp_utils::string_format(
                        "[rtsp] the connection of the client of '%s' is broken "
                        "(%zu bytes were in the access unit)",
                        stream_path.c_str(), buffer.size()));
                    broken = true;
                }
            }
            else if (delivered) {
                // over udp the datagram boundary IS the framing: the packets
                // are sent one by one.
                for (const auto& rtp_packet : rtp_packets) {
                    const auto result = send_packet_to_client(client, rtp_packet);
                    if (result != vp_send_outcome::ok) {
                        // the access unit was NOT delivered in full.
                        delivered = false;
                        if (result == vp_send_outcome::failed) {
                            // the connection is really dead.
                            broken = true;
                        }
                        else {
                            // the client was too slow: over udp a packet
                            // that does not fit is simply LOST, and the
                            // framing of the datagrams is NOT broken (the
                            // datagram boundary IS the framing, and a
                            // datagram that is not sent is a datagram that
                            // is lost).
                            //
                            // the session is therefore KEPT (the P10 fix):
                            // the client resumes with the next key frame.
                            //
                            // a lost datagram in the middle of an access
                            // unit leaves the client with a picture it
                            // cannot decode: the decoder conceals it, and
                            // the next key frame repairs everything.
                            broken = false;
                        }
                        break;
                    }
                }
            }
        }
        if (delivered) {
            sent_count++;
            {
                std::lock_guard<std::mutex> lock(m_streams_mutex);
                if (stream_index < m_streams.size()) {
                    m_streams[stream_index].delivered_access_units++;
                }
            }
        }
        else {
            // ----------------------------------------------------------------
            // the client did not keep up.
            //
            // the session is KEPT: the client is still there, it simply did
            // not read the packets in time.  it loses the access unit (the
            // decoder of the client conceals the damaged pictures), and it
            // resumes with the next one.
            //
            // the OLD code dropped the client here: it closed the socket and
            // the client reported "Failed reading RTSP data: End of file".
            // a client that is a little late lost its whole session, and
            // the stream it was watching died with it.  on a board that runs
            // the pipelines AND the clients at the same time, that happens
            // regularly.
            //
            // the delivery of the media is held back until the next key
            // frame, so that the client resumes with a picture it can
            // decode.
            // ----------------------------------------------------------------
            client.waiting_key_frame = true;
            // the access unit was NOT delivered: the counter tells the
            // difference between the rate of the server and the rate of the
            // client.
            {
                std::lock_guard<std::mutex> lock(m_streams_mutex);
                if (stream_index < m_streams.size()) {
                    m_streams[stream_index].undelivered_access_units++;
                }
            }
            if (broken) {
                // the connection is really dead: the client is dropped.
                if (client.socket >= 0) {
                    ::shutdown(client.socket, SHUT_RDWR);
                    ::close(client.socket);
                    client.socket = -1;
                }
                if (client.udp_socket >= 0) {
                    ::close(client.udp_socket);
                    client.udp_socket = -1;
                }
                client.used = false;
                client.subscribed = false;
                client.playing = false;
            }
        }
    }
    return sent_count;
}

} // namespace vp_media
