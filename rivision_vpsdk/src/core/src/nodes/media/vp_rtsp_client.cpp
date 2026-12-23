#include "vp/nodes/media/vp_rtsp_client.h"

#include <arpa/inet.h>
#include <algorithm>
#include <cerrno>
#include <cstdlib>
#include <cstring>
#include <fcntl.h>
#include <netdb.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <poll.h>
#include <sys/socket.h>
#include <sys/types.h>
#include <thread>
#include <unistd.h>

#include "vp/nodes/media/vp_media_nal.h"
#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

namespace vp_media {

namespace {

// the maximum size of an rtp packet we accept.
constexpr size_t RTP_PACKET_MAX_SIZE = 65536;
// the maximum size of the interleaved frame header.
constexpr size_t INTERLEAVE_HEADER_SIZE = 4;

// the maximum size of an rtsp message (the P9 fix).
//
// an rtsp message is a few hundred bytes: a buffer that does not hold a
// complete message within this size does not hold an rtsp message.
constexpr size_t kRtspMessageMaxBytes = 65536;

// the h264 fragmentation unit types.
constexpr uint8_t H264_NAL_STAPA = 24;
constexpr uint8_t H264_NAL_STAPB = 25;
constexpr uint8_t H264_NAL_FUA = 28;

// the h265 fragmentation unit types.
constexpr uint8_t H265_NAL_AP = 48;
constexpr uint8_t H265_NAL_FU = 49;

// ------------------------------------------------------------------
// the description of the head of the buffer (a diagnostic).
// ------------------------------------------------------------------
//
// it is used when the skip of an rtsp message fails: the bytes at the
// beginning of the buffer are printed, so that the reason of the failure
// can be read in the log of the board.
//
// the printable characters are printed as they are, the others are
// printed as a dot: the buffer holds the raw bytes of the socket, and a
// binary dump in the log would be unreadable.
// ------------------------------------------------------------------
std::string describe_buffer_head(const std::vector<uint8_t>& buffer, size_t max_bytes = 96) {
    const size_t count = std::min(buffer.size(), max_bytes);
    std::string out;
    out.reserve(count);
    for (size_t i = 0; i < count; ++i) {
        const uint8_t c = buffer[i];
        if (c >= 0x20 && c < 0x7f) {
            out.push_back(static_cast<char>(c));
        } else {
            out.push_back('.');
        }
    }
    if (buffer.size() > count) {
        out += "...";
    }
    return out;
}

// ------------------------------------------------------------------
// the scan of the end of an rtsp message, IN PLACE (the P9 fix).
// ------------------------------------------------------------------
//
// the buffer of the client holds the raw bytes of the socket: it is a
// vector of bytes, and the rtsp message is a text.  the scan looks for
// the end of the headers ("\r\n\r\n") and for the "content-length"
// header.
//
// WHY IT IS DONE IN PLACE AND NOT ON A COPY OF THE BUFFER:
//
// the old implementation copied the WHOLE buffer into a fresh std::string
// on every iteration of the skip loop, and appended the chunk that was
// read at the end of it.  that is a QUADRATIC behaviour, and it was
// measured on the board: the reader of the camera 1 had a buffer of 1.5MB
// and it ran for hours inside the skip loop.  it burned 3200 seconds of
// user time and 3000 seconds of system time, it was the hottest thread of
// the process by far, and the stream was dead (the kernel receive queue
// grew to 1.5MB, because the reader never read the socket any more).
//
// the scan below only touches the bytes of the HEADERS: they are bounded
// by max_scan (a few KB), so the cost of an iteration is CONSTANT and the
// loop cannot burn the cpu.
//
// it returns:
//   - the size of the message when it is complete (out_length),
//   - 0 when the message is not complete yet (more bytes are needed),
//   - a negative value when the buffer cannot hold a valid message.
// ------------------------------------------------------------------
int scan_rtsp_message_in_place(const std::vector<uint8_t>& buffer,
                               size_t max_scan,
                               size_t& out_length) {
    out_length = 0;
    if (buffer.empty()) {
        return 0;
    }

    // the size of the region that is scanned: the headers of an rtsp
    // message are short, and the scan must not walk the whole buffer.
    const size_t limit = std::min(buffer.size(), max_scan);

    // the end of the headers.
    size_t header_end = std::string::npos;
    for (size_t i = 0; i + 4 <= limit; ++i) {
        if (buffer[i] == '\r' && buffer[i + 1] == '\n' &&
            buffer[i + 2] == '\r' && buffer[i + 3] == '\n') {
            header_end = i;
            break;
        }
    }
    if (header_end == std::string::npos) {
        // the end of the headers was not found in the scanned region:
        // either the message is not complete yet, or the buffer is not an
        // rtsp message at all.
        //
        // the distinction matters: a message that is not complete yet must
        // be completed by reading more, but a buffer that is not a message
        // must be dropped.  the caller decides, with the size bound: when
        // the buffer grows over the bound, the message was never a
        // message.
        return (limit >= max_scan) ? -1 : 0;
    }

    // the "content-length" header: the value is the size of the body that
    // follows the headers.
    size_t content_length = 0;
    size_t pos = 0;
    while (pos < header_end) {
        size_t line_end = std::string::npos;
        for (size_t i = pos; i + 2 <= header_end + 2 && i < limit; ++i) {
            if (buffer[i] == '\r' && buffer[i + 1] == '\n') {
                line_end = i;
                break;
            }
        }
        if (line_end == std::string::npos || line_end > header_end) {
            break;
        }
        // the key of the header: the bytes before the ':'.
        size_t colon = std::string::npos;
        for (size_t i = pos; i < line_end; ++i) {
            if (buffer[i] == ':') {
                colon = i;
                break;
            }
        }
        if (colon != std::string::npos && colon > pos) {
            // the comparison is case insensitive: the servers do not agree
            // on the case of the headers.
            static const char* kContentLength = "content-length";
            const size_t key_length = colon - pos;
            if (key_length == 14) {
                bool same = true;
                for (size_t i = 0; i < 14; ++i) {
                    char c = static_cast<char>(buffer[pos + i]);
                    if (c >= 'A' && c <= 'Z') {
                        c = static_cast<char>(c - 'A' + 'a');
                    }
                    if (c != kContentLength[i]) {
                        same = false;
                        break;
                    }
                }
                if (same) {
                    // the value: the digits after the ':', spaces skipped.
                    size_t value_pos = colon + 1;
                    while (value_pos < line_end &&
                           (buffer[value_pos] == ' ' || buffer[value_pos] == '\t')) {
                        ++value_pos;
                    }
                    size_t value = 0;
                    while (value_pos < line_end && buffer[value_pos] >= '0' &&
                           buffer[value_pos] <= '9') {
                        value = value * 10 + static_cast<size_t>(buffer[value_pos] - '0');
                        // the overflow is not a risk for a sane server, but
                        // a bogus value must not wrap around: the bound
                        // below catches it.
                        if (value > max_scan) {
                            return -1;
                        }
                        ++value_pos;
                    }
                    content_length = value;
                    break;
                }
            }
        }
        pos = line_end + 2;
    }

    const size_t total = header_end + 4 + content_length;
    if (buffer.size() < total) {
        // the body is not complete yet.
        return 0;
    }
    out_length = total;
    return 1;
}

void set_socket_timeout(int socket, int timeout_ms) {
    struct timeval tv;
    tv.tv_sec = timeout_ms / 1000;
    tv.tv_usec = (timeout_ms % 1000) * 1000;
    setsockopt(socket, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
    setsockopt(socket, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));

    // THE RECEIVE BUFFER OF THE SOCKET.
    //
    // the default is small (a few hundred KiB on the board), and the reader
    // of a camera is a thread that also demultiplexes the interleaved
    // stream: with twelve 1080p cameras at once, the kernel dropped what it
    // could not hold, and a dropped packet of a KEY FRAME is the worst case
    // -- the decoder cannot use the frame, drops the access unit, and waits
    // for the NEXT key frame (measured on the board: the channels 0, 1, 3,
    // 7 and 10 published nothing for twenty to forty seconds, and their
    // streams were unplayable, with "a rtp packet was missing" in the log).
    //
    // the size is a REQUEST: the kernel clamps it to net.core.rmem_max, and
    // it doubles the value it is given for its own bookkeeping.  4 MiB is
    // about a second of a 30 Mbps camera, which is far more than the reader
    // needs to catch up.
    int rcvbuf = 4 * 1024 * 1024;
    setsockopt(socket, SOL_SOCKET, SO_RCVBUF, &rcvbuf, sizeof(rcvbuf));
}

// remove the leading and trailing spaces of a string.
std::string trim_spaces(const std::string& text) {
    size_t begin = text.find_first_not_of(" \t\r\n");
    if (begin == std::string::npos) {
        return "";
    }
    size_t end = text.find_last_not_of(" \t\r\n");
    return text.substr(begin, end - begin + 1);
}

// the md5 helper, implemented in the anonymous namespace below.
std::string md5_hex_local(const std::string& text);

// build the digest authorization header for the rtsp digest scheme.
std::string build_digest_auth(const std::string& user,
                               const std::string& password,
                               const std::string& method,
                               const std::string& uri,
                               const std::string& nonce) {
    // the realm is not part of the digest computation required by the rtsp
    // servers in practice, the nonce returned in the challenge is enough.
    auto md5_hex = [](const std::string& text) -> std::string {
        return md5_hex_local(text);
    };

    const std::string ha1 = user + ":" + password;
    const std::string ha2 = method + ":" + uri;
    const std::string response = md5_hex(md5_hex(ha1) + ":" + nonce + ":" + md5_hex(ha2));

    return "Digest username=\"" + user + "\", realm=\"IPCAM\", nonce=\"" + nonce +
           "\", uri=\"" + uri + "\", response=\"" + response + "\"";
}

} // namespace

// ---------------------------------------------------------------------------
// md5
// ---------------------------------------------------------------------------
//
// a compact md5 implementation, used to compute the rtsp digest response.
// it is self contained on purpose so that the media layer does not depend on
// any external crypto library.

namespace {

struct vp_md5_context {
    uint32_t state[4];
    uint64_t count = 0;
    uint8_t buffer[64];
};

inline uint32_t rotate_left(uint32_t x, int c) {
    return (x << c) | (x >> (32 - c));
}

void md5_transform(uint32_t state[4], const uint8_t block[64]) {
    static const uint32_t K[64] = {
        0xd76aa478, 0xe8c7b756, 0x242070db, 0xc1bdceee,
        0xf57c0faf, 0x4787c62a, 0xa8304613, 0xfd469501,
        0x698098d8, 0x8b44f7af, 0xffff5bb1, 0x895cd7be,
        0x6b901122, 0xfd987193, 0xa679438e, 0x49b40821,
        0xf61e2562, 0xc040b340, 0x265e5a51, 0xe9b6c7aa,
        0xd62f105d, 0x02441453, 0xd8a1e681, 0xe7d3fbc8,
        0x21e1cde6, 0xc33707d6, 0xf4d50d87, 0x455a14ed,
        0xa9e3e905, 0xfcefa3f8, 0x676f02d9, 0x8d2a4c8a,
        0xfffa3942, 0x8771f681, 0x6d9d6122, 0xfde5380c,
        0xa4beea44, 0x4bdecfa9, 0xf6bb4b60, 0xbebfbc70,
        0x289b7ec6, 0xeaa127fa, 0xd4ef3085, 0x04881d05,
        0xd9d4d039, 0xe6db99e5, 0x1fa27cf8, 0xc4ac5665,
        0xf4292244, 0x432aff97, 0xab9423a7, 0xfc93a039,
        0x655b59c3, 0x8f0ccc92, 0xffeff47d, 0x85845dd1,
        0x6fa87e4f, 0xfe2ce6e0, 0xa3014314, 0x4e0811a1,
        0xf7537e82, 0xbd3af235, 0x2ad7d2bb, 0xeb86d391,
    };
    static const int S[64] = {
        7, 12, 17, 22, 7, 12, 17, 22, 7, 12, 17, 22, 7, 12, 17, 22,
        5, 9, 14, 20, 5, 9, 14, 20, 5, 9, 14, 20, 5, 9, 14, 20,
        4, 11, 16, 23, 4, 11, 16, 23, 4, 11, 16, 23, 4, 11, 16, 23,
        6, 10, 15, 21, 6, 10, 15, 21, 6, 10, 15, 21, 6, 10, 15, 21,
    };

    uint32_t M[16];
    for (int i = 0; i < 16; i++) {
        M[i] = static_cast<uint32_t>(block[i * 4]) |
               (static_cast<uint32_t>(block[i * 4 + 1]) << 8) |
               (static_cast<uint32_t>(block[i * 4 + 2]) << 16) |
               (static_cast<uint32_t>(block[i * 4 + 3]) << 24);
    }

    uint32_t a = state[0];
    uint32_t b = state[1];
    uint32_t c = state[2];
    uint32_t d = state[3];

    for (int i = 0; i < 64; i++) {
        uint32_t f;
        int g;
        if (i < 16) {
            f = (b & c) | (~b & d);
            g = i;
        } else if (i < 32) {
            f = (d & b) | (~d & c);
            g = (5 * i + 1) % 16;
        } else if (i < 48) {
            f = b ^ c ^ d;
            g = (3 * i + 5) % 16;
        } else {
            f = c ^ (b | ~d);
            g = (7 * i) % 16;
        }
        uint32_t temp = d;
        d = c;
        c = b;
        b = b + rotate_left(a + f + K[i] + M[g], S[i]);
        a = temp;
    }

    state[0] += a;
    state[1] += b;
    state[2] += c;
    state[3] += d;
}

void md5_update(vp_md5_context& ctx, const uint8_t* data, size_t size) {
    size_t index = static_cast<size_t>(ctx.count % 64);
    ctx.count += size;
    size_t part = 64 - index;
    size_t i = 0;
    if (size >= part) {
        memcpy(&ctx.buffer[index], data, part);
        md5_transform(ctx.state, ctx.buffer);
        for (i = part; i + 63 < size; i += 64) {
            md5_transform(ctx.state, &data[i]);
        }
        index = 0;
    }
    memcpy(&ctx.buffer[index], &data[i], size - i);
}

void md5_final(vp_md5_context& ctx, uint8_t digest[16]) {
    uint8_t bits[8];
    uint64_t total = ctx.count * 8;
    for (int i = 0; i < 8; i++) {
        bits[i] = static_cast<uint8_t>((total >> (8 * i)) & 0xFF);
    }
    size_t index = static_cast<size_t>(ctx.count % 64);
    size_t pad_len = (index < 56) ? (56 - index) : (120 - index);
    static const uint8_t padding[64] = {0x80};
    md5_update(ctx, padding, pad_len);
    md5_update(ctx, bits, 8);
    for (int i = 0; i < 4; i++) {
        digest[i * 4] = static_cast<uint8_t>(ctx.state[i] & 0xFF);
        digest[i * 4 + 1] = static_cast<uint8_t>((ctx.state[i] >> 8) & 0xFF);
        digest[i * 4 + 2] = static_cast<uint8_t>((ctx.state[i] >> 16) & 0xFF);
        digest[i * 4 + 3] = static_cast<uint8_t>((ctx.state[i] >> 24) & 0xFF);
    }
}

std::string md5_hex_local(const std::string& text) {
    vp_md5_context ctx;
    ctx.state[0] = 0x67452301;
    ctx.state[1] = 0xefcdab89;
    ctx.state[2] = 0x98badcfe;
    ctx.state[3] = 0x10325476;

    md5_update(ctx, reinterpret_cast<const uint8_t*>(text.data()), text.size());
    uint8_t digest[16];
    md5_final(ctx, digest);

    static const char* hex = "0123456789abcdef";
    std::string result;
    result.reserve(32);
    for (int i = 0; i < 16; i++) {
        result.push_back(hex[(digest[i] >> 4) & 0x0F]);
        result.push_back(hex[digest[i] & 0x0F]);
    }
    return result;
}

} // namespace

// ---------------------------------------------------------------------------
// construction
// ---------------------------------------------------------------------------

vp_rtsp_client::vp_rtsp_client(const vp_rtsp_client_config& config) : m_config(config) {
}

vp_rtsp_client::~vp_rtsp_client() {
    close();
}

void vp_rtsp_client::close() {
    // the whole session is rebuilt: the watchdog may close a stream while
    // the feeder opens it, so open() and close() are serialised (recursive,
    // because open() calls close() first).
    std::lock_guard<std::recursive_mutex> session_guard(m_session_mutex);
    // the reader is stopped FIRST: it is the only consumer of the socket,
    // and it must not read a descriptor that is about to be released.
    stop_reader();
    // the keepalive is stopped next: it writes on the socket, and the
    // socket must still be valid while it stops.
    stop_keepalive();
    {
        std::lock_guard<std::mutex> guard(m_socket_mutex);
        if (m_udp_socket >= 0) {
            ::close(m_udp_socket);
            m_udp_socket = -1;
        }
        if (m_socket >= 0) {
            ::close(m_socket);
            m_socket = -1;
        }
    }
    m_udp_rtp_port = 0;
    m_udp_rtcp_port = 0;
    m_recv_buffer.clear();
    m_access_unit.clear();
    m_session_id.clear();
    m_auth_nonce.clear();
    m_have_seq = false;
    m_have_last_timestamp = false;
    m_pts_accum_us = 0;
    m_have_fps_window = false;
}

// wake up a thread that is blocked in a read of the socket, WITHOUT
// releasing the file descriptor.
//
// the descriptor stays valid, so the blocked read cannot be served by an
// unrelated socket whose descriptor number would have been reused.
void vp_rtsp_client::interrupt() {
    std::lock_guard<std::mutex> guard(m_socket_mutex);
    if (m_socket >= 0) {
        ::shutdown(m_socket, SHUT_RDWR);
    }
}

// ---------------------------------------------------------------------------
// socket helpers
// ---------------------------------------------------------------------------

bool vp_rtsp_client::connect_socket(const vp_rtsp_url& parsed) {
    struct addrinfo hints;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_INET;
    hints.ai_socktype = SOCK_STREAM;

    struct addrinfo* result = nullptr;
    std::string port = std::to_string(parsed.port);
    int status = getaddrinfo(parsed.host.c_str(), port.c_str(), &hints, &result);
    if (status != 0) {
        m_last_error = "cannot resolve host " + parsed.host;
        return false;
    }

    int socket = -1;
    for (struct addrinfo* item = result; item != nullptr; item = item->ai_next) {
        socket = ::socket(item->ai_family, item->ai_socktype, item->ai_protocol);
        if (socket < 0) {
            continue;
        }
        if (::connect(socket, item->ai_addr, item->ai_addrlen) == 0) {
            break;
        }
        ::close(socket);
        socket = -1;
    }
    freeaddrinfo(result);

    if (socket < 0) {
        m_last_error = "cannot connect to " + parsed.host + ":" + std::to_string(parsed.port);
        return false;
    }

    // disable the nagle algorithm, the rtsp messages are small and latency
    // matters more than the packet efficiency here.
    int flag = 1;
    setsockopt(socket, IPPROTO_TCP, TCP_NODELAY, &flag, sizeof(flag));
    set_socket_timeout(socket, m_config.read_timeout_ms);

    {
        // the descriptor is published under the mutex that close() and
        // interrupt() take: they read it to release or to wake it.
        std::lock_guard<std::mutex> guard(m_socket_mutex);
        m_socket = socket;
    }
    return true;
}

bool vp_rtsp_client::setup_udp_socket() {
    // the socket may already exist (a reconnect after a failure).
    if (m_udp_socket >= 0) {
        return true;
    }

    int socket = ::socket(AF_INET, SOCK_DGRAM, 0);
    if (socket < 0) {
        m_last_error = std::string("cannot create the udp socket: ") + strerror(errno);
        return false;
    }

    // bind the socket on an ephemeral port: the rtp and the rtcp ports are
    // allocated in pairs, the rtp port is even so that the rtcp port (the
    // next one) is free.
    struct sockaddr_in address;
    memset(&address, 0, sizeof(address));
    address.sin_family = AF_INET;
    address.sin_addr.s_addr = htonl(INADDR_ANY);
    address.sin_port = 0;

    if (::bind(socket, reinterpret_cast<struct sockaddr*>(&address), sizeof(address)) != 0) {
        m_last_error = std::string("cannot bind the udp socket: ") + strerror(errno);
        ::close(socket);
        return false;
    }

    socklen_t length = sizeof(address);
    if (::getsockname(socket, reinterpret_cast<struct sockaddr*>(&address), &length) != 0) {
        m_last_error = std::string("cannot read the udp port: ") + strerror(errno);
        ::close(socket);
        return false;
    }

    m_udp_socket = socket;
    m_udp_rtp_port = ntohs(address.sin_port);
    m_udp_rtcp_port = m_udp_rtp_port + 1;
    return true;
}

bool vp_rtsp_client::send_all(const void* data, size_t size) {
    const uint8_t* bytes = static_cast<const uint8_t*>(data);
    size_t sent = 0;
    while (sent < size) {
        int fd = -1;
        {
            std::lock_guard<std::mutex> guard(m_socket_mutex);
            fd = m_socket;
        }
        if (fd < 0) {
            m_last_error = "send failed: the connection is closed";
            return false;
        }
        ssize_t written = ::send(fd, bytes + sent, size - sent, MSG_NOSIGNAL);
        if (written < 0) {
            if (errno == EINTR) {
                continue;
            }
            m_last_error = std::string("send failed: ") + strerror(errno);
            return false;
        }
        if (written == 0) {
            m_last_error = "send failed: connection closed";
            return false;
        }
        sent += static_cast<size_t>(written);
    }
    return true;
}

int vp_rtsp_client::receive_some(uint8_t* buffer, size_t capacity) {
    while (true) {
        // the descriptor is read under the guard: the owner of the client
        // may close the connection from another thread while this thread
        // waits for the packets.
        int fd = -1;
        {
            std::lock_guard<std::mutex> guard(m_socket_mutex);
            fd = m_socket;
        }
        if (fd < 0) {
            return -1;
        }
        ssize_t received = ::recv(fd, buffer, capacity, 0);
        if (received < 0) {
            if (errno == EINTR) {
                continue;
            }
            return -1;
        }
        return static_cast<int>(received);
    }
}

// the outcome of the wait: it distinguishes the TIMEOUT (the camera is
// silent) from the ERROR (the socket is gone), because the two are not
// the same event for the pipeline: a silence keeps the session, a broken
// socket tears it down.
vp_rtsp_wait_outcome vp_rtsp_client::wait_readable(int timeout_ms) {
    int fd = -1;
    {
        std::lock_guard<std::mutex> guard(m_socket_mutex);
        fd = m_socket;
    }
    if (fd < 0) {
        return vp_rtsp_wait_outcome::error;
    }
    struct pollfd pfd;
    pfd.fd = fd;
    pfd.events = POLLIN;
    pfd.revents = 0;
    int result = poll(&pfd, 1, timeout_ms);
    if (result > 0) {
        return vp_rtsp_wait_outcome::ready;
    }
    if (result == 0) {
        return vp_rtsp_wait_outcome::timeout;
    }
    // the poll itself failed: the socket is not usable any more.
    return vp_rtsp_wait_outcome::error;
}

// ---------------------------------------------------------------------------
// the keepalive
// ---------------------------------------------------------------------------

// the thread that sends the keepalive.
//
// it only WRITES on the socket: the response of the server arrives on the
// same socket as the rtp packets, and the reader thread is the only one
// that may consume the bytes of the socket.  the reader thread skips the
// response of the keepalive (it is an rtsp message, not an interleaved
// frame) when it parses the incoming data.
void vp_rtsp_client::keepalive_run() {
    vp_utils::set_thread_name("rtsp_keepalive");
    const int interval = m_config.keepalive_interval_ms;
    while (m_keepalive_run.load()) {
        // the wait is done in small steps: the thread must stop quickly
        // when the client is closed.
        for (int waited = 0; waited < interval && m_keepalive_run.load(); waited += 100) {
            std::this_thread::sleep_for(std::chrono::milliseconds(
                std::min(100, interval - waited)));
        }
        if (!m_keepalive_run.load()) {
            return;
        }

        // the request of the keepalive: "GET_PARAMETER" with an empty body
        // is the standard way of asking a server "are you still there?".
        //
        // the cseq is increased for every request: the static one of
        // send_request() is shared by the whole program, and the keepalive
        // runs in its own thread.
        static thread_local int keepalive_cseq = 1000000;
        std::vector<std::pair<std::string, std::string>> headers;
        if (!m_session_id.empty()) {
            headers.push_back({"Session", m_session_id});
        }
        std::string request = build_rtsp_request("GET_PARAMETER",
                                                 m_parsed_url.without_credentials(),
                                                 keepalive_cseq++, headers);
        if (!send_all(request.data(), request.size())) {
            // the connection is broken: the reader thread will notice it
            // and it will reconnect.
            return;
        }
        m_keepalive_count.fetch_add(1);
    }
}

void vp_rtsp_client::start_keepalive() {
    if (m_config.keepalive_interval_ms <= 0) {
        return;
    }
    if (m_keepalive_run.exchange(true)) {
        return;
    }
    m_last_keepalive = std::chrono::steady_clock::now();
    m_keepalive_thread = std::thread(&vp_rtsp_client::keepalive_run, this);
}

void vp_rtsp_client::stop_keepalive() {
    if (!m_keepalive_run.exchange(false)) {
        return;
    }
    if (m_keepalive_thread.joinable()) {
        m_keepalive_thread.join();
    }
}

// ---------------------------------------------------------------------------
// THE SPLIT OF THE READER AND THE CONSUMER.
// ---------------------------------------------------------------------------
//
// see the note of the members in the header: the reader drains the socket and
// it is NEVER blocked by the decoder, the consumer takes the access units from
// the bounded queue.

size_t vp_rtsp_client::max_queued_access_units() {
    // 64 access units by default: a couple of seconds of video at 25 fps.
    //
    // the measurement on the board (12 streams) is the reason of the depth:
    // the shared vpu saturates in bursts, and a shallow queue overflows on
    // every burst, which forces a wait for the next idr (a whole gop of
    // frozen picture).
    static const size_t value = [] {
        const char* env = std::getenv("VP_RTSP_AU_QUEUE_MAX");
        if (env != nullptr) {
            const long parsed = std::strtol(env, nullptr, 10);
            if (parsed > 0) {
                return static_cast<size_t>(parsed);
            }
        }
        return static_cast<size_t>(64);
    }();
    return value;
}

void vp_rtsp_client::start_reader() {
    {
        std::lock_guard<std::mutex> guard(m_au_queue_mutex);
        if (m_reader_thread.joinable()) {
            return;
        }
        m_reader_stop = false;
        // ★ THE READER IS DECLARED BEFORE IT EXISTS.
        //
        //   read_packet() takes the QUEUE path only when m_reader_run is
        //   set (see its first branch). It used to be set by reader_run()
        //   itself, at the top of the thread: between the creation of the
        //   thread below and that first line, a consumer found both flags
        //   false and read the socket DIRECTLY -- on the same m_recv_buffer
        //   as the reader, which has no lock of its own. The result was a
        //   double free of the buffer of the vector (measured on the board
        //   with an instrumented build: vp_rtsp_client.cpp:1781 reached
        //   from reader_run and from read_packet at the same time).
        //
        //   the flag therefore means "a reader is in charge of the socket",
        //   not "the reader has reached its loop".
        m_reader_run = true;
        m_au_queue.clear();
        m_queue_depth.store(0);
        m_overflow_waiting_key = false;
        m_queue_hole.store(false);
    }
    m_reader_thread = std::thread(&vp_rtsp_client::reader_run, this);
}

void vp_rtsp_client::stop_reader() {
    bool was_running = false;
    {
        std::lock_guard<std::mutex> guard(m_au_queue_mutex);
        was_running = m_reader_thread.joinable();
        m_reader_stop = true;
    }
    if (!was_running) {
        return;
    }
    m_au_queue_not_empty.notify_all();
    m_au_queue_not_full.notify_all();
    // the reader may be blocked in a read of the socket: shutdown() wakes it
    // up WITHOUT releasing the descriptor (see interrupt).
    interrupt();
    if (m_reader_thread.joinable()) {
        m_reader_thread.join();
    }
    {
        std::lock_guard<std::mutex> guard(m_au_queue_mutex);
        m_reader_run = false;
        m_au_queue.clear();
        m_queue_depth.store(0);
        m_overflow_waiting_key = false;
        m_queue_hole.store(false);
    }
}

void vp_rtsp_client::reader_run() {
    vp_utils::set_thread_name("rtsp_reader");

    while (true) {
        {
            std::lock_guard<std::mutex> guard(m_au_queue_mutex);
            if (m_reader_stop) {
                return;
            }
            // the reader is ALIVE: the consumers take the queue path.
            m_reader_run = true;
        }

        vp_media_packet packet;
        // the RAW path: the reader never waits on the queue that it fills.
        if (!read_packet_from_socket(packet)) {
            // the connection is broken: the consumer must know it PROMPTLY,
            // or it would wait for an access unit that will never come.
            {
                std::lock_guard<std::mutex> guard(m_au_queue_mutex);
                m_reader_run = false;
                m_reader_stop = true;
            }
            m_au_queue_not_full.notify_all();
            m_au_queue_not_empty.notify_all();
            return;
        }

        {
            std::unique_lock<std::mutex> lock(m_au_queue_mutex);
            if (m_reader_stop) {
                return;
            }

            // ------------------------------------------------------------
            // THE QUEUE IS FULL: THE CONSUMER IS SLOWER THAN THE SOURCE.
            // ------------------------------------------------------------
            //
            // THE READER MUST NEVER WAIT HERE: it is the only one that
            // drains the socket, and a reader that waits lets the receive
            // queue of the kernel grow (measured at 28 MB before the
            // split), the server then cannot write any more, and it DROPS
            // the rtp packets of the sessions it cannot serve.
            //
            // the queue is therefore EMPTIED, and the delivery pauses until
            // a COMPLETE key picture: a later P/B picture may reference a
            // picture that will never reach the decoder.
            if (m_au_queue.size() >= max_queued_access_units() &&
                !m_overflow_waiting_key) {
                m_queue_drops.fetch_add(1);
                m_au_queue.clear();
                m_queue_depth.store(0);
                m_overflow_waiting_key = true;
                m_queue_hole.store(true);
                m_au_queue_not_full.notify_all();
            }

            if (m_overflow_waiting_key) {
                // only a complete idr reopens the delivery: a broken one has
                // a hole in it, and its references are unusable.
                if (!packet.key_frame || packet.broken_reference) {
                    continue;
                }
                m_overflow_waiting_key = false;
                m_queue_hole.store(false);
                // the consumer must know that the chain of the references
                // was broken, even though the idr itself is self contained.
                packet.discontinuity = true;
            }

            m_au_queue.push_back(std::move(packet));
            m_queue_depth.store(m_au_queue.size());
            m_au_queue_not_empty.notify_one();
        }
    }
}

// skip ONE rtsp message that arrived in the middle of the interleaved
// stream.
//
// WHY IT EXISTS:
//
// the keepalive is sent by its own thread and the server answers on the
// same socket as the rtp packets.  the reader thread is the only one that
// may consume the bytes of the socket, so it is the one that skips the
// response of the keepalive.
//
// the message is dropped: nothing needs it.  the reader only has to know
// where it ends, so that the next interleaved frame can be found.
// ------------------------------------------------------------------
// THE RECOGNITION OF A RAW RTP PACKET (the P12 fix).
// ------------------------------------------------------------------
//
// the server of the board sends the packets of the tracks that were NOT
// set up RAW, that is without the interleaved framing.  the client has to
// recognise them, otherwise it takes them for the response of the
// keepalive and the receive buffer grows until it is full (see the
// comment of resync_past_raw_rtp).
//
// the recognition is STRICT, on purpose: a false positive would drop a
// part of the video.
//
//   - the version of the rtp header MUST be 2 (the two high bits of the
//     first byte),
//   - the payload type MUST be one of the payload types of the sdp: the
//     sdp is the contract of the server, and it declares the payload type
//     of every track (96 for the audio of the board, 97 for the video),
//   - the header must be at least 12 bytes long, and the length of the
//     header (the csrc count and the extension) must be consistent with
//     the bytes that are available.
//
// the payload type is the STRONGEST criterion: the first bytes of an rtsp
// message are "RTSP/1.0", that is 0x52 ('R'), and 0x52 & 0xc0 is 0x40:
// the version would be 1, not 2.  an rtsp message is therefore never
// mistaken for a raw rtp packet.
// ------------------------------------------------------------------
bool vp_rtp_looks_like_raw_packet(const std::vector<uint8_t>& buffer,
                                  const std::vector<uint8_t>& sdp_payload_types) {
    // the minimum size of an rtp header.
    if (buffer.size() < 12) {
        return false;
    }

    // the version: it MUST be 2.
    const uint8_t version = (buffer[0] >> 6) & 0x03;
    if (version != 2) {
        return false;
    }

    // the payload type: it MUST be one of the sdp.
    //
    // when the sdp does not give any payload type (a server that does not
    // declare them), the recognition is not possible: the raw packets are
    // then not recognised, and the old behaviour applies.  it is the safe
    // choice: a false positive would drop the video.
    if (sdp_payload_types.empty()) {
        return false;
    }
    const uint8_t payload_type = buffer[1] & 0x7f;
    if (std::find(sdp_payload_types.begin(), sdp_payload_types.end(),
                  payload_type) == sdp_payload_types.end()) {
        return false;
    }

    // the length of the header must be consistent with the bytes that are
    // available.
    return vp_rtp_header_length(buffer) > 0;
}

// the length of the header of the rtp packet that starts the buffer.
//
// it is 12 bytes + 4 bytes per csrc + the extension (4 bytes + the words
// it carries).
//
// it returns 0 when the header is not complete.
size_t vp_rtp_header_length(const std::vector<uint8_t>& buffer) {
    if (buffer.size() < 12) {
        return 0;
    }
    const bool has_extension = (buffer[0] & 0x10) != 0;
    const size_t csrc_count = buffer[0] & 0x0f;
    size_t header_length = 12 + csrc_count * 4;
    if (has_extension) {
        if (buffer.size() < header_length + 4) {
            return 0;
        }
        const size_t extension_words =
            (static_cast<size_t>(buffer[header_length + 2]) << 8) |
            buffer[header_length + 3];
        header_length += 4 + extension_words * 4;
    }
    if (header_length > buffer.size()) {
        return 0;
    }
    return header_length;
}

// ------------------------------------------------------------------
// THE RESYNCHRONISATION ON A RAW RTP PACKET (the P12 fix).
// ------------------------------------------------------------------
//
// the raw rtp packets are DROPPED: they belong to a track that was not set
// up (the audio), and the client does not decode the audio.
//
// the difficulty is to know where a raw packet ENDS: the rtp header does
// not carry the size of the payload.  the only reliable boundary is the
// next '$' marker of the interleaved framing (the next packet of the
// video), or the next raw packet.
//
// the algorithm:
//
//   1. the length of the header is computed (the csrc count and the
//      extension),
//   2. the payload type and the marker bit of the header are read: they
//      give the length of the payload of an AAC packet (the sdp gives the
//      "sizelength", which is 13 bits for the board, and the mode is
//      "AAC-hbr": the payload starts with a 13 bits length),
//   3. when the length of the payload cannot be computed, the packet is
//      dropped up to the next '$' marker (or up to the next byte that
//      starts a raw rtp packet).
//
// the resynchronisation is BOUNDED: it never scans more than the limit, and
// the buffer is never allowed to grow for ever.
// ------------------------------------------------------------------
bool vp_rtsp_client::resync_to_interleaved_header() {
    // THE RESYNCHRONISATION ON THE FRAMING OF THE INTERLEAVED STREAM.
    //
    // the buffer no longer starts on the boundary of a message (see the
    // caller): it is scanned for the next "$ <channel> <length>" header
    // whose channel is one of ours and whose length is plausible, and
    // everything before it is dropped.
    //
    // it never drops MORE than the buffer holds: when no header is found,
    // the whole buffer is dropped (the bytes are unusable anyway), and the
    // caller reads more.
    for (size_t offset = 1; offset + INTERLEAVE_HEADER_SIZE <= m_recv_buffer.size(); offset++) {
        if (m_recv_buffer[offset] != 0x24) {
            continue;
        }
        const int candidate_channel = m_recv_buffer[offset + 1];
        const size_t candidate_length =
            (static_cast<size_t>(m_recv_buffer[offset + 2]) << 8) | m_recv_buffer[offset + 3];
        // the channel must be one the sdp announced (the rtp one, or its
        // rtcp companion), and the length must be plausible.
        if (candidate_channel != m_rtp_channel && candidate_channel != m_rtp_channel + 1) {
            continue;
        }
        if (candidate_length == 0 || candidate_length > RTP_PACKET_MAX_SIZE) {
            continue;
        }
        m_recv_buffer.erase(m_recv_buffer.begin(), m_recv_buffer.begin() + offset);
        return true;
    }
    // nothing usable: the buffer is dropped, and the next read starts over.
    m_recv_buffer.clear();
    return true;
}

bool vp_rtsp_client::resync_past_raw_rtp() {
    const size_t max_bytes = m_config.max_rtsp_message_bytes > 0
        ? static_cast<size_t>(m_config.max_rtsp_message_bytes)
        : 65536;

    // the scan is bounded: the buffer cannot hold more than the limit.
    if (m_recv_buffer.size() > max_bytes) {
        // the buffer is too big: it is the symptom of a stream that does
        // not resynchronise.  the connection is broken, the caller
        // reconnects: the video is then received again, and the resync
        // starts from a clean state.
        m_last_error = "the receive buffer overflowed: the stream is not framed";
        return false;
    }

    const size_t header_length = vp_rtp_header_length(m_recv_buffer);
    if (header_length == 0) {
        m_last_error = "the raw rtp packet is truncated";
        return false;
    }

    // ------------------------------------------------------------------
    // THE LENGTH OF THE PAYLOAD.
    // ------------------------------------------------------------------
    //
    // the payload of an aac packet (the mode "AAC-hbr") starts with a
    // 13 bits length (the "sizelength" of the fmtp of the sdp).
    //
    // the server of the board declares "sizelength=13;indexlength=3;
    // indexdeltalength=3", so the first two bytes of the payload give the
    // length of the aac frame.
    //
    // the length is only used when it is CONSISTENT: it must leave at
    // least the header in the buffer, and the byte that follows must be
    // the start of something that can be resynchronised (a '$' marker, or
    // a raw rtp packet).  otherwise the length is not trusted.
    // ------------------------------------------------------------------
    size_t packet_length = 0;
    if (m_recv_buffer.size() >= header_length + 2) {
        const size_t aac_length =
            (static_cast<size_t>(m_recv_buffer[header_length]) << 5) |
            (static_cast<size_t>(m_recv_buffer[header_length + 1]) >> 3);
        const size_t total = header_length + aac_length;
        if (total > header_length && total <= max_bytes &&
            m_recv_buffer.size() >= total) {
            const uint8_t next = m_recv_buffer[total];
            const bool next_is_marker = (next == '$');
            const bool next_is_rtp = ((next >> 6) & 0x03) == 2;
            if (next_is_marker || next_is_rtp) {
                packet_length = total;
            }
        }
    }

    if (packet_length == 0) {
        // the length of the payload is unknown: the packet is dropped up to
        // the next '$' marker (the next interleaved frame of the video) or
        // up to the next byte that starts a raw rtp packet.
        size_t skip = 1;
        while (skip < m_recv_buffer.size()) {
            const uint8_t c = m_recv_buffer[skip];
            if (c == '$') {
                break;
            }
            if (((c >> 6) & 0x03) == 2 && skip + 12 <= m_recv_buffer.size() &&
                vp_rtp_looks_like_raw_packet(
                    std::vector<uint8_t>(m_recv_buffer.begin() + skip, m_recv_buffer.end()),
                    m_sdp_payload_types)) {
                break;
            }
            skip++;
        }
        packet_length = skip;
        // THE PROBE: the fallback path is the DANGEROUS one: it scans for
        // the next '$' byte, and the video payload CONTAINS 0x24 bytes (one
        // every 256 bytes on average).  when the scan stops on such a byte,
        // the video bytes in between are EATEN.
        m_resync_fallback_calls++;
        m_resync_fallback_bytes += packet_length;
    } else {
        m_resync_aac_calls++;
    }

    m_raw_rtp_dropped++;
    m_recv_buffer.erase(m_recv_buffer.begin(), m_recv_buffer.begin() + packet_length);

    // ------------------------------------------------------------------
    // THE SHRINKING OF THE BUFFER (the P12 fix).
    // ------------------------------------------------------------------
    //
    // a std::vector NEVER gives its memory back: when the buffer grows to
    // 64 kB (which it did, at every reconnection, because the raw packets
    // were taken for rtsp messages), that 64 kB block stays for the whole
    // life of the process.
    //
    // the buffer is therefore SHRUNK when it is much bigger than what it
    // holds: the memory is given back to the system, and the next
    // allocation is done with a fresh block.
    // ------------------------------------------------------------------
    if (m_recv_buffer.capacity() > 65536 &&
        m_recv_buffer.size() < m_recv_buffer.capacity() / 4) {
        std::vector<uint8_t> shrunk(m_recv_buffer.begin(), m_recv_buffer.end());
        m_recv_buffer.swap(shrunk);
    }

    return true;
}

// skip ONE rtsp message that arrived in the middle of the interleaved
// stream (the response of the keepalive).
//
// the message is dropped: nothing needs it.  the reader only has to know
// where it ends, so that the next interleaved frame can be found.
bool vp_rtsp_client::skip_rtsp_message() {
    // ------------------------------------------------------------------
    // THE BOUNDS OF THE SKIP (the P9 fix).
    // ------------------------------------------------------------------
    //
    // the skip reads from the socket until the rtsp message is complete.
    // it is bounded in three ways:
    //
    //   1. the SIZE of the message: an rtsp message of more than
    //      max_rtsp_message_bytes is not an rtsp message.
    //   2. the TIME of the skip: the message must be complete in
    //      skip_message_timeout_ms.
    //   3. the COST of an iteration: the scan is done IN PLACE on the
    //      bytes of the headers, and the headers are bounded, so the loop
    //      cannot burn the cpu (the old implementation copied the whole
    //      buffer on every iteration: it was quadratic).
    //
    // WHY THE BOUNDS ARE NEEDED (the measurement on the board):
    //
    // the reader of the camera 1 (the server 10.5.90.121:8554/cam12) was
    // stuck in this loop for hours:
    //
    //   - the kernel receive queue of its socket grew to 1.5MB, the four
    //     other streams had a queue of 0 bytes: the reader never read the
    //     socket any more,
    //   - the thread burned 3200 seconds of user time and 3000 seconds of
    //     system time (the four other readers used 40 to 140 ticks each),
    //   - the counter of the decoded pictures was FROZEN, the watchdog
    //     rebuilt the decoder channel every 60 seconds (108 times), and the
    //     stream was dead.
    //
    // the trigger is a server whose response to the keepalive is not a
    // complete rtsp message (a truncated response, or a response whose
    // content-length does not match its body): the message is never
    // complete, the loop never returned, and the stream was starved.
    //
    const size_t max_bytes = m_config.max_rtsp_message_bytes > 0
        ? static_cast<size_t>(m_config.max_rtsp_message_bytes)
        : 65536;
    const auto deadline = std::chrono::steady_clock::now() +
                          std::chrono::milliseconds(std::max(0, m_config.skip_message_timeout_ms));

    // the message must be complete in the buffer, otherwise the rest of it
    // must be read first.
    while (true) {
        // THE SCAN IS DONE IN PLACE: there is no copy of the buffer, and
        // the cost of the iteration is the cost of the scan of the
        // headers, not the cost of the copy of the whole buffer.
        size_t length = 0;
        const int status = scan_rtsp_message_in_place(m_recv_buffer, max_bytes, length);
        if (status > 0) {
            // the message is complete: it is dropped.
            m_recv_buffer.erase(m_recv_buffer.begin(), m_recv_buffer.begin() + length);
            return true;
        }
        if (status < 0) {
            // the buffer cannot hold a valid rtsp message: the stream is
            // broken and the connection must be dropped (the caller
            // reconnects).
            m_last_error = "the rtsp message is malformed: the stream is broken";
            return false;
        }

        // the message is not complete yet: check the bounds BEFORE reading
        // more, so that the loop cannot run for ever.
        if (m_recv_buffer.size() >= max_bytes) {
            VP_WARN(vp_utils::string_format(
                "the rtsp message is too long (%zu bytes), it starts with: %s",
                m_recv_buffer.size(), describe_buffer_head(m_recv_buffer).c_str()));
            m_last_error = "the rtsp message is too long: the stream is broken";
            return false;
        }

        if (std::chrono::steady_clock::now() >= deadline) {
            VP_WARN(vp_utils::string_format(
                "the rtsp message is not complete before the deadline (%zu bytes "
                "in the buffer), it starts with: %s",
                m_recv_buffer.size(), describe_buffer_head(m_recv_buffer).c_str()));
            m_last_error = "the rtsp message is not complete before the deadline";
            return false;
        }

        // read more.
        uint8_t chunk[4096];
        int received = receive_some(chunk, sizeof(chunk));
        if (received <= 0) {
            if (received == 0) {
                m_last_error = "the connection was closed by the peer";
            } else {
                m_last_error = std::string("recv failed: ") + strerror(errno);
            }
            return false;
        }
        m_recv_buffer.insert(m_recv_buffer.end(), chunk, chunk + received);
    }
}

// ---------------------------------------------------------------------------
// rtsp message helpers
// ---------------------------------------------------------------------------

bool vp_rtsp_client::send_request(const std::string& method, const std::string& uri,
                                   const std::vector<std::pair<std::string, std::string>>& headers,
                                   vp_rtsp_response& response) {
    // the cseq is increased for every request.
    static thread_local int cseq = 1;

    std::vector<std::pair<std::string, std::string>> all_headers;
    all_headers.push_back({"User-Agent", m_config.user_agent});

    // add the authorization header when the credentials are known.
    if (!m_parsed_url.user.empty() && !m_auth_nonce.empty()) {
        all_headers.push_back({"Authorization", build_digest_auth(
            m_parsed_url.user, m_parsed_url.password, method, uri, m_auth_nonce)});
    }

    // echo the session id back when the server provided one.
    if (!m_session_id.empty()) {
        all_headers.push_back({"Session", m_session_id});
    }

    all_headers.insert(all_headers.end(), headers.begin(), headers.end());

    std::string request = build_rtsp_request(method, uri, cseq++, all_headers);
    if (!send_all(request.data(), request.size())) {
        return false;
    }
    return receive_response(response);
}

bool vp_rtsp_client::receive_response(vp_rtsp_response& response) {
    // read until a complete message is available.
    while (true) {
        // a server may start sending the interleaved rtp packets before the
        // response to the play request has been received: the interleaved
        // frames are dropped here, they are read again by the rtp reader.
        //
        // without this the response parsing fails, because the buffer does
        // not start with the "RTSP/1.0" of a response any more.
        if (!m_recv_buffer.empty() && m_recv_buffer[0] == '$') {
            if (m_recv_buffer.size() < INTERLEAVE_HEADER_SIZE) {
                // wait for the rest of the header.
                uint8_t chunk[64];
                int received = receive_some(chunk, sizeof(chunk));
                if (received <= 0) {
                    m_last_error = "the connection was closed by the peer";
                    return false;
                }
                m_recv_buffer.insert(m_recv_buffer.end(), chunk, chunk + received);
                continue;
            }
            size_t length = (static_cast<size_t>(m_recv_buffer[2]) << 8) | m_recv_buffer[3];
            while (m_recv_buffer.size() < INTERLEAVE_HEADER_SIZE + length) {
                uint8_t chunk[4096];
                int received = receive_some(chunk, sizeof(chunk));
                if (received <= 0) {
                    m_last_error = "the connection was closed by the peer";
                    return false;
                }
                m_recv_buffer.insert(m_recv_buffer.end(), chunk, chunk + received);
            }
            m_recv_buffer.erase(m_recv_buffer.begin(),
                                m_recv_buffer.begin() + INTERLEAVE_HEADER_SIZE + length);
            continue;
        }

        // THE SCAN IS DONE IN PLACE (the P9 fix): the old code copied the
        // whole buffer into a fresh std::string on every iteration, which
        // is quadratic and burns the cpu when the buffer is large.
        size_t length = 0;
        const int status = scan_rtsp_message_in_place(m_recv_buffer, kRtspMessageMaxBytes, length);
        if (status > 0) {
            // only the bytes of the message are copied: the message is
            // short, and the copy is bounded.
            std::string message(reinterpret_cast<const char*>(m_recv_buffer.data()), length);
            m_recv_buffer.erase(m_recv_buffer.begin(), m_recv_buffer.begin() + length);
            if (!parse_rtsp_response(message, response)) {
                m_last_error = "cannot parse the rtsp response";
                return false;
            }
            return true;
        }
        if (status < 0) {
            m_last_error = "the rtsp response is malformed: the stream is broken";
            return false;
        }

        uint8_t chunk[4096];
        int received = receive_some(chunk, sizeof(chunk));
        if (received <= 0) {
            if (received == 0) {
                m_last_error = "the connection was closed by the peer";
            } else {
                m_last_error = std::string("recv failed: ") + strerror(errno);
            }
            return false;
        }
        m_recv_buffer.insert(m_recv_buffer.end(), chunk, chunk + received);
    }
}

// ---------------------------------------------------------------------------
// the negotiation steps
// ---------------------------------------------------------------------------

bool vp_rtsp_client::do_options() {
    vp_rtsp_response response;
    if (!send_request("OPTIONS", m_parsed_url.without_credentials(), {}, response)) {
        return false;
    }
    if (!response.ok()) {
        m_last_error = "OPTIONS failed with status " + std::to_string(response.status_code);
        return false;
    }
    return true;
}

bool vp_rtsp_client::do_describe() {
    vp_rtsp_response response;
    std::vector<std::pair<std::string, std::string>> headers = {{"Accept", "application/sdp"}};
    if (!send_request("DESCRIBE", m_parsed_url.without_credentials(), headers, response)) {
        return false;
    }

    // handle the authentication challenge.
    if (response.status_code == 401 && !m_parsed_url.user.empty()) {
        // the challenge carries the nonce, keep it for the next attempt.
        std::string www_auth = response.header("www-authenticate");
        size_t nonce_pos = www_auth.find("nonce=\"");
        if (nonce_pos != std::string::npos) {
            size_t nonce_end = www_auth.find('"', nonce_pos + 7);
            if (nonce_end != std::string::npos) {
                m_auth_nonce = www_auth.substr(nonce_pos + 7, nonce_end - nonce_pos - 7);
            }
        }
        if (!send_request("DESCRIBE", m_parsed_url.without_credentials(), headers, response)) {
            return false;
        }
    }

    if (!response.ok()) {
        m_last_error = "DESCRIBE failed with status " + std::to_string(response.status_code);
        return false;
    }

    // parse the sdp.
    vp_sdp_info sdp_info;
    if (!parse_sdp(response.body, sdp_info)) {
        m_last_error = "cannot parse the sdp returned by the server";
        return false;
    }

    const vp_sdp_track* track = sdp_info.find_video_track();
    if (track == nullptr) {
        m_last_error = "the sdp does not carry any video track";
        return false;
    }

    m_stream_info.codec = track->codec;
    m_stream_info.width = track->width;
    m_stream_info.height = track->height;
    m_stream_info.param_sets = track->param_sets;
    m_stream_info.param_sets_ready = track->param_sets_ready;

    // remember the control attribute, the setup request must use it.
    m_stream_info.uri = track->control;

    // ------------------------------------------------------------------
    // THE PAYLOAD TYPE OF THE VIDEO (the fix of the "corrupt slice").
    // ------------------------------------------------------------------
    //
    // the server of the board sends SEVERAL STREAMS of video in the SAME
    // interleaved channel (they were measured: 3 to 4 different ssrc on the
    // same channel of cam11).  every one of them carries the payload type
    // of the video, but only ONE of them is the stream that the client
    // asked for.
    //
    // the payload type is NOT enough to tell them apart: they all carry the
    // same one (97 for the h264 of the board).  the ssrc is the only
    // reliable discriminator.
    //
    // the payload type is nevertheless kept: it is the first filter, and it
    // removes the audio (96) without any doubt.
    m_video_payload_type = static_cast<uint8_t>(track->payload_type & 0x7f);

    // ------------------------------------------------------------------
    // THE PAYLOAD TYPES OF THE SDP (the P12 fix).
    // ------------------------------------------------------------------
    //
    // the payload types of ALL the tracks are remembered, not only the one
    // of the video: they are used to tell a raw rtp packet of the stream
    // from the bytes of something else (see looks_like_raw_rtp).
    //
    // the server of the board sends the audio RAW, that is without the
    // interleaved framing: the client has to be able to recognise those
    // packets to drop them instead of taking them for an rtsp message.
    // ------------------------------------------------------------------
    m_sdp_payload_types.clear();
    for (const auto& sdp_track : sdp_info.tracks) {
        const uint8_t payload_type = static_cast<uint8_t>(sdp_track.payload_type & 0x7f);
        if (std::find(m_sdp_payload_types.begin(), m_sdp_payload_types.end(),
                      payload_type) == m_sdp_payload_types.end()) {
            m_sdp_payload_types.push_back(payload_type);
        }
    }

    return true;
}

bool vp_rtsp_client::do_setup() {
    // the control attribute of the track carries the uri to set up.
    // it may be relative ("trackID=0") or absolute.
    std::string control = m_stream_info.uri;
    if (control.empty()) {
        control = "trackID=0";
    }

    std::string setup_uri;
    if (control.find("rtsp://") == 0) {
        setup_uri = control;
    } else {
        setup_uri = m_parsed_url.without_credentials();
        if (setup_uri.back() != '/') {
            setup_uri += "/";
        }
        setup_uri += control;
    }

    std::vector<std::pair<std::string, std::string>> headers;
    if (m_config.prefer_tcp) {
        headers.push_back({"Transport", "RTP/AVP/TCP;unicast;interleaved=0-1"});
    } else {
        // the udp transport: the client announces the ports it listens on,
        // the server sends the rtp packets to the rtp one.
        //
        // the socket must exist before the setup request is sent, the ports
        // it is bound to are the ones announced in the transport header.
        if (!setup_udp_socket()) {
            return false;
        }
        headers.push_back({"Transport", "RTP/AVP;unicast;client_port=" +
                                            std::to_string(m_udp_rtp_port) + "-" +
                                            std::to_string(m_udp_rtcp_port)});
    }

    vp_rtsp_response response;
    if (!send_request("SETUP", setup_uri, headers, response)) {
        return false;
    }

    // some servers challenge the setup, retry it with the credentials.
    if (response.status_code == 401 && !m_parsed_url.user.empty()) {
        std::string www_auth = response.header("www-authenticate");
        size_t nonce_pos = www_auth.find("nonce=\"");
        if (nonce_pos != std::string::npos) {
            size_t nonce_end = www_auth.find('"', nonce_pos + 7);
            if (nonce_end != std::string::npos) {
                m_auth_nonce = www_auth.substr(nonce_pos + 7, nonce_end - nonce_pos - 7);
            }
        }
        if (!send_request("SETUP", setup_uri, headers, response)) {
            return false;
        }
    }

    if (!response.ok()) {
        m_last_error = "SETUP failed with status " + std::to_string(response.status_code);
        return false;
    }

    // remember the session id returned by the server.
    std::string session = response.header("session");
    if (!session.empty()) {
        size_t semicolon = session.find(';');
        m_session_id = (semicolon == std::string::npos) ? session : session.substr(0, semicolon);
        m_session_id = trim_spaces(m_session_id);
    }

    // parse the negotiated transport.
    std::string transport = response.header("transport");
    vp_rtsp_transport negotiated;
    if (!transport.empty() && parse_transport_header(transport, negotiated)) {
        m_interleaved = negotiated.interleaved;
        m_rtp_channel = negotiated.rtp_channel;
        m_rtcp_channel = negotiated.rtcp_channel;
    } else {
        // fall back on what we requested.
        m_interleaved = m_config.prefer_tcp;
    }

    return true;
}

bool vp_rtsp_client::do_play() {
    std::string play_uri = m_parsed_url.without_credentials();
    vp_rtsp_response response;
    if (!send_request("PLAY", play_uri, {{"Range", "npt=0.000-"}}, response)) {
        return false;
    }
    if (!response.ok()) {
        m_last_error = "PLAY failed with status " + std::to_string(response.status_code);
        return false;
    }
    return true;
}

// ---------------------------------------------------------------------------
// open / read
// ---------------------------------------------------------------------------

bool vp_rtsp_client::open(const std::string& url) {
    // serialised with close(): see close().
    std::lock_guard<std::recursive_mutex> session_guard(m_session_mutex);
    close();

    m_url = url;
    m_last_error.clear();
    m_packet_count = 0;

    if (!parse_rtsp_url(url, m_parsed_url)) {
        m_last_error = "cannot parse the url " + url;
        return false;
    }

    if (!connect_socket(m_parsed_url)) {
        return false;
    }

    if (!do_options()) {
        close();
        return false;
    }
    if (!do_describe()) {
        close();
        return false;
    }
    if (!do_setup()) {
        close();
        return false;
    }
    if (!do_play()) {
        close();
        return false;
    }

    reset_depacketizer();

    // the keepalive is started when the session is established: it is what
    // keeps the session open (the server closes a session that sends
    // nothing for a while).
    start_keepalive();

    // the reader is started LAST: the session is established, and the
    // socket is drained by the dedicated thread from now on.
    start_reader();

    return true;
}

int vp_rtsp_client::deadline_for(int configured_ms, int gop_ms,
                                 int factor, int divisor) {
    if (configured_ms <= 0 || gop_ms <= 0 || divisor <= 0 || factor <= 0) {
        return configured_ms;
    }
    const int64_t gop_based =
        static_cast<int64_t>(gop_ms) * factor / divisor;
    if (gop_based > configured_ms) {
        return static_cast<int>(std::min<int64_t>(gop_based, INT32_MAX));
    }
    return configured_ms;
}

void vp_rtsp_client::note_key_frame() {
    const auto now = std::chrono::steady_clock::now();
    if (m_last_key_frame_time != std::chrono::steady_clock::time_point()) {
        const auto interval = std::chrono::duration_cast<std::chrono::milliseconds>(
            now - m_last_key_frame_time).count();
        // a sane bound: a gop of a live camera is seconds, not hours.  a
        // longer gap is a reconnection, and it says nothing about the gop.
        if (interval > 100 && interval < 60000) {
            m_key_frame_interval_ms.store(static_cast<int>(interval));
        }
    }
    m_last_key_frame_time = now;
}

void vp_rtsp_client::reset_depacketizer() {
    m_access_unit.clear();
    m_access_unit_key_frame = false;
    m_have_seq = false;
    m_have_last_timestamp = false;
    m_pts_accum_us = 0;
    m_have_fps_window = false;
    // the time of the last key frame is dropped (the interval across a
    // reconnection says nothing about the gop) but the MEASURED interval is
    // KEPT: it is what the deadline of the next wait is sized on, and a
    // stream that was reopened must not have to relearn it from zero.
    m_last_key_frame_time = std::chrono::steady_clock::time_point();
    // the demultiplexing state: after a reconnection the server may pick
    // another ssrc for the stream, so the client must learn it again.
    m_have_video_ssrc = false;
    m_video_ssrc = 0;
    m_have_fu_started = false;
    m_access_unit_broken = false;
    m_access_unit_dropped = false;
    // the demultiplexing state: after a reconnection the server may pick
    // another ssrc for the stream, so the client must learn it again.
    m_streams.clear();
    m_discovered_streams = 0;
    m_stream_switches = 0;
}

bool vp_rtsp_client::read_rtp_packet(std::vector<uint8_t>& payload) {
    if (m_interleaved) {
        // the rtp packets are interleaved inside the rtsp connection.
        while (true) {
            // the buffer may already hold a complete frame.
            if (m_recv_buffer.size() >= INTERLEAVE_HEADER_SIZE) {
                if (m_recv_buffer[0] != '$') {
                    // ----------------------------------------------------------------
                    // IT IS NOT AN INTERLEAVED FRAME (the P12 fix).
                    // ----------------------------------------------------------------
                    //
                    // there are TWO possibilities:
                    //
                    //   1. it is the RESPONSE OF THE KEEPALIVE: it is an rtsp
                    //      message, and it is skipped,
                    //   2. it is a RAW RTP PACKET: the server sends the
                    //      packets of the tracks that were not set up
                    //      without the interleaved framing (it is a
                    //      violation of the rfc 2326, but the server of
                    //      the board does it for the audio track).
                    //
                    // the OLD code always took the first branch, and it was
                    // FATAL: skip_rtsp_message() reads the socket until it
                    // finds the end of an rtsp message ("\r\n\r\n"), and a
                    // raw rtp packet NEVER contains that sequence.  the
                    // receive buffer therefore grew until it reached
                    // max_rtsp_message_bytes (64 kB), the reader was busy
                    // scanning it, the video was starved, and the stream
                    // died with "the rtsp message is malformed".
                    //
                    // the raw packets are recognised and DROPPED here: they
                    // belong to another track (the audio), and the client
                    // does not decode the audio.
                    // ----------------------------------------------------------------
                    if (vp_rtp_looks_like_raw_packet(m_recv_buffer, m_sdp_payload_types)) {
                        if (!resync_past_raw_rtp()) {
                            return false;
                        }
                        continue;
                    }

                    // it is an rtsp message: the only one that can arrive
                    // here is the RESPONSE OF THE KEEPALIVE (the keepalive
                    // thread writes it on the socket and the server answers
                    // on the same socket as the rtp packets).
                    //
                    // the response is parsed and DROPPED: the reader thread
                    // is the only one that may consume the bytes of the
                    // socket.
                    if (!skip_rtsp_message()) {
                        // THE BOUNDARY WAS LOST, THE STREAM IS NOT DEAD.
                        //
                        // the keepalive WRITES on the socket from its own
                        // thread while the reader consumes the same bytes,
                        // so the answer of the server can interleave with
                        // the rtp frames: the reader then starts in the
                        // MIDDLE of a message, and the parse fails.
                        //
                        // dropping the connection is a costly reaction
                        // (the whole session is rebuilt, and the camera is
                        // black for seconds): the buffer is RESYNCHRONISED
                        // on the next interleaved header instead, which is
                        // what the raw rtp path already does.
                        //
                        // MEASURED ON THE BOARD: after one hour, "the rtsp
                        // message is malformed" was the most frequent
                        // warning of the run, on ten cameras out of twelve.
                        m_boundary_resyncs++;
                        if (!resync_to_interleaved_header()) {
                            return false;
                        }
                        continue;
                    }
                    continue;
                }
                int channel = m_recv_buffer[1];
                size_t length = (static_cast<size_t>(m_recv_buffer[2]) << 8) | m_recv_buffer[3];

                if (m_recv_buffer.size() >= INTERLEAVE_HEADER_SIZE + length) {
                    // this is the rtp channel we are interested in.
                    if (channel == m_rtp_channel) {
                        payload.assign(m_recv_buffer.begin() + INTERLEAVE_HEADER_SIZE,
                                       m_recv_buffer.begin() + INTERLEAVE_HEADER_SIZE + length);
                        m_recv_buffer.erase(m_recv_buffer.begin(),
                                            m_recv_buffer.begin() + INTERLEAVE_HEADER_SIZE + length);
                        return true;
                    }
                    // another channel (rtcp for instance), drop it.
                    m_recv_buffer.erase(m_recv_buffer.begin(),
                                        m_recv_buffer.begin() + INTERLEAVE_HEADER_SIZE + length);
                    continue;
                }

                // wait for the rest of the frame.
                const vp_rtsp_wait_outcome outcome = wait_readable(m_config.read_timeout_ms);
                if (outcome != vp_rtsp_wait_outcome::ready) {
                    // the timeout is the SILENCE of the camera, not the death
                    // of the session: the flag tells the caller to keep it.
                    m_last_read_timed_out = (outcome == vp_rtsp_wait_outcome::timeout);
                    m_last_error = m_last_read_timed_out
                        ? "the camera is silent"
                        : "the socket is not readable any more";
                    return false;
                }
            } else {
                const vp_rtsp_wait_outcome outcome = wait_readable(m_config.read_timeout_ms);
                if (outcome != vp_rtsp_wait_outcome::ready) {
                    m_last_read_timed_out = (outcome == vp_rtsp_wait_outcome::timeout);
                    m_last_error = m_last_read_timed_out
                        ? "the camera is silent"
                        : "the socket is not readable any more";
                    return false;
                }
            }

            uint8_t chunk[8192];
            int received = receive_some(chunk, sizeof(chunk));
            if (received <= 0) {
                if (received == 0) {
                    m_last_error = "the connection was closed by the peer";
                } else {
                    m_last_error = std::string("recv failed: ") + strerror(errno);
                }
                return false;
            }
            m_recv_buffer.insert(m_recv_buffer.end(), chunk, chunk + received);
        }
    }

    // the udp transport: the rtp packets arrive on the udp socket, not on
    // the rtsp control connection.
    while (true) {
        if (m_udp_socket < 0) {
            m_last_error = "the udp socket is not available";
            return false;
        }
        struct pollfd pfd;
        pfd.fd = m_udp_socket;
        pfd.events = POLLIN;
        pfd.revents = 0;
        int result = poll(&pfd, 1, m_config.read_timeout_ms);
        if (result <= 0) {
            // the timeout is the SILENCE of the camera; a failure of the poll
            // is the death of the socket.
            m_last_read_timed_out = (result == 0);
            m_last_error = m_last_read_timed_out
                ? "the camera is silent"
                : "the udp socket is not readable any more";
            return false;
        }
        uint8_t buffer[RTP_PACKET_MAX_SIZE];
        ssize_t received = ::recv(m_udp_socket, buffer, sizeof(buffer), 0);
        if (received <= 0) {
            if (received < 0 && errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) {
                m_last_error = std::string("recv failed: ") + strerror(errno);
                return false;
            }
            continue;
        }
        payload.assign(buffer, buffer + received);
        return true;
    }
}

// ---------------------------------------------------------------------------
// THE GUARD OF THE ACCESS UNIT.
// ---------------------------------------------------------------------------
//
// it gives the state of the published stream to the client when it is
// constructed, and it gives it BACK when it is destroyed.
//
// it is the ONLY way the access unit of a stream survives the many exits of
// the depacketizer.
// ---------------------------------------------------------------------------
vp_rtsp_client::vp_rtsp_au_guard::vp_rtsp_au_guard(vp_rtsp_client& client,
                                                   vp_rtsp_stream_state* st)
    : m_client(client), m_stream(st) {
    m_client.m_access_unit.swap(m_stream->access_unit);
    m_client.m_access_unit_key_frame = m_stream->access_unit_key_frame;
    m_client.m_have_fu_started = m_stream->have_fu_started;
    m_client.m_last_seq = m_stream->last_seq;
    m_client.m_have_seq = m_stream->have_seq;
    m_client.m_access_unit_broken = m_stream->access_unit_broken;
    m_client.m_access_unit_dropped = m_stream->access_unit_dropped;
}

vp_rtsp_client::vp_rtsp_au_guard::~vp_rtsp_au_guard() {
    m_stream->access_unit.swap(m_client.m_access_unit);
    m_stream->access_unit_key_frame = m_client.m_access_unit_key_frame;
    m_stream->have_fu_started = m_client.m_have_fu_started;
    m_stream->last_seq = m_client.m_last_seq;
    m_stream->have_seq = m_client.m_have_seq;
    m_stream->access_unit_broken = m_client.m_access_unit_broken;
    m_stream->access_unit_dropped = m_client.m_access_unit_dropped;
    m_client.m_access_unit.clear();
    m_client.m_access_unit_key_frame = false;
    m_client.m_have_fu_started = false;

    // ------------------------------------------------------------------
    // THE SHRINKING OF THE ACCESS UNIT (the memory safety guard).
    // ------------------------------------------------------------------
    //
    // a std::vector NEVER gives its memory back: when the reassembly
    // buffer grew past its bound (10 MB, the guard of a malformed
    // stream), that 10 MB block stayed for the whole life of the
    // process, and the guard of the bound would then have kept the
    // memory of every malformed stream it ever saw.
    //
    // the buffer is therefore SHRUNK when it is bigger than the bound:
    // the memory is given back to the system.
    //
    // the threshold is the BOUND and not a smaller constant on purpose: a
    // legal access unit is a few hundred kB, and the buffer is kept for
    // the NEXT picture (that is what makes the reassembly allocation
    // free).  freeing it at every access unit would turn the steady
    // state into a malloc/free of several hundred kB per picture.
    // ------------------------------------------------------------------
    {
        const size_t bound = m_client.m_config.max_access_unit_bytes;
        if (bound > 0 && m_stream->access_unit.capacity() > bound) {
            std::vector<uint8_t> shrunk(m_stream->access_unit.begin(), m_stream->access_unit.end());
            m_stream->access_unit.swap(shrunk);
        }
    }
}

bool vp_rtsp_client::depacketize(const std::vector<uint8_t>& rtp_payload, vp_media_packet& packet) {
    if (rtp_payload.size() < 12) {
        return false;
    }

    const uint8_t* data = rtp_payload.data();
    uint8_t version = (data[0] >> 6) & 0x03;
    bool marker = (data[1] & 0x80) != 0;
    uint8_t payload_type = data[1] & 0x7F;
    uint16_t sequence = (static_cast<uint16_t>(data[2]) << 8) | data[3];
    uint32_t timestamp = (static_cast<uint32_t>(data[4]) << 24) | (static_cast<uint32_t>(data[5]) << 16) |
                         (static_cast<uint32_t>(data[6]) << 8) | static_cast<uint32_t>(data[7]);
    uint32_t ssrc = (static_cast<uint32_t>(data[8]) << 24) | (static_cast<uint32_t>(data[9]) << 16) |
                    (static_cast<uint32_t>(data[10]) << 8) | static_cast<uint32_t>(data[11]);

    if (version != 2) {
        return false;
    }

    // ------------------------------------------------------------------
    // THE DEMULTIPLEXING (the fix of the "corrupt slice" events).
    // ------------------------------------------------------------------
    //
    // WHY THIS IS NEEDED:
    //
    // the server of the board sends SEVERAL STREAMS in the SAME interleaved
    // channel.  it was MEASURED on cam11: up to 3 different ssrc, each one
    // with its own sequence space, all of them with the payload type 97
    // (the h264 of the video), all of them on the channel 2.  and the ssrc
    // CHANGES OVER TIME: the camera restarts its encoder, or the server
    // switches to another sub stream (the measurement: 70 seconds on cam11
    // gave 3 different ssrc, one after the other, each one with a clean
    // sequence space).
    //
    // the OLD code kept ONE sequence number (m_last_seq) for the WHOLE
    // channel and never looked at the ssrc nor at the payload type.  the
    // consequence was catastrophic:
    //
    //   1. the packets of the different streams were interleaved, so the
    //      sequence number of the client jumped BACKWARD and FORWARD
    //      constantly (the measurement: 2 forward gaps of 58106 packets
    //      and 2 backward jumps of 19496 packets in 60 seconds, with 16435
    //      packets of a foreign ssrc on 23081 packets),
    //   2. the OLD test was "delta < 0" with an int16: a BACKWARD jump
    //      (the arrival of a packet of another stream) was read as "a
    //      packet was lost", and the access unit was CLEARED in the middle
    //      of a fragmented nal unit,
    //   3. the continuation fragments of the nal unit then arrived without
    //      their start: their bytes were glued to the PREVIOUS nal unit,
    //   4. the hardware decoder received an access unit whose slice data
    //      was truncated, and it reported "corrupt slice".
    //
    // the proof that the wire is CLEAN: the same measurement done per ssrc
    // gives 0 gaps, and 12 parallel ffmpeg clients on the same streams
    // give 0 decode errors.
    //
    // THE FIX:
    //
    //   1. the packets whose payload type is not the one of the video are
    //      dropped (the audio, the rtcp),
    //   2. the packets are GROUPED BY SSRC: each ssrc has its own sequence
    //      space and its own access unit.  the access unit of a stream must
    //      NEVER receive the bytes of another one,
    //   3. the stream that is PUBLISHED is the one of the ssrc that is the
    //      most active (the election), and the client follows the camera
    //      when it changes the ssrc (the failover),
    //   4. the sequence number is compared with an UNSIGNED difference, so
    //      that a backward jump (a reordered packet) is never mistaken for
    //      a loss.
    // ------------------------------------------------------------------

    // (1) the payload type: only the video is of interest.
    if (payload_type != m_video_payload_type) {
        m_wrong_payload_type_packets++;
        return false;
    }

    // (2) the demultiplexing by ssrc.
    //
    // each ssrc has its own sequence space and its own access unit.
    vp_rtsp_stream_state* st = nullptr;
    {
        auto it = m_streams.find(ssrc);
        if (it == m_streams.end()) {
            if (m_streams.size() >= MAX_TRACKED_STREAMS) {
                // ----------------------------------------------------------------
                // THE TABLE IS FULL: PRUNE IT, DO NOT REJECT THE STREAM.
                // ----------------------------------------------------------------
                //
                // THE DEFECT (measured on node 76, 2026-12-01):
                //
                // the server of the board REPLACES the ssrc of a camera every
                // ~20 seconds, and the SAME interleaved channel carries the
                // ssrcs of SEVERAL cameras at the same time.  the table was
                // NEVER pruned, so after ~3 minutes it held 8 HISTORICAL
                // ssrcs and every NEW ssrc was REJECTED FOR EVER:
                //
                //     if (m_streams.size() >= MAX_TRACKED_STREAMS) {
                //         m_foreign_ssrc_packets++;
                //         return false;          <-- the stream dies here
                //     }
                //
                // the packets kept arriving (foreign ssrc grew by 11501 in
                // 30 seconds) but NOTHING was ever published again: the
                // pictures were frozen and the fps was 0 FOR HOURS.
                //
                // it was a SELF DEADLOCK: the election of the published
                // stream is done BELOW, but a new ssrc never reached it,
                // because the packet was dropped HERE.
                //
                // THE FIX: evict the stream that has been silent for the
                // longest time (the camera that died), and make room for the
                // new one.  the evicted stream is the one that is not
                // published any more (the published one is always the most
                // recent, and it is protected below).
                // ----------------------------------------------------------------
                auto oldest = m_streams.end();
                for (auto i = m_streams.begin(); i != m_streams.end(); ++i) {
                    if (i->first == m_video_ssrc) {
                        // the published stream is NEVER evicted.
                        continue;
                    }
                    if (oldest == m_streams.end() ||
                        i->second.last_packet_at < oldest->second.last_packet_at) {
                        oldest = i;
                    }
                }
                if (oldest != m_streams.end()) {
                    m_streams.erase(oldest);
                    m_evicted_streams++;
                } else {
                    // every tracked stream is the published one (there is
                    // only one): it cannot be evicted, the packet is
                    // dropped.  this cannot happen in practice because
                    // MAX_TRACKED_STREAMS is greater than one.
                    m_foreign_ssrc_packets++;
                    return false;
                }
            }
            it = m_streams.emplace(ssrc, vp_rtsp_stream_state()).first;
            it->second.ssrc = ssrc;
            it->second.created_at = std::chrono::steady_clock::now();
            m_discovered_streams++;
        }
        st = &it->second;
    }

    // the sequence number, PER STREAM.
    //
    // a forward jump (delta > 1) means that packets are missing.  over tcp
    // it means that the client missed them, or that the server dropped
    // them: in both cases the access unit of the stream is broken and it
    // must be discarded.
    //
    // a backward jump (the uint16 difference is huge) means that the packet
    // is REORDERED: it is late, the access unit it belongs to was already
    // completed.  the OLD code read it as "a packet was lost" and cleared
    // the access unit: THAT is what truncated the fragmented nal units.
    if (st->have_seq) {
        const uint16_t delta = static_cast<uint16_t>(sequence - st->last_seq);
        if (delta > 1) {
            // the packets are MISSING: the access unit is broken.
            m_seq_gap_packets.fetch_add(delta - 1);
            m_seq_gap_events.fetch_add(1);
            const uint64_t d = delta - 1;
            if (d <= 1) {
                m_gap_hist[0]++;
            } else if (d <= 10) {
                m_gap_hist[1]++;
            } else if (d <= 100) {
                m_gap_hist[2]++;
            } else if (d <= 1000) {
                m_gap_hist[3]++;
            } else if (d <= 10000) {
                m_gap_hist[4]++;
            } else {
                m_gap_hist[5]++;
            }
            if (d > m_gap_max) {
                m_gap_max = d;
            }
            st->access_unit.clear();
            st->access_unit_key_frame = false;
            // ----------------------------------------------------------------
            // THE ACCESS UNIT IS BROKEN (the P0-1 fix).
            // ----------------------------------------------------------------
            //
            // THE OLD CODE CLEARED THE "broken" FLAG HERE:
            //
            //     st->access_unit_broken = false;    <-- THE DEFECT
            //
            // and that was the cause of the MACROBLOCK MOSAICS.
            //
            // WHY:
            //
            // the access unit is emptied, so the next packets build a NEW
            // one, and that new one is NOT marked as broken: it is given to
            // the hardware decoder as if it were whole.  but the decoder
            // does not have the reference picture of the picture it is
            // given (the missing packets carried the difference), so it
            // performs the ERROR CONCEALMENT: it fills the missing
            // macroblocks with the neighbouring ones, or with a flat value.
            // that is the mosaic, and it lasts until the next key frame.
            //
            // the flag must be SET here: the access unit that comes after
            // the hole is broken, and it must not reach the decoder.
            // ----------------------------------------------------------------
            st->access_unit_broken = true;
            st->have_fu_started = false;
            m_gap_broken_access_units.fetch_add(1);
        } else if (delta == 0) {
            // a DUPLICATE: the packet was received twice.
            m_seq_reordered.fetch_add(1);
            return false;
        } else if (delta > 0x8000) {
            // a BACKWARD jump: the packet is reordered (it is late).
            //
            // the access unit it belongs to was already completed: it must
            // NOT be glued to the next one.
            m_seq_reordered.fetch_add(1);
            return false;
        }
    }
    st->last_seq = sequence;
    st->have_seq = true;

    // the activity of the stream: it is measured in BYTES.
    //
    // the rate (the bytes of the last window) is the measure of the
    // election: the camera RESTARTS its encoder every 20 seconds or so,
    // and the new stream starts from zero.  a comparison of the totals
    // would keep the DEAD stream (the one that has the most bytes) for
    // ever, and the pipeline would publish nothing.
    const auto now = std::chrono::steady_clock::now();
    if (!st->have_rate) {
        st->have_rate = true;
        st->window_start = now;
    }
    st->bytes += rtp_payload.size();
    st->window_bytes += rtp_payload.size();
    st->last_packet_at = now;

    // the rate is refreshed every RATE_WINDOW: it is the bytes of the last
    // window, scaled to one second.
    if (now - st->window_start >= std::chrono::milliseconds(RATE_WINDOW_MS)) {
        const double elapsed_ms =
            std::chrono::duration<double, std::milli>(now - st->window_start).count();
        st->rate_bytes = static_cast<uint64_t>(
            static_cast<double>(st->window_bytes) * 1000.0 / elapsed_ms);
        st->window_bytes = 0;
        st->window_start = now;
    }

    // (3) the election of the published stream.
    //
    // the camera may send several streams (a main stream and a sub stream),
    // and it may SWITCH from one to the other (or restart its encoder).
    // the stream that is published is the ALIVE one: the one that carries
    // the most bytes PER SECOND.
    if (!m_have_video_ssrc) {
        // the first stream: it is published.
        m_have_video_ssrc = true;
        m_video_ssrc = st->ssrc;
        m_stream_switches++;
    } else if (st->ssrc != m_video_ssrc) {
        // another stream is active: it is a candidate.
        m_foreign_ssrc_packets++;
        auto cur_it = m_streams.find(m_video_ssrc);
        const bool current_is_dead =
            cur_it == m_streams.end() ||
            (now - cur_it->second.last_packet_at) > std::chrono::seconds(DEAD_STREAM_SECONDS);
        const uint64_t cur_rate =
            cur_it == m_streams.end() ? 0 : cur_it->second.rate_bytes;
        if (current_is_dead) {
            // the published stream is DEAD: the candidate takes its place.
            // this is the case when the camera restarts its encoder.
            m_video_ssrc = st->ssrc;
            m_stream_switches++;
            // the new stream starts fresh: its access unit is empty and its
            // sequence space restarts.
            st->access_unit.clear();
            st->access_unit_key_frame = false;
            st->access_unit_broken = false;
            st->access_unit_dropped = false;
            st->have_fu_started = false;
            st->have_seq = false;
        } else if (st->rate_bytes > cur_rate + STREAM_SWITCH_MARGIN) {
            // the candidate is clearly faster: it is the one that the
            // camera really sends (the camera switched the sub stream).
            m_video_ssrc = st->ssrc;
            m_stream_switches++;
            st->access_unit.clear();
            st->access_unit_key_frame = false;
            st->access_unit_broken = false;
            st->access_unit_dropped = false;
            st->have_fu_started = false;
            st->have_seq = false;
        }
    }

    // only the stream that is published is depacketized.
    if (st->ssrc != m_video_ssrc) {
        return false;
    }

    // ------------------------------------------------------------------
    // THE STATE OF THE PUBLISHED STREAM BECOMES THE STATE OF THE CLIENT.
    // ------------------------------------------------------------------
    //
    // the depacketizer works on the members of the client (m_access_unit,
    // m_have_fu_started, ...), and it has MANY exits.  the state is given
    // back to the stream at EVERY exit, otherwise the access unit of the
    // stream would be LOST (and the next packet of that stream would find
    // an empty access unit).
    //
    // the RAII guard does it: it is constructed before the depacketizer and
    // it is destroyed at every exit of the function.
    // ------------------------------------------------------------------
    {
        vp_rtsp_au_guard guard(*this, st);

        // the csrc list and the optional header extensions.
        size_t header_size = 12;
        uint8_t csrc_count = data[0] & 0x0F;
        header_size += csrc_count * 4;
        if ((data[0] & 0x10) != 0) {
            // the extension header is present.
            if (header_size + 4 > rtp_payload.size()) {
                return false;
            }
            size_t extension_words =
                (static_cast<size_t>(data[header_size + 2]) << 8) | data[header_size + 3];
            header_size += 4 + extension_words * 4;
        }
        if (header_size >= rtp_payload.size()) {
            return false;
        }

        const uint8_t* payload = data + header_size;
        size_t payload_size = rtp_payload.size() - header_size;

        // ------------------------------------------------------------------
        // THE BOUND OF THE ACCESS UNIT (the memory safety guard).
        // ------------------------------------------------------------------
        //
        // the reassembly is driven by the NETWORK: a stream whose marker
        // bit never comes (a camera that was killed in the middle of a
        // frame, a proxy that rewrites the rtp headers, a malicious peer)
        // makes the buffer grow for ever, and the process dies of the out
        // of memory.
        //
        // the check is done ONCE per packet, before anything is appended:
        // one rtp packet carries at most 64 kB (the length of an
        // interleaved frame is a 16 bits field), so the buffer cannot
        // grow past the bound by more than one packet.
        //
        // the bound is 10 MB by default: a picture of 4K is a few hundred
        // kB, so a real stream never reaches it.
        //
        // when it IS reached, the access unit is DROPPED and it is
        // delivered MARKED as broken: the owner of the decoder (the node)
        // is the one that must resynchronise it, on the next key frame.
        // the stream is NOT closed: a malformed stream must not take the
        // whole pipeline down, and the next access unit may be a good one.
        // ------------------------------------------------------------------
        {
            const size_t bound = m_config.max_access_unit_bytes;
            if (bound > 0 && m_access_unit.size() > bound) {
                m_oversized_access_units++;
                m_access_unit.clear();
                m_access_unit_key_frame = false;
                m_have_fu_started = false;
                m_access_unit_broken = false;
                // the continuations that belong to the dropped access unit
                // must NOT poison the next one: they are dropped silently.
                m_access_unit_dropped = true;
                packet.broken_reference = true;
                packet.codec = m_stream_info.codec;
                packet.key_frame = false;
                packet.width = m_stream_info.width;
                packet.height = m_stream_info.height;
                packet.fps = m_stream_info.fps;
                return true;
            }
        }

        // compute the presentation timestamp in microseconds.
        //
        // the rtp timestamps of a stream are not always monotonic: some
        // cameras interleave the access units, the timestamp of an access
        // unit may then be lower than the timestamp of the previous one.
        //
        // the timeline is built on the highest timestamp seen so far: a
        // packet whose timestamp is lower is a reordered access unit, it
        // keeps the timestamp of the current position of the timeline. the
        // signed difference handles the wrap around of the 32 bits clock
        // (it happens every 13 hours with a 90khz clock).
        uint64_t pts_us = 0;
        if (m_have_last_timestamp) {
            int32_t delta = static_cast<int32_t>(timestamp - m_max_timestamp);
            if (delta > 0) {
                m_pts_accum_us += static_cast<uint64_t>(delta) * 1000000ULL / 90000ULL;
                m_max_timestamp = timestamp;
            }
        } else {
            m_max_timestamp = timestamp;
            m_have_last_timestamp = true;
        }
        pts_us = m_pts_accum_us;

        // the h264 and h265 payload formats are different, handle them apart.
        if (m_stream_info.codec == vp_codec_type::h265) {
            if (payload_size < 2) {
                return false;
            }
            uint8_t nal_type = (payload[0] >> 1) & 0x3F;

            if (nal_type >= 1 && nal_type <= 47) {
                // a single nal unit: a NEW access unit starts.
                m_access_unit_dropped = false;
                m_access_unit.push_back(0x00);
                m_access_unit.push_back(0x00);
                m_access_unit.push_back(0x00);
                m_access_unit.push_back(0x01);
                m_access_unit.insert(m_access_unit.end(), payload, payload + payload_size);
                if (nal_type >= 16 && nal_type <= 23) {
                    m_access_unit_key_frame = true;
                }
            } else if (nal_type == H265_NAL_AP) {
                // an aggregation packet.
                size_t offset = 2;
                while (offset + 2 <= payload_size) {
                    size_t unit_size = (static_cast<size_t>(payload[offset]) << 8) | payload[offset + 1];
                    offset += 2;
                    if (offset + unit_size > payload_size) {
                        break;
                    }
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x01);
                    m_access_unit.insert(m_access_unit.end(), payload + offset,
                                         payload + offset + unit_size);
                    offset += unit_size;
                }
            } else if (nal_type == H265_NAL_FU) {
                // a fragmentation unit.
                if (payload_size < 3) {
                    return false;
                }
                uint8_t fu_header = payload[2];
                bool start = (fu_header & 0x80) != 0;
                bool end = (fu_header & 0x40) != 0;
                if (start) {
                    // rebuild the original 2 bytes nal header:
                    // the nal type lives in the bits 6..1 of the first byte,
                    // the other bits (forbidden bit, layer id, temporal id)
                    // are kept.
                    uint8_t nal_header_0 =
                        static_cast<uint8_t>((payload[0] & 0x81) | ((fu_header & 0x3F) << 1));
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x01);
                    m_access_unit.push_back(nal_header_0);
                    m_access_unit.push_back(payload[1]);
                    m_access_unit.insert(m_access_unit.end(), payload + 3, payload + payload_size);
                    // a fragmented irap unit is a key frame as well.
                    uint8_t original_type = (fu_header & 0x3F);
                    if (original_type >= 16 && original_type <= 23) {
                        m_access_unit_key_frame = true;
                    }
                    m_have_fu_started = true;
                    // a new access unit starts: the flag of the dropped one
                    // does not apply any more.
                    m_access_unit_dropped = false;
                } else {
                    // a CONTINUATION without its start: the access unit is
                    // truncated, it must not reach the decoder.
                    if (!m_have_fu_started) {
                        m_orphan_fragments.fetch_add(1);
                        // ----------------------------------------------------------------
                        // THE ORPHAN OF A DROPPED ACCESS UNIT (the memory safety
                        // guard).
                        // ----------------------------------------------------------------
                        //
                        // the access unit that was dropped (it grew past the
                        // bound) had fragments that are still on their way.
                        // those continuations arrive WITHOUT their start,
                        // and they would mark the NEXT access unit as broken:
                        // the good access unit that follows would be dropped
                        // for the fault of the one that was dropped.
                        //
                        // the flag of the dropped access unit tells the two
                        // cases apart: while it is set, the orphans are
                        // dropped SILENTLY.
                        // ----------------------------------------------------------------
                        if (m_access_unit_dropped) {
                            return false;
                        }
                        m_access_unit_broken = true;
                        return false;
                    }
                    m_access_unit.insert(m_access_unit.end(), payload + 3, payload + payload_size);
                }
                if (end) {
                    // the fragment is complete, the access unit ends on the
                    // marker.
                    m_have_fu_started = false;
                    // a new access unit starts: the flag of the dropped one
                    // does not apply any more.
                    m_access_unit_dropped = false;
                }
            } else {
                // an unsupported payload type.
                return false;
            }
        } else {
            // h264
            if (payload_size < 1) {
                return false;
            }
            uint8_t nal_type = payload[0] & 0x1F;

            if (nal_type >= 1 && nal_type <= 23) {
                // a single nal unit: a NEW access unit starts.
                m_access_unit_dropped = false;
                m_access_unit.push_back(0x00);
                m_access_unit.push_back(0x00);
                m_access_unit.push_back(0x00);
                m_access_unit.push_back(0x01);
                m_access_unit.insert(m_access_unit.end(), payload, payload + payload_size);
                if (nal_type == 5) {
                    m_access_unit_key_frame = true;
                }
            } else if (nal_type == H264_NAL_STAPA || nal_type == H264_NAL_STAPB) {
                // an aggregation packet.
                size_t offset = 1;
                while (offset + 2 <= payload_size) {
                    size_t unit_size = (static_cast<size_t>(payload[offset]) << 8) | payload[offset + 1];
                    offset += 2;
                    if (offset + unit_size > payload_size) {
                        break;
                    }
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x01);
                    m_access_unit.insert(m_access_unit.end(), payload + offset,
                                         payload + offset + unit_size);
                    offset += unit_size;
                }
            } else if (nal_type == H264_NAL_FUA) {
                // a fragmentation unit.
                // the fu header carries the type of the fragmented nal unit
                // in its lower 5 bits, that type MUST be restored, otherwise
                // the reassembled nal unit would be interpreted as a non vcl
                // unit.
                if (payload_size < 2) {
                    return false;
                }
                uint8_t fu_indicator = payload[0];
                uint8_t fu_header = payload[1];
                bool start = (fu_header & 0x80) != 0;
                bool end = (fu_header & 0x40) != 0;
                if (start) {
                    uint8_t nal_header =
                        static_cast<uint8_t>((fu_indicator & 0xE0) | (fu_header & 0x1F));
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x00);
                    m_access_unit.push_back(0x01);
                    m_access_unit.push_back(nal_header);
                    m_access_unit.insert(m_access_unit.end(), payload + 2, payload + payload_size);
                    // a fragmented idr is a key frame as well.
                    if ((nal_header & 0x1F) == 5) {
                        m_access_unit_key_frame = true;
                    }
                    m_have_fu_started = true;
                    // ----------------------------------------------------------------
                    // A NEW ACCESS UNIT STARTS: THE FLAG OF THE DROPPED ONE (the
                    // memory safety guard) DOES NOT APPLY ANY MORE.
                    // ----------------------------------------------------------------
                    //
                    // the access unit that was dropped (it grew past the
                    // bound) left its fragments behind, and those fragments
                    // arrive as ORPHAN continuations.  they are dropped
                    // silently while the flag is set, and the flag is
                    // cleared here: the access unit that starts now is a
                    // NEW one, and it must not inherit the fault of the one
                    // that was dropped.
                    // ----------------------------------------------------------------
                    m_access_unit_dropped = false;
                    // ----------------------------------------------------------------
                    // A NEW FRAGMENT DOES NOT UNDO A BROKEN ACCESS UNIT (the P0-1 fix).
                    // ----------------------------------------------------------------
                    //
                    // THE OLD CODE DID THIS:
                    //
                    //     m_access_unit_broken = false;    <-- THE DEFECT
                    //
                    // the flag is set by the GAP HANDLER (a rtp packet was missing
                    // in the middle of the access unit), and the arrival of the
                    // NEXT fragment of the same access unit erased it: the
                    // access unit was then delivered as if it were WHOLE, and
                    // the decoder CONCEALED the hole.
                    //
                    // the flag is cleared ONLY when the access unit is
                    // DELIVERED, and it is NEVER cleared by the arrival of a
                    // fragment.
                    // ----------------------------------------------------------------
                } else {
                    // a CONTINUATION: it is only valid if the start of the
                    // fragment was received.
                    //
                    // WHEN IT WAS NOT, the bytes MUST NOT be glued to the
                    // previous nal unit: the access unit would be corrupt,
                    // and the hardware decoder would report "corrupt slice".
                    //
                    // the whole fragment is DROPPED, and the access unit is
                    // marked as broken so that it is not sent to the decoder.
                    if (!m_have_fu_started) {
                        m_orphan_fragments.fetch_add(1);
                        // ----------------------------------------------------------------
                        // THE ORPHAN OF A DROPPED ACCESS UNIT (the memory safety
                        // guard).
                        // ----------------------------------------------------------------
                        //
                        // the access unit that was dropped (it grew past the
                        // bound) had fragments that are still on their way.
                        // those continuations arrive WITHOUT their start,
                        // and they would mark the NEXT access unit as broken:
                        // the good access unit that follows would be dropped
                        // for the fault of the one that was dropped.
                        //
                        // the flag of the dropped access unit tells the two
                        // cases apart: while it is set, the orphans are
                        // dropped SILENTLY.
                        // ----------------------------------------------------------------
                        if (m_access_unit_dropped) {
                            return false;
                        }
                        m_access_unit_broken = true;
                        return false;
                    }
                    m_access_unit.insert(m_access_unit.end(), payload + 2, payload + payload_size);
                }
                if (end) {
                    // the fragment is complete, the access unit ends on the
                    // marker.
                    m_have_fu_started = false;
                    // a new access unit starts: the flag of the dropped one
                    // does not apply any more.
                    m_access_unit_dropped = false;
                }
            } else {
                return false;
            }
        }

        // the marker bit signals the end of the access unit.
        if (!marker) {
            return false;
        }

        if (m_access_unit.empty()) {
            return false;
        }

        // ------------------------------------------------------------------
        // THE ACCESS UNIT THAT IS BROKEN (the fix of the "corrupt slice").
        // ------------------------------------------------------------------
        //
        // when a continuation fragment arrived without its start, the access
        // unit is truncated: it must NOT be sent to the hardware decoder,
        // because the decoder would report "corrupt slice" on a slice whose
        // data was cut in the middle by the client itself.
        //
        // the access unit is dropped, and the client waits for the next one.
        //
        // ------------------------------------------------------------------
        // THE BROKEN ACCESS UNIT IS DELIVERED, MARKED (the P0-1 fix).
        // ------------------------------------------------------------------
        //
        // THE OLD BEHAVIOUR WAS TO DROP IT SILENTLY, and that was the cause
        // of the MACROBLOCK MOSAICS:
        //
        //   the node saw a stream with a HOLE in it, and it kept on feeding
        //   the decoder with the pictures that followed the hole.  the
        //   decoder did not have the reference picture of those pictures,
        //   and it CONCEALED the difference: that is the mosaic, and it
        //   lasts until the next key frame.
        //
        // the node must be TOLD: it is the owner of the decoder, and it is
        // the node that must resynchronise it (wait for the next key frame,
        // and feed it).
        if (m_access_unit_broken) {
            m_broken_access_units++;
            m_access_unit.clear();
            m_access_unit_key_frame = false;
            m_have_fu_started = false;
            // the packet is built with the flag, and the node drops it.
            packet.broken_reference = true;
            packet.codec = m_stream_info.codec;
            packet.key_frame = false;
            packet.width = m_stream_info.width;
            packet.height = m_stream_info.height;
            packet.fps = m_stream_info.fps;
            return true;
        }

        // estimate the frame rate of the stream.
        //
        // the sdp rarely carries the frame rate and the rtp timestamps are
        // not reliable either: some cameras interleave the access units and
        // the timestamps are then not monotonic, the distance between two
        // access units is not the duration of a picture.
        //
        // the frame rate is measured on the wall clock instead: the number
        // of access units received during one second is the frame rate of
        // the stream. it is exact for a live stream, the only case where the
        // client is able to keep up with the source.
        {
            auto now = std::chrono::steady_clock::now();
            if (!m_have_fps_window) {
                m_fps_window_start = now;
                m_fps_window_count = 0;
                m_have_fps_window = true;
            }
            m_fps_window_count++;

            double elapsed_ms =
                std::chrono::duration<double, std::milli>(now - m_fps_window_start).count();
            if (elapsed_ms >= 1000.0) {
                const int fps = static_cast<int>(
                    static_cast<double>(m_fps_window_count) * 1000.0 / elapsed_ms + 0.5);
                // THE MEASURED RATE IS KEPT AS A MEASUREMENT, NOT AS THE
                // RATE OF THE STREAM.
                //
                // it used to OVERWRITE m_stream_info.fps, and that value is
                // what the encoder and the sdp declare.  it is the rate the
                // pictures ARRIVED at, and it swings with the load of the
                // board: measured on the board, eight identical cameras
                // declared 12, 13, 25 and 30 fps.
                //
                // the declared rate matters: the gop of the encoder is
                // counted in FRAMES, so a stream that declares 30 fps and
                // really produces 8 has a key frame every three seconds,
                // and a client that joins waits for it (mpv reports
                // "unspecified size" and plays nothing).
                //
                // the rate of the stream is the one of the SDP of the
                // camera (m_stream_info.fps is set from the sdp and never
                // overwritten now), and the measurement is published apart.
                m_measured_fps = fps;
                m_fps_window_start = now;
                m_fps_window_count = 0;
            }
        }

        // build the packet.
        packet.assign(m_access_unit.data(), m_access_unit.size());
        packet.codec = m_stream_info.codec;
        packet.key_frame = m_access_unit_key_frame;
        // the gop of the camera is measured on EVERY key frame of the
        // stream, not only on the ones a wait returned: the deadline of the
        // wait is sized on it BEFORE the first wait of a reconnection.
        if (m_access_unit_key_frame) {
            note_key_frame();
        }
        packet.pts_us = pts_us;
        packet.width = m_stream_info.width;
        packet.height = m_stream_info.height;
        packet.fps = m_stream_info.fps;

        // collect the parameter sets carried by the stream.
        if (!m_stream_info.param_sets_ready) {
            if (collect_param_sets(packet.data(), packet.size(), packet.codec, m_stream_info.param_sets)) {
                m_stream_info.param_sets_ready = m_stream_info.param_sets.complete(packet.codec);
                if (m_stream_info.width == 0) {
                    int width = 0;
                    int height = 0;
                    if (parse_sps_resolution(m_stream_info.param_sets.sps_data(),
                                             m_stream_info.param_sets.sps_size(),
                                             packet.codec, width, height)) {
                        m_stream_info.width = width;
                        m_stream_info.height = height;
                    }
                }
            }
        }

        m_access_unit.clear();
        m_access_unit_key_frame = false;
        m_have_fu_started = false;
        m_packet_count++;
        return true;
    }
}

bool vp_rtsp_client::read_packet_from_socket(vp_media_packet& packet) {
    // the flag describes THIS read: it is cleared here, and the paths of
    // the timeout set it again (see last_read_timed_out).
    m_last_read_timed_out = false;

    std::vector<uint8_t> rtp_payload;
    while (true) {
        {
            // the stop of the reader is checked between two packets: the
            // owner may close the client while this thread reads.
            std::lock_guard<std::mutex> guard(m_au_queue_mutex);
            if (m_reader_stop) {
                return false;
            }
        }
        if (!read_rtp_packet(rtp_payload)) {
            return false;
        }
        if (depacketize(rtp_payload, packet)) {
            return true;
        }
        // the packet was not the end of an access unit, keep reading.
        if (!m_last_error.empty()) {
            return false;
        }
    }
}

bool vp_rtsp_client::read_packet(vp_media_packet& packet) {
    if (!is_open()) {
        m_last_error = "the client is not connected";
        m_last_read_timed_out = false;
        return false;
    }

    // ------------------------------------------------------------------
    // THE PATH OF THE CONSUMER: the queue of the reader.
    // ------------------------------------------------------------------
    //
    // the socket is drained by the reader thread (see reader_run), and this
    // thread only takes the access units from the queue: it may therefore
    // be slow (it feeds the decoder, and the decoder backpressures) WITHOUT
    // stopping the drainage of the socket.
    //
    // THE WAIT IS BOUNDED, and its bound is NOT the timeout of the read: it
    // must be LONGER than the gop of the camera.  a consumer that gives up
    // after a couple of seconds tears the session down, and the rebuilt
    // decoder then waits for the next key frame: the silence of 2 s
    // becomes a freeze of a whole gop.
    {
        std::unique_lock<std::mutex> lock(m_au_queue_mutex);
        if (m_reader_run || m_reader_stop) {
            const int wait_ms = std::max(m_config.read_timeout_ms,
                                         m_config.queue_wait_timeout_ms);
            const auto deadline = std::chrono::steady_clock::now() +
                                  std::chrono::milliseconds(std::max(0, wait_ms));
            while (m_au_queue.empty()) {
                if (m_reader_stop) {
                    m_last_error = "the connection of the reader is broken";
                    m_last_read_timed_out = false;
                    return false;
                }
                if (m_au_queue_not_empty.wait_until(lock, deadline) ==
                    std::cv_status::timeout) {
                    // the reader is still alive: the camera is SILENT, not
                    // dead.  the session is kept, and the watchdog of the
                    // decoder decides (a rebuild of the channel is much
                    // cheaper than a rebuild of the session).
                    m_last_read_timed_out = true;
                    m_last_error = "the camera is silent";
                    return false;
                }
            }
            packet = std::move(m_au_queue.front());
            m_au_queue.pop_front();
            m_queue_depth.store(m_au_queue.size());
            m_au_queue_not_full.notify_one();
            m_last_read_timed_out = false;
            return true;
        }
    }

    // no reader thread (a client that was not started through open): the
    // socket is read directly, as before.

    // the flag describes THIS read: it is cleared here, and the paths of
    // the timeout set it again (see last_read_timed_out).
    m_last_read_timed_out = false;

    std::vector<uint8_t> rtp_payload;
    while (true) {
        if (!read_rtp_packet(rtp_payload)) {
            return false;
        }
        if (depacketize(rtp_payload, packet)) {
            return true;
        }
        // the packet was not the end of an access unit, keep reading.
        if (!m_last_error.empty()) {
            return false;
        }
    }
}

bool vp_rtsp_client::read_key_packet(vp_media_packet& packet, int timeout_ms,
                                     std::chrono::steady_clock::time_point since) {
    m_key_frame_wait_expired = false;
    if (since == std::chrono::steady_clock::time_point()) {
        since = std::chrono::steady_clock::now();
    }

    // ------------------------------------------------------------------
    // THE DEADLINE FOLLOWS THE GOP OF THE CAMERA.
    // ------------------------------------------------------------------
    //
    // a FIXED deadline cannot fit every camera: a gop of 8 s never gives a
    // key frame within 5 s, and the wait then expires on EVERY round, which
    // tears the session down, which reopens the stream, which waits for the
    // NEXT gop.  the stream is kept in that loop for ever (it is the
    // "disconnected" camera of the log).
    //
    // the interval that was measured on THIS stream is therefore used: the
    // deadline is at least two gops and a half, so that the wait always
    // spans a whole gop and a half of margin (the jitter of the camera, the
    // key frame that the server requests on the reopen).
    int effective_timeout_ms = timeout_ms;
    if (timeout_ms > 0) {
        effective_timeout_ms = deadline_for(timeout_ms, key_frame_interval_ms(), 5, 2);
    }

    while (true) {
        // THE DEADLINE: a stream that keeps delivering pictures but never a
        // usable key frame must not hold the caller for ever.
        if (effective_timeout_ms > 0) {
            const auto waited = std::chrono::duration_cast<std::chrono::milliseconds>(
                std::chrono::steady_clock::now() - since);
            if (waited.count() >= effective_timeout_ms) {
                m_key_frame_wait_expired = true;
                return false;
            }
        }
        if (!read_packet(packet)) {
            return false;
        }
        if (packet.broken_reference) {
            // the key frame is broken: it must not reach the decoder.
            // the wait continues on the next one.
            //
            // THE DISCARDED PICTURES ARE COUNTED: a session that keeps
            // delivering pictures with holes never gives a usable key
            // frame, and the wait would go on for ever (the deadline above
            // catches it, and this counter is what says WHY in the log).
            m_key_frame_discarded++;
            m_key_frame_wait_discarded.fetch_add(1);
            continue;
        }
        if (packet.key_frame) {
            return true;
        }
        // a picture was read and it is not the key frame: the feeder is
        // ALIVE, and the watchdog of the source must know it (see the note
        // of m_key_frame_wait_discarded).
        m_key_frame_wait_discarded.fetch_add(1);
    }
}

} // namespace vp_media
