#pragma once

#include <cstdint>
#include <cstddef>
#include <string>
#include <vector>
#include <memory>
#include <cstring>

/*
* ############################################################################
* vp_media_common.h
*
* platform-agnostic media primitives shared by the native media IO layer.
*
* this header intentionally contains NO vendor-specific types and NO external
* project dependencies: it only uses the C++17 standard library.
* it is the common vocabulary between the protocol layer (rtsp/rtp), the
* codec layer (decode/encode) and the pipeline layer (vp_node).
*
* design rules:
* 1. no global/module level init functions (unlike typical C-style SDKs).
*    every object is a self-contained RAII instance.
* 2. no channel-id based static tables. objects own their own state.
* 3. no C-style handle + explicit init/destroy pairs leaking to callers.
* ############################################################################
*/

namespace vp_media {

// ---------------------------------------------------------------------------
// codec types
// ---------------------------------------------------------------------------

enum class vp_codec_type {
    unknown = 0,
    h264,
    h265,
    mjpeg,
    aac,
};

// return lowercase codec name, such as "h264"/"hevc"/"mjpeg".
std::string codec_type_to_string(vp_codec_type type);

// parse codec name to type, return vp_codec_type::unknown if not recognized.
vp_codec_type codec_type_from_string(const std::string& name);

// ---------------------------------------------------------------------------
// nal unit types
// ---------------------------------------------------------------------------

enum class vp_nal_type {
    unspecified = 0,
    slice,        // h264: non-idr slice
    idr_slice,    // h264: idr slice
    sei,
    sps,
    pps,
    aud,
    // h265
    vps,
    h265_slice,   // h265: non-irap slice
    h265_irap,    // h265: idr/cra/bla
};

// ---------------------------------------------------------------------------
// access unit (one compressed frame)
// ---------------------------------------------------------------------------

// maximum size of a single parameter set (vps/sps/pps).
// 4k h265 sps can exceed 256 bytes, keep this generous.
static constexpr size_t VP_MEDIA_PARAM_SET_MAX_SIZE = 512;

// one access unit in annex-b format, the payload points to an owned buffer.
class vp_media_packet {
public:
    vp_media_packet() = default;

    vp_media_packet(const uint8_t* data, size_t size) {
        assign(data, size);
    }

    // build from a vector, no extra copy is performed when moving.
    explicit vp_media_packet(std::vector<uint8_t>&& data) : m_data(std::move(data)) {}

    // build from a string, used for debugging/inspection.
    explicit vp_media_packet(const std::string& data) : m_data(data.begin(), data.end()) {}

    ~vp_media_packet() = default;

    vp_media_packet(const vp_media_packet&) = delete;
    vp_media_packet& operator=(const vp_media_packet&) = delete;
    vp_media_packet(vp_media_packet&&) noexcept = default;
    vp_media_packet& operator=(vp_media_packet&&) noexcept = default;

    // copy raw bytes into the packet.
    void assign(const uint8_t* data, size_t size) {
        m_data.assign(data, data + size);
    }

    const uint8_t* data() const { return m_data.data(); }
    size_t size() const { return m_data.size(); }
    bool empty() const { return m_data.empty(); }

    // ownership transfer.
    std::vector<uint8_t> release() { return std::move(m_data); }

    void clear() { m_data.clear(); }

    // the codec this packet belongs to.
    vp_codec_type codec = vp_codec_type::unknown;

    // true if the packet contains a key frame (idr for h264, irap for h265).
    bool key_frame = false;

    // presentation timestamp in microseconds.
    uint64_t pts_us = 0;

    // decoding timestamp in microseconds.
    uint64_t dts_us = 0;

    // duration of this access unit in microseconds.
    uint64_t duration_us = 0;

    // stream geometry, valid once the stream has been analyzed.
    int width = 0;
    int height = 0;

    // frame rate of the stream, valid once the stream has been analyzed.
    int fps = 0;

    // ------------------------------------------------------------------
    // THE REFERENCE CHAIN OF THIS PACKET IS BROKEN (the P0-1 fix).
    // ------------------------------------------------------------------
    //
    // it means that a rtp packet was MISSING in the middle of this access
    // unit: the picture has a hole in it, and the decoder does not have the
    // reference picture of the pictures that follow.
    //
    // WHY THE NODE MUST KNOW IT:
    //
    // the access unit must NOT reach the hardware decoder.  the decoder
    // does not have the reference picture, so it performs the ERROR
    // CONCEALMENT: it fills the missing macroblocks with the neighbouring
    // ones, or with a flat value.  that is the MACROBLOCK MOSAIC, and it
    // lasts until the next key frame (a whole gop).
    //
    // the node owns the decoder, so the node is the one that must
    // resynchronise it: it waits for the next key frame and feeds it.
    bool broken_reference = false;

    // ------------------------------------------------------------------
    // THE CHAIN WAS BROKEN BEFORE THIS PACKET (the P0-2 fix).
    // ------------------------------------------------------------------
    //
    // this packet is INTACT (it is a key frame), but the access units that
    // came before it were dropped: the decoder does not have their
    // references, and this key frame resets the chain by itself.
    //
    // it is NOT the same as broken_reference:
    //   - broken_reference : THIS packet has a hole in it.  it must not
    //     reach the decoder.
    //   - discontinuity : this packet is intact, but the chain before it
    //     was broken.  it MUST reach the decoder: it is the key frame that
    //     repairs the chain.
    bool discontinuity = false;

private:
    std::vector<uint8_t> m_data;
};

// ---------------------------------------------------------------------------
// parameter sets (vps/sps/pps)
// ---------------------------------------------------------------------------

// holds the codec parameter sets of a stream.
// the sets are cached so that a client joining the stream later can still be
// served with a complete sdp (see vp_rtsp_server).
class vp_param_sets {
public:
    vp_param_sets() = default;

    uint8_t* vps_data() { return m_vps.data(); }
    const uint8_t* vps_data() const { return m_vps.data(); }
    size_t vps_size() const { return m_vps.size(); }

    uint8_t* sps_data() { return m_sps.data(); }
    const uint8_t* sps_data() const { return m_sps.size() ? m_sps.data() : nullptr; }
    size_t sps_size() const { return m_sps.size(); }

    uint8_t* pps_data() { return m_pps.data(); }
    const uint8_t* pps_data() const { return m_pps.size() ? m_pps.data() : nullptr; }
    size_t pps_size() const { return m_pps.size(); }

    void set_vps(const uint8_t* data, size_t size) { m_vps.assign(data, data + size); }
    void set_sps(const uint8_t* data, size_t size) { m_sps.assign(data, data + size); }
    void set_pps(const uint8_t* data, size_t size) { m_pps.assign(data, data + size); }

    void clear() {
        m_vps.clear();
        m_sps.clear();
        m_pps.clear();
    }

    bool empty() const {
        return m_vps.empty() && m_sps.empty() && m_pps.empty();
    }

    // true if the sets required by the codec are all present.
    bool complete(vp_codec_type codec) const {
        switch (codec) {
        case vp_codec_type::h264:
            return !m_sps.empty() && !m_pps.empty();
        case vp_codec_type::h265:
            return !m_vps.empty() && !m_sps.empty() && !m_pps.empty();
        default:
            return false;
        }
    }

private:
    std::vector<uint8_t> m_vps;
    std::vector<uint8_t> m_sps;
    std::vector<uint8_t> m_pps;
};

// ---------------------------------------------------------------------------
// stream description
// ---------------------------------------------------------------------------

// describes the elementary stream carried by one media path.
class vp_stream_info {
public:
    vp_codec_type codec = vp_codec_type::unknown;
    int width = 0;
    int height = 0;
    int fps = 0;
    int bitrate_kbps = 0;
    std::string uri;

    // the parameter sets extracted from the stream.
    vp_param_sets param_sets;

    // true when the parameter sets are known.
    bool param_sets_ready = false;
};

} // namespace vp_media
