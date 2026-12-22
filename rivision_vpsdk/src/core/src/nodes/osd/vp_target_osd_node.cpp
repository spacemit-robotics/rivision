#include "vp/nodes/osd/vp_target_osd_node.h"

#include "vp/utils/vp_utils.h"

#include <algorithm>

namespace vp_nodes {

    vp_target_osd_node::vp_target_osd_node(std::string node_name, std::string font):
        vp_node(node_name) {
        if (!font.empty()) {
            ft2 = cv::freetype::createFreeType2();
            ft2->loadFontData(font, 0);
        }
    }

    vp_target_osd_node::~vp_target_osd_node() {
        deinitialized();
    }

    // make sure that the picture of the meta is on the host.
    //
    // the cpu osd nodes draw on a COPY of the picture: they need the pixels.
    // a pipeline that decodes on a device holds the picture in the memory of
    // that device (the frame member of the meta is then EMPTY), the picture
    // is brought back here, ONCE, and the copy is cached in the meta.
    //
    // it is a no-op for the pipelines that run on the host: the picture is
    // already there, the cost is a branch.
    bool vp_target_osd_node::ensure_cpu_picture(
        const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
        if (meta == nullptr) {
            return false;
        }
        if (!meta->frame.empty()) {
            return true;
        }
        if (meta->ensure_cpu_frame()) {
            return true;
        }
        VP_WARN(vp_utils::string_format(
            "[%s] the picture of the frame %d cannot be read on the host, the frame is skipped",
            node_name.c_str(), meta->frame_index));
        return false;
    }

    void vp_target_osd_node::draw_targets(cv::Mat& canvas,
                                          const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
        for (auto& i : meta->targets) {
            draw_target(canvas, meta, i);
        }
    }

    // draw ONE target, in the historical order of vp_osd_node.
    void vp_target_osd_node::draw_target(cv::Mat& canvas,
                                         const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                                         const std::shared_ptr<vp_objects::vp_frame_target>& target) {
        if (style.show_bbox) {
            draw_target_tracks(canvas, target);
            draw_target_box(canvas, target);
            if (style.show_label) {
                draw_target_label(canvas, target);
            }
        }

        if (style.show_sub_targets) {
            draw_sub_targets(canvas, meta, target);
        }

        // the content that is specific to the derived class.
        draw_target_extra(canvas, meta, target);
    }

    // the trajectory of the tracker of a target.
    void vp_target_osd_node::draw_target_tracks(cv::Mat& canvas,
                                                const std::shared_ptr<vp_objects::vp_frame_target>& target) {
        if (!style.show_tracks) {
            return;
        }
        // draw tracks if size>=2
        if (target->tracks.size() >= 2) {
            for (size_t n = 0; n < (target->tracks.size() - 1); n++) {
                auto p1 = target->tracks[n].track_point();
                auto p2 = target->tracks[n + 1].track_point();
                cv::line(canvas, cv::Point(p1.x, p1.y), cv::Point(p2.x, p2.y),
                         pen_color(cv::Scalar(0, 255, 255)), 1, cv::LINE_AA);
            }
        }
    }

    // the box of a target.
    void vp_target_osd_node::draw_target_box(cv::Mat& canvas,
                                             const std::shared_ptr<vp_objects::vp_frame_target>& target) {
        cv::rectangle(canvas, cv::Rect(target->x, target->y, target->width, target->height),
                      pen_color(cv::Scalar(255, 255, 0)), style.bbox_thickness);
    }

    // the TEXT of the label of a target.
    //
    // it is the label of the target, with the id of the track in front of it
    // and the secondary labels after it, exactly like the text that the
    // drawing on the host uses.
    //
    // it is the TEXT and not the drawing: the hardware path rasterizes it
    // once and writes the result in the memory of the device.
    std::string vp_target_osd_node::target_label_text(
        const std::shared_ptr<vp_objects::vp_frame_target>& target) const {
        if (target == nullptr) {
            return "";
        }

        auto labels_to_display = target->primary_label;

        // tracked
        if (style.show_track_id && target->track_id != -1) {
            labels_to_display = "#" + std::to_string(target->track_id) + " " + labels_to_display;
        }

        for (auto& label : target->secondary_labels) {
            labels_to_display += style.label_separator + label;
        }

        return labels_to_display;
    }

    // rasterize the TEXT of a label in a small BGRA picture.
    //
    // the result is CACHED: the text of a label is the same from one frame
    // to the next, and the rasterization of a text is the expensive part of
    // the hardware path (the measurement of the size of the glyphs).
    //
    // the picture has an alpha channel: the transparent pixels leave the
    // picture of the device untouched, and that is what makes the
    // antialiasing of the text work.
    //
    // the scale is the one of the text: the labels of the targets and the
    // status line do not have the same size.
    cv::Mat vp_target_osd_node::render_label_bitmap(const std::string& text,
                                                     float font_scale) {
        if (text.empty()) {
            return cv::Mat();
        }
        if (font_scale <= 0.0f) {
            font_scale = style.label_device_font_scale;
        }

        // the cache: the same text is rasterized once.
        // the scale is part of the key: the same text can be drawn with two
        // different sizes.
        const std::string cache_key = std::to_string(font_scale) + "|" + text;
        const auto cached = m_label_bitmap_cache.find(cache_key);
        if (cached != m_label_bitmap_cache.end()) {
            m_label_cache_hits++;
            const auto order = std::find(m_label_bitmap_order.begin(),
                                         m_label_bitmap_order.end(), cache_key);
            if (order != m_label_bitmap_order.end()) {
                m_label_bitmap_order.erase(order);
            }
            m_label_bitmap_order.push_back(cache_key);
            return cached->second.bitmap;
        }
        m_label_cache_misses++;

        cv::Mat bitmap = rasterize_label_bitmap(text, font_scale);
        if (bitmap.empty()) {
            return bitmap;
        }

        vp_cached_label entry;
        entry.bitmap = bitmap;
        vp_media::build_label_nv12(bitmap, entry.nv12);

        // the cache: the bitmap is bounded, the oldest entries are dropped.
        m_label_bitmap_cache[cache_key] = std::move(entry);
        m_label_bitmap_order.push_back(cache_key);
        while (m_label_bitmap_order.size() > LABEL_BITMAP_CACHE_MAX) {
            const std::string oldest = m_label_bitmap_order.front();
            m_label_bitmap_order.pop_front();
            m_label_bitmap_cache.erase(oldest);
            m_label_cache_evictions++;
        }

        return bitmap;
    }

    // the rasterization of the TEXT of the STATUS LINE.
    //
    // WHY IT HAS ITS OWN SLOT:
    //
    // the status line CHANGES: the frame rate changes every half second,
    // and the number of the objects changes with the scene. it would
    // therefore be a NEW key of the cache of the labels at every change,
    // and it would push the entries of the labels of the targets out of the
    // cache: the targets would be rasterized again and again.
    //
    // the status line is therefore kept in its OWN slot: it never touches
    // the cache of the labels, and it never evicts anything.
    //
    // the slot holds ONE picture: the status line is the last one that was
    // drawn, and the next one replaces it.
    cv::Mat vp_target_osd_node::render_status_bitmap(const std::string& text,
                                                      float font_scale) {
        if (text.empty()) {
            m_status_bitmap_key.clear();
            m_status_bitmap.release();
            return cv::Mat();
        }
        if (font_scale <= 0.0f) {
            font_scale = style.status_device_font_scale;
        }

        // the slot: the same text is not rasterized twice.
        const std::string key = std::to_string(font_scale) + "|" + text;
        if (key == m_status_bitmap_key && !m_status_bitmap.empty()) {
            return m_status_bitmap;
        }

        cv::Mat bitmap = rasterize_label_bitmap(text, font_scale);
        if (bitmap.empty()) {
            return bitmap;
        }

        m_status_bitmap_key = key;
        m_status_bitmap = bitmap;
        vp_media::build_label_nv12(bitmap, m_status_nv12);
        return bitmap;
    }

    // the rasterization of a text in a small BGRA picture.
    //
    // it is the body of the drawing of the text: the mask of the glyphs,
    // the rounded rectangle of the background, and the text on the
    // background.
    //
    // it is a separate function because the two callers have DIFFERENT
    // caching policies: the labels of the targets are cached in a bounded
    // LRU (their text does not change), and the status line has its own
    // slot (its text changes all the time).
    cv::Mat vp_target_osd_node::rasterize_label_bitmap(const std::string& text,
                                                        float font_scale) {
        // ----------------------------------------------------------------
        // 1. the MASK of the text.
        //
        // the text is rendered in a ONE CHANNEL picture: the value of a
        // pixel is its coverage. it is the same trick as the one of the
        // coverage layer of the rgba overlay, and it is what makes the
        // antialiasing of the text work.
        // ----------------------------------------------------------------
        int baseline = 0;
        cv::Size text_size;
        if (ft2 != nullptr) {
            // the freetype font: the height is the one of the style.
            text_size = ft2->getTextSize(text, style.label_font_size, -1, &baseline);
        } else {
            // the hershey font of opencv: the scale of the caller.
            text_size = cv::getTextSize(text, cv::FONT_HERSHEY_SIMPLEX,
                                        font_scale, 1, &baseline);
        }

        const int text_width = text_size.width;
        const int text_height = text_size.height;
        if (text_width <= 0 || text_height <= 0) {
            return cv::Mat();
        }

        cv::Mat mask(text_height, text_width, CV_8UC1, cv::Scalar(0));
        if (ft2 != nullptr) {
            // the origin is the BOTTOM LEFT of the text: the text is drawn
            // upwards from the baseline.
            ft2->putText(mask, text, cv::Point(0, text_height),
                         style.label_font_size, cv::Scalar(255),
                         -1, cv::LINE_AA, true);
        } else {
            cv::putText(mask, text, cv::Point(0, text_height),
                        cv::FONT_HERSHEY_SIMPLEX, font_scale,
                        cv::Scalar(255), 1, cv::LINE_AA);
        }

        // ----------------------------------------------------------------
        // 2. the BACKGROUND of the label.
        //
        // it is the rounded rectangle of the historical drawing, and the
        // corners are antialiased: the alpha of the background follows the
        // distance to the corner.
        // ----------------------------------------------------------------
        const int padding = 4;
        const int bitmap_width = text_width + 2 * padding;
        const int bitmap_height = text_height + 2 * padding;

        cv::Mat bitmap(bitmap_height, bitmap_width, CV_8UC4, cv::Scalar(0, 0, 0, 0));

        if (style.label_with_background) {
            for (int y = 0; y < bitmap_height; y++) {
                for (int x = 0; x < bitmap_width; x++) {
                    int alpha = 255;

                    // the distance to the nearest corner, in the quadrant of
                    // the pixel.
                    int dx = 0;
                    int dy = 0;
                    const int radius = 3;
                    if (x < radius) {
                        dx = radius - x;
                    } else if (x >= bitmap_width - radius) {
                        dx = x - (bitmap_width - radius - 1);
                    }
                    if (y < radius) {
                        dy = radius - y;
                    } else if (y >= bitmap_height - radius) {
                        dy = y - (bitmap_height - radius - 1);
                    }
                    if (dx > 0 && dy > 0) {
                        // the pixel is in a corner: it is opaque only if it
                        // is outside of the circle of the radius.
                        const double distance = std::sqrt(
                            static_cast<double>(dx) * dx + static_cast<double>(dy) * dy);
                        if (distance <= radius) {
                            // inside of the corner: the alpha follows the
                            // distance, so that the corner is antialiased.
                            int corner_alpha = static_cast<int>(
                                255.0 * (distance - (radius - 1)));
                            if (corner_alpha < 0) {
                                corner_alpha = 0;
                            }
                            if (corner_alpha > 255) {
                                corner_alpha = 255;
                            }
                            alpha = corner_alpha;
                        }
                    }

                    bitmap.at<cv::Vec4b>(y, x) = cv::Vec4b(
                        static_cast<uint8_t>(style.label_fill_color[0]),
                        static_cast<uint8_t>(style.label_fill_color[1]),
                        static_cast<uint8_t>(style.label_fill_color[2]),
                        static_cast<uint8_t>(alpha));
                }
            }
        }

        // ----------------------------------------------------------------
        // 3. the TEXT, on the background.
        //
        // the mask is the coverage of the text: the colour of the text is
        // mixed with the colour of the background, and the alpha of the text
        // is mixed with the alpha of the background.
        // ----------------------------------------------------------------
        const uint8_t text_b = static_cast<uint8_t>(style.label_text_color[0]);
        const uint8_t text_g = static_cast<uint8_t>(style.label_text_color[1]);
        const uint8_t text_r = static_cast<uint8_t>(style.label_text_color[2]);

        for (int y = 0; y < text_height; y++) {
            for (int x = 0; x < text_width; x++) {
                const int coverage = mask.at<uint8_t>(y, x);
                if (coverage == 0) {
                    continue;
                }
                cv::Vec4b& pixel = bitmap.at<cv::Vec4b>(y + padding, x + padding);
                const int alpha = coverage;
                pixel[0] = static_cast<uint8_t>((text_b * alpha + pixel[0] * (255 - alpha)) / 255);
                pixel[1] = static_cast<uint8_t>((text_g * alpha + pixel[1] * (255 - alpha)) / 255);
                pixel[2] = static_cast<uint8_t>((text_r * alpha + pixel[2] * (255 - alpha)) / 255);
                pixel[3] = static_cast<uint8_t>(std::max(pixel[3], static_cast<uint8_t>(alpha)));
            }
        }

        // the cache is NOT touched here: the caller decides where the
        // picture is kept (the bounded LRU of the labels, or the single
        // slot of the status line).
        return bitmap;
    }

    // the label of a target.
    void vp_target_osd_node::draw_target_label(cv::Mat& canvas,
                                               const std::shared_ptr<vp_objects::vp_frame_target>& target) {
        auto labels_to_display = target_label_text(target);

        if (ft2 != nullptr) {
            ft2->putText(canvas, labels_to_display, cv::Point(target->x, target->y),
                         style.label_font_size, pen_color(cv::Scalar(255, 0, 255)),
                         cv::FILLED, cv::LINE_AA, true);
        }
        else if (style.label_with_background) {
            int baseline = 0;
            auto size = cv::getTextSize(labels_to_display, 1, style.label_font_scale, 1, &baseline);
            vp_utils::put_text_at_center_of_rect(canvas, labels_to_display,
                                                 cv::Rect(target->x, target->y - size.height, size.width, size.height),
                                                 true, 1, 1, pen_color(cv::Scalar()),
                                                 pen_color(style.label_border_color), pen_color(style.label_fill_color));
        }
        else {
            cv::putText(canvas, labels_to_display, cv::Point(target->x, target->y),
                        1, 1, pen_color(style.label_color));
        }
    }

    // the boxes and the labels of the sub targets of a target.
    void vp_target_osd_node::draw_sub_targets(cv::Mat& canvas,
                                              [[maybe_unused]] const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                                              const std::shared_ptr<vp_objects::vp_frame_target>& target) {
        for (auto& sub_target : target->sub_targets) {
            draw_sub_target_box(canvas, sub_target);
            if (style.show_sub_target_labels) {
                draw_sub_target_label(canvas, sub_target);
            }
        }
    }

    // the box of ONE sub target.
    void vp_target_osd_node::draw_sub_target_box(cv::Mat& canvas,
                                                  const std::shared_ptr<vp_objects::vp_sub_target>& sub_target) {
        cv::rectangle(canvas, cv::Rect(sub_target->x, sub_target->y, sub_target->width, sub_target->height),
                      pen_color(style.sub_bbox_color), style.sub_bbox_thickness);
    }

    // the label of ONE sub target.
    void vp_target_osd_node::draw_sub_target_label(cv::Mat& canvas,
                                                   const std::shared_ptr<vp_objects::vp_sub_target>& sub_target) {
        if (ft2 != nullptr) {
            ft2->putText(canvas, sub_target->label, cv::Point(sub_target->x, sub_target->y),
                         style.sub_label_font_size, pen_color(cv::Scalar(0, 0, 255)),
                         cv::FILLED, cv::LINE_AA, true);
        }
        else {
            cv::putText(canvas, sub_target->label, cv::Point(sub_target->x, sub_target->y),
                        1, 1, pen_color(cv::Scalar(0, 0, 255)));
        }
    }

    const vp_target_osd_node::vp_cached_label* vp_target_osd_node::cached_label(const std::string& text, float font_scale) {
        if (text.empty()) return nullptr;
        if (font_scale <= 0.0f) font_scale = style.label_device_font_scale;
        const std::string cache_key = std::to_string(font_scale) + "|" + text;
        render_label_bitmap(text, font_scale);
        auto it = m_label_bitmap_cache.find(cache_key);
        if (it == m_label_bitmap_cache.end()) return nullptr;
        return &it->second;
    }

}
