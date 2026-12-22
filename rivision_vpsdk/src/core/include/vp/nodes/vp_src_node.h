#pragma once

#include "vp/nodes/vp_node.h"
#include "vp/nodes/vp_stream_info.h"
#include "vp/excepts/vp_not_implemented_error.h"
#include "vp/excepts/vp_invalid_calling_error.h"
#include "vp/utils/vp_gate.h"

namespace vp_nodes {
    // base class for src nodes, start point of meta/pipeline
    class vp_src_node: public vp_node {
    private:
        /* data */
        // the description of the stream that this node publishes.
        //
        // it is written by the handle thread of the node and read by the
        // application, so the mutex protects it.
        mutable std::mutex stream_info_lock;
        vp_stream_info stream_info;
    
    protected:
        // force re-implemetation in child class
        virtual void handle_run() override;
        // force ignored in child class
        virtual std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) override; 
        // force ignored in child class
        virtual std::shared_ptr<vp_objects::vp_meta> handle_control_meta([[maybe_unused]] std::shared_ptr<vp_objects::vp_control_meta> meta) override;

        // protected as it can't be instanstiated directly.
        vp_src_node(std::string node_name, 
                    int channel_index, 
                    float resize_ratio = 1.0);

        // basic stream info
        int original_fps = -1;
        int original_width = 0;
        int original_height = 0;

        // basic channel info
        int frame_index;
        int channel_index;
        float resize_ratio;

        // control to work or not
        // all derived class need depend on the value to check if work or not (start/stop)
        vp_utils::vp_gate gate;

        // resize a decoded frame to the ratio of the node and build the
        // frame meta of it.
        //
        // why:
        //
        // the resize (or the clone when the ratio is 1), the update of the
        // size of the video and the creation of the frame meta are the SAME
        // for every source: this helper holds ONE implementation of them.
        // the derived classes call it and push the meta.
        std::shared_ptr<vp_objects::vp_frame_meta> build_frame_meta(const cv::Mat& frame,
                                                                    int fps,
                                                                    int& video_width,
                                                                    int& video_height);

        // new logic for sending dead flag
        virtual void deinitialized() override;

        // record the description of the stream that this node publishes.
        //
        // it is called by the derived classes when they know the origin of
        // the stream (the uri, the frame rate and the geometry of the
        // original pictures).
        void publish_stream_info(const vp_stream_info& info) {
            std::lock_guard<std::mutex> guard(stream_info_lock);
            stream_info = info;
        }
    public:
        ~vp_src_node();

        virtual vp_node_type node_type() override;

        // start signal to pipeline
        void start();
        // stop signal to pipeline
        void stop();
        // speak signal to the pipeline (each node print some message such as current status)
        void speak();

        int get_original_fps() const;
        int get_original_width() const;
        int get_original_height() const;

        // the description of the stream that this node publishes: its
        // channel, the frame rate and the geometry of the original
        // pictures, and the uri they come from.
        //
        // it is a snapshot: the values are the ones of the last frame that
        // went through the node.
        vp_stream_info last_stream_info() const {
            std::lock_guard<std::mutex> guard(stream_info_lock);
            return stream_info;
        }
    };
    
}