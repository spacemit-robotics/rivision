#include "vp/objects/vp_hw_frame.h"

#include <sstream>

namespace vp_objects {

    std::string vp_hw_pixel_format_to_string(vp_hw_pixel_format format) {
        switch (format) {
        case vp_hw_pixel_format::unknown: return "unknown";
        case vp_hw_pixel_format::BGR8:    return "BGR8";
        case vp_hw_pixel_format::RGB8:    return "RGB8";
        case vp_hw_pixel_format::NV12:    return "NV12";
        case vp_hw_pixel_format::NV21:    return "NV21";
        case vp_hw_pixel_format::I420:    return "I420";
        case vp_hw_pixel_format::NV16:    return "NV16";
        case vp_hw_pixel_format::P010:    return "P010";
        case vp_hw_pixel_format::AFBC:    return "AFBC";
        case vp_hw_pixel_format::RGBA8:   return "RGBA8";
        default:                          return "unknown";
    }
}

    int vp_hw_pixel_format_plane_count(vp_hw_pixel_format format) {
        switch (format) {
        case vp_hw_pixel_format::BGR8:
        case vp_hw_pixel_format::RGB8:    return 1;
        case vp_hw_pixel_format::RGBA8:   return 1;
        case vp_hw_pixel_format::NV12:
        case vp_hw_pixel_format::NV21:
        case vp_hw_pixel_format::NV16:    return 2;
        case vp_hw_pixel_format::I420:    return 3;
        case vp_hw_pixel_format::P010:    return 2;
        default:                          return 0;
    }
}

    bool vp_hw_pixel_format_is_host_readable(vp_hw_pixel_format format) {
        // the compressed formats are decoded by the device, the host cannot
        // read their pixels.
        switch (format) {
        case vp_hw_pixel_format::BGR8:
        case vp_hw_pixel_format::RGB8:
        case vp_hw_pixel_format::RGBA8:
        case vp_hw_pixel_format::NV12:
        case vp_hw_pixel_format::NV21:
        case vp_hw_pixel_format::I420:
        case vp_hw_pixel_format::NV16:
        case vp_hw_pixel_format::P010:    return true;
        default:                          return false;
        }
    }

    // the default size of a line of a frame, in bytes, when the stride is
    // not given.
    //
    // it is the size of a line of the picture, without any alignment.
    static size_t default_line_bytes(vp_hw_pixel_format format, int width) {
        switch (format) {
        case vp_hw_pixel_format::BGR8:
        case vp_hw_pixel_format::RGB8:
            // 3 interleaved channels.
            return static_cast<size_t>(width) * 3;
        case vp_hw_pixel_format::RGBA8:
            // 4 interleaved channels.
            return static_cast<size_t>(width) * 4;
        case vp_hw_pixel_format::P010:
            // 10 bits per sample, packed in 16 bits words.
            return static_cast<size_t>(width) * 2;
        default:
            // the samples are 8 bits.
            return static_cast<size_t>(width);
        }
    }

    size_t vp_hw_frame_line_bytes(vp_hw_pixel_format format, int width, int stride) {
        if (width <= 0) {
            return 0;
        }
        // the lines of the buffer are aligned: the stride is at least the
        // size of a line of pixels.
        //
        // the stride is given in BYTES. when it is not given, the size of
        // the line is computed from the width of the picture.
        return stride > 0 ? static_cast<size_t>(stride) : default_line_bytes(format, width);
    }

    // the number of bytes of one line of the plane at the given index.
    //
    // the width given here is the width of the PLANE at that index: the
    // chroma plane is half as wide as the luma plane.
    //
    // the chroma planes of the interleaved formats hold two samples per
    // pixel of the plane: a line of them holds twice the width of the
    // plane, even though the plane is half as wide as the luma one.
    size_t vp_hw_plane_line_bytes(vp_hw_pixel_format format, int plane_index,
                                  int width, int stride) {
        if (width <= 0) {
            return 0;
        }
        if (plane_index <= 0) {
            return vp_hw_frame_line_bytes(format, width, stride);
        }

        switch (format) {
        case vp_hw_pixel_format::NV12:
        case vp_hw_pixel_format::NV21:
        case vp_hw_pixel_format::NV16:
            // the chroma is interleaved: a line of it holds 2 samples per
            // pixel of the plane, so it holds twice the width of the plane.
            return stride > 0 ? static_cast<size_t>(stride)
                              : static_cast<size_t>(width) * 2;
        case vp_hw_pixel_format::I420:
            // the chroma planes are planar: a line of them holds one sample
            // per pixel of the plane.
            return stride > 0 ? static_cast<size_t>(stride) : static_cast<size_t>(width);
        case vp_hw_pixel_format::P010:
            // 10 bits per sample, packed in 16 bits words.
            return stride > 0 ? static_cast<size_t>(stride) : static_cast<size_t>(width) * 2;
        default:
            return vp_hw_frame_line_bytes(format, width, stride);
        }
    }

    size_t vp_hw_frame_total_bytes(vp_hw_pixel_format format, int width, int height, int stride) {
        if (width <= 0 || height <= 0) {
            return 0;
        }
        const int planes = vp_hw_pixel_format_plane_count(format);
        if (planes == 0) {
            // unknown and compressed formats: the size is not computable.
            return 0;
        }

        // every plane of the subsampled formats is smaller: the total is
        // the sum of the sizes of the planes.
        size_t total = 0;
        for (int i = 0; i < planes; i++) {
            const int plane_width = (i == 0) ? width : (width + 1) / 2;
            const int plane_height = (i == 0 || format == vp_hw_pixel_format::NV16)
                                        ? height : height / 2;
            const size_t line_bytes = vp_hw_plane_line_bytes(format, i, plane_width, stride);
            total += line_bytes * static_cast<size_t>(plane_height);
        }
        return total;
    }

    // the stride of the plane at the given index, in bytes.
    //
    // it is the stride of the luma plane for the first plane, and the
    // stride of the chroma plane for the others when the layout gives it
    // (the plane_strides member).
    //
    // when the layout does not give it, the stride of the chroma plane is
    // derived from the format: it is the stride of the luma plane for the
    // interleaved chroma (the nv12, the nv21, the nv16, the p010) and the
    // width of the chroma plane for the planar chroma (the i420).
    int vp_hw_frame::plane_stride(int index) const {
        if (index <= 0) {
            return stride;
        }
        if (static_cast<int>(plane_strides.size()) > index && plane_strides[index] > 0) {
            return plane_strides[index];
        }
        if (stride <= 0) {
            return 0;
        }
        switch (pixel_format) {
        case vp_hw_pixel_format::I420:
            // the chroma planes are planar: a line of them holds one sample
            // per pixel of the plane.
            return static_cast<int>((width + 1) / 2);
        default:
            // the chroma is interleaved: a line of it holds 2 samples per
            // pixel of the plane, so it holds as many bytes as a line of the
            // luma plane.
            return stride;
        }
    }

    size_t vp_hw_frame::plane_line_bytes(int index) const {
        return vp_hw_plane_line_bytes(pixel_format, index, plane_width(index), plane_stride(index));
    }

    size_t vp_hw_frame::plane_offset(int index) const {
        size_t offset = 0;
        for (int i = 0; i < index; i++) {
            offset += plane_line_bytes(i) * static_cast<size_t>(plane_height(i));
        }
        return offset;
    }

    size_t vp_hw_frame::total_bytes() const {
        const int planes = vp_hw_pixel_format_plane_count(pixel_format);
        if (planes <= 1) {
            return vp_hw_frame_total_bytes(pixel_format, width, height, stride);
        }
        // the planes of the subsampled formats are smaller: the total is
        // the sum of the sizes of the planes.
        size_t total = 0;
        for (int i = 0; i < planes; i++) {
            total += plane_line_bytes(i) * static_cast<size_t>(plane_height(i));
        }
        return total;
    }

    std::string vp_hw_frame::to_string() const {
        std::ostringstream oss;
        oss << "vp_hw_frame{format=" << vp_hw_pixel_format_to_string(pixel_format)
            << ", size=" << width << "x" << height
            << ", stride=" << stride
            << ", fd=" << fd()
            << ", vir=" << vir_addr()
            << ", phy=" << phy_addr()
            << ", buffer_id=" << buffer_id
            << ", pts_us=" << pts_us
            << ", key_frame=" << (key_frame ? "yes" : "no")
            << ", bytes=" << total_bytes()
            << ", owned=" << (owns_buffer() ? "yes" : "no")
            << "}";
        return oss.str();
    }

    // ---------------------------------------------------------------------------
    // the lease of the pixels of a frame.
    //
    // it is a readers/writer lock: the readers of the pixels (the detector
    // that materializes the picture on the host) take it in the shared role,
    // and the drawer of the boxes takes it in the exclusive role.
    //
    // the WRITER PREFERENCE is what makes the deadlock impossible:
    //
    //   - when a writer asks for the exclusive role, it marks the request
    //     as pending, and the readers that come AFTER it wait too,
    //   - the readers that already hold the lease finish their work and
    //     release it, and the writer then takes it,
    //   - a reader that arrives while the writer is pending waits for the
    //     writer to be done.
    //
    // without the preference, a steady stream of readers could keep the
    // lease busy forever and the writer would never draw: the picture of
    // the decoder would be copied on every frame, and the copy would cost
    // exactly what the lease was supposed to save.
    // ---------------------------------------------------------------------------
    void vp_hw_frame::vp_hw_pixel_lease::acquire_shared() {
        std::unique_lock<std::mutex> lock(m_mutex);
        // the readers wait while a writer holds the lease, and while a
        // writer is pending: the pending writer has the preference.
        m_condition.wait(lock, [this] {
            return !m_exclusive && !m_exclusive_pending;
        });
        m_shared++;
    }

    void vp_hw_frame::vp_hw_pixel_lease::release_shared() {
        std::lock_guard<std::mutex> lock(m_mutex);
        if (m_shared > 0) {
            m_shared--;
        }
        if (m_shared == 0) {
            // a writer may be waiting for the readers to finish.
            m_condition.notify_all();
        }
    }

    void vp_hw_frame::vp_hw_pixel_lease::acquire_exclusive() {
        std::unique_lock<std::mutex> lock(m_mutex);
        // the pending flag stops the new readers: without it, a steady
        // stream of readers could starve the writer.
        m_exclusive_pending = true;
        m_condition.wait(lock, [this] {
            return !m_exclusive && m_shared == 0;
        });
        m_exclusive_pending = false;
        m_exclusive = true;
    }

    void vp_hw_frame::vp_hw_pixel_lease::release_exclusive() {
        {
            std::lock_guard<std::mutex> lock(m_mutex);
            m_exclusive = false;
        }
        // the readers that were waiting for the writer are released.
        m_condition.notify_all();
    }

    bool vp_hw_frame::vp_hw_pixel_lease::try_exclusive() {
        std::lock_guard<std::mutex> lock(m_mutex);
        if (m_exclusive || m_exclusive_pending || m_shared > 0) {
            return false;
        }
        m_exclusive = true;
        return true;
    }

    bool vp_hw_frame::vp_hw_pixel_lease::exclusive_pending() const {
        std::lock_guard<std::mutex> lock(m_mutex);
        return m_exclusive || m_exclusive_pending;
    }
}
