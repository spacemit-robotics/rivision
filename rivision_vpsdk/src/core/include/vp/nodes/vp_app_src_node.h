
#pragma once

#include "vp/nodes/vp_src_node.h"

namespace vp_nodes {
    // app src node, receive image data from external host code.
    class vp_app_src_node: public vp_src_node
    {
    private:
    protected:
        // just call vp_node::handle_run to ignore vp_src_node::handle_run
        virtual void handle_run() override;
        // just call vp_node::handle_frame_meta to ignore vp_src_node::handle_frame_meta
        virtual std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) override; 
        // just call vp_node::handle_control_meta to ignore vp_src_node::handle_control_meta
        virtual std::shared_ptr<vp_objects::vp_meta> handle_control_meta(std::shared_ptr<vp_objects::vp_control_meta> meta) override;

    public:
        vp_app_src_node(std::string node_name,
                        int channel_index,
                        int fps = 1);
        ~vp_app_src_node();

        // push frames into pipeline
        // size of frame MUST be the same as the first time pushing to pipeline
        bool push_frames(std::vector<cv::Mat> frames);

        // ----------------------------------------------------------------
        // the push of the frames WITH THEIR TIMESTAMP.
        // ----------------------------------------------------------------
        //
        // the timestamp is the one of the PICTURE (the ImageView::pts_us
        // of the sdk), and it is carried by the frame meta so that the
        // results of the detections are stamped with the time of the
        // picture they were made on.
        //
        // a push of 0 means "the sdk stamps the frame itself": the
        // timestamp is then the steady clock, and it is what the
        // applications that do not care about the timing expect.
        bool push_frames(std::vector<cv::Mat> frames, uint64_t pts_us);

    private:
        // the rate of the stream that the host pushes.
        //
        // it is carried by the frame meta, and the nodes that merge several
        // branches (vp_multi_model_fusion_node) use it to compute the age of
        // a result: the age is the number of the frames that were published
        // since the result was computed, times the period of the source.
        //
        // it used to be a hardcoded 1: the period was then 1000ms and every
        // result of every branch was dropped as too old.
        int app_fps = 1;
    };
}