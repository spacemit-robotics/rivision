#pragma once

#include <memory>
#include <string>
#include <vector>

#include <opencv2/core/core.hpp>

#include "vp/nodes/media/vp_media_common.h"

/*
* ############################################################################
* vp_media_codec.h
*
* the bridge between the compressed bitstream and the cv::Mat frames used by
* the VideoPipe pipeline.
*
* one helper is provided:
* 1. vp_media_encoder: cv::Mat (bgr) -> annex-b access unit.
*
* it backs the software encoding fallback of the hardware encoder: when the
* pictures of a pipeline do not fit the hardware encoder of the board, they
* are encoded by the cpu instead, so that the stream keeps flowing.
*
* the helpers are optional: they are only compiled when the VP_WITH_FFMPEG
* option is enabled, exactly like the other optional features of video_pipe.
* ############################################################################
*/

#ifdef VP_WITH_FFMPEG

extern "C" {
#include <libavcodec/avcodec.h>
#include <libavformat/avformat.h>
#include <libavutil/imgutils.h>
#include <libswscale/swscale.h>
}

namespace vp_media {


// the options of the encoder.
struct vp_encoder_config {
    // the name of the encoder ("libx264"/"libx265"/"h264_nvenc"/...).
    std::string encoder_name = "libx264";
    // the target bitrate in kbit/s.
    int bitrate_kbps = 1024;
    // the number of frames between two key frames.
    int gop_size = 25;
    // the number of threads used by the encoder.
    int threads = 2;
    // the preset of the encoder ("ultrafast"/"fast"/"medium"/"slow").
    std::string preset = "veryfast";
    // force the key frames, useful when the client joins the stream late.
    bool force_key_frames = true;

    // the rate control mode.
    //
    // ABR : the bitrate is kept around bitrate_kbps. the picture quality
    //       varies with the content: a busy scene loses the details.
    // CRF : the quality is kept around crf_value whatever the content is and
    //       the bitrate adapts itself. it is the mode that keeps a re-encoded
    //       picture as close as possible to the original one, but it has no
    //       ceiling: the bitrate may explode on a detailed scene.
    // VBR : the quality is kept around crf_value and the bitrate is capped
    //       at max_bitrate_kbps. it is the best compromise for a pipeline
    //       that re-encodes a picture it only adds overlays to.
    enum class vp_rate_mode {
        ABR = 0,
        CRF = 1,
        VBR = 2,
    };
    vp_rate_mode rate_mode = vp_rate_mode::VBR;

    // the constant rate factor of the CRF and the VBR modes.
    // the smaller the value, the better the quality and the bigger the
    // bitrate. 18 is nearly visually lossless, 23 is the default of x264,
    // 28 is noticeably degraded.
    int crf_value = 18;

    // the maximum bitrate of the VBR mode, in kbit/s.
    int max_bitrate_kbps = 8192;

    // the buffer size of the rate control, in kilobits. a bigger buffer lets
    // the encoder smooth the bitrate variations over a longer period, it
    // costs a little latency.
    int rc_buffer_size_kbit = 1000;

    // the colour space of the encoded stream.
    //
    // the pictures that come out of the decoders are already in the bt709
    // space (the cameras use it) but the encoder does not know it: the
    // colour information is then missing in the vui of the stream and in
    // the sdp, and the clients render the picture with the wrong colours.
    enum class vp_color_space {
        UNSPECIFIED = 0,
        BT709 = 1,
        BT470BG = 2,
        SMPTE170M = 3,
    };
    vp_color_space color_space = vp_color_space::BT709;

    // the colour range of the encoded stream (limited or full).
    bool full_range = false;
};

// ---------------------------------------------------------------------------
// encoder
// ---------------------------------------------------------------------------

// encodes bgr frames into an elementary video stream.
class vp_media_encoder {
public:
    vp_media_encoder();
    ~vp_media_encoder();

    vp_media_encoder(const vp_media_encoder&) = delete;
    vp_media_encoder& operator=(const vp_media_encoder&) = delete;

    // open the encoder.
    // returns false when the encoder is not available.
    bool open(vp_codec_type codec, int width, int height, int fps,
              const vp_encoder_config& config = vp_encoder_config());

    // close the encoder and release the resources.
    void close();

    // true when the encoder is ready.
    bool is_opened() const { return m_context != nullptr; }

    // encode one frame, the result is stored in the packet.
    // returns false when the frame could not be encoded.
    // the packet is only valid until the next call.
    bool encode(const cv::Mat& frame, vp_media_packet& packet);

    // the width of the encoded frames.
    int width() const { return m_width; }

    // the height of the encoded frames.
    int height() const { return m_height; }

    // the parameter sets produced by the encoder.
    // they are required to build the sdp of the published stream.
    void get_param_sets(vp_param_sets& sets) const;

    // the last error reported by the encoder, empty when everything is fine.
    const std::string& last_error() const { return m_last_error; }

private:
    AVFormatContext* m_format_context = nullptr;
    AVCodecContext* m_context = nullptr;
    AVFrame* m_frame = nullptr;
    AVPacket* m_packet = nullptr;
    SwsContext* m_scaler = nullptr;

    int m_width = 0;
    int m_height = 0;
    int m_fps = 25;
    vp_codec_type m_codec = vp_codec_type::unknown;

    // the annex-b buffer holding the encoded access unit.
    std::vector<uint8_t> m_annexb_buffer;

    // the last error reported by the encoder.
    std::string m_last_error;

    // the frame counter, used for the key frame decision.
    int64_t m_frame_index = 0;
};

// ---------------------------------------------------------------------------
// decoder
// ---------------------------------------------------------------------------

// decodes an elementary video stream (annex-b) into bgr frames.
//
// WHY IT EXISTS:
//
// the decoder of the board is the hardware one (vp_mpp_vdec_node), and
// the media sdk of the board is a build requirement.  the decoder of the
// host is the FALLBACK: it is what the build without the media sdk uses
// (the option VPSDK_WITH_MPP is OFF), and it is what the unit tests of
// the media layer exercise.
//
// it is the counterpart of the encoder above: the same library (the
// ffmpeg), the same annex-b format, and the same colour space.
class vp_media_decoder {
public:
    vp_media_decoder();
    ~vp_media_decoder();

    vp_media_decoder(const vp_media_decoder&) = delete;
    vp_media_decoder& operator=(const vp_media_decoder&) = delete;

    // open the decoder.
    //
    // the codec is the one of the stream: the decoder of the ffmpeg is
    // chosen from it.  the width and the height are the ones of the
    // stream: they are the geometry of the pictures that come out.
    //
    // returns false when the decoder is not available.
    bool open(vp_codec_type codec, int width, int height, int fps = 25);

    // close the decoder and release the resources.
    void close();

    // true when the decoder is ready.
    bool is_opened() const { return m_context != nullptr; }

    // decode one access unit (annex-b).
    //
    // the result is stored in the frame.  the frame is valid until the
    // next call.
    //
    // returns false when the access unit could not be decoded.  it is
    // NOT an error when the access unit is a parameter set (the decoder
    // consumes it and produces no picture): the return value is then
    // true and the frame is empty.
    bool decode(const vp_media_packet& packet, cv::Mat& frame);

    // the width of the decoded frames.
    int width() const { return m_width; }

    // the height of the decoded frames.
    int height() const { return m_height; }

    // the last error reported by the decoder, empty when everything is
    // fine.
    const std::string& last_error() const { return m_last_error; }

private:
    AVCodecContext* m_context = nullptr;
    AVFrame* m_frame = nullptr;
    AVPacket* m_packet = nullptr;
    SwsContext* m_scaler = nullptr;

    int m_width = 0;
    int m_height = 0;
    int m_fps = 25;
    vp_codec_type m_codec = vp_codec_type::unknown;

    // the picture that comes out of the decoder, converted to bgr.
    cv::Mat m_picture;

    // the last error reported by the decoder.
    std::string m_last_error;
};

} // namespace vp_media

#endif // VP_WITH_FFMPEG
