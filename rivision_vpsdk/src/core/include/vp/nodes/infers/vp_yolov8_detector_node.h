#pragma once

#include <vector>

#include "vp/nodes/vp_primary_infer_node.h"

namespace vp_nodes {
    /*
    * ############################################################################
    * vp_yolov8_detector_node.h
    *
    * a yolov8 detector running on the opencv::dnn backend.
    *
    * the output layout of a yolov8 model is:
    *
    *     [1, 4 + num_classes, num_anchors]
    *
    * the 4 first rows hold the box of every anchor in the coordinate space of
    * the network input (cx, cy, w, h), the other rows hold the score of every
    * class. it differs from the layout of a yolov5 model, which is
    * [1, num_anchors, 5 + num_classes], so the two models need two different
    * postprocessing implementations.
    *
    * the decoding of the raw outputs (anchor decoding + nms + target
    * creation) is implemented once, in decode_targets(...), and it is reused
    * by the derived classes (see vp_throttled_yolov8_detector_node, which
    * decodes the same way but at a limited rate). the derived classes only
    * have to say what to do with the decoded targets, through the
    * on_targets_decoded(...) hook.
    *
    * example:
    *   auto detector = std::make_shared<vp_nodes::vp_yolov8_detector_node>(
    *       "yolov8_detector", "./models/model_zoo/vision/yolov8/yolov8n.onnx", "./models/model_zoo/vision/yolov8/coco.names");
    * ############################################################################
    */
    class vp_yolov8_detector_node: public vp_primary_infer_node {
    protected:
        // the score threshold, it is kept for the compatibility of the
        // constructor signature. the filtering is driven by the confidence
        // threshold, which is the score of the best class of an anchor.
        float score_threshold;
        float confidence_threshold;
        float nms_threshold;
        // the number of the classes of the model, it is deduced from the
        // shape of the output of the network.
        int num_classes = 0;
        // the number of the anchors of the model, it is deduced from the
        // shape of the output of the network.
        int num_anchors = 0;

        // decode the raw outputs of the network into the targets of every
        // frame of the batch.
        //
        // the decoding is the whole yolov8 specific part: the anchor
        // decoding, the letterbox undo, the clipping and the nms. it is
        // factored out of the postprocess so that the derived classes do not
        // have to copy it.
        //
        // out_targets_per_frame receives, for every frame of the batch, the
        // targets that were decoded for it. the caller decides what to do
        // with them: the base class publishes them in the frame meta, the
        // throttled class also keeps them for the frames it skips.
        void decode_targets(const std::vector<cv::Mat>& raw_outputs,
                            const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch,
                            std::vector<std::vector<std::shared_ptr<vp_objects::vp_frame_target>>>& out_targets_per_frame);

        // called for every frame of the batch, right after its targets have
        // been decoded. the base class does nothing with it, the derived
        // classes use it to keep a copy of the targets.
        virtual void on_targets_decoded(const std::shared_ptr<vp_objects::vp_frame_meta>& frame_meta,
                                        const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& targets);

        virtual void postprocess(const std::vector<cv::Mat>& raw_outputs, const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch) override;

        // the detector works on a RESIZED copy of the picture: the picture of
        // a device is read directly at the resolution of the network input.
        //
        // it matters a lot on a board: reading a full hd picture costs about
        // 25ms on a riscv core, and the pipeline is then limited to 16fps
        // while the source runs at 30fps.
        //
        // the boxes are scaled back to the geometry of the original picture
        // when they are decoded (see decode_targets).
        virtual bool needs_full_resolution_picture() const override {
            return false;
        }

        // the size the picture is read at: the size of the network input.
        virtual cv::Size wanted_picture_size() const override {
            return cv::Size(input_width, input_height);
        }
    public:
        vp_yolov8_detector_node(std::string node_name,
                            std::string model_path,
                            std::string model_config_path = "",
                            std::string labels_path = "",
                            int input_width = 640,
                            int input_height = 640,
                            int batch_size = 1,
                            int class_id_offset = 0,
                            float score_threshold = 0.25,
                            float confidence_threshold = 0.25,
                            float nms_threshold = 0.45,
                            float scale = 1 / 255.0,
                            cv::Scalar mean = vp_normalization::no_mean(),
                            cv::Scalar std = vp_normalization::no_std(),
                            bool swap_rb = true,
                            vp_infer_backend_type backend_type = vp_infer_backend_type::OPENCV_DNN,
                            vp_infer_backend_config backend_config = vp_infer_backend_config());
        ~vp_yolov8_detector_node();
    };
}
