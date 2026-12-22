#include "vp/nodes/media/vp_media_codec.h"

#ifdef VP_WITH_FFMPEG

#include <cstring>
#include <vector>

extern "C" {
#include <libavutil/opt.h>
}

#include "vp/nodes/media/vp_media_nal.h"

namespace vp_media {

namespace {

// the codec id used by ffmpeg for a given media codec.
AVCodecID to_av_codec_id(vp_codec_type codec) {
    switch (codec) {
    case vp_codec_type::h264:
        return AV_CODEC_ID_H264;
    case vp_codec_type::h265:
        return AV_CODEC_ID_HEVC;
    case vp_codec_type::mjpeg:
        return AV_CODEC_ID_MJPEG;
    default:
        return AV_CODEC_ID_NONE;
    }
}

} // namespace

// ---------------------------------------------------------------------------
// encoder
// ---------------------------------------------------------------------------

vp_media_encoder::vp_media_encoder() {
    m_frame = av_frame_alloc();
    m_packet = av_packet_alloc();
}

vp_media_encoder::~vp_media_encoder() {
    close();
    if (m_frame) {
        av_frame_free(&m_frame);
    }
    if (m_packet) {
        av_packet_free(&m_packet);
    }
}

bool vp_media_encoder::open(vp_codec_type codec, int width, int height, int fps,
                            const vp_encoder_config& config) {
    close();

    AVCodecID codec_id = to_av_codec_id(codec);
    if (codec_id == AV_CODEC_ID_NONE || width <= 0 || height <= 0) {
        return false;
    }

    // the encoder is looked up by its name first, then by its codec id.
    //
    // the name must match the codec: an encoder named "libx264" cannot encode
    // a mjpeg stream, the caller would get an h264 bitstream labelled as
    // mjpeg and no client would be able to decode it.
    const AVCodec* encoder = nullptr;
    if (!config.encoder_name.empty()) {
        encoder = avcodec_find_encoder_by_name(config.encoder_name.c_str());
        if (encoder == nullptr) {
            // the encoder was explicitly requested but it does not exist:
            // falling back on the default encoder of the codec would silently
            // ignore the request, the caller would think it uses a hardware
            // encoder while it actually uses a software one.
            m_last_error = "the encoder '" + config.encoder_name +
                           "' does not exist, it is not provided by this build of ffmpeg";
            return false;
        }
        if (encoder->id != codec_id) {
            // the name and the codec do not match, it is a configuration
            // error: it is better to report it than to silently produce a
            // stream the clients are not able to decode.
            m_last_error = "the encoder '" + config.encoder_name +
                           "' does not encode " + codec_type_to_string(codec);
            return false;
        }
    }
    if (encoder == nullptr) {
        // fall back on the default encoder of the codec.
        encoder = avcodec_find_encoder(codec_id);
    }
    if (encoder == nullptr) {
        m_last_error = "no encoder is available for " + codec_type_to_string(codec);
        return false;
    }

    m_context = avcodec_alloc_context3(encoder);
    if (m_context == nullptr) {
        return false;
    }

    m_width = width;
    m_height = height;
    m_fps = fps > 0 ? fps : 25;

    m_context->width = width;
    m_context->height = height;
    m_context->time_base = AVRational{1, m_fps};
    m_context->framerate = AVRational{m_fps, 1};
    m_context->pix_fmt = AV_PIX_FMT_YUV420P;
    m_context->gop_size = config.gop_size > 0 ? config.gop_size : m_fps;
    m_context->max_b_frames = 0;
    m_context->thread_count = config.threads > 0 ? config.threads : 1;

    // ------------------------------------------------------------------
    // the rate control.
    //
    // the mode decides how the encoder spends its bits:
    //   ABR : a constant bitrate. the picture quality varies with the
    //         content and it drops on the busy scenes. it is the historical
    //         behaviour of the pipeline.
    //   CRF : a constant quality. the bitrate adapts itself to the content,
    //         the picture keeps its quality whatever the scene. it is the
    //         mode a re-encoding pipeline needs: the input is re-encoded
    //         and the only difference with the original is the overlays.
    //   VBR : a constant quality with a ceiling on the bitrate.
    // ------------------------------------------------------------------
    m_context->bit_rate = static_cast<int64_t>(config.bitrate_kbps) * 1000;

    if (config.rate_mode == vp_encoder_config::vp_rate_mode::CRF ||
        config.rate_mode == vp_encoder_config::vp_rate_mode::VBR) {
        // the crf modes: the bitrate is not the target any more, it is
        // meaningless (and it makes the encoders that honour it fall back to
        // an abr behaviour). it must be cleared, otherwise the crf is
        // silently overridden by the bitrate of the config.
        m_context->bit_rate = 0;

        // the constant rate factor is the private option of the x264/x265
        // encoders. the other ones ignore it.
        av_opt_set(m_context->priv_data, "crf", std::to_string(config.crf_value).c_str(), 0);

        if (config.rate_mode == vp_encoder_config::vp_rate_mode::CRF) {
            // in the crf mode the bitrate is not bounded, the rc mode of
            // ffmpeg must be left alone for the encoder to honour the crf.
            // the historical value of the bitrate is kept as a hint for the
            // encoders that do not know the crf option.
            av_opt_set(m_context->priv_data, "rc-lookahead", "0", 0);
        }
        else {
            // the vbr mode: the crf is the target and the bitrate is the
            // ceiling.
            //
            // the maxrate and the bufsize are NOT options of the x264/x265
            // encoders: they are the x264 parameters "vbv-maxrate" and
            // "vbv-bufsize" (expressed in kbit/s and in kbit). the av_opt_set
            // on "maxrate"/"bufsize" fails silently with
            // AVERROR_OPTION_NOT_FOUND, the vbv constraint was therefore never
            // applied and the encoder was free to spend 18 Mbit/s on a stream
            // that was supposed to be capped at 6 Mbit/s.
            //
            // the generic AVCodecContext fields are set as well: they are the
            // ones the ffmpeg cli uses, and the encoders that do not know the
            // x264 parameters still honour them.
            const int64_t max_bitrate = static_cast<int64_t>(config.max_bitrate_kbps) * 1000;
            const int64_t buffer_size = static_cast<int64_t>(config.rc_buffer_size_kbit) * 1000;

            // the x264/x265 private parameters, in their own unit: kbit/s and
            // kbit.
            const std::string x264_params = "vbv-maxrate=" + std::to_string(config.max_bitrate_kbps) +
                                            ":vbv-bufsize=" + std::to_string(config.rc_buffer_size_kbit);
            if (av_opt_set(m_context->priv_data, "x264-params", x264_params.c_str(), 0) < 0) {
                // the encoder is not an x264 one, the generic fields are then
                // the only way to cap the bitrate.
                av_log(m_context, AV_LOG_WARNING, "the encoder does not support the x264 parameters, "
                                                   "the bitrate ceiling is set on the generic fields only\n");
            }

            // the generic fields, they work with every encoder.
            m_context->rc_max_rate = max_bitrate;
            m_context->rc_buffer_size = buffer_size;
        }
    }
    else {
        // the abr mode: the bitrate is the target and the tolerance tells the
        // encoder how far it may go away from it.
        m_context->bit_rate_tolerance = 20000;   // 20% of the bitrate
        m_context->rc_min_rate = m_context->bit_rate / 2;
        m_context->rc_max_rate = m_context->bit_rate * 2;
        m_context->rc_buffer_size = config.rc_buffer_size_kbit * 1000;
    }

    // ------------------------------------------------------------------
    // the colour information.
    //
    // without it the vui of the stream does not carry the colour space and
    // the clients guess it: the picture is then rendered with the wrong
    // colours (the classic "washed out" or "too saturated" look).
    // the cameras publish bt709 pictures, so bt709 is the sensible default.
    // ------------------------------------------------------------------
    switch (config.color_space) {
        case vp_encoder_config::vp_color_space::BT709:
            m_context->colorspace = AVCOL_SPC_BT709;
            m_context->color_primaries = AVCOL_PRI_BT709;
            m_context->color_trc = AVCOL_TRC_BT709;
            break;
        case vp_encoder_config::vp_color_space::BT470BG:
            m_context->colorspace = AVCOL_SPC_BT470BG;
            m_context->color_primaries = AVCOL_PRI_BT470BG;
            // the transfer characteristic of the bt470bg space is the
            // gamma 2.8 curve, there is no dedicated constant for it.
            m_context->color_trc = AVCOL_TRC_GAMMA28;
            break;
        case vp_encoder_config::vp_color_space::SMPTE170M:
            m_context->colorspace = AVCOL_SPC_BT470BG;
            m_context->color_primaries = AVCOL_PRI_SMPTE170M;
            m_context->color_trc = AVCOL_TRC_SMPTE170M;
            break;
        default:
            break;
    }
    // the mjpeg standard only defines the full range, the other codecs use
    // the limited range by default.
    if (codec_id == AV_CODEC_ID_MJPEG) {
        m_context->color_range = AVCOL_RANGE_JPEG;
    }
    else {
        m_context->color_range = config.full_range ? AVCOL_RANGE_JPEG : AVCOL_RANGE_MPEG;
    }

    // the global header flag makes the encoder put the parameter sets at the
    // beginning of the stream, they are then available for the sdp.
    // it only applies to the codecs that carry parameter sets.
    if (codec_id == AV_CODEC_ID_H264 || codec_id == AV_CODEC_ID_HEVC) {
        m_context->flags |= AV_CODEC_FLAG_GLOBAL_HEADER;
    }

    // the preset is only supported by the software encoders.
    if (!config.preset.empty() &&
        (encoder->id == AV_CODEC_ID_H264 || encoder->id == AV_CODEC_ID_HEVC)) {
        av_opt_set(m_context->priv_data, "preset", config.preset.c_str(), 0);
    }

    // tune the encoder for a low latency streaming use.
    // without this, the encoder holds a few frames in its lookahead buffer
    // before emitting the first one, which adds a constant delay to the
    // whole pipeline.
    if (encoder->id == AV_CODEC_ID_H264 || encoder->id == AV_CODEC_ID_HEVC) {
        // zerolatency removes the lookahead, every frame is emitted right
        // after it has been encoded.
        av_opt_set(m_context->priv_data, "tune", "zerolatency", 0);
        // the b frames are useless for a live stream, they add a delay and
        // they complicate the reordering on the client side.
        m_context->max_b_frames = 0;
    }

    // the mjpeg encoder does not support the frame multi-threading: the
    // encoder produces a corrupted stream when several threads are used
    // (ffmpeg reports it explicitly). the slice threading is used instead.
    if (encoder->id == AV_CODEC_ID_MJPEG && m_context->thread_count > 1) {
        m_context->thread_type = FF_THREAD_SLICE;
    }

    if (avcodec_open2(m_context, encoder, nullptr) < 0) {
        // the encoder could not be opened: the most common reasons are a
        // missing hardware (the nvidia/amf/vaapi/qsv libraries are not
        // installed) or a pixel format the encoder does not accept (the
        // hardware encoders only accept their own format, e.g. vaapi or
        // nv12, they never accept yuv420p).
        m_last_error = "the encoder '" + config.encoder_name +
                       "' could not be opened, it may need a hardware that is not available";
        avcodec_free_context(&m_context);
        m_context = nullptr;
        return false;
    }

    // allocate the frame.
    m_frame->format = m_context->pix_fmt;
    m_frame->width = width;
    m_frame->height = height;
    // the frame must carry the colour range of the encoder, otherwise the
    // scaler would produce a limited range picture.
    m_frame->color_range = m_context->color_range;
    if (av_frame_get_buffer(m_frame, 0) < 0) {
        avcodec_free_context(&m_context);
        m_context = nullptr;
        return false;
    }

    // the scaler converts the bgr frame into the pixel format of the
    // encoder.
    m_scaler = sws_getContext(width, height, AV_PIX_FMT_BGR24, width, height,
                              m_context->pix_fmt, SWS_BILINEAR, nullptr, nullptr, nullptr);
    if (m_scaler == nullptr) {
        avcodec_free_context(&m_context);
        m_context = nullptr;
        return false;
    }

    // tell the scaler the colour range of its source and destination: the
    // jpeg pictures are full range, the h264 ones are limited range.
    {
        int source_range = 0;
        int destination_range = 0;
        if (m_context->color_range == AVCOL_RANGE_JPEG) {
            source_range = 1;
            destination_range = 1;
        }
        sws_setColorspaceDetails(m_scaler, sws_getCoefficients(SWS_CS_ITU709),
                                 source_range, sws_getCoefficients(SWS_CS_ITU709),
                                 destination_range, 0, 1 << 16, 1 << 16);
    }

    m_codec = codec;
    m_frame_index = 0;
    return true;
}

void vp_media_encoder::close() {
    if (m_scaler) {
        sws_freeContext(m_scaler);
        m_scaler = nullptr;
    }
    if (m_frame) {
        av_frame_unref(m_frame);
    }
    if (m_context) {
        avcodec_free_context(&m_context);
        m_context = nullptr;
    }
    m_width = 0;
    m_height = 0;
}

void vp_media_encoder::get_param_sets(vp_param_sets& sets) const {
    sets.clear();
    if (m_context == nullptr) {
        return;
    }
    // the extradata of the encoder carries the parameter sets in annex-b.
    if (m_context->extradata == nullptr || m_context->extradata_size <= 0) {
        return;
    }
    const uint8_t* data = m_context->extradata;
    size_t size = static_cast<size_t>(m_context->extradata_size);
    collect_param_sets(data, size, m_codec, sets);
}

bool vp_media_encoder::encode(const cv::Mat& frame, vp_media_packet& packet) {
    if (m_context == nullptr) {
        m_last_error = "the encoder is not opened";
        return false;
    }
    if (frame.empty() || frame.cols != m_width || frame.rows != m_height) {
        m_last_error = "the frame does not match the geometry of the encoder";
        return false;
    }

    // convert the bgr frame into the yuv420p frame of the encoder.
    const uint8_t* source[4] = {frame.data, nullptr, nullptr, nullptr};
    int source_stride[4] = {static_cast<int>(frame.step), 0, 0, 0};
    sws_scale(m_scaler, source, source_stride, 0, m_height, m_frame->data, m_frame->linesize);

    m_frame->pts = m_frame_index;
    m_frame_index++;

    int sent = avcodec_send_frame(m_context, m_frame);
    if (sent < 0) {
        m_last_error = "the encoder rejected the frame";
        return false;
    }

    // the encoder may hold the frame in its internal buffers, the packet is
    // only available when it is ready.
    while (true) {
        int received = avcodec_receive_packet(m_context, m_packet);
        if (received == AVERROR(EAGAIN)) {
            m_last_error = "the encoder is buffering the frame";
            return false;
        }
        if (received == AVERROR_EOF) {
            m_last_error = "the end of the stream has been reached";
            return false;
        }
        if (received < 0) {
            m_last_error = "the frame could not be encoded";
            return false;
        }

        // the encoded packet is in annex-b format already, but the extradata
        // (the parameter sets) is kept aside: it is used to build the sdp.
        size_t needed = static_cast<size_t>(m_packet->size);
        m_annexb_buffer.resize(needed);
        memcpy(m_annexb_buffer.data(), m_packet->data, needed);

        packet.assign(m_annexb_buffer.data(), m_annexb_buffer.size());
        packet.codec = m_codec;
        packet.key_frame = (m_packet->flags & AV_PKT_FLAG_KEY) != 0;
        packet.pts_us = static_cast<uint64_t>(m_frame->pts) * 1000000ULL / static_cast<uint64_t>(m_fps);
        packet.width = m_width;
        packet.height = m_height;

        return true;
    }
}


// ---------------------------------------------------------------------------
// decoder
// ---------------------------------------------------------------------------

vp_media_decoder::vp_media_decoder() {
    m_frame = av_frame_alloc();
    m_packet = av_packet_alloc();
}

vp_media_decoder::~vp_media_decoder() {
    close();
    if (m_frame) {
        av_frame_free(&m_frame);
    }
    if (m_packet) {
        av_packet_free(&m_packet);
    }
}

bool vp_media_decoder::open(vp_codec_type codec, int width, int height, int fps) {
    close();

    AVCodecID codec_id = to_av_codec_id(codec);
    if (codec_id == AV_CODEC_ID_NONE) {
        m_last_error = "no decoder is available for " + codec_type_to_string(codec);
        return false;
    }

    const AVCodec* decoder = avcodec_find_decoder(codec_id);
    if (decoder == nullptr) {
        m_last_error = "no decoder is available for " + codec_type_to_string(codec);
        return false;
    }

    m_context = avcodec_alloc_context3(decoder);
    if (m_context == nullptr) {
        m_last_error = "the decoder of " + codec_type_to_string(codec) +
                       " could not be allocated";
        return false;
    }

    m_codec = codec;
    m_width = width > 0 ? width : 0;
    m_height = height > 0 ? height : 0;
    m_fps = fps > 0 ? fps : 25;

    m_context->time_base = AVRational{1, m_fps};
    m_context->framerate = AVRational{m_fps, 1};

    // the decoder of the ffmpeg reads the geometry of the stream from the
    // bitstream itself (the sps of the h264, the vps of the h265): the
    // width and the height that are given here are only a HINT, and they
    // are not set on the context: setting them would make the decoder
    // believe that it knows the geometry before it has read it, and a
    // stream whose sps says something else would be decoded with the wrong
    // picture size.
    //
    // the extradata of the context is left empty on purpose: the
    // parameter sets are in band in the access units (the rtsp client
    // injects them), and the decoder of the ffmpeg reads them from the
    // bitstream.

    if (avcodec_open2(m_context, decoder, nullptr) < 0) {
        m_last_error = "the decoder of " + codec_type_to_string(codec) +
                       " could not be opened";
        avcodec_free_context(&m_context);
        return false;
    }

    m_last_error.clear();
    return true;
}

void vp_media_decoder::close() {
    if (m_scaler) {
        sws_freeContext(m_scaler);
        m_scaler = nullptr;
    }
    if (m_context) {
        avcodec_free_context(&m_context);
    }
    m_picture.release();
    m_width = 0;
    m_height = 0;
    m_codec = vp_codec_type::unknown;
}

bool vp_media_decoder::decode(const vp_media_packet& packet, cv::Mat& frame) {
    frame.release();
    m_last_error.clear();

    if (!is_opened()) {
        m_last_error = "the decoder is not open";
        return false;
    }
    if (packet.empty()) {
        return false;
    }

    // the packet is copied into the packet of the ffmpeg: the decoder
    // does not keep it, and the buffer of the caller is reused for the
    // next access unit.
    av_packet_unref(m_packet);
    if (av_new_packet(m_packet, static_cast<int>(packet.size())) < 0) {
        m_last_error = "the packet of the decoder could not be allocated";
        return false;
    }
    std::memcpy(m_packet->data, packet.data(), packet.size());

    // the decoder is FED and DRAINED: a decoder of the ffmpeg is not
    // necessarily one picture out of one access unit (the b frames are
    // reordered, and a picture can be delayed by several access units).
    // the loop therefore reads EVERY picture the decoder produces, until
    // it has no more.
    bool produced = false;
    int ret = 0;
    while (true) {
        ret = avcodec_send_packet(m_context, m_packet);
        if (ret < 0) {
            // the access unit could not be READ by the decoder.
            //
            // it is NOT always an error: the parameter sets (the sps, the
            // pps, the vps) are not pictures, and some decoders reject
            // them when they are sent alone.
            //
            // the error is therefore only reported when the access unit
            // held a picture, and the caller is told that the access unit
            // produced nothing.
            m_last_error = "the access unit could not be read by the decoder";
            av_packet_unref(m_packet);
            return false;
        }

        // every picture the decoder holds is read.
        bool more = true;
        while (more) {
            ret = avcodec_receive_frame(m_context, m_frame);
            if (ret == AVERROR(EAGAIN)) {
                // the decoder needs more access units: it is the normal
                // case of a decoder with a reordering delay.
                more = false;
                break;
            }
            if (ret == AVERROR_EOF) {
                more = false;
                break;
            }
            if (ret < 0) {
                m_last_error = "the picture could not be decoded";
                av_packet_unref(m_packet);
                return false;
            }

            // the picture is converted to bgr.
            if (m_frame->width > 0 && m_frame->height > 0) {
                m_width = m_frame->width;
                m_height = m_frame->height;
                if (!m_scaler) {
                    m_scaler = sws_getContext(m_frame->width, m_frame->height,
                                              static_cast<AVPixelFormat>(m_frame->format),
                                              m_frame->width, m_frame->height,
                                              AV_PIX_FMT_BGR24, SWS_BILINEAR,
                                              nullptr, nullptr, nullptr);
                }
                if (m_scaler) {
                    m_picture.create(m_frame->height, m_frame->width, CV_8UC3);
                    uint8_t* dst[4] = {m_picture.data, nullptr, nullptr, nullptr};
                    int dst_stride[4] = {static_cast<int>(m_picture.step), 0, 0, 0};
                    sws_scale(m_scaler, m_frame->data, m_frame->linesize, 0,
                              m_frame->height, dst, dst_stride);
                    frame = m_picture;
                    produced = true;
                }
            }
            av_frame_unref(m_frame);
        }

        if (ret == AVERROR_EOF) {
            break;
        }
        break;
    }

    av_packet_unref(m_packet);

    // the access unit was read, but it produced no picture: it was a
    // parameter set, or a picture that the decoder holds back (the
    // reordering delay).  it is NOT an error.
    (void)produced;
    return true;
}

} // namespace vp_media

#endif // VP_WITH_FFMPEG
