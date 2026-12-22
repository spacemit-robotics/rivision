#pragma once

#include <opencv2/core.hpp>
#include <string>
#include <vector>

namespace vp_nodes {

    /*
    * ############################################################################
    * vp_yolov8_decode.h
    *
    * the decoding of the raw outputs of a yolov8 model.
    *
    * why:
    *
    * the decoding of a yolov8 model is the part of the inference that is the
    * most expensive on the cpu and the most error prone: it reads the 4
    * coordinates of every anchor, it takes the best class of every anchor,
    * it undoes the letterbox and it applies the non maximum suppression.
    *
    * it existed twice in videopipe:
    *
    *   - in vp_yolov8_detector_node, on the cpu, for the cv::dnn and the
    *     onnxruntime backends.
    *   - in the third party tensorrt library (third_party/trt_yolov8), in
    *     cuda, for the standalone tensorrt engines.
    *
    * the two copies drifted: the cuda one decodes the boxes in the
    * coordinate space of the network input and the cpu one in the
    * coordinate space of the picture, and the nms thresholds are not the
    * same.
    *
    * this component holds ONE implementation of the decoding. the tensorrt
    * nodes use it too: the raw tensor of the network is decoded by the very
    * same code as the one of the other backends, and the difference between
    * the backends is only the number of the tensors.
    *
    * the layout of the output of a yolov8 model is:
    *
    *     [batch, 4 + num_classes, num_anchors]
    *
    * the 4 first rows hold the box of the anchor (the center and the size,
    * in the coordinate space of the network input), the other ones hold the
    * score of every class. a yolov8 model does not carry an objectness
    * score: the score of the class is the score of the object.
    * ############################################################################
    */

    // the parameters of the decoding of a yolov8 model.
    struct vp_yolov8_decode_params {
        // the size of the input of the network. the boxes are in this
        // coordinate space, they are scaled back to the size of the picture.
        int input_width = 640;
        int input_height = 640;

        // the boxes whose score is below this value are dropped before the
        // nms.
        float confidence_threshold = 0.25f;

        // the threshold of the non maximum suppression.
        float nms_threshold = 0.45f;

        // the maximum number of boxes that are kept, per picture. 0 means
        // "no limit" (the historical behaviour).
        //
        // WHY IT BELONGS HERE AND NOT ONLY IN THE APPLICATION:
        //
        // the cap must be applied AFTER the nms -- the nms is what decides
        // which boxes survive -- and the boxes that the nms returns are the
        // best ones, so the cap is a truncation of the sorted list. an
        // application that truncated before the nms would keep the wrong
        // boxes, and one that has no cap at all sends thousands of boxes
        // over the wire for a picture of noise.
        int max_det = 0;

        // true to suppress per CLASS (two overlapping objects of different
        // classes are two objects), false for the class agnostic behaviour
        // of cv::dnn::NMSBoxes.
        //
        // THE DEFAULT IS THE HISTORICAL ONE: the class agnostic suppression
        // is what the sdk did before this field existed, and a default that
        // changed the boxes of every existing pipeline would be a silent
        // behaviour change. the deployment that wants the per class
        // suppression (deepgo does: sweepd suppresses per class) turns it on.
        bool nms_per_class = false;

        // the offset that is added to the class ids. several detectors may
        // live in the same pipeline, the offset keeps their class ids
        // unique.
        int class_id_offset = 0;

        // the labels of the classes. the label of a class id is empty when
        // the labels are not there.
        std::vector<std::string> labels;
    };

    // the result of the decoding of one image of the batch.
    struct vp_yolov8_detection {
        // the box, in the coordinate space of the picture.
        int x = 0;
        int y = 0;
        int width = 0;
        int height = 0;
        // the class and the score of the box.
        int class_id = 0;
        float score = 0.0f;
        // the label of the class.
        std::string label;
    };

    // decode the raw outputs of a yolov8 model.
    //
    // the output tensor is looked up BY NAME in the raw_outputs vector, the
    // engines do not order their outputs the same way.
    //
    // the picture_width and the picture_height are the geometry of the
    // picture the boxes must be expressed in. the boxes are clipped to it.
    //
    // returns false when the output is not there or when its layout is not
    // the expected one.
    bool vp_yolov8_decode(const std::vector<cv::Mat>& raw_outputs,
                          const std::vector<std::string>& output_names,
                          const std::string& output_name,
                          int picture_width,
                          int picture_height,
                          const vp_yolov8_decode_params& params,
                          std::vector<vp_yolov8_detection>& detections);

    // the decoding of a WHOLE batch of pictures.
    //
    // why:
    //
    // the batched models produce one tensor for the whole batch:
    //
    //     [batch, 4 + num_classes, num_anchors]
    //
    // the number of the detections of every picture is DIFFERENT (the nms
    // removes a different number of boxes in every picture), so the
    // detections of the batch CANNOT be split by the arithmetic afterwards:
    // the boundaries must be known by the decoder itself.
    //
    // this function decodes the batch ONCE and returns the detections of
    // every picture separately: the result has one entry per picture of the
    // batch.
    //
    // the pictures that have a different geometry are handled by the caller:
    // the boxes are in the coordinate space of the network, the caller scales
    // them to the picture of the camera they belong to.
    bool vp_yolov8_decode_batch(const std::vector<cv::Mat>& raw_outputs,
                                const std::vector<std::string>& output_names,
                                const std::string& output_name,
                                [[maybe_unused]] int input_width,
                                [[maybe_unused]] int input_height,
                                const vp_yolov8_decode_params& params,
                                std::vector<std::vector<vp_yolov8_detection>>& per_image);

}
