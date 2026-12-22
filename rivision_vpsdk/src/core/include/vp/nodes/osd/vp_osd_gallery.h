#pragma once

#include <opencv2/core.hpp>

#include "vp/objects/vp_frame_meta.h"

namespace vp_nodes {

    /*
    * ############################################################################
    * vp_osd_gallery.h
    *
    * the canvas of the osd nodes that reserve a strip at the bottom of the
    * picture.
    *
    * why:
    *
    * three osd nodes of videopipe draw a gallery under the picture: the
    * plates of the vehicles (vp_osd_node with the gallery of the sub
    * targets), the faces of the gallery (vp_face_osd_node with the gallery)
    * and the text of the mllm (vp_mllm_osd_node).
    *
    * the three of them built that canvas the same way: a picture that is
    * taller than the frame, filled with the grey 128, with the frame copied
    * at the top. the three copies were identical, line for line.
    *
    * this helper holds that one implementation.
    *
    * the strip is NOT drawn by the helper: each node draws its own content
    * in it. only the canvas is shared.
    * ############################################################################
    */

    // prepare the canvas of an osd node that reserves a strip of
    // 'gap_height' pixels at the bottom of the picture, separated from the
    // frame by 'padding' pixels.
    //
    // the canvas is created once: when the meta already holds one (the
    // picture went through several osd nodes), it is left untouched.
    //
    // the parameters of the strip are the ones of the node: they are not
    // the same for the plates (256 pixels) and for the faces (112 pixels).
    inline void vp_osd_prepare_gallery_canvas(const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                                              int gap_height,
                                              int padding) {
        if (!meta->osd_frame.empty()) {
            return;
        }
        // add a gap at the bottom of osd frame
        meta->osd_frame = cv::Mat(meta->frame.rows + gap_height + padding * 2, meta->frame.cols,
                                  meta->frame.type(), cv::Scalar(128, 128, 128));

        // initialize by copying frame to osd frame
        auto roi = meta->osd_frame(cv::Rect(0, 0, meta->frame.cols, meta->frame.rows));
        meta->frame.copyTo(roi);
    }
}
