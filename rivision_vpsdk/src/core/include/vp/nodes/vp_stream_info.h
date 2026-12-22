#pragma once

#include <mutex>
#include <string>
#include <memory>

namespace vp_nodes {
    /*
    * ############################################################################
    * vp_stream_info
    *
    * the description of the stream that a source node publishes: its
    * channel, the frame rate and the geometry of the ORIGINAL pictures and
    * the uri they come from.
    *
    * WHY THERE IS NO HOOKER ANYMORE:
    *
    * the info used to be pushed to a callback (vp_stream_info_hooker), and
    * the ONLY consumer of that callback was the analysis board. the board is
    * gone: a board with no screen is a file of png, and the information it
    * drew is available in a far better form (as text) from the nodes
    * themselves.
    *
    * the info is therefore a plain structure that the nodes fill and that
    * the application READS, with last_stream_info().
    * ############################################################################
    */
    struct vp_stream_info {
        int channel_index = -1;   // channel index
        int original_fps = 0;     // original fps of stream
        int original_width = 0;   // width of resolution
        int original_height = 0;  // height of resolution
        std::string uri = "";     // uri of stream
    };
}
