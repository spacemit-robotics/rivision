#include "vp/nodes/osd/vp_mask_contour.h"

namespace vp_nodes {

    // draw the contours of the mask of ONE target.
    void vp_mask_contour::draw(cv::Mat& canvas,
                                const std::shared_ptr<vp_objects::vp_frame_target>& target,
                                float threshold) {
        /* mask area */
        if (target->mask.empty()) {
            return;
        }

        auto& i = target;
        // Resize the mask, threshold, color and apply it on the image
        cv::resize(i->mask, i->mask, cv::Size(i->width, i->height));
        cv::Mat mask = (i->mask > threshold);
        cv::Mat coloredRoi = (0.3 * cv::Scalar(255, 255, 0) + 0.7 * canvas(cv::Rect(i->x, i->y, i->width, i->height)));
        coloredRoi.convertTo(coloredRoi, CV_8UC3);

        // Draw the contours on the image
        std::vector<cv::Mat> contours;
        cv::Mat hierarchy;
        mask.convertTo(mask, CV_8U);
        cv::findContours(mask, contours, hierarchy, cv::RETR_CCOMP, cv::CHAIN_APPROX_SIMPLE);
        cv::drawContours(coloredRoi, contours, -1, cv::Scalar(255, 255, 0), 5, cv::LINE_8, hierarchy, 100);
        coloredRoi.copyTo(canvas(cv::Rect(i->x, i->y, i->width, i->height)), mask);
    }
}
