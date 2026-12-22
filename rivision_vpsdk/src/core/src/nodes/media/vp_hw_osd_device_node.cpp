#include "vp/nodes/media/vp_hw_osd_device_node.h"

#include <chrono>
#include <cstdio>

#include <opencv2/imgproc.hpp>

#include "vp/nodes/media/vp_media_hw_frame.h"
#include "vp/nodes/media/vp_hw_device_factory.h"
#include "vp/nodes/media/vp_mpp_device.h"

namespace vp_nodes {

    vp_hw_osd_device_node::vp_hw_osd_device_node(std::string node_name,
                                                 std::string font,
                                                 vp_hw_osd_options options):
        vp_target_osd_node(node_name, font),
        m_options(std::move(options)) {
        style.bbox_thickness = m_options.bbox_thickness;

        // the device is picked automatically when the caller did not set
        // one: the hardware device when the board is really there, the
        // software one otherwise.
        //
        // the pipeline is then written ONCE: it runs on the silicon on a
        // board, and on the cpu on a developer machine.
        if (m_options.auto_device && m_device == nullptr) {
            m_device = vp_make_hw_device();
        }

        this->initialized();
    }

    vp_hw_osd_device_node::~vp_hw_osd_device_node() {
        deinitialized();
    }

    // the drawing of the targets, done on the colour layer AND on the
    // coverage layer of the overlay.
    //
    // the two passes use the SAME drawing code: the coverage of the drawing
    // is therefore exactly the coverage of the overlays of the pipeline.
    void vp_hw_osd_device_node::draw_targets_on_overlay(
        const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
        // the first pass: the colours.
        coverage_mode = false;
        draw_targets(m_overlay.color_layer(), meta);

        // the second pass: the coverage, in white on black.
        coverage_mode = true;
        draw_targets(m_overlay.coverage_layer(), meta);
        coverage_mode = false;
    }

    // the drawing of the targets on a canvas.
    //
    // it is the drawing of the pipeline, but the canvas is the overlay of
    // the device when the drawing is done by the hardware osd.
    //
    // the base class draws on the picture of the host: that is the cpu path,
    // it is kept for the nodes that draw on a copy of the picture.
    void vp_hw_osd_device_node::draw_targets(cv::Mat& canvas,
                                             const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
        for (auto& target : current_targets(meta)) {
            draw_target(canvas, meta, target);
        }
    }

    // the targets that the node draws.
    //
    // they are the targets of the frame meta, or the FRESHEST results of the
    // detection slots when the node has one.
    //
    // the boxes of the slot are in the coordinate space of the picture they
    // were computed on. they are rescaled when the geometry of the picture
    // changed since then, and they are clipped to the picture.
    //
    // THE FUSION OF SEVERAL MODELS:
    //
    // when the node reads SEVERAL slots (one per model of the camera), the
    // targets of all of them are CONCATENATED.  the osd then draws the boxes
    // of every model exactly as it draws the boxes of a single one.
    //
    // WHY THE CONCATENATION AND NOT A MERGE BY GEOMETRY:
    //
    // two models may detect the SAME object (a person detector and a pose
    // estimator, a vehicle detector and a plate reader).  merging them by
    // geometry would need a non maximum suppression ACROSS the models, and
    // the two models do not share the same vocabulary of classes: an
    // nms across them would suppress a legitimate box.  the concatenation
    // is the HONEST answer: the picture shows what every model found, and
    // the application decides what to do with the overlaps (it has the
    // model id of every result in the callback).
    const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>&
    vp_hw_osd_device_node::current_targets(
        const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
        // the legacy path: the node reads ONE slot (the detector of the
        // camera), and there is nothing to fuse.
        if (m_slot_bindings.empty()) {
            if (m_detection_slot == nullptr) {
                return meta->targets;
            }
            // ----------------------------------------------------------------
            // the CHANNEL OF THE READER.
            //
            // the slot holds the results of EVERY channel: when several cameras
            // share the same detector (the batched detection), the osd of a
            // camera must read the results of THAT camera, and not the ones of
            // the camera that published last.
            //
            // the channel of the reader is the channel of the frame it draws on:
            // it is the channel of the camera the osd belongs to.
            const int channel = meta != nullptr ? meta->channel_index : -1;

            // the snapshot is taken again ONLY when the detector published
            // something new: the boxes are not cloned for every frame of the
            // video, and the osd node costs nothing.
            const uint64_t version = m_detection_slot->publish_count(channel);
            if (version != m_slot_version) {
                const auto result = m_detection_slot->snapshot(channel);
                m_slot_version = version;

                m_slot_targets.clear();
                if (result.valid) {
                    scale_targets_to_picture(result, meta, m_slot_targets);
                }
            }

            return m_slot_targets;
        }

        // ------------------------------------------------------------------
        // the FUSION: the targets of EVERY bound slot.
        // ------------------------------------------------------------------
        //
        // each slot is read INDEPENDENTLY: the snapshot of a slot is taken
        // again only when THAT slot published something new.  a model that
        // is slower than the others therefore does not slow the drawing
        // down: the osd draws the freshest result it has for each model.
        //
        // the merged list is rebuilt only when ONE of the slots published
        // something new: the concatenation of the lists is the whole cost
        // of the fusion, and it is paid once per publication, not once per
        // frame of the video.
        const int channel = meta != nullptr ? meta->channel_index : -1;

        bool changed = false;
        for (auto& binding : m_slot_bindings) {
            if (binding.slot == nullptr) {
                continue;
            }
            const uint64_t version = binding.slot->publish_count(channel);
            if (version == binding.version) {
                continue;
            }
            binding.version = version;
            const auto result = binding.slot->snapshot(channel);
            binding.targets.clear();
            if (result.valid) {
                scale_targets_to_picture(result, meta, binding.targets);
            }
            changed = true;
        }

        if (changed) {
            m_slot_targets.clear();
            size_t total = 0;
            for (const auto& binding : m_slot_bindings) {
                total += binding.targets.size();
            }
            m_slot_targets.reserve(total);
            for (const auto& binding : m_slot_bindings) {
                for (const auto& target : binding.targets) {
                    m_slot_targets.push_back(target);
                }
            }
        }

        return m_slot_targets;
    }

    // ---------------------------------------------------------------------
    // the SCALING of the targets of a slot to the picture they are drawn on.
    // ---------------------------------------------------------------------
    //
    // the boxes of a slot are in the coordinate space of the picture they
    // were computed on (the geometry of the camera at the time of the
    // detection).  the picture they are drawn on may have a different
    // geometry (the publication resized the stream, or the camera changed
    // its resolution): the boxes are then RESCALED and CLIPPED.
    //
    // the frame index of the target is set to the one of the frame that is
    // drawn: the boxes are the ones of the last detection, they belong to
    // the picture they are drawn on.
    void vp_hw_osd_device_node::scale_targets_to_picture(
        const vp_detection_slot::vp_detection_result& result,
        const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
        std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& out) {
        if (meta == nullptr) {
            return;
        }

        // the ratio between the geometry of the picture the boxes were
        // computed on and the geometry of the picture they are drawn on. it
        // is 1 when the geometry did not change, which is the common case.
        float scale_x = 1.0f;
        float scale_y = 1.0f;
        const int current_width = meta->picture_width();
        const int current_height = meta->picture_height();
        if (result.width > 0 && result.height > 0 &&
            current_width > 0 && current_height > 0 &&
            (result.width != current_width || result.height != current_height)) {
            scale_x = static_cast<float>(current_width) / result.width;
            scale_y = static_cast<float>(current_height) / result.height;
        }

        out.reserve(result.targets.size());
        for (const auto& target : result.targets) {
            if (target == nullptr) {
                continue;
            }
            auto copy = target->clone();
            if (scale_x != 1.0f || scale_y != 1.0f) {
                copy->x = static_cast<int>(copy->x * scale_x);
                copy->y = static_cast<int>(copy->y * scale_y);
                copy->width = static_cast<int>(copy->width * scale_x);
                copy->height = static_cast<int>(copy->height * scale_y);

                // the box is clipped to the picture.
                copy->x = std::max(copy->x, 0);
                copy->y = std::max(copy->y, 0);
                copy->width = std::min(copy->width, current_width - copy->x);
                copy->height = std::min(copy->height, current_height - copy->y);
            }
            // the frame index of the target is the one of the frame
            // that is drawn: the boxes are the ones of the last
            // detection, they belong to the picture they are drawn
            // on.
            copy->frame_index = meta->frame_index;
            copy->channel_index = meta->channel_index;
            out.push_back(copy);
        }
    }

    // ---------------------------------------------------------------------
    // the BINDING of a slot.
    // ---------------------------------------------------------------------
    void vp_hw_osd_device_node::bind_detection_slot(
        const std::string& model_id,
        std::shared_ptr<vp_detection_slot> slot) {
        if (slot == nullptr) {
            return;
        }
        // the binding is IDEMPOTENT for a model id: the binding is
        // replaced, and the old one is dropped.  the caller may therefore
        // call it twice without any risk of drawing the boxes of the same
        // model twice.
        for (auto& binding : m_slot_bindings) {
            if (binding.model_id == model_id) {
                binding.slot = std::move(slot);
                binding.targets.clear();
                binding.version = 0;
                return;
            }
        }
        vp_slot_binding binding;
        binding.model_id = model_id;
        binding.slot = std::move(slot);
        m_slot_bindings.push_back(std::move(binding));
    }

    std::shared_ptr<vp_objects::vp_meta>
    vp_hw_osd_device_node::handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        if (meta == nullptr) {
            return nullptr;
        }

        m_device_blend_succeeded = false;

        // ----------------------------------------------------------------
        // the MEASUREMENT of the frame rate of the node.
        //
        // the node sees EVERY frame that reaches the encoder: it is the
        // rate the clients of the stream receive.
        //
        // the measurement is done in a WINDOW of 500ms: the rate is the
        // number of frames of the last COMPLETE window. it therefore does
        // not jump from one frame to the next, and the text of the status
        // line changes at most twice per second.
        // ----------------------------------------------------------------
        m_processed_frames++;
        const auto now = std::chrono::steady_clock::now();
        if (!m_fps_window_started) {
            m_fps_window_started = true;
            m_fps_window_begin = now;
            m_fps_window_frames = 0;
        }
        else {
            m_fps_window_frames++;
            const double elapsed = std::chrono::duration_cast<
                std::chrono::microseconds>(now - m_fps_window_begin).count() / 1000000.0;
            if (elapsed >= 0.5) {
                m_measured_fps = static_cast<double>(m_fps_window_frames) / elapsed;
                m_fps_window_begin = now;
                m_fps_window_frames = 0;
            }
        }

        // the picture must be in the memory of a device: without one there
        // is nothing to blend on.
        if (meta->hw_frame == nullptr || m_device == nullptr || !m_device->ready()) {
            if (!m_options.fallback_to_cpu) {
                // THE PICTURE IS PASSED THROUGH UNANNOTATED (the starvation
                // fix).
                //
                // it used to be dropped (nullptr).  the osd is in the path
                // of the VIDEO, though: a dropped picture is a picture that
                // the encoder never sees, and with twelve streams the
                // encoder of a camera ended up with no input at all for
                // seconds (the watchdog restarted it, and the stream was
                // unplayable: 4 of 12 streams came out).
                //
                // the drawing is a DECORATION, and the video is the product:
                // a picture without boxes is worth far more than no picture.
                // the loss is counted, and it is visible in the counters.
                m_passthrough_frames++;
                return meta;
            }
            return fallback_to_cpu_osd(meta);
        }

        // the overlays have already been blended: nothing to do.
        //
        // it is the SHORT CIRCUIT of the draw-once design: the branches of a
        // camera are CLONES of its meta (the clone shares the hardware
        // frame), so a branch sees the stamp that the osd of the source left
        // and publishes the picture as it is. no drawing, no copy.
        if (m_options.draw_once_per_camera && meta->hw_osd_frame != nullptr) {
            m_shared_drawn_frames++;
            m_device_blend_succeeded = true;
            return meta;
        }

        if (meta->hw_osd_frame != nullptr) {
            m_device_blend_succeeded = true;
            return meta;
        }

        // the fast path: the 2d engine of the device draws the boxes
        // directly in the picture of the device.
        //
        // no rgba overlay is built, nothing is uploaded in the dma memory,
        // and the cpu does not touch the picture at all.
        //
        // it is used only when the pipeline draws nothing else than boxes
        // and labels: the engine of the device cannot draw the tracks or
        // the sub targets.
        if (m_options.hardware_boxes && !needs_cpu_overlay(meta)) {
            const auto boxes = collect_boxes(meta);

            // the frame has no target: there is NOTHING to draw.
            //
            // the picture of the device is published as it is: no copy, no
            // rgba overlay, no upload of 8MB in the dma memory.
            //
            // it is the common case: the detector runs at 14Hz and the video
            // at 30Hz, so two frames out of three have no target.
            if (boxes.empty()) {
                meta->hw_osd_frame = meta->hw_frame;
                m_device_blend_succeeded = true;
                m_hardware_box_frames++;
                return meta;
            }

            auto drawn = m_device->draw_boxes(*meta->hw_frame, boxes);
            if (drawn != nullptr) {
                meta->hw_osd_frame = drawn;
                m_device_blend_succeeded = true;
                m_hardware_box_frames++;
                draw_labels_in_frame(*drawn, meta);
                return meta;
            }
            // the 2d engine could not draw the boxes: the rgba overlay
            // path is used instead.
            m_hardware_box_failures++;
        }

        // the best path: the boxes are drawn DIRECTLY in a copy of the
        // picture of the device, and there is NO rgba overlay at all.
        //
        // it is the path that removes the overlay for good:
        //
        //   - no rgba picture is built on the host (no 12MB of memsets and
        //     no 8MB of merge),
        //   - nothing is uploaded in the dma memory (no 8MB of copy),
        //   - the pool of the overlay (48MB per channel) does not exist,
        //   - the 2d engine of the device is not used at all (no 207ms of
        //     round trips to /dev/v2d_dev).
        //
        // the copy of the picture is needed because the picture of the
        // decoder is shared with the asynchronous detector, which reads it
        // in its own thread.
        if (m_options.in_place_boxes && !needs_cpu_overlay(meta)) {
            const auto boxes = collect_boxes(meta);

            // the STATUS LINE is drawn even when the frame has no target:
            // the frame rates must be visible at all times, and the status
            // line is the only thing that is on the picture.
            const bool has_status = !current_status_line().empty();

            if (boxes.empty() && !has_status) {
                meta->hw_osd_frame = meta->hw_frame;
                m_device_blend_succeeded = true;
                m_hardware_box_frames++;
                return meta;
            }

            // ----------------------------------------------------------------
            // the ZERO COPY variant: the boxes are drawn in the picture of
            // the decoder itself, and NOT EVEN A COPY IS MADE.
            //
            // it is possible when the device can take the lease of the
            // pixels of the frame exclusively: the detector holds it in the
            // shared role while it reads the picture, and the two never
            // overlap.
            //
            // the saving is the whole copy: 3.1MB of memcpy per frame and
            // per channel (465MB/s at 30fps and 5 channels).
            //
            // the risk is the WAIT: when the detector is reading the
            // picture, the drawing waits for it. the wait is bounded by the
            // read of the picture (17ms on a riscv core), and the drawing
            // would have cost the copy anyway. the option that turns the
            // wait off makes the drawing fall back to the copy: the frame
            // is then always produced, and the cost is the copy.
            // ----------------------------------------------------------------
            if (m_options.zero_copy_boxes && meta->hw_frame != nullptr) {
                // the labels are collected BEFORE the drawing: the boxes and
                // the text are written in the SAME lease, so that the
                // detector never reads a picture with HALF of the text.
                const auto labels = collect_labels(meta);

                const auto zero_begin = std::chrono::steady_clock::now();
                if (m_device->draw_boxes_and_labels_zero_copy(
                        *meta->hw_frame, boxes, labels, m_options.wait_for_zero_copy)) {
                    const auto zero_end = std::chrono::steady_clock::now();
                    m_zero_copy_us += static_cast<uint64_t>(
                        std::chrono::duration_cast<std::chrono::microseconds>(
                            zero_end - zero_begin).count());
                    m_zero_copy_frames++;

                    // the BREAKDOWN: the wait for the lease is separated
                    // from the drawing itself.  the wait does not consume
                    // the cpu, the drawing does.
                    const auto breakdown = m_device->last_zero_copy_timing();
                    m_zero_copy_lease_wait_us += breakdown.lease_wait_us;
                    m_zero_copy_box_draw_us += breakdown.box_draw_us;
                    m_zero_copy_label_blit_us += breakdown.label_blit_us;
                    m_zero_copy_label_pixels += breakdown.label_pixels;
                    m_zero_copy_label_blits += breakdown.label_blits;
                    m_zero_copy_box_draw_cpu_us += breakdown.box_draw_cpu_us;
                    m_zero_copy_label_blit_cpu_us += breakdown.label_blit_cpu_us;

                    // the picture of the decoder is now the picture with the
                    // boxes on it. it is published AS IS: the encoder reads
                    // it from the dma memory.
                    meta->hw_osd_frame = meta->hw_frame;
                    m_device_blend_succeeded = true;
                    m_hardware_box_frames++;
                    record_labels(meta, labels);

                    // the counters of the labels: the text was written in
                    // the picture of the device, under the SAME lease as
                    // the boxes.
                    m_label_frames++;
                    m_label_us += static_cast<uint64_t>(
                        std::chrono::duration_cast<std::chrono::microseconds>(
                            zero_end - zero_begin).count());
                    return meta;
                }
                // the lease could not be taken: the copy below is used.
                m_zero_copy_failures++;
            }

            const auto draw_begin = std::chrono::steady_clock::now();
            auto drawn = m_device->draw_boxes_without_overlay(*meta->hw_frame, boxes);
            const auto draw_end = std::chrono::steady_clock::now();
            m_inplace_draw_us += static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::microseconds>(draw_end - draw_begin).count());
            m_inplace_draw_frames++;

            if (drawn != nullptr) {
                meta->hw_osd_frame = drawn;
                m_device_blend_succeeded = true;
                m_hardware_box_frames++;
                draw_labels_in_frame(*drawn, meta);
                return meta;
            }
            // the device could not draw the boxes: the rgba overlay path
            // is used instead.
            m_hardware_box_failures++;
        }

        // ----------------------------------------------------------------
        // the 2d ENGINE of the device, with the MASK.
        //
        // the borders of the boxes are written in an A8 mask by the cpu, and
        // ONE blend of the 2d engine draws all of them at once.
        //
        // it is the only path that uses the hardware of the board without
        // the rgba overlay of the host, and it is the only one that draws
        // the boxes EXACTLY where they are: the solid fill of the engine
        // only works when the origin of the rectangle is a multiple of 16
        // pixels, and the borders of the boxes are at arbitrary places.
        //
        // the cost of the job is CONSTANT: 3.7ms for 1 box and 3.7ms for 20
        // boxes (measured on the board).
        // ----------------------------------------------------------------
        if (m_options.v2d_mask_boxes && !needs_cpu_overlay(meta) && meta->hw_frame != nullptr) {
            const auto boxes = collect_boxes(meta);
            if (boxes.empty()) {
                meta->hw_osd_frame = meta->hw_frame;
                m_device_blend_succeeded = true;
                m_hardware_box_frames++;
                return meta;
            }

            const auto mask_begin = std::chrono::steady_clock::now();
            auto drawn = m_device->draw_boxes_v2d_mask(*meta->hw_frame, boxes);
            const auto mask_end = std::chrono::steady_clock::now();
            m_v2d_mask_us += static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::microseconds>(mask_end - mask_begin).count());
            m_v2d_mask_frames++;

            if (drawn != nullptr) {
                meta->hw_osd_frame = drawn;
                m_device_blend_succeeded = true;
                m_hardware_box_frames++;
                return meta;
            }
            m_v2d_mask_failures++;
        }

        // the overlay is allocated for the geometry of the picture.
        if (m_overlay.width() != meta->hw_frame->width ||
            m_overlay.height() != meta->hw_frame->height) {
            m_overlay.resize(meta->hw_frame->width, meta->hw_frame->height);
        }

        // the four steps of the rgba path are timed separately: they are the
        // numbers that say what the overlay really costs.
        const auto clear_begin = std::chrono::steady_clock::now();
        m_overlay.clear();
        const auto clear_end = std::chrono::steady_clock::now();
        m_clear_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(clear_end - clear_begin).count());

        // the targets are drawn on the overlay.
        const auto draw_begin = std::chrono::steady_clock::now();
        draw_targets_on_overlay(meta);
        const auto draw_end = std::chrono::steady_clock::now();
        m_draw_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(draw_end - draw_begin).count());

        // the merge of the two layers into the rgba overlay: it is done
        // here, and not inside the blend, so that the cost of the merge is
        // known: it is the step that writes the 8MB of the rgba picture.
        const auto merge_begin = std::chrono::steady_clock::now();
        const cv::Mat& overlay = m_overlay.rgba();
        const auto merge_end = std::chrono::steady_clock::now();
        m_merge_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(merge_end - merge_begin).count());

        // the device blends the overlay on the picture of the device.
        const auto blend_begin = std::chrono::steady_clock::now();
        auto blended = m_device->blend(*meta->hw_frame, overlay);
        const auto blend_end = std::chrono::steady_clock::now();
        m_blend_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(blend_end - blend_begin).count());
        m_overlay_frames++;
        if (blended == nullptr) {
            m_blend_failures++;

            // ------------------------------------------------------------------
            // THE LAST CHANCE OF THE HARDWARE (the P0 fix).
            // ------------------------------------------------------------------
            //
            // the blend failed.  the two reasons are:
            //
            //   1. the pool of the rgba overlay could not be created: the CMA
            //      of the board is under pressure and the 2048 contiguous
            //      pages of the overlay cannot be found (the guard of the
            //      device refuses the pool),
            //   2. the 2d engine refused the job.
            //
            // in the FIRST case the mask path of the 2d engine is still
            // available: it needs an A8 mask (1.38 MB, order 8) and a single
            // persistent foreground, and it does NOT need the rgba overlay
            // pool at all.
            //
            // it is tried HERE, when the drawing is needed and the hardware
            // is there, so that the pipeline keeps the zero copy instead of
            // falling back to the cpu (which copies the whole picture to the
            // host).
            if (m_options.v2d_mask_boxes && !needs_cpu_overlay(meta) &&
                meta->hw_frame != nullptr) {
                const auto boxes = collect_boxes(meta);
                if (!boxes.empty()) {
                    const auto mask_begin = std::chrono::steady_clock::now();
                    auto drawn = m_device->draw_boxes_v2d_mask(*meta->hw_frame, boxes);
                    const auto mask_end = std::chrono::steady_clock::now();
                    m_v2d_mask_us += static_cast<uint64_t>(
                        std::chrono::duration_cast<std::chrono::microseconds>(
                            mask_end - mask_begin).count());
                    m_v2d_mask_frames++;
                    if (drawn != nullptr) {
                        meta->hw_osd_frame = drawn;
                        m_device_blend_succeeded = true;
                        m_hardware_box_frames++;
                        m_overlay_recovered_by_mask++;
                        return meta;
                    }
                    m_v2d_mask_failures++;
                }
            }

            if (!m_options.fallback_to_cpu) {
                // the same rule as above: the drawing is a decoration, and
                // the video is the product.  a picture that could not be
                // annotated is passed through UNANNOTATED rather than
                // dropped, so that the encoder downstream is never starved
                // by the osd.
                m_passthrough_frames++;
                return meta;
            }
            return fallback_to_cpu_osd(meta);
        }

        // the result is published in the hw_osd_frame member: the
        // destination node picks it, the original picture is left untouched.
        meta->hw_osd_frame = blended;
        m_device_blend_succeeded = true;
        return meta;
    }

    // the fallback: the drawing of the targets on a copy of the picture of
    // the host.
    //
    // the picture of the host is materialized HERE, and only here: it is
    // the price of the fallback, it is paid only by the pipelines that
    // really need it.
    std::shared_ptr<vp_objects::vp_meta>
    vp_hw_osd_device_node::fallback_to_cpu_osd(std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        if (meta->osd_frame.empty()) {
            if (!meta->ensure_cpu_frame()) {
                return nullptr;
            }
            meta->osd_frame = meta->frame.clone();
        }
        // the targets of the slot are drawn, not the ones of the meta: the
        // node overrides draw_targets for that.
        draw_targets(meta->osd_frame, meta);
        return meta;
    }
    // the total time spent in the hardware drawing of the boxes, in
    // microseconds.
    uint64_t vp_hw_osd_device_node::hardware_box_us() const {
        const auto device = m_device;
        if (!device) {
            return 0;
        }
#ifdef VP_WITH_MPP
        const auto* mpp = dynamic_cast<const vp_mpp_device*>(device.get());
        return mpp != nullptr ? mpp->draw_boxes_us() : 0;
#else
        // the sdk of the vendor is not compiled in: the drawing of the boxes
        // is done by the software device, there is no hardware counter.
        (void)device;
        return 0;
#endif
    }

    // the number of calls to the hardware drawing of the boxes.
    uint64_t vp_hw_osd_device_node::hardware_box_calls() const {
        const auto device = m_device;
        if (!device) {
            return 0;
        }
#ifdef VP_WITH_MPP
        const auto* mpp = dynamic_cast<const vp_mpp_device*>(device.get());
        return mpp != nullptr ? mpp->draw_boxes_calls() : 0;
#else
        (void)device;
        return 0;
#endif
    }

    // the boxes of the targets of the frame, in the vocabulary of the
    // device.
    std::vector<vp_hw_box> vp_hw_osd_device_node::collect_boxes(
        const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
        std::vector<vp_hw_box> boxes;
        if (meta == nullptr) {
            return boxes;
        }
        boxes.reserve(meta->targets.size());
        for (const auto& target : current_targets(meta)) {
            if (target == nullptr) {
                continue;
            }
            vp_hw_box box;
            box.x = target->x;
            box.y = target->y;
            box.width = target->width;
            box.height = target->height;
            box.thickness = style.bbox_thickness;
            // the colour of the box of the pipeline.
            //
            // it is the yellow of the cpu drawing: the rgba overlay of the
            // cpu path is a four channel picture, so its cv::Scalar(255,255,0)
            // is (r=255, g=255, b=0), that is yellow.
            //
            // the values of the structure are NOT a cv::Scalar: they are
            // named, so that the conversion to the yuv of the video cannot
            // be mistaken.
            box.r = 255;
            box.g = 255;
            box.b = 0;
            boxes.push_back(box);
        }
        return boxes;
    }

    // the writing of the labels (the text) in the picture of the device.
    //
    // the text is rasterized on the host and written where it lies: about
    // 5KB of memory traffic per label, and NO rgba overlay at all.
    //
    // the labels are OPTIONAL: when they cannot be written, the frame is
    // published anyway (the boxes are there, the text is not). a frame
    // without a text is far better than no frame at all.
    void vp_hw_osd_device_node::draw_labels_in_frame(
        vp_objects::vp_hw_frame& picture,
        const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
        if (!m_options.device_labels || !style.show_label || m_device == nullptr) {
            return;
        }

        const auto labels = collect_labels(meta);
        if (labels.empty()) {
            record_labels(meta, labels);
            return;
        }

        const auto label_begin = std::chrono::steady_clock::now();
        const bool drawn = m_device->draw_labels(picture, labels);
        const auto label_end = std::chrono::steady_clock::now();

        record_labels(meta, labels);
        if (!drawn) {
            m_label_failures++;
            return;
        }
        m_label_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(
                label_end - label_begin).count());
        m_label_frames++;
    }

    // keep the texts of the labels of the frame for the logs.
    //
    // they are the objects that are detected: the sample prints them, so
    // that what the pipeline sees is visible in the logs and not only in
    // the picture.
    void vp_hw_osd_device_node::record_labels(
        [[maybe_unused]] const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
        [[maybe_unused]] const std::vector<vp_hw_label>& labels) {
        m_last_labels.clear();
        for (const auto& target : current_targets(meta)) {
            if (target == nullptr) {
                continue;
            }
            const std::string text = target_label_text(target);
            if (!text.empty()) {
                m_last_labels.push_back(text);
            }
        }
    }

    // the labels of the targets of the frame, in the vocabulary of the
    // device.
    //
    // the TEXT of every target is rasterized on the host (the result is
    // cached: the same text is rasterized once), and it is written in the
    // picture of the device where it lies.
    //
    // it is the counterpart of collect_boxes for the text: the 2d engine of
    // the device draws the borders of the boxes, it cannot draw the text.
        // the STATUS LINE that is drawn on the picture.
    //
    // it is the text the caller set, followed by the frame rate when the
    // node was asked to draw it.
    //
    // WHY THE SEPARATOR IS NOT A VERTICAL BAR (the P11 fix):
    //
    // the "  |  " was the historical separator, and it produced a VISIBLE
    // ARTEFACT in the picture: a coloured (magenta or blue) vertical line
    // between the two parts of the status line.
    //
    // the reason is the colour of the picture.  the picture of the device is
    // NV12: the chroma is HALF as wide as the luma, and its samples are 2x2.
    // the "|" is a stroke of ONE or TWO pixels of luma: it covers a part of
    // a 2x2 block of chroma only.  the chroma of that block is then the
    // MIXTURE of the chroma of the text that is next to it and of the chroma
    // of the background, and it is written in the picture as a colour that
    // is in neither: the coloured fringe of the artefact.
    //
    // it is the very same mechanism as the one of the separator of the
    // labels of the targets (the "label_separator" of the style of the osd),
    // and it was fixed there and NOT here: the status line has its OWN
    // separator, and it was missed.
    //
    // a separator that is a SPACE has no stroke at all: nothing is drawn,
    // there is nothing to be polluted by the chroma, and the two parts are
    // still separated.  the status line stays readable: "Objects: 5  FPS:
    // 30.0".
    std::string vp_hw_osd_device_node::current_status_line() const {
        std::string line = status_text();
        if (m_show_fps) {
            char buffer[64];
            std::snprintf(buffer, sizeof(buffer), "FPS: %.1f", m_measured_fps.load());
            if (!line.empty()) {
                line += "  ";
            }
            line += buffer;
        }
        return line;
    }

    std::vector<vp_hw_label> vp_hw_osd_device_node::collect_labels(
            const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
            std::vector<vp_hw_label> labels;
            if (meta == nullptr) {
                return labels;
            }

        const auto& targets = current_targets(meta);
        labels.reserve(targets.size() + 1);
        for (const auto& target : targets) {
            if (target == nullptr) {
                continue;
            }
            if (!style.show_label) {
                // the caller turned the text of the targets off: only the
                // status line is drawn.
                break;
            }
            const std::string text = target_label_text(target);
            if (text.empty()) {
                continue;
            }
            // the bitmap of the text: it is rasterized once per text.
            const cv::Mat bitmap = render_label_bitmap(text);
            if (bitmap.empty()) {
                continue;
            }
            vp_hw_label label;
            label.bitmap = bitmap;
            // nv12 native version comes from the same cache as the bitmap.
            if (auto cl = cached_label(text); cl != nullptr) {
                label.nv12 = cl->nv12;
            } else {
                vp_media::build_label_nv12(bitmap, label.nv12);
            }
            // the label is drawn ABOVE the box: it is the position of the
            // historical drawing, and it does not hide the object.
            label.x = target->x;
            label.y = target->y - bitmap.rows;
            if (label.y < 0) {
                // the box is at the very top of the picture: the label is
                // drawn INSIDE the box, at its top.
                label.y = target->y;
            }
            labels.push_back(label);
        }

        // the STATUS LINE: it is the LAST label, and it is drawn in the top
        // left corner of the picture.
        //
        // it is a label and nothing more: the same rasterization, the same
        // writing in the picture of the device, the same lease.
        const std::string status_line = current_status_line();
        if (!status_line.empty()) {
            // the status line has its OWN slot: it changes at every
            // measurement, and it must not push the labels of the targets
            // out of their cache.
            const cv::Mat bitmap = render_status_bitmap(status_line,
                                                         style.status_device_font_scale);
            if (!bitmap.empty()) {
                vp_hw_label status;
                status.bitmap = bitmap;
                status.nv12 = cached_status_nv12();
                status.x = 10;
                status.y = 10;
                labels.push_back(status);
            }
        }

        return labels;
    }

    // true when the pipeline draws something that the 2d engine of the
    // device cannot draw.
    //
    // the engine draws the borders of the rectangles. it cannot draw the
    // labels, the trajectories of the tracker, or the boxes of the sub
    // targets: when the pipeline asks for them, the drawing must be done on
    // the host, on the rgba overlay.
    //
    // WHY THE LABELS DO NOT NEED THE HOST ANY MORE:
    //
    // the labels are TEXT. the text is rasterized on the host (a small
    // picture of about 100x20 pixels) and it is written in the picture of
    // the device where it lies: about 5KB of memory traffic per label,
    // against the 30MB of the full screen rgba overlay.
    //
    // the labels are therefore drawn by the fast paths, and the slow rgba
    // overlay is not needed for them any more.
    bool vp_hw_osd_device_node::needs_cpu_overlay(
        const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
        if (meta == nullptr) {
            return true;
        }
        // the labels are drawn by the device: the text is rasterized on the
        // host and written in the picture of the device.
        //
        // it is the option that decides: when the text cannot be written in
        // the picture of the device, the labels are dropped instead of
        // falling back to the whole rgba overlay.
        if (style.show_label && !m_options.device_labels) {
            return true;
        }
        if (style.show_sub_targets) {
            return true;
        }
        for (const auto& target : current_targets(meta)) {
            if (target == nullptr) {
                continue;
            }
            if (style.show_tracks && target->tracks.size() >= 2) {
                return true;
            }
        }
        return false;
    }
}
