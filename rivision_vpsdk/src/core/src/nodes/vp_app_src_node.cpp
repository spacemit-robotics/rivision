#include <chrono>

#include "vp/nodes/vp_app_src_node.h"

namespace vp_nodes {
    vp_app_src_node::vp_app_src_node(std::string node_name,
                        int channel_index,
                        int fps):vp_src_node(node_name, channel_index, 1.0),
                        app_fps(fps > 0 ? fps : 1) {
        // THE RATE OF THE STREAM IS DECLARED HERE.
        //
        // the frame meta carries the rate of the source, and the nodes that
        // merge several branches use it to know how old a result is (see
        // vp_multi_model_fusion_node): the age of a result is the number of
        // the frames that were published since it was computed, times the
        // period of the source.
        //
        // the rate used to be a hardcoded 1, and EVERY result was then
        // considered to be one THOUSAND milliseconds old: the fusion node
        // dropped all of them and a pipeline that worked perfectly reported
        // no result at all. the rate of the source is therefore a parameter
        // of the node now.
        original_fps = app_fps;
        this->initialized();
    }

    vp_app_src_node::~vp_app_src_node() {
        deinitialized();
    }

    // host code acts as previous node, call vp_node::meta_flow(...)
    bool vp_app_src_node::push_frames(std::vector<cv::Mat> frames) {
        return push_frames(std::move(frames), 0);
    }

    // the push of the frames WITH their timestamp.
    bool vp_app_src_node::push_frames(std::vector<cv::Mat> frames, uint64_t pts_us) {
        // vp_app_src_node not working
        if (!gate.is_open()) {
            VP_WARN(vp_utils::string_format("[%s] is not working!", node_name.c_str()));
            return false;
        }
        
        if (frames.size() == 0) {
            return false;
        }

        // MUST have the same size
        auto size_warn = [this]() {
            VP_WARN(vp_utils::string_format("[%s] frames to be pushed MUST have the same size!", this->node_name.c_str()));
        };
        auto w = frames[0].cols;
        auto h = frames[0].rows;
        for (auto& f: frames) {
            if (f.cols != w || f.rows != h) {
                size_warn();
                return false;
            }
        }

        if (original_height != 0 && original_height != h) {
            size_warn();
            return false;
        }

        if (original_width != 0 && original_width != w) {
            size_warn();
            return false;
        }

        // initialize video properties
        if (original_width == 0 || original_height == 0 || original_fps == 0) {    
            original_width = w;
            original_height = h;
            // the rate of the source is the one the node was built with: it
            // is a parameter of the constructor, it is NOT a constant.
            original_fps = app_fps;
        }
        // the description of the stream is published to the application.
        vp_stream_info stream_info {channel_index, original_fps, original_width, original_height, to_string()};
        publish_stream_info(stream_info);

        // the timestamp of the frames.
        //
        // the application may give one (the timestamp of the picture it
        // pushes), and the sdk stamps the frame itself when it does not.
        const uint64_t stamp = (pts_us != 0)
            ? pts_us
            : static_cast<uint64_t>(std::chrono::duration_cast<std::chrono::microseconds>(
                  std::chrono::steady_clock::now().time_since_epoch()).count());

        for (auto& f: frames) {
            frame_index++;
            auto frame = f.clone();  // cv::Mat::clone() inside pipeline
            // create frame meta and meta flow like previous node
            auto in_meta = std::make_shared<vp_objects::vp_frame_meta>(frame, frame_index, channel_index, original_width, original_height, original_fps);
            // the timestamp travels with the frame: the detectors stamp
            // their results with it, and the application receives the age
            // of every result.
            in_meta->pts_us = stamp;

            vp_node::meta_flow(in_meta);
        }
        return true;
    }

    void vp_app_src_node::handle_run() {
        // call vp_node::handle_run() since we assume vp_app_src_node has virtual previous node (from host code)
        vp_node::handle_run();
    }

    std::shared_ptr<vp_objects::vp_meta> vp_app_src_node::handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        return vp_node::handle_frame_meta(meta);
    }

    std::shared_ptr<vp_objects::vp_meta> vp_app_src_node::handle_control_meta(std::shared_ptr<vp_objects::vp_control_meta> meta) {
        return vp_node::handle_control_meta(meta);
    }
}