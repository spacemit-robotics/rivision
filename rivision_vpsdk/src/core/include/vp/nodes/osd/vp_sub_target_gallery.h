#pragma once

#include <memory>

#include <opencv2/core.hpp>
#include <opencv2/imgproc.hpp>
#include <opencv2/freetype.hpp>

#include "vp/nodes/osd/vp_target_osd_node.h"
#include "vp/objects/vp_frame_meta.h"
#include "vp/objects/vp_frame_target.h"
#include "vp/objects/vp_sub_target.h"

namespace vp_nodes {

    /*
    * ############################################################################
    * vp_sub_target_gallery.h
    *
    * the gallery of the sub targets at the bottom of the picture.
    *
    * why:
    *
    * the gallery of the plates of the vehicles was written inside
    * vp_osd_node_v2. it is a feature of its own: it copies the region of
    * every sub target into a strip at the bottom of the picture, links it to
    * its target and writes the colour of the plate under it.
    *
    * it was NOT a property of the drawing of the targets: it needs the
    * sub targets to be drawn BEFORE the box of their target (the copy must
    * not hold the box of the target), and it needs its own style (the boxes
    * of the sub targets are white and thick, the labels of the sub targets
    * are not written on the picture).
    *
    * this class holds the WHOLE feature: the order in which the things are
    * drawn and the gallery itself. the osd node that uses it decides WHEN
    * it is used.
    * ############################################################################
    */
    class vp_sub_target_gallery {
    public:
        // the constructor.
        //
        // gap_height: the height of the thumbnails of the sub targets.
        // padding: the margin between the thumbnails and the edges of the
        //           picture.
        vp_sub_target_gallery(int gap_height = 256, int padding = 10);
        ~vp_sub_target_gallery();

        // the height of the thumbnails.
        int gap_height() const { return m_gap_height; }
        // the margin of the strip.
        int padding() const { return m_padding; }

        // draw ONE target of the gallery: the sub targets are drawn first
        // (the copy of their region must not hold the box of the target),
        // then their thumbnails, then the box and the label of the target.
        //
        // base_left is the position of the left edge of the strip, it is
        // updated as the thumbnails are added.
        void draw_target(cv::Mat& canvas,
                         const std::shared_ptr<vp_objects::vp_frame_target>& target,
                         int& base_left,
                         cv::Ptr<cv::freetype::FreeType2> ft2) const;

    private:
        // the height of the thumbnails.
        int m_gap_height = 256;
        // the margin of the strip.
        int m_padding = 10;
    };
}
