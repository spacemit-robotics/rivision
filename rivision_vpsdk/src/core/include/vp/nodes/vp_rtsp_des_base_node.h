#pragma once

#include <string>

#include <opencv2/core.hpp>

#include "vp/nodes/vp_des_node.h"
#include "vp/objects/vp_hw_frame.h"

/*
* ############################################################################
* vp_rtsp_des_base_node.h
*
* the common base of the destination nodes that publish the pictures of the
* pipeline as an rtsp stream.
*
* why:
*
* the rtsp destination node is:
*
*   - vp_mpp_venc_node : the transport is the native rtsp server of the
*                        framework itself (nodes/media/vp_rtsp_server.h),
*                        the encoder is the hardware encoder of the board.
*
* they share ONE flow:
*
*   - the path of the stream is normalized (it must start with a '/'),
*   - the stream is mounted when the FIRST picture arrives (the geometry of
*     the stream is only known then),
*   - the stream is RESTARTED when the geometry of the source changes,
*   - the picture is picked (the osd canvas or the original frame),
*   - the url of the stream is built the same way.
*
* only the encoding and the publishing differ. this base holds the ONE
* implementation of the common flow, the derived classes only implement:
*
*   - start_stream(width, height, fps)  : open the encoder and mount the
*                                          stream,
*   - stop_stream()                     : unmount the stream and close the
*                                          encoder,
*   - encode_and_publish(picture, fps)  : encode the picture and send it to
*                                          the clients.
*
* the picture is EITHER a matrix of the host OR a frame of a device (see
* vp_rtsp_picture). the derived classes that can encode the buffers of a
* device implement encode_and_publish_hw: the picture is then never copied
* to the host, the encoder of the device reads its dma buffer directly.
* ############################################################################
*/
namespace vp_nodes {

    // the common part of the configurations of the rtsp destination nodes.
    struct vp_rtsp_des_common_config {
        // publish the osd canvas of the frame instead of the original frame.
        bool use_osd = true;

        // the size the picture is resized to before it is published.
        // (0 x 0) means the picture is published as it is.
        vp_objects::vp_size resolution_w_h = {};
    };

    // the picture that is about to be published.
    //
    // the picture is EITHER a matrix of the host OR a frame of a device.
    //
    // why both:
    //
    // a pipeline that runs on the host publishes matrices of the host. a
    // pipeline that runs on an accelerator publishes the buffers of the
    // device: the encoder of the board reads them through their file
    // descriptor, and the picture never comes back to the host.
    //
    // the two are described by ONE structure so that the common flow (the
    // mounting of the stream, the restart when the geometry changes) is
    // written ONCE, whatever the kind of the picture is.
    struct vp_rtsp_picture {
        // the picture of the host, empty when the picture lives on a device.
        cv::Mat cpu;
        // the picture of the device, null when the picture is on the host.
        vp_objects::vp_hw_frame_ptr hw;

        // the geometry of the picture, whatever its kind is.
        int width = 0;
        int height = 0;

        // true when the picture lives in the memory of a device.
        bool on_device() const { return hw != nullptr; }
    };

    // the base of the rtsp destination nodes.
    class vp_rtsp_des_base_node : public vp_des_node {
    protected:
        // the path the stream is mounted on.
        std::string mount_path;
        // the port the server listens on.
        int port;

        // the geometry of the published stream.
        int stream_width = 0;
        int stream_height = 0;
        int stream_fps = 25;

        // true when a picture was published, the stream must be mounted
        // before the first picture is sent.
        bool stream_mounted = false;

        // re-implementation, publish the picture as an rtsp stream.
        //
        // the flow is the one of every rtsp destination node:
        //
        //   - the picture is picked (the osd canvas or the original frame)
        //     and resized,
        //   - the stream is mounted when the FIRST picture arrives (the
        //     geometry of the stream is only known then),
        //   - the stream is RESTARTED when the geometry of the source
        //     changes,
        //   - the picture is encoded and published to the clients.
        virtual std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) override;

        // open the encoder and mount the stream.
        //
        // the derived classes implement it: it is the only part of the flow
        // that differs from one implementation to the other one.
        virtual bool start_stream(int width, int height, int fps) = 0;

        // release the encoder and unmount the stream.
        virtual void stop_stream() = 0;

        // encode the picture and publish it to the clients.
        //
        // the derived classes implement it: the encoding and the transport
        // are the only things that differ.
        virtual bool encode_and_publish(const cv::Mat& picture, int fps) = 0;

        // encode the picture of a DEVICE and publish it to the clients.
        //
        // the derived classes that can encode the buffers of a device
        // override it. the default implementation returns false: the node
        // cannot publish a picture that lives on a device.
        //
        // the picture is NOT copied: the encoder of the device reads the
        // buffer of the picture through its file descriptor.
        virtual bool encode_and_publish_hw(const vp_objects::vp_hw_frame_ptr& picture, int fps);

        // pick the picture to publish.
        //
        // the picture is the one of the device when the meta holds one (the
        // pipeline runs on an accelerator), and the matrix of the host
        // otherwise.
        //
        // it returns false when the meta holds no picture at all.
        bool pick_picture(std::shared_ptr<vp_objects::vp_frame_meta> meta,
                          vp_rtsp_picture& out) const;

        // the constructor of the base class.
        //
        // the path of the stream is normalized here: it must start with a
        // '/', it is the path the clients use.
        vp_rtsp_des_base_node(std::string node_name,
                              int channel_index,
                              std::string mount_path,
                              int port);

    public:
        // the common part of the configuration.
        vp_rtsp_des_common_config common_config;

        // true when the stream is really mounted on the server.
        //
        // it is the flag a caller needs to tell a PUBLISHED stream from a
        // stream that is only planned: the url of a stream that is not
        // mounted yet does not serve anything.
        bool is_stream_mounted() const { return stream_mounted; }

        // the url the stream is published at.
        std::string stream_url() const;

        virtual std::string to_string() override;
    };
}
