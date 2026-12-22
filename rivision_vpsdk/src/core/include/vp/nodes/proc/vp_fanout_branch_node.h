#ifndef VP_FANOUT_NODE_H
#define VP_FANOUT_NODE_H

#include "vp/nodes/vp_node.h"

namespace vp_nodes {

    // ------------------------------------------------------------------
    // THE FAN-OUT BRANCH.
    // ------------------------------------------------------------------
    //
    // it is ONE branch of a fan-out: it receives the frames of ONE source
    // (one real camera) and it prepares them for the branch:
    //
    //   1. it CLONES the meta, so that the branch owns its own meta: the
    //      osd node of the branch draws IN PLACE on the picture of the
    //      decoder, and two branches that share a meta would draw on the
    //      same picture.
    //
    //      the CLONE is cheap: the picture of the device is NOT copied,
    //      only the meta is (the clone shares the hardware frame).
    //
    //   2. it OVERRIDES the channel of the frame with the channel of the
    //      branch.
    //
    //   3. it STAMPS the SOURCE camera of the frame (the identity of the
    //      SCENE), so that the tracker of the detections can group the
    //      branches that carry the SAME picture.
    //
    // WHY THE CHANNEL MUST BE OVERRIDDEN:
    //
    // the detection slot is INDEXED BY CHANNEL, and the osd node reads the
    // results of the channel of the frame it draws on.
    //
    // with the fan-out, the frame of the source (channel 0) reaches the
    // branches 0, 5 and 10.  without the override, the three detectors
    // would publish their results under the channel 0, and the osd of the
    // branch 10 would read the results of the channel 10, which NOBODY
    // published: the branch 10 would draw no box at all.
    //
    // the override makes the three branches publish under the channels 0,
    // 5 and 10, and each osd reads its own.
    //
    // WHY THE SOURCE CAMERA MUST BE STAMPED:
    //
    // the channel is the identity of the STREAM, and the source camera is
    // the identity of the SCENE.
    //
    // a deployment publishes SEVERAL streams out of ONE camera, and the
    // streams are the SAME picture.  they are detected INDEPENDENTLY (each
    // branch has its own detector and its own targets), so a tracker that
    // is keyed by the CHANNEL gives THREE different ids to the same person
    // (one per stream), and a count counts him THREE times.  a tracker
    // that is keyed by the SOURCE CAMERA gives him ONE id, and the three
    // streams show it.
    //
    // the tracker of the detections is keyed by the source camera (see
    // vp_batch_infer_node::track_targets), and this node is what gives it
    // that key.
    //
    // WHY THE CLONE IS SAFE:
    //
    // the drawing of the osd takes a LEASE of the pixels of the device, and
    // the lease is EXCLUSIVE: the two branches never draw on the same
    // picture at the same time.  the meta is the only thing that is
    // duplicated.
    // ------------------------------------------------------------------
    class vp_fanout_branch_node : public vp_node {
    public:
        // the name of the node, and the channel of the branch.
        vp_fanout_branch_node(const std::string& node_name, int branch_channel);
        ~vp_fanout_branch_node();

        // the channel of the branch: it is stamped on every frame.
        int branch_channel() const { return m_branch_channel; }

        // the number of the frames that went through the branch.
        uint64_t frames() const { return m_frames; }

    protected:
        // the frame is cloned and its channel is overridden.
        std::shared_ptr<vp_objects::vp_meta>
        handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) override;

    private:
        // the channel of the branch (the index of the published stream).
        int m_branch_channel = 0;
        // the number of the frames that went through the branch.
        uint64_t m_frames = 0;
    };

} // namespace vp_nodes

#endif // VP_FANOUT_NODE_H
