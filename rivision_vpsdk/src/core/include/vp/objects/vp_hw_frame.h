#pragma once

#include <atomic>
#include <condition_variable>
#include <functional>
#include <memory>
#include <mutex>
#include <string>
#include <vector>

#include <opencv2/core.hpp>

/*
* ############################################################################
* vp_hw_frame.h
*
* the description of a frame that lives in the memory of an accelerator.
*
* why:
*
* a pipeline that runs on an accelerator (a npu, a dsp, a hardware codec)
* does NOT move the pictures through the heap of the host: they live in the
* memory of the device, and the engine reaches them through a dma file
* descriptor.
*
* the cv::Mat of the videopipe pipeline CANNOT carry that:
*
*   - it owns a buffer of the host heap, it cannot refer to a dma buffer,
*   - it has no notion of the pixel format of the device (the devices work
*     on nv12, on bgr, on rgb, on fp16, on afbc compressed frames...),
*   - it has no notion of the stride of the buffer: the lines of a dma
*     buffer are aligned, they are not contiguous.
*
* this class is the missing piece: it describes the frame of the device, and
* it OWNS the buffer: the release callback is called when the last
* reference to the frame disappears.
*
* the buffer ownership is the tricky part, and it is why the class is a
* shared_ptr: a frame travels through several nodes of the pipeline, and it
* must be released exactly once, when nobody uses it any more.
*
* the ownership is expressed with a callback instead of a pointer to a
* platform specific structure: this header stays free of every vendor type,
* exactly like the rest of the media layer (see vp_media_common.h).
*
* example:
*   auto frame = std::make_shared<vp_objects::vp_hw_frame>();
*   frame->pixel_format = vp_objects::vp_hw_pixel_format::NV12;
*   frame->width = 1920;
*   frame->height = 1080;
*   frame->fds = {dma_fd};
*   frame->vir_addrs = {virtual_address};
*   frame->stride = 1920;
*   frame->buffer_owner = std::make_shared<vp_objects::vp_hw_frame::vp_hw_buffer_owner>(
*       [buffer_handle]() { release_the_buffer(buffer_handle); });
* ############################################################################
*/
namespace vp_objects {

    // the pixel format of a hardware frame.
    //
    // the formats are the ones the accelerators of the market use. they are
    // named after their layout, not after the vendor that uses them.
    enum class vp_hw_pixel_format {
        // the format is not known.
        unknown = 0,

        // 3 planes, 8 bits per sample, no subsampling (the size of a pixel
        // is 3 bytes). it is the format of the opencv matrices.
        BGR8 = 1,
        RGB8 = 2,

        // 2 planes, 4:2:0 subsampling, 8 bits per sample. the first plane
        // holds the luma (w x h), the second one holds the chroma (w/2 x
        // h/2, interleaved u and v). it is the format of the h264 and h265
        // elementary streams: a decoder outputs that.
        NV12 = 3,
        // the same as NV12, with the chroma plane before the luma one.
        NV21 = 4,

        // 3 planes, 4:2:0 subsampling, 8 bits per sample (the classic
        // "yuv420p" of ffmpeg).
        I420 = 5,

        // 2 planes, 4:2:2 subsampling, 8 bits per sample.
        NV16 = 6,

        // 4:2:0 subsampling, 10 bits per sample, the samples are packed in
        // 16 bits words (the "p010" of ffmpeg). it is the format of the
        // h265 streams of the 10 bit cameras.
        P010 = 7,

        // a compressed frame (the afbc of the mobile accelerators): the
        // pixels are not addressable, the device decodes them on the fly.
        // a frame of that format cannot be read by the host.
        AFBC = 8,

        // 1 plane, 4 interleaved 8 bits channels (the "rgba" of the video
        // pipe).
        //
        // it is the format of the OVERLAY of the hardware osd: the alpha
        // channel tells the 2d engine of the device which pixels must be
        // blended, the colour channels tell it which colour they take.
        RGBA8 = 9,

        // 1 plane, 1 byte per pixel: the value is the coverage of the pixel
        // (0 = the background shows through, 255 = the foreground).
        //
        // it is the format of the MASK of the hardware drawing of the boxes:
        // the borders of the boxes are written in it by the cpu, and ONE
        // blend of the 2d engine of the device draws all of them at once.
        A8 = 10,
    };

    // the colour range of a hardware frame.
    //
    // the range tells how the samples of the frame are spread:
    //
    //   - the limited range (the "tv" range): the luma goes from 16 to 235
    //     and the chroma from 16 to 240. it is the range of the h264 and
    //     of the h265 streams.
    //   - the full range (the "pc" range): the samples go from 0 to 255. it
    //     is the range of the jpeg pictures.
    //
    // it MATTERS when the frame is converted to the bgr of the pipeline: a
    // limited range picture converted as a full range one is washed out.
    enum class vp_hw_color_range {
        // the range is not known: the limited range is assumed, it is the
        // range of the video streams.
        unspecified = 0,
        // the tv range (16-235 for the luma).
        limited = 1,
        // the pc range (0-255).
        full = 2,
    };

    // the name of a pixel format, for the logs and the error messages.
    std::string vp_hw_pixel_format_to_string(vp_hw_pixel_format format);

    // the number of bytes of ONE line of a frame of the given format.
    //
    // the stride is expressed in BYTES: it is the stride of the planes of
    // the devices (the u32PlaneStride of the mpp sdk). when it is not given
    // (0), the size of the line is computed from the width of the picture.
    //
    // it returns 0 when the format is unknown or compressed.
    size_t vp_hw_frame_line_bytes(vp_hw_pixel_format format, int width, int stride);

    // the number of bytes of ONE line of the plane at the given index of a
    // frame of the given format.
    //
    // it is the same as vp_hw_frame_line_bytes for the luma plane. the
    // chroma planes are different: the chroma of the interleaved formats
    // (the nv12, the nv21, the nv16) holds two samples per pixel of the
    // chroma plane, so a line of it holds as many bytes as a line of the
    // luma plane.
    //
    // it returns 0 when the format is unknown or compressed.
    size_t vp_hw_plane_line_bytes(vp_hw_pixel_format format, int plane_index,
                                  int width, int stride);

    // the total size of the buffer of a frame of the given format.
    //
    // it takes the strides of the planes into account when they are given.
    //
    // it returns 0 when the format is unknown or compressed.
    size_t vp_hw_frame_total_bytes(vp_hw_pixel_format format, int width, int height, int stride);

    // true when the host is able to read the pixels of the format.
    //
    // the compressed formats (the afbc) are NOT readable by the host: a
    // frame of that format must be decoded by the device before the host can
    // use it.
    bool vp_hw_pixel_format_is_host_readable(vp_hw_pixel_format format);

    // the number of the planes of a format.
    //
    // it returns 0 when the format is unknown or compressed.
    int vp_hw_pixel_format_plane_count(vp_hw_pixel_format format);

    // the description of a frame that lives in the memory of an accelerator.
    class vp_hw_frame {
    public:
        vp_hw_frame() = default;

        // the owner of the buffer of the device.
        //
        // it is a shared_ptr: the buffer is given back to the device when
        // the LAST copy of the frame disappears, whoever holds it.
        //
        // it is NOT a callback called by the destructor of the frame: a
        // frame is COPIED (a description of it is taken to be stored in a
        // reader, for instance), and a callback carried by the frame would
        // then be called once per copy.
        //
        // the holder is shared instead: the callback is called exactly once,
        // when the last copy of the frame disappears.
        class vp_hw_buffer_owner {
        public:
            explicit vp_hw_buffer_owner(std::function<void()> release_callback):
                m_release(std::move(release_callback)) {}
            ~vp_hw_buffer_owner() {
                if (m_release) {
                    m_release();
                }
            }
            vp_hw_buffer_owner(const vp_hw_buffer_owner&) = delete;
            vp_hw_buffer_owner& operator=(const vp_hw_buffer_owner&) = delete;
        private:
            std::function<void()> m_release;
        };

        // the pixel format of the buffer.
        vp_hw_pixel_format pixel_format = vp_hw_pixel_format::unknown;

        // the width of the picture, in pixels.
        int width = 0;

        // the height of the picture, in pixels.
        int height = 0;

        // the number of bytes of one line of the buffer.
        //
        // it is often bigger than the width: the lines of a dma buffer are
        // aligned on a multiple of 16 or of 64 bytes.
        //
        // it is the stride of the FIRST plane. the other planes may have
        // their own stride: use plane_strides when the layout needs it.
        int stride = 0;

        // the stride of every plane of the buffer, in bytes.
        //
        // it is empty when every plane has the stride of the first one.
        // the chroma planes of the 4:2:0 formats are usually narrower than
        // the luma plane: their stride is often the stride of the luma
        // plane, but it is not always the case.
        std::vector<int> plane_strides;
        // the dma file descriptors of the planes of the buffer.
        //
        // they are the handles the engines use to reach the memory of the
        // device. they are negative when the frame has no dma buffer (a
        // frame of the host heap, for instance).
        std::vector<int> fds;

        // the virtual addresses of the planes of the buffer, in the address
        // space of the host.
        //
        // they are null when the buffer is not mapped in the host (an
        // accelerator that does not share its memory with the host).
        std::vector<void*> vir_addrs;

        // the physical addresses of the planes of the buffer.
        std::vector<uint64_t> phy_addrs;

        // the id of the buffer in the pool it comes from.
        //
        // the pool is the owner of the memory: the release callback gives
        // the buffer back to it.
        uint64_t buffer_id = 0;

        // the presentation timestamp of the frame, in microseconds.
        uint64_t pts_us = 0;

        // the decoding timestamp of the frame, in microseconds.
        uint64_t dts_us = 0;

        // the duration of the frame, in microseconds.
        uint64_t duration_us = 0;

        // true when the frame is a key frame (an idr for the h264, an irap
        // for the h265).
        bool key_frame = false;

        // the colour range of the samples of the frame.
        //
        // it is needed to convert the frame to the bgr of the pipeline: a
        // limited range picture (the range of the h264 and h265 streams)
        // converted as a full range one is washed out.
        vp_hw_color_range color_range = vp_hw_color_range::unspecified;

        // the owner of the buffer of the device.
        //
        // it is shared: the buffer is given back to the device when the
        // LAST copy of the frame disappears.
        //
        // it is null when the frame does not own a buffer (a frame that
        // only describes the memory of the host, for instance).
        //
        // a frame that owns a buffer and has no owner LEAKS the buffer of
        // the device: the owner is what gives it back.
        std::shared_ptr<vp_hw_buffer_owner> buffer_owner;

        // the callback that copies the pixels of the frame into a matrix of
        // the host.
        //
        // it is optional: a frame that never reaches the host (a frame that
        // is encoded by the device from its dma buffer) does not need it.
        //
        // the callback returns true when it succeeded. it is the ONLY way a
        // hardware frame can be read by the host: the framework never
        // interprets the dma buffer itself, it does not know the layout of
        // the memory of the device, nor how it is mapped.
        //
        // the producer of the frame sets it: it is the one that knows the
        // layout of the buffer (the decoder, the scaler, the engine).
        std::function<bool(cv::Mat& out)> to_cpu;

        // the callback that copies the pixels of the frame into a matrix of
        // the host, at a resolution that may differ from the one of the
        // frame.
        //
        // it is the same idea as the to_cpu callback, but the picture is
        // read at the resolution the caller needs: the pixels of the device
        // are scaled WHILE they are converted.
        //
        // it matters for the inference: the engines work on a small picture
        // (640x640 for a yolov8) while the source is a full hd one. reading
        // the picture at its own resolution and resizing it afterwards means
        // a copy of 6MB per picture, which costs about 25ms on a riscv core
        // and limits the pipeline to 16fps on a board.
        //
        // it is optional: when it is not there, the to_cpu callback is used
        // and the picture is resized by the caller.
        std::function<bool(cv::Mat& out, int width, int height)> to_cpu_scaled;

        // true when the frame owns a buffer that must be given back.
        bool owns_buffer() const { return buffer_owner != nullptr; }

        // ---------------------------------------------------------------------
        // the WRITE LEASE of the pixels of the frame.
        //
        // WHY IT EXISTS:
        //
        // the picture of the decoder is SHARED: the asynchronous detector
        // reads it in its own thread while the osd node draws the boxes on
        // it. that is why the in place drawing needs a COPY of the picture
        // (3.1MB of memcpy per frame), which is the last copy of the
        // pipeline.
        //
        // but the copy is only needed because the drawing and the reading
        // OVERLAP in time. the lease removes the overlap WITHOUT a copy:
        //
        //   1. the node that wants to MODIFY the pixels takes the lease,
        //   2. the readers of the pixels (the detector) see that the lease
        //      is taken and WAIT for it to be released (they do not read a
        //      picture that is being modified),
        //   3. the drawer modifies the picture, releases the lease.
        //
        // the cost is then the WAIT of the detector, and not the 3.1MB of
        // the copy. the detector is 14Hz and the video is 30Hz: the wait
        // is a few microseconds, and the picture never leaves the dma
        // memory.
        //
        // the lease is a COUNTER, not a lock: several readers can hold it
        // at the same time, and the drawer waits for the counter to be zero.
        // it is held by the READERS here: the drawer takes the EXCLUSIVE
        // role, the readers take the SHARED one.
        // ---------------------------------------------------------------------
        //
        // the state of the lease of a frame.
        class vp_hw_pixel_lease {
        public:
            vp_hw_pixel_lease() = default;

            // take the lease in the SHARED role: the caller reads the
            // pixels, and nobody may modify them while it holds it.
            //
            // it BLOCKS while an exclusive lease is taken.
            void acquire_shared();

            // release the lease taken in the shared role.
            void release_shared();

            // take the lease in the EXCLUSIVE role: the caller modifies the
            // pixels.
            //
            // it BLOCKS while a shared lease is held, and it takes the
            // exclusive role while it waits: no new reader can come in
            // while the exclusive lease is pending, otherwise the drawer
            // could never make progress (the readers would keep the lease
            // busy forever).
            void acquire_exclusive();

            // release the lease taken in the exclusive role.
            void release_exclusive();

            // true when the pixels may be modified right now: no reader
            // holds the lease.
            //
            // it is the NON BLOCKING variant of acquire_exclusive(): it is
            // used by the drawer when it prefers to fall back to the copy
            // of the picture over waiting for the detector.
            bool try_exclusive();

            // true when an exclusive lease is taken or pending.
            bool exclusive_pending() const;

        private:
            mutable std::mutex m_mutex;
            std::condition_variable m_condition;
            // the number of readers that hold the lease.
            int m_shared = 0;
            // true when a writer wants the lease: the readers that come
            // after it wait too.
            bool m_exclusive_pending = false;
            // true when the writer holds the lease.
            bool m_exclusive = false;
        };

        // the lease of the pixels of the frame.
        //
        // it is NOT copied with the frame: the frame is COPIED when it is
        // stored somewhere (the mailbox of the detector, for instance), and
        // the copy must share the lease of the original: the pixels are one
        // thing, the descriptions of them are many.
        //
        // it is shared: the copy of the frame shares the lease, the
        // readers and the writers of the pixels of the frame and of its
        // copies are coordinated by the SAME lease.
        std::shared_ptr<vp_hw_pixel_lease> pixel_lease() const {
            return m_pixel_lease;
        }

        // take the lease of the pixels of the frame in the shared role: the
        // caller reads the pixels, nobody may modify them meanwhile.
        //
        // it does nothing when the frame has no lease: a frame that nobody
        // wants to modify needs no coordination at all.
        void acquire_pixel_read() {
            if (m_pixel_lease) {
                m_pixel_lease->acquire_shared();
            }
        }

        // release the lease taken in the shared role.
        void release_pixel_read() {
            if (m_pixel_lease) {
                m_pixel_lease->release_shared();
            }
        }

        // the dma descriptor of the first plane, -1 when there is none.
        int fd() const { return fds.empty() ? -1 : fds[0]; }

        // the virtual address of the first plane, null when there is none.
        void* vir_addr() const { return vir_addrs.empty() ? nullptr : vir_addrs[0]; }

        // the physical address of the first plane, 0 when there is none.
        uint64_t phy_addr() const { return phy_addrs.empty() ? 0 : phy_addrs[0]; }

        // the size of the buffer of the frame, in bytes.
        //
        // it is 0 when the format is unknown or compressed.
        size_t total_bytes() const;

        // the stride of the plane at the given index, in bytes.
        //
        // it is the stride of the luma plane for the first plane, and the
        // stride of the chroma plane for the others when the layout gives
        // it (the plane_strides member).
        //
        // when the layout does not give it, the stride of the chroma plane
        // is derived from the format: it is the stride of the luma plane
        // for the interleaved chroma (the nv12, the nv21, the nv16, the
        // p010) and the width of the chroma plane for the planar chroma (the
        // i420).
        int plane_stride(int index) const;

        // the number of bytes of one line of the plane at the given index.
        //
        // it is the stride of the plane when the layout gives it, and the
        // size of a line of the picture otherwise.
        size_t plane_line_bytes(int index) const;

        // the width of the plane at the given index, in pixels.
        //
        // the chroma planes of the subsampled formats are half as wide as
        // the luma plane.
        int plane_width(int index) const {
            if (index <= 0) {
                return width;
            }
            return (width + 1) / 2;
        }

        // the height of the plane at the given index, in pixels.
        //
        // the chroma planes of the 4:2:0 formats are half as high as the
        // luma plane. the chroma plane of the 4:2:2 formats (the nv16) has
        // the full height.
        int plane_height(int index) const {
            if (index <= 0) {
                return height;
            }
            if (pixel_format == vp_hw_pixel_format::NV16) {
                return height;
            }
            return height / 2;
        }

        // the offset of the plane at the given index, in bytes, from the
        // beginning of the buffer.
        //
        // it is the layout of the video codecs: the planes follow each
        // other, the luma plane first.
        //
        // it is only used when the frame does not give the address of the
        // plane.
        size_t plane_offset(int index) const;

        // true when the frame is usable: it has a geometry and a format.
        bool valid() const {
            return width > 0 && height > 0 && pixel_format != vp_hw_pixel_format::unknown;
        }

        // a description of the frame, for the logs.
        std::string to_string() const;

    private:
        // the lease of the pixels of the frame.
        //
        // it is a shared_ptr so that it SURVIVES the copies of the frame:
        // the descriptions of the pixels are many, the pixels are one.
        //
        // it is created with the frame: a frame always has one, and it is
        // the simplest way to make the copies of the frame share it (the
        // implicit copy constructor copies the shared_ptr, and the copies
        // therefore point at the SAME lease).
        //
        // a frame that nobody wants to modify pays only the allocation of
        // the lease (a few dozen bytes), and never locks it.
        std::shared_ptr<vp_hw_pixel_lease> m_pixel_lease =
            std::make_shared<vp_hw_pixel_lease>();
    };

    // the type of the pointer that shares the ownership of a hardware frame.
    //
    // it is used everywhere in the pipeline: the frame travels through
    // several nodes and it must be released exactly once, when the last
    // node that uses it is done with it.
    using vp_hw_frame_ptr = std::shared_ptr<vp_hw_frame>;
}
