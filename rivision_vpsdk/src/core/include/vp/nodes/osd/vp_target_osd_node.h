#pragma once

#include <atomic>

#include <opencv2/freetype.hpp>

#include <deque>
#include <string>
#include <unordered_map>

#include "vp/nodes/media/vp_media_hw_frame.h"
#include "vp/nodes/vp_node.h"
#include "vp/objects/vp_frame_meta.h"

namespace vp_nodes {

    /*
    * ############################################################################
    * vp_target_osd_node.h
    *
    * the base of the osd nodes that draw the vp_frame_target of a frame.
    *
    * why:
    *
    * the drawing of the targets (the box, the label, the trajectory of the
    * tracker and the sub targets, e.g. the plate of a vehicle) was written
    * SIX times in videopipe:
    *
    *   - vp_osd_node
    *   - vp_osd_node_v2
    *   - vp_osd_node_v3
    *   - vp_ba_stop_osd_node
    *   - vp_ba_jam_osd_node
    *   - vp_ba_crossline_osd_node
    *
    * the copies had drifted: the font scale of the label was 1.5 in one of
    * them and 1 in the others, the background of the label had two different
    * colours, the separator of the labels was "|" in some of them and "/" in
    * the others, the thickness of the box was 2 or 3... the very same target
    * was therefore drawn differently depending on the osd node of the
    * pipeline, without any functional reason.
    *
    * this base class holds ONE implementation of the drawing. the derived
    * classes draw their own results (the behaviour analysis ones, the
    * segmentation contours...) after it.
    *
    * the differences that DO matter are NOT copies of the code: they are the
    * settings of the vp_target_osd_style below, or a different ORDER of the
    * drawing (the osd node with the gallery of the sub targets draws the sub
    * targets before the box of their target, because it copies the region
    * of the sub target into the gallery and the box of the target must not
    * be in the copy).
    * ############################################################################
    */
    class vp_target_osd_node : public vp_node {
    public:
        // the visual settings of the drawing of the targets.
        //
        // they are the differences that the historical copies of the drawing
        // had accumulated. they are all in ONE place, so that a change of the
        // look of the osd is a change of ONE value and not a change of six
        // copies of the drawing.
        struct vp_target_osd_style {
            // the separator between the labels of a target.
            //
            // WHY IT IS NOT A VERTICAL BAR (the P10 fix):
            //
            // the "|" was the historical separator, and it produced a
            // VISIBLE ARTEFACT in the picture: a coloured (magenta) vertical
            // line right next to the text of the label.
            //
            // the reason is the colour of the picture.  the picture of the
            // device is NV12: the chroma is HALF as wide as the luma, and
            // its samples are 2x2.  the "|" is a stroke of ONE or TWO pixels
            // of luma: it covers a part of a 2x2 block of chroma only.  the
            // chroma of that block is then the MIXTURE of the chroma of the
            // text that is next to it and of the chroma of the background,
            // and it is written in the picture as a colour that is in
            // neither: the magenta of the artefact.
            //
            // the measurement (the picture of the board, 1920x1080):
            //
            //     x=83 : y=28..47 -> (200, 97, 180), that is magenta
            //     x=78..81     -> (0, 255, 0), that is the green text
            //
            // a separator that is a SPACE has no stroke at all: nothing is
            // drawn, there is nothing to be polluted by the chroma, and the
            // labels are still separated.  the space is the separator of
            // the historical path of the osd (the cpu path), and it is
            // readable: the class name and the score are on the same line,
            // and the score is in parentheses.
            std::string label_separator = " ";

            // draw the id of the track in front of the label of the target.
            bool show_track_id = true;

            // draw the trajectory of the tracker.
            bool show_tracks = true;

            // draw the box and the label of the target.
            bool show_bbox = true;

            // draw the label of the target.
            //
            // it is SEPARATED from show_bbox on purpose: the 2d engine of
            // the device draws the borders of the boxes, but it cannot draw
            // the text. a pipeline that wants the hardware drawing of the
            // boxes turns the labels off.
            bool show_label = true;

            // the thickness of the box of the target.
            int bbox_thickness = 2;

            // the size of the label when the freetype font is used.
            int label_font_size = 20;

            // the scale of the label when the freetype font is NOT used.
            // it is the scale of the measurement of the size of the text, the
            // text itself is scaled to fit the box.
            float label_font_scale = 1.5f;

            // the label is drawn on a filled background (a rounded
            // rectangle). when it is false, the label is drawn on the picture
            // with no background at all.
            bool label_with_background = true;

            // the colours of the background of the label.
            //
            // WHY THEY ARE NOT RED (the P10 fix):
            //
            // the historical colours were cv::Scalar(179, 52, 255), that is
            // BGR: RED.  the background of the label was therefore a RED
            // rectangle, and it was visible as such around the text of
            // every target.
            //
            // the colour is not the only problem: the label is written in
            // the picture of the device, which is NV12, and the chroma of
            // NV12 is 2x2.  the EDGES of the rectangle are ONE or TWO
            // pixels wide, and the chroma of the block that they straddle
            // is the mixture of the chroma of the rectangle and of the
            // chroma of the picture behind it.  the edge is therefore
            // written with a colour that is in neither: the coloured
            // fringe that surrounds the label.
            //
            // the background is now a DARK NEUTRAL: it reads on any
            // picture, it does not fight with the colour of the text, and
            // the edge of the rectangle is a transition between two
            // achromatic colours, so the fringe is invisible.
            //
            // the text is white on it: the contrast is high, and the label
            // is readable on a light picture and on a dark one.
            cv::Scalar label_border_color = cv::Scalar(32, 32, 32);
            cv::Scalar label_fill_color = cv::Scalar(32, 32, 32);

            // the colour of the label when it is drawn without background.
            cv::Scalar label_color = cv::Scalar(255, 0, 255);

            // the colour of the TEXT of the label, when the label is drawn
            // by the DEVICE (the text is rasterized on the host and written
            // in the picture of the device).
            //
            // it is WHITE by default: it is the colour that reads on any
            // background, and the background of the label is a solid colour.
            cv::Scalar label_text_color = cv::Scalar(255, 255, 255);

            // the scale of the text when the freetype font is NOT used and
            // the label is drawn by the DEVICE.
            //
            // it is bigger than the one of the historical path: the text of
            // the device is written in a picture of the FULL resolution,
            // and it must be readable.
            float label_device_font_scale = 0.8f;

            // the scale of the text of the STATUS LINE (the frame rate and
            // the number of the objects) when it is drawn by the DEVICE.
            //
            // it is bigger than the one of the labels of the targets: the
            // status line is the summary of the state of the pipeline, and
            // it must be readable at a glance, even on a small preview.
            float status_device_font_scale = 1.1f;

            // draw the boxes and the labels of the sub targets.
            bool show_sub_targets = true;

            // draw the label of the sub targets. the osd node with the
            // gallery of the sub targets does not: it writes the label of
            // the sub target in the gallery instead.
            bool show_sub_target_labels = true;

            // the thickness of the box of the sub target.
            int sub_bbox_thickness = 1;

            // the colour of the box of the sub target.
            //
            // it is cv::Scalar(255) and NOT cv::Scalar(255, 255, 255): the
            // single argument constructor gives (255, 0, 0, 0), that is the
            // blue channel only. the difference is observable.
            cv::Scalar sub_bbox_color = cv::Scalar(255);

            // the size of the label of the sub target when the freetype font
            // is used.
            int sub_label_font_size = 20;
        };

    protected:
        // support chinese font, it is optional.
        cv::Ptr<cv::freetype::FreeType2> ft2;

        // the visual settings of the drawing.
        vp_target_osd_style style;

        // true when the drawing of the targets must be WHITE.
        //
        // why:
        //
        // the hardware osd needs the COVERAGE of the drawing, not its
        // colour: the coverage is the alpha channel of the overlay that the
        // 2d engine of the device blends on the picture of the device.
        //
        // the coverage is obtained by drawing the very same targets a second
        // time, in white on a black canvas: the value of a pixel is then
        // exactly its coverage, the antialiasing of the edges included.
        //
        // the mode is a flag and not a second implementation of the drawing:
        // the targets are drawn by the SAME code in the two passes, they
        // cannot drift apart.
        bool coverage_mode = false;

        // the colour to use for a drawing.
        //
        // it is the given colour, except in the coverage mode where every
        // colour is white.
        cv::Scalar pen_color(const cv::Scalar& color) const {
            return coverage_mode ? cv::Scalar(255, 255, 255) : color;
        }

        // draw the targets of a frame on the canvas.
        //
        // it draws, for every vp_frame_target of the meta:
        //   - the trajectory of the tracker, when there is one.
        //   - the box of the target.
        //   - the label: the primary one, the secondary ones and the id of
        //     the track, when the target is tracked.
        //   - the boxes and the labels of the sub targets.
        //
        // it is virtual because the hardware osd draws the targets on the
        // overlay of the device instead of on a copy of the picture of the
        // host: the drawing is the same, the canvas is not.
        virtual void draw_targets(cv::Mat& canvas,
                                  const std::shared_ptr<vp_objects::vp_frame_meta>& meta);

        // make sure that the picture of the meta is on the host.
        //
        // the cpu osd nodes draw on a COPY of the picture: they need the
        // pixels. a pipeline that decodes on a device holds the picture in
        // the memory of that device (the frame member of the meta is then
        // EMPTY), the picture is brought back here, ONCE, and the copy is
        // cached in the meta.
        //
        // it is a no-op for the pipelines that run on the host: the picture
        // is already there, the cost is a branch.
        //
        // it returns false when the picture cannot be read: the frame must
        // then be dropped, drawing on an empty canvas would crash.
        bool ensure_cpu_picture(const std::shared_ptr<vp_objects::vp_frame_meta>& meta);

        // draw ONE target: its trajectory, its box, its label, its sub
        // targets and its extra content.
        //
        // the method is virtual because the ORDER of the drawing is a real
        // difference between the variants: the osd node with the gallery of
        // the sub targets copies the region of the sub targets into the
        // gallery of the bottom of the picture, and the copy must not hold
        // the box of the target, so the sub targets are drawn BEFORE the box
        // of their target.
        //
        // the default implementation draws in the historical order of
        // vp_osd_node.
        virtual void draw_target(cv::Mat& canvas,
                                 const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                                 const std::shared_ptr<vp_objects::vp_frame_target>& target);

        // the primitives of the drawing. the derived classes reuse them, so
        // that a variant that draws the things in another ORDER does not
        // have to copy the drawing itself.
        //
        // the trajectory of the tracker of a target.
        void draw_target_tracks(cv::Mat& canvas,
                                const std::shared_ptr<vp_objects::vp_frame_target>& target);
        // the box of a target.
        void draw_target_box(cv::Mat& canvas,
                             const std::shared_ptr<vp_objects::vp_frame_target>& target);
        // the label of a target.
        void draw_target_label(cv::Mat& canvas,
                               const std::shared_ptr<vp_objects::vp_frame_target>& target);

        // the TEXT of the label of a target.
        //
        // it is the label of the target, with the id of the track and the
        // secondary labels when the style asks for them.
        //
        // it is SEPARATED from the drawing on purpose: the drawing on the
        // host needs a canvas, but the hardware path needs the TEXT only:
        // the text is rasterized on the host, and the resulting small
        // picture is written in the memory of the device.
        std::string target_label_text(
            const std::shared_ptr<vp_objects::vp_frame_target>& target) const;

        // rasterize the TEXT of a label in a small BGRA picture.
        //
        // the result is CACHED: the same text is rasterized once, and the
        // cache is what makes the hardware path cheap: the text of a label
        // does not change between two frames of the same scene.
        //
        // the picture is empty when the text is empty.
        //
        // the scale is the size of the text: the labels of the targets and
        // the status line do not have the same size. the default (-1) is
        // the scale of the style.
        // rasterize the TEXT of a label in a small BGRA picture, and return
        // the cached entry (bitmap + nv12 native version).
        struct vp_cached_label;
        cv::Mat render_label_bitmap(const std::string& text, float font_scale = -1.0f);
        const vp_cached_label* cached_label(const std::string& text, float font_scale = -1.0f);
        const vp_media::vp_hw_label_nv12& cached_status_nv12() const { return m_status_nv12; }

        // rasterize the TEXT of the STATUS LINE.
        //
        // WHY IT HAS ITS OWN SLOT:
        //
        // the status line CHANGES (the frame rate changes every half
        // second, the number of the objects changes with the scene). it
        // therefore would be a new key of the cache at every change, and it
        // would push the entries of the labels of the targets out of the
        // cache: the targets would be rasterized again and again.
        //
        // the status line is therefore kept in its OWN slot: it never
        // touches the cache of the labels, and it never evicts anything.
        //
        // the slot holds ONE picture: the status line is the last one that
        // was drawn, and the next one replaces it.
        cv::Mat render_status_bitmap(const std::string& text, float font_scale);

        // the rasterization of a text in a small BGRA picture.
        //
        // it is the BODY of the drawing of the text: the mask of the
        // glyphs, the rounded rectangle of the background, and the text on
        // the background.
        //
        // it is a separate function because the two callers have different
        // caching policies: the labels of the targets are cached in a
        // bounded LRU (their text does not change), and the status line
        // has its own slot (its text changes all the time).
        cv::Mat rasterize_label_bitmap(const std::string& text, float font_scale);

        // the cache of the rasterized labels.
        //
        // it is bounded: a live pipeline has a handful of different labels
        // ("person", "car", "person 0.87", ...), and the oldest entries are
        // dropped when the cache grows too much.
        // the cache of the rasterized labels, keyed by text+scale.
        // the nv12 native version is cached alongside the bitmap so the
        // MPP blit fast path does not convert per frame.
        struct vp_cached_label {
            cv::Mat bitmap;
            vp_media::vp_hw_label_nv12 nv12;
        };
        std::unordered_map<std::string, vp_cached_label> m_label_bitmap_cache;
        std::deque<std::string> m_label_bitmap_order;
        static constexpr size_t LABEL_BITMAP_CACHE_MAX = 128;

        // the slot of the status line.
        std::string m_status_bitmap_key;
        cv::Mat m_status_bitmap;
        vp_media::vp_hw_label_nv12 m_status_nv12;

        // the counters of the cache of the labels.
        //
        // they are the numbers that say whether the rasterization is really
        // done ONCE per text: a miss rate that is not null means that the
        // texts are changing at every frame (a label with the score of the
        // detection in it, for instance), and the cost of the rasterization
        // is then paid at every frame.
        // THEY ARE ATOMIC: the osd of every stream draws on its own thread, and
        // the increments of a plain uint64_t from several of them are a data
        // race (reported by TSan).  they are only read by the report.
        std::atomic<uint64_t> m_label_cache_hits{0};
        std::atomic<uint64_t> m_label_cache_misses{0};
        std::atomic<uint64_t> m_label_cache_evictions{0};

        // the boxes and the labels of the sub targets of a target.
        virtual void draw_sub_targets(cv::Mat& canvas,
                                      const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                                      const std::shared_ptr<vp_objects::vp_frame_target>& target);
        // the box of ONE sub target.
        void draw_sub_target_box(cv::Mat& canvas,
                                  const std::shared_ptr<vp_objects::vp_sub_target>& sub_target);
        // the label of ONE sub target.
        void draw_sub_target_label(cv::Mat& canvas,
                                   const std::shared_ptr<vp_objects::vp_sub_target>& sub_target);

        // draw the extra content of ONE target, right after the box and the
        // label of that target have been drawn.
        //
        // the default implementation does nothing. the derived classes use it
        // to draw what is specific to them (the contours of the instance
        // segmentation masks, for example).
        //
        // the hook is called inside the loop of the targets, so that the
        // z-order of the drawing is the one of the original implementations.
        virtual void draw_target_extra([[maybe_unused]] cv::Mat& canvas,
                                       [[maybe_unused]] const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                                       [[maybe_unused]] const std::shared_ptr<vp_objects::vp_frame_target>& target) {}

    public:
        vp_target_osd_node(std::string node_name, std::string font = "");
        ~vp_target_osd_node();

        // the counters of the cache of the rasterized labels.
        //
        // they are the numbers that say whether the rasterization of the
        // text is really done ONCE per text.
        uint64_t label_cache_hits() const { return m_label_cache_hits.load(); }
        uint64_t label_cache_misses() const { return m_label_cache_misses.load(); }
        uint64_t label_cache_evictions() const { return m_label_cache_evictions.load(); }
    };

}
