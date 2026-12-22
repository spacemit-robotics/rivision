#include <opencv2/imgproc.hpp>

#include "vp/nodes/osd/vp_osd_node.h"
#include "vp/nodes/osd/vp_osd_gallery.h"
#include "vp/nodes/osd/vp_sub_target_gallery.h"
#include "vp/nodes/osd/vp_mask_contour.h"

namespace vp_nodes {

    vp_osd_node::vp_osd_node(std::string node_name, std::string font, vp_osd_options options):
        vp_target_osd_node(node_name, font),
        options(std::move(options)) {
        // the style of the drawing comes from the options.
        this->style = this->options.style;
        this->initialized();
    }

    vp_osd_node::~vp_osd_node() {
        deinitialized();
    }

    std::shared_ptr<vp_objects::vp_meta> vp_osd_node::handle_control_meta(std::shared_ptr<vp_objects::vp_control_meta> meta) {
        return meta;
    }

    // display logic
    std::shared_ptr<vp_objects::vp_meta> vp_osd_node::handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        // the picture of the host is needed: the canvas of the cpu osd is a
        // COPY of it.
        //
        // a pipeline that decodes on a device holds the picture in the
        // memory of that device: the picture is brought back HERE, once.
        // the pipelines that run on the host are not affected at all (the
        // picture is already there, the call is a branch).
        if (!meta->ensure_cpu_frame()) {
            VP_WARN(vp_utils::string_format(
                "[%s] the picture of the frame %d cannot be read on the host, the frame is skipped",
                node_name.c_str(), meta->frame_index));
            return nullptr;
        }

        // operations on osd_frame
        if (options.show_sub_target_gallery) {
            // the canvas reserves the strip of the gallery at the bottom of
            // the picture.
            vp_osd_prepare_gallery_canvas(meta, options.gallery_gap_height, options.gallery_padding);
        }
        else if (meta->osd_frame.empty()) {
            meta->osd_frame = meta->frame.clone();
        }

        auto& canvas = meta->osd_frame;

        if (!options.show_sub_target_gallery) {
            // the drawing of the targets is the shared one.
            draw_targets(canvas, meta);
            return meta;
        }

        // the gallery of the sub targets: the sub targets are drawn BEFORE
        // the box of their target, because the gallery copies the region of
        // the sub targets and that copy must not hold the box of the target.
        auto gallery = vp_sub_target_gallery(options.gallery_gap_height, options.gallery_padding);

        auto base_left = options.gallery_padding;
        for (auto& target : meta->targets) {
            gallery.draw_target(canvas, target, base_left, ft2);

            // the target
            if (style.show_bbox) {
                draw_target_box(canvas, target);
                draw_target_label(canvas, target);
            }

            // the content that is specific to the derived class.
            draw_target_extra(canvas, meta, target);
        }

        return meta;
    }

    // the contours of the instance segmentation masks.
    void vp_osd_node::draw_target_extra(cv::Mat& canvas,
                                        [[maybe_unused]] const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                                        const std::shared_ptr<vp_objects::vp_frame_target>& target) {
        if (!options.show_mask_contour) {
            return;
        }
        vp_mask_contour::draw(canvas, target, options.mask_threshold);
    }
}
