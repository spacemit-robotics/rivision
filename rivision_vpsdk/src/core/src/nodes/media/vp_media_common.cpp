#include "vp/nodes/media/vp_media_common.h"

namespace vp_media {

std::string codec_type_to_string(vp_codec_type type) {
    switch (type) {
    case vp_codec_type::h264:
        return "h264";
    case vp_codec_type::h265:
        return "h265";
    case vp_codec_type::mjpeg:
        return "mjpeg";
    case vp_codec_type::aac:
        return "aac";
    default:
        return "unknown";
    }
}

vp_codec_type codec_type_from_string(const std::string& name) {
    if (name == "h264" || name == "avc" || name == "h264/h264") {
        return vp_codec_type::h264;
    }
    if (name == "h265" || name == "hevc") {
        return vp_codec_type::h265;
    }
    if (name == "mjpeg" || name == "jpeg") {
        return vp_codec_type::mjpeg;
    }
    if (name == "aac") {
        return vp_codec_type::aac;
    }
    return vp_codec_type::unknown;
}

} // namespace vp_media
