#include "vp/nodes/infers/vp_yolov8_detector_node.h"

#include "vp/nodes/infers/vp_yolov8_decode.h"

namespace vp_nodes {

    vp_yolov8_detector_node::vp_yolov8_detector_node(std::string node_name,
                            std::string model_path,
                            std::string model_config_path,
                            std::string labels_path,
                            int input_width,
                            int input_height,
                            int batch_size,
                            int class_id_offset,
                            float score_threshold,
                            float confidence_threshold,
                            float nms_threshold,
                            float scale,
                            cv::Scalar mean,
                            cv::Scalar std,
                            bool swap_rb,
                            vp_infer_backend_type backend_type,
                            vp_infer_backend_config backend_config):
                            vp_primary_infer_node(node_name, model_path, model_config_path, labels_path,
                                                    input_width, input_height, batch_size, class_id_offset,
                                                    scale, mean, std, swap_rb,
                                                    false,
                                                    backend_type, backend_config),
                            score_threshold(score_threshold),
                            confidence_threshold(confidence_threshold),
                            nms_threshold(nms_threshold) {
        this->initialized();
    }

    vp_yolov8_detector_node::~vp_yolov8_detector_node() {
        deinitialized();
    }

    // decode the raw outputs of the network into the targets of every frame
    // of the batch. this is the whole yolov8 specific part of the
    // postprocessing.
    //
    // the decoding itself lives in vp_yolov8_decode.cpp: it is shared with
    // the tensorrt nodes so that there is only one implementation of it in
    // the whole code base.
    void vp_yolov8_detector_node::decode_targets(const std::vector<cv::Mat>& raw_outputs,
                            const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch,
                            std::vector<std::vector<std::shared_ptr<vp_objects::vp_frame_target>>>& out_targets_per_frame) {
        out_targets_per_frame.clear();

        if (raw_outputs.empty()) {
            return;
        }

        // the parameters of the decoding.
        vp_yolov8_decode_params params;
        params.input_width = input_width;
        params.input_height = input_height;
        params.confidence_threshold = confidence_threshold;
        params.nms_threshold = nms_threshold;
        params.class_id_offset = class_id_offset;
        params.labels = labels;

        // the output of a yolov8 model is a 3D matrix:
        //
        //     [batch, 4 + num_classes, num_anchors]
        //
        // the geometry of the model is deduced from it, it is needed to know
        // where the boxes and the scores are.
        //
        // the output is looked up BY NAME: the inference backends do not
        // order their outputs the same way (the cv::dnn backend sorts them
        // alphabetically, the onnxruntime backend keeps the order of the
        // model), an access by index would decode the wrong tensor.
        const int output_index = find_output_index_or("output0", 0);
        if (output_index < 0 || static_cast<size_t>(output_index) >= raw_outputs.size()) {
            VP_ERROR(vp_utils::string_format("[%s] the model does not have the expected 'output0' output",
                                            node_name.c_str()));
            return;
        }

        // the number of the classes and of the anchors of the model.
        const cv::Mat& output = raw_outputs[output_index];
        if (output.dims != 3) {
            VP_ERROR(vp_utils::string_format("[%s] the output of the model is not a 3D matrix", node_name.c_str()));
            return;
        }
        if (num_classes == 0 || num_anchors == 0) {
            num_classes = output.size[1] - 4;
            num_anchors = output.size[2];
            VP_DEBUG(vp_utils::string_format("[%s] the model holds %d classes and %d anchors",
                                             node_name.c_str(), num_classes, num_anchors));
        }

        // the decoding is done frame by frame: the geometry of the picture
        // can change from one frame of the batch to the next one.
        for (size_t i = 0; i < frame_meta_with_batch.size(); i++) {
            auto& frame_meta = frame_meta_with_batch[i];

            // the picture the inference worked on.
            //
            // it is the picture of the meta for the pipelines that run on
            // the host. it is a RESIZED copy of the picture of the device
            // for the pipelines that read the picture of a device directly
            // at the resolution of the network input (see
            // vp_infer_node::wanted_picture_size).
            const cv::Mat picture = frame_meta->inference_picture();

            std::vector<vp_yolov8_detection> detections;
            if (!vp_yolov8_decode(raw_outputs, last_output_names, "output0",
                                  picture.cols, picture.rows,
                                  params, detections)) {
                VP_ERROR(vp_utils::string_format("[%s] the decoding of the output failed", node_name.c_str()));
                return;
            }

            // the boxes are decoded in the coordinate space of the picture
            // the inference worked on. they must be scaled back to the
            // geometry of the ORIGINAL picture, which is the one the osd
            // nodes draw on.
            //
            // it matters when the picture was resized for the inference: the
            // picture of a full hd stream is read at 640x640, the boxes of
            // that picture are then scaled by the ratio between the two
            // geometries.
            //
            // it is NOT applied when the inference worked on the picture of
            // the meta itself: the boxes are then already in the coordinate
            // space of the picture of the pipeline, which is the historical
            // behaviour.
            float box_scale_x = 1.0f;
            float box_scale_y = 1.0f;
            if (!frame_meta->infer_frame.empty()) {
                const int original_width = frame_meta->picture_width();
                const int original_height = frame_meta->picture_height();
                if (original_width > 0 && original_height > 0 &&
                    picture.cols > 0 && picture.rows > 0 &&
                    (original_width != picture.cols || original_height != picture.rows)) {
                    box_scale_x = static_cast<float>(original_width) / picture.cols;
                    box_scale_y = static_cast<float>(original_height) / picture.rows;
                }
            }

            // the targets of the frame are created and published in the
            // frame meta.
            std::vector<std::shared_ptr<vp_objects::vp_frame_target>> targets_of_this_frame;
            for (const auto& detection : detections) {
                const int box_x = static_cast<int>(detection.x * box_scale_x);
                const int box_y = static_cast<int>(detection.y * box_scale_y);
                const int box_width = static_cast<int>(detection.width * box_scale_x);
                const int box_height = static_cast<int>(detection.height * box_scale_y);

                auto target = std::make_shared<vp_objects::vp_frame_target>(
                    box_x, box_y, box_width, box_height,
                    detection.class_id, detection.score, frame_meta->frame_index,
                    frame_meta->channel_index, detection.label);

                frame_meta->targets.push_back(target);
                targets_of_this_frame.push_back(target);
            }

            // the targets of the frame are reported to the caller, it decides
            // what to do with them.
            out_targets_per_frame.push_back(targets_of_this_frame);
        }
    }

    // the base class does not need the decoded targets, it publishes them
    // directly in the frame meta.
    void vp_yolov8_detector_node::on_targets_decoded(const std::shared_ptr<vp_objects::vp_frame_meta>& frame_meta,
                            const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& targets) {
        (void)frame_meta;
        (void)targets;
    }

    void vp_yolov8_detector_node::postprocess(const std::vector<cv::Mat>& raw_outputs, const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch) {
        std::vector<std::vector<std::shared_ptr<vp_objects::vp_frame_target>>> decoded;
        decode_targets(raw_outputs, frame_meta_with_batch, decoded);

        // the hook is called for every frame of the batch, so that the
        // derived classes can keep a copy of the targets they need.
        for (size_t i = 0; i < decoded.size() && i < frame_meta_with_batch.size(); i++) {
            on_targets_decoded(frame_meta_with_batch[i], decoded[i]);
        }
    }
}
