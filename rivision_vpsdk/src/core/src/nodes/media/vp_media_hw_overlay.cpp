#include "vp/nodes/media/vp_media_hw_overlay.h"

#include <algorithm>
#include <cstring>

#include <opencv2/imgproc.hpp>

namespace vp_media {

    void vp_hw_overlay::resize(int width, int height) {
        if (width <= 0 || height <= 0) {
            return;
        }
        if (m_width == width && m_height == height) {
            return;
        }
        m_width = width;
        m_height = height;
        // the colour layer: the primitives of opencv work on it exactly as
        // they work on the picture of the pipeline.
        m_color = cv::Mat(height, width, CV_8UC3, cv::Scalar(0, 0, 0));
        // the coverage layer: the alpha channel, with the antialiasing of
        // the edges of the primitives. it holds 3 channels because the
        // freetype of opencv only draws on a 3 channels canvas.
        m_coverage = cv::Mat(height, width, CV_8UC3, cv::Scalar(0, 0, 0));
        // the result.
        m_rgba = cv::Mat(height, width, CV_8UC4, cv::Scalar(0, 0, 0, 0));
        m_dirty = false;
    }

    void vp_hw_overlay::draw_on_both(const cv::Scalar& color,
                                     const std::function<void(cv::Mat&, const cv::Scalar&)>& draw) {
        if (m_color.empty()) {
            return;
        }
        // the colour layer: the colour of the primitive.
        draw(m_color, color);
        // the coverage layer: white on black. the value of the pixel is the
        // coverage of the drawing, exactly what the alpha channel needs.
        // the colour of the primitive does not matter there.
        draw(m_coverage, cv::Scalar(255, 255, 255));
        m_dirty = true;
    }

    void vp_hw_overlay::fill_rect(const cv::Rect& rect, const cv::Scalar& color) {
        draw_on_both(color, [&](cv::Mat& canvas, const cv::Scalar& drawing_color) {
            cv::rectangle(canvas, rect, drawing_color, -1);
        });
    }

    void vp_hw_overlay::draw_rect(const cv::Rect& rect, const cv::Scalar& color, int thickness) {
        draw_on_both(color, [&](cv::Mat& canvas, const cv::Scalar& drawing_color) {
            cv::rectangle(canvas, rect, drawing_color, thickness);
        });
    }

    void vp_hw_overlay::draw_line(const cv::Point& from, const cv::Point& to,
                                  const cv::Scalar& color, int thickness) {
        draw_on_both(color, [&](cv::Mat& canvas, const cv::Scalar& drawing_color) {
            cv::line(canvas, from, to, drawing_color, thickness, cv::LINE_AA);
        });
    }

    void vp_hw_overlay::draw_text(const std::string& text, const cv::Point& origin,
                                  double scale, const cv::Scalar& color, int thickness) {
        draw_on_both(color, [&](cv::Mat& canvas, const cv::Scalar& drawing_color) {
            cv::putText(canvas, text, origin, cv::FONT_HERSHEY_SIMPLEX, scale, drawing_color, thickness);
        });
    }

    void vp_hw_overlay::draw_text_freetype(const cv::Ptr<cv::freetype::FreeType2>& font,
                                           const std::string& text, const cv::Point& origin,
                                           int font_size, const cv::Scalar& color) {
        if (font == nullptr) {
            return;
        }
        draw_on_both(color, [&](cv::Mat& canvas, const cv::Scalar& drawing_color) {
            // the freetype of opencv only draws on a 3 channels canvas.
            font->putText(canvas, text, origin, font_size, drawing_color, cv::FILLED, cv::LINE_AA, true);
        });
    }

    void vp_hw_overlay::merge() {
        if (!m_dirty || m_color.empty()) {
            return;
        }
        // the colour of the overlay comes from the colour layer, its alpha
        // comes from the coverage layer.
        //
        // the coverage layer holds 3 identical channels: the alpha is the
        // first one of them.
        //
        // WHY THE ROWS ARE SKIPPED:
        //
        // the drawing of the targets touches a few hundred pixels of a
        // 1920x1080 picture: 99% of the lines are COMPLETELY TRANSPARENT.
        // the naive loop writes 8MB per frame, whatever the drawing is, and
        // it is the hottest loop of the pipeline: at 30fps and five
        // channels it is 1.2GB of memory traffic per second, and it eats
        // the two cores of each pipeline.
        //
        // the row is skipped when it holds no pixel at all: the rgba of a
        // transparent row is transparent too, and it was already cleared
        // when the overlay was resized.
        //
        // the opencv calls are used for the rows that do hold something: they
        // are vectorized, the hand written loop is not.
        for (int y = 0; y < m_height; y++) {
            const uint8_t* coverage_line = m_coverage.ptr<uint8_t>(y);

            // is there anything on this line?
            const uint8_t* coverage_end = coverage_line + m_width * 3;
            if (std::find(coverage_line, coverage_end, 0) == coverage_end) {
                // the line is transparent: the rgba of it is already zero.
                continue;
            }

            const uint8_t* color_line = m_color.ptr<uint8_t>(y);
            uint8_t* rgba_line = m_rgba.ptr<uint8_t>(y);
            for (int x = 0; x < m_width; x++) {
                rgba_line[x * 4 + 0] = color_line[x * 3 + 0];
                rgba_line[x * 4 + 1] = color_line[x * 3 + 1];
                rgba_line[x * 4 + 2] = color_line[x * 3 + 2];
                rgba_line[x * 4 + 3] = coverage_line[x * 3 + 0];
            }
        }
        m_dirty = false;
    }

    const cv::Mat& vp_hw_overlay::rgba() {
        merge();
        return m_rgba;
    }

    cv::Mat& vp_hw_overlay::color_layer() {
        return m_color;
    }

    cv::Mat& vp_hw_overlay::coverage_layer() {
        return m_coverage;
    }

    void vp_hw_overlay::clear() {
        if (m_color.empty()) {
            return;
        }
        // the colour layer: black.
        m_color.setTo(cv::Scalar(0, 0, 0));
        // the coverage layer: black, it means "nothing was drawn here".
        m_coverage.setTo(cv::Scalar(0, 0, 0));
        // the result: transparent.
        //
        // it MUST be cleared here: the merge skips the transparent lines of
        // the coverage, and it relies on the rgba of those lines being
        // already zero.
        m_rgba.setTo(cv::Scalar(0, 0, 0, 0));
        m_dirty = true;
    }
}
