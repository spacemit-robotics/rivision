#pragma once

#include <memory>
#include <string>
#include <vector>

#include "vp/nodes/vp_des_node.h"
#include "vp/nodes/vp_src_node.h"
#include "vp/nodes/media/vp_media_hw_frame.h"

/*
* ############################################################################
* vp_hw_media_node.h
*
* the contract between videopipe and a device that decodes, draws or encodes
* the pictures.
*
* why:
*
* a pipeline that runs on an accelerator does NOT move the pictures through
* the heap of the host:
*
*     rtsp ---(rtp)---> [vdec] ---(dma nv12)---> [npu] ---(dma)---> [v2d osd]
*                                                                  |
*                                                                  v
*                                                    [venc] ---(annex-b)---> rtsp
*
* every arrow of that chain is a buffer of the device. the picture never
* becomes a cv::Mat: it is a dma buffer, and the engines reach it through
* its file descriptor.
*
* videopipe had NO way to carry such a buffer: the frame meta only held a
* cv::Mat, which owns the memory of the host heap. the nodes of the chain
* above could therefore not be written at all.
*
* this header defines the contract they follow. it is deliberately small:
*
*   - vp_hw_src_node : a source that publishes the frames of a device.
*   - vp_hw_des_node : a destination that publishes the frames of a device.
*   - vp_hw_osd_node : a middle node that blends the overlays IN the device.
*
* the rules of the contract:
*
* 1. the vendor code stays OUT of this header. it lives in the derived
*    classes, which are compiled only when the sdk of the vendor is
*    available (see the VP_WITH_xxx macros).
*
* 2. the frames of a device are READ ONLY once they are published. a node
*    that modifies the pixels MUST allocate its own buffer (the device
*    pools are made for that), it must never write in the buffer it
*    received: the other branches of the pipeline read it too.
*
* 3. a node that needs the pixels on the host calls
*    vp_frame_meta::ensure_cpu_frame(): the picture is materialized ON
*    DEMAND, and only when it is really needed. a pipeline that stays on
*    the device never pays the price of the copy.
*
* 4. the buffer of a device is given back to its owner when the LAST
*    reference to the frame disappears (see vp_hw_frame::release). a node
*    that keeps a frame longer than the pipeline does (a tracker, for
*    instance) keeps the buffer alive too: that is the price of the zero
*    copy, and it is the price that matters on a device with a small pool
*    of buffers.
* ############################################################################
*/
namespace vp_nodes {

    // the source node of a device: it publishes the frames of a device.
    //
    // the derived classes implement the decoding (the pull of the stream
    // and the decoding of the pictures by the device). they push the frames
    // of the device with publish_hw_frame().
    class vp_hw_src_node : public vp_src_node {
    protected:
        // publish a frame of a device into the pipeline.
        //
        // the geometry of the stream is updated from the frame, and the
        // frame meta is created with the hardware frame: the picture is NOT
        // copied to the host.
        //
        // the frame meta holds a reference to the buffer of the device: the
        // buffer is given back to the device when the last reference
        // disappears.
        void publish_hw_frame(const vp_objects::vp_hw_frame_ptr& hw_frame,
                              int fps);

    public:
        vp_hw_src_node(std::string node_name,
                       int channel_index,
                       float resize_ratio = 1.0f);
        ~vp_hw_src_node() override;
    };

    // the destination node of a device: it publishes the frames of a device.
    //
    // the derived classes implement the encoding (the device encodes the
    // picture of the device and the elementary stream is sent to the
    // clients). they get the picture with pick_hw_output_frame().
    class vp_hw_des_node : public vp_des_node {
    protected:
        // pick the picture to publish, in the memory of the device.
        //
        // it returns null when the meta does not hold a picture of a device.
        //
        // the picture with the overlays is preferred when the meta holds
        // one (the hardware osd), the original picture otherwise.
        vp_objects::vp_hw_frame_ptr pick_hw_output_frame(std::shared_ptr<vp_objects::vp_frame_meta> meta) const;

        // bring the picture of the meta back to the host, when it is not
        // there yet.
        //
        // it is the fallback of the destination nodes that cannot encode
        // the pictures of a device (the ones that only know the software
        // encoder). it returns false when the picture cannot be brought
        // back.
        bool materialize_cpu_frame(std::shared_ptr<vp_objects::vp_frame_meta> meta) const;

    public:
        vp_hw_des_node(std::string node_name, int channel_index);
        ~vp_hw_des_node() override;
    };

    // the middle node that blends the overlays IN the memory of the device.
    //
    // the derived classes implement the blending with the 2d engine of the
    // device: they take the picture of the device (the background) and the
    // overlays (drawn by the host, as an alpha layer), and they ask the
    // device to blend them.
    //
    // the result is put in the hw_osd_frame member of the meta: the
    // destination node publishes it, and the original picture is left
    // untouched.
    class vp_hw_osd_node : public vp_node {
    protected:
        // blend the overlays in the device and publish the result.
        //
        // the derived classes implement it.
        //
        // it returns false when the blending failed: the caller then
        // falls back to the cpu osd.
        virtual bool blend_in_device(std::shared_ptr<vp_objects::vp_frame_meta> meta) = 0;

        virtual std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) override;

    public:
        vp_hw_osd_node(std::string node_name);
        ~vp_hw_osd_node() override;
    };
}
