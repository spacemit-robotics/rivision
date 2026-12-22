#pragma once

#include <string>

#include <opencv2/core.hpp>

#include "vp/nodes/vp_node.h"
#include "vp/nodes/vp_stream_status.h"

namespace vp_nodes {
    // base class for des nodes, end point of meta/pipeline.
    class vp_des_node: public vp_node {
    private:
        // cache for stream status at current des node.
        //
        // it is written by the handle thread of the node and read by the
        // application, so the mutex protects it.
        mutable std::mutex stream_status_lock;
        vp_stream_status stream_status;

        // period(ms) to calculate output fps
        int fps_epoch = 500;
        int fps_counter = 0;
        std::chrono::system_clock::time_point fps_last_time;
    protected:
        // do nothing in des nodes
        virtual void dispatch_run() override final;
        // sample implementation, return nullptr in all des nodes.
        virtual std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) override; 
        // sample implementation, return nullptr in all des nodes.
        virtual std::shared_ptr<vp_objects::vp_meta> handle_control_meta(std::shared_ptr<vp_objects::vp_control_meta> meta) override;

        // pick the picture to publish: the osd canvas if it is not empty and if
        // the osd flag is set, the original frame otherwise.
        //
        // the rule is identical in every des node, so it lives in the base
        // class: a copy of it in every derived class is a copy/paste risk,
        // not a feature.
        cv::Mat pick_output_frame(const std::shared_ptr<vp_objects::vp_frame_meta>& meta, bool use_osd) const;
        // the same picture, resized to the given size. if the size is not set
        // (0 x 0), the picture is returned as it is.
        cv::Mat pick_output_frame(const std::shared_ptr<vp_objects::vp_frame_meta>& meta, bool use_osd,
                                  vp_objects::vp_size resolution_w_h) const;

        // protected as it can't be instanstiated directly.        
        vp_des_node(std::string node_name, int channel_index);
    public:
        ~vp_des_node();

        virtual vp_node_type node_type() override;

        // the status of the stream that leaves this node: the frame rate it
        // publishes, the latency of its frames and their geometry.
        //
        // it is a snapshot: the values are the ones of the last frame that
        // went through the node.
        vp_stream_status last_stream_status() const {
            std::lock_guard<std::mutex> guard(stream_status_lock);
            return stream_status;
        }

        // the frame rate that leaves this node, in frames per second.
        float output_fps() const {
            return last_stream_status().fps;
        }

        // the latency of the frames that leave this node, in milliseconds.
        int output_latency_ms() const {
            return last_stream_status().latency;
        }

        int channel_index;
    };
}
