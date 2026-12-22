#pragma once

#include <memory>

#include <opencv2/core.hpp>
#include <opencv2/imgproc.hpp>

#include "vp/objects/vp_frame_meta.h"
#include "vp/objects/vp_frame_target.h"

namespace vp_nodes {

    /*
    * ############################################################################
    * vp_mask_contour.h
    *
    * the contours of the instance segmentation masks.
    *
    * why:
    *
    * the contours were written inside vp_osd_node_v3, which made them a
    * property of that one class. they are a feature of their own: the
    * contour of the mask of a target is drawn on the region of that target,
    * tinted and thresholded.
    *
    * this helper holds the whole feature, so that any osd node can use it.
    *
    * IT IS A STATIC HELPER:
    *
    * the threshold is an argument of the drawing, it is NOT a state of the
    * helper. the class used to have a constructor, a getter and a setter
    * for a threshold that the drawing NEVER read: the instance was dead
    * weight, and a caller that set it got a silent no-op.
    *
    * the one and only source of the threshold is the caller: the osd node
    * passes its own option (vp_osd_options::mask_threshold).
    * ############################################################################
    */
    class vp_mask_contour {
    public:
        // draw the contours of the mask of ONE target.
        //
        // the method does nothing when the target has no mask.
        //
        // the threshold: the values of the mask that are above it belong to
        // the object.
        static void draw(cv::Mat& canvas,
                         const std::shared_ptr<vp_objects::vp_frame_target>& target,
                         float threshold);
    };
}
