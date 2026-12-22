#pragma once

#include <functional>
#include <memory>
#include <string>

#include <opencv2/core.hpp>
#include <opencv2/freetype.hpp>

/*
* ############################################################################
* vp_media_hw_overlay.h
*
* the overlay of the hardware osd: an rgba picture the 2d engine of a device
* blends on top of the picture of the device.
*
* why:
*
* the osd of a pipeline that stays on a device cannot be drawn on the cpu
* and copied: the picture of the device must be blended in place, with the
* 2d engine of the device, and the result must stay in the memory of the
* device.
*
* the 2d engine blends a foreground that carries an ALPHA channel on the
* background. the overlay is therefore an rgba picture:
*
*   - the alpha channel tells the engine WHICH pixels must be blended,
*   - the colour channels tell it WHICH colour they must take.
*
* the overlay is built on the host (the drawing of the boxes and of the
* labels is a cpu work), and it is uploaded in the memory of the device by
* the node that owns the device. this header only builds the picture: it
* knows nothing about the vendor.
*
* the alpha channel is EXACT:
*
* the primitives of opencv blend their colour with the destination, and
* they do not write the alpha channel of a 4 channels canvas when the
* colour has 3 components. drawing on an rgba canvas directly would
* therefore produce an overlay whose edges are wrong (the colour is
* multiplied by the coverage, and the alpha stays at 0).
*
* the overlay is built in two layers instead:
*
*   - the colour layer: a bgr canvas, the primitives work on it exactly as
*     they work on the picture of the pipeline,
*   - the coverage layer: the same primitives, drawn in white on black. it
*     IS the alpha channel, with the antialiasing of the edges.
*
* the two layers are merged at the end into the rgba overlay. the result is
* exact: the colour of a pixel is the colour of the drawing, and its alpha
* is the coverage of the drawing.
* ############################################################################
*/
namespace vp_media {

    class vp_hw_overlay {
    public:
        vp_hw_overlay() = default;
        ~vp_hw_overlay() = default;

        // (re)allocate the overlay for a picture of the given size.
        //
        // it is called by the node when the geometry of the stream changes.
        // the previous content is lost.
        void resize(int width, int height);

        // the size of the overlay.
        int width() const { return m_width; }
        int height() const { return m_height; }

        // the rgba picture of the overlay, in the layout the 2d engine of
        // the device expects (the rgba of the video pipe, the same one as
        // the one of the mpp sdk).
        //
        // the colour and the coverage layers are merged on the fly: the
        // result is up to date with the last drawing.
        //
        // it is empty when the overlay was not allocated yet.
        const cv::Mat& rgba();

        // the number of the bytes of one line of the rgba overlay.
        int stride() const { return m_width * 4; }

        // ------------------------------------------------------------------
        // the two layers, for the callers that draw with their own
        // primitives.
        //
        // the hardware osd of the pipeline draws the targets of the frame
        // with the drawing of the cpu osd (the very same code), and it needs
        // the two layers to do it: the colour layer holds the colours, the
        // coverage layer holds the alpha.
        // ------------------------------------------------------------------

        // the colour layer: a bgr canvas, the primitives of opencv work on
        // it exactly as they work on the picture of the pipeline.
        cv::Mat& color_layer();

        // the coverage layer: the alpha channel of the overlay.
        //
        // the drawing must be made in white on it: the value of a pixel is
        // then its coverage.
        cv::Mat& coverage_layer();

        // clear the two layers.
        //
        // it must be called before the drawing of a frame: the overlay of a
        // frame holds ONLY the drawing of that frame.
        void clear();

        // ------------------------------------------------------------------
        // the primitives of the drawing.
        //
        // they mirror the ones of the cpu osd of the pipeline: the same
        // boxes, the same labels, the same colours.
        // ------------------------------------------------------------------

        // a filled rectangle.
        void fill_rect(const cv::Rect& rect, const cv::Scalar& color);

        // the outline of a rectangle.
        void draw_rect(const cv::Rect& rect, const cv::Scalar& color, int thickness);

        // a line.
        void draw_line(const cv::Point& from, const cv::Point& to,
                       const cv::Scalar& color, int thickness);

        // a text, drawn with the built in font of opencv.
        void draw_text(const std::string& text, const cv::Point& origin,
                       double scale, const cv::Scalar& color, int thickness);

        // a text, drawn with a freetype font.
        //
        // the font is optional: when it is null, the text is not drawn.
        void draw_text_freetype(const cv::Ptr<cv::freetype::FreeType2>& font,
                                const std::string& text, const cv::Point& origin,
                                int font_size, const cv::Scalar& color);

    private:
        // draw the primitive on the colour layer AND on the coverage layer.
        //
        // the lambda is called twice: once with the colour layer and the
        // colour of the primitive, once with the coverage layer and WHITE
        // (the coverage of the drawing does not depend on its colour).
        void draw_on_both(const cv::Scalar& color,
                          const std::function<void(cv::Mat&, const cv::Scalar&)>& draw);

        // merge the colour layer and the coverage layer into the rgba
        // overlay.
        void merge();

        int m_width = 0;
        int m_height = 0;

        // the colour of the drawing.
        cv::Mat m_color;
        // the coverage of the drawing (the alpha channel). it holds 3
        // channels because the freetype of opencv only draws on a 3
        // channels canvas.
        cv::Mat m_coverage;
        // the result: the colour and the coverage merged.
        cv::Mat m_rgba;
        // true when the layers must be merged again.
        bool m_dirty = false;
    };
}
