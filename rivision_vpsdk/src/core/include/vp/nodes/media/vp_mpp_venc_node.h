#pragma once

#ifdef VP_WITH_MPP

#include <chrono>
#include <deque>
#include <memory>
#include <mutex>
#include <string>
#include <vector>

#include "vp/nodes/vp_rtsp_des_base_node.h"
#include "vp/nodes/media/vp_media_common.h"
#include "vp/nodes/media/vp_rtsp_server_registry.h"

#ifdef VP_WITH_FFMPEG
namespace vp_media {
// the software encoder that backs the fallback of the hardware path.
//
// the class is only defined when the ffmpeg option is on: a forward
// declaration is enough here, the node only holds a pointer to it.
class vp_media_encoder;
}
#endif

/*
* ############################################################################
* vp_mpp_venc_node.h
*
* the destination node that encodes the pictures of the pipeline with the
* HARDWARE encoder of the board and publishes them as an rtsp stream.
*
* the pipeline it creates:
*
*     vp_hw_frame ---(dma nv12)---> VENC ---(annex-b)---> vp_rtsp_server
*                                                            |
*                                                            v
*                                                     rtsp clients
*
* the picture NEVER becomes a cv::Mat: the encoder reads the dma buffer of
* the device directly, through its file descriptor. the picture that comes
* out of the decoder of the board is encoded without a single copy.
*
* it is the counterpart of vp_mpp_vdec_node: the two of them close the loop
*
*     rtsp --(rtp)--> vp_rtsp_client --(annex-b)--> VDEC --(dma nv12)-->
*     --> VENC --(annex-b)--> vp_rtsp_server --(rtp)--> rtsp
*
* and the picture never touches the heap of the host.
*
* the constraints of the sdk, and how they are met:
*
* 1. the encoder is ASYNCHRONOUS: VENC_SendFrame queues the picture in the
*    hardware, and the encoded stream comes out later, when the hardware is
*    done with it. the dma buffer of the picture must therefore stay alive
*    until the encoder is done with it.
*
*    the node keeps the frames it has sent in a QUEUE OF IN FLIGHT FRAMES:
*    the frame is dropped from the queue when the encoded stream that
*    corresponds to it comes out of the encoder. that is the whole reason of
*    the queue: releasing the picture too early would give the dma buffer
*    back to the decoder while the hardware is still reading it.
*
* 2. the encoder needs the GEOMETRY of the picture before it is created:
*    the format of the v4l2 port is set once, at the creation of the
*    channel. the node therefore waits for the first picture to know the
*    geometry, and the shared base of the rtsp destination nodes mounts the
*    stream exactly then (and restarts it when the geometry changes).
*
* 3. the encoder needs the LAYOUT of the picture to be the one it expects:
*    the stride of the lines of the dma buffer is the width of the picture
*    rounded up to the alignment of the channel, and the chroma plane
*    follows the luma one in the same buffer. the node therefore checks
*    that the frame it receives has the expected layout, and it falls back
*    on the cpu path when it does not (a picture that comes from another
*    source, for instance).
*
* example:
*   auto des = std::make_shared<vp_nodes::vp_mpp_venc_node>(
*       "mpp_des_0", 0, "/live0", 9000);
* ############################################################################
*/
namespace vp_nodes {

    // the lease of the encoder module of the sdk.
    class vp_mpp_venc_module {
    public:
        // acquire the module, it returns null when the sdk is not usable.
        static std::shared_ptr<vp_mpp_venc_module> acquire();

        ~vp_mpp_venc_module();

        vp_mpp_venc_module(const vp_mpp_venc_module&) = delete;
        vp_mpp_venc_module& operator=(const vp_mpp_venc_module&) = delete;

    private:
        vp_mpp_venc_module() = default;
    };

    // the owner of a channel of the encoder.
    class vp_mpp_venc_channel {
    public:
        // create a channel of the encoder.
        //
        // the channel is created and enabled with the given attributes. it
        // returns null when the channel cannot be created.
        static std::shared_ptr<vp_mpp_venc_channel> create(
            const std::shared_ptr<vp_mpp_venc_module>& module,
            const void* channel_attributes);

        ~vp_mpp_venc_channel();

        // the id of the channel.
        int channel_id() const { return m_channel_id; }

    private:
        vp_mpp_venc_channel(int channel_id,
                            std::shared_ptr<vp_mpp_venc_module> module):
            m_channel_id(channel_id),
            m_module(std::move(module)) {}

        int m_channel_id = -1;
        // the lease of the module: it is released after the channel.
        std::shared_ptr<vp_mpp_venc_module> m_module;
    };

    // the options of the hardware rtsp destination node.
    struct vp_mpp_venc_config {
        // the codec of the published stream.
        vp_media::vp_codec_type codec = vp_media::vp_codec_type::h264;

        // the target bitrate, in kbit/s.
        int bitrate_kbps = 4096;
        // the number of frames between two key frames.
        //
        // WHY 25 AND NOT 10:
        //
        // the encoder allocates the output packet of a frame from the GOP
        // and the bitrate, and a SHORT GOP makes every frame BIGGER: the
        // bits of the key frames are spread over fewer inter frames, and the
        // peak of an IDR is then the one that overflows the packet.
        //
        // MEASURED ON THE BOARD (the asan build, 12 cameras at 1152x640):
        // with a GOP of 10 the encoder wrote 71684 bytes in a packet that was
        // allocated for 64512 ("heap-buffer-overflow ... in al_enc_get_output_
        // stream", and the release build dies with "malloc(): corrupted top
        // size").  the reference implementation (video_pipe) uses 25 on the
        // same hardware and the same rate control, and it runs 12 streams
        // stably.
        int gop_size = 25;

        // ------------------------------------------------------------------
        // THE FRAME RATE OF THE PUBLISHED STREAM.
        // ------------------------------------------------------------------
        //
        // IT IS NOT A CONFIGURATION: the published stream ALWAYS has the
        // frame rate of the SOURCE, and this is not an accident.
        //
        // WHY:
        //
        //   - the encoder is opened with the frame rate of the frame it
        //     receives, and the sdp of the stream announces that frame
        //     rate: the two must agree, or the clients decode a stream
        //     whose timing does not match its own declaration.
        //
        //   - the frame rate of the source is MEASURED (the rtsp client
        //     counts the access units in a sliding window), and it is
        //     therefore the truth: a camera that runs at 25 fps must not
        //     be published at 30.
        //
        //   - an explicit rate would have to be enforced by DROPPING the
        //     frames that do not fit, and the drop has to happen in the
        //     frame path (before the encoder), which is the path that
        //     must not be disturbed.
        //
        // the field is therefore NOT a knob: it was declared here and it
        // was never read by the encoder.  it is kept here only as a
        // RESERVED slot, and the value 0 is the only one that is
        // meaningful: "the rate of the source".
        // ------------------------------------------------------------------
        int fps = 0;

        // the alignment of the buffers of the encoder, in bytes.
        //
        // it MUST be the same as the alignment of the decoder: the encoder
        // reads the buffer the decoder wrote, and the two must agree on the
        // position of the chroma plane.
        int align = 16;

        // the maximum number of simultaneous clients.
        int max_clients = 16;
        // the maximum size of an rtp payload.
        int max_rtp_payload_size = 1400;

        // inject the parameter sets in band in front of every key frame.
        bool param_set_injection = true;

        // the maximum number of pictures that may be in flight in the
        // encoder.
        //
        // it is the depth of the queue of the frames that are waiting for
        // their encoded stream. a big queue absorbs the jitter of the
        // pipeline, a small one keeps the latency low.
        int max_in_flight = 8;

        // the timeout of the wait for an encoded stream, in milliseconds.
        int stream_timeout_ms = 200;

        // the timeout of the wait for a free input buffer of the encoder,
        // in milliseconds.
        //
        // the encoder has a fixed number of input buffers: when they are
        // all queued, the picture cannot be accepted and the sdk waits for a
        // buffer to be recycled.  this is the bound of that wait.
        //
        // it must be SHORT compared to the frame period (33ms at 30fps):
        // when the encoder is saturated, the picture is dropped and the
        // pipeline goes on with the next one, instead of stalling.
        int send_timeout_ms = 10;

        // the age after which a picture that is still in flight is
        // considered STALE and is released.
        //
        // WHY:
        //
        // the queue of the pictures in flight holds the dma buffers of the
        // decoder until their encoded stream comes out.  when the encoder
        // stops producing streams (the channel is stuck, the sdk lost a
        // picture), the queue grows until it reaches max_in_flight: at
        // that point EVERY picture is dropped before it is sent, and the
        // encoder publishes NOTHING, for ever.
        //
        // a picture that has been in flight for longer than this is
        // released: the encoder is not going to give its stream back, and
        // holding its dma buffer only starves the decoder.
        //
        // it must be several frame periods long (the latency of the
        // encoder is a few frames), but much shorter than the moment the
        // queue reaches its limit.
        int stale_in_flight_ms = 1000;

        // the silence after which the hardware encoder is RESTARTED.
        //
        // WHY:
        //
        // the hardware encoder can get STUCK: it stops giving back its
        // encoded streams, and every picture it is given afterwards is
        // refused (the input queue of the driver is full and the buffers
        // are never recycled).  the pipeline then keeps decoding and keeps
        // drawing, but the encoder publishes NOTHING, for ever: the
        // counters show "encoder: N streams published" frozen while the
        // number of the pictures keeps growing.
        //
        // the encoder is restarted when it has been silent for longer than
        // this: the client sees a short gap (the new key frame) instead of
        // a dead stream.
        //
        // it must be much longer than the latency of the encoder (a few
        // frames), and much shorter than the time the operator waits
        // before deciding that the stream is broken.
        //
        // 0 disables the watchdog.
        int encoder_watchdog_ms = 5000;
    };

    class vp_mpp_venc_node : public vp_rtsp_des_base_node {
    private:
        // the options.
        vp_mpp_venc_config m_config;

        // the lease of the encoder module.
        std::shared_ptr<vp_mpp_venc_module> m_module;
        // the owner of the channel of the encoder.
        std::shared_ptr<vp_mpp_venc_channel> m_channel;

        // the rtsp server publishing the stream.
        std::shared_ptr<vp_media::vp_rtsp_server> m_server;

        // the pictures that have been sent to the encoder and whose encoded
        // stream has not come out yet.
        //
        // the encoder is asynchronous: the dma buffer of a picture must
        // stay alive until the hardware is done with it. the frames are
        // held here, and they are dropped when their encoded stream is
        // received.
        //
        // the WALL CLOCK of the send is kept along with the picture: the
        // timestamp of the picture comes from the SOURCE and it restarts
        // when the source is reopened, so it cannot be used to tell an old
        // picture from a recent one.
        struct vp_in_flight_entry {
            vp_objects::vp_hw_frame_ptr frame;
            std::chrono::steady_clock::time_point sent_at;
            uint64_t encoder_pts = 0;
        };
        std::deque<vp_in_flight_entry> m_in_flight;
        // the guard of the queue.
        // it is MUTABLE: the depth of the queue is read by the statistics of
        // the application, which are const.
        mutable std::mutex m_in_flight_mutex;

        // ----------------------------------------------------------------
        // THE QUARANTINE OF THE ABANDONED PICTURES.
        // ----------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // a picture that was sent to the encoder and whose encoded stream
        // never came out is a picture the hardware may STILL be reading.
        // giving its dma buffer back to the pool right away is UNSAFE: the
        // buffer is taken by ANOTHER stream, which overwrites it with ITS
        // picture, and the first stream then publishes the picture of its
        // neighbour.  that is the CROSS-TALK that the clients see.
        //
        // the picture is therefore kept alive for a while, and its buffer is
        // given back only when the hardware has certainly finished with it.
        //
        // the pipeline keeps flowing: the picture is not encoded, but it is
        // not published either, and the next pictures go on.
        struct vp_quarantine_entry {
            vp_objects::vp_hw_frame_ptr frame;
            std::chrono::steady_clock::time_point abandoned_at;
        };
        std::deque<vp_quarantine_entry> m_quarantine;

        // the number of the pictures that are in the quarantine.
        uint64_t m_quarantine_depth = 0;

        // the number of the pictures that were abandoned and put in the
        // quarantine.
        uint64_t m_quarantined_frames = 0;

        // the number of the releases whose timestamp did NOT match any
        // picture of the queue.
        //
        // it must stay at ZERO in a healthy pipeline: a non zero value means
        // that the pictures are released without knowing which one the
        // hardware is really reading.
        uint64_t m_pts_mismatch_releases = 0;

        // the time that an abandoned picture is kept in the quarantine.
        //
        // it must be LONGER than the time the hardware takes to read a
        // picture (the latency of the encoder plus the jitter), and short
        // enough for the pool not to starve.
        //
        // it is overridable by the environment variable
        // VP_VENC_QUARANTINE_MS.
        int quarantine_ms = 2000;

        // the number of the pictures that were sent to the encoder.
        uint64_t m_sent_frames = 0;
        // the number of the encoded streams that were published.
        uint64_t m_published_streams = 0;
        // the number of the pictures that could not be encoded.
        uint64_t m_encode_failures = 0;
        // the number of the pictures that were NOT encoded because the
        // input queue of the encoder was full.
        //
        // it is NOT an error: it is the backpressure of the encoder, and it
        // must stay low.  a high value means that the encoder cannot keep
        // up with the stream, and that pictures are lost.
        uint64_t m_encode_backpressure = 0;

        // the number of the pictures that were released because they had
        // been in flight for too long (their encoded stream never came
        // out).
        //
        // it must stay at 0 on a healthy pipeline.  a high value means the
        // encoder is stuck.
        uint64_t m_stale_in_flight = 0;

        // the number of the times the hardware encoder was restarted by
        // the watchdog.
        //
        // it must stay at 0 on a healthy pipeline.  a high value means the
        // encoder of the board gets stuck regularly.
        uint64_t m_encoder_restarts = 0;

        // the last time the encoder published a stream: it is the reference
        // of the watchdog.
        std::chrono::steady_clock::time_point m_last_encoder_output =
            std::chrono::steady_clock::now();
        // the number of the published streams at the last refresh of the
        // watchdog.
        uint64_t m_last_published_streams = 0;

        // the parameter sets of the published stream, they are collected
        // from the encoded streams.
        vp_media::vp_param_sets m_param_sets;
        // true when the parameter sets have been published to the server.
        bool m_param_sets_published = false;

        // the software encoder that backs the fallback.
        //
        // it is only opened when a picture does not satisfy the layout the
        // hardware encoder takes: the pipeline still publishes a stream,
        // it is just encoded by the cpu.
        //
        // it only exists when the ffmpeg option is on: without it there is
        // no software encoder to fall back on.
#ifdef VP_WITH_FFMPEG
        std::unique_ptr<vp_media::vp_media_encoder> m_software_encoder;
#endif
        // true when the software encoder is open.
        bool m_software_encoder_opened = false;
        // the number of the pictures that were encoded by the cpu.
        uint64_t m_software_encoded_frames = 0;
        // true when the parameter sets of the software encoder have been
        // published to the server.
        //
        // it is a flag of its own: the two encoders do not produce the same
        // parameter sets, and the sdp of the stream must carry the ones of
        // the encoder that is really running.
        bool m_software_param_sets_published = false;

    protected:
        // open the encoder and mount the stream.
        bool start_stream(int width, int height, int fps) override;
        // release the encoder and unmount the stream.
        void stop_stream() override;
        // encode the picture of the host.
        //
        // it is used by the FALLBACK: when the picture that comes from the
        // device does not satisfy the layout the hardware encoder takes,
        // the picture is brought back to the host and it is encoded by the
        // software encoder.
        bool encode_and_publish(const cv::Mat& picture, int fps) override;
        // encode the picture of the device and publish it to the clients.
        bool encode_and_publish_hw(const vp_objects::vp_hw_frame_ptr& picture, int fps) override;

    private:
        // create and enable the channel of the encoder.
        bool open_encoder(int width, int height, int fps);
        // disable and destroy the channel of the encoder.
        void close_encoder();

        // open the software encoder that backs the fallback.
        bool open_software_encoder(int width, int height, int fps);
        // close the software encoder.
        void close_software_encoder();

        // send a picture to the encoder.
        bool send_frame(const vp_objects::vp_hw_frame_ptr& frame);

        // publish the encoded streams that are ready.
        void drain_streams();

        // release the picture that the encoded stream of the given
        // timestamp corresponds to.
        // Completed submissions are matched using their unique encoder timestamp.
        // returns the source pts of the released picture when matched, else 0.
        uint64_t release_in_flight(uint64_t pts_us);

        // abandon the picture: it is put in the quarantine, and its buffer is
        // given back to the pool only when the hardware has finished with it.
        void quarantine_frame(vp_objects::vp_hw_frame_ptr frame);

        // give the pictures of the quarantine back to the pool, when they
        // have been there long enough.
        void drain_quarantine();

        // true when the layout of the frame is the one the encoder expects.
        bool layout_is_supported(const vp_objects::vp_hw_frame& frame) const;

        // encode the picture of the device with the SOFTWARE encoder.
        //
        // it is the fallback of the hardware path: the picture does not
        // satisfy the layout the hardware encoder takes (a picture that
        // comes from another source, a stride that does not match the
        // alignment of the channel, ...), the picture is brought back to the
        // host and it is encoded by the cpu.
        //
        // it returns false when the picture cannot be encoded at all.
        bool encode_and_publish_software(const vp_objects::vp_hw_frame_ptr& picture, int fps);

    public:
        vp_mpp_venc_node(std::string node_name,
                         int channel_index,
                         std::string mount_path,
                         int port = 9000,
                         vp_mpp_venc_config config = vp_mpp_venc_config());
        ~vp_mpp_venc_node() override;

        // the number of clients currently connected to the stream.
        int client_count() const;

        // the number of the encoded streams that were published.
        uint64_t published_streams() const { return m_published_streams; }

        // the number of the pictures that could not be encoded.
        uint64_t encode_failures() const { return m_encode_failures; }

        // the number of the pictures that were dropped because the input
        // queue of the encoder was full (the backpressure: it is not an
        // error).
        uint64_t encode_backpressure() const { return m_encode_backpressure; }

        // the number of the pictures that were released because their
        // encoded stream never came out.
        uint64_t stale_in_flight() const { return m_stale_in_flight; }

        // the statistics of the published stream.
        //
        // it tells the difference between the rate of the SERVER and the
        // rate of the CLIENT: the access units that were not delivered are
        // the ones that a client did not read in time (its socket was
        // full), and the client resumes with the next key frame: it loses a
        // whole gop of pictures for each of them.
        vp_media::vp_rtsp_stream_stat stream_stat() const {
            if (!m_server) {
                return vp_media::vp_rtsp_stream_stat();
            }
            return m_server->stream_stat(mount_path);
        }

        // the number of the pictures that are waiting for their encoded
        // stream RIGHT NOW.
        //
        // WHY IT MATTERS:
        //
        // the queue of the pictures in flight holds the DMA BUFFERS of the
        // DECODER: the picture that is encoded is the picture of the
        // decoder (the osd node draws on it IN PLACE, so the encoder gets
        // the very same buffer).  a picture of the queue therefore keeps a
        // buffer of the output pool of the decoder busy until its encoded
        // stream comes out.
        //
        // the pool of the decoder is SMALL: with five cameras and eight
        // pictures in flight per camera, forty buffers of the decoder are
        // pinned at the same time, and the decoder runs out of them: it
        // refuses the access units (the backpressure), and the pipeline
        // stutters.
        //
        // this counter is the measurement of that pressure.
        int in_flight_depth() const {
            std::lock_guard<std::mutex> guard(m_in_flight_mutex);
            return static_cast<int>(m_in_flight.size());
        }

        // the number of the times the hardware encoder was restarted by
        // the watchdog.
        uint64_t encoder_restarts() const { return m_encoder_restarts; }

        // the number of the pictures that were encoded by the cpu, because
        // their layout was not the one the hardware encoder takes.
        uint64_t software_encoded_frames() const { return m_software_encoded_frames; }

        // true when the software encoder that backs the fallback is open.
        bool software_encoder_opened() const { return m_software_encoder_opened; }
    };
}

#endif // VP_WITH_MPP
