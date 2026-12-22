#pragma once

#include <cstdint>
#include <cstddef>
#include <string>
#include <vector>

#include "vp/nodes/media/vp_media_common.h"

/*
* ############################################################################
* vp_media_nal.h
*
* annex-b bitstream utilities.
*
* all functions are stateless and operate on plain buffers, they are safe to
* call from any thread.
* ############################################################################
*/

namespace vp_media {

// ---------------------------------------------------------------------------
// annex-b splitting
// ---------------------------------------------------------------------------

// one nal unit located inside an annex-b buffer.
struct vp_nal_unit {
    // offset of the first payload byte (start code excluded).
    size_t offset = 0;
    // payload length in bytes.
    size_t length = 0;
    // nal header type, already decoded for the given codec.
    vp_nal_type type = vp_nal_type::unspecified;

    const uint8_t* data() const { return m_buffer + offset; }

    // the buffer this unit belongs to, set by the splitter.
    const uint8_t* m_buffer = nullptr;
};

// split an annex-b buffer into its nal units.
// the start codes (0x000001 or 0x00000001) are stripped from every unit.
// returns an empty vector if no valid start code is found.
std::vector<vp_nal_unit> split_annexb(const uint8_t* data, size_t size, vp_codec_type codec);

// ---------------------------------------------------------------------------
// nal type inspection
// ---------------------------------------------------------------------------

// get the nal unit type of the first byte of a nal unit.
vp_nal_type get_nal_type(const uint8_t* data, size_t size, vp_codec_type codec);

// true if the nal unit is a video coding layer unit (carries picture data).
bool is_vcl_nal(const uint8_t* data, size_t size, vp_codec_type codec);

// true if the nal unit is a key frame (idr for h264, irap for h265).
bool is_key_frame_nal(const uint8_t* data, size_t size, vp_codec_type codec);

// true if the ACCESS UNIT contains a key frame.
//
// WHY IT IS NOT THE SAME AS "is_key_frame_nal":
//
//     an access unit usually starts with an sei, an aud or the
//     parameter sets, and the idr slice comes AFTER them.  the check of
//     the first nal unit therefore answers FALSE for a real key frame.
//
// it matters for the skip interval of the decoder: a dropped key frame
// breaks the reference chain of the decoder, and the camera then
// publishes nothing at all.
bool access_unit_has_key_frame(const uint8_t* data, size_t size, vp_codec_type codec);

// ---------------------------------------------------------------------------
// parameter set handling
// ---------------------------------------------------------------------------

// extract vps/sps/pps from an annex-b access unit.
// sets missing from the buffer are left untouched, so the function can be
// called repeatedly to accumulate the sets of a stream.
// returns true when at least one set was found.
bool collect_param_sets(const uint8_t* data, size_t size, vp_codec_type codec, vp_param_sets& sets);

// true if the buffer contains at least one parameter set.
bool has_param_sets(const uint8_t* data, size_t size, vp_codec_type codec);

// ---------------------------------------------------------------------------
// sps parsing
// ---------------------------------------------------------------------------

// parse the sps to extract the picture width/height.
// returns false when the sps is malformed.
bool parse_sps_resolution(const uint8_t* sps, size_t size, vp_codec_type codec, int& width, int& height);

// ---------------------------------------------------------------------------
// annex-b <-> avcc conversion
// ---------------------------------------------------------------------------

// convert annex-b to avcc (length prefixed).
// the conversion stops without overrunning the output buffer.
// returns the number of bytes written to out.
size_t annexb_to_avcc(const uint8_t* in, size_t in_size, uint8_t* out, size_t out_capacity, size_t nal_length_size = 4);

// convert avcc (length prefixed) to annex-b (start code prefixed).
// returns the number of bytes written to out.
size_t avcc_to_annexb(const uint8_t* in, size_t in_size, uint8_t* out, size_t out_capacity, size_t nal_length_size = 4);

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// encode a binary buffer to a base64 string, used for sprop-parameter-sets.
std::string base64_encode(const uint8_t* data, size_t size);

// decode a base64 string to a binary buffer, invalid characters are skipped.
std::vector<uint8_t> base64_decode(const std::string& text);

} // namespace vp_media
