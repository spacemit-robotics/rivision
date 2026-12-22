#pragma once

#include <opencv2/core.hpp>

/*
* ############################################################################
* vp_infer_constants.h
*
* the default values of the normalization of the infer nodes, defined ONCE.
*
* why:
*
* the mean and the standard deviation of the imagenet dataset were written
* LITERALLY in 4 headers:
*
*   - nodes/vp_infer_node.h
*   - nodes/vp_primary_infer_node.h
*   - nodes/vp_secondary_infer_node.h
*   - nodes/infers/vp_classifier_node.h
*
* and the value of the standard deviation had already drifted: the three
* first ones used cv::Scalar(1) while the classifier used
* cv::Scalar(0.229, 0.224, 0.225). the drift is invisible in the code and
* dangerous: the normalization of a picture must be the one the model was
* trained with, a wrong standard deviation silently degrades the accuracy of
* every inference.
*
* the values are defined here, in one place, and the four headers use them.
*
* note: cv::Scalar cannot be constexpr (the class is not a literal type in
* opencv 4.x), so the constants are functions that return the scalar. the
* values themselves are the constexpr doubles, so that they can also be used
* in a constant expression.
* ############################################################################
*/
namespace vp_nodes {

    // the default normalization of the infer nodes.
    namespace vp_normalization {

        // the mean of the imagenet dataset.
        constexpr double IMAGENET_MEAN_B = 123.675;
        constexpr double IMAGENET_MEAN_G = 116.28;
        constexpr double IMAGENET_MEAN_R = 103.53;

        // the standard deviation of the imagenet dataset, the one that the
        // classification models are trained with.
        constexpr double IMAGENET_STD_B = 0.229;
        constexpr double IMAGENET_STD_G = 0.224;
        constexpr double IMAGENET_STD_R = 0.225;

        // the mean of the imagenet dataset, as the scalar of the opencv api.
        inline cv::Scalar imagenet_mean() {
            return cv::Scalar(IMAGENET_MEAN_B, IMAGENET_MEAN_G, IMAGENET_MEAN_R);
        }

        // the standard deviation of the imagenet dataset, as the scalar of
        // the opencv api.
        inline cv::Scalar imagenet_std() {
            return cv::Scalar(IMAGENET_STD_B, IMAGENET_STD_G, IMAGENET_STD_R);
        }

        // the "no normalization" standard deviation: the value 1 means that
        // the picture is not divided by anything.
        //
        // it is cv::Scalar(1) and NOT cv::Scalar(1, 1, 1, 1): the historical
        // videopipe used the single argument constructor and the difference
        // is observable (cv::Scalar(1) is 1, 0, 0, 0).
        inline cv::Scalar no_std() {
            return cv::Scalar(1);
        }

        // the "no normalization" mean: the value 0 means that nothing is
        // subtracted from the picture.
        inline cv::Scalar no_mean() {
            return cv::Scalar(0);
        }
    }
}
