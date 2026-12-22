#pragma once

#include <atomic>
#include <chrono>
#include <memory>
#include <mutex>
#include <string>

#include "vp/nodes/osd/vp_target_osd_node.h"
#include "vp/nodes/vp_detection_slot.h"
#include "vp/nodes/media/vp_hw_device.h"
#include "vp/nodes/media/vp_media_hw_overlay.h"

/*
* ############################################################################
* vp_hw_osd_device_node.h
*
* the osd node that blends the overlays IN the memory of a device.
*
* why:
*
* the cpu osd node of the pipeline draws the targets on a COPY of the picture
* of the host (the osd_frame member of the meta). on a pipeline that runs on
* an accelerator, that copy is the whole point of the acceleration that is
* thrown away:
*
*     rtsp ---> vdec --(nv12 dma)---> npu --(dma)---> osd --(nv12 dma)---> venc
*                                          |
*                                          +--> the boxes are drawn on the
*                                               cpu, in a bgr picture of the
*                                               host, then converted back to
*                                               nv12: two full frame copies
*                                               per frame.
*
* this node removes them:
*
*   1. the drawing of the targets is the one of the pipeline (the very same
*      code as the cpu osd node), but it is drawn on a TRANSPARENT rgba
*      overlay instead of on a copy of the picture.
*   2. the overlay is given to the device, which blends it on the picture of
*      the device with its 2d engine.
*   3. the result is a new dma buffer of the device: the original picture is
*      not touched, the other branches of the pipeline still read it.
*
* the picture of the host is NEVER materialized: the pipeline that uses this
* node never pays the price of a copy.
*
* the node falls back to the cpu osd when the device cannot do the blending
* (the device is not available, the picture is not in the memory of the
* device, ...): the pipeline still produces a picture, it is just slower.
*
* example:
*   auto osd = std::make_shared<vp_nodes::vp_hw_osd_device_node>(
*       "osd_0", "./vp_data/font/NotoSansCJKsc-Medium.otf");
*   osd->set_device(std::make_shared<vp_nodes::vp_hw_software_device>());
* ############################################################################
*/
namespace vp_nodes {

    // the options of the hardware osd node.
    struct vp_hw_osd_options {
        // fall back to the cpu osd when the device cannot blend.
        //
        // when it is false, a failure of the blending drops the frame:
        // the pipeline is then strictly zero copy, and a frame that
        // cannot be annotated is not published.
        bool fallback_to_cpu = true;

        // draw the boxes with the 2d engine of the device, IN the picture
        // of the device.
        //
        // WHY:
        //
        // the rgba overlay path needs a full screen rgba picture (4 bytes
        // per pixel) that is uploaded in the dma memory of the device at
        // every frame: 8MB per frame for a 1080p picture, and a dma buffer
        // pool of 48MB for a single channel. it also costs two full screen
        // memsets and a full screen pixel loop on the cpu, per frame.
        //
        // the boxes path needs NONE of that: the 2d engine draws the
        // borders directly in the nv12 picture of the device.
        //
        // it is turned off when the pipeline draws something else than
        // boxes (text, tracks, sub targets): the device cannot draw them.
        //
        // MEASURED ON THE BOARD (k3, 1920x1080):
        //
        // the drawing is correct, but the sdk of the vendor waits for the
        // fence of EVERY task of the job: 207ms per frame, against 2ms for
        // the rgba overlay of the host. the path is therefore OFF by
        // default: it is kept for the pipelines that cannot afford the
        // 48MB of dma memory of the overlay.
        bool hardware_boxes = false;

        // draw the boxes DIRECTLY in the picture of the device, IN PLACE.
        //
        // WHY THIS IS THE BEST PATH:
        //
        // the picture of the device is mmap'ed in the address space of the
        // host (the dma heap of the kernel is PROT_READ|PROT_WRITE), so the
        // cpu can write the pixels of the picture directly:
        //
        //   - no rgba overlay is built (no 12MB of memsets, no 8MB of merge),
        //   - nothing is uploaded in the dma memory (no 8MB of copy),
        //   - the pool of the overlay (48MB per channel) does not exist,
        //   - the 2d engine of the device is not used at all, so the 207ms
        //     of the round trips to /dev/v2d_dev are not paid.
        //
        // MEASURED ON THE BOARD (k3, 1920x1080):
        //
        //   - the rgba overlay path: 53ms per frame (clear 7.5ms, draw 4.9ms,
        //     merge 29.9ms, blend 10.8ms),
        //   - the in place drawing: a few microseconds.
        //
        // it needs a picture the node owns EXCLUSIVELY: the picture of the
        // decoder is shared with the other branches of the pipeline, so a
        // copy of it is made when the picture is not owned. the copy is made
        // by the DMA engine (a bitblit), not by the cpu: it is 3MB of
        // memory traffic of the device, and no copy of the pixels on the
        // host.
        bool in_place_boxes = false;

        // draw the boxes DIRECTLY in the picture of the decoder, WITHOUT
        // ANY COPY.
        //
        // WHY IT IS DIFFERENT FROM in_place_boxes:
        //
        // the in place path copies the picture of the decoder in a buffer
        // of the device (3.1MB of memcpy per frame and per channel) and
        // draws the borders in the copy. the copy exists because the
        // picture of the decoder is SHARED: the asynchronous detector reads
        // it in its own thread, and the drawing must not touch a picture
        // that is being read.
        //
        // the zero copy path removes the copy: the borders are written in
        // the picture of the decoder itself, and the coordination with the
        // detector is done by the LEASE of the pixels of the frame (see
        // vp_hw_frame::vp_hw_pixel_lease):
        //
        //   - the detector holds the lease in the shared role while it
        //     reads the picture,
        //   - the osd node takes it in the exclusive role while it writes
        //     the borders.
        //
        // the two never overlap: the pixels are never read while they are
        // modified, and nothing is copied.
        //
        // the cost of the lease is the WAIT of the drawing when the
        // detector is reading the picture. it is bounded by the read of the
        // picture (17ms on a riscv core for a 1080p picture), and the copy
        // would have cost the same order of magnitude. when wait_for_zero_copy
        // is off, the drawing does NOT wait: it falls back to the copy, and
        // the frame is always produced.
        //
        // MEASURED ON THE BOARD (k3, 1920x1080, 5 channels at 30fps):
        //
        //   - the copy: 3.1MB per frame and per channel, 465MB/s of memory
        //     traffic for a few hundred pixels of borders,
        //   - the zero copy: a few hundred bytes, and the picture never
        //     leaves the dma memory.
        //
        // it needs in_place_boxes to be on: it is the same path, with the
        // copy removed.
        bool zero_copy_boxes = false;

        // wait for the readers of the picture when the zero copy path is
        // used.
        //
        // when it is on (the default), the drawing waits for the detector
        // to finish reading the picture, and the copy is NEVER made.
        //
        // when it is off, the drawing does not wait: it falls back to the
        // copy of the picture when a reader holds it. the frame rate is
        // then the same as the in place path, and the zero copy is used
        // only on the frames nobody is reading.
        bool wait_for_zero_copy = true;

        // draw the boxes with the 2d ENGINE of the device, in ONE task.
        //
        // the borders of the boxes are written in an A8 mask by the cpu, and
        // ONE blend of the 2d engine of the device draws all of them at
        // once. the picture never comes back to the host.
        //
        // WHY IT EXISTS:
        //
        // the solid fill of the engine (V2D_AddFillTask) only works when
        // the origin of the rectangle is a multiple of 16 pixels on this
        // chip: the luma plane of an nv12 picture holds one byte per pixel,
        // so an horizontal offset of x pixels is an offset of x bytes in the
        // dma memory, and the engine reads the picture 16 bytes at a time.
        // the borders of the boxes are at arbitrary places, so they cannot
        // be drawn with a fill at all. the mask has no such constraint.
        //
        // MEASURED ON THE BOARD (k3, 1920x1080):
        //
        //   - the cost of the job is CONSTANT: 3.7ms for 1 box, 3.7ms for
        //     20 boxes (the engine reads the whole mask whatever the number
        //     of the boxes),
        //   - the engine raises NO error interrupt,
        //   - the mask decides what is painted: the border is painted, the
        //     middle of the box is not, and the rest of the picture is
        //     untouched.
        //
        // it needs a copy of the picture of the device: the picture of the
        // decoder is shared with the asynchronous detector, and the drawing
        // must not touch it.
        bool v2d_mask_boxes = false;

        // draw the LABELS (the text) in the picture of the device.
        //
        // WHY:
        //
        // the 2d engine of the device draws RECTANGLES: it cannot draw the
        // text of the labels. the historical path draws the text on a FULL
        // SCREEN rgba overlay that is built on the host and uploaded in the
        // dma memory of the device at every frame: 30MB of memory traffic
        // and 53ms per frame (measured on the board).
        //
        // but a label is a SMALL picture (about 100x20 pixels). the text is
        // rasterized on the host, ONCE per label (the result is cached by
        // the osd node), and it is then written in the picture of the
        // device where it lies:
        //
        //   - the cost is about 5KB of memory traffic per label,
        //   - the picture never comes back to the host,
        //   - no rgba overlay is built at all.
        //
        // it is ON by default: a pipeline that wants the labels AND the
        // fast paths wants both.
        bool device_labels = true;

        // draw the picture ONCE per camera, and let the branches of the
        // several published streams clone the picture that is ALREADY
        // drawn.
        //
        // WHY (it is the design of the reference sample of the board):
        // the drawing is what forces the osd of every branch to hold its own
        // copy of the picture. with one drawing per camera, the picture is
        // never shared by two drawings at the same time, and the zero copy
        // path is safe for every branch - it is where the 500 MB/s of
        // memcpy disappear.
        //
        // HOW IT WORKS: the osd of the source draws, and it stamps the
        // picture in the hw_osd_frame member of the meta. the branches are
        // CLONES of that meta (the clone copies the meta and SHARES the
        // hardware frame), so a branch sees the stamp and publishes the
        // picture as it is, without drawing again.
        //
        // IT IS A NO-OP WITHOUT THE SEVERAL STREAMS: the osd is then the
        // only one that sees the picture, and the picture it receives has
        // no hw_osd_frame yet.
        bool draw_once_per_camera = false;

        // the thickness of the box of the target.
        int bbox_thickness = 2;

        // pick the device AUTOMATICALLY when none was set.
        //
        // the factory gives the hardware device when the board is really
        // there, and the software one otherwise (see
        // vp_hw_device_factory.h). the pipeline is then written once: it
        // runs on the hardware on a board, and it runs on the cpu on a
        // developer machine, without a single change.
        //
        // it is turned off when the caller sets the device itself: an
        // explicit device is always honoured.
        bool auto_device = true;
    };

    class vp_hw_osd_device_node : public vp_target_osd_node {
    private:
        // the device that does the blending.
        std::shared_ptr<vp_hw_device> m_device;

        // the overlay the targets are drawn on.
        vp_media::vp_hw_overlay m_overlay;

        // the options.
        vp_hw_osd_options m_options;

        // the slot the results of an ASYNCHRONOUS detector are published in.
        //
        // when it is set, the node draws the FRESHEST results of the slot
        // instead of the targets of the frame meta.
        //
        // WHY:
        //
        // an asynchronous detector publishes its results in the slot, NOT in
        // the frame meta: they belong to a frame that the pipeline has
        // already delivered, and the meta of the frame that is being drawn
        // has no target at all.
        //
        // the boxes are then the ones of the last detection: they are a bit
        // older than the picture they are drawn on. that is the price of the
        // decoupling, and it is the price every industrial vision pipeline
        // pays.
        std::shared_ptr<vp_detection_slot> m_detection_slot;

        // ----------------------------------------------------------------
        // THE SEVERAL SLOTS: the FUSION of the results of several models.
        // ----------------------------------------------------------------
        //
        // ONE camera may watch SEVERAL models (CameraConfig::model_ids),
        // and the deployment usually wants the boxes of ALL of them on the
        // published picture: a camera that watches a person detector AND a
        // vehicle detector must show BOTH.
        //
        // WHY IT IS A LIST AND NOT A SINGLE SLOT:
        //
        // the slot is the meeting point of ONE detector and the osd nodes.
        // a camera that watches several models has SEVERAL slots (one per
        // model), and the osd must read them ALL: the boxes of the models
        // are simply CONCATENATED, and the osd draws them exactly as it
        // draws the boxes of a single model.
        //
        // WHY IT IS NOT A "MERGE NODE" IN THE GRAPH:
        //
        // a fusion node that would sit between the detectors and the osd
        // would have to RECEIVE the frames of every branch and to rebuild
        // the picture: it would break the DECOUPLING that makes the video
        // path independent of the inference (the video would run at the
        // rate of the SLOWEST model instead of the rate of the source).
        //
        // the fusion is therefore done at the READING side: the osd asks
        // each slot for its freshest result and draws them together. the
        // cost is a few boxes, and the benefit is that the picture keeps
        // the rate of the source.
        //
        // THE ORDER:
        //
        // the targets are concatenated in the order of the slots, and the
        // order of the slots is the order of the declaration of the models.
        // it is stable, and it is the order in which the application
        // declared the models.
        struct vp_slot_binding {
            // the id of the model that publishes in the slot.
            std::string model_id;

            // the slot itself.
            std::shared_ptr<vp_detection_slot> slot;

            // the targets of the last snapshot of the slot.
            //
            // they are kept here so that the boxes are not cloned for every
            // frame of the video: the snapshot is taken again only when the
            // detector published something new.
            std::vector<std::shared_ptr<vp_objects::vp_frame_target>> targets;

            // the version of the slot the cached targets come from.
            uint64_t version = 0;
        };
        std::vector<vp_slot_binding> m_slot_bindings;

        // the targets of the last snapshot of the slot.
        //
        // they are kept here so that the boxes are not cloned for every
        // frame of the video: the snapshot is taken again only when the
        // detector published something new.
        std::vector<std::shared_ptr<vp_objects::vp_frame_target>> m_slot_targets;

        // the version of the slot the cached targets come from.
        uint64_t m_slot_version = 0;

        // true when the last frame has been blended by the device.
        bool m_device_blend_succeeded = false;

        // the number of the frames that could not be blended.
        std::atomic<uint64_t> m_blend_failures{0};

        // the number of the frames that were drawn by the 2d engine of the
        // device, without any rgba overlay.
        // IT IS ATOMIC: the drawing runs on the thread of every stream, and a
        // plain uint64_t incremented from several of them is a data race.  it
        // is only read by the report, so the cost of the atomic is irrelevant.
        std::atomic<uint64_t> m_hardware_box_frames{0};

        // the number of the frames that a branch published WITHOUT drawing,
        // because the picture of the camera was already drawn by the osd of
        // the source (see draw_once_per_camera).
        //
        // WHY IT IS A COUNTER: it is the proof that the short circuit works.
        // a branch that draws again is a branch that costs a drawing per
        // stream, and the number tells the two cases apart.
        std::atomic<uint64_t> m_shared_drawn_frames{0};

        // the number of the frames whose drawing by the 2d engine failed.
        std::atomic<uint64_t> m_hardware_box_failures{0};

        // the time spent in the four steps of the rgba overlay path, in
        // microseconds.
        //
        // they are the price of the path:
        //
        //   clear  : the two layers are emptied (12MB of memsets for a 1080p
        //            picture: the colour layer, the coverage layer and the
        //            rgba result),
        //   draw   : the targets are drawn on the two layers,
        //   merge  : the two layers are merged into the rgba overlay,
        //   blend  : the overlay is uploaded in the dma memory of the device
        //            and blended on the picture of the device.
        //
        // they are the numbers that tell whether the rgba overlay is worth
        // replacing by the boxes of the 2d engine (see the description of
        // the hardware_boxes option).
        std::atomic<uint64_t> m_clear_us{0};
        std::atomic<uint64_t> m_draw_us{0};
        std::atomic<uint64_t> m_merge_us{0};
        std::atomic<uint64_t> m_blend_us{0};

        // the number of the frames that went through the rgba overlay path.
        std::atomic<uint64_t> m_overlay_frames{0};

        // the time spent in the drawing of the boxes IN PLACE, in
        // microseconds, and the number of frames that went through that
        // path.
        //
        // it is the number that says what the overlay costs: the rgba path
        // costs 53ms per frame, this one costs a few microseconds.
        std::atomic<uint64_t> m_inplace_draw_us{0};
        std::atomic<uint64_t> m_inplace_draw_frames{0};

        // the time spent in the drawing of the boxes with the 2d engine of
        // the device (the mask path), and the number of those frames.
        std::atomic<uint64_t> m_v2d_mask_us{0};
        std::atomic<uint64_t> m_v2d_mask_frames{0};

        // the number of the frames the 2d engine could not draw.
        std::atomic<uint64_t> m_v2d_mask_failures{0};

        // the pictures that were published WITHOUT the drawing because the
        // device had nothing to draw on (or the drawing failed).
        //
        // they are NOT failures of the video: the picture is delivered, and
        // only the boxes are missing.  the counter exists so that a
        // deployment where the drawing never happens is visible instead of
        // silent.
        std::atomic<uint64_t> m_passthrough_frames{0};

        // the number of the frames that were recovered by the mask path
        // after the rgba overlay path failed (the P0 fix).
        //
        // it is the MEASUREMENT of the guard of the CMA: when it grows, the
        // rgba overlay pool is refused because the CMA is under pressure,
        // and the hardware mask path takes over.
        std::atomic<uint64_t> m_overlay_recovered_by_mask{0};

        // the time spent in the drawings that did NOT copy the picture,
        // and the number of those frames.
        //
        // they are the measurement of the zero copy path: the difference
        // between the two counters is the number of frames that had to
        // copy the picture because a reader held the pixels.
        std::atomic<uint64_t> m_zero_copy_us{0};
        // the number of the frames drawn without a copy (see m_hardware_box_frames:
        // it is atomic for the same reason).
        std::atomic<uint64_t> m_zero_copy_frames{0};
        std::atomic<uint64_t> m_zero_copy_failures{0};

        // the BREAKDOWN of the time of the zero copy path.
        //
        // the three counters are the accumulation of the three phases:
        //
        //   - lease_wait: the wait for the detector to release the pixels.
        //     it is NOT work: the thread sleeps.
        //   - box_draw: the writing of the borders of the boxes. it IS work.
        //   - label_blit: the writing of the text. it IS work.
        //
        // the sum of the two last ones is the real cpu time of the drawing.
        std::atomic<uint64_t> m_zero_copy_lease_wait_us{0};
        std::atomic<uint64_t> m_zero_copy_box_draw_us{0};
        std::atomic<uint64_t> m_zero_copy_label_blit_us{0};

        // the number of the pixels that were mixed for the text, and the
        // number of the calls of the blending.
        //
        // they give the cost of ONE PIXEL of the text: the time of the text
        // divided by the number of the pixels.
        std::atomic<uint64_t> m_zero_copy_label_pixels{0};
        std::atomic<uint64_t> m_zero_copy_label_blits{0};

        // the CPU TIME of the drawing (the thread was RUNNING).
        //
        // it is the counterpart of the wall time: the wall time includes
        // the preemption of the thread by the other threads of the
        // pipeline, the cpu time does not.
        std::atomic<uint64_t> m_zero_copy_box_draw_cpu_us{0};
        std::atomic<uint64_t> m_zero_copy_label_blit_cpu_us{0};

        // the boxes of the last frame, in the vocabulary of the device.
        std::vector<vp_hw_box> collect_boxes(const std::shared_ptr<vp_objects::vp_frame_meta>& meta);

        // the labels of the last frame, in the vocabulary of the device.
        //
        // they are the TEXT of the targets, rasterized on the host and
        // written in the picture of the device where it lies.
        //
        // it is the counterpart of collect_boxes for the TEXT: the 2d engine
        // of the device draws the borders, it cannot draw the text.
        std::vector<vp_hw_label> collect_labels(const std::shared_ptr<vp_objects::vp_frame_meta>& meta);

        // the STATUS LINE of the picture: the frame rates, the number of
        // objects, ...
        //
        // it is drawn in the TOP LEFT corner of the picture, and it is
        // written in the picture of the device exactly like the labels of
        // the targets: it is one more small bitmap.
        //
        // WHY IT IS A LABEL AND NOT A SPECIAL CASE:
        //
        // the status line is TEXT: it is rasterized on the host (and
        // cached: the text changes only once per report), and it is written
        // in the picture of the device where it lies. it therefore costs
        // about 5KB of memory traffic and it does NOT bring the full
        // screen rgba overlay back.
        //
        // it is written under the SAME lease as the boxes and the labels of
        // the targets: the detector never reads a picture with half of the
        // text on it.

        // write the labels (the text) in the picture of the device.
        //
        // the text is rasterized on the host, ONCE per text (the result is
        // cached), and it is written in the picture of the device where it
        // lies.
        //
        // the labels are OPTIONAL: when they cannot be written, the frame is
        // published anyway (the boxes are there, the text is not).
        void draw_labels_in_frame(vp_objects::vp_hw_frame& picture,
                                  const std::shared_ptr<vp_objects::vp_frame_meta>& meta);

        // keep the texts of the labels of the frame for the logs.
        void record_labels([[maybe_unused]] const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                           [[maybe_unused]] const std::vector<vp_hw_label>& labels);

        // the labels that the node drew on the last frame.
        //
        // they are the TEXTS: the sample prints them, so that the objects
        // that are detected are visible in the logs and not only in the
        // picture.
        std::vector<std::string> m_last_labels;

        // the number of the frames whose labels were written in the picture
        // of the device.
        // the frames that carried a label, and the time of the text (see
        // m_hardware_box_frames: they are atomic for the same reason).
        std::atomic<uint64_t> m_label_frames{0};

        // the time spent in the writing of the labels, in microseconds.
        std::atomic<uint64_t> m_label_us{0};

        // the number of the frames whose labels could NOT be written.
        std::atomic<uint64_t> m_label_failures{0};

        // the STATUS LINE of the picture.
        //
        // it is the text that the caller wants to see on the picture: the
        // frame rates, the number of objects, ...
        //
        // it is written in the picture of the device like a label of a
        // target: it is rasterized on the host and it is written where it
        // lies.
        //
        // the mutex protects it: the caller sets it from its own thread,
        // and the node reads it from the thread of the pipeline.
        mutable std::mutex m_status_mutex;
        std::string m_status_text;

        // draw the frame rate of the node itself at the end of the status
        // line.
        //
        // WHY THE NODE MEASURES IT:
        //
        // the node KNOWS the rate of the frames it processes: it is the
        // rate of the video that reaches the encoder, and therefore the
        // rate the clients receive. it is the number that the user of the
        // stream cares about, and it does not depend on the polling of the
        // caller (the caller refreshes the status line a few times per
        // second, the node measures it every frame).
        bool m_show_fps = false;

        // the number of the frames the node processed since the beginning.
        std::atomic<uint64_t> m_processed_frames = 0;

        // the window of the measurement of the frame rate.
        //
        // the frames are counted in the window, and the rate is computed
        // when the window is over: the rate is therefore the number of
        // frames of the last COMPLETE window, and it does not jump.
        // the frames of the current window of the fps measurement.
        //
        // IT IS NOT ATOMIC ON PURPOSE: it is not a counter that is only
        // reported, it is the STATE of the measurement (it is reset and read
        // to compute m_measured_fps).  making it atomic would not make the
        // measurement consistent anyway (the reset and the division are two
        // operations), and the fps is a display value: the worst case is a
        // slightly wrong number for one window.
        uint64_t m_fps_window_frames = 0;
        std::chrono::steady_clock::time_point m_fps_window_begin;
        bool m_fps_window_started = false;

        // the last measured frame rate.
        std::atomic<double> m_measured_fps = 0.0;

        // true when the pipeline draws something that the 2d engine of the
        // device cannot draw: the boxes are then drawn on the cpu.
        bool needs_cpu_overlay(const std::shared_ptr<vp_objects::vp_frame_meta>& meta);

    protected:
        // the target drawing of the pipeline, done on the overlay of the
        // device instead of on a copy of the picture of the host.
        void draw_targets(cv::Mat& canvas,
                          const std::shared_ptr<vp_objects::vp_frame_meta>& meta) override;

        // the targets that the node draws.
        //
        // they are the targets of the frame meta, or the FRESHEST results of
        // the detection slot when the node has one (see
        // set_detection_slot).
        const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& current_targets(
            const std::shared_ptr<vp_objects::vp_frame_meta>& meta);

        // scale the targets of a slot to the picture they are drawn on.
        //
        // the boxes of a slot are in the coordinate space of the picture they
        // were computed on.  the picture they are drawn on may have another
        // geometry (the publication resized the stream): the boxes are then
        // rescaled and clipped to the picture.
        //
        // it is the piece of logic that the SINGLE slot path and the FUSION
        // path share: it is written ONCE, so that the boxes of a camera
        // that watches several models are scaled exactly like the boxes of a
        // camera that watches one.
        void scale_targets_to_picture(
            const vp_detection_slot::vp_detection_result& result,
            const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
            std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& out);

        // draw the targets of the pipeline on the colour layer AND on the
        // coverage layer of the overlay.
        //
        // the coverage layer is the alpha channel of the overlay: it is
        // drawn in white, so that the value of a pixel IS its coverage.
        void draw_targets_on_overlay(const std::shared_ptr<vp_objects::vp_frame_meta>& meta);

        // the osd of the frame.
        //
        // the picture of the host is materialized ONLY when the fallback is
        // needed: it is the price of the fallback.
        std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(
            std::shared_ptr<vp_objects::vp_frame_meta> meta) override;

        // the fallback: the drawing of the targets on a copy of the picture
        // of the host.
        //
        // the picture of the host is materialized HERE, and only here: it is
        // the price of the fallback, it is paid only by the pipelines that
        // really need it.
        std::shared_ptr<vp_objects::vp_meta> fallback_to_cpu_osd(
            std::shared_ptr<vp_objects::vp_frame_meta> meta);

    public:
        vp_hw_osd_device_node(std::string node_name,
                              std::string font = "",
                              vp_hw_osd_options options = vp_hw_osd_options());
        ~vp_hw_osd_device_node() override;
        // the device that does the blending.
        //
        // it must be set BEFORE the node is started: a node without a device
        // always falls back to the cpu osd.
        //
        // when it is NOT set and the auto_device option is on (the default),
        // the node picks the device itself with the factory: the hardware
        // one when the board is there, the software one otherwise.
        void set_device(std::shared_ptr<vp_hw_device> device) {
            m_device = std::move(device);
            // an explicit device is always honoured: the automatic pick is
            // turned off.
            m_options.auto_device = false;
        }
        std::shared_ptr<vp_hw_device> device() const { return m_device; }

        // true when the last frame has been blended by the device.
        bool device_blend_succeeded() const { return m_device_blend_succeeded; }

        // the number of the frames the device could not blend.
        uint64_t blend_failures() const { return m_blend_failures.load(); }

        // the number of the frames the device drew with its 2d engine,
        // without any rgba overlay.
        uint64_t hardware_box_frames() const { return m_hardware_box_frames.load(); }

        // the number of the frames that a branch published WITHOUT drawing,
        // because the picture was already drawn by the osd of the source.
        uint64_t shared_drawn_frames() const { return m_shared_drawn_frames.load(); }

        // the number of the frames the device could not draw with its 2d
        // engine.
        uint64_t hardware_box_failures() const { return m_hardware_box_failures.load(); }

        // the style of the drawing.
        //
        // it is exposed here so that a caller can turn the labels off when
        // the boxes are drawn by the 2d engine of the device (the engine
        // cannot draw the text).
        vp_target_osd_style& osd_style() { return style; }
        const vp_target_osd_style& osd_style() const { return style; }

        // the slot the results of an ASYNCHRONOUS detector are published in.
        //
        // when it is set, the node draws the FRESHEST results of the slot
        // instead of the targets of the frame meta. it is the counterpart of
        // the slot of vp_async_yolov8_detector_node: the two nodes share it.
        void set_detection_slot(std::shared_ptr<vp_detection_slot> slot) {
            m_detection_slot = std::move(slot);
        }
        std::shared_ptr<vp_detection_slot> detection_slot() const { return m_detection_slot; }

        // -----------------------------------------------------------------
        // BIND a SECOND (or a third, ...) slot: the FUSION of the results.
        // -----------------------------------------------------------------
        //
        // a camera that watches SEVERAL models has one slot per model, and
        // the osd draws the boxes of ALL of them: the targets of the slots
        // are concatenated, and they are drawn exactly as the targets of a
        // single model are drawn.
        //
        // WHY THE READING SIDE AND NOT A NODE OF THE GRAPH:
        //
        // a node that would merge the results of the branches would have to
        // receive the FRAMES of every branch and to rebuild the picture:
        // the video would then run at the rate of the SLOWEST model, and
        // the decoupling that keeps the video at the rate of the source
        // would be lost.  the fusion is therefore done when the osd reads
        // the slots: the picture keeps the rate of the source, and the
        // boxes are the freshest ones of each model.
        //
        // the model id is only a LABEL: it is used by the logs and by the
        // report, and it lets the caller know which slot is which.
        //
        // it is IDEMPOTENT for a model id that is already bound: the
        // binding is replaced, and the old one is dropped.
        void bind_detection_slot(const std::string& model_id,
                                 std::shared_ptr<vp_detection_slot> slot);

        // the slots the node reads.
        const std::vector<vp_slot_binding>& slot_bindings() const {
            return m_slot_bindings;
        }

        // the total time spent in the hardware drawing of the boxes, in
        // microseconds.
        uint64_t hardware_box_us() const;

        // the number of calls to the hardware drawing of the boxes.
        uint64_t hardware_box_calls() const;

        // the time spent in the four steps of the rgba overlay path, in
        // microseconds: the emptying of the layers, the drawing of the
        // targets, the merge of the layers and the blending on the device.
        uint64_t overlay_clear_us() const { return m_clear_us.load(); }
        uint64_t overlay_draw_us() const { return m_draw_us.load(); }
        uint64_t overlay_merge_us() const { return m_merge_us.load(); }
        uint64_t overlay_blend_us() const { return m_blend_us.load(); }

        // the number of the frames that went through the rgba overlay path.
        uint64_t overlay_frames() const { return m_overlay_frames.load(); }

        // the time spent in the drawing of the boxes IN PLACE, in
        // microseconds, and the number of frames that went through that
        // path.
        uint64_t inplace_draw_us() const { return m_inplace_draw_us.load(); }
        uint64_t inplace_draw_frames() const { return m_inplace_draw_frames.load(); }

        // the time spent in the drawing of the boxes with the 2d engine of
        // the device (the mask path), and the number of those frames.
        uint64_t v2d_mask_us() const { return m_v2d_mask_us.load(); }
        uint64_t v2d_mask_frames() const { return m_v2d_mask_frames.load(); }

        // the number of the frames the 2d engine could not draw.
        uint64_t v2d_mask_failures() const { return m_v2d_mask_failures.load(); }

        // the pictures that were published without the drawing: the video
        // is intact, the boxes are missing.
        uint64_t passthrough_frames() const { return m_passthrough_frames.load(); }

        // the number of the frames that were recovered by the mask path
        // after the rgba overlay path failed (the P0 fix).
        uint64_t overlay_recovered_by_mask() const { return m_overlay_recovered_by_mask.load(); }

        // the time spent in the drawings that did NOT copy the picture of
        // the device, and the number of those frames.
        uint64_t zero_copy_us() const { return m_zero_copy_us.load(); }
        uint64_t zero_copy_frames() const { return m_zero_copy_frames.load(); }

        // the number of the frames the zero copy path could not use
        // because a reader (the detector) held the pixels.
        uint64_t zero_copy_failures() const { return m_zero_copy_failures.load(); }

        // ------------------------------------------------------------------
        // THE EXHAUSTION OF THE POOL OF THE DEVICE (the P1-e fix).
        // ------------------------------------------------------------------
        //
        // it is the number of times the device could NOT give a buffer to
        // the drawing: every one of them is a frame that was published
        // WITHOUT its boxes.
        //
        // it is zero in a healthy pipeline.  a non zero value means that
        // the CMA of the board is too small for the number of the streams.
        uint64_t pool_exhaustions() const {
            return m_device != nullptr ? m_device->pool_exhaustions() : 0;
        }

        // the BREAKDOWN of the time of the zero copy path.
        //
        // the sum of the two last ones (box_draw + label_blit) is the real
        // cpu time of the drawing: the first one (lease_wait) is a wait.
        uint64_t zero_copy_lease_wait_us() const { return m_zero_copy_lease_wait_us.load(); }
        uint64_t zero_copy_box_draw_us() const { return m_zero_copy_box_draw_us.load(); }
        uint64_t zero_copy_label_blit_us() const { return m_zero_copy_label_blit_us.load(); }

        // the number of the pixels that were mixed for the text.
        uint64_t zero_copy_label_pixels() const { return m_zero_copy_label_pixels.load(); }

        // the number of the calls of the blending.
        uint64_t zero_copy_label_blits() const { return m_zero_copy_label_blits.load(); }

        // the CPU TIME of the drawing of the borders, in microseconds.
        uint64_t zero_copy_box_draw_cpu_us() const { return m_zero_copy_box_draw_cpu_us.load(); }

        // the CPU TIME of the blending of the text, in microseconds.
        uint64_t zero_copy_label_blit_cpu_us() const { return m_zero_copy_label_blit_cpu_us.load(); }

        // the labels that the node drew on the last frame.
        //
        // they are the TEXTS of the targets: "person", "car", ...
        const std::vector<std::string>& last_labels() const { return m_last_labels; }

        // the number of the frames whose labels were written in the picture
        // of the device.
        uint64_t label_frames() const { return m_label_frames.load(); }

        // the time spent in the writing of the labels, in microseconds.
        uint64_t label_us() const { return m_label_us.load(); }

        // the number of the frames whose labels could not be written.
        uint64_t label_failures() const { return m_label_failures.load(); }

        // the STATUS LINE of the picture.
        //
        // the caller sets it, and it is drawn in the TOP LEFT corner of the
        // picture: the frame rates, the number of objects, ...
        //
        // it is written in the picture of the device exactly like the
        // labels of the targets: it costs about 5KB of memory traffic, and
        // it does NOT bring the full screen rgba overlay back.
        void set_status_text(const std::string& text) {
            std::lock_guard<std::mutex> lock(m_status_mutex);
            m_status_text = text;
        }
        std::string status_text() const {
            std::lock_guard<std::mutex> lock(m_status_mutex);
            return m_status_text;
        }

        // the STATUS LINE that is drawn on the picture.
        //
        // it is the text the caller set, followed by the frame rate when
        // the node was asked to draw it.
        std::string current_status_line() const;

        // draw the frame rate of the node at the end of the status line.
        //
        // the node measures it on EVERY frame (it is the rate of the
        // frames it processes: the rate the clients of the stream
        // receive), and it refreshes the status line when the measurement
        // changes.
        //
        // it is off by default: the caller sets the status line itself.
        void set_show_fps(bool show) { m_show_fps = show; }
        bool show_fps() const { return m_show_fps; }

        // the frame rate measured by the node, in frames per second.
        double measured_fps() const { return m_measured_fps.load(); }

        // the number of the frames the node processed.
        uint64_t processed_frames() const { return m_processed_frames.load(); }

        // the counters of the cache of the rasterized labels.
        //
        // they are the numbers that say whether the rasterization of the
        // text of the labels is really done ONCE per text.
        //
        // a MISS RATE that is not null means that the texts change at every
        // frame (a label that carries the score of the detection, for
        // instance), and the cost of the rasterization is then paid at
        // every frame.
        uint64_t label_cache_hits() const { return m_label_cache_hits; }
        uint64_t label_cache_misses() const { return m_label_cache_misses; }
        uint64_t label_cache_evictions() const { return m_label_cache_evictions; }
    };
}
