#include "vp/nodes/osd/vp_sub_target_gallery.h"

#include "vp/nodes/osd/vp_target_osd_node.h"
#include "vp/nodes/osd/vp_osd_gallery.h"
#include "vp/utils/vp_utils.h"

namespace vp_nodes {

    vp_sub_target_gallery::vp_sub_target_gallery(int gap_height, int padding):
        m_gap_height(gap_height),
        m_padding(padding) {
    }

    vp_sub_target_gallery::~vp_sub_target_gallery() {
    }

    // draw ONE target of the gallery.
    void vp_sub_target_gallery::draw_target(cv::Mat& canvas,
                                            const std::shared_ptr<vp_objects::vp_frame_target>& target,
                                            int& base_left,
                                            cv::Ptr<cv::freetype::FreeType2> ft2) const {
        // scan sub targets
        for (size_t j = 0; j < target->sub_targets.size(); j++) {
            auto& sub_target = target->sub_targets[j];

            // the box of the sub target: it is drawn BEFORE the copy of its
            // region, so that the copy holds the box.
            cv::rectangle(canvas, cv::Rect(sub_target->x, sub_target->y, sub_target->width, sub_target->height),
                          cv::Scalar(255, 255, 255), 2);

            auto roi = canvas(cv::Rect(base_left, canvas.rows - m_padding - m_gap_height, m_gap_height, m_gap_height));
            // white background
            roi = cv::Scalar(255, 255, 255);

            auto ori = canvas(cv::Rect(sub_target->x, sub_target->y, sub_target->width, sub_target->height));
            cv::Mat tmp = ori.clone();
            int offset_w = 0, offset_h = 0;
            if (tmp.rows > tmp.cols) {
                cv::resize(tmp, tmp, cv::Size(int(float(m_gap_height) / tmp.rows * tmp.cols) , m_gap_height));
                offset_w = (m_gap_height - tmp.cols) / 2;
                offset_h = 0;
            }
            else {
                cv::resize(tmp, tmp, cv::Size(m_gap_height, int(float(m_gap_height) / tmp.cols * tmp.rows)));
                offset_h = (m_gap_height - tmp.rows) / 2;
                offset_w = 0;
            }

            // copy sub target to the bottom of screen
            roi = canvas(cv::Rect(base_left + offset_w, canvas.rows - m_padding - m_gap_height + offset_h, tmp.cols, tmp.rows));
            tmp.copyTo(roi);

            // line from target to sub target
            cv::line(canvas, cv::Point(target->x + target->width / 2, target->y + target->height), cv::Point(base_left + m_gap_height / 2, canvas.rows - m_padding - m_gap_height), cv::Scalar(255, 0, 0), 3, cv::LINE_AA);

            // label of sub target
            auto sub_label = vp_utils::string_split(sub_target->label, '_');

            // !!!
            // for plate sub target (color_text)
            if (sub_label.size() == 2) {
                assert(ft2 != nullptr);
                ft2->putText(canvas, sub_label[1], cv::Point(base_left + 10, canvas.rows - m_padding - 5), 36, cv::Scalar(0), cv::FILLED, cv::LINE_AA, true);
            }
            base_left += m_gap_height + m_padding;
        }
    }
}
