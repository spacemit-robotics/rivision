// ---------------------------------------------------------------------------
// test_yolov8_decode.cpp -- the unit tests of the nms of the yolov8 decoding.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// the boxes that the decoding publishes are the input of everything that
// follows: the tracker, the counting, and the json that the application
// sends.  two properties of the suppression are easy to break silently:
//
//   1. the PER CLASS suppression must keep two overlapping boxes of
//      DIFFERENT classes (a person in front of a car is two objects), and
//      the class agnostic one must drop one of them,
//
//   2. max_det must be applied AFTER the suppression and must keep the
//      BEST boxes, not the first ones.
//
// the synthetic tensor below is a 1x(C)x(N) output: every anchor carries
// cx, cy, w, h and then one score per class.
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include <vector>

#include "vp/nodes/infers/vp_yolov8_decode.h"

using vp_nodes::vp_yolov8_decode;
using vp_nodes::vp_yolov8_decode_params;
using vp_nodes::vp_yolov8_detection;

namespace {

// one anchor of the synthetic output.
struct anchor_spec {
    float cx;
    float cy;
    float w;
    float h;
    // the score per class, the index is the class id.
    std::vector<float> scores;
};

// build the 1 x (4 + classes) x anchors tensor of the raw output, and the
// matching picture geometry (the picture IS the network input: the scale
// is 1, so the box of the tensor is the box of the picture).
cv::Mat tensor_of(const std::vector<anchor_spec>& anchors, int classes) {
    const int rows = 4 + classes;
    const int cols = static_cast<int>(anchors.size());
    const int sizes[3] = {1, rows, cols};
    cv::Mat output(3, sizes, CV_32F);
    // the layout of the tensor is [batch][channel][anchor]: the channel is
    // the slow axis, the anchor the fast one.
    for (int c = 0; c < rows; c++) {
        float* row = output.ptr<float>(0) + c * cols;
        for (int a = 0; a < cols; a++) {
            const anchor_spec& spec = anchors[static_cast<size_t>(a)];
            switch (c) {
            case 0: row[a] = spec.cx; break;
            case 1: row[a] = spec.cy; break;
            case 2: row[a] = spec.w; break;
            case 3: row[a] = spec.h; break;
            default:
                row[a] = spec.scores[static_cast<size_t>(c - 4)];
                break;
            }
        }
    }
    return output;
}

std::vector<vp_yolov8_detection> decode(const std::vector<anchor_spec>& anchors,
                                        int classes,
                                        const vp_yolov8_decode_params& params) {
    const cv::Mat output = tensor_of(anchors, classes);
    std::vector<vp_yolov8_detection> detections;
    const bool ok = vp_yolov8_decode({output}, {"output"}, "output", 640, 640, params, detections);
    EXPECT_TRUE(ok);
    return detections;
}

} // namespace

// ---------------------------------------------------------------------------
// the per class suppression.
// ---------------------------------------------------------------------------

TEST(Yolov8Decode, ClassAgnosticSuppressionDropsAnOverlappingBoxOfAnotherClass) {
    // two boxes of the SAME geometry, one "person" (0) and one "car" (1).
    const std::vector<anchor_spec> anchors = {
        {100, 100, 50, 50, {0.9f, 0.0f}},
        {100, 100, 50, 50, {0.0f, 0.8f}},
    };
    vp_yolov8_decode_params params;
    params.nms_per_class = false;
    const auto detections = decode(anchors, 2, params);
    // the historical behaviour: the lower score box is suppressed.
    EXPECT_EQ(detections.size(), 1u);
}

TEST(Yolov8Decode, PerClassSuppressionKeepsOverlappingBoxesOfDifferentClasses) {
    const std::vector<anchor_spec> anchors = {
        {100, 100, 50, 50, {0.9f, 0.0f}},
        {100, 100, 50, 50, {0.0f, 0.8f}},
    };
    vp_yolov8_decode_params params;
    params.nms_per_class = true;
    const auto detections = decode(anchors, 2, params);
    // a person in front of a car is two objects.
    EXPECT_EQ(detections.size(), 2u);
}

TEST(Yolov8Decode, PerClassSuppressionStillDropsDuplicatesOfTheSameClass) {
    const std::vector<anchor_spec> anchors = {
        {100, 100, 50, 50, {0.9f, 0.0f}},
        {102, 101, 50, 50, {0.7f, 0.0f}},
    };
    vp_yolov8_decode_params params;
    params.nms_per_class = true;
    const auto detections = decode(anchors, 2, params);
    EXPECT_EQ(detections.size(), 1u);
    ASSERT_FALSE(detections.empty());
    EXPECT_FLOAT_EQ(detections[0].score, 0.9f);
}

// ---------------------------------------------------------------------------
// the cap.
// ---------------------------------------------------------------------------

TEST(Yolov8Decode, MaxDetKeepsTheBestBoxes) {
    // four boxes, far apart (no suppression between them), the scores are
    // NOT in the order of the anchors.
    const std::vector<anchor_spec> anchors = {
        {50, 50, 20, 20, {0.30f, 0.0f}},
        {200, 200, 20, 20, {0.90f, 0.0f}},
        {400, 400, 20, 20, {0.50f, 0.0f}},
        {600, 600, 20, 20, {0.70f, 0.0f}},
    };
    vp_yolov8_decode_params params;
    params.max_det = 2;
    const auto detections = decode(anchors, 2, params);
    ASSERT_EQ(detections.size(), 2u);
    // the two best, not the two first.
    EXPECT_FLOAT_EQ(detections[0].score, 0.90f);
    EXPECT_FLOAT_EQ(detections[1].score, 0.70f);
}

TEST(Yolov8Decode, MaxDetZeroMeansNoLimit) {
    const std::vector<anchor_spec> anchors = {
        {50, 50, 20, 20, {0.30f, 0.0f}},
        {200, 200, 20, 20, {0.90f, 0.0f}},
        {400, 400, 20, 20, {0.50f, 0.0f}},
    };
    vp_yolov8_decode_params params;
    params.max_det = 0;
    EXPECT_EQ(decode(anchors, 2, params).size(), 3u);
}

TEST(Yolov8Decode, ABoxBelowTheConfidenceThresholdIsDroppedBeforeTheNms) {
    const std::vector<anchor_spec> anchors = {
        {50, 50, 20, 20, {0.05f, 0.0f}},
        {200, 200, 20, 20, {0.90f, 0.0f}},
    };
    vp_yolov8_decode_params params;
    params.confidence_threshold = 0.25f;
    EXPECT_EQ(decode(anchors, 2, params).size(), 1u);
}
