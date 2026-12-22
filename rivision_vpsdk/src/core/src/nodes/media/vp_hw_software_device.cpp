#include "vp/nodes/media/vp_hw_software_device.h"

#include <cstring>

#include <opencv2/imgproc.hpp>

#include "vp/nodes/media/vp_media_hw_frame.h"

namespace vp_nodes {

    vp_hw_software_device::vp_hw_software_device() = default;

    vp_hw_software_device::~vp_hw_software_device() = default;

    std::string vp_hw_device::describe(const vp_hw_buffer& buffer) {
        std::string text = "vp_hw_buffer{";
        text += std::to_string(buffer.width) + "x" + std::to_string(buffer.height);
        text += ", format=" + vp_objects::vp_hw_pixel_format_to_string(buffer.pixel_format);
        if (!buffer.fds.empty()) {
            text += ", fd=" + std::to_string(buffer.fds[0]);
        }
        if (!buffer.vir_addrs.empty() && buffer.vir_addrs[0] != nullptr) {
            char address[32];
            snprintf(address, sizeof(address), "%p", buffer.vir_addrs[0]);
            text += ", vir=" + std::string(address);
        }
        if (!buffer.plane_strides.empty()) {
            text += ", stride=" + std::to_string(buffer.plane_strides[0]);
        }
        text += ", buffer_id=" + std::to_string(buffer.buffer_id);
        text += "}";
        return text;
    }

    vp_objects::vp_hw_frame_ptr vp_hw_software_device::acquire_buffer(int width, int height,
                                                                     vp_objects::vp_hw_pixel_format format) {
        if (width <= 0 || height <= 0) {
            return nullptr;
        }

        const int planes = vp_objects::vp_hw_pixel_format_plane_count(format);
        if (planes <= 0) {
            return nullptr;
        }

        auto buffer = std::make_shared<vp_software_buffer>();
        buffer->description.width = width;
        buffer->description.height = height;
        buffer->description.pixel_format = format;
        //
        // the colour range of the frames of the software device is the
        // LIMITED one (the "tv" range, 16..235 for the luma).
        //
        // WHY:
        //
        // it is the range of the video streams, and it is the range that the
        // opencv conversions assume (COLOR_BGR2YUV_I420 produces it,
        // COLOR_YUV2BGR_NV12 reads it). the hardware devices of the board
        // always use it too (a decoded picture is limited by definition).
        //
        // the software device is the emulation of a hardware device: it must
        // behave like one. claiming the full range would make the emulated
        // device behave differently from the real one, and it would be a
        // claim the opencv path could not honour anyway.
        buffer->description.color_range = vp_objects::vp_hw_color_range::limited;

        // the strides of the planes: the lines of a dma buffer are aligned
        // on 16 bytes, exactly like the ones of the devices.
        auto aligned = [](size_t value) {
            return static_cast<int>((value + 15) & ~static_cast<size_t>(15));
        };

        size_t total = 0;
        for (int i = 0; i < planes; i++) {
            const int plane_width = (i == 0) ? width : (width + 1) / 2;
            const size_t line = vp_objects::vp_hw_plane_line_bytes(format, i, plane_width, 0);
            if (line == 0) {
                return nullptr;
            }
            const int stride = aligned(line);
            buffer->description.plane_strides.push_back(stride);
            const int plane_height = (i == 0 || format == vp_objects::vp_hw_pixel_format::NV16)
                                        ? height : height / 2;
            total += static_cast<size_t>(stride) * static_cast<size_t>(plane_height);
        }
        buffer->storage = std::make_shared<std::vector<uint8_t>>(total, 0);
        uint8_t* base = buffer->storage->data();
        for (int i = 0; i < planes; i++) {
            buffer->description.vir_addrs.push_back(base);
            buffer->description.fds.push_back(-1);
            buffer->description.phy_addrs.push_back(0);
            const int plane_height = (i == 0 || format == vp_objects::vp_hw_pixel_format::NV16)
                                        ? height : height / 2;
            base += static_cast<size_t>(buffer->description.plane_strides[i]) * static_cast<size_t>(plane_height);
        }

        auto frame = std::make_shared<vp_objects::vp_hw_frame>();
        frame->pixel_format = format;
        frame->width = width;
        frame->height = height;
        frame->stride = buffer->description.plane_strides[0];
        frame->plane_strides = buffer->description.plane_strides;
        frame->fds = buffer->description.fds;
        frame->vir_addrs = buffer->description.vir_addrs;
        frame->phy_addrs = buffer->description.phy_addrs;
        frame->color_range = buffer->description.color_range;

        {
            std::lock_guard<std::mutex> lock(m_mutex);
            buffer->description.buffer_id = m_buffers.size() + 1;
            frame->buffer_id = buffer->description.buffer_id;
            m_buffers.push_back(buffer);
        }

        // the ownership: the memory of the buffer is released with the
        // frame.
        auto memory = buffer;
        frame->buffer_owner = std::make_shared<vp_objects::vp_hw_frame::vp_hw_buffer_owner>(
            [memory]() mutable { memory.reset(); });

        return frame;
    }

    vp_objects::vp_hw_frame_ptr vp_hw_software_device::blend(const vp_objects::vp_hw_frame& background,
                                                             const cv::Mat& rgba_overlay) {
        if (background.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            // only the nv12 is blended: it is the format the decoders of the
            // devices output, and the one the encoders of the devices take.
            return nullptr;
        }
        if (rgba_overlay.empty() || rgba_overlay.type() != CV_8UC4) {
            return nullptr;
        }
        if (rgba_overlay.cols != background.width || rgba_overlay.rows != background.height) {
            // the overlay must have the size of the picture: the 2d engine
            // of the device would refuse it too.
            return nullptr;
        }
        if (!vp_media::hw_frame_is_host_readable(background)) {
            return nullptr;
        }

        // the result is a NEW buffer: the background is left untouched, the
        // other branches of the pipeline still read it.
        auto result = acquire_buffer(background.width, background.height,
                                     vp_objects::vp_hw_pixel_format::NV12);
        if (result == nullptr) {
            return nullptr;
        }

        // the blending happens in the rgb domain.
        //
        // it is the domain where the alpha compositing is defined: the
        // alpha of the overlay says how much of the overlay colour replaces
        // the colour of the background. doing it in the yuv domain would
        // give a different result, because the chroma of the video is
        // subsampled.
        cv::Mat background_bgr;
        if (!vp_media::hw_frame_to_bgr(background, background_bgr)) {
            return nullptr;
        }

        // the colour of the overlay, without its alpha.
        cv::Mat overlay_bgr;
        cv::cvtColor(rgba_overlay, overlay_bgr, cv::COLOR_BGRA2BGR);

        // the alpha of the overlay.
        cv::Mat alpha;
        {
            std::vector<cv::Mat> channels;
            cv::split(rgba_overlay, channels);
            alpha = channels[3];
        }

        // out = overlay * alpha + background * (1 - alpha)
        cv::Mat blended;
        {
            cv::Mat alpha_float;
            alpha.convertTo(alpha_float, CV_32F, 1.0 / 255.0);
            cv::Mat alpha_3_channels;
            cv::merge(std::vector<cv::Mat>(3, alpha_float), alpha_3_channels);

            cv::Mat overlay_float;
            cv::Mat background_float;
            overlay_bgr.convertTo(overlay_float, CV_32FC3);
            background_bgr.convertTo(background_float, CV_32FC3);

            // the inverse of the alpha.
            //
            // the matrix of ones is built with an explicit SCALAR: the
            // cv::Mat::ones() helper fills the FIRST channel only when the
            // type has several channels, the other ones stay at zero and the
            // result of the multiplication is wrong.
            cv::Mat ones(alpha_3_channels.size(), CV_32FC3, cv::Scalar::all(1.0));
            cv::Mat inverse_alpha;
            cv::subtract(ones, alpha_3_channels, inverse_alpha);

            cv::Mat overlay_scaled;
            cv::Mat background_scaled;
            cv::multiply(overlay_float, alpha_3_channels, overlay_scaled);
            cv::multiply(background_float, inverse_alpha, background_scaled);

            // the sum is done in a DIFFERENT matrix: an in place conversion
            // to another type frees the buffer of the source, and the
            // source is read after.
            cv::Mat sum = background_scaled + overlay_scaled;
            sum.convertTo(blended, CV_8UC3);
        }

        // the result is put back in the nv12 of the device, with the very
        // same conversion the reading used: the colours of the background
        // are not shifted by the round trip.
        vp_media::vp_hw_nv12_buffer packed;
        if (!vp_media::hw_bgr_to_nv12(blended, packed)) {
            return nullptr;
        }

        // the planes of the result are copied into the buffer of the device.
        const int luma_stride = result->plane_line_bytes(0);
        const int chroma_stride = result->plane_line_bytes(1);
        const int chroma_height = result->plane_height(1);
        const int chroma_width = result->plane_width(1);

        uint8_t* luma_dst = reinterpret_cast<uint8_t*>(result->vir_addrs[0]);
        for (int y = 0; y < result->height; y++) {
            memcpy(luma_dst + static_cast<size_t>(y) * luma_stride,
                   packed.data.data() + static_cast<size_t>(y) * packed.luma_stride,
                   static_cast<size_t>(packed.width));
        }

        uint8_t* chroma_dst = reinterpret_cast<uint8_t*>(result->vir_addrs[1]);
        const uint8_t* chroma_src = packed.data.data() + static_cast<size_t>(packed.width) * packed.height;
        for (int y = 0; y < chroma_height; y++) {
            memcpy(chroma_dst + static_cast<size_t>(y) * chroma_stride,
                   chroma_src + static_cast<size_t>(y) * packed.chroma_stride,
                   static_cast<size_t>(chroma_width) * 2);
        }

        result->color_range = background.color_range;
        return result;
    }

    // the software drawing of the boxes.
    //
    // it is the fallback of the hardware path: the boxes are drawn on the
    // host, with opencv, on a copy of the picture. it is much slower than
    // the 2d engine of the board, but it gives the same result.
    vp_objects::vp_hw_frame_ptr vp_hw_software_device::draw_boxes(const vp_objects::vp_hw_frame& background,
                                                                  const std::vector<vp_hw_box>& boxes) {
        if (background.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return nullptr;
        }
        if (!vp_media::hw_frame_is_host_readable(background)) {
            return nullptr;
        }

        // the picture is brought back to the host, in bgr.
        cv::Mat bgr;
        if (!vp_media::hw_frame_to_bgr(background, bgr)) {
            return nullptr;
        }

        // the boxes are drawn on it.
        for (const auto& box : boxes) {
            const cv::Scalar color(box.b, box.g, box.r);
            cv::rectangle(bgr, cv::Rect(box.x, box.y, box.width, box.height), color, box.thickness);
        }

        // the result is put back in the nv12 of the device.
        vp_media::vp_hw_nv12_buffer packed;
        if (!vp_media::hw_bgr_to_nv12(bgr, packed)) {
            return nullptr;
        }

        auto result = acquire_buffer(background.width, background.height,
                                     vp_objects::vp_hw_pixel_format::NV12);
        if (result == nullptr) {
            return nullptr;
        }

        const int luma_stride = result->plane_line_bytes(0);
        const int chroma_stride = result->plane_line_bytes(1);
        const int chroma_height = result->plane_height(1);
        const int chroma_width = result->plane_width(1);

        uint8_t* luma_dst = reinterpret_cast<uint8_t*>(result->vir_addrs[0]);
        for (int y = 0; y < result->height; y++) {
            memcpy(luma_dst + static_cast<size_t>(y) * luma_stride,
                   packed.data.data() + static_cast<size_t>(y) * packed.luma_stride,
                   static_cast<size_t>(packed.width));
        }

        uint8_t* chroma_dst = reinterpret_cast<uint8_t*>(result->vir_addrs[1]);
        const uint8_t* chroma_src = packed.data.data() + static_cast<size_t>(packed.width) * packed.height;
        for (int y = 0; y < chroma_height; y++) {
            memcpy(chroma_dst + static_cast<size_t>(y) * chroma_stride,
                   chroma_src + static_cast<size_t>(y) * packed.chroma_stride,
                   static_cast<size_t>(chroma_width) * 2);
        }

        result->color_range = background.color_range;
        return result;
    }

    // the drawing of the boxes without the rgba overlay.
    //
    // on the software device the picture is a matrix of the host: the copy
    // is a copy, and the drawing is done on the copy. it is the same result
    // as the rgba overlay, and it does not use the overlay.
    vp_objects::vp_hw_frame_ptr vp_hw_software_device::draw_boxes_without_overlay(
        const vp_objects::vp_hw_frame& background,
        const std::vector<vp_hw_box>& boxes) {
        if (background.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return nullptr;
        }
        // the boxes may be EMPTY: the caller wants a copy of the picture it
        // owns exclusively, to write the labels (the text) in it.
        if (!vp_media::hw_frame_is_host_readable(background)) {
            return nullptr;
        }

        // the copy of the picture.
        auto result = acquire_buffer(background.width, background.height,
                                     vp_objects::vp_hw_pixel_format::NV12);
        if (result == nullptr) {
            return nullptr;
        }

        const int luma_stride = result->plane_line_bytes(0);
        const int chroma_stride = result->plane_line_bytes(1);
        const int chroma_height = result->plane_height(1);
        const int chroma_width = result->plane_width(1);

        const uint8_t* source_luma = reinterpret_cast<const uint8_t*>(background.vir_addrs[0]);
        uint8_t* destination_luma = reinterpret_cast<uint8_t*>(result->vir_addrs[0]);
        for (int y = 0; y < background.height; y++) {
            memcpy(destination_luma + static_cast<size_t>(y) * luma_stride,
                   source_luma + static_cast<size_t>(y) * background.plane_line_bytes(0),
                   static_cast<size_t>(background.width));
        }

        const uint8_t* source_chroma = nullptr;
        if (background.vir_addrs.size() > 1 && background.vir_addrs[1] != nullptr) {
            source_chroma = reinterpret_cast<const uint8_t*>(background.vir_addrs[1]);
        } else {
            source_chroma = source_luma + background.plane_offset(1);
        }
        uint8_t* destination_chroma = reinterpret_cast<uint8_t*>(result->vir_addrs[1]);
        for (int y = 0; y < chroma_height; y++) {
            memcpy(destination_chroma + static_cast<size_t>(y) * chroma_stride,
                   source_chroma + static_cast<size_t>(y) * background.plane_line_bytes(1),
                   static_cast<size_t>(chroma_width) * 2);
        }

        // the borders, in place.
        std::vector<vp_media::vp_hw_box_geometry> geometry;
        geometry.reserve(boxes.size());
        for (const auto& box : boxes) {
            vp_media::vp_hw_box_geometry item;
            item.x = box.x;
            item.y = box.y;
            item.width = box.width;
            item.height = box.height;
            item.thickness = box.thickness;
            item.b = box.b;
            item.g = box.g;
            item.r = box.r;
            geometry.push_back(item);
        }
        if (!vp_media::hw_frame_draw_boxes_nv12(*result, geometry)) {
            return nullptr;
        }

        result->color_range = background.color_range;
        return result;
    }

    // the zero copy drawing of the boxes.
    //
    // the software device has no dma memory: the picture of the decoder is
    // a matrix of the host, and the copy of it is a copy in the heap. the
    // lease of the pixels works the same way: the drawing is done in place,
    // and no copy is made.
    bool vp_hw_software_device::draw_boxes_zero_copy(vp_objects::vp_hw_frame& picture,
                                                     const std::vector<vp_hw_box>& boxes,
                                                     bool wait_for_readers) {
        if (picture.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return false;
        }
        if (boxes.empty()) {
            return false;
        }
        if (!vp_media::hw_frame_is_host_readable(picture)) {
            return false;
        }

        auto lease = picture.pixel_lease();
        if (lease == nullptr) {
            return false;
        }

        if (wait_for_readers) {
            lease->acquire_exclusive();
        }
        else if (!lease->try_exclusive()) {
            return false;
        }

        std::vector<vp_media::vp_hw_box_geometry> geometry;
        geometry.reserve(boxes.size());
        for (const auto& box : boxes) {
            vp_media::vp_hw_box_geometry item;
            item.x = box.x;
            item.y = box.y;
            item.width = box.width;
            item.height = box.height;
            item.thickness = box.thickness;
            item.b = box.b;
            item.g = box.g;
            item.r = box.r;
            geometry.push_back(item);
        }

        const bool drawn = vp_media::hw_frame_draw_boxes_nv12(picture, geometry);
        lease->release_exclusive();
        return drawn;
    }

    // the drawing of the boxes AND the labels, without a copy, under ONE
    // lease.
    bool vp_hw_software_device::draw_boxes_and_labels_zero_copy(
        vp_objects::vp_hw_frame& picture,
        const std::vector<vp_hw_box>& boxes,
        const std::vector<vp_hw_label>& labels,
        bool wait_for_readers) {
        if (picture.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return false;
        }
        if (!vp_media::hw_frame_is_host_readable(picture)) {
            return false;
        }

        auto lease = picture.pixel_lease();
        if (lease == nullptr) {
            return false;
        }

        if (wait_for_readers) {
            lease->acquire_exclusive();
        }
        else if (!lease->try_exclusive()) {
            return false;
        }

        bool drawn = true;

        if (!boxes.empty()) {
            std::vector<vp_media::vp_hw_box_geometry> geometry;
            geometry.reserve(boxes.size());
            for (const auto& box : boxes) {
                vp_media::vp_hw_box_geometry item;
                item.x = box.x;
                item.y = box.y;
                item.width = box.width;
                item.height = box.height;
                item.thickness = box.thickness;
                item.b = box.b;
                item.g = box.g;
                item.r = box.r;
                geometry.push_back(item);
            }
            drawn = vp_media::hw_frame_draw_boxes_nv12(picture, geometry);
        }

        if (drawn && !labels.empty()) {
            for (const auto& label : labels) {
                if (label.bitmap.empty()) {
                    continue;
                }
                if (!vp_media::hw_frame_blit_bgr_nv12(picture, label.bitmap,
                                                      label.x, label.y)) {
                    drawn = false;
                    break;
                }
            }
        }

        lease->release_exclusive();
        return drawn;
    }

    // the drawing of the labels (the text) in the picture of the device.
    //
    // on the software device the picture is a matrix of the host: the text is
    // written in it directly, and the result is the same as the one of the
    // rgba overlay.
    bool vp_hw_software_device::draw_labels(vp_objects::vp_hw_frame& picture,
                                            const std::vector<vp_hw_label>& labels) {
        if (picture.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return false;
        }
        if (labels.empty()) {
            return false;
        }
        if (!vp_media::hw_frame_is_host_readable(picture)) {
            return false;
        }

        for (const auto& label : labels) {
            if (label.bitmap.empty()) {
                continue;
            }
            if (!vp_media::hw_frame_blit_bgr_nv12(picture, label.bitmap,
                                                  label.x, label.y)) {
                return false;
            }
        }
        return true;
    }
}
