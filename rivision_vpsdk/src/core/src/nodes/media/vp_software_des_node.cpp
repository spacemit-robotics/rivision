#include "vp/nodes/media/vp_software_des_node.h"

#include <memory>

#include "vp/nodes/media/vp_rtsp_server.h"
#include "vp/utils/logger/vp_logger.h"

#ifdef VP_WITH_FFMPEG
#include "vp/nodes/media/vp_media_codec.h"
#endif

namespace vp_nodes {

    vp_software_des_node::vp_software_des_node(std::string node_name,
                                               int channel_index,
                                               std::string mount_path,
                                               int port,
                                               vp_software_des_config config):
        vp_rtsp_des_base_node(node_name, channel_index, std::move(mount_path), port),
        m_config(std::move(config)) {
    }

    vp_software_des_node::~vp_software_des_node() {
        deinitialized();
        stop_stream();
    }

    int vp_software_des_node::client_count() const {
        if (!m_server) {
            return 0;
        }
        return m_server->stream_stat(this->mount_path).active_clients;
    }

    // ---------------------------------------------------------------------
    // THE OPENING OF THE STREAM.
    // ---------------------------------------------------------------------
    bool vp_software_des_node::start_stream(int width, int height, int fps) {
#ifdef VP_WITH_FFMPEG
        if (width <= 0 || height <= 0) {
            return false;
        }

        // the encoder is opened first: a stream that is mounted and never
        // fed is worse than a stream that is not mounted at all.
        vp_media::vp_encoder_config encoder_config;
        encoder_config.bitrate_kbps = m_config.bitrate_kbps;
        encoder_config.gop_size = m_config.gop_size;
        encoder_config.threads = m_config.threads;
        encoder_config.preset = m_config.preset;
        encoder_config.encoder_name = m_config.codec == vp_media::vp_codec_type::h265
            ? "libx265" : "libx264";

        auto created = std::make_unique<vp_media::vp_media_encoder>();
        if (!created->open(m_config.codec, width, height, fps, encoder_config)) {
            m_last_error = created->last_error();
            return false;
        }
        m_encoder = std::move(created);

        // the server is acquired from the registry: several destination
        // nodes may publish on the same port.
        vp_media::vp_rtsp_server_config server_config;
        server_config.port = port;

        auto server = vp_media::vp_rtsp_server_registry::default_registry().acquire(server_config);
        if (!server) {
            m_last_error = "the rtsp server could not be acquired";
            return false;
        }

        if (!server->mount(this->mount_path, m_config.codec, width, height, fps)) {
            VP_ERROR(vp_utils::string_format("[%s] cannot mount the stream on %s",
                                              node_name.c_str(), this->mount_path.c_str()));
            vp_media::vp_rtsp_server_registry::default_registry().release(port, server);
            return false;
        }

        // the start is idempotent: it returns true when the server is
        // already running, so the concurrent callers are safe.
        if (!server->start()) {
            VP_ERROR(vp_utils::string_format("[%s] cannot start the rtsp server on port %d",
                                              node_name.c_str(), port));
            server->unmount(this->mount_path);
            vp_media::vp_rtsp_server_registry::default_registry().release(port, server);
            return false;
        }

        m_server = server;

        // the parameter sets of the encoder are needed by the sdp of the
        // stream: a client that joins later must be able to decode the
        // stream from its very first packet.
        auto* enc = static_cast<vp_media::vp_media_encoder*>(encoder());
        vp_media::vp_param_sets sets;
        enc->get_param_sets(sets);
        m_server->update_param_sets(this->mount_path, sets);

        VP_INFO(vp_utils::string_format(
            "[%s] the software rtsp stream is started, %dx%d@%d",
            node_name.c_str(), width, height, fps));
        return true;
#else
        // the build of the sdk has no ffmpeg: there is no software
        // encoder at all.
        (void)width;
        (void)height;
        (void)fps;
        m_last_error = "the build of the sdk has no software encoder "
                       "(the option VPSDK_WITH_FFMPEG is OFF)";
        return false;
#endif
    }

    // ---------------------------------------------------------------------
    // THE CLOSING OF THE STREAM.
    // ---------------------------------------------------------------------
    void vp_software_des_node::stop_stream() {
        if (m_server) {
            m_server->unmount(this->mount_path);
            vp_media::vp_rtsp_server_registry::default_registry().release(port, m_server);
            m_server = nullptr;
        }
        m_encoder.reset();
    }

    // ---------------------------------------------------------------------
    // THE ENCODING AND THE PUBLICATION OF THE PICTURE.
    // ---------------------------------------------------------------------
    bool vp_software_des_node::encode_and_publish(const cv::Mat& picture, int fps) {
#ifdef VP_WITH_FFMPEG
        if (!encoder()) {
            m_encode_failures++;
            return false;
        }

        auto* enc = static_cast<vp_media::vp_media_encoder*>(encoder());
        vp_media::vp_media_packet packet;
        if (!enc->encode(picture, packet)) {
            m_encode_failures++;
            m_last_error = enc->last_error();
            return false;
        }

        if (packet.empty()) {
            // the encoder buffers the picture: it is not an error, the
            // stream comes out with the next picture.
            return true;
        }

        // the parameter sets of the encoder are collected from the first
        // encoded stream: the sdp of the stream needs them.
        vp_media::vp_param_sets sets;
        enc->get_param_sets(sets);
        if (!sets.empty()) {
            m_server->update_param_sets(this->mount_path, sets);
        }

        m_server->write_packet(this->mount_path, packet);
        m_published_streams++;
        (void)fps;
        return true;
#else
        (void)picture;
        (void)fps;
        m_encode_failures++;
        return false;
#endif
    }
}
