#include "vp/nodes/media/vp_hw_encoder_layout.h"

#include <cstdint>

namespace vp_media {

    const char* vp_hw_layout_check::message() const {
        switch (status) {
        case vp_hw_layout_status::ok:
            return "ok";
        case vp_hw_layout_status::wrong_format:
            return "the format of the picture is not the nv12 one the encoder takes";
        case vp_hw_layout_status::no_dma_buffer:
            return "the picture does not live in a dma buffer, the encoder cannot import it";
        case vp_hw_layout_status::unknown_planes:
            return "the planes of the picture are not described, the layout is unknown";
        case vp_hw_layout_status::split_buffers:
            return "the planes of the picture are in different dma buffers, the encoder takes one buffer";
        case vp_hw_layout_status::wrong_chroma_offset:
            return "the chroma plane does not follow the luma one in the dma buffer";
        case vp_hw_layout_status::wrong_stride:
            return "the stride of the lines is not the one the encoder expects";
        default:
            return "unknown";
        }
    }

    // the number of bytes of a line, rounded up to the alignment.
    static int aligned_stride(int width, int align) {
        if (align <= 0) {
            align = 1;
        }
        return ((width + align - 1) / align) * align;
    }

    vp_hw_layout_check check_nv12_encoder_layout(const vp_objects::vp_hw_frame& frame,
                                                 const vp_hw_encoder_layout& layout) {
        vp_hw_layout_check result;

        // the format: the encoder only takes the nv12.
        if (frame.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            result.status = vp_hw_layout_status::wrong_format;
            result.reason = vp_objects::vp_hw_pixel_format_to_string(frame.pixel_format);
            return result;
        }

        // the dma buffer: the encoder imports the picture through its file
        // descriptor, a picture that does not live in one cannot be given
        // to it.
        if (frame.fds.empty() || frame.fds[0] <= 0) {
            result.status = vp_hw_layout_status::no_dma_buffer;
            return result;
        }

        // the planes: the chroma one must be described, its position in the
        // buffer is what the encoder reads.
        if (frame.vir_addrs.size() < 2 || frame.vir_addrs[0] == nullptr ||
            frame.vir_addrs[1] == nullptr) {
            result.status = vp_hw_layout_status::unknown_planes;
            return result;
        }

        // the two planes share the same dma buffer: the chroma follows the
        // luma one.
        if (frame.fds.size() >= 2 && frame.fds[1] != frame.fds[0]) {
            result.status = vp_hw_layout_status::split_buffers;
            return result;
        }

        // the stride must be the one the encoder was configured with.
        //
        // the stride is checked BEFORE the position of the chroma plane:
        // the size of the luma plane is computed from the stride, so a
        // wrong stride would also make the position of the chroma plane
        // look wrong. the stride is the ROOT CAUSE, it is the one that is
        // reported.
        const int expected_stride = aligned_stride(frame.width, layout.align);
        if (frame.plane_stride(0) != expected_stride) {
            result.status = vp_hw_layout_status::wrong_stride;
            result.reason = std::to_string(frame.plane_stride(0)) +
                            " bytes, the encoder expects " + std::to_string(expected_stride);
            return result;
        }

        // the chroma plane must start exactly at the end of the luma one.
        //
        // the offset is computed from the ADDRESSES of the planes: it is
        // the only thing the encoder sees when it imports the buffer.
        const size_t luma_size = static_cast<size_t>(frame.plane_line_bytes(0)) *
                                 static_cast<size_t>(frame.height);
        const auto luma_address = reinterpret_cast<uintptr_t>(frame.vir_addrs[0]);
        const auto chroma_address = reinterpret_cast<uintptr_t>(frame.vir_addrs[1]);
        if (chroma_address < luma_address) {
            result.status = vp_hw_layout_status::wrong_chroma_offset;
            result.reason = "the chroma plane is before the luma one";
            return result;
        }
        if (static_cast<size_t>(chroma_address - luma_address) != luma_size) {
            result.status = vp_hw_layout_status::wrong_chroma_offset;
            result.reason = std::to_string(chroma_address - luma_address) +
                            " bytes, the luma plane is " + std::to_string(luma_size) + " bytes";
            return result;
        }

        return result;
    }
}
