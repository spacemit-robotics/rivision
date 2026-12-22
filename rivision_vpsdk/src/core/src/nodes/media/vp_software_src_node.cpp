#include "vp/nodes/media/vp_software_src_node.h"

#include <chrono>
#include <thread>

#include "vp/utils/logger/vp_logger.h"

#ifdef VP_WITH_FFMPEG
#include "vp/nodes/media/vp_media_codec.h"
#endif

namespace vp_nodes {

    vp_software_src_node::vp_software_src_node(std::string node_name,
                                               int channel_index,
                                               const std::string& rtsp_url,
                                               float resize_ratio,
                                               vp_software_src_config config):
        vp_src_node(node_name, channel_index, resize_ratio),
        m_rtsp_url(rtsp_url),
        m_config(std::move(config)) {
        assert(!rtsp_url.empty());
    }

    vp_software_src_node::~vp_software_src_node() {
        deinitialized();
    }

    vp_software_src_stat vp_software_src_node::stat() const {
        vp_software_src_stat result;
        result.published_frames = m_published_frames;
        result.decoder_errors = m_decoder_errors;
        result.reconnections = m_reconnections;
        result.broken_reference_drops = m_broken_reference_drops;
        result.decoder_key_frame_resyncs = m_key_frame_resyncs;
        return result;
    }

    std::string vp_software_src_node::last_error() const {
        return m_last_error;
    }

    // ---------------------------------------------------------------------
    // THE LOOP OF THE SOURCE.
    // ---------------------------------------------------------------------
    //
    // it is the same shape as the loop of the hardware source:
    //
    //   1. open the stream,
    //   2. read the access units,
    //   3. decode them,
    //   4. publish the pictures.
    //
    // the difference is that the pictures live in the memory of the HOST
    // (the decoder of the ffmpeg writes them in a buffer of the process),
    // and that they are therefore COPIED into the meta of the frame.
    // ---------------------------------------------------------------------
    void vp_software_src_node::handle_run() {
        vp_media::vp_rtsp_client_config client_config;
        client_config.prefer_tcp = m_config.prefer_tcp;
        client_config.connect_timeout_ms = m_config.connect_timeout_ms;
        client_config.read_timeout_ms = m_config.read_timeout_ms;
        client_config.keepalive_interval_ms = m_config.keepalive_interval_ms;
        m_client.set_config(client_config);

        vp_media::vp_media_packet packet;
#ifdef VP_WITH_FFMPEG
        vp_media::vp_media_decoder decoder;
#endif

        while (alive) {
            gate.knock();

            // ----------------------------------------------------------------
            // 1. the connection.
            // ----------------------------------------------------------------
            if (!m_client.is_open()) {
                if (!m_client.open(m_rtsp_url)) {
                    m_last_error = m_client.last_error();
                    VP_WARN(vp_utils::string_format(
                        "[%s] the connection to the stream failed: %s, retrying...",
                        node_name.c_str(), m_last_error.c_str()));
                    continue;
                }

                m_reconnections++;

                // the information of the stream comes from the negotiation
                // of the rtsp: the codec, the geometry and the frame rate.
                const auto& info = m_client.stream_info();
                m_codec = info.codec;
                m_width = info.width;
                m_height = info.height;
                m_fps = info.fps > 0 ? info.fps : 25;

                if (m_codec == vp_media::vp_codec_type::unknown) {
                    m_last_error = "the codec of the stream is unknown";
                    VP_WARN(vp_utils::string_format(
                        "[%s] the codec of the stream is unknown, retrying...",
                        node_name.c_str()));
                    m_client.close();
                    continue;
                }

#ifdef VP_WITH_FFMPEG
                // the decoder is opened with the codec of the stream.
                //
                // the geometry is NOT given to the decoder: the decoder of
                // the ffmpeg reads it from the bitstream (the sps), and a
                // geometry that is imposed would make it decode the
                // pictures with the wrong size.
                if (!decoder.open(m_codec, m_width, m_height, m_fps)) {
                    m_last_error = decoder.last_error();
                    VP_WARN(vp_utils::string_format(
                        "[%s] the software decoder could not be opened: %s, retrying...",
                        node_name.c_str(), m_last_error.c_str()));
                    m_client.close();
                    continue;
                }
#else
                // the build of the sdk has no ffmpeg: there is no software
                // decoder at all, and the source cannot publish a picture.
                VP_WARN(vp_utils::string_format(
                    "[%s] the build of the sdk has no software decoder "
                    "(the option VPSDK_WITH_FFMPEG is OFF), the source is closed",
                    node_name.c_str()));
                m_client.close();
                continue;
#endif

                // the description of the stream is announced to the
                // pipeline, once.
                if (!m_stream_info_sent) {
                    vp_stream_info stream_info;
                    stream_info.channel_index = channel_index;
                    stream_info.original_fps = m_fps;
                    stream_info.original_width = m_width;
                    stream_info.original_height = m_height;
                    stream_info.uri = m_rtsp_url;
                    publish_stream_info(stream_info);
                    m_stream_info_sent = true;
                }
            }

            // ----------------------------------------------------------------
            // 2. the reading of the access unit.
            // ----------------------------------------------------------------
            //
            // the semantics of the hardware source are reproduced here: when
            // the reference chain is broken, the access unit is dropped and
            // the stream waits for the NEXT KEY FRAME, because the key
            // frame is self contained and it resets the chain of the
            // references by itself.
            bool read_ok = false;
            if (m_resync_pending) {
                read_ok = m_client.read_key_packet(packet);
                if (read_ok) {
                    m_resync_pending = false;
                }
            }
            else {
                read_ok = m_client.read_packet(packet);
            }

            if (!read_ok) {
                m_last_error = m_client.last_error();
                VP_WARN(vp_utils::string_format(
                    "[%s] the read of the stream failed: %s, reconnecting...",
                    node_name.c_str(), m_last_error.c_str()));
                m_client.close();
#ifdef VP_WITH_FFMPEG
                decoder.close();
#endif
                m_stream_info_sent = false;
                continue;
            }

            // an access unit whose reference chain is broken (a rtp packet
            // was lost in the middle of it) is dropped: the decoder would
            // recreate the macroblock mosaics.
            if (packet.broken_reference) {
                m_broken_reference_drops++;
                if (!m_resync_pending) {
                    m_resync_pending = true;
                    m_key_frame_resyncs++;
                    VP_WARN(vp_utils::string_format(
                        "[%s] the decoder waits for the next key frame (a rtp "
                        "packet was missing): the access unit was dropped, and "
                        "the stream restarts on the next key frame",
                        node_name.c_str()));
                }
                continue;
            }

#ifdef VP_WITH_FFMPEG
            // ----------------------------------------------------------------
            // 3. the decoding.
            // ----------------------------------------------------------------
            cv::Mat picture;
            if (!decoder.decode(packet, picture)) {
                m_decoder_errors++;
                m_last_error = decoder.last_error();
                // a broken access unit is not fatal: the stream continues,
                // and the next key frame rebuilds the reference chain.
                continue;
            }

            if (picture.empty()) {
                // the access unit was a parameter set: it produced no
                // picture, and it is not an error.
                continue;
            }

            // ----------------------------------------------------------------
            // 4. the publication of the picture.
            // ----------------------------------------------------------------
            int video_width = m_width;
            int video_height = m_height;
            auto meta = build_frame_meta(picture, m_fps, video_width, video_height);
            push_meta(meta);
            m_published_frames++;
#else
            // the build of the sdk has no ffmpeg: the access units are
            // read but they are not decoded.
            (void)packet;
#endif
        }

        m_client.close();
#ifdef VP_WITH_FFMPEG
        decoder.close();
#endif
    }
}
