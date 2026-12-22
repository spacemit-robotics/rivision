#pragma once

#include <memory>
#include <string>
#include <vector>
#include <cstdint>

#include <opencv2/core.hpp>

#include "vp/objects/vp_hw_frame.h"

/*
* ############################################################################
* vp_media_hw_frame.h
*
* the bridge between the frames of a device and the pictures of the host.
*
* why:
*
* a frame of a device (see objects/vp_hw_frame.h) describes a buffer that
* lives in the memory of an accelerator. the pipeline must be able to read
* it when a node needs the pixels, and it must be able to produce one when
* a device reads the picture of the host.
*
* the helpers below do that WITHOUT any vendor type: they only manipulate
* the virtual addresses and the strides of the frames. the vendor specific
* part (how the buffer is allocated, how it is mapped, how it is given back
* to the device) stays in the node that owns it.
*
* two kinds of buffers are handled:
*
*   1. a buffer of the device that is MAPPED in the address space of the
*      host. its pixels are readable by the cpu: the helpers convert it
*      into a cv::Mat.
*   2. a buffer of the host that is SHARED with a device (a dma buffer of a
*      device that happens to be mappable, a tensor of an engine that runs
*      on the host, ...). the helpers describe it as a hardware frame, so
*      that it can travel through the pipeline like any other frame of a
*      device.
*
* the color conversions are done by opencv: the formats of the devices are
* the formats of the video codecs, opencv knows them all.
* ############################################################################
*/
namespace vp_media {

    // the number of the planes of the format of the frame.
    // 0 when the format is unknown or compressed.
    int hw_frame_plane_count(const vp_objects::vp_hw_frame& frame);

    // true when the pixels of the frame can be read by the host.
    //
    // it needs:
    //   - a format the host can read (the compressed formats cannot),
    //   - a virtual address for every plane,
    //   - a geometry.
    bool hw_frame_is_host_readable(const vp_objects::vp_hw_frame& frame);

    // read the picture of the frame into a matrix of the host.
    //
    // the result is a BGR matrix (the format of the pipeline) whatever the
    // format of the frame is: nv12, nv21, i420, nv16, p010 and bgr/rgb are
    // all supported.
    //
    // it returns false when the frame cannot be read.
    //
    // the result is a COPY: the buffer of the device may be given back to
    // the device as soon as the caller drops the frame, a matrix that
    // pointed into it would become dangling.
    bool hw_frame_to_bgr(const vp_objects::vp_hw_frame& frame, cv::Mat& out);

    // read the picture of the frame into a matrix of the host, at a
    // DIFFERENT resolution than the one of the frame.
    //
    // why:
    //
    // the inference engines work on a small picture (640x640 for a yolov8)
    // while the source is usually a full hd one. reading the picture at
    // its own resolution and resizing it afterwards means:
    //
    //   1. a copy of 6MB per picture (1920x1080x3), which costs about 25ms
    //      on a riscv core,
    //   2. a conversion of the 2 million pixels of the picture, when only
    //      the 400 000 pixels of the network input are needed.
    //
    // this helper scales WHILE it converts: the pixels of the device are
    // read at the resolution the caller needs. the result is the same
    // picture, resized (the bilinear interpolation of ffmpeg, the very same
    // one the decoder and the encoder of the media layer use).
    //
    // it returns false when the frame cannot be read, or when the requested
    // size is not usable.
    bool hw_frame_to_bgr_scaled(const vp_objects::vp_hw_frame& frame,
                                int dst_width,
                                int dst_height,
                                cv::Mat& out);

    // set the callback that reads the pixels of the frame, so that the
    // pipeline can materialize the picture of a frame meta on demand (see
    // vp_frame_meta::ensure_cpu_frame).
    //
    // it does nothing when the frame cannot be read by the host.
    void attach_hw_frame_cpu_reader(const vp_objects::vp_hw_frame_ptr& frame);

    // describe a matrix of the host as a frame of a device.
    //
    // it is used when a device reads a picture of the host: the picture is
    // described with the layout the device expects (the format, the stride,
    // the virtual address), and the release callback gives the memory back
    // to its owner.
    //
    // the matrix must stay alive until the release callback is called: the
    // frame does not own the memory, it only describes it.
    //
    // it returns nullptr when the matrix is empty.
    vp_objects::vp_hw_frame_ptr make_host_hw_frame(const cv::Mat& picture,
                                                    std::function<void()> release = nullptr);

    // the number of the bytes of a line of a frame of the given format.
    // (it is a shortcut for vp_objects::vp_hw_frame_line_bytes)
    size_t hw_frame_line_bytes(vp_objects::vp_hw_pixel_format format, int width, int stride);

    // the layout of a packed nv12 picture.
    //
    // it is the intermediate form used when a picture of the host has to be
    // written into a buffer of a device: the luma plane first, then the
    // chroma plane (the u and the v interleaved).
    struct vp_hw_nv12_buffer {
        // the pixels of the picture.
        std::vector<uint8_t> data;
        // the number of bytes of a line of the luma plane.
        int luma_stride = 0;
        // the number of bytes of a line of the chroma plane.
        int chroma_stride = 0;
        int width = 0;
        int height = 0;
    };

    // convert a bgr picture of the host into a packed nv12 picture.
    //
    // it is the EXACT inverse of hw_frame_to_bgr for the nv12 format: the
    // same matrix (the bt709 one) and the same colour range are used, so
    // that a picture that goes through both of them comes back unchanged.
    // that property is what makes the software device able to blend an
    // overlay without shifting the colours of the background.
    //
    // the colour range is the LIMITED one (the "tv" range, 16..235 for the
    // luma): it is the range of the video streams, the range of the frames
    // of the hardware devices of the board, and the range the opencv
    // conversions work with. the pictures of the pipeline live in that
    // range, so no conversion of the range is needed here.
    //
    // it returns false when the picture cannot be converted.
    bool hw_bgr_to_nv12(const cv::Mat& bgr, vp_hw_nv12_buffer& out);

    // the description of one box to draw in the memory of a device.
    //
    // it is duplicated here (and not shared with the port of the devices)
    // so that this header stays free of the port: the helper below only
    // needs the geometry of the box and its colour.
    struct vp_hw_box_geometry {
        int x = 0;
        int y = 0;
        int width = 0;
        int height = 0;
        int thickness = 2;
        // the colour of the border, in bgr.
        uint8_t b = 0;
        uint8_t g = 0;
        uint8_t r = 0;
    };

    // blit a SMALL BGR bitmap in the planes of an nv12 frame.
    //
    // WHY IT EXISTS:
    //
    // the labels of the targets are TEXT: the 2d engine of the device cannot
    // draw them (it draws rectangles), and the rgba overlay path that draws
    // them costs 53ms per frame because it builds and uploads a FULL SCREEN
    // rgba picture.
    //
    // but a label is a SMALL picture (about 100x20 pixels). the text is
    // rasterized on the host, ONCE per label (the result is cached), and it
    // is then written in the nv12 picture of the device where it lies:
    //
    //   - the cost is the few hundred pixels of the label: about 5KB of
    //     memory traffic instead of the 30MB of the rgba overlay path,
    //   - the picture never comes back to the host,
    //   - no rgba overlay is built at all.
    //
    // the bitmap is written with the SAME colour conversion as the borders
    // of the boxes (bt.601 in the limited range), so that the text has the
    // same colours as the rest of the osd.
    //
    // the alpha of the bitmap is used: a transparent pixel leaves the
    // picture untouched. it is what makes the antialiasing of the text work.
    //
    // it returns false when the frame is not an nv12 frame, when it is not
    // writable by the host, or when the bitmap does not fit in the picture.
    bool hw_frame_blit_bgr_nv12(vp_objects::vp_hw_frame& frame,
                                const cv::Mat& bgr,
                                int dst_x,
                                int dst_y);

    // ------------------------------------------------------------------
    // THE NV12 NATIVE LABEL (ported from the upstream, 2026-12-08).
    // ------------------------------------------------------------------
    //
    // WHY IT EXISTS:
    //
    // the blit above mixes the label in the BGR domain: it reads the
    // destination pixel, converts it from nv12 to bgr, mixes it with the
    // source, and converts the result BACK to nv12.  that is TWO
    // conversions of the destination per pixel of the label, and the
    // destination is read FOUR times per block (the chroma of a block is
    // shared by four pixels).
    //
    // the measurement on the board (the upstream, 2026-12-03) is
    // unambiguous:
    //
    //   labels ON  : the osd threads burn 64..86% of a core EACH,
    //                 the blit costs 594 SECONDS of cpu for 16344 calls,
    //                 and the decode rate falls to 84.8 fps
    //   labels OFF : the osd threads burn 14% of a core each,
    //                 and the decode rate rises to 131.2 fps
    //
    // the cost is paid AGAIN for every frame, even though the text of a
    // label does not change: the bitmap is cached, but the CONVERSION is
    // not.
    //
    // THE FIX:
    //
    // the conversion is done ONCE per text, and the RESULT is cached in
    // the nv12 domain: a luma plane and a chroma plane, per label.  the
    // writing in the picture is then a plain copy of the cached planes,
    // with the alpha of the source for the transparent pixels.
    //
    // the gain is not a factor of two: the copy does not do ANY
    // conversion at all, and it is done with the widest accesses the
    // cpu can do.
    //
    // THE COLOUR IS NOT EXACTLY THE SAME:
    //
    // the alpha of the antialiased edges of the text is mixed with the
    // destination in the BGR domain by the old path, and in the nv12
    // domain by the new one.  the difference is at most one unit on the
    // antialiased edges: it is invisible.
    struct vp_hw_label_nv12 {
        // the luma of the label in the LIMITED range (16..235), one byte
        // per pixel.
        //
        // it is EXACTLY the value that the reference path writes for an
        // OPAQUE pixel: a run of opaque pixels is then a plain COPY, and
        // not an approximation.
        cv::Mat luma;
        // the luma of the label in the FULL range (0..255), one byte per
        // pixel.
        //
        // it is the value that the reference path mixes with the
        // destination for a PARTIALLY transparent pixel: the mixing is
        // done in the full range, exactly like the reference does it.
        //
        // it is kept SEPARATE from the limited one because the round trip
        // limited -> full -> limited is LOSSY, and the loss would show up
        // as a difference of one unit on the antialiased edges.
        cv::Mat luma_full;
        // the alpha of every pixel of the label (one byte per pixel).
        //
        // it is the coverage of the glyphs: a transparent pixel leaves the
        // destination untouched.
        cv::Mat alpha;
        // the SOURCE of the label, in BGRA.
        //
        // it is ALWAYS in BGRA (a picture without an alpha channel is
        // converted, and its alpha is set to 255), because the blocks that
        // are not fully opaque are mixed with the destination, and the
        // mixing needs the EXACT colour and the EXACT alpha of the source.
        cv::Mat source;
        // ----------------------------------------------------------------
        // THE FOUR PARITIES OF THE CHROMA.
        // ----------------------------------------------------------------
        //
        // WHY FOUR:
        //
        // the chroma of an nv12 picture is ONE sample per 2x2 BLOCK of
        // luma, and the blocks of the picture are on the ABSOLUTE EVEN
        // coordinates.  the blocks of the label, on the other hand, are on
        // the coordinates of the LABEL.
        //
        // the two grids are aligned only when the position of the label is
        // EVEN.  when the label is drawn at an odd x (or an odd y), the
        // four pixels of a block of the picture belong to TWO DIFFERENT
        // blocks of the label, and the chroma of the block of the picture
        // is the average of four MIXED colours: it depends on the
        // destination, and it cannot be taken from the plane of the label.
        //
        // the position of a label is the position of the box of a target:
        // it is ARBITRARY, and it is odd half of the time.  a single plane
        // of chroma would then be read at the wrong offset, and the text
        // would come out with a fringe of the colour of the background.
        //
        // the four parities are therefore precomputed: the plane of the
        // parity (sx, sy) holds the chroma of the blocks of the picture,
        // for a label drawn at an x of the parity sx and at a y of the
        // parity sy.
        //
        // the cost is FOUR TIMES the chroma of the label: a label of
        // 128x38 has 64x19 blocks, that is 1216 samples, and the four
        // planes hold about 4900 of them: twelve kilobytes.  it is paid
        // ONCE per text.
        // ----------------------------------------------------------------
        struct vp_parity {
            // the chroma of the blocks, in the nv12 domain (the u and the
            // v interleaved).
            //
            // it is only meaningful for the blocks whose flag is 255 in
            // opaque_blocks.
            cv::Mat chroma;
            // the flag of the FULLY OPAQUE blocks: 255 means that the four
            // pixels of the block are inside of the label AND fully
            // opaque.
            //
            // it is the FAST PATH: the chroma of such a block is written
            // as it is, without reading the destination.
            //
            // it is the INTERIOR of the label, that is the vast majority
            // of its blocks.
            cv::Mat opaque_blocks;
            // the size of the two planes, in blocks.
            int block_width = 0;
            int block_height = 0;
        };
        // the four parities: the index is (sx + 2 * sy).
        vp_parity parity[4];

        bool empty() const { return luma.empty() || alpha.empty() || source.empty(); }
    };

    // build the NV12 native version of a label.
    //
    // the conversion is done ONCE per text, and the result is cached by
    // the caller (see vp_target_osd_node::label_nv12).
    bool build_label_nv12(const cv::Mat& bgr, vp_hw_label_nv12& out);

    // write a label in an nv12 picture, from its NV12 native version.
    //
    // it is the fast path of hw_frame_blit_bgr_nv12: no conversion is
    // done at all, the luma of the opaque pixels is a plain copy.
    bool hw_frame_blit_label_nv12(vp_objects::vp_hw_frame& frame,
                                  const vp_hw_label_nv12& label,
                                  int dst_x,
                                  int dst_y);

    // the COUNTERS of the blending of the labels.
    //
    // they tell how many pixels are really mixed, and how many are only
    // visited: the difference is the number of the transparent pixels,
    // which cost the walk of the loop but nothing else.
    //
    // they are the measure that makes the cost of ONE pixel known.
    struct vp_blit_counters {
        // the number of the calls of the blending.
        uint64_t calls = 0;
        // the number of the pixels of the bitmaps.
        uint64_t bitmap_pixels = 0;
        // the number of the pixels that were VISITED by the loop (the
        // clipped area of the bitmap).
        uint64_t visited_pixels = 0;
        // the number of the pixels that were actually MIXED (the opaque
        // ones).
        uint64_t blended_pixels = 0;
    };

    // the counters of the blending, since the last reset.
    const vp_blit_counters& blit_counters();

    // the counters of the blending, since the last reset.
    void reset_blit_counters();

    // draw the borders of the boxes DIRECTLY in the planes of an nv12 frame.
    //
    // WHY:
    //
    // the rgba overlay path builds a full screen rgba picture (4 bytes per
    // pixel) on the host, uploads it in the dma memory of the device, and
    // asks the 2d engine of the device to blend it on the picture of the
    // device. for a 1080p picture that is:
    //
    //   - 12MB of memsets (the colour layer, the coverage layer, the rgba),
    //   - 8MB written by the merge of the two layers,
    //   - 8MB copied from the host to the dma memory of the device,
    //   - 3MB read and 3MB written by the 2d engine.
    //
    // that is about 30MB of memory traffic and 53ms per frame, measured on
    // the board.
    //
    // but the picture of the device is MAPPED in the address space of the
    // host (the dma heap of the kernel is mmap'ed PROT_READ|PROT_WRITE, see
    // mpp/mpi/sys/dma_alloc.c): the cpu can write the pixels of the picture
    // of the device directly. the border of a box is a few hundred pixels:
    // drawing it in place costs a few microseconds, and NONE of the
    // machinery of the overlay is needed.
    //
    // the colour: the border is written in the nv12 domain. the conversion
    // of the bgr of the framework to the yuv of the video is the one of
    // bt.601 in the LIMITED range (the "tv" range), because that is the
    // range of the pictures the decoders of the board output:
    //
    //     Y  = 16 + (65.481 r + 128.553 g + 24.966 b) / 255
    //     U  = 16 + (-37.797 r - 74.203 g + 112.000 b) / 255
    //     V  = 16 + (112.000 r - 93.786 g - 18.214 b) / 255
    //
    // the yellow of the pipeline (255, 255, 0) gives (210, 16, 146): it
    // comes back as (255, 255, 0) when the picture is decoded.
    //
    // it returns false when the frame is not an nv12 frame, or when it is
    // not writable by the host.
    bool hw_frame_draw_boxes_nv12(vp_objects::vp_hw_frame& frame,
                                   const std::vector<vp_hw_box_geometry>& boxes);
}
