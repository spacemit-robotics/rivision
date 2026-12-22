#include "vp/nodes/media/vp_hw_upload_node.h"

#include <chrono>

#include "vp/nodes/media/vp_media_hw_frame.h"
#include "vp/objects/vp_frame_meta.h"
#include "vp/utils/logger/vp_logger.h"

namespace vp_nodes {

    vp_hw_upload_node::vp_hw_upload_node(std::string node_name,
                                         int channel_index,
                                         std::shared_ptr<vp_hw_device> device)
        : vp_node(node_name),
          m_device(device),
          m_channel_index(channel_index) {
        this->initialized();
    }

    vp_hw_upload_node::~vp_hw_upload_node() {
        deinitialized();
    }

    uint64_t vp_hw_upload_node::uploaded() const {
        return m_uploaded.load();
    }

    uint64_t vp_hw_upload_node::refused() const {
        return m_refused.load();
    }

    uint64_t vp_hw_upload_node::last_upload_us() const {
        return m_last_upload_us.load();
    }

    std::string vp_hw_upload_node::report() const {
        const uint64_t total_us = m_total_upload_us.load();
        const uint64_t count = m_uploaded.load();
        const double mean_us = (count > 0)
            ? static_cast<double>(total_us) / static_cast<double>(count) : 0.0;
        return vp_utils::string_format(
            "=== the upload node '%s' ===\n"
            "  device: %s\n"
            "  uploaded: %lld picture(s), refused: %lld\n"
            "  last upload: %lld us, mean upload: %.1f us",
            node_name.c_str(),
            m_device ? m_device->name().c_str() : "(none)",
            static_cast<long long>(count),
            static_cast<long long>(m_refused.load()),
            static_cast<long long>(m_last_upload_us.load()),
            mean_us);
    }

    // the loop of the node: it does nothing, the pictures arrive from the
    // thread of the source (the application).
    void vp_hw_upload_node::handle_run() {
        vp_node::handle_run();
    }

    std::shared_ptr<vp_objects::vp_meta> vp_hw_upload_node::handle_frame_meta(
        std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        if (meta == nullptr) {
            return nullptr;
        }

        // the picture of the host.
        //
        // it is materialized on demand: the picture of the host may not be
        // there yet (the frame may carry the pixels of a device).
        if (!meta->ensure_cpu_frame()) {
            m_refused.fetch_add(1);
            return vp_node::handle_frame_meta(meta);
        }

        const cv::Mat& picture = meta->frame;
        if (picture.empty()) {
            m_refused.fetch_add(1);
            return vp_node::handle_frame_meta(meta);
        }

        // the picture is ALREADY in the memory of a device: there is
        // nothing to upload.
        if (meta->hw_frame != nullptr) {
            return vp_node::handle_frame_meta(meta);
        }

        if (m_device == nullptr || !m_device->ready()) {
            m_refused.fetch_add(1);
            return vp_node::handle_frame_meta(meta);
        }

        const auto begin = std::chrono::steady_clock::now();

        // ----------------------------------------------------------------
        // the buffer of the device.
        // ----------------------------------------------------------------
        //
        // the buffer is allocated in the pool of the device, in the nv12
        // format: it is the format the decoder of the board produces and
        // the format the encoder of the board takes.
        auto buffer = m_device->acquire_buffer(
            picture.cols, picture.rows, vp_objects::vp_hw_pixel_format::NV12);
        if (buffer == nullptr) {
            m_refused.fetch_add(1);
            return vp_node::handle_frame_meta(meta);
        }

        // the buffer must be MAPPED in the address space of the host: the
        // cpu writes the pixels of the device where they lie.
        //
        // it is the case of the dma heap of the kernel (it is mmap'ed
        // PROT_READ|PROT_WRITE, see mpp/mpi/sys/dma_alloc.c), but a
        // buffer of a device that does not share its memory with the host
        // has no virtual address, and the copy would be a wild write.
        if (buffer->vir_addr() == nullptr || buffer->plane_strides.size() < 2) {
            m_refused.fetch_add(1);
            return vp_node::handle_frame_meta(meta);
        }

        // ----------------------------------------------------------------
        // the conversion of the picture.
        // ----------------------------------------------------------------
        //
        // the picture of the host is in BGR, and the picture of the device
        // is in NV12 (the semi planar 4:2:0 of the videos).  the
        // conversion is done by the opencv, in the memory of the host, and
        // the result is written in the buffer of the device.
        vp_media::vp_hw_nv12_buffer converted;
        if (!vp_media::hw_bgr_to_nv12(picture, converted)) {
            m_refused.fetch_add(1);
            return vp_node::handle_frame_meta(meta);
        }

        // ----------------------------------------------------------------
        // the copy in the memory of the device.
        // ----------------------------------------------------------------
        //
        // the dma heap of the kernel is mmap'ed PROT_READ|PROT_WRITE in the
        // address space of the host: the cpu writes the pixels of the
        // device where they lie.  there is no copy of the device to the
        // host and no copy of the host to the device: there is ONE copy,
        // the conversion itself.
        {
            uint8_t* luma = reinterpret_cast<uint8_t*>(buffer->vir_addr());
            const size_t luma_stride = buffer->plane_line_bytes(0);
            const size_t chroma_stride = buffer->plane_line_bytes(1);

            // the chroma plane of the device follows the luma one, and it
            // is the half of its size (the 4:2:0 format).
            //
            // the strides of the device are ALIGNED (the pools of the video
            // buffer module align them), and the ones of the conversion are
            // the exact width of the picture: the copy is therefore done
            // row by row, and the width that is copied is the SMALLER of
            // the two strides.
            const size_t copy_luma = std::min<size_t>(
                luma_stride, static_cast<size_t>(converted.luma_stride));
            const size_t copy_chroma = std::min<size_t>(
                chroma_stride, static_cast<size_t>(converted.chroma_stride));

            // the plane of the chroma of the device.
            uint8_t* chroma = luma + luma_stride * static_cast<size_t>(picture.rows);

            // the plane of the chroma of the conversion: it follows the
            // luma one, and it holds (height / 2) rows of (width) bytes.
            const uint8_t* src_chroma = converted.data.data() +
                static_cast<size_t>(converted.luma_stride) * picture.rows;
            const size_t chroma_rows = static_cast<size_t>(picture.rows) / 2;

            for (int y = 0; y < picture.rows; y++) {
                memcpy(luma + static_cast<size_t>(y) * luma_stride,
                       converted.data.data() +
                           static_cast<size_t>(y) * converted.luma_stride,
                       copy_luma);
            }
            for (size_t y = 0; y < chroma_rows; y++) {
                memcpy(chroma + y * chroma_stride,
                       src_chroma + y * converted.chroma_stride,
                       copy_chroma);
            }
        }

        // the frame now carries the picture of the device: the rest of the
        // pipeline (the osd, the encoder) reads it there.
        meta->hw_frame = buffer;

        const uint64_t elapsed = std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now() - begin).count();
        m_last_upload_us.store(elapsed);
        m_total_upload_us.fetch_add(elapsed);
        m_uploaded.fetch_add(1);

        return vp_node::handle_frame_meta(meta);
    }

    std::shared_ptr<vp_objects::vp_meta> vp_hw_upload_node::handle_control_meta(
        std::shared_ptr<vp_objects::vp_control_meta> meta) {
        return vp_node::handle_control_meta(meta);
    }

} // namespace vp_nodes
