#include "vp/nodes/vp_rtsp_des_base_node.h"
#include "vp/utils/vp_utils.h"

namespace vp_nodes {

    vp_rtsp_des_base_node::vp_rtsp_des_base_node(std::string node_name,
                                                 int channel_index,
                                                 std::string mount_path,
                                                 int port):
    vp_des_node(node_name, channel_index),
    mount_path(mount_path),
    port(port) {
        // the path must start with a '/', it is the path the clients use.
        if (this->mount_path.empty() || this->mount_path[0] != '/') {
            this->mount_path = "/" + this->mount_path;
        }
    }

    // publish the picture of the pipeline as an rtsp stream.
    //
    // the flow is the one of every rtsp destination node:
    //
    //   - the picture is picked (the osd canvas or the original frame) and
    //     resized to the requested size,
    //   - the stream is mounted when the FIRST picture arrives: the geometry
    //     of the stream is only known then,
    //   - the stream is RESTARTED when the geometry of the source changes:
    //     the sdp of the stream carries the geometry, it cannot be changed
    //     in place,
    //   - the picture is encoded and published to the clients.
    //
    // the picture is EITHER a matrix of the host OR a frame of a device: the
    // flow is the same, only the encoding differs (see
    // encode_and_publish and encode_and_publish_hw).
    std::shared_ptr<vp_objects::vp_meta>
    vp_rtsp_des_base_node::handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        VP_DEBUG(vp_utils::string_format("[%s] received frame meta, channel_index=>%d, frame_index=>%d",
                                        node_name.c_str(), meta->channel_index, meta->frame_index));

        // the picture to publish: the osd canvas or the original frame,
        // resized to the requested size.
        vp_rtsp_picture picture;
        if (!pick_picture(meta, picture)) {
            return vp_des_node::handle_frame_meta(meta);
        }

        const int fps = meta->fps > 0 ? meta->fps : 25;

        // the stream is mounted when the first picture arrives: the geometry
        // of the stream is only known then.
        if (!stream_mounted) {
            if (!start_stream(picture.width, picture.height, fps)) {
                VP_WARN(vp_utils::string_format("[%s] cannot start the rtsp stream", node_name.c_str()));
                return vp_des_node::handle_frame_meta(meta);
            }
        }

        // the geometry of the stream may change when the source changes.
        if (picture.width != stream_width || picture.height != stream_height) {
            VP_WARN(vp_utils::string_format("[%s] the geometry of the stream changed (%dx%d -> %dx%d), the stream is restarted",
                                            node_name.c_str(), stream_width, stream_height, picture.width, picture.height));
            stop_stream();
            if (!start_stream(picture.width, picture.height, fps)) {
                VP_WARN(vp_utils::string_format("[%s] cannot start the rtsp stream", node_name.c_str()));
                return vp_des_node::handle_frame_meta(meta);
            }
        }

        if (picture.on_device()) {
            // the picture lives in the memory of a device: the encoder of
            // the device reads it through its file descriptor, the picture
            // never comes back to the host.
            encode_and_publish_hw(picture.hw, fps);
        }
        else {
            encode_and_publish(picture.cpu, fps);
        }

        // for general works defined in base class
        return vp_des_node::handle_frame_meta(meta);
    }

    // pick the picture to publish.
    //
    // the picture of the device is preferred when the meta holds one: it
    // means that the pipeline runs on an accelerator, and the picture must
    // NOT be copied to the host (the copy would defeat the whole point of
    // the hardware path).
    //
    // the picture of the host is used otherwise.
    bool vp_rtsp_des_base_node::pick_picture(std::shared_ptr<vp_objects::vp_frame_meta> meta,
                                              vp_rtsp_picture& out) const {
        if (meta == nullptr) {
            return false;
        }

        // the picture of the device: the one with the overlays when the
        // hardware osd blended them, the decoded one otherwise.
        vp_objects::vp_hw_frame_ptr hw = meta->hw_osd_frame != nullptr
            ? meta->hw_osd_frame
            : meta->hw_frame;

        if (hw != nullptr) {
            out.hw = hw;
            out.width = hw->width;
            out.height = hw->height;
            return out.width > 0 && out.height > 0;
        }

        // the picture of the host: the osd canvas or the original frame,
        // resized to the requested size.
        out.cpu = pick_output_frame(meta, common_config.use_osd, common_config.resolution_w_h);
        if (out.cpu.empty()) {
            return false;
        }
        out.width = out.cpu.cols;
        out.height = out.cpu.rows;
        return true;
    }

    // encode the picture of a device and publish it to the clients.
    //
    // the default implementation refuses: a node that does not know how to
    // encode the buffers of a device must not publish them as if they were
    // pictures of the host.
    bool vp_rtsp_des_base_node::encode_and_publish_hw([[maybe_unused]] const vp_objects::vp_hw_frame_ptr& picture, [[maybe_unused]] int fps) {
        VP_ERROR(vp_utils::string_format(
            "[%s] this destination node cannot encode the pictures of a device", node_name.c_str()));
        return false;
    }

    // the url the stream is published at.
    //
    // the address is 127.0.0.1 and not localhost: a client that resolves
    // localhost to the ipv6 loopback would not reach the server, which
    // listens on the ipv4 one.
    std::string vp_rtsp_des_base_node::stream_url() const {
        return vp_utils::string_format("rtsp://127.0.0.1:%d%s", port, mount_path.c_str());
    }

    std::string vp_rtsp_des_base_node::to_string() {
        return stream_url();
    }
}
