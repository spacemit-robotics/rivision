#pragma once

#include <memory>
#include <string>

#include "vp/nodes/vp_rtsp_des_base_node.h"
#include "vp/nodes/media/vp_media_common.h"
#include "vp/nodes/media/vp_rtsp_server.h"
#include "vp/nodes/media/vp_rtsp_server_registry.h"

namespace vp_nodes {

    // ---------------------------------------------------------------------
    // THE DESTINATION THAT ENCODES ON THE HOST.
    // ---------------------------------------------------------------------
    //
    // WHY IT EXISTS:
    //
    // the destination of a camera is the hardware encoder of the board
    // (vp_mpp_venc_node): there is no software implementation of it in the
    // sdk, and the build of the sdk REQUIRES the media sdk of spacemit
    // (the option VPSDK_WITH_MPP).
    //
    // this node is the software destination: it encodes the pictures with
    // the encoder of the FFMPEG and it publishes them as an rtsp stream
    // with the rtsp server of the sdk.
    //
    // it is the counterpart of the software source (vp_software_src_node),
    // and the two of them close the loop:
    //
    //     rtsp --(rtp)--> vp_rtsp_client --(annex-b)--> the decoder of the
    //     ffmpeg --> the pictures --> the encoder of the ffmpeg
    //     --(annex-b)--> vp_rtsp_server --(rtp)--> rtsp
    //
    // WHY IT IS NOT THE PRODUCT:
    //
    // the pictures it encodes live in the memory of the HOST and they are
    // COPIED into the encoder: the copy costs the cpu and the bandwidth of
    // the memory of the host.  the hardware destination reads the dma
    // buffer of the device directly, and the picture never touches the
    // heap of the host.
    //
    // the node is therefore a FALLBACK, and the pipeline uses it only when
    // the media sdk of the board is not there (the build without the
    // media sdk: the option VPSDK_WITH_MPP is OFF).
    // ---------------------------------------------------------------------

    // the options of the software destination.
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
    struct vp_software_des_config {
        // the codec of the published stream.
        vp_media::vp_codec_type codec = vp_media::vp_codec_type::h264;
        // the target bitrate, in kbit/s.
        int bitrate_kbps = 4096;
        // the number of frames between two key frames.
        int gop_size = 25;
        // the number of threads of the encoder.
        int threads = 2;
        // the preset of the encoder ("ultrafast"/"fast"/"medium"/"slow").
        std::string preset = "veryfast";
    };

    class vp_software_des_node : public vp_rtsp_des_base_node {
    private:
        // the options of the destination.
        vp_software_des_config m_config;

        // the rtsp server that publishes the stream.
        //
        // it is SHARED by the destinations that publish on the SAME port
        // (the registry of the servers of the process), and the stream of
        // this destination is mounted on it.
        std::shared_ptr<vp_media::vp_rtsp_server> m_server;

        // the encoder of the pictures.
        //
        // it is created when the first picture arrives (the geometry of
        // the stream is not known before that).
        //
        // it is a POINTER and not a value: the encoder of the ffmpeg is
        // only compiled when the build has the ffmpeg (the option
        // VPSDK_WITH_FFMPEG), and the type must not appear in the header
        // when it is not there.
        std::shared_ptr<void> m_encoder;

        // the number of the streams that were published.
        uint64_t m_published_streams = 0;
        // the number of the pictures that could not be encoded.
        uint64_t m_encode_failures = 0;
        // the last error of the destination, empty when there was none.
        std::string m_last_error;

        // the encoder of the ffmpeg, as the base class does not know it.
        //
        // it is a VOID pointer and not a pointer to the encoder: the type
        // of the encoder only exists when the build has the ffmpeg (the
        // option VPSDK_WITH_FFMPEG), and the header must compile
        // without it.
        void* encoder() const {
            return m_encoder.get();
        }

    protected:
        bool start_stream(int width, int height, int fps) override;
        void stop_stream() override;
        bool encode_and_publish(const cv::Mat& picture, int fps) override;

    public:
        vp_software_des_node(std::string node_name,
                             int channel_index,
                             std::string mount_path,
                             int port = 9000,
                             vp_software_des_config config = vp_software_des_config());
        ~vp_software_des_node() override;

        // the number of the clients currently connected to the stream.
        int client_count() const;

        // the number of the encoded streams that were published.
        uint64_t published_streams() const { return m_published_streams; }

        // the number of the pictures that could not be encoded.
        uint64_t encode_failures() const { return m_encode_failures; }

        // the last error of the destination, empty when there was none.
        std::string last_error() const { return m_last_error; }
    };
}
