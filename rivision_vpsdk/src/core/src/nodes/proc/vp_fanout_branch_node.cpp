#include "vp/nodes/proc/vp_fanout_branch_node.h"

namespace vp_nodes {

    vp_fanout_branch_node::vp_fanout_branch_node(const std::string& node_name,
                                                 int branch_channel)
        : vp_node(node_name), m_branch_channel(branch_channel) {
        this->initialized();
    }

    vp_fanout_branch_node::~vp_fanout_branch_node() {
        deinitialized();
    }

    // ------------------------------------------------------------------
    // vp_fanout_branch_node::handle_frame_meta
    // ------------------------------------------------------------------
    //
    // the frame is CLONED, its channel is OVERRIDDEN, and its SOURCE
    // camera is STAMPED.
    //
    // WHY THE CLONE:
    //
    // the osd node of the branch draws IN PLACE on the picture of the
    // decoder: it writes the boxes in the dma memory of the device.  two
    // branches that share the same meta would draw on the same picture,
    // and the picture would carry the boxes of the other branch.
    //
    // the clone is cheap: the picture of the device is NOT copied, only the
    // meta is.  the clone shares the hardware frame (a shared pointer), so
    // the dma buffer is the same one, and the drawing of the two branches
    // is serialized by the lease of the device.
    //
    // WHY THE CHANNEL IS OVERRIDDEN:
    //
    // the detection slot is indexed by channel, and the osd node reads the
    // results of the channel of the frame it draws on.  the branch must
    // publish under ITS OWN channel, otherwise the boxes of a branch would
    // land on the picture of another one (or nowhere at all).
    // ------------------------------------------------------------------
    std::shared_ptr<vp_objects::vp_meta>
    vp_fanout_branch_node::handle_frame_meta(
        std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        if (meta == nullptr) {
            return nullptr;
        }

        // the clone: a new pointer, the same hardware frame.
        auto copy = std::dynamic_pointer_cast<vp_objects::vp_frame_meta>(meta->clone());
        if (copy == nullptr) {
            // the clone failed: the frame is dropped rather than delivered
            // with the channel of the source, which would put the boxes of
            // this branch on the picture of another one.
            return nullptr;
        }

        // the SOURCE camera is captured BEFORE the channel is overwritten:
        // it is the identity of the SCENE, and the channel is the identity
        // of the STREAM.
        //
        // it is only stamped when the frame did not already carry one: the
        // branches of a fan-out are chained (a branch may feed another
        // branch), and the FIRST branch is the one that knows the source.
        if (copy->source_channel_index < 0) {
            copy->source_channel_index = meta->channel_index;
        }
        // the channel of the branch: it is the index of the published
        // stream.
        copy->channel_index = m_branch_channel;
        // the branch id tells the parallel branches apart: they do not
        // deliver the same frame indexes (they drop different frames when
        // they are slower than the source).
        copy->branch_id = m_branch_channel;

        m_frames++;
        return copy;
    }

} // namespace vp_nodes
