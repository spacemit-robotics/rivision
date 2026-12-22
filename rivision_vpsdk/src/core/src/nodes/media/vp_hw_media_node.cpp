#include "vp/nodes/media/vp_hw_media_node.h"

namespace vp_nodes {

    // ---------------------------------------------------------------------------
    // vp_hw_src_node
    // ---------------------------------------------------------------------------

    vp_hw_src_node::vp_hw_src_node(std::string node_name,
                                   int channel_index,
                                   float resize_ratio):
        vp_src_node(node_name, channel_index, resize_ratio) {
    }

    vp_hw_src_node::~vp_hw_src_node() {
    }

    // publish a frame of a device into the pipeline.
    //
    // the picture is NOT copied: the frame meta holds the description of
    // the buffer of the device, and the buffer is given back to the device
    // when the last reference to the meta disappears.
    void vp_hw_src_node::publish_hw_frame(const vp_objects::vp_hw_frame_ptr& hw_frame,
                                          int fps) {
        if (hw_frame == nullptr) {
            return;
        }

        // the geometry of the stream is the geometry of the frame of the
        // device: the pipeline must know it, even though the picture is not
        // on the host.
        this->original_width = hw_frame->width;
        this->original_height = hw_frame->height;
        this->original_fps = fps;

        this->frame_index++;

        // the frame meta is created with the hardware frame: the frame
        // member is left empty, the picture has not been copied.
        auto meta = std::make_shared<vp_objects::vp_frame_meta>(hw_frame,
                                                                 this->frame_index,
                                                                 this->channel_index,
                                                                 hw_frame->width,
                                                                 hw_frame->height,
                                                                 fps);

        // the frame of the device is published like any other meta.
        this->push_meta(meta);
    }

    // ---------------------------------------------------------------------------
    // vp_hw_des_node
    // ---------------------------------------------------------------------------

    vp_hw_des_node::vp_hw_des_node(std::string node_name, int channel_index):
        vp_des_node(node_name, channel_index) {
    }

    vp_hw_des_node::~vp_hw_des_node() {
    }

    // pick the picture to publish, in the memory of the device.
    //
    // the picture with the overlays is preferred when the meta holds one:
    // the hardware osd put it there.
    vp_objects::vp_hw_frame_ptr vp_hw_des_node::pick_hw_output_frame(std::shared_ptr<vp_objects::vp_frame_meta> meta) const {
        if (meta == nullptr) {
            return nullptr;
        }
        if (meta->hw_osd_frame != nullptr) {
            return meta->hw_osd_frame;
        }
        return meta->hw_frame;
    }

    // bring the picture of the meta back to the host.
    //
    // it is the fallback of the destination nodes that cannot encode the
    // pictures of a device. the copy is the price of the fallback: it is
    // paid only by the pipelines that really need it.
    bool vp_hw_des_node::materialize_cpu_frame(std::shared_ptr<vp_objects::vp_frame_meta> meta) const {
        if (meta == nullptr) {
            return false;
        }
        return meta->ensure_cpu_frame();
    }

    // ---------------------------------------------------------------------------
    // vp_hw_osd_node
    // ---------------------------------------------------------------------------

    vp_hw_osd_node::vp_hw_osd_node(std::string node_name):
        vp_node(node_name) {
    }

    vp_hw_osd_node::~vp_hw_osd_node() {
    }

    // blend the overlays in the memory of the device.
    //
    // the result is put in the hw_osd_frame member of the meta: the
    // destination node publishes it, and the original picture is left
    // untouched.
    std::shared_ptr<vp_objects::vp_meta>
    vp_hw_osd_node::handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        if (meta == nullptr) {
            return nullptr;
        }
        // the blending needs a picture of a device: without one, the node
        // does nothing (the cpu osd node of the pipeline does the job).
        if (meta->hw_frame == nullptr) {
            return meta;
        }
        // the overlays have already been blended in the device.
        if (meta->hw_osd_frame != nullptr) {
            return meta;
        }
        if (!blend_in_device(meta)) {
            return meta;
        }
        return meta;
    }
}
