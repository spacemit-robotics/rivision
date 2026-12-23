#pragma once

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstdint>
#include <deque>
#include <map>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include "vp/nodes/media/vp_media_common.h"
#include "vp/nodes/media/vp_rtsp_message.h"

/*
* ############################################################################
* vp_rtsp_client.h
*
* a self contained rtsp client (rfc 2326) that pulls one elementary video
* stream and exposes it as a sequence of annex-b access units.
*
* the client owns its socket and its threads, it is a plain RAII object:
*   vp_rtsp_client client;
*   client.open(url);
*   while (client.read_packet(packet)) { ... }
*   // the destructor closes the connection.
* ############################################################################
*/

namespace vp_media {

// ---------------------------------------------------------------------------
// THE OUTCOME OF A WAIT FOR THE SOCKET.
// ---------------------------------------------------------------------------
//
// a wait has THREE outcomes, and the pipeline treats them differently:
//
//   ready   : data arrived, read it.
//   timeout : the camera is SILENT right now.  the session is ALIVE and it
//             must be KEPT: tearing it down costs a whole gop (the decoder
//             is rebuilt and it waits for the next key frame).
//   error   : the socket is gone.  the session is DEAD and it is torn down.
//
// the old code had TWO outcomes (a bool): the timeout and the error were
// both "false", and the caller could not tell a silent camera from a dead
// one.  it tore the session down in both cases.
enum class vp_rtsp_wait_outcome {
    ready = 0,
    timeout = 1,
    error = 2
};

// ---------------------------------------------------------------------------
// THE STATE OF ONE RTP STREAM OF THE INTERLEAVED CHANNEL.
// ---------------------------------------------------------------------------
//
// WHY IT EXISTS:
//
// the server of the board sends SEVERAL rtp streams in the SAME interleaved
// channel (it was MEASURED: up to 3 different ssrc on cam11, all of them
// with the payload type of the video, and the ssrc CHANGES OVER TIME when
// the camera restarts its encoder or when the server switches the sub
// stream).
//
// each of them has ITS OWN sequence space and its OWN access unit.  a
// client that keeps ONE sequence number for the whole channel sees jumps
// of tens of thousands of packets, and it truncates the fragmented nal
// units: the hardware decoder then reports "corrupt slice".
//
// this structure holds the state of ONE stream: it is the demultiplexing.
// ---------------------------------------------------------------------------
struct vp_rtsp_stream_state {
    uint32_t ssrc = 0;
    // the sequence space of the stream.
    uint16_t last_seq = 0;
    bool have_seq = false;
    // the access unit that is being assembled.
    std::vector<uint8_t> access_unit;
    bool access_unit_key_frame = false;
    // the access unit is BROKEN: a fragment was truncated.  it must not be
    // sent to the decoder.
    bool access_unit_broken = false;
    // the access unit was DROPPED by the memory safety guard (it grew
    // past the bound).
    //
    // while it is set, the ORPHAN continuations (the fragments whose
    // start was lost with the dropped access unit) are dropped SILENTLY:
    // they must not mark the NEXT access unit as broken, because they
    // belong to the access unit that was already dropped.
    bool access_unit_dropped = false;
    // the state of the fragmentation unit (the fu-a of the h264).
    bool have_fu_started = false;
    // the activity of the stream: it is measured in BYTES.
    //
    // the election uses the RATE (the bytes of the last window), not the
    // total: the camera RESTARTS its encoder every 20 seconds or so, and
    // the new stream starts from zero.  a comparison of the totals would
    // keep the DEAD stream (the one that has the most bytes) for ever, and
    // the pipeline would publish nothing.
    uint64_t bytes = 0;
    uint64_t window_bytes = 0;
    uint64_t rate_bytes = 0;
    bool have_rate = false;
    std::chrono::steady_clock::time_point window_start;
    std::chrono::steady_clock::time_point created_at;
    std::chrono::steady_clock::time_point last_packet_at;
};

// the options controlling the behaviour of the client.
struct vp_rtsp_client_config {
    // prefer the rtp over tcp (interleaved) transport.
    bool prefer_tcp = true;
    // the connection timeout in milliseconds.
    int connect_timeout_ms = 5000;
    // the read timeout in milliseconds, 0 means block forever.
    int read_timeout_ms = 5000;
    // ------------------------------------------------------------------
    // the timeout of the WAIT of the consumer in the queue of the reader.
    // ------------------------------------------------------------------
    //
    // it must be LONGER than the gop of the camera: a consumer that gives
    // up after a couple of seconds tears the session down, and the rebuilt
    // decoder then waits for the next key frame (the silence of 2 s
    // becomes a freeze of a whole gop).
    //
    // 0 means "use the timeout of the read".
    int queue_wait_timeout_ms = 8000;
    // the keepalive interval in milliseconds, 0 disables the keepalive.
    int keepalive_interval_ms = 5000;
    // the user agent sent in the requests.
    std::string user_agent = "video_pipe/1.0";

    // ------------------------------------------------------------------
    // the bound of the SKIP of an rtsp message (the P9 fix).
    // ------------------------------------------------------------------
    //
    // the reader may find an rtsp message in the middle of the interleaved
    // stream: it is the response of the keepalive.  the message is skipped
    // (parsed, to know where it ends, and dropped).
    //
    // the skip MUST be bounded:
    //
    // a server that does not answer the keepalive with a complete message
    // (a truncated response, a response of a proxy, a message with a
    // content-length that does not match the body) leaves the reader in
    // the skip loop for ever: the message is never complete, the loop
    // never returns, and the reader NEVER READS THE SOCKET ANY MORE.
    //
    // the consequences were measured on the board (the camera 1, the
    // server 10.5.90.121:8554/cam12):
    //
    //   - the kernel receive queue grew to 1.5MB (the other four streams
    //     had a queue of 0 bytes),
    //   - the reader thread burned 3200 seconds of user time and 3000
    //     seconds of system time: it was the hottest thread of the
    //     process, and it was the ONLY one,
    //   - the counter of the decoded pictures was FROZEN, the watchdog
    //     rebuilt the decoder channel every 60 seconds, and the stream was
    //     dead.
    //
    // the root cause of the burn was the quadratic behaviour of the loop:
    // every chunk of 4KB that was read made a COPY of the whole buffer
    // (1.5MB at the end), and the copy was scanned again for the end of
    // the message.
    //
    // the bound is the SIZE of the message that is accepted: an rtsp
    // message of more than 64KB is not an rtsp message, it is a broken
    // stream, and the connection is dropped (the caller reconnects).
    //
    // the deadline is the TIME that the skip may take: the message must be
    // complete in a few seconds, otherwise the connection is dropped.
    //
    int max_rtsp_message_bytes = 65536;
    // the deadline of the skip of one rtsp message, in milliseconds.
    int skip_message_timeout_ms = 3000;

    // ------------------------------------------------------------------
    // THE BOUND OF THE ACCESS UNIT (the memory safety guard).
    // ------------------------------------------------------------------
    //
    // the reassembly of an access unit is driven by the NETWORK: a stream
    // that never sets the marker bit (a camera that was killed in the
    // middle of a frame, a proxy that rewrites the rtp headers, a
    // malicious peer) makes the buffer grow for ever, and the process
    // dies of the out of memory.
    //
    // the bound is 10 MB: a picture of 4K is a few hundred kB, so the
    // bound is generous, and a real stream never reaches it.  when it is
    // reached, the access unit is DROPPED (marked broken) and the client
    // resynchronises on the next key frame.
    // ------------------------------------------------------------------
    size_t max_access_unit_bytes = 10u * 1024u * 1024u;
};

// A string shared between two threads: one writes it, the other reads it.
// It behaves like std::string for the assignments of the code, and it is
// guarded so that a reader never observes a half written buffer.
class vp_locked_string {
public:
    vp_locked_string() = default;

    vp_locked_string& operator=(const std::string& value) {
        std::lock_guard<std::mutex> guard(m_mutex);
        m_value = value;
        return *this;
    }

    vp_locked_string& operator=(const char* value) {
        std::lock_guard<std::mutex> guard(m_mutex);
        m_value = value;
        return *this;
    }

    std::string get() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return m_value;
    }

    bool empty() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return m_value.empty();
    }

    void clear() {
        std::lock_guard<std::mutex> guard(m_mutex);
        m_value.clear();
    }

private:
    mutable std::mutex m_mutex;
    std::string m_value;
};

class vp_rtsp_client {
private:
    // ------------------------------------------------------------------
    // THE GUARD OF THE ACCESS UNIT (the demultiplexing).
    // ------------------------------------------------------------------
    //
    // the depacketizer works on the members of the client (m_access_unit,
    // m_have_fu_started, ...), and it has MANY exits.  the state of the
    // published stream is given to the client when the depacketizer starts,
    // and it is given BACK to the stream when it returns: the guard does it
    // at EVERY exit.
    //
    // without it, the access unit of the stream would be LOST at every exit
    // that is not the normal one.
    // ------------------------------------------------------------------
    class vp_rtsp_au_guard {
    public:
        vp_rtsp_au_guard(vp_rtsp_client& client, vp_rtsp_stream_state* st);
        ~vp_rtsp_au_guard();

        vp_rtsp_au_guard(const vp_rtsp_au_guard&) = delete;
        vp_rtsp_au_guard& operator=(const vp_rtsp_au_guard&) = delete;

    private:
        vp_rtsp_client& m_client;
        vp_rtsp_stream_state* m_stream;
    };

public:
    explicit vp_rtsp_client(const vp_rtsp_client_config& config = vp_rtsp_client_config());
    ~vp_rtsp_client();

    vp_rtsp_client(const vp_rtsp_client&) = delete;
    vp_rtsp_client& operator=(const vp_rtsp_client&) = delete;

    // open the connection and negotiate the stream.
    // returns false when the connection or the negotiation fails.
    bool open(const std::string& url);

    // update the options of the client.
    // the options are applied to the next connection, the current one is
    // not modified.
    void set_config(const vp_rtsp_client_config& config) { m_config = config; }

    // the options of the client.
    const vp_rtsp_client_config& config() const { return m_config; }

    // close the connection.
    void close();

    // interrupt the connection WITHOUT closing the socket.
    //
    // WHY:
    //
    // a thread that is blocked in a read of the socket must be woken up
    // when the owner of the client goes away.  close() would do it, but it
    // also RELEASES the file descriptor, and the descriptor number can be
    // reused by another thread in the meantime: the blocked read would
    // then read from an unrelated socket.  that is a real crash (it was
    // observed on the board when the feeder thread of the hardware source
    // node was stopped while it was waiting for a packet).
    //
    // shutdown() wakes the blocked read up (it returns 0) and keeps the
    // descriptor valid: close() is then called by the owner of the client,
    // once no thread reads from it anymore.
    void interrupt();

    // true when the client is connected.
    bool is_open() const {
        // the descriptor is written by open() and released by close(), on
        // other threads: the read is guarded like theirs.
        std::lock_guard<std::mutex> guard(m_socket_mutex);
        return m_socket >= 0;
    }

    // read the next access unit in annex-b format.
    // returns false when the stream ended or an error occurred.
    bool read_packet(vp_media_packet& packet);

    // wait for the next key frame and return it.
    // this is needed when the consumer of the stream requires a starting
    // point, for instance an encoder that needs an idr to start.
    // the packets read meanwhile are discarded.
    //
    // the wait is BOUNDED when timeout_ms is greater than zero: a stream
    // that keeps delivering pictures but never a usable key frame would
    // otherwise keep this call running for ever (see the note of
    // vp_mpp_vdec_config::key_frame_wait_timeout_ms).  the deadline is
    // counted from `since` when it is given, so that a caller that loops on
    // this call keeps ONE deadline instead of restarting it.
    bool read_key_packet(vp_media_packet& packet, int timeout_ms = 0,
                         std::chrono::steady_clock::time_point since =
                             std::chrono::steady_clock::time_point());

    // true when the last read_key_packet() returned false because of the
    // DEADLINE and not because of a failure of the stream.
    bool last_key_frame_wait_expired() const { return m_key_frame_wait_expired; }

    // the interval between two key frames of the stream, measured, in
    // milliseconds.  0 when no two key frames have been seen yet.
    int key_frame_interval_ms() const { return m_key_frame_interval_ms.load(); }

    // the number of the access units that the waits for a key frame consumed
    // and discarded.  a node watches it to know that its feeder is READING
    // the camera even while it is inside a wait (see the note of the field).
    uint64_t key_frame_wait_discarded() const { return m_key_frame_wait_discarded.load(); }

    // ------------------------------------------------------------------
    // THE DEADLINE FOLLOWS THE GOP OF THE CAMERA.
    // ------------------------------------------------------------------
    //
    // WHY IT IS A SHARED FUNCTION AND NOT AN EXPRESSION IN EACH CALLER:
    //
    // the same rule is needed by the WAIT for a key frame and by the
    // WATCHDOG of the source, and the two must never drift apart: a
    // watchdog that is shorter than the wait it interrupts is exactly the
    // self sustaining loop that left a different camera dead after every
    // restart (the watchdog rebuilt the channel, the rebuild threw the
    // reference chain away, the wait for the next key frame lasted longer
    // than the watchdog, and the watchdog fired again).
    //
    //   deadline_for(configured, gop, factor, divisor)
    //     = max(configured, gop * factor / divisor)
    //
    // `gop_ms` is the MEASURED interval of the key frames, 0 when it is not
    // known yet (the configured deadline is then returned unchanged), and
    // a configured deadline of 0 (disabled) stays disabled.
    static int deadline_for(int configured_ms, int gop_ms,
                            int factor, int divisor);


    // the information of the negotiated stream.
    const vp_stream_info& stream_info() const { return m_stream_info; }

    // the url this client is connected to.
    std::string url() const { return m_url; }

    // the last error message, empty when there was no error.
    std::string last_error() const { return m_last_error.get(); }

    // ------------------------------------------------------------------
    // THE LAST FAILURE WAS A SILENCE OF THE CAMERA, NOT A DEAD SESSION.
    // ------------------------------------------------------------------
    //
    // a timeout of the read is NOT the death of the session: the camera
    // simply did not send anything during the wait.  the caller must then
    // KEEP the session and wait for the next key frame, instead of tearing
    // the session down (the teardown costs a whole gop of the camera).
    //
    // the flag is the SEMANTIC answer, and it is preferred to the matching
    // of the text of last_error(): the message is a diagnostic, and a
    // change of its wording must never change the behaviour of a pipeline.
    bool last_read_timed_out() const { return m_last_read_timed_out.load(); }

    // the number of packets read so far.
    uint64_t packet_count() const { return m_packet_count; }

    // ------------------------------------------------------------------
    // THE COUNTERS OF THE LOSSES OF THE RTP PACKETS.
    // ------------------------------------------------------------------
    //
    // they are the direct measure of the corruption of the stream that the
    // client produces: the packets that are MISSING (a gap of the sequence
    // number), the packets that arrive OUT OF ORDER, and the ORPHAN
    // FRAGMENTS (a continuation of a fragment whose start was lost: the
    // bytes are glued to the previous nal unit, and the access unit that
    // reaches the decoder is corrupt).
    uint64_t rtp_gap_packets() const { return m_seq_gap_packets.load(); }
    uint64_t rtp_gap_events() const { return m_seq_gap_events.load(); }
    uint64_t rtp_reordered() const { return m_seq_reordered.load(); }
    uint64_t rtp_orphan_fragments() const { return m_orphan_fragments.load(); }

    // the counters of the RESYNCHRONISATION on a raw rtp packet.
    //
    // the fallback path (the length of the payload is unknown) SCANS for
    // the next '$' byte, and the video payload contains 0x24 bytes: when
    // the scan stops on such a byte, the video bytes in between are EATEN,
    // and the access unit that reaches the decoder is truncated.
    uint64_t resync_fallback_calls() const { return m_resync_fallback_calls.load(); }
    uint64_t resync_fallback_bytes() const { return m_resync_fallback_bytes.load(); }
    uint64_t resync_aac_calls() const { return m_resync_aac_calls.load(); }

    // the number of the packets that do not belong to the stream of the
    // first ssrc that was seen.
    uint64_t foreign_ssrc_packets() const { return m_foreign_ssrc_packets.load(); }

    // the number of the packets whose payload type is not the one of the
    // video (the audio, the rtcp).
    uint64_t wrong_payload_type_packets() const { return m_wrong_payload_type_packets.load(); }

    // the number of the access units that were DROPPED because a fragment
    // was truncated.
    uint64_t broken_access_units() const { return m_broken_access_units.load(); }

    // the number of the access units that were DROPPED because they grew
    // past the bound of the reassembly buffer (10 MB by default).
    //
    // it counts the MALFORMED streams: a stream whose marker bit never
    // comes, or whose fragments are never ended.
    uint64_t oversized_access_units() const { return m_oversized_access_units.load(); }

    // ------------------------------------------------------------------
    // the number of the access units that were BROKEN by a rtp gap (the
    // P0-1 fix).
    // ------------------------------------------------------------------
    //
    // it counts the EVENTS (a rtp packet was missing), and it is the
    // counter of the CAUSE of the macroblock mosaics.
    //
    // WHY IT IS SEPARATE FROM broken_access_units():
    //
    //   - gap_broken_access_units : a packet was MISSING on the network.
    //     the cause is upstream (the server dropped it, or the socket was
    //     not drained fast enough).
    //   - broken_access_units : the access unit was delivered to the node
    //     WITH the flag "broken_reference", and the node dropped it.
    //
    // the two counters must be COMPARED: when the first one grows and the
    // second one does not, the flag is being lost on the way, and the
    // decoder is receiving the broken access units (the mosaics are back).
    //
    // THE MEASUREMENT THAT REVEALED THE DEFECT (2026-12-02):
    //
    //     gap-broken 334   broken AUs 39
    //
    // the flag was erased 87% of the time, because the arrival of a new
    // fragment cleared it.
    // ------------------------------------------------------------------
    uint64_t gap_broken_access_units() const { return m_gap_broken_access_units.load(); }

    // the number of the streams that were discovered on the channel (the
    // camera sends a main stream and sub streams, and it may switch).
    uint64_t discovered_streams() const { return m_discovered_streams.load(); }

    // the number of the times the published stream changed.
    uint64_t stream_switches() const { return m_stream_switches.load(); }

    // the number of the streams that were evicted from the table because it
    // was full.
    uint64_t evicted_streams() const { return m_evicted_streams.load(); }

    // the histogram of the amplitude of the gaps of the sequence number.
    // the buckets are: 1, 2..10, 11..100, 101..1000, 1001..10000, >10000.
    uint64_t gap_hist(int bucket) const { return m_gap_hist[bucket].load(); }
    uint64_t gap_max() const { return m_gap_max.load(); }

    // ------------------------------------------------------------------
    // THE ACCESS OF THE TESTS.
    // ------------------------------------------------------------------
    //
    // the reassembly of the access unit is PRIVATE, but it is the place
    // where the memory safety guard lives (the bound of 10 MB).  a test
    // that cannot reach it cannot prove that the guard works.
    //
    // the access is granted to ONE friend, and the friend exposes ONE
    // function: the tests can feed a synthetic rtp packet to the
    // depacketizer, and nothing else.
    // ------------------------------------------------------------------
    friend struct vp_rtsp_client_test_access;

private:
    // records the arrival of a key frame and updates the measured interval
    // of the key frames (the gop of the camera, see m_key_frame_interval_ms).
    void note_key_frame();

    // socket helpers.
    bool connect_socket(const vp_rtsp_url& parsed);
    // create and bind the udp socket used to receive the rtp packets.
    // returns false when the socket cannot be created.
    bool setup_udp_socket();
    // the rtp and rtcp ports the client listens on.
    int m_udp_rtp_port = 0;
    int m_udp_rtcp_port = 0;
    bool send_all(const void* data, size_t size);
    int receive_some(uint8_t* buffer, size_t capacity);
    vp_rtsp_wait_outcome wait_readable(int timeout_ms);

    // rtsp message helpers.
    bool send_request(const std::string& method, const std::string& uri,
                      const std::vector<std::pair<std::string, std::string>>& headers,
                      vp_rtsp_response& response);
    bool receive_response(vp_rtsp_response& response);

    // the negotiation steps.
    bool do_options();
    bool do_describe();
    bool do_setup();
    bool do_play();

    // the rtp handling.
    bool read_rtp_packet(std::vector<uint8_t>& payload);
    // read ONE access unit from the SOCKET (the raw path).
    //
    // it is the path of the READER THREAD, and the fallback of the client
    // that has no reader thread.  it is SEPARATE from read_packet on
    // purpose: the reader must never consume from the queue that it fills,
    // or it would wait for itself.
    bool read_packet_from_socket(vp_media_packet& packet);
    bool depacketize(const std::vector<uint8_t>& rtp_payload, vp_media_packet& packet);

    // the keepalive.
    //
    // WHY IT EXISTS:
    //
    // an rtsp server closes a session that does not send anything for a
    // while (go2rtc closes it after 60 seconds).  the client was opening
    // the session and then never sent anything again: the server closed
    // the connection every 60 seconds and the pipeline had to reconnect
    // every 60 seconds (and the picture was frozen during the reconnection).
    //
    // the keepalive sends a "GET_PARAMETER" request at a regular
    // interval: the server refreshes the session and the connection stays
    // open for hours.
    //
    // IT IS A SEPARATE THREAD:
    //
    // the reader thread owns the receive buffer: it is the only one that
    // may consume the bytes of the socket.  a keepalive sent by another
    // thread would need to share that buffer with the reader (the response
    // of the server arrives on the same socket as the rtp packets), and the
    // two of them would fight for the bytes.
    //
    // the keepalive thread therefore only SENDS the request: it writes the
    // request on the socket (the write side of a socket is independent of
    // the read side) and it leaves the response in the receive buffer.  the
    // reader thread skips the response of the keepalive when it parses the
    // incoming messages.
    void keepalive_run();
    void start_keepalive();
    void stop_keepalive();

    // skip ONE rtsp message that arrived in the middle of the interleaved
    // stream (the response of the keepalive).
    bool skip_rtsp_message();

    // ------------------------------------------------------------------
    // THE RESYNCHRONISATION ON A RAW RTP PACKET (the P12 fix).
    // ------------------------------------------------------------------
    //
    // the raw rtp packets are DROPPED: they belong to a track that was not
    // set up (the audio), and the client does not decode the audio.
    //
    // the difficulty is to know where a raw packet ENDS: the rtp header
    // does not carry the size of the payload.  the only reliable boundary
    // is the next '$' marker of the interleaved framing (the next packet
    // of the video), or the next raw packet.
    //
    // it returns false when the buffer cannot be resynchronised (the
    // connection is broken, the caller reconnects).
    // ------------------------------------------------------------------
    bool resync_past_raw_rtp();

    // drop the bytes before the next interleaved header of the buffer.
    //
    // it is the recovery of a LOST BOUNDARY: the keepalive writes on the
    // socket from its own thread, and the answer of the server can
    // interleave with the rtp frames, so the reader can start in the middle
    // of a message.  dropping the whole connection for that is costly (the
    // session is rebuilt and the camera is black for seconds).
    //
    // it returns false only when nothing can be kept.
    bool resync_to_interleaved_header();

    // the payload types of the tracks of the sdp: a raw rtp packet whose
    // payload type is not one of them is not a packet of this stream.
    std::vector<uint8_t> m_sdp_payload_types;

    // the number of the raw rtp packets that were dropped (the packets of
    // the tracks that were not set up).
    uint64_t m_raw_rtp_dropped = 0;

    // the counters of the investigation of the "corrupt slice" events.
    //
    // they count the LOSSES of the rtp packets (a gap of the sequence
    // number), the REORDERED packets (a sequence number that goes back),
    // and the ORPHAN fragments (a continuation of a fragment whose start
    // was lost: its bytes are glued to the previous nal unit, and the
    // access unit that reaches the decoder is corrupt).
    std::atomic<uint64_t> m_seq_gap_packets {0};
    std::atomic<uint64_t> m_seq_gap_events {0};
    std::atomic<uint64_t> m_seq_reordered {0};
    std::atomic<uint64_t> m_orphan_fragments {0};

    // the counters of the resynchronisation on a raw rtp packet.
    std::atomic<uint64_t> m_resync_fallback_calls {0};
    std::atomic<uint64_t> m_resync_fallback_bytes {0};
    std::atomic<uint64_t> m_resync_aac_calls {0};

    // the counters of the packets that do NOT belong to the stream of the
    // first ssrc that was seen.  over tcp there is no loss: a jump of the
    // sequence number means that the packets of ANOTHER stream are
    // interleaved in the same channel.
    std::atomic<uint64_t> m_foreign_ssrc_packets {0};
    std::atomic<uint64_t> m_wrong_payload_type_packets {0};

    // the state of the demultiplexing of the rtp streams.
    //
    // the server of the board sends SEVERAL streams in the SAME interleaved
    // channel: they are told apart by their ssrc.  the video payload type
    // comes from the sdp.
    uint8_t m_video_payload_type = 0x7f;   // "any" until the sdp is parsed
    bool m_have_video_ssrc = false;
    uint32_t m_video_ssrc = 0;

    // the streams that were seen on the channel, by ssrc.
    std::map<uint32_t, vp_rtsp_stream_state> m_streams;
    // the number of the streams that were discovered.
    std::atomic<uint64_t> m_discovered_streams {0};
    // the number of the times the published stream CHANGED (the camera
    // switched the sub stream, or it restarted its encoder).
    std::atomic<uint64_t> m_stream_switches {0};

    // the number of the streams that were EVICTED from the table because it
    // was full.
    //
    // it must stay small: a high value means that the server cycles through
    // the ssrcs faster than the table can hold them, and that the client is
    // at the risk of losing the published stream.
    std::atomic<uint64_t> m_evicted_streams {0};

    // the maximum number of the streams that are tracked on a channel.
    //
    // a normal camera sends ONE stream (the server of the board sends two
    // or three: a main stream and sub streams).  the limit is a safety net
    // against a broken stream that would create a stream per packet.
    //
    // THE VALUE MUST BE LARGER THAN THE NUMBER OF THE SSRCs THAT THE
    // SERVER CYCLES THROUGH ON ONE CHANNEL:
    //
    // it was measured that the server of the board REPLACES the ssrc of a
    // camera every ~20 seconds (the camera restarts its encoder), and that
    // the SAME interleaved channel carries SEVERAL ssrcs at the same time
    // (the main stream and the sub streams of DIFFERENT cameras).
    //
    // with a limit of 8 the table was FILLED UP by the historical ssrcs in
    // ~3 minutes, and the client then REJECTED every new ssrc FOR EVER
    // (the table was never pruned): the stream stopped producing pictures
    // while the packets kept arriving (see doc/
    // CORRUPT_SLICE_AND_PLAYBACK_ROOTCAUSE_20261201.md, section 2).
    //
    // the table is now PRUNED (the oldest stream is evicted when the table
    // is full), and the limit is raised to 32 to give a wide margin.
    static constexpr size_t MAX_TRACKED_STREAMS = 32;

    // the number of bytes that a candidate stream must have MORE than the
    // published one to take its place.
    //
    // it is a RATE (bytes per second), not a total: the camera restarts its
    // encoder every 20 seconds or so, and the new stream starts from zero.
    //
    // it must be large enough to avoid a flapping between two streams that
    // carry about the same throughput, and small enough to follow the
    // camera when it really switches.
    static constexpr uint64_t STREAM_SWITCH_MARGIN = 64 * 1024;

    // the window of the measurement of the rate of a stream, in
    // milliseconds.
    static constexpr int RATE_WINDOW_MS = 2000;

    // the number of seconds without a packet after which a stream is
    // considered DEAD: the camera stopped sending it, and the client must
    // publish another one.
    //
    // it must be larger than the window of the rate (2 seconds) and larger
    // than the delay between two pictures of a slow stream.
    //
    // MEASURED: the cameras of the board send 20..30 pictures per second
    // (one rtp packet every 33..50 ms), so a silence of more than one
    // second means that the stream is really DEAD.  the value was 6
    // seconds, and it made the client lose 6 seconds of video EVERY time
    // the server replaced the ssrc (it happens every ~20 seconds), which
    // showed up as a periodic hiccup of the picture rate.
    static constexpr int DEAD_STREAM_SECONDS = 2;

    // the histogram of the amplitude of the gaps of the sequence number.
    // the buckets are: 1, 2..10, 11..100, 101..1000, 1001..10000, >10000.
    std::atomic<uint64_t> m_gap_hist[6] {};
    std::atomic<uint64_t> m_gap_max {0};

    // the rtp jitter buffer state.
    void reset_depacketizer();

    // ------------------------------------------------------------------
    // THE SPLIT OF THE READER AND THE CONSUMER.
    // ------------------------------------------------------------------
    //
    // WHY IT EXISTS:
    //
    // the access unit used to be read by the SAME thread that fed the
    // hardware decoder, so the two were COUPLED: while the thread waited
    // for the decoder (the backpressure of the vpu), it was NOT reading
    // the socket.
    //
    // the consequence is MEASURED on the board (2026-12-15, 12 streams):
    // the feeders block inside VDEC_SendStream, the receive queues of the
    // sockets grow to 4-6 MB, and the streams that starve never publish a
    // picture again: the watchdog rebuilds them for hours (2357 rebuilds
    // of the session in one run) without a single recovery.
    //
    // THE SPLIT: the reader thread ONLY reads the socket and depacketizes,
    // and it is NEVER blocked by the consumer.  it pushes the access units
    // into a BOUNDED queue, and the consumer (the feeder) takes them from
    // there.
    //
    // when the queue overflows the reader does NOT wait (waiting would put
    // the socket back under the pressure of the decoder): the queue is
    // emptied and the delivery pauses until a COMPLETE key picture, so
    // that the decoder never receives a picture whose references were
    // discarded.
    void reader_run();
    void start_reader();
    void stop_reader();

    // the queue of the access units between the reader and the consumer.
    std::deque<vp_media_packet> m_au_queue;
    std::mutex m_au_queue_mutex;
    std::condition_variable m_au_queue_not_empty;
    std::condition_variable m_au_queue_not_full;
    // ★ BOTH FLAGS ARE READ WITHOUT THE LOCK, FROM OTHER THREADS.
    //
    //   read_packet() reads them on the consumer thread while reader_run()
    //   writes them on the reader thread: a plain bool there is a data race,
    //   whatever the lock protects at the write site. writer_* reads them in
    //   the diagnostics, and stop_reader() reads them while joining.
    std::atomic<bool> m_reader_run {false};
    std::atomic<bool> m_reader_stop {false};
    std::thread m_reader_thread;

    // the access units that were dropped because the queue was full, and
    // the number of the access units waiting in it.
    std::atomic<uint64_t> m_queue_drops {0};
    std::atomic<uint64_t> m_queue_depth {0};

    // THE OVERFLOW INVALIDATED THE REFERENCE HISTORY: the delivery is
    // paused until a complete idr arrives.  the flag is the state that the
    // watchdog and the statistics read.
    bool m_overflow_waiting_key = false;
    std::atomic<bool> m_queue_hole {false};

    // the size of the queue: it absorbs a burst of a saturated shared vpu
    // without an overflow, and it stays small enough that the latency it
    // adds is bounded.  VP_RTSP_AU_QUEUE_MAX overrides it for a measured
    // experiment on the board.
    static size_t max_queued_access_units();

    vp_rtsp_client_config m_config;
    std::string m_url;
    vp_rtsp_url m_parsed_url;
    // the error message is written by the reader thread and read by the
    // feeder thread: it is guarded so that the string is never torn.
    vp_locked_string m_last_error;
    // true when the last read failed on a TIMEOUT: the camera is silent
    // right now, and the session must be kept (see last_read_timed_out).
    std::atomic<bool> m_last_read_timed_out{false};

    // the guard of the socket.
    //
    // the client is used by ONE thread (the reader), but the owner of the
    // client may interrupt it from ANOTHER thread (to wake the reader up
    // when it goes away).  the socket must therefore not be closed while
    // the reader is using it.
    mutable std::mutex m_socket_mutex;
    // serialises the (re)construction of the session: open() and close()
    // may be called from the feeder and the watchdog threads at once.
    std::recursive_mutex m_session_mutex;

    int m_socket = -1;
    int m_udp_socket = -1;
    bool m_interleaved = true;
    int m_rtp_channel = 0;
    int m_rtcp_channel = 1;

    // the session id returned by the server, sent back in every request.
    std::string m_session_id;
    // the nonce of the digest challenge, only used for the authentication.
    std::string m_auth_nonce;

    vp_stream_info m_stream_info;

    // the receive buffer holding the raw bytes read from the socket.
    std::vector<uint8_t> m_recv_buffer;

    // the assembled annex-b access unit.
    std::vector<uint8_t> m_access_unit;
    bool m_access_unit_key_frame = false;

    // the rtp sequence tracking.
    uint16_t m_last_seq = 0;
    bool m_have_seq = false;
    uint32_t m_ssrc = 0;

    // the state of the fragmentation unit (the probe of the investigation).
    // m_have_fu_started is true between the START of a fragment and its
    // END: a CONTINUATION that arrives outside of that window is an ORPHAN,
    // and its bytes are glued to the previous nal unit.
    bool m_have_fu_started = false;
    bool m_fu_continuation_valid = true;

    // the access unit is BROKEN: a fragment was truncated.  it must not be
    // sent to the decoder.
    bool m_access_unit_broken = false;
    // the access unit was DROPPED by the memory safety guard.
    //
    // while it is set, the ORPHAN continuations are dropped silently:
    // they belong to the access unit that was already dropped, and they
    // must not mark the NEXT access unit as broken.
    bool m_access_unit_dropped = false;
    std::atomic<uint64_t> m_broken_access_units {0};
    // the access units that were dropped because they grew past the bound
    // of the reassembly buffer.
    std::atomic<uint64_t> m_oversized_access_units {0};
    // the access units that were broken by a rtp GAP (the P0-1 fix).
    // see gap_broken_access_units().
    std::atomic<uint64_t> m_gap_broken_access_units {0};

    uint64_t m_packet_count = 0;

    // the highest rtp timestamp seen so far and the presentation time it
    // corresponds to.
    // some cameras interleave the access units and their rtp timestamps are
    // not monotonic: the timeline is built on the highest timestamp, a
    // reordered access unit does not move it backwards.
    uint32_t m_max_timestamp = 0;
    bool m_have_last_timestamp = false;
    uint64_t m_pts_accum_us = 0;

    // the wall clock window used to measure the frame rate of the stream.
    std::chrono::steady_clock::time_point m_fps_window_start;
    uint64_t m_fps_window_count = 0;
    bool m_have_fps_window = false;

    // true when the last wait for a key frame ended on the DEADLINE.
    bool m_key_frame_wait_expired = false;
    // the number of the pictures discarded while a key frame was waited
    // for, because their reference chain was broken.
    uint64_t m_key_frame_discarded = 0;

    // ------------------------------------------------------------------
    // THE MEASURED INTERVAL OF THE KEY FRAMES (the gop of the camera).
    // ------------------------------------------------------------------
    //
    // the interval is measured between two key frames of the stream, and it
    // is what the WAIT of a key frame is sized on: a camera whose gop is 8 s
    // never gives a key frame within a fixed 5 s deadline, and every wait
    // then tears the session down (the stream is reopened, and the reopen
    // waits for the NEXT gop).  the deadline follows the camera instead.
    //
    // 0 means "not measured yet" (the configured deadline is used).
    std::chrono::steady_clock::time_point m_last_key_frame_time;
    // it is read by the watchdog of the source, which runs on the thread of
    // the node while the feeder measures it: it is atomic for that reason.
    std::atomic<int> m_key_frame_interval_ms {0};
    // the number of the access units that read_key_packet() consumed and
    // discarded while it waited.
    //
    // WHY IT IS COUNTED (the self sustaining loop of the watchdog):
    //
    // the wait for a key frame reads whole access units, and the watchdog of
    // the source is told that the feeder is alive ONLY when the main loop
    // gets a packet.  during a wait that is longer than the timeout of the
    // watchdog (a gop of 8 s, a watchdog of 5 s), the feeder IS reading the
    // camera, the watchdog believes it is dead, and it rebuilds the channel
    // -- which throws away the very reference chain the wait is waiting
    // for.  the wait then starts again, and the loop never ends.
    //
    // the counter is what the node watches to keep the watchdog honest.
    std::atomic<uint64_t> m_key_frame_wait_discarded {0};

    // the number of the resynchronisations on the framing of the
    // interleaved stream (the boundary of a message was lost).
    uint64_t m_boundary_resyncs = 0;

    // the rate the pictures really ARRIVED at, measured over the last
    // window.  it is a DIAGNOSIS, and it is NOT the rate of the stream: the
    // stream declares the rate of its sdp, which is what the encoder and the
    // gop must follow.
    int m_measured_fps = 0;

    // the state of the keepalive.
    std::thread m_keepalive_thread;
    std::atomic<bool> m_keepalive_run{false};
    // the last time a keepalive was sent.
    std::chrono::steady_clock::time_point m_last_keepalive;
    // the number of the keepalives sent so far.
    std::atomic<uint64_t> m_keepalive_count{0};
};

// ------------------------------------------------------------------
// THE RECOGNITION OF A RAW RTP PACKET (the P12 fix).
// ------------------------------------------------------------------
//
// WHY IT EXISTS:
//
// some rtsp servers (the one that feeds the cameras of the board,
// 10.5.90.121:8554, is one of them) send the packets of the tracks that
// were NOT set up RAW, that is WITHOUT the interleaved framing: the '$'
// marker, the channel and the length are missing, and the raw rtp packet
// follows directly in the stream.
//
// it is a VIOLATION of the rfc 2326 (the interleaved transport is the
// only transport of the tcp one, and every packet MUST be framed), but
// the server does it anyway for the audio track: the client set up the
// VIDEO track only, and the server keeps sending the audio.
//
// THE DAMAGE IT DID (measured on the board):
//
//   - the client found a byte that was not '$' at the head of its receive
//     buffer, and it concluded that it was the response of the keepalive:
//     it called skip_rtsp_message(), which reads the socket until it finds
//     the end of an rtsp message ("\r\n\r\n").  the raw rtp packets NEVER
//     contain that sequence, so the buffer grew until it reached
//     max_rtsp_message_bytes (64 kB),
//   - the buffer is a std::vector: it NEVER gives the memory back, so
//     every reconnection left a 64 kB block behind,
//   - and the raw audio was pushed into the buffer at the rate of the audio
//     stream: the reader was then busy scanning a buffer that grew for
//     ever, and the VIDEO (which arrives in the SAME socket, interleaved
//     between the audio packets) was starved.
//
// that is the origin of BOTH the disconnections ("the rtsp message is
// malformed: the stream is broken") AND of a part of the memory leak.
//
// THE RECOGNITION IS STRICT, on purpose: a false positive would drop a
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
// the version would be 1, not 2.  an rtsp message is therefore NEVER
// mistaken for a raw rtp packet.
//
// it returns false when the payload types of the sdp are unknown: the
// recognition is then not possible, and the safe behaviour (never drop
// the video) is kept.
// ------------------------------------------------------------------
bool vp_rtp_looks_like_raw_packet(const std::vector<uint8_t>& buffer,
                                  const std::vector<uint8_t>& sdp_payload_types);

// the length of the header of the rtp packet that starts the buffer
// (12 bytes + the csrc count + the extension).
//
// it returns 0 when the header is not complete.
size_t vp_rtp_header_length(const std::vector<uint8_t>& buffer);

using vp_rtsp_client_ptr = std::shared_ptr<vp_rtsp_client>;

// ---------------------------------------------------------------------------
// THE ACCESS OF THE TESTS (the memory safety guard).
// ---------------------------------------------------------------------------
//
// the reassembly of the access unit is the place where the bound of
// 10 MB lives.  a guard that cannot be reached cannot be proven, so the
// tests need a way to feed a synthetic rtp packet to the depacketizer.
//
// the access is DELIBERATELY NARROW: the struct exposes ONE function,
// and the test is the only caller.  it is not a public api of the sdk,
// and it does not live in a public header.
// ---------------------------------------------------------------------------
struct vp_rtsp_client_test_access {
    // feed one rtp packet to the depacketizer of the client.
    //
    // it returns true when the packet produced a media packet (a whole
    // access unit, or an access unit that was marked broken).
    static bool depacketize(vp_rtsp_client& client,
                             const std::vector<uint8_t>& rtp_payload,
                             vp_media_packet& packet) {
        return client.depacketize(rtp_payload, packet);
    }

    // the number of the bytes that the reassembly buffer holds.
    //
    // the buffer lives in the STATE OF THE STREAM (the demultiplexing
    // gives it to the client for the duration of one packet, and takes it
    // back at every exit), so the test reads the sum over the streams.
    static size_t access_unit_size(const vp_rtsp_client& client) {
        size_t total = 0;
        for (const auto& entry : client.m_streams) {
            total += entry.second.access_unit.size();
        }
        return total;
    }

    // the capacity of the reassembly buffer (the memory that is held).
    static size_t access_unit_capacity(const vp_rtsp_client& client) {
        size_t total = 0;
        for (const auto& entry : client.m_streams) {
            total += entry.second.access_unit.capacity();
        }
        return total;
    }

    // the payload type of the video that the client accepts.
    //
    // it is 0x7f ("any") until the sdp is parsed: the tests do not open a
    // connection, so they must set it themselves.
    static void set_video_payload_type(vp_rtsp_client& client, uint8_t payload_type) {
        client.m_video_payload_type = payload_type;
    }

    // the codec of the stream (the depacketizer needs it).
    static void set_codec(vp_rtsp_client& client, vp_codec_type codec) {
        client.m_stream_info.codec = codec;
    }

    // ------------------------------------------------------------------
    // the GOP FOLLOWS THE DEADLINE (see vp_rtsp_client::deadline_for).
    // ------------------------------------------------------------------

    // the interval of the key frames that the client measured.
    static int key_frame_interval_ms(const vp_rtsp_client& client) {
        return client.m_key_frame_interval_ms.load();
    }

    // the deadline of a wait, given the configured one and the MEASURED gop.
    static int deadline_for(int configured_ms, int gop_ms) {
        return vp_rtsp_client::deadline_for(configured_ms, gop_ms, 5, 2);
    }

    // the deadline of the watchdog of the source, given the configured one
    // and the MEASURED gop.
    static int watchdog_deadline_for(int configured_ms, int gop_ms) {
        return vp_rtsp_client::deadline_for(configured_ms, gop_ms, 2, 1);
    }
};

} // namespace vp_media
