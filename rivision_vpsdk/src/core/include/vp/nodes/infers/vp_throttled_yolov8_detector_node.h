#pragma once

#include <chrono>
#include <vector>

#include "vp/nodes/infers/vp_yolov8_detector_node.h"

namespace vp_nodes {
    /*
    * ############################################################################
    * vp_throttled_yolov8_detector_node.h
    *
    * a yolov8 detector that runs at a limited rate and reuses the results of
    * the previous inference for the frames it did not process.
    *
    * why: in a live video pipeline the inference is by far the most expensive
    * stage (a yolov8n inference costs ~45ms on a modern cpu core, a full hd
    * decode costs ~7ms and a full hd encode costs ~35ms). when the source
    * runs at 30fps and the inference can only sustain 20fps, the backlog
    * grows without limit. the classic symptom is a memory explosion followed
    * by an oom kill.
    *
    * two mechanisms are combined here:
    *
    * 1. RATE LIMITING: the inference only runs at most once every
    *    "infer_interval_ms" milliseconds. the frames arriving in between are
    *    not inferred at all.
    *
    * 2. RESULT REUSE: the targets of the last inference are copied into the
    *    frames that were skipped. the output stream stays smooth and the
    *    osd keeps showing the objects, the boxes are just a bit older. this
    *    is the standard trick of the industrial vision pipelines: the
    *    detection rate and the display rate are decoupled.
    *
    * the boxes of the reused targets are scaled with the ratio between the
    * size of the frame they were computed on and the size of the current
    * frame, so a change of the geometry is handled correctly.
    *
    * note: the decoding of the raw outputs of the network is NOT implemented
    * here, it is inherited from vp_yolov8_detector_node. this class only
    * adds the rate limiting and the result reuse on top of it.
    *
    * example:
    *   auto detector = std::make_shared<vp_nodes::vp_throttled_yolov8_detector_node>(
    *       "detector", "./models/model_zoo/vision/yolov8/yolov8n.onnx", "", "./coco.names", 640, 640,
    *       0, 0.25, 0.25, 0.45, 100);   // at most 10 inferences per second
    * ############################################################################
    */
    class vp_throttled_yolov8_detector_node: public vp_yolov8_detector_node {
    private:
        // the minimum delay between two inferences, in milliseconds.
        // 0 means no limit: every frame is inferred.
        int infer_interval_ms;

        // the time of the last inference.
        std::chrono::steady_clock::time_point last_infer_time;

        // the targets of the last inference, they are reused for the frames
        // that are not inferred.
        std::vector<std::shared_ptr<vp_objects::vp_frame_target>> last_targets;

        // the size of the frame the last targets were computed on, it is used
        // to rescale the boxes when the geometry changes.
        int last_frame_width = 0;
        int last_frame_height = 0;

        // the number of the frames that were not inferred.
        int skipped_count = 0;
        // the number of the inferences that were really performed.
        int inferred_count = 0;

        // the duration of the last inference, in microseconds.
        //
        // it is the cost the video path of the pipeline pays for the
        // detection: it is reported by the samples, it is the number that
        // tells whether the pipeline runs at the rate of its source.
        int64_t last_infer_duration_us = 0;

        // copy the targets of the last inference into the current frame,
        // rescaling them when the geometry changed.
        void reuse_last_targets(const std::shared_ptr<vp_objects::vp_frame_meta>& frame_meta);

    protected:
        // the throttling happens here: the inference is only run when the
        // delay since the last one is big enough, otherwise the results of
        // the last inference are reused.
        // it is the right hook for it: vp_infer_node::handle_frame_meta is
        // marked as 'final', it always ends up calling this method.
        virtual void run_infer_combinations(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch) override;

        // the decision to infer (or to skip) is taken here, BEFORE the
        // picture of the device is brought back to the host.
        //
        // it matters: a frame that is skipped must not pay the price of the
        // copy of the picture (about 25ms for a full hd picture on a riscv
        // core). the video path of the pipeline then keeps the rate of the
        // source, and only the detection runs at a lower rate.
        virtual bool should_infer(const std::shared_ptr<vp_objects::vp_frame_meta>& meta) override;

        // the results of the last inference are published in the frames that
        // are skipped.
        virtual void on_infer_skipped(const std::shared_ptr<vp_objects::vp_frame_meta>& meta) override;

        // keep a copy of the decoded targets, they are reused for the frames
        // that are skipped. the decoding itself is inherited.
        virtual void on_targets_decoded(const std::shared_ptr<vp_objects::vp_frame_meta>& frame_meta,
                                        const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& targets) override;

    public:
        vp_throttled_yolov8_detector_node(std::string node_name,
                            std::string model_path,
                            std::string model_config_path = "",
                            std::string labels_path = "",
                            int input_width = 640,
                            int input_height = 640,
                            int class_id_offset = 0,
                            float score_threshold = 0.25,
                            float confidence_threshold = 0.25,
                            float nms_threshold = 0.45,
                            int infer_interval_ms = 0,
                            float scale = 1 / 255.0,
                            cv::Scalar mean = vp_normalization::no_mean(),
                            cv::Scalar std = vp_normalization::no_std(),
                            bool swap_rb = true,
                            vp_infer_backend_type backend_type = vp_infer_backend_type::OPENCV_DNN,
                            vp_infer_backend_config backend_config = vp_infer_backend_config());
        ~vp_throttled_yolov8_detector_node();

        // the number of the frames that were skipped since the last call.
        int skipped_frames() const { return skipped_count; }
        // the number of the inferences that were performed since the last call.
        int inferred_frames() const { return inferred_count; }
        // the duration of the last inference, in microseconds.
        int64_t last_infer_duration() const { return last_infer_duration_us; }
        // reset the counters.
        void reset_counters() {
            skipped_count = 0;
            inferred_count = 0;
        }
    };
}
