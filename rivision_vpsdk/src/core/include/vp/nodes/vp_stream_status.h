#pragma once

#include <string>
#include <memory>

namespace vp_nodes {
    /*
    * ############################################################################
    * vp_stream_status
    *
    * the status of a stream at the point where it leaves the pipeline.
    *
    * it is computed by the des nodes (see vp_des_node), which are the end
    * points of the pipes: the frame rate that is published, the latency of
    * the frames and their geometry.
    *
    * WHY THERE IS NO HOOKER ANYMORE:
    *
    * the status used to be pushed to a callback (vp_stream_status_hooker),
    * and the ONLY consumer of that callback was the analysis board, a
    * picture of the pipeline that the board rendered. the board is gone: a
    * board with no screen is a file of png, and the numbers it drew are
    * available in a far better form (as text, with ten times more
    * information) from the nodes themselves.
    *
    * the status is therefore a plain structure that the nodes fill and that
    * the application READS, with last_stream_status(). a callback that
    * nobody listens to is a cost on the hot path of every frame.
    * ############################################################################
    */
    struct vp_stream_status {
        int channel_index = -1;  // channel index
        int frame_index = -1;    // latest frame index
        int latency = 0;         // latency(ms) relative to src node

        float fps = 0;           // output fps of stream, maybe it is not equal to original_fps
        int width = 0;           // output width of stream, maybe it is not equal to original_width
        int height = 0;          // output height of stream, maybe it is not equal to original_height
        std::string direction;   // where the stream goes to
    };
}
