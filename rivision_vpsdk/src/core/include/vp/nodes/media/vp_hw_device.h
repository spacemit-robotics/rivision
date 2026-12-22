#pragma once

#include <memory>
#include <string>
#include <vector>

#include "vp/objects/vp_hw_frame.h"
#include "vp/nodes/media/vp_media_hw_frame.h"

/*
* ############################################################################
* vp_hw_device.h
*
* the port through which videopipe talks to an accelerator.
*
* why a port and not a direct call to the sdk of the vendor:
*
* the nodes of a pipeline that stays on a device are the same, whatever the
* device is: they decode, they infer, they draw the overlays, they encode.
* ONLY the last step of each of them is specific to the device.
*
* the port isolates that last step:
*
*     [videopipe node]  ->  [vp_hw_device]  ->  [the sdk of the vendor]
*                            ^
*                            |
*                     the only place that
*                     knows the vendor
*
* the consequences are:
*
* 1. the framework does NOT depend on the sdk of the vendor. the sdk is
*    included by ONE implementation of this port, and it is compiled only
*    when the option that enables it is on.
*
* 2. the nodes are TESTABLE. a software implementation of the port (the
*    buffers are the heap of the host, the blending is done by the cpu)
*    lets the whole logic of the nodes be verified on a machine that has
*    no accelerator: the frame flow, the ownership of the buffers, the
*    overlay, the fallback on the cpu path.
*
* 3. several devices can be supported at the same time: the node picks the
*    implementation of the port it needs (the rk one, the mpp one, the
*    software one) and the framework does not change.
*
* the port is deliberately SMALL. it only describes what a device must be
* able to do for the pipeline of videopipe:
*
*   - allocate a buffer that the device can read and write (a dma buffer),
*   - describe that buffer as a hardware frame,
*   - blend an rgba overlay on a background, in the memory of the device,
*   - give the buffer back to the device.
*
* the decoding and the encoding are NOT in the port: they produce and
* consume elementary streams, and videopipe already knows how to handle
* those. the codec of the device is driven by the node that owns it, with
* the sdk of the vendor, in the same way the v2d is driven.
* ############################################################################
*/
namespace vp_nodes {

    // the description of one box to draw in the memory of a device.
    //
    // it is the vendor neutral view of what the sdk of the device calls a
    // "rectangle": the coordinates are in pixels, the colour is a bgr
    // triplet, the thickness is in pixels.
    struct vp_hw_box {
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

    // the description of ONE label to draw in the memory of a device.
    //
    // it is the vendor neutral view of a small picture of the host: the
    // label is rasterized on the host, ONCE per label, and then written in
    // the memory of the device where it lies.
    //
    // the bitmap is a BGRA picture: the alpha channel tells the transparent
    // pixels from the opaque ones, and it is what makes the antialiasing of
    // the text work.
    struct vp_hw_label {
        // the picture of the label, in BGRA.
        cv::Mat bitmap;
        // the position of the top left corner of the label, in pixels.
        int x = 0;
        int y = 0;
        // ----------------------------------------------------------------
        // THE NV12 NATIVE VERSION OF THE LABEL (ported, 2026-12-08).
        // ----------------------------------------------------------------
        //
        // it is EMPTY when the conversion was not available: the blit then
        // falls back to the BGR path, which is correct but slow.
        //
        // when it is NOT empty, the blit uses it and does NO conversion at
        // all: this is the fast path (see vp_media_hw_frame.h).
        vp_media::vp_hw_label_nv12 nv12;
    };

    // the description of a buffer that the device can use.
    //
    // it is the vendor neutral view of what the sdk of the device calls a
    // "video frame" (the VideoFrameInfo of the rockchip mpp).
    struct vp_hw_buffer {
        // the geometry of the picture.
        int width = 0;
        int height = 0;
        // the format of the pixels.
        vp_objects::vp_hw_pixel_format pixel_format = vp_objects::vp_hw_pixel_format::unknown;
        // the colour range of the samples.
        vp_objects::vp_hw_color_range color_range = vp_objects::vp_hw_color_range::unspecified;
        // the dma file descriptors of the planes. they are the handles the
        // engines of the device use to reach the memory.
        std::vector<int> fds;
        // the virtual addresses of the planes, in the address space of the
        // host. they are null when the memory of the device is not shared
        // with the host.
        std::vector<void*> vir_addrs;
        // the physical addresses of the planes.
        std::vector<uint64_t> phy_addrs;
        // the stride of every plane, in bytes.
        std::vector<int> plane_strides;
        // the id of the buffer in the pool of the device.
        uint64_t buffer_id = 0;
        // the presentation timestamp, in microseconds.
        uint64_t pts_us = 0;
        // true when the frame is a key frame.
        bool key_frame = false;
    };

    // the pool of the buffers of a device.
    //
    // the pool owns the memory: the buffers are given back to it when the
    // last reference to the frame that describes them disappears.
    //
    // THE DEVICE IS A SHARED OBJECT (the defect E-88d):
    //
    // the frames that the device hands out hold a callback that gives the
    // buffer back to the pool.  the callback touches the mutex of the
    // device, so the device must NOT be destroyed while a frame that it
    // handed out is still alive.  the callback therefore keeps the device
    // ALIVE: it holds a shared pointer to it.
    //
    // without that, the frame is released after the death of the device
    // and the callback writes into a DESTROYED mutex: the process dies
    // with "terminate called after throwing an instance of
    // 'std::bad_alloc'" (the mutex of a destroyed object is in an
    // undefined state, and the lock throws).
    class vp_hw_device : public std::enable_shared_from_this<vp_hw_device> {
    public:
        virtual ~vp_hw_device() = default;

        // the name of the device, for the logs.
        virtual std::string name() const = 0;

        // true when the device is ready to be used.
        virtual bool ready() const = 0;

        // allocate a buffer for a picture of the given geometry.
        //
        // the returned frame OWNS the buffer: it is given back to the
        // device when the last reference to the frame disappears.
        //
        // it returns null when the buffer cannot be allocated.
        virtual vp_objects::vp_hw_frame_ptr acquire_buffer(int width, int height,
                                                           vp_objects::vp_hw_pixel_format format) = 0;

        // blend an rgba overlay on a background, IN the memory of the
        // device.
        //
        // the background is the picture of the device, the overlay is the
        // rgba picture the osd node built on the host.
        //
        // the result is a NEW buffer of the device: the background is left
        // untouched, the other branches of the pipeline still read it.
        //
        // it returns null when the blending failed.
        virtual vp_objects::vp_hw_frame_ptr blend(const vp_objects::vp_hw_frame& background,
                                                   const cv::Mat& rgba_overlay) = 0;

        // draw the boxes IN the memory of the device.
        //
        // this is the path that does NOT need an rgba overlay: the 2d engine
        // of the device draws the borders of the boxes directly in the nv12
        // picture of the device.
        //
        // why it matters:
        //
        // the rgba overlay path needs a full screen rgba picture (4 bytes
        // per pixel) that is uploaded in the dma memory of the device at
        // every frame: 8MB per frame for a 1080p picture, and a dma buffer
        // pool of 48MB for a single channel. the boxes path needs NOTHING:
        // the picture of the device is drawn in place.
        //
        // the result is a NEW buffer of the device: the background is left
        // untouched, the other branches of the pipeline still read it.
        //
        // it returns null when the drawing failed: the caller then falls
        // back to the rgba overlay path.
        virtual vp_objects::vp_hw_frame_ptr draw_boxes(const vp_objects::vp_hw_frame& background,
                                                        const std::vector<vp_hw_box>& boxes) = 0;

        // draw the boxes IN PLACE, in the picture of the device.
        //
        // WHY THIS IS DIFFERENT FROM draw_boxes:
        //
        // draw_boxes produces a NEW picture: the background is copied by the
        // 2d engine of the device, and the boxes are drawn on the copy. the
        // copy costs a full screen read and a full screen write in the
        // memory of the device, and it needs a second buffer.
        //
        // this method draws the borders DIRECTLY in the picture of the
        // device: the picture is modified where it lies, and NOTHING is
        // copied, NOTHING is allocated, and the dma memory of the overlay
        // does not exist at all.
        //
        // it is possible because the picture of the device is MAPPED in the
        // address space of the host: the dma heap of the kernel is mmap'ed
        // PROT_READ|PROT_WRITE (see mpp/mpi/sys/dma_alloc.c), so the cpu can
        // write the pixels of the picture of the device.
        //
        // it returns false when the device cannot do it: the picture is not
        // mapped in the host, the format is not nv12, or the device does not
        // share its memory with the host. the caller then falls back to the
        // rgba overlay path.
        //
        // IMPORTANT:
        //
        // the picture is MODIFIED: the caller must own it exclusively. it
        // must not be the picture of the decoder, whose buffer is shared
        // with the other branches of the pipeline.
        virtual bool draw_boxes_in_place(vp_objects::vp_hw_frame& picture,
                                         const std::vector<vp_hw_box>& boxes) {
            (void)picture;
            (void)boxes;
            return false;
        }

        // draw the boxes in a picture that is OWNED by the caller, without
        // the rgba overlay.
        //
        // it is the path that removes the overlay for good:
        //
        //   - the background is copied in a buffer of the device (the copy
        //     is done by the cpu, through the mapping of the host: it is a
        //     memcpy of the two planes of the nv12, not a picture that
        //     comes back to the host),
        //   - the borders are drawn IN PLACE in that buffer, which the
        //     caller owns exclusively,
        //   - the result is returned: no overlay, no upload in the dma
        //     memory, no 2d engine, no pool of 48MB for the overlay.
        //
        // the copy is needed because the picture of the decoder is SHARED:
        // the asynchronous detector reads it in its own thread, and the
        // encoder may read it too. the drawing must not touch it.
        //
        // it returns null when the device cannot do it: the caller then
        // falls back to the rgba overlay path.
        virtual vp_objects::vp_hw_frame_ptr draw_boxes_without_overlay(
            const vp_objects::vp_hw_frame& background,
            const std::vector<vp_hw_box>& boxes) {
            (void)background;
            (void)boxes;
            return nullptr;
        }

        // draw the boxes DIRECTLY in the picture of the device, WITHOUT any
        // copy, when the picture can be locked exclusively.
        //
        // it is the ZERO COPY path: the pixels of the picture of the
        // decoder are modified where they lie, and no buffer is allocated
        // at all. the memory traffic is the few hundred pixels of the
        // borders: nothing else.
        //
        // WHY THE PICTURE CAN BE LOCKED:
        //
        // the picture of the decoder is shared with the asynchronous
        // detector, which reads it in its own thread. the lock is the
        // LEASE of the pixels of the frame (see vp_hw_frame): the readers
        // take it in the shared role, and this method takes it in the
        // exclusive role. the readers that are already reading wait, and
        // the readers that come after wait too: the pixels are never read
        // while they are modified.
        //
        // WHY IT IS NOT THE DEFAULT:
        //
        // the lease makes the detector WAIT for the drawing. the drawing
        // is fast (a few microseconds), but the wait is on the critical
        // path of the detection, and the detection is the thing that
        // limits the rate of the boxes. the path that copies (3.1MB, about
        // 1ms) never blocks the detector at all.
        //
        // it returns false when the picture cannot be locked (a reader
        // holds it and the caller does not want to wait), or when the
        // device cannot do it: the caller then falls back to the copy.
        virtual bool draw_boxes_zero_copy(vp_objects::vp_hw_frame& picture,
                                          const std::vector<vp_hw_box>& boxes,
                                          bool wait_for_readers) {
            (void)picture;
            (void)boxes;
            (void)wait_for_readers;
            return false;
        }

        // draw the boxes with the 2d engine of the device, in ONE task.
        //
        // the borders of the boxes are written in an A8 mask (one byte per
        // pixel), and ONE blend of the background with the colour of the
        // border, with the mask as the alpha, draws all of them at once.
        //
        // WHY IT EXISTS:
        //
        // the solid fill of the engine (V2D_AddFillTask) only works when
        // the origin of the rectangle is a multiple of 16 pixels: the
        // luma plane of an nv12 picture holds one byte per pixel, so an
        // horizontal offset of x pixels is an offset of x bytes in the dma
        // memory, and the engine reads the picture 16 bytes at a time. the
        // borders of the boxes are at arbitrary places, so they CANNOT be
        // drawn with a fill on this chip. the mask has no such constraint.
        //
        // it returns null when the device cannot do it: the caller then
        // falls back to the path that draws on the host.
        virtual vp_objects::vp_hw_frame_ptr draw_boxes_v2d_mask(
            const vp_objects::vp_hw_frame& background,
            const std::vector<vp_hw_box>& boxes) {
            (void)background;
            (void)boxes;
            return nullptr;
        }

        // draw a SMALL label (a text) in the picture of the device.
        //
        // WHY IT EXISTS:
        //
        // the 2d engine of the device draws RECTANGLES: it cannot draw the
        // text of the labels. the historical path draws the text on a FULL
        // SCREEN rgba overlay that is built on the host and uploaded in the
        // dma memory of the device: 30MB of memory traffic and 53ms per
        // frame.
        //
        // but a label is a SMALL picture (about 100x20 pixels). the text is
        // rasterized on the host, ONCE per label (the result is cached), and
        // it is then written in the picture of the device where it lies:
        // about 5KB of memory traffic, and no full screen overlay at all.
        //
        // the picture is MODIFIED: the caller must own it exclusively, or
        // hold the lease of its pixels.
        //
        // it returns false when the device cannot do it: the caller then
        // falls back to the rgba overlay path.
        virtual bool draw_labels(vp_objects::vp_hw_frame& picture,
                                 const std::vector<vp_hw_label>& labels) {
            (void)picture;
            (void)labels;
            return false;
        }

        // draw the boxes AND the labels in the picture of the device,
        // WITHOUT any copy, under ONE lease.
        //
        // WHY THE TWO DRAWINGS MUST BE DONE TOGETHER:
        //
        // the zero copy path modifies the picture of the decoder, and the
        // picture is SHARED with the asynchronous detector, which reads it
        // in its own thread. the LEASE of the pixels is what makes the two
        // safe.
        //
        // if the boxes and the labels were drawn in two calls, the lease
        // would be released between them, and the detector could read the
        // picture while the text is written in it: the picture would show
        // HALF of the text.
        //
        // it returns false when the picture cannot be locked: the caller
        // then falls back to the copy.
        virtual bool draw_boxes_and_labels_zero_copy(vp_objects::vp_hw_frame& picture,
                                                     const std::vector<vp_hw_box>& boxes,
                                                     const std::vector<vp_hw_label>& labels,
                                                     bool wait_for_readers) {
            (void)picture;
            (void)boxes;
            (void)labels;
            (void)wait_for_readers;
            return false;
        }

        // the BREAKDOWN of the time spent in the zero copy drawing.
        //
        // WHY IT EXISTS:
        //
        // the zero copy drawing is MEASURED as a whole, but it does two
        // VERY different things:
        //
        //   - it WAITS for the detector to release the pixels (the lease),
        //     and that wait is not work: the thread is asleep,
        //   - it WRITES the boxes and the text in the picture, and that IS
        //     work: it is the cpu time of the pipeline.
        //
        // the two must not be mixed: a wait does not consume the cpu, and
        // a drawing does.  the counters of the two tell where the cpu of
        // the pipeline really goes.
        struct vp_zero_copy_timing {
            // the wait for the lease of the pixels (the detector).
            uint64_t lease_wait_us = 0;
            // the drawing of the borders of the boxes.
            uint64_t box_draw_us = 0;
            // the writing of the text of the labels.
            uint64_t label_blit_us = 0;
            // the total.
            uint64_t total_us = 0;
            // the NUMBER of the pixels that were mixed for the text.
            //
            // it is the measure that tells the cost of ONE PIXEL: the time
            // of the text divided by the number of the pixels.
            uint64_t label_pixels = 0;
            // the number of the calls of the blending (one per label).
            uint64_t label_blits = 0;
            // the CPU TIME of the blending of the text (the thread was
            // RUNNING), in microseconds.
            //
            // it is measured with CLOCK_THREAD_CPUTIME_ID: it EXCLUDES the
            // time the thread spent waiting for the cpu.
            uint64_t label_blit_cpu_us = 0;
            // the CPU TIME of the drawing of the borders, in microseconds.
            uint64_t box_draw_cpu_us = 0;
        };

        // the breakdown of the last zero copy drawing.
        //
        // it is valid only when the last call to
        // draw_boxes_and_labels_zero_copy() returned true.
        virtual vp_zero_copy_timing last_zero_copy_timing() const {
            return vp_zero_copy_timing();
        }

        // ------------------------------------------------------------------
        // THE EXHAUSTION OF THE POOL OF THE DEVICE (the P1-e fix).
        // ------------------------------------------------------------------
        //
        // the device takes its buffers from a pool of CMA, and the CMA of
        // the board is finite and SHARED by the decoders, the osd and the
        // encoders.  it was MEASURED on the board (2026-12-03): 91.5% of the
        // 1 GiB of CMA was used.
        //
        // when the pool is empty, the drawing of the boxes FAILS, and the
        // failure was SILENT: the caller got a nullptr and the frame was
        // published without its boxes.
        //
        // this counter makes the failure VISIBLE.  it is zero in a healthy
        // pipeline: a non zero value means that the CMA is too small for
        // the number of the streams.
        virtual uint64_t pool_exhaustions() const { return 0; }

        // ----------------------------------------------------------------------
        // THE NAMESPACES OF THE POOL (the port of the upstream P0-3 fix).
        // ----------------------------------------------------------------------
        //
        // a namespace is a named caller of the pool of the device.  Once one
        // is registered, the blocks of every pool are PARTITIONED between the
        // namespaces, and a caller only ever gets a block of its own
        // partition: two streams can no longer exchange a buffer, which is
        // the mechanism of the cross-talk of the upstream.
        //
        // the device that does not support the partition keeps the empty
        // implementation, so the callers do not need to test the device.
        virtual void register_buffer_namespace(const std::string& name) { (void)name; }

        // the number of the buffers that were given back by a caller that
        // does NOT own them: it must stay at ZERO.
        virtual uint64_t cross_namespace_releases() const { return 0; }

        // the number of the pools that the device created.
        virtual uint64_t pool_count() const { return 0; }

        // the description of a frame, for the logs and the error messages.
        static std::string describe(const vp_hw_buffer& buffer);
    };
}
