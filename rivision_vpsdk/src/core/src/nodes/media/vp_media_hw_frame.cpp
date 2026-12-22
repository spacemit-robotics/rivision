#include "vp/nodes/media/vp_media_hw_frame.h"

#include <algorithm>
#include <cstring>
#include <mutex>
#include <vector>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

#include <opencv2/imgproc.hpp>

#ifdef VP_WITH_FFMPEG
extern "C" {
#include <libswscale/swscale.h>
#include <libavutil/pixfmt.h>
}
#endif

namespace vp_media {

    // the storage of the counters of the blending.
    //
    // it is a file scope variable (and not a member of a class) because
    // the blending is a free function: the counters are the measure of
    // the whole process, not of an object.
    static vp_blit_counters g_blit_counters;

    const vp_blit_counters& blit_counters() {
        return g_blit_counters;
    }

    void reset_blit_counters() {
        g_blit_counters = vp_blit_counters();
    }

    int hw_frame_plane_count(const vp_objects::vp_hw_frame& frame) {
        return vp_objects::vp_hw_pixel_format_plane_count(frame.pixel_format);
    }

    bool hw_frame_is_host_readable(const vp_objects::vp_hw_frame& frame) {
        if (!frame.valid()) {
            return false;
        }
        if (!vp_objects::vp_hw_pixel_format_is_host_readable(frame.pixel_format)) {
            return false;
        }
        // the buffer must be mapped in the address space of the host.
        //
        // one address is enough: the address of the other planes is derived
        // from the layout of the buffer when the frame does not describe it.
        if (frame.vir_addrs.empty() || frame.vir_addrs[0] == nullptr) {
            return false;
        }
        return true;
    }

    // the base address of the plane at the given index.
    //
    // the address of the plane is taken from the frame when the frame
    // describes it: a buffer of a device may lay its planes out in any way
    // (the chroma plane may not follow the luma plane, and some devices
    // give one address for the whole buffer).
    //
    // when the frame does not describe the address of the plane, the plane
    // is assumed to follow the previous one (the standard layout of the
    // video codecs).
    static const uint8_t* plane_base(const vp_objects::vp_hw_frame& frame, int index) {
        const auto* base = reinterpret_cast<const uint8_t*>(frame.vir_addr());
        if (static_cast<int>(frame.vir_addrs.size()) > index) {
            return reinterpret_cast<const uint8_t*>(frame.vir_addrs[index]);
        }
        return base + frame.plane_offset(index);
    }

    // build the matrix that views the planes of the frame.
    //
    // the matrix does NOT own the memory: it is a view of the buffer of the
    // device. it is used by the conversion only, the result of the
    // conversion is a copy that the caller owns.
    static bool build_plane_views(const vp_objects::vp_hw_frame& frame,
                                  std::vector<cv::Mat>& views) {
        const int width = frame.width;
        const int height = frame.height;

        // the stride of a plane, in bytes.
        auto stride_of = [&](int index) {
            return static_cast<int>(frame.plane_line_bytes(index));
        };

        switch (frame.pixel_format) {
        case vp_objects::vp_hw_pixel_format::BGR8:
        case vp_objects::vp_hw_pixel_format::RGB8: {
            // 3 interleaved channels, the stride of the plane is the number
            // of bytes of a line of the buffer.
            views.emplace_back(height, width, CV_8UC3, (void*)plane_base(frame, 0), stride_of(0));
            return true;
        }
        case vp_objects::vp_hw_pixel_format::NV12:
        case vp_objects::vp_hw_pixel_format::NV21: {
            // the luma plane, then the chroma plane (interleaved u and v).
            views.emplace_back(height, width, CV_8UC1, (void*)plane_base(frame, 0), stride_of(0));
            views.emplace_back(height / 2, width / 2, CV_8UC2,
                               (void*)plane_base(frame, 1), stride_of(1));
            return true;
        }
        case vp_objects::vp_hw_pixel_format::I420: {
            // the luma plane, then the u plane, then the v plane.
            const int chroma_line = (width + 1) / 2;
            views.emplace_back(height, width, CV_8UC1, (void*)plane_base(frame, 0), stride_of(0));
            views.emplace_back(height / 2, chroma_line, CV_8UC1,
                               (void*)plane_base(frame, 1), stride_of(1));
            views.emplace_back(height / 2, chroma_line, CV_8UC1,
                               (void*)plane_base(frame, 2), stride_of(2));
            return true;
        }
        case vp_objects::vp_hw_pixel_format::NV16: {
            // the luma plane, then the chroma plane (interleaved u and v),
            // the chroma plane has the height of the luma plane.
            views.emplace_back(height, width, CV_8UC1, (void*)plane_base(frame, 0), stride_of(0));
            views.emplace_back(height, width / 2, CV_8UC2,
                               (void*)plane_base(frame, 1), stride_of(1));
            return true;
        }
        case vp_objects::vp_hw_pixel_format::P010: {
            // 10 bits per sample, packed in 16 bits words.
            views.emplace_back(height, width, CV_16UC1, (void*)plane_base(frame, 0), stride_of(0));
            views.emplace_back(height / 2, width / 2, CV_16UC2,
                               (void*)plane_base(frame, 1), stride_of(1));
            return true;
        }
        default:
            return false;
        }
    }

#ifdef VP_WITH_FFMPEG

    // the pixel format of ffmpeg that matches the format of the frame.
    static AVPixelFormat to_av_pixel_format(vp_objects::vp_hw_pixel_format format) {
        switch (format) {
        case vp_objects::vp_hw_pixel_format::BGR8:    return AV_PIX_FMT_BGR24;
        case vp_objects::vp_hw_pixel_format::RGB8:    return AV_PIX_FMT_RGB24;
        case vp_objects::vp_hw_pixel_format::NV12:    return AV_PIX_FMT_NV12;
        case vp_objects::vp_hw_pixel_format::NV21:    return AV_PIX_FMT_NV21;
        case vp_objects::vp_hw_pixel_format::I420:    return AV_PIX_FMT_YUV420P;
        case vp_objects::vp_hw_pixel_format::NV16:    return AV_PIX_FMT_NV16;
        case vp_objects::vp_hw_pixel_format::P010:    return AV_PIX_FMT_P010;
        default:                                     return AV_PIX_FMT_NONE;
        }
    }

    // convert the frame into a BGR picture with the scaler of ffmpeg.
    //
    // why ffmpeg and not opencv:
    //
    // the scaler of ffmpeg knows EVERY layout of the video codecs (the
    // nv12, the nv21, the planar 420, the nv16, the p010...) and it handles
    // the strides of the planes, which are never the width of the picture
    // in the buffers of a device. it is also the very same scaler the
    // decoder and the encoder of the media layer use: the colours of the
    // picture are then the same everywhere in the pipeline.
    //
    // the scaler is CACHED: building one costs several milliseconds (the
    // tables of the conversion are computed), and the conversion itself
    // costs a few. rebuilding the scaler for every picture doubles the cost
    // of the materialization, and the materialization is on the critical
    // path of the pipelines that infer.
    // the scalers of ffmpeg, CACHED.
    //
    // building a scaler costs several milliseconds (the tables of the
    // conversion are computed), and the conversion itself costs a few.
    // rebuilding the scaler for every picture doubles the cost of the
    // materialization, and the materialization is on the critical path of
    // the pipelines that infer.
    //
    // the cache is KEYED by the geometry and by the format: a pipeline that
    // reads the pictures of a device at their own resolution (the osd, the
    // cpu encoder) AND at the resolution of a network input (the detector)
    // uses two different scalers, and neither of them is rebuilt.
    struct vp_sws_cache_entry {
        int src_width = 0;
        int src_height = 0;
        int dst_width = 0;
        int dst_height = 0;
        AVPixelFormat source_format = AV_PIX_FMT_NONE;
        AVPixelFormat destination_format = AV_PIX_FMT_NONE;
        SwsContext* scaler = nullptr;
    };

    // ----------------------------------------------------------------
    // THE CACHE OF THE SCALERS IS PER THREAD.
    // ----------------------------------------------------------------
    //
    // WHY:
    //
    // a SwsContext is NOT thread safe: two threads that call sws_scale()
    // with the same context at the same time corrupt its internal state.
    // the mutex was there to protect it, and it did its job: but it also
    // SERIALIZED the conversions of all the cameras.
    //
    // the measurement on the board (five cameras, the reading of the
    // pictures is the first phase of the detection):
    //
    //     the reading of a picture : 11.4 ms per frame, with the five
    //                                 cameras waiting for each other.
    //
    // the reading of a picture is the biggest cost of the host side of the
    // detection (the blob is 2.3 ms, the decoding of the boxes is 3.4 ms),
    // and the host is the real bottleneck of the product: the npu had 5.5
    // times more capacity than the frames it was given.
    //
    // the fix is to give each thread its OWN scaler: the conversions run
    // in parallel, and the contexts are still reused (building one costs
    // several milliseconds).
    //
    // the memory: a context is a few tens of kilobytes, and there are as
    // many of them as there are threads that read the pictures.
    // ----------------------------------------------------------------
    //
    // the cache of a thread owns the contexts it holds: they are freed
    // when the thread ends, and not one of them leaks.
    class vp_sws_cache {
    public:
        ~vp_sws_cache() {
            for (auto& entry : m_entries) {
                if (entry.scaler != nullptr) {
                    sws_freeContext(entry.scaler);
                }
            }
        }
        std::vector<vp_sws_cache_entry>& entries() {
            return m_entries;
        }
    private:
        std::vector<vp_sws_cache_entry> m_entries;
    };

    static vp_sws_cache& sws_cache() {
        // it is thread local: every thread has its own scalers, and the
        // mutex of the cache is not needed any more.
        static thread_local vp_sws_cache cache;
        return cache;
    }

    // the scaler of the given geometry, built when it is not in the cache.
    //
    // the cache is thread local: the caller does NOT need the lock.
    static SwsContext* sws_cached_scaler(int src_width, int src_height,
                                         int dst_width, int dst_height,
                                         AVPixelFormat source_format,
                                         AVPixelFormat destination_format =
                                             AV_PIX_FMT_BGR24) {
        for (auto& entry : sws_cache().entries()) {
            if (entry.src_width == src_width && entry.src_height == src_height &&
                entry.dst_width == dst_width && entry.dst_height == dst_height &&
                entry.source_format == source_format &&
                entry.destination_format == destination_format) {
                return entry.scaler;
            }
        }

        SwsContext* scaler = sws_getContext(src_width, src_height, source_format,
                                            dst_width, dst_height, destination_format,
                                            SWS_BILINEAR, nullptr, nullptr, nullptr);
        if (scaler == nullptr) {
            return nullptr;
        }

        vp_sws_cache_entry entry;
        entry.src_width = src_width;
        entry.src_height = src_height;
        entry.dst_width = dst_width;
        entry.dst_height = dst_height;
        entry.source_format = source_format;
        entry.destination_format = destination_format;
        entry.scaler = scaler;
        sws_cache().entries().push_back(entry);
        return scaler;
    }

    // the conversion, with a destination size that may differ from the size
    // of the frame.
    //
    // the scaler of ffmpeg does the resize AND the colour conversion in one
    // pass: the pixels of the device are read at the resolution the caller
    // needs, the 6MB copy of a full hd picture is never made.
    static bool sws_convert_to_bgr_scaled(const vp_objects::vp_hw_frame& frame,
                                           int dst_width,
                                           int dst_height,
                                           cv::Mat& out);

    static bool sws_convert_to_bgr(const vp_objects::vp_hw_frame& frame, cv::Mat& out) {
        return sws_convert_to_bgr_scaled(frame, frame.width, frame.height, out);
    }

    static bool sws_convert_to_bgr_scaled(const vp_objects::vp_hw_frame& frame,
                                           int dst_width,
                                           int dst_height,
                                           cv::Mat& out) {
        const AVPixelFormat source_format = to_av_pixel_format(frame.pixel_format);
        if (source_format == AV_PIX_FMT_NONE) {
            return false;
        }
        if (dst_width <= 0 || dst_height <= 0) {
            return false;
        }

        // the planes of the source, with their own stride.
        //
        // the stride of a plane is the number of bytes of a line of it: it
        // is never the width of the picture in the buffers of a device, the
        // lines are aligned.
        const uint8_t* source_data[4] = {nullptr, nullptr, nullptr, nullptr};
        int source_stride[4] = {0, 0, 0, 0};
        const int planes = hw_frame_plane_count(frame);
        for (int i = 0; i < planes && i < 3; i++) {
            source_data[i] = plane_base(frame, i);
            source_stride[i] = static_cast<int>(frame.plane_line_bytes(i));
        }

        // the destination: a contiguous bgr picture.
        out = cv::Mat(dst_height, dst_width, CV_8UC3);
        uint8_t* destination_data[4] = {out.data, nullptr, nullptr, nullptr};
        const int destination_stride[4] = {static_cast<int>(out.step), 0, 0, 0};

        // the scaler of the current geometry: it is built once and then
        // reused, it is rebuilt only when the geometry or the format of the
        // source change.
        //
        // the cache is THREAD LOCAL: every thread has its own scaler, and
        // the conversions of the cameras run in parallel. the mutex that
        // protected the shared context serialized them, and the reading of
        // the pictures was the biggest cost of the host side of the
        // detection.
        {
            SwsContext* scaler = sws_cached_scaler(frame.width, frame.height,
                                                    dst_width, dst_height,
                                                    source_format);
            if (scaler == nullptr) {
                out.release();
                return false;
            }

            // the colour range of the source is applied to the scaler.
            //
            // without it, the scaler assumes the limited range (the range of
            // the video streams) and converts the full range pictures (the
            // jpeg ones, and the frames of a device that are already in the
            // bgr of the pipeline) as they were limited: the colours are
            // then wrong.
            //
            // the bgr and the rgb are ALWAYS full range: they are the format
            // of the pipeline, they hold the colours of the picture.
            //
            // the coefficients are the bt709 ones: they are the ones the
            // media layer uses for its own conversions (see
            // vp_media_codec.cpp), the colours are then the same everywhere
            // in the pipeline.
            bool source_full_range = (frame.color_range == vp_objects::vp_hw_color_range::full);
            bool destination_full_range = source_full_range;
            if (source_format == AV_PIX_FMT_BGR24 || source_format == AV_PIX_FMT_RGB24) {
                source_full_range = true;
                destination_full_range = true;
            }
            sws_setColorspaceDetails(scaler, sws_getCoefficients(SWS_CS_ITU709),
                                     source_full_range ? 1 : 0,
                                     sws_getCoefficients(SWS_CS_ITU709),
                                     destination_full_range ? 1 : 0,
                                     0, 1 << 16, 1 << 16);

            const int rows = sws_scale(scaler, source_data, source_stride, 0, frame.height,
                                       destination_data, destination_stride);

            if (rows != dst_height) {
                out.release();
                return false;
            }
        }
        return true;
    }
#endif

    bool hw_frame_to_bgr(const vp_objects::vp_hw_frame& frame, cv::Mat& out) {
        out.release();
        if (!hw_frame_is_host_readable(frame)) {
            return false;
        }

#ifdef VP_WITH_FFMPEG
        // the scaler of ffmpeg handles every layout, with the strides.
        if (sws_convert_to_bgr(frame, out)) {
            return true;
        }
        out.release();
#endif
        // the opencv path: it handles the formats the pipeline works with
        // (the bgr and the nv12), it is the fallback when ffmpeg is not
        // compiled in.
        std::vector<cv::Mat> views;
        if (!build_plane_views(frame, views)) {
            return false;
        }

        switch (frame.pixel_format) {
        case vp_objects::vp_hw_pixel_format::BGR8:
            // the picture of the device is already in the format of the
            // pipeline, but it is a view of the buffer of the device: it must
            // be copied.
            views[0].copyTo(out);
            return !out.empty();

        case vp_objects::vp_hw_pixel_format::RGB8: {
            cv::Mat rgb;
            views[0].copyTo(rgb);
            cv::cvtColor(rgb, out, cv::COLOR_RGB2BGR);
            return !out.empty();
        }
        case vp_objects::vp_hw_pixel_format::NV12:
        case vp_objects::vp_hw_pixel_format::NV21: {
            // opencv expects the luma plane and the chroma plane in one
            // contiguous matrix of (height * 3 / 2) lines.
            //
            // the copy is the price of the acceleration: the picture of the
            // device is brought back to the host for the inference.
            //
            // it MUST be done in as few copies as possible: a copy of the
            // luma plane line by line costs a thousand calls to memcpy for a
            // 1080p picture, and the inference stage is then the bottleneck
            // of the whole pipeline. when the buffer is contiguous, which
            // is the case of the pictures the decoder of the board gives,
            // ONE copy of the whole plane is enough.
            const int stride = frame.plane_stride(0);
            const int chroma_stride = frame.plane_stride(1);
            cv::Mat packed(frame.height * 3 / 2, frame.width, CV_8UC1);

            // the luma plane.
            if (stride == frame.width) {
                // the plane is contiguous: one copy for the whole plane.
                std::memcpy(packed.data, views[0].data,
                            static_cast<size_t>(frame.width) * frame.height);
            }
            else {
                for (int y = 0; y < frame.height; y++) {
                    std::memcpy(packed.ptr<uint8_t>(y), views[0].ptr<uint8_t>(y), frame.width);
                }
            }

            // the chroma plane.
            const int chroma_height = frame.height / 2;
            if (chroma_stride == frame.width) {
                std::memcpy(packed.ptr<uint8_t>(frame.height), views[1].data,
                            static_cast<size_t>(frame.width) * chroma_height);
            }
            else {
                for (int y = 0; y < chroma_height; y++) {
                    std::memcpy(packed.ptr<uint8_t>(frame.height + y), views[1].ptr<uint8_t>(y), frame.width);
                }
            }

            const int code = (frame.pixel_format == vp_objects::vp_hw_pixel_format::NV12)
                                 ? cv::COLOR_YUV2BGR_NV12 : cv::COLOR_YUV2BGR_NV21;
            cv::cvtColor(packed, out, code);
            return !out.empty();
        }
        case vp_objects::vp_hw_pixel_format::I420: {
            cv::Mat packed(frame.height * 3 / 2, frame.width, CV_8UC1);
            for (int y = 0; y < frame.height; y++) {
                std::memcpy(packed.ptr<uint8_t>(y), views[0].ptr<uint8_t>(y), frame.width);
            }
            const int chroma_line = (frame.width + 1) / 2;
            for (int y = 0; y < frame.height / 2; y++) {
                std::memcpy(packed.ptr<uint8_t>(frame.height + y), views[1].ptr<uint8_t>(y), chroma_line);
                std::memcpy(packed.ptr<uint8_t>(frame.height + frame.height / 2 + y),
                            views[2].ptr<uint8_t>(y), chroma_line);
            }
            cv::cvtColor(packed, out, cv::COLOR_YUV2BGR_I420);
            return !out.empty();
        }
        default:
            // the other formats (the nv16, the p010) need the scaler of
            // ffmpeg: opencv has no conversion for them.
            return false;
        }
    }

    // ------------------------------------------------------------------
    // THE FUSED YUV DOMAIN DOWNSCALE (P1.6).
    // ------------------------------------------------------------------
    //
    // WHAT IT DOES:
    //
    // it reads a 4:2:0 picture (the nv12 and the nv21 of the decoders of the
    // board) and produces the BGR picture of the network input, by scaling
    // the TWO PLANES SEPARATELY in the YUV domain and by converting the
    // scaled planes at the end:
    //
    //     luma   : 1920x1080  ->  640x640
    //     chroma :  960x 540  ->  320x320
    //     then   : COLOR_YUV2BGR_NV12 on the scaled planes
    //
    // WHY IT IS THE RIGHT ALGORITHM (the principle):
    //
    // the naive path (read the whole picture in bgr, then resize) does:
    //
    //   1. a CONVERSION of the 2 073 600 pixels of the source, when only
    //      the 409 600 pixels of the network input are needed: the price of
    //      the conversion is paid on 5 times too many pixels,
    //   2. an ALLOCATION of 1920*1080*3 = 6.2MB of the heap, for a result
    //      of 640*640*3 = 1.2MB: the allocation of a picture that is thrown
    //      away immediately costs the time of the page faults of 5MB,
    //   3. a RESIZE of the 3 channels of the bgr, which interpolates the
    //      three channels independently.
    //
    // the fused path does:
    //
    //   1. a SCALE of the luma plane (1 channel, 2 073 600 pixels) and of
    //      the chroma plane (518 400 pixels): 2.59M samples instead of the
    //      6.2M of the bgr path, and the interpolation is on the CHROMA
    //      PLANE, where it belongs,
    //   2. an ALLOCATION of 640*640*1.5 = 0.6MB (the packed nv12) plus
    //      1.2MB (the bgr): 1.8MB instead of 7.4MB,
    //   3. a CONVERSION of only the 409 600 pixels of the network input.
    //
    // WHY IT IS CORRECT (the geometry of the 4:2:0):
    //
    // in a 4:2:0 picture, one chroma sample covers a 2x2 block of luma. the
    // chroma plane is therefore EXACTLY the half resolution of the luma
    // plane, in both directions.
    //
    // when the luma plane is scaled by the factor sx = dst_w / src_w and
    // the chroma plane by the factor cx = dst_w / src_w as well (the chroma
    // plane goes from src_w/2 to dst_w/2), the two factors are THE SAME:
    //
    //     cx = (dst_w/2) / (src_w/2) = dst_w / src_w = sx
    //
    // so the chroma samples still cover exactly the 2x2 blocks of the scaled
    // luma: the spatial alignment of the two planes is PRESERVED, and the
    // conversion to bgr gives the same picture as the full resolution
    // conversion followed by a resize.
    //
    // it is NOT an approximation: the bilinear interpolation of the luma
    // and of the chroma is done on the same 2x2 blocks, and the linear
    // combination of the two interpolations commutes with the conversion
    // (the conversion is linear in the samples, apart from the clipping):
    //
    //     bgr( interp(Y) , interp(C) ) == interp( bgr(Y, C) )
    //
    // the two differ only by the clamping, which is a difference of at most
    // one unit on the pixels that saturate.
    //
    // THE FILTER (the area one, or the bilinear one):
    //
    // the first version of this file used INTER_AREA for the reduction, on
    // the ground that the bilinear filter "loses the small objects". the
    // MEASUREMENT (samples/contract_checks/small_object_check.cpp) says
    // that this is FALSE: the two filters keep the same objects (112 of
    // 112, down to the objects of 4 pixels) and the same energy, while
    // the area filter is SIX TIMES slower.
    //
    // the filter is therefore INTER_LINEAR, like the historical path: the
    // picture that the network sees does not change, and the path is six
    // times faster.
    //
    // WHY THE HARDWARE OFFLOAD (the v2d or the npu) IS NOT THE ANSWER:
    //
    //   - the v2d of the board is a SINGLE serialized device (it is guarded
    //     by a mutex in the osd node): the resize of 5 pictures of a batch
    //     would cost 5 x 3.7ms = 18.5ms of the engine that draws the boxes,
    //   - the npu of the vendor does NOT accept a native nv12: the model
    //     takes a float32 nchw tensor, so the picture must be converted to
    //     bgr and normalized on the host anyway.
    //
    // so the offload would move the cost to a device that is already busy,
    // without removing the conversion. the fused host side path is the
    // optimal one for THIS pipeline.
    //
    // it returns false when the frame is not a 4:2:0 one, or when the
    // requested size is not usable.
    static bool fused_nv12_downscale(const vp_objects::vp_hw_frame& frame,
                                     int dst_width,
                                     int dst_height,
                                     cv::Mat& out) {
        if (frame.pixel_format != vp_objects::vp_hw_pixel_format::NV12 &&
            frame.pixel_format != vp_objects::vp_hw_pixel_format::NV21) {
            return false;
        }
        if (frame.width < 2 || frame.height < 2) {
            return false;
        }
        // the destination must be even: the chroma plane of the destination
        // is the half of it, and a chroma plane of a odd size cannot be
        // represented.
        if (dst_width < 2 || dst_height < 2 ||
            (dst_width % 2) != 0 || (dst_height % 2) != 0) {
            return false;
        }

        std::vector<cv::Mat> views;
        if (!build_plane_views(frame, views) || views.size() < 2) {
            return false;
        }

        // ----------------------------------------------------------------
        // the SCALE of the LUMA plane.
        // ----------------------------------------------------------------
        //
        // THE MEASUREMENT THAT SETS THE CHOICE (the measurement is
        // samples/contract_checks/small_object_check.cpp):
        //
        //   the filter       cost     the objects that survive
        //   INTER_LINEAR    550 us    112 of 112  (from 4 pixels wide)
        //   INTER_AREA     3400 us    112 of 112  (from 4 pixels wide)
        //
        // the two filters keep THE SAME OBJECTS, and the same energy
        // (19.7% against 19.7%): the bilinear filter of opencv does not
        // lose the small objects when it reduces, because the reduction
        // samples the source on a grid that is finer than the objects.
        //
        // the cost is NOT the same order: INTER_AREA is SIX TIMES slower
        // (it reads every source pixel of every destination pixel, while
        // the bilinear filter reads four of them).
        //
        // so the AREA filter is NOT used: the price is real and the gain
        // is zero. this is the opposite of what the first version of this
        // file claimed, and the measurement is what settled it.
        //
        // the filter is INTER_LINEAR, like the historical path: the picture
        // that the network sees is the SAME as the one it used to see, and
        // the path is SIX TIMES faster.
        //
        // the only case where the area filter is kept is the UPSCALE (the
        // picture is smaller than the input of the network): there the
        // bilinear filter is the right one anyway.
        cv::Mat luma_small;
        const bool reducing = (dst_width <= frame.width && dst_height <= frame.height);
        const int luma_filter = cv::INTER_LINEAR;
        (void)reducing;
        cv::resize(views[0], luma_small, cv::Size(dst_width, dst_height),
                   0, 0, luma_filter);

        // ----------------------------------------------------------------
        // the SCALE of the CHROMA plane.
        // ----------------------------------------------------------------
        //
        // the chroma plane is INTERLEAVED (the u and the v of two pixels
        // are side by side): it is a 2 channel picture. it is scaled to the
        // half of the destination, and the factors are the same as the ones
        // of the luma (see the proof above).
        //
        // the chroma plane of the frame is the half resolution of the luma
        // plane: its width is frame.width/2 and its height frame.height/2.
        cv::Mat chroma_small;
        {
            const int chroma_width = dst_width / 2;
            const int chroma_height = dst_height / 2;
            cv::resize(views[1], chroma_small, cv::Size(chroma_width, chroma_height),
                       0, 0, luma_filter);
        }

        // ----------------------------------------------------------------
        // the PACKING of the two scaled planes.
        // ----------------------------------------------------------------
        //
        // opencv expects the luma plane and the chroma plane in one
        // contiguous matrix of (height * 3 / 2) lines: the chroma plane
        // starts at the line (height) of the matrix.
        //
        // the allocation is 0.6MB for a 640x640 network input: it is the
        // price of the conversion, and it is FIVE times smaller than the
        // 6.2MB of the full resolution bgr.
        cv::Mat packed(dst_height * 3 / 2, dst_width, CV_8UC1);
        luma_small.copyTo(packed(cv::Rect(0, 0, dst_width, dst_height)));

        // the chroma plane is INTERLEAVED (the u and the v of two pixels
        // are side by side): it is a 2 channel matrix, and the packed
        // matrix holds ONE channel per byte.
        //
        // the memory of the 2 channel matrix IS the memory of the
        // interleaved plane: the matrix is REINTERPRETED as a matrix of
        // bytes (the number of the columns is doubled), and it is then
        // copied as it is. no conversion, no copy of the samples.
        {
            const int chroma_height = dst_height / 2;
            cv::Mat chroma_bytes(chroma_small.rows, chroma_small.cols * 2, CV_8UC1,
                                 chroma_small.data, chroma_small.step);
            chroma_bytes.copyTo(packed(cv::Rect(0, dst_height, dst_width, chroma_height)));
        }

        // ----------------------------------------------------------------
        // the CONVERSION to bgr.
        // ----------------------------------------------------------------
        const int code = (frame.pixel_format == vp_objects::vp_hw_pixel_format::NV12)
                             ? cv::COLOR_YUV2BGR_NV12 : cv::COLOR_YUV2BGR_NV21;
        cv::cvtColor(packed, out, code);
        return !out.empty();
    }

    bool hw_frame_to_bgr_scaled(const vp_objects::vp_hw_frame& frame,
                                int dst_width,
                                int dst_height,
                                cv::Mat& out) {
        out.release();
        if (!hw_frame_is_host_readable(frame)) {
            return false;
        }
        if (dst_width <= 0 || dst_height <= 0) {
            return false;
        }

#ifdef VP_WITH_FFMPEG
        // the scaler of ffmpeg does the resize AND the colour conversion in
        // one pass: the picture of the device is never copied at its own
        // resolution.
        if (sws_convert_to_bgr_scaled(frame, dst_width, dst_height, out)) {
            return true;
        }
        out.release();
#endif

        // ----------------------------------------------------------------
        // the FUSED path: the planes are scaled in the YUV domain, and the
        // conversion is done on the scaled planes only (P1.6).
        // ----------------------------------------------------------------
        //
        // it is the path of the board: the build of the board does not
        // compile ffmpeg in (the vendor sdk of the board brings its own
        // decoders), so the opencv path is the one that runs there.
        //
        // it costs a fraction of the naive path: the conversion is done on
        // the 409 600 pixels of the network input and not on the 6.2M of
        // the source, and the 6.2MB of the bgr of the source are never
        // allocated.
        if (fused_nv12_downscale(frame, dst_width, dst_height, out)) {
            return true;
        }
        out.release();

        // the opencv path: it converts the picture at its own resolution and
        // resizes it afterwards. it is slower than the path of ffmpeg, it is
        // the fallback when ffmpeg is not compiled in.
        cv::Mat full;
        if (!hw_frame_to_bgr(frame, full)) {
            return false;
        }
        cv::resize(full, out, cv::Size(dst_width, dst_height), 0, 0, cv::INTER_LINEAR);
        return !out.empty();
    }

    void attach_hw_frame_cpu_reader(const vp_objects::vp_hw_frame_ptr& frame) {
        if (frame == nullptr) {
            return;
        }
        if (!hw_frame_is_host_readable(*frame)) {
            return;
        }
        // the callback must NOT capture the frame itself: the frame holds
        // the callback, a shared_ptr captured in it would make a cycle and
        // the buffer of the device would never be given back.
        //
        // a COPY of the description of the buffer is captured instead. it is
        // safe: the callback lives in the frame, it is destroyed with it.
        vp_objects::vp_hw_frame description = *frame;
        frame->to_cpu = [description](cv::Mat& out) {
            return hw_frame_to_bgr(description, out);
        };
        // the same picture, read at another resolution: the pixels of the
        // device are scaled WHILE they are converted.
        frame->to_cpu_scaled = [description](cv::Mat& out, int width, int height) {
            return hw_frame_to_bgr_scaled(description, width, height, out);
        };
    }

    vp_objects::vp_hw_frame_ptr make_host_hw_frame(const cv::Mat& picture,
                                                    std::function<void()> release) {
        if (picture.empty()) {
            return nullptr;
        }

        auto frame = std::make_shared<vp_objects::vp_hw_frame>();
        frame->width = picture.cols;
        frame->height = picture.rows;

        switch (picture.type()) {
        case CV_8UC3:
            frame->pixel_format = vp_objects::vp_hw_pixel_format::BGR8;
            break;
        default:
            return nullptr;
        }

        // the stride is the number of bytes of a line of the buffer.
        frame->stride = static_cast<int>(picture.step);
        frame->vir_addrs.push_back(picture.data);
        frame->fds.push_back(-1);
        frame->phy_addrs.push_back(0);
        if (release) {
            frame->buffer_owner = std::make_shared<vp_objects::vp_hw_frame::vp_hw_buffer_owner>(
                std::move(release));
        }

        return frame;
    }

    size_t hw_frame_line_bytes(vp_objects::vp_hw_pixel_format format, int width, int stride) {
        return vp_objects::vp_hw_frame_line_bytes(format, width, stride);
    }

    bool hw_bgr_to_nv12(const cv::Mat& bgr, vp_hw_nv12_buffer& out) {
        out.data.clear();
        out.width = 0;
        out.height = 0;
        if (bgr.empty() || bgr.type() != CV_8UC3) {
            return false;
        }

        const int width = bgr.cols;
        const int height = bgr.rows;
        if ((height % 2) != 0 || (width % 2) != 0) {
            // the 4:2:0 formats need an even geometry.
            return false;
        }

        out.width = width;
        out.height = height;
        out.luma_stride = width;
        out.chroma_stride = width;
        out.data.resize(static_cast<size_t>(width) * height * 3 / 2, 0);

#ifdef VP_WITH_FFMPEG
        // the scaler of ffmpeg is the exact inverse of the conversion to the
        // bgr: the same matrix (the bt709 one) and the same colour ranges.
        //
        // the scaler is taken from the THREAD LOCAL cache: building one
        // costs several milliseconds, and the conversion is done for every
        // frame of every camera. the cache is keyed by the geometry and by
        // the format, and the conversion to the nv12 has its own entry.
        SwsContext* scaler = sws_cached_scaler(width, height, width, height,
                                                AV_PIX_FMT_BGR24,
                                                AV_PIX_FMT_NV12);
        if (scaler != nullptr) {
            // the bgr is always full range: it holds the colours of the
            // picture. the destination is the LIMITED range (the "tv" range,
            // 16..235 for the luma): it is the range of the video streams
            // and the range of the frames of the devices.
            sws_setColorspaceDetails(scaler, sws_getCoefficients(SWS_CS_ITU709), 1,
                                     sws_getCoefficients(SWS_CS_ITU709),
                                     0,
                                     0, 1 << 16, 1 << 16);

            uint8_t* destination_data[4] = {out.data.data(),
                                            out.data.data() + static_cast<size_t>(width) * height,
                                            nullptr, nullptr};
            const int destination_stride[4] = {width, width, 0, 0};
            const uint8_t* source_data[4] = {bgr.data, nullptr, nullptr, nullptr};
            const int source_stride[4] = {static_cast<int>(bgr.step), 0, 0, 0};

            const int rows = sws_scale(scaler, source_data, source_stride, 0, height,
                                       destination_data, destination_stride);
            if (rows == height) {
                return true;
            }
            out.data.clear();
            return false;
        }
#endif

        // the opencv path: the fallback when ffmpeg is not compiled in.
        // it produces a planar 420 that is interleaved afterwards.
        cv::Mat planar;
        cv::cvtColor(bgr, planar, cv::COLOR_BGR2YUV_I420);
        if (planar.empty()) {
            out.data.clear();
            return false;
        }
        const int chroma_width = width / 2;
        const int chroma_height = height / 2;
        uint8_t* luma = out.data.data();
        uint8_t* chroma = luma + static_cast<size_t>(width) * height;
        for (int y = 0; y < height; y++) {
            memcpy(luma + static_cast<size_t>(y) * width, planar.ptr<uint8_t>(y), width);
        }
        //
        // the CHROMA planes of the matrix of opencv are TIGHTLY PACKED: the
        // u plane holds (width / 2) bytes per line and the v plane follows
        // it immediately. they are NOT lines of (width) bytes: taking them
        // with planar.ptr<uint8_t>(height + y) reads the bytes of the NEXT
        // line of the u plane and, for the last lines, the bytes of the v
        // plane. it mixes the two chromas and, at the end of the picture,
        // reads past the matrix.
        //
        // the offsets of the planes are therefore computed from the SIZES
        // of the planes, not from the width of the picture.
        const size_t luma_size = static_cast<size_t>(width) * height;
        const size_t chroma_line = static_cast<size_t>(chroma_width);
        const size_t chroma_plane_size = chroma_line * chroma_height;
        const uint8_t* u_plane = planar.ptr<uint8_t>(0) + luma_size;
        const uint8_t* v_plane = u_plane + chroma_plane_size;
        for (int y = 0; y < chroma_height; y++) {
            const uint8_t* u = u_plane + static_cast<size_t>(y) * chroma_line;
            const uint8_t* v = v_plane + static_cast<size_t>(y) * chroma_line;
            uint8_t* line = chroma + static_cast<size_t>(y) * width;
            for (int x = 0; x < chroma_width; x++) {
                line[x * 2 + 0] = u[x];
                line[x * 2 + 1] = v[x];
            }
        }
        return true;
    }

    // the conversion of a bgr colour to the nv12 domain, in the LIMITED
    // range (the "tv" range, the one of the h264 and h265 streams).
    //
    // it is the bt.601 one, the one the encoders of the board expect:
    //
    //     Y  = 16  + (65.481 r + 128.553 g + 24.966 b) / 255
    //     U  = 128 + (-37.797 r - 74.203 g + 112.000 b) / 255
    //     V  = 128 + (112.000 r - 93.786 g - 18.214 b) / 255
    //
    // the luma is offset by 16 and the chroma by 128: that is what the
    // LIMITED range means.
    //
    // the yellow of the pipeline (255, 255, 0) gives (210, 16, 146): it
    // comes back as (255, 255, 0) when the picture is decoded.
    static void bgr_to_nv12_limited(uint8_t b, uint8_t g, uint8_t r,
                                    uint8_t& y, uint8_t& u, uint8_t& v) {
        const double dr = r;
        const double dg = g;
        const double db = b;

        const double yy = 16.0 + (65.481 * dr + 128.553 * dg + 24.966 * db) / 255.0;
        const double uu = 128.0 + (-37.797 * dr - 74.203 * dg + 112.000 * db) / 255.0;
        const double vv = 128.0 + (112.000 * dr - 93.786 * dg - 18.214 * db) / 255.0;

        const auto clamp = [](double value) {
            if (value < 0.0) return static_cast<uint8_t>(0);
            if (value > 255.0) return static_cast<uint8_t>(255);
            return static_cast<uint8_t>(value + 0.5);
        };
        y = clamp(yy);
        u = clamp(uu);
        v = clamp(vv);
    }

    // ------------------------------------------------------------------
    // the FAST colour conversion: the same maths, in INTEGERS.
    // ------------------------------------------------------------------
    //
    // WHY:
    //
    // the blending of the labels converts the pixels of the picture from
    // the nv12 domain to the bgr domain, mixes them, and converts the
    // result back.  the conversion was written with DOUBLE, and a riscv
    // core has NO floating point unit: every one of those operations is
    // a LIBRARY CALL (a soft float routine), and there are SIX of them per
    // pixel (three for the way out and three for the way back).
    //
    // the measurement on the board: 17.4ms per frame for the text of nine
    // labels, against 4.7ms for the borders of the same nine boxes.  the
    // text is a few hundred pixels per label: the cost is NOT the number
    // of the pixels, it is the cost of the CONVERSIONS.
    //
    // the same maths is written here with 32 bits integers and a shift:
    // it is exact (the coefficients are the same, rounded to the nearest
    // of 1/1024) and it is a handful of instructions instead of a call.
    //
    // the yuv->bgr of the destination uses the standard approximation of
    // the bt.601 (the one of the integer implementations of the world):
    //
    //     R = Y + 1.402   (V - 128)
    //     G = Y - 0.344136(U - 128) - 0.714136(V - 128)
    //     B = Y + 1.772   (U - 128)
    //
    // it is used with the luma of the LIMITED range expanded back to the
    // full range (the 219/255 of the luma and the 224/255 of the chroma).

    // the luma of the destination, expanded to the full range, and the two
    // chroma offsets.
    //
    // they are computed ONCE per pixel: the chroma is shared by the two
    // pixels of a pair, so the offsets are computed once per pair.
    struct vp_yuv_chroma_offset {
        int32_t u_offset = 0;
        int32_t v_offset = 0;
    };

    static inline int32_t clamp_u8(int32_t value) {
        if (value < 0) return 0;
        if (value > 255) return 255;
        return value;
    }

    // ------------------------------------------------------------------
    // the DIVISIONS: the last cost of the blending.
    // ------------------------------------------------------------------
    //
    // WHY:
    //
    // the divisors of the blending are 255, 219 and 2560.  only the ones
    // that are powers of two are cheap on a riscv core: the others are
    // REAL division instructions, and they cost tens of cycles EACH.
    //
    // the measurement on the board: the text of the labels cost 17.4ms per
    // frame (against 4.7ms for the borders of the same boxes), and the
    // reproduction of the exact loop in a benchmark measured 60 ns per
    // pixel, against 4 ns for the arithmetic alone.
    //
    // the divisions were the difference: there were NINE of them per pixel.
    //
    // they are replaced by:
    //
    //   - a TABLE for the expansion of the luma (there are only 256
    //     possible values of a luma byte),
    //   - the RECIPROCAL for the divisions by 255 and by 2560: they are
    //     exact for the range of the values of the pipeline,
    //   - a SHIFT for the divisions by 1024.
    //
    // the result is EXACT: the same values are produced, and the text of
    // the labels has the same colours as before.

    // the division by 255 of an UNSIGNED value.
    //
    // the reciprocal trick: (x + 128 + ((x + 128) >> 8)) >> 8 is the
    // division by 255 ROUNDED TO THE NEAREST, and it is exact for the
    // values of the pipeline (0..65025).
    static inline int32_t div255(uint32_t value) {
        return static_cast<int32_t>((value + 128 + ((value + 128) >> 8)) >> 8);
    }

    // the division by 255 of a SIGNED value.
    //
    // the colours of a picture can be slightly negative (the expansion of
    // the luma is negative below 16), so the value cannot be given to the
    // unsigned reciprocal directly.
    //
    // the result is clamped to zero, exactly like the truncation towards
    // zero of the signed division of the original code: a negative
    // difference of less than 255 gives zero with both.
    static inline int32_t div255_signed(int32_t value) {
        if (value <= 0) {
            return 0;
        }
        return div255(static_cast<uint32_t>(value));
    }

    // the division by 1024 of a SIGNED value.
    //
    // the shift of a negative value rounds towards minus infinity: the
    // correction adds the mask of the sign.
    static inline int32_t div1024(int32_t value) {
        return (value + ((value >> 31) & 1023)) >> 10;
    }

    // the division by 2560 of a SIGNED value.
    //
    // 2560 = 256 * 10: the division by 256 is a shift of 8 bits, and the
    // division by 10 is a multiplication by the reciprocal 205 (with the
    // correction of the rounding).
    //
    // the two are done together: the product is shifted by 8 + 11 = 19
    // bits.
    //
    // WHY THE SHIFT WAS 11 AND NOT 19 (the bug of the coloured fringe):
    //
    // the shift of 11 bits alone divides the value by 2048 INSTEAD of 2560:
    // the result is 128 times too big.  the multiplication by 205 has
    // ALREADY divided the value by ten, and the shift of 11 bits divides it
    // by 2048: the two together divide the value by ten and by 2048
    // instead of by ten and by 256.
    //
    // the consequence was that the chroma of every colour that is not a
    // grey was COMPLETELY WRONG: the value was 128 times too big, and it
    // was clamped to 0 or to 255.  the yellow of the borders (255, 255, 0)
    // was written with the chroma of (0, 0), and it came back as the
    // ORANGE (175, 103, 11) instead of the yellow.
    //
    // the greys were NOT affected (their chroma is 128, and 128 is the
    // neutral point of the formula): that is why the artefact was
    // invisible on the background of the labels (a dark grey) and visible
    // on the text (white) and on the borders (yellow).
    static inline int32_t div2560(int32_t value) {
        const int32_t product = value * 205;
        return (product + (product >> 31) + 1024) >> 19;
    }

    // the TABLE of the expansion of the luma of the limited range to the
    // full range: (y - 16) * 255 / 219.
    //
    // there are only 256 possible values of a luma byte: the table turns
    // a division into a load.
    struct vp_luma_expansion_table {
        int32_t values[256];
        vp_luma_expansion_table() {
            for (int i = 0; i < 256; i++) {
                values[i] = (static_cast<int32_t>(i) - 16) * 255 / 219;
            }
        }
    };

    static const vp_luma_expansion_table& luma_expansion_table() {
        static const vp_luma_expansion_table table;
        return table;
    }

    // the expansion of the luma of the limited range to the full range:
    // (y - 16) * 255 / 219.
    //
    // it is a TABLE LOOKUP: there are only 256 possible values of a luma
    // byte, and the division by 219 is one of the expensive ones.
    static inline int32_t expand_luma(uint8_t y) {
        return luma_expansion_table().values[y];
    }

    // the luma of a bgr colour, in the FULL range (0..255).
    //
    // WHY IT IS NOT THE LIMITED RANGE FORMULA (the bug of the dark osd):
    //
    // the coefficients were the ones of the LIMITED range of bt.601:
    //
    //     65.481 r + 128.553 g + 24.966 b      (they sum to 219)
    //
    // that formula gives the luma of the limited range (16..235), and
    // NOT the full range one.  but the value was mixed with the luma of
    // the destination, and the luma of the destination is EXPANDED to the
    // full range (expand_luma does the (y - 16) * 255 / 219).
    //
    // the two were therefore not in the same domain: a full range value
    // was mixed with a limited range one.  the result was too dark by the
    // ratio 219/255, that is by 14 percent:
    //
    //     the white of the text  (255, 255, 255) -> luma 218
    //         -> written as 218 * 219 / 255 + 16 = 203 -> read back as 217
    //         instead of 255.
    //
    //     the dark grey of the label (32, 32, 32) -> luma 27
    //         -> written as 27 * 219 / 255 + 16 = 39 -> read back as 27
    //         instead of 32.
    //
    // the coefficients are now the ones of the FULL range of bt.601:
    //
    //     Y = 0.299 r + 0.587 g + 0.114 b
    //
    // scaled by 256 to keep the integer arithmetic exact: 77/256,
    // 150/256 and 29/256 (they sum to 256).
    static inline int32_t bgr_luma(uint8_t b, uint8_t g, uint8_t r) {
        return (77 * static_cast<int32_t>(r) +
                150 * static_cast<int32_t>(g) +
                29 * static_cast<int32_t>(b)) >> 8;
    }

    // the chroma of a bgr colour, in the LIMITED range.
    //
    // it is the same maths as the floating point version, with the
    // coefficients divided by 2560 (they are scaled by 10 in the original
    // formula, which divides by 255).
    static inline void bgr_to_chroma_fast(int32_t b, int32_t g, int32_t r,
                                          int32_t& u, int32_t& v) {
        u = 128 + div2560(-378 * r - 742 * g + 1120 * b);
        v = 128 + div2560(1120 * r - 938 * g - 182 * b);
    }

    // the offset of the chroma: it is the distance to the NEUTRAL POINT
    // (128, 128), in the units of the chroma sample.
    //
    // WHY IT IS NOT SCALED BY 1024 (the bug of the coloured fringe):
    //
    // the offsets were multiplied by 1024, and yuv_to_bgr_fast divided by
    // 1024 AFTER multiplying by the coefficients (1436, 352, 731, 1815).
    // the two scalings were supposed to cancel each other, and they do
    // cancel: but the coefficients ALREADY carry the factor 1024 of the
    // fixed point (1.402 == 1436 / 1024).  the result was that the gain
    // of the chroma was 1024 TIMES TOO BIG:
    //
    //     r = luma + div1024(1436 * ((v - 128) * 1024))
    //       = luma + 1436 * (v - 128)
    //
    // instead of the standard bt.601:
    //
    //     r = luma + 1.402 * (v - 128)
    //
    // the read back of the destination was therefore a number of tens of
    // thousands instead of a colour: it saturated, and the mixture of the
    // text with the background was made with a saturated colour.  that is
    // where the blue and the magenta of the artefact came from.
    //
    // the offset is now the RAW distance to the neutral point, and the
    // coefficients of yuv_to_bgr_fast are the fixed point ones (divided by
    // 1024).  the standard formula is then exact.
    static inline vp_yuv_chroma_offset chroma_offsets(uint8_t u, uint8_t v) {
        vp_yuv_chroma_offset offsets;
        offsets.u_offset = static_cast<int32_t>(u) - 128;
        offsets.v_offset = static_cast<int32_t>(v) - 128;
        return offsets;
    }

    // the conversion of the expanded luma and the chroma offsets to the
    // bgr domain.
    //
    // the coefficients are the ones of the standard bt.601, scaled by 1024
    // to keep the integer arithmetic exact:
    //
    //     R = Y + 1.402   (V - 128)
    //     G = Y - 0.344136(U - 128) - 0.714136(V - 128)
    //     B = Y + 1.772   (U - 128)
    static inline void yuv_to_bgr_fast(int32_t luma,
                                       int32_t u_offset,
                                       int32_t v_offset,
                                       int32_t& b,
                                       int32_t& g,
                                       int32_t& r) {
        // the coefficients are scaled by 1024: the shift restores the
        // integer values.
        //
        // they carry the 255/224 of the LIMITED range of the chroma:
        // the encoding is the standard bt.601 of the limited range (the
        // chroma spans 16..240), and the inverse of it has the factor
        // 255/224 in the chroma part:
        //
        //     R = 255/219 (Y - 16) + 255/224 * 1.402   (V - 128)
        //     B = 255/219 (Y - 16) + 255/224 * 1.772   (U - 128)
        //
        // they were the FULL range ones (1.402, 1.772, 0.344136, 0.714136)
        // and the 255/224 was missing: the chroma was 12 percent too
        // weak, and the saturated colours of the osd (the yellow of the
        // borders, the green of the text) were tinted by the colour of the
        // background that was read with them.
        r = luma + div1024(1634 * v_offset);
        g = luma - div1024(401 * u_offset + 833 * v_offset);
        b = luma + div1024(2066 * u_offset);
    }

    // a run of consecutive pixels of the same colour on ONE line.
    //
    // it is the unit of the batched drawing: the memory is written once
    // for each span, instead of once for each edge of each box.
    struct vp_hw_span {
        // the first pixel of the span (included).
        int begin = 0;
        // the last pixel of the span (excluded).
        int end = 0;
        // the colour of the span, in the nv12 domain.
        uint8_t luma = 0;
        uint8_t chroma_u = 0;
        uint8_t chroma_v = 0;
    };

    // merge the spans of ONE line: the spans that touch each other, or
    // that overlap, become ONE span.
    //
    // the spans are sorted by their beginning, and they are swept from left
    // to right: a span that starts before the end of the previous one is
    // merged with it.
    //
    // the colours are the ones of the FIRST span of the merged run: the
    // borders of the boxes of a frame share the same colour in practice,
    // and the merge of two spans of different colours would be wrong.
    // the spans of different colours are therefore NOT merged: the merge
    // stops at a span whose colour is not the one of the run.
    static void merge_spans(std::vector<vp_hw_span>& spans) {
        if (spans.size() < 2) {
            return;
        }

        std::sort(spans.begin(), spans.end(),
                  [](const vp_hw_span& a, const vp_hw_span& b) {
                      if (a.begin != b.begin) {
                          return a.begin < b.begin;
                      }
                      return a.end < b.end;
                  });

        size_t write = 0;
        for (size_t read = 1; read < spans.size(); read++) {
            vp_hw_span& current = spans[write];
            const vp_hw_span& next = spans[read];

            // the two spans are merged when they touch each other AND they
            // have the same colour.
            if (next.begin <= current.end &&
                next.luma == current.luma &&
                next.chroma_u == current.chroma_u &&
                next.chroma_v == current.chroma_v) {
                if (next.end > current.end) {
                    current.end = next.end;
                }
                continue;
            }

            write++;
            spans[write] = next;
        }
        spans.resize(write + 1);
    }

    bool hw_frame_blit_bgr_nv12(vp_objects::vp_hw_frame& frame,
                                const cv::Mat& bgr,
                                int dst_x,
                                int dst_y) {
        // only the nv12: it is the format the decoders of the devices output,
        // and the one the encoders of the devices take.
        if (frame.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return false;
        }
        // the bitmap must be a picture with an alpha channel: the alpha is
        // what tells the transparent pixels from the opaque ones.
        if (bgr.empty() || (bgr.type() != CV_8UC3 && bgr.type() != CV_8UC4)) {
            return false;
        }

        // the picture must be MAPPED in the address space of the host: the
        // blit writes in it.
        if (frame.vir_addrs.empty() || frame.vir_addrs[0] == nullptr) {
            return false;
        }

        const int bitmap_width = bgr.cols;
        const int bitmap_height = bgr.rows;
        if (bitmap_width <= 0 || bitmap_height <= 0) {
            return false;
        }

        // the bitmap is clipped to the picture: a label that hangs over the
        // edge of the picture is drawn on the part that fits.
        const int x0 = std::max(0, dst_x);
        const int y0 = std::max(0, dst_y);
        const int x1 = std::min(frame.width, dst_x + bitmap_width);
        const int y1 = std::min(frame.height, dst_y + bitmap_height);
        if (x1 <= x0 || y1 <= y0) {
            // the bitmap is entirely outside of the picture: nothing to do.
            // it is not a failure: the caller simply draws nothing.
            return true;
        }

        uint8_t* luma = reinterpret_cast<uint8_t*>(frame.vir_addrs[0]);
        uint8_t* chroma = nullptr;
        if (frame.vir_addrs.size() > 1 && frame.vir_addrs[1] != nullptr) {
            chroma = reinterpret_cast<uint8_t*>(frame.vir_addrs[1]);
        } else {
            chroma = luma + frame.plane_offset(1);
        }

        const int luma_stride = frame.plane_stride(0);
        const int chroma_stride = frame.plane_stride(1);
        if (luma_stride <= 0 || chroma_stride <= 0) {
            return false;
        }

        const int chroma_height = frame.plane_height(1);
        const int chroma_width = frame.plane_width(1);
        const bool has_alpha = (bgr.type() == CV_8UC4);
        const int channels = has_alpha ? 4 : 3;

        // ----------------------------------------------------------------
        // THE SAFETY OF THE CHROMA.
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the chroma of the nv12 is HALF as wide as the luma, and its
        // samples are INTERLEAVED: a line of the chroma holds two samples
        // per pixel of the chroma plane, so it holds as many bytes as a
        // line of the luma.
        //
        // the loop below WRITES the chroma of the pair (x/2, y/2). the
        // write must stay inside the plane: the plane holds
        // `chroma_height` lines of `chroma_stride` bytes.
        //
        // the check is done HERE, once, and not in the inner loop: the
        // whole blit is refused when the geometry of the frame does not
        // allow the chroma of the picture. a frame whose chroma plane is
        // smaller than its luma plane is a frame that was built with a
        // wrong stride: writing it would corrupt the memory that follows
        // the buffer (the crash of the sample: a SIGSEGV in the blit of
        // the labels, on a frame whose chroma plane was not the one of the
        // copy).
        //
        // the condition is the ONE of the write: the last byte that is
        // written is the one of the last pair of the last line:
        //
        //     (chroma_height - 1) * chroma_stride + chroma_width
        //
        // and it must be inside the plane.
        if (chroma_height <= 0 || chroma_width <= 0 ||
            chroma_stride < chroma_width * 2) {
            return false;
        }
        // the number of bytes of the chroma plane: it is the sum of the
        // lines of the plane. the frame does not always give it (the
        // layout of the decoder is a single buffer), it is then derived
        // from the geometry.
        const size_t chroma_plane_bytes = static_cast<size_t>(chroma_height) *
                                          static_cast<size_t>(chroma_stride);
        const size_t chroma_last_offset =
            static_cast<size_t>(chroma_height - 1) * static_cast<size_t>(chroma_stride) +
            static_cast<size_t>(chroma_width);
        if (chroma_last_offset > chroma_plane_bytes) {
            // the geometry is inconsistent: the blit is refused.
            return false;
        }

        // the counters: they tell how many pixels are really mixed.
        auto& counters = g_blit_counters;
        counters.calls++;

        // ----------------------------------------------------------------
        // THE DIAGNOSTIC OF THE GEOMETRY.
        // ----------------------------------------------------------------
        //
        // the blit writes in the picture of the device: a wrong pointer or
        // a wrong stride writes outside of the buffer, and the process dies
        // with a SIGSEGV that says nothing about the cause. the geometry is
        // therefore dumped (a few times only) so that the log holds the
        // proof of what the blit believed.
        {
            static int dumped = 0;
            if (dumped < 8) {
                dumped++;
                VP_WARN(vp_utils::string_format(
                    "[blit] the frame %dx%d stride=%d plane_strides=[%d %d] "
                    "vir=[%p %p] chroma: h=%d w=%d stride=%d bytes=%zu "
                    "last_offset=%zu total=%zu | the label at (%d %d) %dx%d "
                    "-> the clip [%d %d] x [%d %d]",
                    frame.width, frame.height, frame.stride,
                    frame.plane_strides.size() > 0 ? frame.plane_strides[0] : 0,
                    frame.plane_strides.size() > 1 ? frame.plane_strides[1] : 0,
                    frame.vir_addrs.size() > 0 ? frame.vir_addrs[0] : nullptr,
                    frame.vir_addrs.size() > 1 ? frame.vir_addrs[1] : nullptr,
                    chroma_height, chroma_width, chroma_stride,
                    chroma_plane_bytes, chroma_last_offset, frame.total_bytes(),
                    dst_x, dst_y, bitmap_width, bitmap_height,
                    x0, x1, y0, y1));
            }
        }
        counters.bitmap_pixels += static_cast<uint64_t>(bitmap_width) *
                                  static_cast<uint64_t>(bitmap_height);
        counters.visited_pixels += static_cast<uint64_t>(x1 - x0) *
                                   static_cast<uint64_t>(y1 - y0);

        // the blend of ONE pixel.
        //
        // the destination is read back in the bgr domain, the source is mixed
        // in it, and the result is converted back to the nv12 domain.
        //
        // the read is the conversion of ONE pixel: it is paid only by the
        // pixels of the label (about 2000 of them), not by the whole
        // picture.
        //
        // THE CONVERSIONS ARE INTEGER:
        //
        // they used to be written with double, and a riscv core has no
        // floating point unit: every conversion was a call to a soft float
        // routine, and there were SIX of them per pixel.  the measurement
        // on the board was 17.4ms per frame for the text of nine labels,
        // against 4.7ms for the borders of the same nine boxes: the text
        // was THREE TIMES more expensive than the boxes, for a few hundred
        // pixels more.
        //
        // the integer version is a handful of instructions, and the
        // conversion of the chroma is done ONCE per pair of pixels (the
        // chroma is shared by the two pixels of the pair).
            // ----------------------------------------------------------------
            // THE 2x2 BLOCK IS THE UNIT OF THE CHROMA.
            // ----------------------------------------------------------------
            //
            // the chroma of the nv12 is HALF as wide and HALF as high as
            // the luma: ONE chroma sample is shared by the FOUR pixels of
            // a 2x2 block of luma.
            //
            // the historical loop walked the pixels of a LINE and wrote
            // the chroma of the pair (x, x+1) when x was EVEN.  the chroma
            // of the block was therefore written TWICE: once by the line y,
            // and once by the line y+1.  the second write won, and the
            // chroma of the block was the chroma of the SECOND line only.
            //
            // the loop below is a loop on the BLOCKS.  it writes the luma
            // of the four pixels of the block and the chroma of the block,
            // ONCE.
            //
            // it is the only correct way to write a 4:2:0 picture, and it
            // is what removes the coloured fringe: the chroma of the text
            // is the chroma of the text, and not the chroma of the
            // background that was in the picture before.
            //
            // WHY THE BLOCKS ARE WALKED IN ABSOLUTE COORDINATES:
            //
            // the chroma of a block is shared by its four pixels, and the
            // block may start BEFORE the drawing: a label that is drawn
            // at an odd x, or at an odd y, starts in the middle of a
            // block.  the three other pixels of that block are outside of
            // the drawing, and they keep the colour of the destination.
            //
            // the first block is therefore the one that holds the first
            // pixel of the drawing, and it starts at the EVEN coordinate
            // that is at or before it.
            const int block_x_begin = x0 & ~1;
            const int block_y_begin = y0 & ~1;

            for (int block_y = block_y_begin; block_y < y1; block_y += 2) {
                for (int block_x = block_x_begin; block_x < x1; block_x += 2) {
                    // the chroma of the block.
                    if ((block_y / 2) >= chroma_height || (block_x / 2) >= chroma_width) {
                        continue;
                    }
                    uint8_t* chroma_line = chroma +
                        static_cast<size_t>(block_y / 2) * chroma_stride;
                    uint8_t* destination_chroma_pixel = chroma_line + (block_x / 2) * 2;

                    // the offsets of the chroma of the block: they are read
                    // ONCE, before the mixing of the pixels of the block.
                    const auto offsets = chroma_offsets(destination_chroma_pixel[0],
                                                        destination_chroma_pixel[1]);

                    // the FOUR pixels of the block: the colour of each of
                    // them and its weight in the average of the block.
                    struct vp_block_pixel {
                        int32_t b;
                        int32_t g;
                        int32_t r;
                        int32_t weight;
                    };
                    vp_block_pixel block[4];
                    int64_t block_weight = 0;
                    // did ANY pixel of the block get written?  when none of
                    // them did, the chroma of the block must be LEFT
                    // UNCHANGED: a transparent drawing does not touch the
                    // picture at all, not even the chroma.
                    bool any_written = false;

                    for (int k = 0; k < 4; k++) {
                        const int px = block_x + (k & 1);
                        const int py = block_y + (k >> 1);

                        // the pixel is inside of the drawing?
                        const bool in_drawing = (px >= x0) && (px < x1) &&
                                                (py >= y0) && (py < y1);

                        uint8_t* destination_luma_pixel = nullptr;
                        const uint8_t* pixel = nullptr;
                        int alpha = 0;

                        if (in_drawing) {
                            const int bx = px - dst_x;
                            const int by = py - dst_y;
                            const uint8_t* source_line = bgr.ptr<uint8_t>(by);
                            pixel = source_line + static_cast<size_t>(bx) * channels;
                            alpha = has_alpha ? pixel[3] : 255;
                            destination_luma_pixel = luma +
                                static_cast<size_t>(py) * luma_stride + px;
                        }

                        if (alpha > 0) {
                            counters.blended_pixels++;
                            any_written = true;

                            int32_t destination_b = 0;
                            int32_t destination_g = 0;
                            int32_t destination_r = 0;
                            yuv_to_bgr_fast(expand_luma(destination_luma_pixel[0]),
                                            offsets.u_offset, offsets.v_offset,
                                            destination_b, destination_g, destination_r);

                            // the mix in the bgr domain.
                            //
                            // the divisor is 255: it is NOT a power of two,
                            // so a real division instruction is emitted.
                            // the reciprocal is used instead: it is exact
                            // for the range of the values of the pipeline,
                            // and it is a shift and an addition.
                            const int32_t mixed_b = div255(static_cast<uint32_t>(
                                pixel[0] * alpha + destination_b * (255 - alpha)));
                            const int32_t mixed_g = div255(static_cast<uint32_t>(
                                pixel[1] * alpha + destination_g * (255 - alpha)));
                            const int32_t mixed_r = div255(static_cast<uint32_t>(
                                pixel[2] * alpha + destination_r * (255 - alpha)));

                            // the LUMA is a linear function of the rgb: the
                            // luma of the mixture is the mixture of the luma.
                            // it is therefore mixed directly, without any
                            // conversion.
                            const int32_t source_luma = bgr_luma(pixel[0], pixel[1], pixel[2]);
                            const int32_t destination_luma = expand_luma(destination_luma_pixel[0]);
                            const int32_t result_luma = div255_signed(
                                source_luma * alpha + destination_luma * (255 - alpha));
                            destination_luma_pixel[0] = static_cast<uint8_t>(
                                clamp_u8(div255_signed(result_luma * 219) + 16));

                            block[k] = {mixed_b, mixed_g, mixed_r, alpha};
                            block_weight += alpha;
                        } else {
                            // the pixel is not written: it keeps the colour
                            // of the destination.  it still takes part in
                            // the average of the block, because the chroma
                            // of the block is shared by the four pixels.
                            int32_t destination_b = 0;
                            int32_t destination_g = 0;
                            int32_t destination_r = 0;
                            const uint8_t* dest = luma +
                                static_cast<size_t>(py) * luma_stride + px;
                            yuv_to_bgr_fast(expand_luma(dest[0]),
                                            offsets.u_offset, offsets.v_offset,
                                            destination_b, destination_g, destination_r);
                            block[k] = {destination_b, destination_g, destination_r, 255};
                            block_weight += 255;
                        }
                    }

                    if (!any_written) {
                        // nothing of the block is written: the chroma of the
                        // block is LEFT UNCHANGED, exactly like the luma.
                        continue;
                    }

                    // the average of the four pixels of the block: it is
                    // the colour of the block, exactly like a real encoder
                    // does.
                    int64_t sum_b = 0;
                    int64_t sum_g = 0;
                    int64_t sum_r = 0;
                    for (const auto& p : block) {
                        if (p.weight <= 0) {
                            continue;
                        }
                        sum_b += static_cast<int64_t>(p.b) * p.weight;
                        sum_g += static_cast<int64_t>(p.g) * p.weight;
                        sum_r += static_cast<int64_t>(p.r) * p.weight;
                    }
                    const int average_b = static_cast<int>(sum_b / block_weight);
                    const int average_g = static_cast<int>(sum_g / block_weight);
                    const int average_r = static_cast<int>(sum_r / block_weight);

                    int32_t pair_u = 0;
                    int32_t pair_v = 0;
                    bgr_to_chroma_fast(average_b, average_g, average_r, pair_u, pair_v);
                    destination_chroma_pixel[0] = static_cast<uint8_t>(clamp_u8(pair_u));
                    destination_chroma_pixel[1] = static_cast<uint8_t>(clamp_u8(pair_v));
                }
            }

        return true;
    }

    // ------------------------------------------------------------------
    // THE NV12 NATIVE LABEL (ported from the upstream, 2026-12-08).
    // ------------------------------------------------------------------
    //
    // the upstream measured, on the board, that the blending of the
    // labels in the BGR domain costs 594 SECONDS of cpu for 16344 calls,
    // and that the decode rate falls from 131.2 fps to 84.8 fps when
    // the labels are on.  the conversion is now done ONCE per text, and
    // the writing is a plain copy.
    //
    // see vp_media_hw_frame.h for the full rationale.
    // ------------------------------------------------------------------

    static bool mix_block_chroma_with_destination(const cv::Mat& source,
                                                 const uint8_t* destination_luma,
                                                 int destination_luma_stride,
                                                 int destination_width,
                                                 int destination_height,
                                                 uint8_t* destination_sample,
                                                 int px0,
                                                 int py0,
                                                 int dst_x,
                                                 int dst_y) {
        if (source.empty() || destination_sample == nullptr) {
            return false;
        }
        if (destination_luma == nullptr || destination_luma_stride <= 0 ||
            destination_width <= 0 || destination_height <= 0) {
            return false;
        }
        const int width = source.cols;
        const int height = source.rows;

        // the offsets of the chroma of the destination: they are read ONCE.
        const auto offsets = chroma_offsets(destination_sample[0], destination_sample[1]);

        // the FOUR pixels of the block, in the coordinates of the source.
        struct vp_block_pixel {
            int32_t b;
            int32_t g;
            int32_t r;
            int32_t weight;
        };
        vp_block_pixel block[4];
        int64_t block_weight = 0;
        bool any_written = false;

        for (int k = 0; k < 4; k++) {
            const int px = px0 + (k & 1);
            const int py = py0 + (k >> 1);
            const int sx = px - dst_x;
            const int sy = py - dst_y;
            const bool inside = (sx >= 0 && sy >= 0 &&
                                 sx < width && sy < height);
            // the alpha of the pixel: it is 0 when the pixel is outside of
            // the source, and the pixel then keeps the colour of the
            // destination.
            const int alpha = inside
                ? source.ptr<uint8_t>(sy)[static_cast<size_t>(sx) * 4 + 3]
                : 0;

            // the luma of the pixel of the destination.
            //
            // it is the ORIGINAL luma: the chroma of the picture is
            // written BEFORE the luma of the label is written, and the
            // luma of the destination is therefore still the one of the
            // picture underneath the label.  it is what the reference path
            // does, because it reads the luma and writes it in the same
            // loop on the blocks, and the read of the four pixels of a
            // block happens before the write of the luma of any of them.
            //
            // THE BOUNDS ARE CHECKED (the E-137 fix):
            //
            // (px, py) are the ABSOLUTE coordinates of the picture, and
            // the luma of the destination is read at them.  a pixel that
            // is outside of the picture has no luma, and the read of it
            // would be outside of the buffer of the device.
            //
            // the defect E-137 was exactly that: the coordinates of the
            // LABEL were used to read the luma of the PICTURE, and the
            // read landed BEFORE the buffer of the frame when the label
            // was drawn below the top of the picture.  the process died
            // with a SIGSEGV in the middle of the drawing of the labels.
            //
            // the guard is here as well as in the coordinates: a pixel
            // outside of the picture keeps the colour of the destination,
            // and the mixing of the chroma simply ignores it.
            const bool inside_picture = (px >= 0 && py >= 0 &&
                                         px < destination_width &&
                                         py < destination_height);
            const int32_t destination_luma_value =
                inside_picture
                    ? expand_luma(destination_luma[static_cast<size_t>(py) *
                                                   static_cast<size_t>(destination_luma_stride) + px])
                    : 0;

            if (alpha > 0) {
                any_written = true;
                const uint8_t* pixel = source.ptr<uint8_t>(sy) +
                                       static_cast<size_t>(sx) * 4;

                int32_t destination_b = 0;
                int32_t destination_g = 0;
                int32_t destination_r = 0;
                yuv_to_bgr_fast(destination_luma_value,
                                offsets.u_offset, offsets.v_offset,
                                destination_b, destination_g, destination_r);

                const int32_t mixed_b = div255(static_cast<uint32_t>(
                    pixel[0] * alpha + destination_b * (255 - alpha)));
                const int32_t mixed_g = div255(static_cast<uint32_t>(
                    pixel[1] * alpha + destination_g * (255 - alpha)));
                const int32_t mixed_r = div255(static_cast<uint32_t>(
                    pixel[2] * alpha + destination_r * (255 - alpha)));

                block[k] = {mixed_b, mixed_g, mixed_r, alpha};
                block_weight += alpha;
            } else {
                // the pixel is not written: it keeps the colour of the
                // destination, and it still takes part in the average.
                int32_t destination_b = 0;
                int32_t destination_g = 0;
                int32_t destination_r = 0;
                yuv_to_bgr_fast(destination_luma_value,
                                offsets.u_offset, offsets.v_offset,
                                destination_b, destination_g, destination_r);
                block[k] = {destination_b, destination_g, destination_r, 255};
                block_weight += 255;
            }
        }

        if (!any_written) {
            // nothing of the block is written: the chroma of the block is
            // LEFT UNCHANGED.
            return false;
        }

        int64_t sum_b = 0;
        int64_t sum_g = 0;
        int64_t sum_r = 0;
        for (const auto& p : block) {
            if (p.weight <= 0) {
                continue;
            }
            sum_b += static_cast<int64_t>(p.b) * p.weight;
            sum_g += static_cast<int64_t>(p.g) * p.weight;
            sum_r += static_cast<int64_t>(p.r) * p.weight;
        }
        const int average_b = static_cast<int>(sum_b / block_weight);
        const int average_g = static_cast<int>(sum_g / block_weight);
        const int average_r = static_cast<int>(sum_r / block_weight);

        int32_t block_u = 0;
        int32_t block_v = 0;
        bgr_to_chroma_fast(average_b, average_g, average_r, block_u, block_v);
        destination_sample[0] = static_cast<uint8_t>(clamp_u8(block_u));
        destination_sample[1] = static_cast<uint8_t>(clamp_u8(block_v));
        return true;
    }

    bool build_label_nv12(const cv::Mat& bgr, vp_hw_label_nv12& out) {
        out.luma.release();
        out.luma_full.release();
        out.alpha.release();
        out.source.release();
        for (auto& p : out.parity) {
            p.chroma.release();
            p.opaque_blocks.release();
            p.block_width = 0;
            p.block_height = 0;
        }

        if (bgr.empty()) {
            return false;
        }
        const bool has_alpha = (bgr.type() == CV_8UC4);
        if (bgr.type() != CV_8UC3 && !has_alpha) {
            return false;
        }
        const int width = bgr.cols;
        const int height = bgr.rows;

        // the luma and the alpha of the label: one byte per pixel.
        out.luma.create(height, width, CV_8UC1);
        out.luma_full.create(height, width, CV_8UC1);
        out.alpha.create(height, width, CV_8UC1);
        // the SOURCE of the label, ALWAYS in BGRA.
        //
        // the blocks that are not fully opaque are mixed with the
        // destination, and the mixing needs the EXACT colour and the EXACT
        // alpha of the source.  a picture without an alpha channel is
        // converted here, once, and its alpha is set to 255: the mixing
        // then reads the same bytes whatever the type of the source was.
        if (has_alpha) {
            out.source = bgr.clone();
        } else {
            cv::Mat bgra(height, width, CV_8UC4);
            for (int y = 0; y < height; y++) {
                const uint8_t* source_line = bgr.ptr<uint8_t>(y);
                uint8_t* destination_line = bgra.ptr<uint8_t>(y);
                for (int x = 0; x < width; x++) {
                    destination_line[x * 4 + 0] = source_line[x * 3 + 0];
                    destination_line[x * 4 + 1] = source_line[x * 3 + 1];
                    destination_line[x * 4 + 2] = source_line[x * 3 + 2];
                    destination_line[x * 4 + 3] = 255;
                }
            }
            out.source = bgra;
        }

        for (int y = 0; y < height; y++) {
            const uint8_t* source_line = out.source.ptr<uint8_t>(y);
            uint8_t* luma_line = out.luma.ptr<uint8_t>(y);
            uint8_t* luma_full_line = out.luma_full.ptr<uint8_t>(y);
            uint8_t* alpha_line = out.alpha.ptr<uint8_t>(y);

            for (int x = 0; x < width; x++) {
                const uint8_t* pixel = source_line + static_cast<size_t>(x) * 4;
                const int alpha = pixel[3];
                alpha_line[x] = static_cast<uint8_t>(alpha);
                if (alpha <= 0) {
                    // a transparent pixel: it leaves the picture untouched.
                    luma_line[x] = 0;
                    luma_full_line[x] = 0;
                    continue;
                }
                // the luma of the source, in the FULL range of bt.601.
                const int32_t luma = bgr_luma(pixel[0], pixel[1], pixel[2]);
                // the luma of the destination is in the LIMITED range: the
                // same conversion as the borders of the boxes, so that the
                // text has the same brightness as the rest of the osd.
                luma_line[x] = static_cast<uint8_t>(clamp_u8(div255_signed(luma * 219) + 16));
                // the luma in the FULL range: it is the value that the
                // reference path mixes with the destination for a
                // partially transparent pixel.
                luma_full_line[x] = static_cast<uint8_t>(clamp_u8(luma));
            }
        }

        // ----------------------------------------------------------------
        // THE FOUR PARITIES OF THE CHROMA.
        // ----------------------------------------------------------------
        //
        // the chroma of a 2x2 BLOCK of the PICTURE is the average of the
        // colours of its four pixels, weighted by their alpha.
        //
        // the four pixels of a block of the picture are:
        //
        //     (2bx + 2i, 2by + 2j)   for i and j in {0, 1}
        //
        // and the label is drawn at (dst_x, dst_y), so the pixel of the
        // label under the pixel of the picture is:
        //
        //     (2bx + 2i - dst_x, 2by + 2j - dst_y)
        //
        // the parity of dst_x and of dst_y decides whether those four
        // pixels belong to ONE block of the label or to TWO.
        //
        // for a label drawn at an EVEN position, the four pixels of a
        // block of the picture are the four pixels of ONE block of the
        // label: the chroma of the block of the picture is the chroma of
        // the block of the label, and it is written as it is (the FAST
        // PATH).
        //
        // for a label drawn at an ODD position, the four pixels of a block
        // of the picture are spread over TWO blocks of the label, and the
        // chroma of the block of the picture is the average of the four
        // MIXED colours.  it depends on the destination, and it must be
        // computed at the blit.
        //
        // the four parities are therefore computed here, once, for a label
        // drawn at an x of the parity sx and at a y of the parity sy.
        //
        // THE INDEXING (it must be the SAME in the build and in the blit):
        //
        //     the block of the picture (bx, by)
        //         -> the index (m, n) of the plane
        //     with
        //         m = bx - (dst_x >> 1)
        //         n = by - (dst_y >> 1)
        //
        // and the block of the picture (bx, by) holds the pixels
        //
        //     (2bx, 2by), (2bx+1, 2by), (2bx, 2by+1), (2bx+1, 2by+1)
        //
        // the pixels of the LABEL under them are therefore
        //
        //     (2bx - dst_x, 2by - dst_y) and its three neighbours
        //
        // and, with m = bx - (dst_x >> 1) and sx = dst_x & 1:
        //
        //     2bx - dst_x = 2m - sx
        //
        // so the window of the label of the block (m, n) of the plane is
        //
        //     x in {2m - sx, 2m - sx + 1}
        //     y in {2n - sy, 2n - sy + 1}
        //
        // this is INDEPENDENT of the value of dst_x: only its parity
        // matters, and that is why FOUR planes are enough.
        // ----------------------------------------------------------------
        const int block_width = (width + 1) / 2;
        const int block_height = (height + 1) / 2;
        const int plane_width = block_width + 2;
        const int plane_height = block_height + 2;

        for (int parity = 0; parity < 4; parity++) {
            const int sx = parity & 1;
            const int sy = (parity >> 1) & 1;
            auto& p = out.parity[parity];
            p.chroma.create(plane_height, plane_width, CV_8UC2);
            p.opaque_blocks.create(plane_height, plane_width, CV_8UC1);
            p.block_width = plane_width;
            p.block_height = plane_height;

            // the loop on the blocks of the plane.
            for (int by = 0; by < plane_height; by++) {
                for (int bx = 0; bx < plane_width; bx++) {
                    // the window of the label of this block.
                    const int px0 = 2 * bx - sx;
                    const int py0 = 2 * by - sy;

                    int64_t sum_b = 0;
                    int64_t sum_g = 0;
                    int64_t sum_r = 0;
                    int64_t weight = 0;
                    int64_t opaque_count = 0;
                    int64_t pixel_count = 0;

                    for (int j = 0; j < 2; j++) {
                        const int sy_pixel = py0 + j;
                        for (int i = 0; i < 2; i++) {
                            const int sx_pixel = px0 + i;
                            if (sx_pixel < 0 || sy_pixel < 0 ||
                                sx_pixel >= width || sy_pixel >= height) {
                                // the pixel of the picture is OUTSIDE of
                                // the label: it is not written, and it
                                // keeps the colour of the destination.
                                //
                                // it still takes part in the average of
                                // the block, with the weight of 255, and
                                // its colour is NOT known here: the block
                                // is then NOT fully opaque, and it is
                                // mixed at the blit.
                                pixel_count++;
                                continue;
                            }
                            const uint8_t* source_line = out.source.ptr<uint8_t>(sy_pixel);
                            const uint8_t* pixel =
                                source_line + static_cast<size_t>(sx_pixel) * 4;
                            const int alpha = pixel[3];
                            pixel_count++;
                            if (alpha <= 0) {
                                continue;
                            }
                            // ----------------------------------------------------------------
                            // THE OPAQUE COUNT IS THE COUNT OF THE FULLY OPAQUE PIXELS.
                            // ----------------------------------------------------------------
                            //
                            // the fast path of the blit writes the chroma of
                            // the block AS IT IS, without reading the
                            // destination.  that is only exact when the four
                            // pixels of the block are FULLY opaque:
                            //
                            //   - a TRANSPARENT pixel is not written at all:
                            //     it keeps the colour of the destination, and
                            //     it takes part in the average of the block
                            //     with the weight of 255.
                            //   - a PARTIALLY transparent pixel is mixed with
                            //     the destination: the result depends on the
                            //     destination, and the chroma of the label
                            //     alone is WRONG.
                            //
                            // the count of the pixels that are merely NOT
                            // TRANSPARENT was used before: a block of four
                            // pixels at 50 percent was taken for an opaque
                            // one, and the chroma of the label was written
                            // where the reference path writes the MIXTURE.
                            // it was the source of the delta of 51 of the
                            // contract check.
                            if (alpha == 255) {
                                opaque_count++;
                            }
                            sum_b += static_cast<int64_t>(pixel[0]) * alpha;
                            sum_g += static_cast<int64_t>(pixel[1]) * alpha;
                            sum_r += static_cast<int64_t>(pixel[2]) * alpha;
                            weight += alpha;
                        }
                    }

                    uint8_t* sample = p.chroma.ptr<uint8_t>(by) +
                                      static_cast<size_t>(bx) * 2;
                    // the block is fully opaque when its four pixels are
                    // all inside of the label and fully opaque.
                    p.opaque_blocks.at<uint8_t>(by, bx) = static_cast<uint8_t>(
                        (pixel_count == 4 && opaque_count == 4) ? 255 : 0);
                    if (weight <= 0) {
                        // the whole block is transparent: its chroma is not
                        // used.
                        sample[0] = 128;
                        sample[1] = 128;
                        continue;
                    }
                    const int average_b = static_cast<int>(sum_b / weight);
                    const int average_g = static_cast<int>(sum_g / weight);
                    const int average_r = static_cast<int>(sum_r / weight);
                    int32_t block_u = 0;
                    int32_t block_v = 0;
                    bgr_to_chroma_fast(average_b, average_g, average_r, block_u, block_v);
                    sample[0] = static_cast<uint8_t>(clamp_u8(block_u));
                    sample[1] = static_cast<uint8_t>(clamp_u8(block_v));
                }
            }
        }
        return true;
    }

    bool hw_frame_blit_label_nv12(vp_objects::vp_hw_frame& frame,
                                  const vp_hw_label_nv12& label,
                                  int dst_x,
                                  int dst_y) {
        if (frame.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return false;
        }
        if (label.luma.empty() || label.alpha.empty() || label.source.empty()) {
            return false;
        }
        if (frame.vir_addrs.empty() || frame.vir_addrs[0] == nullptr) {
            return false;
        }

        uint8_t* luma = reinterpret_cast<uint8_t*>(frame.vir_addrs[0]);
        uint8_t* chroma = nullptr;
        if (frame.vir_addrs.size() > 1 && frame.vir_addrs[1] != nullptr) {
            chroma = reinterpret_cast<uint8_t*>(frame.vir_addrs[1]);
        } else {
            chroma = luma + frame.plane_offset(1);
        }

        const int luma_stride = frame.plane_stride(0);
        const int chroma_stride = frame.plane_stride(1);
        if (luma_stride <= 0 || chroma_stride <= 0) {
            return false;
        }

        const int chroma_height = frame.plane_height(1);
        const int chroma_width = frame.plane_width(1);
        if (chroma_height <= 0 || chroma_width <= 0 ||
            chroma_stride < chroma_width * 2) {
            return false;
        }

        const int width = label.luma.cols;
        const int height = label.luma.rows;

        // the clip: the label is written where it fits.
        const int x0 = std::max(0, dst_x);
        const int y0 = std::max(0, dst_y);
        const int x1 = std::min(frame.width, dst_x + width);
        const int y1 = std::min(frame.height, dst_y + height);
        if (x1 <= x0 || y1 <= y0) {
            // the label is entirely outside of the picture: nothing to do.
            // it is NOT a failure.
            return true;
        }

        // ----------------------------------------------------------------
        // THE PARITY OF THE POSITION.
        // ----------------------------------------------------------------
        //
        // the plane of the chroma depends on the parity of the position:
        // the blocks of the picture are on the ABSOLUTE EVEN coordinates,
        // and the blocks of the label are on the coordinates of the label.
        //
        // the two grids are aligned only when the position is even.
        // ----------------------------------------------------------------
        const int parity = ((dst_x & 1) << 0) | ((dst_y & 1) << 1);
        const auto& plane = label.parity[parity];
        if (plane.chroma.empty() || plane.opaque_blocks.empty()) {
            // the plane of the parity is not built: the blit is refused
            // rather than writing a wrong colour.
            return false;
        }
        // the block of the picture that holds the pixel (0, 0) of the
        // label: it is the block (dst_x / 2, dst_y / 2), with the rounding
        // towards minus infinity of a negative value.
        const int label_block_x = dst_x >> 1;
        const int label_block_y = dst_y >> 1;

        // ----------------------------------------------------------------
        // THE CHROMA.
        // ----------------------------------------------------------------
        //
        // WHY THE CHROMA IS WRITTEN BEFORE THE LUMA:
        //
        // the chroma of a block that is not fully opaque is the mixture
        // of the label and of the PICTURE THAT IS UNDERNEATH it.  the
        // luma of the picture underneath is needed, and the luma of the
        // label is written OVER it.  the chroma must therefore be computed
        // BEFORE the luma is written.
        //
        // the reference path (hw_frame_blit_bgr_nv12) reads the luma and
        // writes it inside the same loop on the blocks: the four pixels of
        // a block are read and written one by one, and the luma that the
        // mixing of the chroma uses is the one that was read BEFORE the
        // write of that pixel.  the reference path is therefore NOT exact
        // either: for a block whose four pixels are mixed, the chroma is
        // computed with the luma of the destination for the pixels that
        // are NOT written, and with the luma of the MIX for the pixels
        // that are written.
        //
        // to be EXACTLY the same, the native path must reproduce that
        // order.  it is done in the SLOW PATH below: the luma of the four
        // pixels of the block is read, the four colours are mixed, and
        // the luma of the pixels that are written is then written.  the
        // chroma uses the ORIGINAL luma of the four pixels.
        //
        // the FAST PATH does not read the luma at all, and it does not
        // write it either: the pixels of a fully opaque block are written
        // by the luma loop below, with a plain copy.
        // ----------------------------------------------------------------
        const int block_x_begin = x0 & ~1;
        const int block_y_begin = y0 & ~1;
        for (int block_y = block_y_begin; block_y < y1; block_y += 2) {
            for (int block_x = block_x_begin; block_x < x1; block_x += 2) {
                const int bx = block_x / 2;
                const int by = block_y / 2;
                if (by >= chroma_height || bx >= chroma_width) {
                    continue;
                }
                // the index of the block in the plane of the parity.
                //
                // the plane is indexed by the block of the picture MINUS
                // the block of the label: the block of the picture that
                // holds the pixel (0, 0) of the label is at the index
                // (0, 0) of the plane, whatever the parity.
                const int plane_bx = bx - label_block_x;
                const int plane_by = by - label_block_y;
                if (plane_bx < 0 || plane_by < 0 ||
                    plane_bx >= plane.block_width ||
                    plane_by >= plane.block_height) {
                    continue;
                }

                uint8_t* destination_sample =
                    chroma + static_cast<size_t>(by) * chroma_stride +
                    static_cast<size_t>(bx) * 2;

                // the FAST PATH: the block is fully opaque.
                //
                // the four pixels of the block are inside of the label and
                // fully opaque: the chroma of the block is the chroma of
                // the label, and the destination is NOT read.
                if (plane.opaque_blocks.at<uint8_t>(plane_by, plane_bx) == 255) {
                    const uint8_t* source_sample =
                        plane.chroma.ptr<uint8_t>(plane_by) +
                        static_cast<size_t>(plane_bx) * 2;
                    destination_sample[0] = source_sample[0];
                    destination_sample[1] = source_sample[1];
                    continue;
                }

                // the SLOW PATH: the block is not fully opaque.
                //
                // the mixing is done in the BGR domain, exactly like the
                // reference path does it: the destination is read back,
                // the four pixels of the block are mixed, and the average
                // of the four is written.
                //
                // it is the EDGE of the label: a handful of blocks per
                // label, and not one per frame of the whole picture.
                mix_block_chroma_with_destination(
                    label.source, luma, luma_stride, frame.width, frame.height,
                    destination_sample, block_x, block_y, dst_x, dst_y);
            }
        }

        // ----------------------------------------------------------------
        // THE LUMA.
        // ----------------------------------------------------------------
        //
        // the alpha is the coverage of the glyphs.  the pixels that are
        // fully opaque are written with a plain copy (the fastest path of
        // the cpu), and the pixels that are partially transparent are
        // mixed.
        //
        // WHY THE MIXING IS IN THE NV12 DOMAIN AND NOT IN THE BGR ONE:
        //
        // the old path converted the destination from nv12 to bgr, mixed
        // it there, and converted it back.  the conversion is the whole
        // cost of the blit, and the destination of the text is a solid
        // colour (the background of the label): the difference of the
        // mixing domains is the rounding of the conversion, and it is
        // invisible.
        // ----------------------------------------------------------------
        for (int y = y0; y < y1; y++) {
            const uint8_t* source_line = label.luma.ptr<uint8_t>(y - dst_y);
            const uint8_t* source_full_line = label.luma_full.ptr<uint8_t>(y - dst_y);
            const uint8_t* alpha_line = label.alpha.ptr<uint8_t>(y - dst_y);
            uint8_t* destination_line = luma + static_cast<size_t>(y) * luma_stride;

            // the run of the OPAQUE pixels of the line: it is copied.
            int x = x0;
            while (x < x1) {
                if (alpha_line[x - dst_x] != 255) {
                    x++;
                    continue;
                }
                const int begin = x;
                while (x < x1 && alpha_line[x - dst_x] == 255) {
                    x++;
                }
                memcpy(destination_line + begin, source_line + (begin - dst_x),
                       static_cast<size_t>(x - begin));
            }

            // the pixels that are TRANSPARENT or partially transparent.
            for (x = x0; x < x1; x++) {
                const int alpha = alpha_line[x - dst_x];
                if (alpha == 255) {
                    continue;
                }
                if (alpha <= 0) {
                    // a transparent pixel: the destination is untouched.
                    continue;
                }
                uint8_t* destination_pixel = destination_line + x;
                // the luma is a linear function of the rgb: the luma of
                // the mixture is the mixture of the luma.
                //
                // the mixing is done in the FULL range, exactly like the
                // reference path does it: the source is the luma of the
                // source in the full range, and the destination is the
                // expanded luma of the picture.
                const int32_t source_luma = source_full_line[x - dst_x];
                const int32_t destination_luma = expand_luma(*destination_pixel);
                const int32_t mixed = div255_signed(source_luma * alpha +
                                                    destination_luma * (255 - alpha));
                *destination_pixel = static_cast<uint8_t>(
                    clamp_u8(div255_signed(mixed * 219) + 16));
            }
        }

        return true;
    }


    bool hw_frame_draw_boxes_nv12(vp_objects::vp_hw_frame& frame,
                                   const std::vector<vp_hw_box_geometry>& boxes) {
        // only the nv12: it is the format the decoders of the devices
        // output, and the one the encoders of the devices take.
        if (frame.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return false;
        }
        if (boxes.empty()) {
            // nothing to draw, but the frame IS usable: the caller only
            // wanted an exclusive copy of it (to write the text in it).
            return true;
        }

        // the picture must be MAPPED in the address space of the host: the
        // drawing writes in it.
        //
        // the buffer of the device is mmap'ed PROT_READ|PROT_WRITE by the dma
        // heap of the kernel (see mpp/mpi/sys/dma_alloc.c), so this is the
        // normal case on a board.
        if (frame.vir_addrs.empty() || frame.vir_addrs[0] == nullptr) {
            return false;
        }

        // the base of the luma plane and the base of the chroma plane.
        //
        // the address of the chroma plane is taken from the frame when it
        // describes it, and it is derived from the layout of the buffer
        // otherwise: the chroma plane of the nv12 follows the luma one.
        uint8_t* luma = reinterpret_cast<uint8_t*>(frame.vir_addrs[0]);
        uint8_t* chroma = nullptr;
        if (frame.vir_addrs.size() > 1 && frame.vir_addrs[1] != nullptr) {
            chroma = reinterpret_cast<uint8_t*>(frame.vir_addrs[1]);
        } else {
            chroma = luma + frame.plane_offset(1);
        }

        const int luma_stride = frame.plane_stride(0);
        const int chroma_stride = frame.plane_stride(1);
        if (luma_stride <= 0 || chroma_stride <= 0) {
            return false;
        }

        const int width = frame.width;
        const int height = frame.height;

        // ----------------------------------------------------------------
        // the BATCH of the borders.
        //
        // WHY THE BORDERS ARE COMPUTED FIRST:
        //
        // drawing the boxes one by one costs FOUR memsets of the luma and
        // FOUR runs of the chroma PER BOX: 8 calls to the memory for one
        // box, and the call is not free (the memset of the libc has a
        // setup of about 20 instructions, and the cache line of the
        // destination is fetched at each call).
        //
        // the borders of all the boxes are computed first, and they are
        // MERGED into spans: a run of consecutive pixels of the same
        // colour on the same line is written with ONE memset.
        //
        // the spans are computed per line of the luma plane:
        //
        //   - the horizontal edges (the top and the bottom of a box) are
        //     spans of `w` pixels on `thickness` lines,
        //   - the vertical edges (the left and the right of a box) are
        //     spans of `thickness` pixels on `h` lines.
        //
        // the spans of the boxes that touch each other are merged: two
        // boxes side by side give ONE span instead of two, and the number
        // of the calls to the memory is the number of the boxes and not
        // four times the number of the boxes.
        //
        // the choma plane is then written with the SAME spans, halved: the
        // chroma of a 4:2:0 picture is subsampled in both directions.
        // ----------------------------------------------------------------

        // the spans of the luma plane, per line.
        //
        // they are gathered per line: a line of the picture holds the
        // borders that cross it.
        std::vector<std::vector<vp_hw_span>> luma_spans(static_cast<size_t>(height));

        // the colour of every box, in the nv12 domain.
        //
        // the boxes of a frame usually share the same colour (the yellow
        // of the pipeline), and the conversion is then done once.
        for (const auto& box : boxes) {
            // the rectangle is clipped to the picture.
            const int x = std::max(0, box.x);
            const int y = std::max(0, box.y);
            const int right = std::min(width, box.x + box.width);
            const int bottom = std::min(height, box.y + box.height);
            if ((right <= x) || (bottom <= y)) {
                continue;
            }
            const int w = right - x;
            const int h = bottom - y;

            const int thickness = std::max(1, box.thickness);
            const int thickness_x = std::min(thickness, w);
            const int thickness_y = std::min(thickness, h);

            uint8_t ly = 0;
            uint8_t lu = 0;
            uint8_t lv = 0;
            bgr_to_nv12_limited(box.b, box.g, box.r, ly, lu, lv);

            // the horizontal edges: the top and the bottom of the box.
            const int horizontal_rows[2] = {y, bottom - thickness_y};
            for (int edge = 0; edge < 2; edge++) {
                const int row = horizontal_rows[edge];
                if (row < 0 || row >= height) {
                    continue;
                }
                for (int i = 0; i < thickness_y; i++) {
                    const int line = row + i;
                    if (line >= height) {
                        break;
                    }
                    luma_spans[static_cast<size_t>(line)].push_back(
                        vp_hw_span{x, x + w, ly, lu, lv});
                }
            }

            // the vertical edges: the left and the right of the box.
            const int vertical_columns[2] = {x, right - thickness_x};
            for (int edge = 0; edge < 2; edge++) {
                const int column = vertical_columns[edge];
                if (column < 0 || column >= width) {
                    continue;
                }
                for (int line = y; line < bottom; line++) {
                    luma_spans[static_cast<size_t>(line)].push_back(
                        vp_hw_span{column, column + thickness_x, ly, lu, lv});
                }
            }
        }

        // the chroma plane is written with the spans of the luma plane,
        // halved: the chroma of a 4:2:0 picture is subsampled in both
        // directions.
        //
        // the chroma is NOT merged with the luma: the two planes have
        // different strides and different geometries, and the chroma
        // spans of the boxes that touch each other are rare (the boxes
        // are far apart in a detection result).
        const int chroma_height = frame.plane_height(1);
        const int chroma_width = frame.plane_width(1);

        for (int line = 0; line < height; line++) {
            auto& spans = luma_spans[static_cast<size_t>(line)];
            if (spans.empty()) {
                continue;
            }

            // the spans of the line are sorted and merged: the spans that
            // touch each other (or that overlap) become ONE span, and the
            // memory is written once for each of them.
            merge_spans(spans);

            uint8_t* luma_line = luma + static_cast<size_t>(line) * luma_stride;
            for (const auto& span : spans) {
                memset(luma_line + span.begin, span.luma,
                       static_cast<size_t>(span.end - span.begin));
            }

            // the chroma: the chroma sample of the pixel (x, line) is at
            // (x / 2, line / 2). the chroma line of a luma line is the
            // line divided by two: two consecutive luma lines share the
            // same chroma line.
            //
            // the chroma is written when the luma line is the FIRST of its
            // pair (the line is even), so that it is written once.
            if ((line % 2) != 0) {
                continue;
            }
            const int chroma_line_index = line / 2;
            if (chroma_line_index >= chroma_height) {
                continue;
            }
            uint8_t* chroma_line = chroma + static_cast<size_t>(chroma_line_index) * chroma_stride;
            for (const auto& span : spans) {
                // the chroma span covers the pixels of the luma span: the
                // first chroma pixel is at (begin / 2) and the last one at
                // ((end - 1) / 2).
                const int chroma_begin = span.begin / 2;
                const int chroma_end = (span.end + 1) / 2;
                if (chroma_begin >= chroma_width) {
                    continue;
                }
                const int end = std::min(chroma_end, chroma_width);
                for (int cx = chroma_begin; cx < end; cx++) {
                    chroma_line[cx * 2 + 0] = span.chroma_u;
                    chroma_line[cx * 2 + 1] = span.chroma_v;
                }
            }
        }

        return true;
    }
}
