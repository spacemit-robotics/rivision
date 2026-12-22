#include "vp/nodes/media/vp_media_nal.h"

#include <algorithm>
#include <cstring>

namespace vp_media {

namespace {

// ---------------------------------------------------------------------------
// bit reader over an rbsp buffer (emulation prevention bytes already removed)
// ---------------------------------------------------------------------------

class vp_bit_reader {
public:
    vp_bit_reader(const uint8_t* data, size_t size) : m_data(data), m_size(size) {}

    // read one bit, returns 0 when out of data.
    uint32_t read_bit() {
        if (m_byte_pos >= m_size) {
            return 0;
        }
        uint32_t value = (m_data[m_byte_pos] >> (7 - m_bit_pos)) & 0x01;
        m_bit_pos++;
        if (m_bit_pos == 8) {
            m_bit_pos = 0;
            m_byte_pos++;
        }
        return value;
    }

    // read n bits (n <= 32).
    uint32_t read_bits(int n) {
        uint32_t value = 0;
        for (int i = 0; i < n; i++) {
            value = (value << 1) | read_bit();
        }
        return value;
    }

    // read an unsigned exp-golomb value.
    uint32_t read_ue() {
        int leading_zero_bits = 0;
        while (leading_zero_bits < 32) {
            if (read_bit() == 1) {
                break;
            }
            leading_zero_bits++;
        }
        if (leading_zero_bits == 0) {
            return 0;
        }
        if (leading_zero_bits >= 32) {
            return 0;
        }
        uint32_t rest = read_bits(leading_zero_bits);
        return (1u << leading_zero_bits) - 1 + rest;
    }

    // read a signed exp-golomb value.
    int32_t read_se() {
        uint32_t value = read_ue();
        if (value & 0x01) {
            return static_cast<int32_t>((value + 1) / 2);
        }
        return -static_cast<int32_t>(value / 2);
    }

    bool overrun() const { return m_byte_pos > m_size; }

private:
    const uint8_t* m_data = nullptr;
    size_t m_size = 0;
    size_t m_byte_pos = 0;
    int m_bit_pos = 0;
};

// ---------------------------------------------------------------------------
// rbsp extraction
// ---------------------------------------------------------------------------

// remove the emulation prevention bytes (0x03 following 0x0000) from a nal
// payload, producing a raw rbsp buffer suitable for bit level parsing.
std::vector<uint8_t> extract_rbsp(const uint8_t* data, size_t size) {
    std::vector<uint8_t> rbsp;
    rbsp.reserve(size);
    int zero_count = 0;
    for (size_t i = 0; i < size; i++) {
        uint8_t byte = data[i];
        if (zero_count >= 2 && byte == 0x03) {
            // skip the emulation prevention byte
            zero_count = 0;
            continue;
        }
        rbsp.push_back(byte);
        if (byte == 0x00) {
            zero_count++;
        } else {
            zero_count = 0;
        }
    }
    return rbsp;
}

// skip the h264 scaling list, used when parsing the sps.
void skip_scaling_list(vp_bit_reader& reader, int count) {
    int last_scale = 8;
    int next_scale = 8;
    for (int i = 0; i < count; i++) {
        if (next_scale != 0) {
            int delta_scale = reader.read_se();
            next_scale = (last_scale + delta_scale + 256) % 256;
        }
        last_scale = (next_scale == 0) ? last_scale : next_scale;
    }
}

// parse the h264 profile tier level block, used by the h265 sps parser.
void skip_h265_profile_tier_level(vp_bit_reader& reader, int max_sub_layers_minus1) {
    // general_profile_space(2) + general_tier_flag(1) + general_profile_idc(5)
    reader.read_bits(8);
    // general_profile_compatibility_flag[32]
    reader.read_bits(32);
    // general_progressive_source_flag .. general_inbld_flag (48 bits)
    reader.read_bits(48);
    // general_level_idc
    reader.read_bits(8);

    int sub_layer_profile_present[8] = {0};
    int sub_layer_level_present[8] = {0};
    for (int i = 0; i < max_sub_layers_minus1; i++) {
        sub_layer_profile_present[i] = reader.read_bit();
        sub_layer_level_present[i] = reader.read_bit();
    }
    if (max_sub_layers_minus1 > 0) {
        for (int i = max_sub_layers_minus1; i < 8; i++) {
            reader.read_bits(2);
        }
    }
    for (int i = 0; i < max_sub_layers_minus1; i++) {
        if (sub_layer_profile_present[i]) {
            reader.read_bits(88);
        }
        if (sub_layer_level_present[i]) {
            reader.read_bits(8);
        }
    }
}

// ---------------------------------------------------------------------------
// nal type tables
// ---------------------------------------------------------------------------

// h264 nal unit types.
constexpr uint8_t H264_NAL_SLICE = 1;
constexpr uint8_t H264_NAL_IDR_SLICE = 5;
constexpr uint8_t H264_NAL_SEI = 6;
constexpr uint8_t H264_NAL_SPS = 7;
constexpr uint8_t H264_NAL_PPS = 8;
constexpr uint8_t H264_NAL_AUD = 9;

// h265 nal unit types.
constexpr uint8_t H265_NAL_TRAIL_N = 0;
constexpr uint8_t H265_NAL_IDR_W_RADL = 19;
constexpr uint8_t H265_NAL_IDR_N_LP = 20;
constexpr uint8_t H265_NAL_CRA_NUT = 21;
constexpr uint8_t H265_NAL_VPS = 32;
constexpr uint8_t H265_NAL_SPS = 33;
constexpr uint8_t H265_NAL_PPS = 34;
constexpr uint8_t H265_NAL_AUD = 35;

} // namespace

// ---------------------------------------------------------------------------
// nal type inspection
// ---------------------------------------------------------------------------

vp_nal_type get_nal_type(const uint8_t* data, size_t size, vp_codec_type codec) {
    if (data == nullptr || size == 0) {
        return vp_nal_type::unspecified;
    }

    if (codec == vp_codec_type::h265) {
        // the h265 nal header is 2 bytes, the type is in the lower 6 bits of
        // the first byte.
        uint8_t raw = (data[0] >> 1) & 0x3F;
        switch (raw) {
        case H265_NAL_VPS:
            return vp_nal_type::vps;
        case H265_NAL_SPS:
            return vp_nal_type::sps;
        case H265_NAL_PPS:
            return vp_nal_type::pps;
        case H265_NAL_AUD:
            return vp_nal_type::aud;
        case 39:
        case 40:
            return vp_nal_type::sei;
        default:
            break;
        }
        // irap: bla(16..18), idr(19..20), cra(21)
        if (raw >= 16 && raw <= 23) {
            return vp_nal_type::h265_irap;
        }
        // vcl units are in the range 0..31
        if (raw <= 31) {
            return vp_nal_type::h265_slice;
        }
        return vp_nal_type::unspecified;
    }

    // h264 (and mjpeg falls back to the h264 layout for safety).
    uint8_t raw = data[0] & 0x1F;
    switch (raw) {
    case H264_NAL_SPS:
        return vp_nal_type::sps;
    case H264_NAL_PPS:
        return vp_nal_type::pps;
    case H264_NAL_AUD:
        return vp_nal_type::aud;
    case H264_NAL_SEI:
        return vp_nal_type::sei;
    case H264_NAL_IDR_SLICE:
        return vp_nal_type::idr_slice;
    default:
        break;
    }
    if (raw >= H264_NAL_SLICE && raw <= 5) {
        return vp_nal_type::slice;
    }
    return vp_nal_type::unspecified;
}

bool is_vcl_nal(const uint8_t* data, size_t size, vp_codec_type codec) {
    if (data == nullptr || size == 0) {
        return false;
    }
    if (codec == vp_codec_type::h265) {
        uint8_t raw = (data[0] >> 1) & 0x3F;
        return raw <= 31;
    }
    uint8_t raw = data[0] & 0x1F;
    return raw >= H264_NAL_SLICE && raw <= 5;
}

bool is_key_frame_nal(const uint8_t* data, size_t size, vp_codec_type codec) {
    vp_nal_type type = get_nal_type(data, size, codec);
    if (type == vp_nal_type::idr_slice || type == vp_nal_type::h265_irap) {
        return true;
    }
    return false;
}

bool access_unit_has_key_frame(const uint8_t* data, size_t size, vp_codec_type codec) {
    // WHY THIS FUNCTION EXISTS:
    //
    // "is_key_frame_nal" looks at the FIRST nal unit of the buffer, and
    // that is not enough for an ACCESS UNIT:
    //
    //     an h264 access unit usually starts with an sei, an aud, or the
    //     parameter sets, and the idr slice comes AFTER them.  a call to
    //     "is_key_frame_nal" on such a buffer answers FALSE for a real
    //     key frame.
    //
    // the consequence of that answer would be fatal for the skip
    // interval of the decoder (the L1 of the priority): the key frames
    // would be dropped, the reference chain of the decoder would be
    // broken, and the camera would publish NOTHING.
    //
    // so the whole buffer is scanned here, and the answer is TRUE as
    // soon as ONE nal unit of the buffer is an idr (h264) or an irap
    // (h265).
    if (data == nullptr || size == 0) {
        return false;
    }
    if (is_key_frame_nal(data, size, codec)) {
        return true;
    }
    const auto units = split_annexb(data, size, codec);
    for (const auto& unit : units) {
        if (unit.type == vp_nal_type::idr_slice ||
            unit.type == vp_nal_type::h265_irap) {
            return true;
        }
    }
    return false;
}

// ---------------------------------------------------------------------------
// annex-b splitting
// ---------------------------------------------------------------------------

std::vector<vp_nal_unit> split_annexb(const uint8_t* data, size_t size, vp_codec_type codec) {
    std::vector<vp_nal_unit> units;
    if (data == nullptr || size < 4) {
        return units;
    }

    // locate every start code first.
    // a start code is 0x000001 (3 bytes) or 0x00000001 (4 bytes).
    // we record the offset of the *payload* (the byte right after the code)
    // together with the offset where the code itself begins, so that the end
    // of a unit can be computed exactly.
    struct vp_start_code {
        size_t code_begin = 0;  // offset of the first 0x00 of the code
        size_t payload = 0;     // offset of the first payload byte
    };
    std::vector<vp_start_code> codes;

    for (size_t i = 0; i + 2 < size; i++) {
        if (data[i] == 0x00 && data[i + 1] == 0x00 && data[i + 2] == 0x01) {
            size_t code_begin = i;
            size_t payload = i + 3;
            // a leading extra zero means a 4 byte start code (0x00000001)
            if (i > 0 && data[i - 1] == 0x00) {
                code_begin = i - 1;
            }
            codes.push_back({code_begin, payload});
            // skip ahead, another start code cannot start inside this one
            i += 2;
        }
    }

    if (codes.empty()) {
        return units;
    }

    units.reserve(codes.size());
    for (size_t k = 0; k < codes.size(); k++) {
        size_t begin = codes[k].payload;
        // the unit ends where the next start code begins
        size_t end = (k + 1 < codes.size()) ? codes[k + 1].code_begin : size;
        if (end <= begin) {
            continue;
        }

        vp_nal_unit unit;
        unit.m_buffer = data;
        unit.offset = begin;
        unit.length = end - begin;
        unit.type = get_nal_type(data + begin, unit.length, codec);
        units.push_back(unit);
    }

    return units;
}

// ---------------------------------------------------------------------------
// parameter set handling
// ---------------------------------------------------------------------------

bool collect_param_sets(const uint8_t* data, size_t size, vp_codec_type codec, vp_param_sets& sets) {
    if (data == nullptr || size == 0) {
        return false;
    }

    auto units = split_annexb(data, size, codec);
    bool found = false;
    for (const auto& unit : units) {
        const uint8_t* payload = unit.data();
        size_t payload_size = unit.length;
        if (unit.type == vp_nal_type::sps) {
            sets.set_sps(payload, payload_size);
            found = true;
        } else if (unit.type == vp_nal_type::pps) {
            sets.set_pps(payload, payload_size);
            found = true;
        } else if (unit.type == vp_nal_type::vps) {
            sets.set_vps(payload, payload_size);
            found = true;
        }
    }
    return found;
}

bool has_param_sets(const uint8_t* data, size_t size, vp_codec_type codec) {
    if (data == nullptr || size == 0) {
        return false;
    }
    auto units = split_annexb(data, size, codec);
    for (const auto& unit : units) {
        if (unit.type == vp_nal_type::sps || unit.type == vp_nal_type::pps || unit.type == vp_nal_type::vps) {
            return true;
        }
    }
    return false;
}

// ---------------------------------------------------------------------------
// sps parsing
// ---------------------------------------------------------------------------

bool parse_sps_resolution(const uint8_t* sps, size_t size, vp_codec_type codec, int& width, int& height) {
    if (sps == nullptr || size < 4) {
        return false;
    }

    auto rbsp = extract_rbsp(sps, size);

    if (codec == vp_codec_type::h265) {
        // the h265 nal header is 2 bytes.
        if (rbsp.size() < 3) {
            return false;
        }
        vp_bit_reader reader(rbsp.data() + 2, rbsp.size() - 2);
        reader.read_bits(4);  // sps_video_parameter_set_id
        int max_sub_layers_minus1 = static_cast<int>(reader.read_bits(3));
        reader.read_bit();    // sps_temporal_id_nesting_flag
        skip_h265_profile_tier_level(reader, max_sub_layers_minus1);
        reader.read_ue();     // sps_seq_parameter_set_id
        uint32_t chroma_format_idc = reader.read_ue();
        if (chroma_format_idc == 3) {
            reader.read_bit(); // separate_colour_plane_flag
        }
        uint32_t pic_width = reader.read_ue();
        uint32_t pic_height = reader.read_ue();
        uint32_t conf_win_left = 0;
        uint32_t conf_win_right = 0;
        uint32_t conf_win_top = 0;
        uint32_t conf_win_bottom = 0;
        if (reader.read_bit()) { // conformance_window_flag
            conf_win_left = reader.read_ue();
            conf_win_right = reader.read_ue();
            conf_win_top = reader.read_ue();
            conf_win_bottom = reader.read_ue();
        }

        // per the h265 spec, the conformance window offsets are expressed in
        // chroma samples and must be scaled by the subsampling factors.
        uint32_t sub_width_c = 1;
        uint32_t sub_height_c = 1;
        switch (chroma_format_idc) {
        case 1:
            sub_width_c = 2;
            sub_height_c = 2;
            break;
        case 2:
            sub_width_c = 2;
            sub_height_c = 1;
            break;
        default:
            sub_width_c = 1;
            sub_height_c = 1;
            break;
        }

        int resolved_width = static_cast<int>(pic_width - (conf_win_left + conf_win_right) * sub_width_c);
        int resolved_height = static_cast<int>(pic_height - (conf_win_top + conf_win_bottom) * sub_height_c);
        if (resolved_width <= 0 || resolved_height <= 0) {
            return false;
        }
        width = resolved_width;
        height = resolved_height;
        return true;
    }

    // h264
    if (rbsp.size() < 4) {
        return false;
    }
    vp_bit_reader reader(rbsp.data() + 1, rbsp.size() - 1);
    uint32_t profile_idc = reader.read_bits(8);
    reader.read_bits(8);   // constraint flags + reserved
    reader.read_bits(8);   // level_idc
    reader.read_ue();      // seq_parameter_set_id

    // the high profile family carries the extra fields we need.
    const bool has_extra_fields =
        profile_idc == 100 || profile_idc == 110 || profile_idc == 122 || profile_idc == 244 ||
        profile_idc == 44 || profile_idc == 83 || profile_idc == 86 || profile_idc == 118 ||
        profile_idc == 128 || profile_idc == 138 || profile_idc == 139 || profile_idc == 134 ||
        profile_idc == 135;

    // chroma_format_idc, default is 1 (4:2:0) when the field is absent.
    uint32_t chroma_format_idc = 1;

    if (has_extra_fields) {
        chroma_format_idc = reader.read_ue();
        if (chroma_format_idc == 3) {
            reader.read_bit(); // separate_colour_plane_flag
        }
        reader.read_ue(); // bit_depth_luma_minus8
        reader.read_ue(); // bit_depth_chroma_minus8
        reader.read_bit(); // qpprime_y_zero_transform_bypass_flag
        if (reader.read_bit()) { // seq_scaling_matrix_present_flag
            int count = (chroma_format_idc != 3) ? 8 : 12;
            for (int i = 0; i < count; i++) {
                if (reader.read_bit()) { // seq_scaling_list_present_flag
                    if (i < 6) {
                        skip_scaling_list(reader, 16);
                    } else {
                        skip_scaling_list(reader, 64);
                    }
                }
            }
        }
    }

    reader.read_ue(); // log2_max_frame_num_minus4
    uint32_t pic_order_cnt_type = reader.read_ue();
    if (pic_order_cnt_type == 0) {
        reader.read_ue(); // log2_max_pic_order_cnt_lsb_minus4
    } else if (pic_order_cnt_type == 1) {
        reader.read_bit(); // delta_pic_order_always_zero_flag
        reader.read_se();  // offset_for_non_ref_pic
        reader.read_se();  // offset_for_top_to_bottom_field
        uint32_t cycle = reader.read_ue();
        for (uint32_t i = 0; i < cycle && !reader.overrun(); i++) {
            reader.read_se();
        }
    }
    reader.read_ue(); // max_num_ref_frames
    reader.read_bit(); // gaps_in_frame_num_value_allowed_flag

    uint32_t pic_width_in_mbs_minus1 = reader.read_ue();
    uint32_t pic_height_in_map_units_minus1 = reader.read_ue();
    uint32_t frame_mbs_only_flag = reader.read_bit();
    if (frame_mbs_only_flag == 0) {
        reader.read_bit(); // mb_adaptive_frame_field_flag
    }
    reader.read_bit(); // direct_8x8_inference_flag

    uint32_t crop_left = 0;
    uint32_t crop_right = 0;
    uint32_t crop_top = 0;
    uint32_t crop_bottom = 0;
    if (reader.read_bit()) { // frame_cropping_flag
        crop_left = reader.read_ue();
        crop_right = reader.read_ue();
        crop_top = reader.read_ue();
        crop_bottom = reader.read_ue();
    }

    // the crop unit depends on the chroma format and on the frame mode.
    // per the h264 spec:
    //   CropUnitX = SubWidthC
    //   CropUnitY = SubHeightC * (2 - frame_mbs_only_flag)
    // where SubWidthC/SubHeightC derive from chroma_format_idc:
    //   0 (monochrome) : 1 / 1
    //   1 (4:2:0)      : 2 / 2
    //   2 (4:2:2)      : 2 / 1
    //   3 (4:4:4)      : 1 / 1
    uint32_t sub_width_c = 1;
    uint32_t sub_height_c = 1;
    switch (chroma_format_idc) {
    case 1:
        sub_width_c = 2;
        sub_height_c = 2;
        break;
    case 2:
        sub_width_c = 2;
        sub_height_c = 1;
        break;
    default:
        sub_width_c = 1;
        sub_height_c = 1;
        break;
    }

    uint32_t crop_unit_x = sub_width_c;
    uint32_t crop_unit_y = sub_height_c * (2 - frame_mbs_only_flag);

    int resolved_width = static_cast<int>((pic_width_in_mbs_minus1 + 1) * 16 - (crop_left + crop_right) * crop_unit_x);
    int resolved_height = static_cast<int>((2 - frame_mbs_only_flag) * (pic_height_in_map_units_minus1 + 1) * 16 - (crop_top + crop_bottom) * crop_unit_y);

    if (resolved_width <= 0 || resolved_height <= 0) {
        return false;
    }
    width = resolved_width;
    height = resolved_height;
    return true;
}

// ---------------------------------------------------------------------------
// annex-b <-> avcc conversion
// ---------------------------------------------------------------------------

size_t annexb_to_avcc(const uint8_t* in, size_t in_size, uint8_t* out, size_t out_capacity, size_t nal_length_size) {
    if (in == nullptr || out == nullptr || nal_length_size == 0 || nal_length_size > 4) {
        return 0;
    }
    auto units = split_annexb(in, in_size, vp_codec_type::h264);
    size_t written = 0;
    for (const auto& unit : units) {
        size_t need = nal_length_size + unit.length;
        if (written + need > out_capacity) {
            break;
        }
        uint32_t length = static_cast<uint32_t>(unit.length);
        for (size_t k = 0; k < nal_length_size; k++) {
            out[written + k] = static_cast<uint8_t>((length >> (8 * (nal_length_size - 1 - k))) & 0xFF);
        }
        memcpy(out + written + nal_length_size, unit.data(), unit.length);
        written += need;
    }
    return written;
}

size_t avcc_to_annexb(const uint8_t* in, size_t in_size, uint8_t* out, size_t out_capacity, size_t nal_length_size) {
    if (in == nullptr || out == nullptr || nal_length_size == 0 || nal_length_size > 4) {
        return 0;
    }
    size_t written = 0;
    size_t pos = 0;
    while (pos + nal_length_size <= in_size) {
        uint32_t length = 0;
        for (size_t k = 0; k < nal_length_size; k++) {
            length = (length << 8) | in[pos + k];
        }
        pos += nal_length_size;
        if (length == 0 || pos + length > in_size) {
            break;
        }
        size_t need = 4 + length;
        if (written + need > out_capacity) {
            break;
        }
        out[written + 0] = 0x00;
        out[written + 1] = 0x00;
        out[written + 2] = 0x00;
        out[written + 3] = 0x01;
        memcpy(out + written + 4, in + pos, length);
        written += need;
        pos += length;
    }
    return written;
}

// ---------------------------------------------------------------------------
// base64
// ---------------------------------------------------------------------------

namespace {
constexpr char BASE64_CHARS[] = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

int base64_char_value(char c) {
    if (c >= 'A' && c <= 'Z') return c - 'A';
    if (c >= 'a' && c <= 'z') return c - 'a' + 26;
    if (c >= '0' && c <= '9') return c - '0' + 52;
    if (c == '+') return 62;
    if (c == '/') return 63;
    return -1;
}
} // namespace

std::string base64_encode(const uint8_t* data, size_t size) {
    std::string out;
    if (data == nullptr || size == 0) {
        return out;
    }
    out.reserve(((size + 2) / 3) * 4);
    size_t i = 0;
    while (i + 2 < size) {
        uint32_t triple = (static_cast<uint32_t>(data[i]) << 16) |
                          (static_cast<uint32_t>(data[i + 1]) << 8) |
                          static_cast<uint32_t>(data[i + 2]);
        out.push_back(BASE64_CHARS[(triple >> 18) & 0x3F]);
        out.push_back(BASE64_CHARS[(triple >> 12) & 0x3F]);
        out.push_back(BASE64_CHARS[(triple >> 6) & 0x3F]);
        out.push_back(BASE64_CHARS[triple & 0x3F]);
        i += 3;
    }
    size_t remain = size - i;
    if (remain == 1) {
        uint32_t triple = static_cast<uint32_t>(data[i]) << 16;
        out.push_back(BASE64_CHARS[(triple >> 18) & 0x3F]);
        out.push_back(BASE64_CHARS[(triple >> 12) & 0x3F]);
        out.push_back('=');
        out.push_back('=');
    } else if (remain == 2) {
        uint32_t triple = (static_cast<uint32_t>(data[i]) << 16) |
                          (static_cast<uint32_t>(data[i + 1]) << 8);
        out.push_back(BASE64_CHARS[(triple >> 18) & 0x3F]);
        out.push_back(BASE64_CHARS[(triple >> 12) & 0x3F]);
        out.push_back(BASE64_CHARS[(triple >> 6) & 0x3F]);
        out.push_back('=');
    }
    return out;
}

std::vector<uint8_t> base64_decode(const std::string& text) {
    std::vector<uint8_t> out;
    out.reserve(text.size() * 3 / 4 + 3);
    uint32_t buffer = 0;
    int bits = 0;
    for (char c : text) {
        if (c == '=') {
            break;
        }
        int value = base64_char_value(c);
        if (value < 0) {
            continue;
        }
        buffer = (buffer << 6) | static_cast<uint32_t>(value);
        bits += 6;
        if (bits >= 8) {
            bits -= 8;
            out.push_back(static_cast<uint8_t>((buffer >> bits) & 0xFF));
        }
    }
    return out;
}

} // namespace vp_media
