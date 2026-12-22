#pragma once

#include "vp/nodes/vp_src_node.h"
#include "vp/nodes/media/vp_media_common.h"
#include "vp/nodes/media/vp_rtsp_client.h"

namespace vp_nodes {

    // ---------------------------------------------------------------------
    // THE SOURCE THAT DECODES ON THE HOST.
    // ---------------------------------------------------------------------
    //
    // WHY IT EXISTS:
    //
    // the source of a camera is the hardware decoder of the board
    // (vp_mpp_vdec_node): there is no software implementation of it in the
    // sdk, and the build of the sdk REQUIRES the media sdk of spacemit
    // (the option VPSDK_WITH_MPP).
    //
    // that requirement is a problem for the three things that must run
    // without a board:
    //
    //   - the UNIT TESTS of the sdk,
    //   - the STATIC ANALYSIS of the sdk (the sanitizers),
    //   - the CONTINUOUS INTEGRATION that builds the sdk on every push.
    //
    // this node is the software source: it pulls the stream with the rtsp
    // client of the sdk (the same one the hardware source uses, and the
    // same one that the unit tests exercise) and it decodes the pictures
    // with the decoder of the OPENCV.
    //
    // WHY IT IS NOT THE PRODUCT:
    //
    // the pictures it produces live in the memory of the HOST: they are
    // copied, and the copy costs the cpu and the bandwidth of the memory
    // of the host.  the hardware source publishes the pictures in the
    // memory of the DEVICE and the pipeline never copies them.
    //
    // the node is therefore a FALLBACK, and the pipeline uses it only when
    // the media sdk of the board is not there (the build without the
    // media sdk: the option VPSDK_WITH_MPP is OFF).
    // ---------------------------------------------------------------------
    // the options of the software source.
    //
    // WHY IT IS AT THE LEVEL OF THE NAMESPACE AND NOT INSIDE THE CLASS:
    //
    // the constructor of the class takes one of them BY VALUE, with a
    // default argument.  the default argument is parsed while the class
    // is being defined, and a nested class with default member
    // initializers is not COMPLETE at that point: the compiler rejects
    // it ("default member initializer required before the end of its
    // enclosing class").
    //
    // the struct is therefore at the level of the namespace, and it is
    // complete when the class is defined.
    struct vp_software_src_config {
        // the interval of the keepalive of the rtsp connection, in
        // milliseconds.  0 disables it.
        int keepalive_interval_ms = 5000;
        // the timeout of the connection, in milliseconds.
        int connect_timeout_ms = 5000;
        // the timeout of the read, in milliseconds.  0 blocks.
        int read_timeout_ms = 5000;
        // true when the stream is read over tcp (the default: the
        // interleaved mode is the one that survives a lossy link).
        bool prefer_tcp = true;
    };

    // the statistics of the software source.
    //
    // WHY IT IS AT THE LEVEL OF THE NAMESPACE:
    //
    // it is returned by a method of the class, and it is read by the
    // caller of the sdk: it is a type of its own.
    struct vp_software_src_stat {
        // the number of the pictures that were published.
        uint64_t published_frames = 0;
        // the number of the errors of the decoder.
        uint64_t decoder_errors = 0;
        // the number of the reconnections.
        uint64_t reconnections = 0;
        // ----------------------------------------------------------------
        // the counters below have the SAME MEANING as the ones of the
        // hardware source (vp_mpp_vdec_stat): the public api of the sdk
        // reports them, and they must mean the same thing whether the
        // pipeline runs on the board or on the host.
        // ----------------------------------------------------------------
        // the number of the access units that were dropped because their
        // reference chain was broken (a rtp packet was missing).
        uint64_t broken_reference_drops = 0;
        // the number of the CHEAP RESYNCHRONISATIONS (the stream waited
        // for the next key frame).
        uint64_t decoder_key_frame_resyncs = 0;
        // the number of the REBUILDS of the decoder.  the software decoder
        // has no pool of CMA memory and no channel to rebuild, so it is
        // always zero.
        uint64_t decoder_rebuilds = 0;
        // the depth of the queue of the access units that wait for the
        // decoder.
        uint64_t rtsp_queue_depth = 0;
        // the number of the access units that were dropped because that
        // queue was full.
        uint64_t rtsp_queue_drops = 0;
        // the number of the pictures that were dropped by the backpressure
        // of the decoder.
        uint64_t decoder_drops = 0;
        // the number of the access units that the decoder refused (the
        // backpressure of the software decoder).
        uint64_t decoder_backpressure = 0;
        // ----------------------------------------------------------------
        // the counters below are ALWAYS ZERO on the software source.
        // ----------------------------------------------------------------
        //
        // WHY THEY EXIST AT ALL:
        //
        // the sdk reports ONE CameraStatus whatever the build, and the
        // caller reads it through the same struct.  the fields that only
        // the hardware source can measure (the silence of the camera, the
        // closed loop of the rate) must therefore exist here too, with the
        // same meaning ("nothing was measured" = 0), so that:
        //   - the caller does not need two code paths,
        //   - a build on the host does not fail to compile on a field that
        //     only the board fills.
        //
        // the software decoder has no session to time out (the silence),
        // and no adaptive rate (the loop lives in the hardware path), so
        // the values are honestly zero rather than guessed.
        uint64_t camera_silent = 0;
        double adaptive_fps = 0.0;
        uint64_t adaptive_lowers = 0;
        uint64_t adaptive_raises = 0;
    };

    class vp_software_src_node : public vp_src_node {
    private:
        // the url of the stream.
        std::string m_rtsp_url;
        // the options of the source.
        vp_software_src_config m_config;

        // the rtsp client that pulls the stream.
        vp_media::vp_rtsp_client m_client;

        // the codec of the stream, learned from the sdp.
        vp_media::vp_codec_type m_codec = vp_media::vp_codec_type::unknown;
        // the geometry of the stream, learned from the sdp.
        int m_width = 0;
        int m_height = 0;
        // the frame rate of the stream.
        int m_fps = 25;

        // true once the geometry of the stream was announced.
        bool m_stream_info_sent = false;
        // the number of the pictures that were published.
        uint64_t m_published_frames = 0;
        // the number of the errors of the decoder.
        uint64_t m_decoder_errors = 0;
        // the number of the reconnections of the stream.
        uint64_t m_reconnections = 0;
        // the last error of the source, empty when there was none.
        std::string m_last_error;
        // the number of the access units that were dropped because their
        // reference chain was broken (a rtp packet was missing).
        uint64_t m_broken_reference_drops = 0;
        // the number of the CHEAP RESYNCHRONISATIONS of the software
        // decoder.
        uint64_t m_key_frame_resyncs = 0;
        // true when the decoder waits for the next key frame.
        bool m_resync_pending = false;

    protected:
        void handle_run() override;

    public:
        vp_software_src_node(std::string node_name,
                             int channel_index,
                             const std::string& rtsp_url,
                             float resize_ratio = 1.0f,
                             vp_software_src_config config = vp_software_src_config());
        ~vp_software_src_node() override;

        vp_software_src_stat stat() const;
        // the last error of the source, empty when there was none.
        std::string last_error() const;
    };
}
