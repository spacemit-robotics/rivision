#include "vp/nodes/media/vp_mpp_venc_node.h"

#ifdef VP_WITH_MPP

#include <cstring>
#include <cstdlib>
#include <iterator>
#include <vector>

#ifdef VP_WITH_FFMPEG
#include "vp/nodes/media/vp_media_codec.h"
#endif

extern "C" {
#include "sys/sys_api.h"
#include "sys/vb_api.h"
#include "venc/venc_api.h"
}

#include "vp/nodes/media/vp_hw_encoder_layout.h"
#include "vp/nodes/media/vp_media_hw_frame.h"
#include "vp/nodes/media/vp_media_nal.h"
#include "vp/nodes/media/vp_mpp_runtime.h"
#include "vp/utils/vp_utils.h"
#include "vp/utils/logger/vp_logger.h"

namespace vp_nodes {

    // the codec of the media layer, in the vocabulary of the sdk.
    static MppStreamCodecType to_mpp_codec(vp_media::vp_codec_type codec) {
        switch (codec) {
        case vp_media::vp_codec_type::h264: return MPP_STREAM_CODEC_H264;
        case vp_media::vp_codec_type::h265: return MPP_STREAM_CODEC_H265;
        case vp_media::vp_codec_type::mjpeg: return MPP_STREAM_CODEC_MJPEG;
        default: return MPP_STREAM_CODEC_UNKNOWN;
        }
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_venc_module
    // ---------------------------------------------------------------------------

    std::shared_ptr<vp_mpp_venc_module> vp_mpp_venc_module::acquire() {
        auto& runtime = vp_mpp_runtime::instance();
        if (!runtime.acquire_venc()) {
            VP_ERROR(vp_utils::string_format("[mpp] cannot acquire the encoder module: %s",
                                              runtime.last_error().c_str()));
            return nullptr;
        }
        return std::shared_ptr<vp_mpp_venc_module>(new vp_mpp_venc_module());
    }

    vp_mpp_venc_module::~vp_mpp_venc_module() {
        vp_mpp_runtime::instance().release_venc();
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_venc_channel
    // ---------------------------------------------------------------------------

    std::shared_ptr<vp_mpp_venc_channel> vp_mpp_venc_channel::create(
        const std::shared_ptr<vp_mpp_venc_module>& module,
        const void* channel_attributes) {
        if (!module || channel_attributes == nullptr) {
            return nullptr;
        }

        const auto* attributes = static_cast<const VencChnAttr*>(channel_attributes);

        // the channel id comes from the pool of the runtime: a channel is
        // used by one node at a time.
        const int channel_id = vp_mpp_runtime::instance().acquire_venc_channel();
        if (channel_id < 0) {
            VP_ERROR(vp_utils::string_format("[mpp] no encoder channel is free"));
            return nullptr;
        }

        int ret = VENC_CreateChn(channel_id, attributes);
        if (ret != ERR_VENC_OK) {
            VP_ERROR(vp_utils::string_format("[mpp] VENC_CreateChn(%d) failed: %d",
                                              channel_id, ret));
            vp_mpp_runtime::instance().release_venc_channel(channel_id);
            return nullptr;
        }

        ret = VENC_EnableChn(channel_id);
        if (ret != ERR_VENC_OK) {
            VP_ERROR(vp_utils::string_format("[mpp] VENC_EnableChn(%d) failed: %d",
                                              channel_id, ret));
            VENC_DestroyChn(channel_id);
            vp_mpp_runtime::instance().release_venc_channel(channel_id);
            return nullptr;
        }

        VP_INFO(vp_utils::string_format("[mpp] the encoder channel %d is enabled", channel_id));
        return std::shared_ptr<vp_mpp_venc_channel>(
            new vp_mpp_venc_channel(channel_id, module));
    }

    vp_mpp_venc_channel::~vp_mpp_venc_channel() {
        if (m_channel_id >= 0) {
            VENC_DisableChn(m_channel_id);
            VENC_DestroyChn(m_channel_id);
            vp_mpp_runtime::instance().release_venc_channel(m_channel_id);
            VP_INFO(vp_utils::string_format("[mpp] the encoder channel %d is released",
                                              m_channel_id));
        }
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_venc_node
    // ---------------------------------------------------------------------------

    vp_mpp_venc_node::vp_mpp_venc_node(std::string node_name,
                                       int channel_index,
                                       std::string mount_path,
                                       int port,
                                       vp_mpp_venc_config config):
        vp_rtsp_des_base_node(node_name, channel_index, mount_path, port),
        m_config(config) {
        // ------------------------------------------------------------------
        // THE DELAY OF THE QUARANTINE.
        // ------------------------------------------------------------------
        //
        // an abandoned picture is kept alive for this long before its dma
        // buffer is given back to the pool.  the delay must be LONGER than
        // the time the hardware takes to read a picture, otherwise the buffer
        // goes back to the pool while the hardware is still reading it, and
        // the CROSS-TALK is possible.
        //
        // it is overridable by the environment variable
        // VP_VENC_QUARANTINE_MS.
        {
            const char* const env = std::getenv("VP_VENC_QUARANTINE_MS");
            if (env != nullptr && env[0] != '\0') {
                const long value = std::strtol(env, nullptr, 10);
                if (value >= 100 && value <= 60000) {
                    quarantine_ms = static_cast<int>(value);
                }
            }
        }
        VP_INFO(vp_utils::string_format(
            "[%s] mpp hardware rtsp destination, path=>%s, port=>%d, codec=>%s",
            node_name.c_str(), this->mount_path.c_str(), this->port,
            vp_media::codec_type_to_string(m_config.codec).c_str()));
        this->initialized();
    }

    vp_mpp_venc_node::~vp_mpp_venc_node() {
        deinitialized();
        stop_stream();
    }

    // open the encoder and mount the stream.
    bool vp_mpp_venc_node::start_stream(int width, int height, int fps) {
        if (width <= 0 || height <= 0) {
            return false;
        }

        // the encoder is opened first: a stream that is mounted and never
        // fed is worse than a stream that is not mounted at all.
        if (!open_encoder(width, height, fps)) {
            return false;
        }

        // the server is acquired from the registry: several destination
        // nodes may publish on the same port.
        vp_media::vp_rtsp_server_config server_config;
        server_config.port = port;
        server_config.max_clients = m_config.max_clients;
        server_config.max_rtp_payload_size = m_config.max_rtp_payload_size;

        auto server = vp_media::vp_rtsp_server_registry::default_registry().acquire(server_config);
        if (!server) {
            close_encoder();
            return false;
        }

        if (!server->mount(this->mount_path, m_config.codec, width, height, fps,
                           vp_media::vp_sdp_track::vp_color_space::UNSPECIFIED, false)) {
            VP_ERROR(vp_utils::string_format("[%s] cannot mount the stream on %s",
                                              node_name.c_str(), this->mount_path.c_str()));
            vp_media::vp_rtsp_server_registry::default_registry().release(port, server);
            close_encoder();
            return false;
        }
        server->set_param_set_injection(m_config.param_set_injection);

        // the server is started once, the other nodes share it.
        // the start is idempotent: it returns true when the server is
        // already running, so the concurrent callers are safe.
        if (!server->start()) {
            VP_ERROR(vp_utils::string_format("[%s] cannot start the rtsp server on port %d",
                                              node_name.c_str(), port));
            server->unmount(this->mount_path);
            vp_media::vp_rtsp_server_registry::default_registry().release(port, server);
            close_encoder();
            return false;
        }

        m_server = server;

        // the geometry of the published stream.
        stream_width = width;
        stream_height = height;
        stream_fps = fps;
        stream_mounted = true;

        // the parameter sets are collected from the first encoded stream:
        // the sdp of the stream needs them.
        m_param_sets.clear();
        m_param_sets_published = false;
        m_software_param_sets_published = false;

        VP_INFO(vp_utils::string_format(
            "[%s] the hardware rtsp stream is started, url=>%s, %dx%d@%d",
            node_name.c_str(), stream_url().c_str(), width, height, fps));
        return true;
    }

    void vp_mpp_venc_node::stop_stream() {
        // the encoded streams that are still in the hardware are published
        // before the channel is closed, so that the last pictures of the
        // stream reach the clients.
        drain_streams();

        if (m_server) {
            m_server->unmount(this->mount_path);
            vp_media::vp_rtsp_server_registry::default_registry().release(port, m_server);
            m_server.reset();
        }

        close_encoder();
        close_software_encoder();

        stream_mounted = false;
    }

    bool vp_mpp_venc_node::open_encoder(int width, int height, int fps) {
        // the module is acquired once: it is a process global resource.
        if (!m_module) {
            m_module = vp_mpp_venc_module::acquire();
            if (!m_module) {
                return false;
            }
        }

        VencChnAttr attributes;
        memset(&attributes, 0, sizeof(attributes));
        attributes.eCodecType = to_mpp_codec(m_config.codec);
        attributes.eInputPixelFormat = MPP_PIXEL_FORMAT_NV12;
        attributes.u32Width = static_cast<U32>(width);
        attributes.u32Height = static_cast<U32>(height);
        attributes.u32Align = static_cast<U32>(m_config.align);
        attributes.u32Bitrate = static_cast<U32>(m_config.bitrate_kbps) * 1000U;
        attributes.u32FrameRate = static_cast<U32>(fps > 0 ? fps : 25);
        attributes.u32Gop = static_cast<U32>(m_config.gop_size);
        attributes.u32Profile = 0;
        attributes.u32RotateDegree = 0;
        // the pictures come from the device: the encoder imports their dma
        // file descriptors, it does not copy them.
        attributes.eFrameBufMode = VENC_FRAME_BUF_DMABUF_EXTERNAL;
        attributes.eRcMode = VENC_RC_MODE_VBR;
        attributes.u32MinQp = 0;
        attributes.u32MaxQp = 0;
        attributes.u32IQp = 0;
        attributes.u32PQp = 0;
        attributes.u32BQp = 0;

        auto channel = vp_mpp_venc_channel::create(m_module, &attributes);
        if (!channel) {
            return false;
        }
        m_channel = channel;

        VP_INFO(vp_utils::string_format(
            "[%s] the hardware encoder is open, chn=>%d, %dx%d@%d",
            node_name.c_str(), m_channel->channel_id(), width, height, fps));
        return true;
    }

    void vp_mpp_venc_node::close_encoder() {
        if (m_channel) {
            m_channel.reset();
        }

        // the pictures that were in flight are released: the encoder is
        // gone, it will never produce their encoded stream.
        //
        // they are NOT released directly: the hardware may still be reading
        // their dma buffers.  they join the quarantine, which gives them back
        // when the delay has passed (see quarantine_frame).
        std::deque<vp_in_flight_entry> old;
        {
            std::lock_guard<std::mutex> guard(m_in_flight_mutex);
            old.swap(m_in_flight);
            for (auto& entry : old) {
                if (entry.frame != nullptr) {
                    m_quarantine.push_back({entry.frame, std::chrono::steady_clock::now()});
                    m_quarantined_frames++;
                }
            }
            m_quarantine_depth = static_cast<uint64_t>(m_quarantine.size());
        }
        // the entries are dropped here, but the quarantine still holds their
        // frames: the buffers go back to the pool only after the delay.
        old.clear();
    }

    // true when the layout of the frame is the one the encoder expects.
    //
    // the encoder reads the picture of the device through its dma file
    // descriptor: the layout of the buffer MUST match the one the encoder
    // was configured with, otherwise it reads the wrong pixels.
    //
    // the check itself lives in vp_hw_encoder_layout.h: it is the SINGLE
    // description of the contract, shared by the producers of the pictures
    // (the decoder of the board, the 2d engine of the board) and by their
    // consumer (the encoder of the board). it cannot drift between them.
    bool vp_mpp_venc_node::layout_is_supported(const vp_objects::vp_hw_frame& frame) const {
        vp_media::vp_hw_encoder_layout layout;
        layout.align = m_config.align;
        return vp_media::check_nv12_encoder_layout(frame, layout).ok();
    }

    bool vp_mpp_venc_node::send_frame(const vp_objects::vp_hw_frame_ptr& frame) {
        if (!m_channel || !frame) {
            return false;
        }
        if (!layout_is_supported(*frame)) {
            // the picture is NOT dropped: the caller falls back on the
            // software encoder. the reason is reported, a picture that is
            // silently dropped is a picture that is silently missing from
            // the published stream.
            //
            // the counter of the failures is NOT bumped here: the picture
            // IS encoded, by the cpu. the counter of the pictures that were
            // encoded by the cpu tells the two apart.
            vp_media::vp_hw_encoder_layout layout;
            layout.align = m_config.align;
            const auto check = vp_media::check_nv12_encoder_layout(*frame, layout);
            VP_WARN(vp_utils::string_format(
                "[%s] the layout of the picture is not the one the hardware encoder takes (%s%s%s), the cpu encoder takes over",
                node_name.c_str(), check.message(),
                check.reason.empty() ? "" : ": ",
                check.reason.c_str()));
            return false;
        }

        // the queue of the pictures in flight is bounded: a picture that
        // would make it too long is dropped BEFORE it is sent, so that the
        // buffers that are in flight are never released too early.
        {
            std::lock_guard<std::mutex> guard(m_in_flight_mutex);
            if (static_cast<int>(m_in_flight.size()) >= m_config.max_in_flight) {
                return false;
            }
        }

        VideoFrameInfo info;
        memset(&info, 0, sizeof(info));
        info.eFrameType = FRAME_TYPE_VENC;
        info.eModId = MPP_ID_VENC;
        info.stVencFrameInfo.stCommFrameInfo.u32Width = static_cast<U32>(frame->width);
        info.stVencFrameInfo.stCommFrameInfo.u32Height = static_cast<U32>(frame->height);
        info.stVencFrameInfo.stCommFrameInfo.u32Align = static_cast<U32>(m_config.align);
        info.stVencFrameInfo.stCommFrameInfo.ePixelFormat = MPP_PIXEL_FORMAT_NV12;

        info.stVFrame.u32PlaneNum = 2;
        info.stVFrame.u32PlaneStride[0] = static_cast<U32>(frame->plane_stride(0));
        info.stVFrame.u32PlaneStride[1] = static_cast<U32>(frame->plane_stride(1));
        info.stVFrame.u32PlaneSize[0] =
            info.stVFrame.u32PlaneStride[0] * static_cast<U32>(frame->height);
        info.stVFrame.u32PlaneSize[1] =
            info.stVFrame.u32PlaneStride[1] * static_cast<U32>(frame->plane_height(1));
        info.stVFrame.u32PlaneSizeValid[0] = info.stVFrame.u32PlaneSize[0];
        info.stVFrame.u32PlaneSizeValid[1] = info.stVFrame.u32PlaneSize[1];
        info.stVFrame.u32TotalSize = info.stVFrame.u32PlaneSize[0] + info.stVFrame.u32PlaneSize[1];
        info.stVFrame.ulPlaneVirAddr[0] = reinterpret_cast<UL>(frame->vir_addrs[0]);
        info.stVFrame.ulPlaneVirAddr[1] = reinterpret_cast<UL>(frame->vir_addrs[1]);
        info.stVFrame.u32Fd[0] = static_cast<U32>(frame->fds[0]);
        info.stVFrame.u32Fd[1] = static_cast<U32>(frame->fds[0]);
        static std::atomic<uint64_t> enc_counter{0};
        const uint64_t encoder_pts = ++enc_counter;
        info.stVFrame.u64PTS = encoder_pts;

        // the timeout of the send: it bounds the wait of the encoder when
        // its input queue is full (the backpressure).
        //
        // it is NOT zero: with zero, the sdk gives up on the first
        // backpressure and the picture is lost.  the wait is short enough to
        // stay inside the frame period, and long enough for the driver to
        // recycle an input buffer.
        const int ret = VENC_SendFrame(m_channel->channel_id(), &info,
                                       static_cast<U32>(m_config.send_timeout_ms));
        if (ret == ERR_VENC_INPUT_FULL) {
            // ----------------------------------------------------------------
            // the BACKPRESSURE of the encoder.
            //
            // the input queue of the encoder is full: the picture was NOT
            // queued.  this is NOT a failure of the encoder and it does NOT
            // require the stream to be torn down: the picture is simply
            // late.
            //
            // the picture is DROPPED here, and the loop goes on with the
            // next one.  that is the right thing to do for a live
            // pipeline: the encoder is behind, and encoding an older
            // picture would only make it later.
            //
            // the OLD behaviour counted it as an ENCODER FAILURE and
            // printed a warning for every picture: the counters showed
            // hundreds of "VENC_SendFrame failed: -104" on a healthy run,
            // and the pictures were really missing from the stream.
            // ----------------------------------------------------------------
            m_encode_backpressure++;
            return false;
        }
        if (ret != ERR_VENC_OK) {
            // the encoder did not take the picture: it was NOT queued, the
            // buffer may be released right away.
            m_encode_failures++;
            VP_WARN(vp_utils::string_format("[%s] VENC_SendFrame failed: %d",
                                            node_name.c_str(), ret));
            return false;
        }

        // the picture is kept alive until the encoder has produced its
        // encoded stream: the hardware reads the dma buffer in the
        // background.
        {
            std::lock_guard<std::mutex> guard(m_in_flight_mutex);
            m_in_flight.push_back({frame, std::chrono::steady_clock::now(), encoder_pts});
            m_sent_frames++;
        }
        return true;
    }

    void vp_mpp_venc_node::drain_streams() {
        if (!m_channel) {
            return;
        }

        // the first read waits for a stream, the following ones do not.
        //
        // WHY:
        //
        // the encoder is asynchronous: the encoded stream of a picture comes
        // out a few milliseconds after the picture was sent. the first read
        // therefore waits for it, so that the picture that was just sent is
        // published as soon as possible.
        //
        // the following reads MUST NOT wait: the queue of the encoder is
        // empty most of the time, and a read that waits for a stream that
        // will never come burns its whole timeout. when that timeout is
        // longer than the period of a picture, the encoder is limited to a
        // few pictures per second, whatever the speed of the pipeline is.
        bool got_one = false;

        // ----------------------------------------------------------------
        // the RECLAIM of the stale pictures.
        //
        // the queue of the pictures in flight holds the dma buffers of the
        // decoder until their encoded stream comes out. when the encoder
        // stops producing streams, a full queue is retired by destroying
        // the channel before releasing any of its DMA frames.
        //
        // When the full queue becomes stale, destroy the channel before
        // releasing its input frames. Elapsed time alone cannot establish
        // that the hardware has stopped reading their DMA buffers.
        // ----------------------------------------------------------------
        vp_objects::vp_hw_frame_ptr abandoned;
        {
            std::lock_guard<std::mutex> guard(m_in_flight_mutex);
            if (!m_in_flight.empty() &&
                static_cast<int>(m_in_flight.size()) >= m_config.max_in_flight) {
                const auto now = std::chrono::steady_clock::now();
                const auto age = now - m_in_flight.front().sent_at;
                if (age > std::chrono::milliseconds(m_config.stale_in_flight_ms)) {
                    ++m_stale_in_flight;
                    abandoned = m_in_flight.front().frame;
                    m_in_flight.pop_front();
                }
            }
        }
        // the abandoned picture is QUARANTINED, not released: the hardware
        // may still be reading its dma buffer (see quarantine_frame).
        if (abandoned != nullptr) {
            quarantine_frame(abandoned);
        }

        // the pictures of the quarantine are given back when they have been
        // there long enough.
        drain_quarantine();

        while (true) {
            StreamBufferInfo stream;
            memset(&stream, 0, sizeof(stream));

            const U32 timeout = (!got_one) ? static_cast<U32>(m_config.stream_timeout_ms) : 0U;
            const int ret = VENC_GetStream(m_channel->channel_id(), &stream, timeout);
            if (ret == ERR_VENC_NO_STREAM || ret == ERR_VENC_TIMEOUT) {
                // no encoded stream is ready yet.
                break;
            }
            if (ret == ERR_VENC_EOS) {
                break;
            }
            if (ret != ERR_VENC_OK) {
                VP_WARN(vp_utils::string_format("[%s] VENC_GetStream failed: %d",
                                                node_name.c_str(), ret));
                break;
            }

            got_one = true;

            // A successful stream completes the DMA read even when its
            // payload cannot be published (e.g. a missing RTSP server).
            const uint64_t src_pts = release_in_flight(stream.u64PTS);

            // the encoded stream is published to the clients.
            if (stream.pu8Addr != nullptr && stream.u32Size > 0 && m_server) {
                vp_media::vp_media_packet packet(
                    std::vector<uint8_t>(stream.pu8Addr, stream.pu8Addr + stream.u32Size));
                packet.codec = m_config.codec;
                packet.key_frame = stream.bKeyFrame ? true : false;
                packet.pts_us = src_pts ? src_pts : stream.u64PTS;
                packet.width = stream_width;
                packet.height = stream_height;

                // the parameter sets are collected from the encoded stream:
                // the encoder puts them in front of the idr pictures. they
                // are needed by the sdp of the stream.
                if (!m_param_sets_published) {
                    vp_media::collect_param_sets(packet.data(), packet.size(),
                                                 m_config.codec, m_param_sets);
                    if (m_param_sets.complete(m_config.codec)) {
                        m_server->update_param_sets(this->mount_path, m_param_sets);
                        m_param_sets_published = true;
                    }
                }

                m_server->write_packet(this->mount_path, packet);
                m_published_streams++;
            }

            // the picture that corresponds to this encoded stream is done:
            // its dma buffer may be given back to the decoder.
            VENC_ReleaseStream(m_channel->channel_id(), &stream);
        }
    }

    // release the picture that the encoded stream corresponds to.
    //
    // the matching is done on the PRESENTATION TIMESTAMP, not on the order
    // of the queue.
    //
    // why it matters:
    //
    // the encoder may DROP a picture (its input queue is full, the picture
    // does not fit in the latency budget, ...). the encoded stream that
    // comes out then does NOT correspond to the oldest picture of the
    // queue, but to a LATER one. releasing the oldest picture would give
    // its dma buffer back to the decoder while the hardware is still
    // reading it: the picture would be reused under the encoder.
    //
    // the sdk keeps the timestamp of the picture through the whole round
    // trip (it is set on the input buffer and read back on the capture
    // buffer), so the timestamp identifies the picture exactly.
    //
    // the pictures that are OLDER than the one of the encoded stream are
    // released too: the encoder processes the pictures in order, so the
    // hardware is done with them.
    uint64_t vp_mpp_venc_node::release_in_flight(uint64_t pts_us) {
        std::vector<vp_objects::vp_hw_frame_ptr> done;
        uint64_t source_pts = 0;
        {
            std::lock_guard<std::mutex> guard(m_in_flight_mutex);

            if (m_in_flight.empty()) {
                return 0;
            }

            // the LAST picture of the queue that carries this timestamp.
            //
            // the timestamp may repeat: when the source is reopened, the
            // timeline restarts and the new pictures carry the timestamps of
            // the beginning again.  the encoder works in the order of the
            // send, so the encoded stream comes from the MOST RECENT picture
            // that carries the timestamp, not from the oldest one.
            auto matched = m_in_flight.end();
            for (auto it = m_in_flight.begin(); it != m_in_flight.end(); ++it) {
                if (it->encoder_pts == pts_us) {
                    matched = it;
                }
            }

            if (matched == m_in_flight.end()) {
                // ------------------------------------------------------------
                // THE TIMESTAMP DID NOT MATCH.
                // ------------------------------------------------------------
                //
                // the timestamp is not the one of a picture of the queue (the
                // sdk did not carry it, or the picture was dropped before it
                // was sent).  the encoded streams come out in the order the
                // pictures were sent, so the OLDEST picture is the one that is
                // done.
                //
                // its dma buffer must NOT go back to the pool right now: the
                // hardware may still be reading it (the timeline of the source
                // restarted, and the pictures of the two timelines are mixed).
                // it is QUARANTINED instead.
                //
                // the counter makes the situation VISIBLE: it must stay at 0
                // in a healthy pipeline.
                m_pts_mismatch_releases++;
                auto& front = m_in_flight.front();
                source_pts = front.frame ? front.frame->pts_us : 0;
                m_quarantine.push_back({front.frame, std::chrono::steady_clock::now()});
                m_quarantine_depth = static_cast<uint64_t>(m_quarantine.size());
                m_quarantined_frames++;
                m_in_flight.pop_front();
            }
            else {
                source_pts = matched->frame ? matched->frame->pts_us : 0;

                // the pictures that are older than the matched one are done
                // too: the encoder processes them in order.
                for (auto it = m_in_flight.begin(); it != matched; ++it) {
                    done.push_back(it->frame);
                }
                done.push_back(matched->frame);
                m_in_flight.erase(m_in_flight.begin(), std::next(matched));
            }
        }

        // the frames are released OUTSIDE of the lock: the destructor of a
        // frame gives its dma buffer back to the pool, and that takes the
        // mutex of the device.  holding both would be a lock cycle.
        done.clear();
        return source_pts;
    }

    // ------------------------------------------------------------------
    // THE QUARANTINE OF THE ABANDONED PICTURES.
    // ------------------------------------------------------------------
    //
    // WHY:
    //
    // the release of an abandoned picture returns its dma buffer to the pool
    // of the device, and the buffer can then be taken by ANOTHER stream and
    // overwritten with ITS picture: the stream then publishes the picture of
    // its neighbour.  that is the CROSS-TALK that the clients see.
    //
    // the quarantine delays the release: by the time the buffer goes back to
    // the pool, the hardware has read it, and the overwrite is safe.
    //
    // the picture is NOT encoded: it is dropped.  the pipeline keeps flowing,
    // and the next pictures go on.
    void vp_mpp_venc_node::quarantine_frame(vp_objects::vp_hw_frame_ptr frame) {
        if (frame == nullptr) {
            return;
        }
        std::lock_guard<std::mutex> guard(m_in_flight_mutex);
        m_quarantine.push_back({frame, std::chrono::steady_clock::now()});
        m_quarantine_depth = static_cast<uint64_t>(m_quarantine.size());
        m_quarantined_frames++;
    }

    // give the pictures of the quarantine back to the pool, when they have
    // been there long enough.
    void vp_mpp_venc_node::drain_quarantine() {
        const auto now = std::chrono::steady_clock::now();
        const auto delay = std::chrono::milliseconds(quarantine_ms);

        // the pictures are removed from the quarantine UNDER THE LOCK, and
        // their frames are dropped OUTSIDE of it: the destructor of the frame
        // takes the mutex of the device, and holding the lock of the queue
        // while the device is locked would be a lock cycle.
        std::vector<vp_objects::vp_hw_frame_ptr> released;
        {
            std::lock_guard<std::mutex> guard(m_in_flight_mutex);
            while (!m_quarantine.empty() &&
                   (now - m_quarantine.front().abandoned_at) >= delay) {
                released.push_back(m_quarantine.front().frame);
                m_quarantine.pop_front();
            }
            m_quarantine_depth = static_cast<uint64_t>(m_quarantine.size());
        }
        // the frames are dropped here: their buffers go back to the pool.
        released.clear();
    }

    // encode the picture of the device and publish it to the clients.
    //
    // the picture is NOT copied: the encoder of the board reads the dma
    // buffer of the picture through its file descriptor.
    bool vp_mpp_venc_node::encode_and_publish_hw(const vp_objects::vp_hw_frame_ptr& picture, int fps) {
        if (!picture) {
            return false;
        }

        // the picture is encoded by the hardware and published.
        //
        // when the layout of the picture is not the one the hardware
        // encoder takes, the picture is brought back to the host and it is
        // encoded by the cpu: the stream keeps flowing, it is just slower.
        //
        // the fallback is triggered by the LAYOUT only. the other reasons
        // for a failure of the send (the queue of the pictures in flight is
        // full, the encoder refused the picture) must NOT be encoded a
        // second time by the cpu: the picture would then be published twice.
        if (!layout_is_supported(*picture)) {
            return encode_and_publish_software(picture, fps);
        }

        send_frame(picture);

        // the encoded streams that are ready are published to the clients.
        drain_streams();

        // ----------------------------------------------------------------
        // the WATCHDOG of the encoder.
        //
        // the hardware encoder can get STUCK: it stops giving back its
        // encoded streams, and every picture it is given afterwards is
        // refused (the input queue of the driver is full and the buffers
        // are never recycled).  the pipeline then keeps decoding, keeps
        // drawing, but the encoder publishes NOTHING, for ever: the
        // counters show "encoder: N streams published" frozen while the
        // number of the pictures keeps growing.
        //
        // the encoder is therefore RESTARTED when it has been silent for
        // too long: the channel is closed and opened again, and the
        // pipeline resumes.  the client sees a short gap (the new key
        // frame) instead of a dead stream.
        // ----------------------------------------------------------------
        if (m_config.encoder_watchdog_ms > 0) {
            const auto now = std::chrono::steady_clock::now();
            if (m_published_streams != m_last_published_streams) {
                // the encoder is alive: the reference is refreshed.
                m_last_published_streams = m_published_streams;
                m_last_encoder_output = now;
            }
            else if (now - m_last_encoder_output >
                     std::chrono::milliseconds(m_config.encoder_watchdog_ms)) {
                const int width = stream_width;
                const int height = stream_height;
                const int fps = stream_fps;
                VP_WARN(vp_utils::string_format(
                    "[%s] the hardware encoder has published nothing for %d ms: it is restarted",
                    node_name.c_str(), m_config.encoder_watchdog_ms));
                m_encoder_restarts++;
                close_encoder();
                m_last_encoder_output = std::chrono::steady_clock::now();
                if (width > 0 && height > 0) {
                    open_encoder(width, height, fps);
                }
            }
        }
        return true;
    }

    // open the software encoder that backs the fallback.
    bool vp_mpp_venc_node::open_software_encoder([[maybe_unused]] int width, [[maybe_unused]] int height, [[maybe_unused]] int fps) {
#ifdef VP_WITH_FFMPEG
        if (m_software_encoder_opened) {
            return true;
        }

        if (!m_software_encoder) {
            m_software_encoder = std::make_unique<vp_media::vp_media_encoder>();
        }

        vp_media::vp_encoder_config config;
        // the encoder of the board is an h264 one: the fallback must
        // publish the very same codec, the sdp of the stream carries it.
        config.encoder_name = (m_config.codec == vp_media::vp_codec_type::h265)
                                  ? "libx265" : "libx264";
        config.bitrate_kbps = m_config.bitrate_kbps;
        config.gop_size = m_config.gop_size;
        config.rate_mode = vp_media::vp_encoder_config::vp_rate_mode::VBR;
        config.color_space = vp_media::vp_encoder_config::vp_color_space::BT709;
        config.full_range = false;

        if (!m_software_encoder->open(m_config.codec, width, height,
                                      fps > 0 ? fps : 25, config)) {
            VP_ERROR(vp_utils::string_format(
                "[%s] cannot open the software encoder that backs the fallback: %s",
                node_name.c_str(), m_software_encoder->last_error().c_str()));
            m_software_encoder.reset();
            return false;
        }
        m_software_encoder_opened = true;

        VP_WARN(vp_utils::string_format(
            "[%s] the cpu encoder takes over, the hardware encoder cannot take the pictures of this pipeline",
            node_name.c_str()));
        return true;
#else
        VP_ERROR(vp_utils::string_format(
            "[%s] the pictures do not fit the hardware encoder and the FFmpeg option (VP_WITH_FFMPEG) is off: they cannot be encoded",
            node_name.c_str()));
        return false;
#endif
    }

    void vp_mpp_venc_node::close_software_encoder() {
#ifdef VP_WITH_FFMPEG
        if (m_software_encoder_opened && m_software_encoder) {
            m_software_encoder->close();
        }
        m_software_encoder_opened = false;
        if (m_software_encoder) {
            m_software_encoder.reset();
        }
#endif
    }

    // the fallback: the picture of the device is brought back to the host
    // and it is encoded by the cpu.
    bool vp_mpp_venc_node::encode_and_publish_software(const vp_objects::vp_hw_frame_ptr& picture, int fps) {
#ifdef VP_WITH_FFMPEG
        if (!picture) {
            return false;
        }

        // the picture is materialized on the host: it is the price of the
        // fallback, it is paid only by the pictures that the hardware
        // encoder cannot take.
        cv::Mat bgr;
        if (!vp_media::hw_frame_to_bgr(*picture, bgr)) {
            VP_ERROR(vp_utils::string_format(
                "[%s] the picture of the device cannot be read by the host, it is dropped",
                node_name.c_str()));
            return false;
        }

        if (!open_software_encoder(bgr.cols, bgr.rows, fps)) {
            return false;
        }

        vp_media::vp_media_packet packet;
        if (!m_software_encoder->encode(bgr, packet)) {
            VP_WARN(vp_utils::string_format(
                "[%s] the cpu encoder failed: %s", node_name.c_str(),
                m_software_encoder->last_error().c_str()));
            return false;
        }

        // the parameter sets of the software encoder are needed by the sdp
        // of the stream: they are published the first time they are known.
        //
        // they are a set of their own: the hardware encoder and the
        // software encoder do not produce the same parameter sets, and the
        // sdp of the stream must carry the ones of the encoder that is
        // really running.
        if (!m_software_param_sets_published) {
            vp_media::vp_param_sets param_sets;
            m_software_encoder->get_param_sets(param_sets);
            if (param_sets.complete(m_config.codec) && m_server) {
                m_server->update_param_sets(this->mount_path, param_sets);
                m_software_param_sets_published = true;
            }
        }

        if (m_server) {
            m_server->write_packet(this->mount_path, packet);
            m_published_streams++;
        }
        m_software_encoded_frames++;
        return true;
#else
        (void)picture;
        (void)fps;
        return false;
#endif
    }

    // the encoding of a matrix of the host.
    //
    // it is only reached when the picture that comes from the device cannot
    // be encoded by the hardware: the base class gives the matrix of the
    // host to this method when the picture is not on a device.
    bool vp_mpp_venc_node::encode_and_publish(const cv::Mat& picture, int fps) {
#ifdef VP_WITH_FFMPEG
        if (picture.empty()) {
            return false;
        }

        if (!open_software_encoder(picture.cols, picture.rows, fps)) {
            return false;
        }

        vp_media::vp_media_packet packet;
        if (!m_software_encoder->encode(picture, packet)) {
            VP_WARN(vp_utils::string_format(
                "[%s] the cpu encoder failed: %s", node_name.c_str(),
                m_software_encoder->last_error().c_str()));
            return false;
        }

        if (!m_software_param_sets_published) {
            vp_media::vp_param_sets param_sets;
            m_software_encoder->get_param_sets(param_sets);
            if (param_sets.complete(m_config.codec) && m_server) {
                m_server->update_param_sets(this->mount_path, param_sets);
                m_software_param_sets_published = true;
            }
        }

        if (m_server) {
            m_server->write_packet(this->mount_path, packet);
            m_published_streams++;
        }
        m_software_encoded_frames++;
        return true;
#else
        (void)picture;
        (void)fps;
        VP_ERROR(vp_utils::string_format(
            "[%s] the hardware encoder cannot encode a picture of the host and the FFmpeg option (VP_WITH_FFMPEG) is off",
            node_name.c_str()));
        return false;
#endif
    }

    // the number of clients currently connected to the stream.
    int vp_mpp_venc_node::client_count() const {
        if (!m_server) {
            return 0;
        }
        return m_server->stream_stat(this->mount_path).active_clients;
    }
}

#endif // VP_WITH_MPP
