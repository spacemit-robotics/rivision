#pragma once

#include <atomic>
#include <map>
#include <memory>
#include <mutex>
#include <string>
#include <vector>

#include "vp/nodes/media/vp_hw_device.h"

/*
* ############################################################################
* vp_mpp_device.h
*
* the implementation of the vp_hw_device port on top of the mpp sdk.
*
* why:
*
* this is the ONLY file of videopipe that includes the headers of the sdk of
* the vendor. everything else talks to the port.
*
* it does two things:
*
*   1. it allocates the buffers of the device in the pool of the video buffer
*      module (the vb pools of the sdk). the buffers are dma buffers: the
*      engines of the device reach them through their file descriptor, the
*      picture is never copied in the heap of the host.
*
*   2. it blends the overlays with the 2d engine of the device (the
*      V2D_Adv2Layers of the sdk), with the rgba overlay the osd node built.
*
* the vendor code is confined here: it is compiled only when the option that
* enables the sdk is on (VP_WITH_MPP).
*
* note:
*
* the mpp sdk lives in the mpp directory of the repository. it is built for
* the target board: the pools of the video buffer module need the dma heap
* of the kernel (/dev/dma_heap/linux,cma), and the 2d engine needs its
* device node (/dev/v2d_dev). the implementation below therefore refuses to
* work on a machine that has neither: it reports itself as not ready, and
* the pipeline falls back to the cpu path.
* ############################################################################
*/
#ifdef VP_WITH_MPP

extern "C" {
#include "sys/sys_api.h"
#include "sys/vb_api.h"
#include "v2d/v2d_api.h"
#include "v2d/v2d_type.h"
}

namespace vp_nodes {

    class vp_mpp_device : public vp_hw_device {
    public:
        vp_mpp_device();
        ~vp_mpp_device() override;

        std::string name() const override { return "mpp"; }

        // true when the sdk is usable on this machine: the dma heap must be
        // there, and the pools of the video buffer module must be creatable.
        bool ready() const override { return m_ready; }

        vp_objects::vp_hw_frame_ptr acquire_buffer(int width, int height,
                                                   vp_objects::vp_hw_pixel_format format) override;

        vp_objects::vp_hw_frame_ptr blend(const vp_objects::vp_hw_frame& background,
                                           const cv::Mat& rgba_overlay) override;

        vp_objects::vp_hw_frame_ptr draw_boxes(const vp_objects::vp_hw_frame& background,
                                                const std::vector<vp_hw_box>& boxes) override;

        // draw the boxes IN PLACE, in the picture of the device.
        //
        // the picture of the device is mmap'ed in the address space of the
        // host (the dma heap of the kernel), so the cpu can write the pixels
        // of the picture directly: the borders are drawn where the picture
        // lies, and nothing is copied, nothing is allocated.
        //
        // it is the path that removes the rgba overlay for good.
        bool draw_boxes_in_place(vp_objects::vp_hw_frame& picture,
                                 const std::vector<vp_hw_box>& boxes) override;

        // draw the boxes in a picture the device owns, without the rgba
        // overlay: the background is copied, and the borders are written
        // directly in the copy.
        vp_objects::vp_hw_frame_ptr draw_boxes_without_overlay(
            const vp_objects::vp_hw_frame& background,
            const std::vector<vp_hw_box>& boxes) override;

        // draw the boxes DIRECTLY in the picture of the device, without any
        // copy: the lease of the pixels of the frame is what makes it safe.
        bool draw_boxes_zero_copy(vp_objects::vp_hw_frame& picture,
                                  const std::vector<vp_hw_box>& boxes,
                                  bool wait_for_readers) override;

        // draw the boxes AND the labels, without any copy, under ONE lease.
        bool draw_boxes_and_labels_zero_copy(vp_objects::vp_hw_frame& picture,
                                             const std::vector<vp_hw_box>& boxes,
                                             const std::vector<vp_hw_label>& labels,
                                             bool wait_for_readers) override;

        // draw the labels (the text) DIRECTLY in the picture of the device.
        //
        // the text is rasterized on the host and written in the picture
        // where it lies: about 5KB of memory traffic per label, against
        // the 30MB of the full screen rgba overlay.
        bool draw_labels(vp_objects::vp_hw_frame& picture,
                         const std::vector<vp_hw_label>& labels) override;

        // draw the boxes with the 2d engine of the device, in ONE task.
        //
        // the borders of the boxes are written in an A8 mask (one byte per
        // pixel), and ONE blend of the background with the colour of the
        // border, with the mask as the alpha, draws all of them at once.
        //
        // it is the fix of the path of draw_boxes(): the solid fill of the
        // engine only works when the origin of the rectangle is a multiple
        // of 16 pixels, so the borders of the boxes (which are at arbitrary
        // places) could not be drawn with it at all.
        vp_objects::vp_hw_frame_ptr draw_boxes_v2d_mask(
            const vp_objects::vp_hw_frame& background,
            const std::vector<vp_hw_box>& boxes) override;

    private:
        // the pool of the buffers of a given geometry and format.
        struct vp_mpp_pool {
            // the id of the pool in the sdk.
            unsigned long pool_id = 0;
            // the buffers of the pool that are not in use.
            std::vector<unsigned long> free_buffers;
            // ------------------------------------------------------------------
            // THE NAMESPACES OF THE POOL (the port of the upstream P0-3 fix).
            // ------------------------------------------------------------------
            //
            // WHY:
            //
            // the pool is SHARED by many callers (the decoders, the osd, the
            // encoders), and a buffer that is given back by one of them can
            // be taken by ANOTHER one before the first has finished with it.
            // The upstream measured the symptom: a stream publishes the
            // picture of its NEIGHBOUR.
            //
            // the partition makes that IMPOSSIBLE: every namespace has its
            // OWN free list, and a buffer is only given back to the list it
            // came from.
            //
            // WHEN IT IS EMPTY, NOTHING CHANGES: every caller uses
            // free_buffers exactly as before, so an application that does
            // not register a namespace keeps the historical behaviour.
            // the free list of every namespace.
            std::vector<std::vector<unsigned long>> ns_free_buffers;
            // the index of the list of the callers that have NO namespace.
            size_t shared_list = 0;
            // the number of the blocks that a namespace owns.
            int namespace_quota = 0;
            // the size of the buffers of the pool, in bytes.
            uint32_t buffer_size = 0;
            int width = 0;
            int height = 0;
            vp_objects::vp_hw_pixel_format format = vp_objects::vp_hw_pixel_format::unknown;
        };

        // the key of a pool: the geometry and the format.
        static std::string pool_key(int width, int height, vp_objects::vp_hw_pixel_format format);

        // the pool of the buffers of the given geometry, created when it does
        // not exist yet.
        vp_mpp_pool* find_or_create_pool(int width, int height,
                                         vp_objects::vp_hw_pixel_format format);

        // build the description of a buffer of the sdk.
        void fill_frame_info(VideoFrameInfo& info, unsigned long buffer_id,
                             unsigned long pool_id, int width, int height,
                             vp_objects::vp_hw_pixel_format format) const;

        // true when the sdk has been initialised.
        bool m_initialized = false;
        // true when the sdk is usable on this machine.
        bool m_ready = false;

        // the mutex of the pools of the device.
        //
        // it is MUTABLE: the counters of the exhaustion of the pools are
        // read from a const method (the P1-e fix), and the reading takes the
        // lock.
        mutable std::mutex m_mutex;
        std::map<std::string, std::unique_ptr<vp_mpp_pool>> m_pools;

        // ----------------------------------------------------------------------
        // THE NAMESPACES OF THE POOL (the port of the upstream P0-3 fix).
        // ----------------------------------------------------------------------
        //
        // the names that were registered, in the order of the registration:
        // the index of a name in this vector is its list index in every pool,
        // so the partition is stable for the whole life of the device.
        std::vector<std::string> m_namespaces;

        // the namespace of the CALLER of the current thread: it is set by
        // the scope below, and it is read by acquire_buffer.
        //
        // it is thread_local because the callers run on their own threads,
        // and a global would mix the streams.
        static thread_local std::string t_current_namespace;

        // the number of the buffers that were given back by a caller that
        // does NOT own them (a namespace mismatch): it must stay at ZERO.
        uint64_t m_cross_namespace_releases = 0;

        // the counter of the buffers of the device, it is the id of the
        // buffer in the frame description.
        uint64_t m_next_buffer_id = 1;

        // the mutex of the 2d engine.
        //
        // WHY:
        //
        // the sdk of the vendor opens the device node of the 2d engine
        // (/dev/v2d_dev) and shares a single global state with the other
        // threads of the process. two threads that drive the engine at the
        // same time interleave their jobs: the engine then applies the
        // tasks of one job on the picture of the other one.
        //
        // the lock is taken around the WHOLE job (begin, add the tasks,
        // end): the engine is then driven by one thread at a time.
        std::mutex m_v2d_mutex;

        // THE MASK OF THE DRAWING, KEPT BETWEEN THE JOBS.
        //
        // the mask is one byte per pixel of the picture, and it was taken
        // from the pool and given back at every job: with twelve streams of
        // 1080p that is a 2 MiB allocation per frame, and the pool of the
        // osd runs out of blocks exactly when the drawing needs it (the
        // picture of the result AND the mask at the same time).
        //
        // it is reused because the drawing of ONE device is serialized by
        // m_v2d_mutex: no two jobs hold the mask at the same time.  it is
        // dropped when the geometry changes, and it is never shared with the
        // pipeline (it is not a picture).
        vp_objects::vp_hw_frame_ptr m_mask_frame;
        int m_mask_width = 0;
        int m_mask_height = 0;

        // the total time spent in the hardware drawing of the boxes, in
        // microseconds, and the number of calls.
        //
        // it is the measurement of the cost of the path: it tells whether
        // the 2d engine of the board is faster than the rgba overlay of the
        // host, and it shows the cost of ONE box.
        uint64_t m_draw_boxes_us = 0;
        uint64_t m_draw_boxes_calls = 0;

        // the number of the calls to the drawing of the labels.
        //
        // it is the measurement of the cost of the text path: it tells how
        // many frames carried a text, and the time it took is in
        // m_draw_boxes_us.
        //
        // IT IS ATOMIC: the drawing runs on the thread of every stream, and
        // a plain uint64_t incremented by several threads is a data race
        // (reported by TSan on every channel).  the value is only read by the
        // report, so the cost of the atomic is irrelevant here.
        std::atomic<uint64_t> m_label_draw_calls{0};

        // ------------------------------------------------------------------
        // THE EXHAUSTION OF THE POOL OF THE DEVICE (the P1-e fix).
        // ------------------------------------------------------------------
        //
        // the pool is a pool of CMA, and the CMA of the board is 1 GiB and
        // it is SHARED by the decoders, the osd and the encoders.  it was
        // MEASURED on the board (2026-12-03): 91.5% of it was used.
        //
        // when the pool is empty, the drawing of the boxes fails, and the
        // failure was SILENT.  the counter makes it visible.
        // ------------------------------------------------------------------
        uint64_t m_pool_exhaustions = 0;
        // the exhaustions, per pool (the key is the geometry and the format).
        std::map<std::string, uint64_t> m_pool_exhaustions_by_key;

        // the number of the frames that were drawn WITHOUT a copy, and the
        // time they took.
        //
        // they are the measurement of the zero copy path: it tells how many
        // frames avoided the 3.1MB of the memcpy, and how long the drawing
        // took when it did not have to wait for the detector.
        //
        // THEY ARE ATOMIC: the drawing runs on the thread of every stream,
        // and the increments of a plain uint64_t from several threads are a
        // data race (the dominant one that TSan reports).  they are only read
        // by the report, so the cost is irrelevant.
        std::atomic<uint64_t> m_zero_copy_draw_calls{0};
        std::atomic<uint64_t> m_zero_copy_draw_us{0};

        // the BREAKDOWN of the last zero copy drawing.
        //
        // it separates the WAIT for the lease of the pixels (the detector)
        // from the DRAWING itself (the boxes and the text).
        //
        // the wait does NOT consume the cpu: the thread is asleep.  the
        // drawing does.  mixing them makes the cost of the pipeline look
        // much bigger than it really is.
        //
        // IT IS GUARDED BY m_timing_mutex: the drawing writes the whole
        // struct from the thread of every stream, and the report reads it from
        // another one.  a torn read of it would mix the numbers of two frames,
        // and a struct is not made atomic by making its fields atomic.
        vp_zero_copy_timing m_last_zero_copy_timing;
        mutable std::mutex m_timing_mutex;

        // the FOREGROUND of the mask path: a picture of the size of the
        // frame, filled with the colour of the borders.
        //
        // WHY IS IT CACHED:
        //
        // the content of that picture is CONSTANT: it is a solid colour. but
        // it is 8.3MB, and filling it costs 12ms on a riscv core (8.3
        // million stores).
        //
        // the buffer is therefore filled ONCE, and it is reused as long as
        // the colour and the geometry do not change. the mask path then
        // costs the writing of the mask (2MB) and the job of the engine
        // (3.7ms) only.
        std::mutex m_v2d_foreground_mutex;
        vp_objects::vp_hw_frame_ptr m_v2d_foreground;
        int m_v2d_foreground_width = 0;
        int m_v2d_foreground_height = 0;
        uint32_t m_v2d_foreground_colour = 0;

    public:
        // the total time spent in the hardware drawing of the boxes, in
        // microseconds.
        uint64_t draw_boxes_us() const { return m_draw_boxes_us; }

        // the number of calls to the hardware drawing of the boxes.
        uint64_t draw_boxes_calls() const { return m_draw_boxes_calls; }

        // the number of the frames that were drawn without a copy.
        uint64_t zero_copy_draw_calls() const { return m_zero_copy_draw_calls.load(); }

        // the time spent in the zero copy drawings, in microseconds.
        uint64_t zero_copy_draw_us() const { return m_zero_copy_draw_us.load(); }

        // the CPU TIME of the last zero copy drawing.
        //
        // WHY IT IS NOT THE SAME AS THE WALL TIME:
        //
        // the wall time (the one of the steady clock) includes the time
        // the thread SPENT WAITING FOR THE CPU: a pipeline runs dozens of
        // threads on a few cores, and the drawing thread is regularly
        // preempted by the other ones.
        //
        // the preemption is NOT the cost of the drawing: it is the cost of
        // the competition for the cpu.  the cpu time is the time the thread
        // was actually RUNNING.
        //
        // the two are measured apart: they tell two different stories, and
        // mixing them makes the cost of the pipeline impossible to reason
        // about.
        vp_zero_copy_timing last_zero_copy_timing() const override {
            std::lock_guard<std::mutex> guard(m_timing_mutex);
            return m_last_zero_copy_timing;
        }

        // the exhaustion of the pool of the device (the P1-e fix).
        uint64_t pool_exhaustions() const override {
            std::lock_guard<std::mutex> lock(m_mutex);
            return m_pool_exhaustions;
        }

        // ----------------------------------------------------------------------
        // THE NAMESPACES OF THE POOL (the port of the upstream P0-3 fix).
        // ----------------------------------------------------------------------
        //
        // a namespace is a named caller of the pool (a stream, an osd, an
        // encoder).  Once at least one is registered, the blocks of every
        // pool are PARTITIONED between them, and a caller only ever gets a
        // block of its own partition: the cross-talk between two streams
        // becomes structurally impossible.
        //
        // it MUST be called before the pools are created (that is, before
        // the first acquire_buffer), because the partition happens when the
        // pool is created.
        void register_buffer_namespace(const std::string& name) override;

        // the number of the buffers that were given back by a caller that
        // does NOT own them (a namespace mismatch): it must stay at ZERO.
        uint64_t cross_namespace_releases() const override {
            std::lock_guard<std::mutex> lock(m_mutex);
            return m_cross_namespace_releases;
        }

        // the number of the pools that the device created.
        uint64_t pool_count() const override {
            std::lock_guard<std::mutex> lock(m_mutex);
            return m_pools.size();
        }
    };
}
#endif // VP_WITH_MPP
