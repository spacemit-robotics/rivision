#pragma once

#include "vp/nodes/osd/vp_target_osd_node.h"

/*
* ############################################################################
* vp_osd_node.h
*
* why need osd in our pipeline?
* ############################################################################
    * there are several reasons why we need osd,
    * 1. we need debug, for the outputs of infer, tracker and ba, displaying is more straightforward than printing.
    * 2. in some situations like cast screen, it is a functional requirement that we need display what we have done on screen to show what we can do to others who do not know about our product.
    *
    * drawing the targets on current frame is the most common operation for osd.
* ############################################################################
*/
namespace vp_nodes {

    /*
    * ############################################################################
    * vp_osd_node.h
    *
    * the ONE node that draws the vp_frame_target of a frame.
    *
    * why:
    *
    * videopipe used to have THREE classes for that single job:
    *
    *   - vp_osd_node    : the plain drawing.
    *   - vp_osd_node_v2 : the plain drawing + the gallery of the sub targets
    *                      at the bottom of the picture.
    *   - vp_osd_node_v3 : the plain drawing + the contours of the instance
    *                      segmentation masks.
    *
    * the three of them were THREE COPIES of the same drawing of the targets
    * (the box, the label, the trajectory of the tracker and the sub
    * targets). the copies had drifted: the font scale of the label was 1.5
    * in one of them and 1 in the others, the background of the label had
    * two different colours, the separator of the labels was "|" in some of
    * them and "/" in the others, the thickness of the box was 2 or 3... the
    * very same target was therefore drawn differently depending on the osd
    * node of the pipeline, without any functional reason.
    *
    * the differences that DO matter are NOT copies of the code: they are
    * settings. this node therefore holds ONE implementation of the drawing
    * and the settings are given by the vp_osd_options below.
    *
    * example:
    *   // the plain drawing.
    *   auto osd = std::make_shared<vp_nodes::vp_osd_node>("osd_0");
    *
    *   // the drawing + the gallery of the plates at the bottom.
    *   auto osd = std::make_shared<vp_nodes::vp_osd_node>(
    *       "osd_0", "./vp_data/font/NotoSansCJKsc-Medium.otf",
    *       vp_nodes::vp_osd_options::with_sub_target_gallery());
    *
    *   // the drawing + the contours of the segmentation masks.
    *   auto osd = std::make_shared<vp_nodes::vp_osd_node>(
    *       "osd_0", "./vp_data/font/NotoSansCJKsc-Medium.otf",
    *       vp_nodes::vp_osd_options::with_mask_contour());
    * ############################################################################
    */

    // the options of the vp_osd_node: what it draws and how it draws it.
    struct vp_osd_options {
        // the visual settings of the drawing of the targets.
        vp_target_osd_node::vp_target_osd_style style;

        // draw the gallery of the sub targets (the plates of the vehicles)
        // at the bottom of the picture.
        bool show_sub_target_gallery = false;

        // the height of the thumbnails of the gallery.
        int gallery_gap_height = 256;

        // the margin of the gallery.
        int gallery_padding = 10;

        // draw the contours of the instance segmentation masks.
        bool show_mask_contour = false;

        // the threshold of the masks.
        float mask_threshold = 0.3f;

        // the default options: the plain drawing of the targets.
        static vp_osd_options plain() {
            return vp_osd_options();
        }

        // the plain drawing + the gallery of the sub targets at the bottom of
        // the picture.
        //
        // it is the behaviour of the historical vp_osd_node_v2: the sub
        // targets are drawn BEFORE the box of their target, because the
        // gallery copies the region of the sub target and that copy must not
        // hold the box of the target.
        static vp_osd_options with_sub_target_gallery() {
            vp_osd_options options;
            options.show_sub_target_gallery = true;
            // the style of the gallery: the historical implementation of the
            // gallery did not draw the id of the track nor the trajectory of
            // the tracker, it separated the labels with a "/" and not with a
            // "|", it drew the box of the target with a thickness of 3 and
            // not of 2, it wrote the label with a size of 25 and not of 20,
            // it drew the label with no background and it drew the box of the
            // sub target in white with a thickness of 2.
            options.style.show_track_id = false;
            options.style.show_tracks = false;
            options.style.label_separator = "/";
            options.style.bbox_thickness = 3;
            options.style.label_font_size = 25;
            options.style.label_with_background = false;
            options.style.show_sub_target_labels = false;
            options.style.sub_bbox_thickness = 2;
            options.style.sub_bbox_color = cv::Scalar(255, 255, 255);
            return options;
        }

        // the plain drawing + the contours of the instance segmentation
        // masks.
        //
        // it is the behaviour of the historical vp_osd_node_v3: the label was
        // drawn with a scale of 1 and with the default colours of the helper,
        // and the sub targets were not drawn at all.
        static vp_osd_options with_mask_contour(bool show_bbox = true) {
            vp_osd_options options;
            options.show_mask_contour = true;
            options.style.label_font_scale = 1.0f;
            options.style.label_border_color = cv::Scalar(201, 201, 205);
            options.style.label_fill_color = cv::Scalar(201, 201, 205);
            options.style.show_sub_targets = false;
            options.style.show_bbox = show_bbox;
            return options;
        }
    };

    // on screen display(short as osd) node.
    // mainly used to display vp_frame_target on frame.
    //
    // note: the drawing of the targets is the shared one of
    // vp_target_osd_node.h.
    class vp_osd_node: public vp_target_osd_node {
    protected:
        // the options of the node: the style of the drawing and the
        // optional features (the gallery of the sub targets and the contours
        // of the masks).
        vp_osd_options options;

        virtual std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) override;
        virtual std::shared_ptr<vp_objects::vp_meta> handle_control_meta(std::shared_ptr<vp_objects::vp_control_meta> meta) override;

        // the contours of the instance segmentation masks, they are drawn
        // right after the box and the label of the target.
        virtual void draw_target_extra(cv::Mat& canvas,
                                       [[maybe_unused]] const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                                       const std::shared_ptr<vp_objects::vp_frame_target>& target) override;
    public:
        vp_osd_node(std::string node_name,
                    std::string font = "",
                    vp_osd_options options = vp_osd_options());
        ~vp_osd_node();
    };

}
