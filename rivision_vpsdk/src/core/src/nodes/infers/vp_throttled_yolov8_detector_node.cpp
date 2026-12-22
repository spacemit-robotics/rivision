#include "vp/nodes/infers/vp_throttled_yolov8_detector_node.h"

namespace vp_nodes {

    vp_throttled_yolov8_detector_node::vp_throttled_yolov8_detector_node(std::string node_name,
                            std::string model_path,
                            std::string model_config_path,
                            std::string labels_path,
                            int input_width,
                            int input_height,
                            int class_id_offset,
                            float score_threshold,
                            float confidence_threshold,
                            float nms_threshold,
                            int infer_interval_ms,
                            float scale,
                            cv::Scalar mean,
                            cv::Scalar std,
                            bool swap_rb,
                            vp_infer_backend_type backend_type,
                            vp_infer_backend_config backend_config):
                            vp_yolov8_detector_node(node_name, model_path, model_config_path, labels_path,
                                                    input_width, input_height, 1, class_id_offset,
                                                    score_threshold, confidence_threshold, nms_threshold,
                                                    scale, mean, std, swap_rb,
                                                    backend_type, backend_config),
                            infer_interval_ms(infer_interval_ms) {
        this->initialized();
    }

    vp_throttled_yolov8_detector_node::~vp_throttled_yolov8_detector_node() {
        deinitialized();
    }

    void vp_throttled_yolov8_detector_node::run_infer_combinations(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch) {
        if (frame_meta_with_batch.empty()) {
            return;
        }

        // the time the inference took: it is the cost the video path of the
        // pipeline has to pay for the detection.
        const auto start = std::chrono::steady_clock::now();

        // no rate limit: every frame is inferred, the behaviour is the same
        // as the one of vp_yolov8_detector_node.
        if (infer_interval_ms <= 0) {
            inferred_count++;
            vp_yolov8_detector_node::run_infer_combinations(frame_meta_with_batch);
            last_infer_duration_us = std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now() - start).count();
            return;
        }

        vp_yolov8_detector_node::run_infer_combinations(frame_meta_with_batch);
        last_infer_duration_us = std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now() - start).count();
    }

    // the decision to infer (or to skip) is taken here, BEFORE the picture of
    // the device is brought back to the host.
    //
    // a frame that is skipped must not pay the price of the copy of the
    // picture: that copy is about 25ms for a full hd picture on a riscv
    // core, and paying it for every frame of the source limits the whole
    // pipeline to 16fps while the source runs at 30fps.
    bool vp_throttled_yolov8_detector_node::should_infer(
        const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
        (void)meta;

        // no rate limit: every frame is inferred.
        if (infer_interval_ms <= 0) {
            return true;
        }

        auto now = std::chrono::steady_clock::now();
        auto elapsed = std::chrono::duration_cast<std::chrono::milliseconds>(now - last_infer_time).count();

        if (elapsed >= infer_interval_ms) {
            // the delay is big enough: run the inference.
            last_infer_time = now;
            inferred_count++;
            return true;
        }

        // too early: the results of the last inference are reused.
        skipped_count++;
        return false;
    }

    // the results of the last inference are published in the frame that is
    // skipped: the osd keeps showing the objects, the boxes are just a bit
    // older.
    void vp_throttled_yolov8_detector_node::on_infer_skipped(
        const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
        reuse_last_targets(meta);
    }

    // copy the targets of the last inference into the current frame.
    void vp_throttled_yolov8_detector_node::reuse_last_targets(const std::shared_ptr<vp_objects::vp_frame_meta>& frame_meta) {
        if (last_targets.empty()) {
            // no result yet, there is nothing to reuse.
            return;
        }

        // the ratio between the frame the targets were computed on and the
        // current frame, it is _common_ 1 when the geometry did not change.
        float scale_x = 1.0f;
        float scale_y = 1.0f;
        if (last_frame_width > 0 && last_frame_height > 0) {
            scale_x = static_cast<float>(frame_meta->picture_width()) / last_frame_width;
            scale_y = static_cast<float>(frame_meta->picture_height()) / last_frame_height;
        }

        for (auto& target : last_targets) {
            auto copy = target->clone();

            if (scale_x != 1.0f || scale_y != 1.0f) {
                copy->x = static_cast<int>(copy->x * scale_x);
                copy->y = static_cast<int>(copy->y * scale_y);
                copy->width = static_cast<int>(copy->width * scale_x);
                copy->height = static_cast<int>(copy->height * scale_y);

                // the box is clipped to the picture.
                copy->x = std::max(copy->x, 0);
                copy->y = std::max(copy->y, 0);
                copy->width = std::min(copy->width, frame_meta->picture_width() - copy->x);
                copy->height = std::min(copy->height, frame_meta->picture_height() - copy->y);
            }

            // the frame index of the target is updated: the target belongs to
            // the current frame, even if it was computed on a previous one.
            copy->frame_index = frame_meta->frame_index;
            copy->channel_index = frame_meta->channel_index;

            frame_meta->targets.push_back(copy);
        }
    }

    // keep a copy of the decoded targets: they are reused for the frames that
    // are skipped. the decoding itself is inherited from the base class.
    void vp_throttled_yolov8_detector_node::on_targets_decoded(const std::shared_ptr<vp_objects::vp_frame_meta>& frame_meta,
                            const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& targets) {
        last_targets = targets;
        // the geometry of the ORIGINAL picture: the targets are in that
        // coordinate space, and the frames that are skipped must reuse them
        // as they are.
        last_frame_width = frame_meta->picture_width();
        last_frame_height = frame_meta->picture_height();
    }
}
