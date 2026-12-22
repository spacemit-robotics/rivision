#include "vp/nodes/media/vp_mpp_device.h"

#ifdef VP_WITH_MPP

#include <cstring>
#include <algorithm>
#include <cmath>
#include <chrono>
#include <cstdlib>
#include <cstdio>
#include <cstdint>

#include "vp/nodes/media/vp_media_hw_frame.h"
#include "vp/utils/vp_utils.h"
#include "vp/utils/logger/vp_logger.h"

namespace vp_nodes {

    // ---------------------------------------------------------------------------
    // osd_pool_blocks
    // ---------------------------------------------------------------------------
    //
    // the number of the blocks of the pool of the pictures that the osd
    // draws on.
    //
    // WHY IT IS NOT A CONSTANT (the T5.7 fix):
    //
    // the pool is a pool of CMA, and the CMA of the board is 512 MiB and it
    // is SHARED by the decoders, the osd and the encoders.  the twelve
    // cameras of the go2rtc server hold 495 MiB of it (97%) with the
    // default of the sdk: there is nothing left for the recovery of a
    // stream, and a stream that dies cannot be rebuilt.
    //
    // the pool is a POOL PER DEVICE (there is one device per osd node),
    // so every osd node of a pipeline of twelve cameras holds its own
    // pool: the saving of two blocks is 18.6 MiB per node.
    //
    // the value is overridable by the environment variable
    // VP_MPP_OSD_POOL_BLOCKS.
    static unsigned int osd_pool_blocks() {
        const char* const env = std::getenv("VP_MPP_OSD_POOL_BLOCKS");
        if (env != nullptr && env[0] != '\0') {
            const long value = std::strtol(env, nullptr, 10);
            if (value >= 2 && value <= 256) {
                return static_cast<unsigned int>(value);
            }
        }
        // THE DEFAULT GROWS WITH THE STREAMS (the cross-talk and the host
        // cpu fix).
        //
        // WHY:
        //
        // the pool of the osd is SHARED by every osd node of the pipeline:
        // the pipeline creates ONE device and gives it to all of them.  a
        // fixed pool of four blocks is enough for ONE stream, but with
        // twelve streams the pictures that are being drawn at the same time
        // are far more than four: the pool is exhausted, the drawing fails,
        // and the pipeline falls back to the cpu drawing, which copies the
        // whole picture to the host.
        //
        // the exhaustion is exactly the source of the two symptoms that were
        // measured on the board with twelve streams: the host cores at 100%
        // (the cpu drawing) and the cross-talk (a block that is still being
        // read is given to another stream).
        //
        // the number of the streams is not known here, so the default is
        // sized for the twelve cameras of the product, with a margin: every
        // stream may hold three pictures at a time (the one that is drawn,
        // the one that is encoded and the one that is published).
        return 12 * 3 + 4;
    }

    // the packing of the colour of a border in the nv12 domain.
    //
    // it is used by the drawing of the boxes: the forward declaration is
    // here because the function is defined at the end of the file.
    V2DFillColor vp_hw_box_to_nv12_color(const vp_hw_box& box);

    // the pixel format of the sdk that matches the format of the framework.
    static MppPixelFormat to_mpp_format(vp_objects::vp_hw_pixel_format format) {
        switch (format) {
        case vp_objects::vp_hw_pixel_format::NV12: return MPP_PIXEL_FORMAT_NV12;
        case vp_objects::vp_hw_pixel_format::NV21: return MPP_PIXEL_FORMAT_NV21;
        case vp_objects::vp_hw_pixel_format::I420: return MPP_PIXEL_FORMAT_I420;
        case vp_objects::vp_hw_pixel_format::NV16: return MPP_PIXEL_FORMAT_YUV422SP;
        case vp_objects::vp_hw_pixel_format::BGR8: return MPP_PIXEL_FORMAT_BGR_888;
        case vp_objects::vp_hw_pixel_format::RGB8: return MPP_PIXEL_FORMAT_RGB_888;
        case vp_objects::vp_hw_pixel_format::RGBA8: return MPP_PIXEL_FORMAT_RGBA;
        case vp_objects::vp_hw_pixel_format::A8: return MPP_PIXEL_FORMAT_A8;
        default: return MPP_PIXEL_FORMAT_UNKNOWN;
        }
    }

    // the layout of a buffer of the sdk, for the given format.
    //
    // the strides of the planes of the sdk are the number of bytes of a
    // line: the luma plane and the chroma plane of an interleaved format
    // have the SAME stride (the chroma holds two samples per pixel of the
    // plane).
    struct vp_mpp_layout {
        uint32_t stride = 0;
        uint32_t luma_size = 0;
        uint32_t chroma_size = 0;
        uint32_t total = 0;
        uint32_t planes = 1;
    };

    // the alignment of the lines of the buffers of the device, in bytes.
    //
    // it MUST be the same as the alignment of the codecs of the board: the
    // hardware decoder writes its pictures with that alignment, and the
    // hardware encoder expects the same one for the pictures it reads.
    //
    // a buffer whose stride does not match the one the encoder expects is
    // REJECTED by it: the picture would be read with the wrong geometry.
    // the alignment of 16 is the one the sdk uses by default.
    static constexpr uint32_t VP_MPP_BUFFER_ALIGN = 16;

    static uint32_t align_up(uint32_t value, uint32_t align) {
        return ((value + align - 1) / align) * align;
    }

    static vp_mpp_layout layout_of(MppPixelFormat format, int width, int height) {
        vp_mpp_layout layout;
        switch (format) {
        case MPP_PIXEL_FORMAT_RGBA:
        case MPP_PIXEL_FORMAT_BGRA:
        case MPP_PIXEL_FORMAT_ARGB:
        case MPP_PIXEL_FORMAT_ABGR:
            layout.stride = align_up(static_cast<uint32_t>(width) * 4, VP_MPP_BUFFER_ALIGN);
            layout.luma_size = layout.stride * static_cast<uint32_t>(height);
            layout.total = layout.luma_size;
            break;
        case MPP_PIXEL_FORMAT_NV12:
        case MPP_PIXEL_FORMAT_NV21:
            layout.stride = align_up(static_cast<uint32_t>(width), VP_MPP_BUFFER_ALIGN);
            layout.luma_size = layout.stride * static_cast<uint32_t>(height);
            layout.chroma_size = layout.luma_size / 2;
            layout.total = layout.luma_size + layout.chroma_size;
            layout.planes = 2;
            break;
        case MPP_PIXEL_FORMAT_I420:
            layout.stride = align_up(static_cast<uint32_t>(width), VP_MPP_BUFFER_ALIGN);
            layout.luma_size = layout.stride * static_cast<uint32_t>(height);
            layout.chroma_size = layout.stride * static_cast<uint32_t>(height) / 4;
            layout.total = layout.luma_size + layout.chroma_size * 2;
            layout.planes = 3;
            break;
        case MPP_PIXEL_FORMAT_A8:
            // the mask of the drawing of the boxes: one byte per pixel.
            layout.stride = align_up(static_cast<uint32_t>(width), VP_MPP_BUFFER_ALIGN);
            layout.luma_size = layout.stride * static_cast<uint32_t>(height);
            layout.total = layout.luma_size;
            break;
        default:
            break;
        }
        return layout;
    }

    // ---------------------------------------------------------------------------
    // cma_free_kb
    // ---------------------------------------------------------------------------
    //
    // it returns the number of the kilobytes of CMA that the kernel says
    // are free, or -1 when the information cannot be read.
    //
    // WHY IT IS NEEDED (the P0 fix):
    //
    // the CMA of the board is 512 MiB and it is SHARED by every pool of the
    // process: the pools of the decoders, the pools of the encoders, the
    // pools of the osd and the pools of the 2d engine.
    //
    // the sizes of the pools are not all of the same order: a pool of a
    // nv12 picture is 3.13 MB (order 9), and the pool of the rgba overlay
    // is 8.29 MB (order 10: 2025 pages, rounded to 2048 pages = 8 MB
    // CONTIGUOUS).
    //
    // the ORDER is what matters: the buddy allocator must find a CONTIGUOUS
    // block of 2048 pages, and the CMA is much more fragmented than the
    // normal memory.  the measured evidence on the board is that an 8.29 MB
    // allocation failed while 171 MB of CMA were still free: the failure
    // was a FRAGMENTATION failure, not an exhaustion failure.
    //
    // so a pool that needs a high order must NOT be created when the CMA is
    // already under pressure: the attempt would fail, and the failure of a
    // pool creation is not graceful (it takes the pipeline down).
    //
    // the value is read from /proc/meminfo (CmaFree).  it is a SNAPSHOT and
    // it is only a heuristic: it is used to REFUSE an expensive allocation,
    // never to authorise one.
    static long cma_free_kb() {
        static const long cached = []() -> long {
            std::FILE* const file = std::fopen("/proc/meminfo", "r");
            if (file == nullptr) {
                return -1;
            }
            char line[256];
            long value = -1;
            while (std::fgets(line, sizeof(line), file) != nullptr) {
                if (std::strncmp(line, "CmaFree:", 8) == 0) {
                    value = std::strtol(line + 8, nullptr, 10);
                    break;
                }
            }
            std::fclose(file);
            return value;
        }();
        return cached;
    }

    // ---------------------------------------------------------------------------
    // pool_is_affordable
    // ---------------------------------------------------------------------------
    //
    // it tells whether a pool of the given size can be created without
    // putting the CMA of the board in danger.
    //
    // THE RULE:
    //
    // a pool that needs a LOW order (a nv12 picture, a mask: at most 3.13
    // MB, order 9) is always affordable: the buddy allocator finds such a
    // block easily, and these pools are the ones that the pipeline NEEDS to
    // keep running.
    //
    // a pool that needs a HIGH order (the rgba overlay: 8.29 MB, order 10)
    // is only affordable when the CMA still holds a comfortable margin: the
    // contiguous block of 8 MB must be found in a CMA that is not
    // fragmented, and the only way to know is to look at the free CMA.
    //
    // the margin is the price of the safety: the pools of the decoders
    // (3.13 MB each) and of the encoders (3.11 MB each) must keep their
    // chance to be allocated, and a rebuild needs one of them.
    static bool pool_is_affordable(size_t buffer_size) {
        // the threshold: a buffer of more than 4 MiB needs an order of 10
        // or more, and it is the class of the allocations that fails when
        // the CMA is fragmented.
        constexpr size_t kHighOrderThreshold = 4u * 1024u * 1024u;
        if (buffer_size < kHighOrderThreshold) {
            return true;
        }
        const long free_kb = cma_free_kb();
        if (free_kb < 0) {
            // the information is not available: the allocation is tried (the
            // historical behaviour), because refusing it would break the
            // pipelines that work.
            return true;
        }
        // the margin: the pool itself (with its blocks) plus a reserve for
        // the recovery of the streams (one decoder pool).
        const long needed_kb =
            static_cast<long>((buffer_size * 4ull + (1024ull * 1024ull - 1)) / 1024ull);
        constexpr long kReserveKb = 32 * 1024; /* 32 MiB */
        return free_kb >= needed_kb + kReserveKb;
    }

    vp_mpp_device::vp_mpp_device() {
        // the sdk is initialised once for the process.
        if (SYS_Init() != 0) {
            return;
        }
        if (VB_Init() != 0) {
            SYS_Exit();
            return;
        }
        m_initialized = true;

        // the device is usable only when the dma heap of the kernel is
        // there: the pools of the video buffer module are dma buffers.
        //
        // the check is made by CREATING a pool: it is the only reliable
        // way to know whether the whole path works.
        VbPoolCfg probe;
        memset(&probe, 0, sizeof(probe));
        probe.u32BufSize = 4096;
        probe.u32BufCnt = 1;
        probe.eModId = MPP_ID_V2D;
        probe.eRemapMode = VBUF_REMAP_MODE_NOCACHE;
        const unsigned long pool = VB_CreatePool(&probe);
        if (pool == 0) {
            VB_Exit();
            SYS_Exit();
            m_initialized = false;
            return;
        }
        VB_DestroyPool(pool);

        m_ready = true;
    }

    vp_mpp_device::~vp_mpp_device() {
        {
            std::lock_guard<std::mutex> lock(m_mutex);
            for (auto& entry : m_pools) {
                if (entry.second->pool_id != 0) {
                    VB_DestroyPool(entry.second->pool_id);
                }
            }
            m_pools.clear();
        }
        if (m_initialized) {
            VB_Exit();
            SYS_Exit();
            m_initialized = false;
        }
    }

    std::string vp_mpp_device::pool_key(int width, int height,
                                        vp_objects::vp_hw_pixel_format format) {
        return std::to_string(width) + "x" + std::to_string(height) + "_" +
               std::to_string(static_cast<int>(format));
    }

    vp_mpp_device::vp_mpp_pool* vp_mpp_device::find_or_create_pool(
        int width, int height, vp_objects::vp_hw_pixel_format format) {
        const std::string key = pool_key(width, height, format);
        auto found = m_pools.find(key);
        if (found != m_pools.end()) {
            return found->second.get();
        }

        const MppPixelFormat mpp_format = to_mpp_format(format);
        if (mpp_format == MPP_PIXEL_FORMAT_UNKNOWN) {
            return nullptr;
        }

        const vp_mpp_layout layout = layout_of(mpp_format, width, height);
        if (layout.total == 0) {
            return nullptr;
        }

        VbPoolCfg cfg;
        memset(&cfg, 0, sizeof(cfg));
        cfg.u32BufSize = layout.total;
        // the pool holds a few buffers: the pipeline holds several pictures
        // at the same time (the ones that are in flight in the decoders, in
        // the osd and in the encoders).
        //
        // THE SIZE OF THE POOL (the T5.7 fix):
        //
        // the pool is a pool of CMA, and the CMA of the board is 512 MiB
        // and it is SHARED: the pools of the decoders, the pools of the
        // osd and the pools of the encoders all take from it.  the twelve
        // cameras of the go2rtc server hold 495 MiB of it (97%) with the
        // default of the sdk, and there is nothing left for the recovery
        // of a stream.
        //
        // the pool of the osd is a POOL PER DEVICE, and the device is SHARED
        // by every osd node of the pipeline (see vpsdk_pipeline.cpp): its
        // blocks are the pictures that the osd draws on, of ALL the streams
        // at the same time.  the size must therefore cover the streams, not
        // one of them: a pool sized for a single stream is exhausted, the
        // drawing fails, the pipeline falls back to the cpu drawing (the host
        // cores at 100%) and a block that is still being read is given to
        // another stream (the cross-talk).
        //
        // the value is overridable by the environment variable
        // VP_MPP_OSD_POOL_BLOCKS.
        cfg.u32BufCnt = osd_pool_blocks();
        cfg.eModId = MPP_ID_V2D;
        cfg.eRemapMode = VBUF_REMAP_MODE_NOCACHE;

        // ------------------------------------------------------------------
        // THE GUARD OF THE CMA (the P0 fix).
        // ------------------------------------------------------------------
        //
        // a pool that needs a HIGH order (the rgba overlay: 8.29 MB, order
        // 10) is only created when the CMA still has a comfortable margin.
        //
        // WHY:
        //
        // the rgba overlay pool is the ONLY pool of the whole pipeline that
        // needs 2048 CONTIGUOUS pages (8 MB).  every other pool is an order
        // 8 or 9 (at most 3.13 MB), and the buddy allocator finds those
        // easily.
        //
        // the overlay pool is also created LAZILY, on the fallback path of
        // the drawing: it appears exactly when the drawing of the boxes has
        // FAILED, which is exactly when the pipeline is already under
        // pressure (the pool of the osd is exhausted).
        //
        // the combination is the failure that was measured on the board:
        //
        //   1. the pipeline is under pressure (a rebuild storm),
        //   2. the pool of the osd is exhausted, so the in place drawing
        //      fails,
        //   3. the fallback builds the rgba overlay, and asks the CMA for
        //      4 x 8.29 MB,
        //   4. the CMA is fragmented, so the 2048 CONTIGUOUS pages cannot be
        //      found, and the allocation fails with ENOMEM.
        //
        // the guard REFUSES the creation of the expensive pool when the CMA
        // is under pressure: the caller falls back to the cpu drawing (which
        // needs no CMA at all), and the pipeline keeps running.
        if (!pool_is_affordable(layout.total)) {
            VP_WARN(vp_utils::string_format(
                "[mpp] the pool of %dx%d (%s, %u bytes) is REFUSED: the CMA of "
                "the board is under pressure and this pool needs a contiguous "
                "block that cannot be found in a fragmented CMA",
                width, height,
                format == vp_objects::vp_hw_pixel_format::RGBA8 ? "rgba" : "other",
                layout.total));
            return nullptr;
        }

        const unsigned long pool_id = VB_CreatePool(&cfg);
        if (pool_id == 0) {
            return nullptr;
        }

        auto pool = std::make_unique<vp_mpp_pool>();
        pool->pool_id = pool_id;
        pool->buffer_size = layout.total;
        pool->width = width;
        pool->height = height;
        pool->format = format;
        for (uint32_t i = 0; i < cfg.u32BufCnt; i++) {
            const unsigned long buffer = VB_GetBuffer(pool_id, 1000);
            if (buffer == 0) {
                break;
            }
            pool->free_buffers.push_back(buffer);
        }
        if (pool->free_buffers.empty()) {
            VB_DestroyPool(pool_id);
            return nullptr;
        }

        // ----------------------------------------------------------------------
        // THE PARTITION OF THE POOL (the port of the upstream P0-3 fix).
        // ----------------------------------------------------------------------
        //
        // the blocks of the pool are the SAME, whatever the partition: the
        // CMA holds exactly as much as before.  The partition only decides
        // WHICH namespace may take WHICH block.
        //
        // the quota of a namespace is the number of blocks divided by the
        // number of namespaces, the REMAINDER going to the FIRST ones: the
        // total is therefore exactly the number of blocks.
        //
        // WHEN NO NAMESPACE IS REGISTERED, THIS BLOCK DOES NOTHING: the pool
        // keeps its single free list, and the behaviour is the historical one.
        if (!m_namespaces.empty()) {
            const size_t count = m_namespaces.size();
            const size_t total = pool->free_buffers.size();
            const size_t quota = total / count;
            const size_t remainder = total % count;

            // the lists are sized ONCE and never resized: the index of a
            // namespace is stable for the whole life of the pool.
            pool->ns_free_buffers.resize(count + 1);
            pool->shared_list = count;

            size_t taken = 0;
            for (size_t ns = 0; ns < count; ns++) {
                const size_t share = quota + (ns < remainder ? 1 : 0);
                for (size_t i = 0; i < share && taken < total; i++) {
                    pool->ns_free_buffers[ns].push_back(pool->free_buffers[taken]);
                    taken++;
                }
                pool->namespace_quota = static_cast<int>(share);
            }
            // the list of the callers that have NO namespace: it holds the
            // blocks that the namespaces did not take (there are none when
            // the partition is exact).
            pool->free_buffers.clear();
        }

        auto* result = pool.get();
        m_pools[key] = std::move(pool);
        return result;
    }

    // the namespace of the caller of the current thread.
    thread_local std::string vp_mpp_device::t_current_namespace;

    // ---------------------------------------------------------------------------
    // vp_mpp_device::register_buffer_namespace
    // ---------------------------------------------------------------------------
    //
    // it registers a named caller of the pool.  The partition of the pools
    // that are already created is NOT redone (the blocks are already handed
    // out): it is therefore meant to be called BEFORE the first acquire.
    void vp_mpp_device::register_buffer_namespace(const std::string& name) {
        std::lock_guard<std::mutex> lock(m_mutex);
        for (const auto& existing : m_namespaces) {
            if (existing == name) {
                return;
            }
        }
        m_namespaces.push_back(name);
    }

    void vp_mpp_device::fill_frame_info(VideoFrameInfo& info, unsigned long buffer_id,
                                        unsigned long pool_id, int width, int height,
                                        vp_objects::vp_hw_pixel_format format) const {
        const MppPixelFormat mpp_format = to_mpp_format(format);
        const vp_mpp_layout layout = layout_of(mpp_format, width, height);

        memset(&info, 0, sizeof(info));
        info.eFrameType = FRAME_TYPE_COMMON;
        info.eModId = MPP_ID_V2D;
        info.ulPoolId = pool_id;
        info.ulBufferId = buffer_id;
        info.stCommFrameInfo.u32Width = static_cast<U32>(width);
        info.stCommFrameInfo.u32Height = static_cast<U32>(height);
        info.stCommFrameInfo.ePixelFormat = mpp_format;

        S32 fd = -1;
        void* vir = nullptr;
        VB_GetDmaBufFd(buffer_id, &fd);
        VB_GetVirAddr(buffer_id, &vir);

        info.stVFrame.u32Fd[0] = static_cast<U32>(fd);
        info.stVFrame.ulPlaneVirAddr[0] = reinterpret_cast<UL>(vir);
        info.stVFrame.u32PlaneStride[0] = layout.stride;
        info.stVFrame.u32PlaneSize[0] = layout.luma_size;
        info.stVFrame.u32PlaneSizeValid[0] = layout.luma_size;

        if (layout.planes == 2) {
            // the chroma plane follows the luma plane in the same dma
            // buffer.
            info.stVFrame.u32PlaneNum = 2;
            info.stVFrame.u32Fd[1] = static_cast<U32>(fd);
            info.stVFrame.ulPlaneVirAddr[1] =
                reinterpret_cast<UL>(vir) + layout.luma_size;
            info.stVFrame.u32PlaneStride[1] = layout.stride;
            info.stVFrame.u32PlaneSize[1] = layout.chroma_size;
            info.stVFrame.u32PlaneSizeValid[1] = layout.chroma_size;
        }
        else if (layout.planes == 3) {
            info.stVFrame.u32PlaneNum = 3;
            info.stVFrame.u32Fd[1] = static_cast<U32>(fd);
            info.stVFrame.u32Fd[2] = static_cast<U32>(fd);
            info.stVFrame.ulPlaneVirAddr[1] =
                reinterpret_cast<UL>(vir) + layout.luma_size;
            info.stVFrame.ulPlaneVirAddr[2] =
                reinterpret_cast<UL>(vir) + layout.luma_size + layout.chroma_size;
            info.stVFrame.u32PlaneStride[1] = layout.stride;
            info.stVFrame.u32PlaneStride[2] = layout.stride;
            info.stVFrame.u32PlaneSize[1] = layout.chroma_size;
            info.stVFrame.u32PlaneSize[2] = layout.chroma_size;
            info.stVFrame.u32PlaneSizeValid[1] = layout.chroma_size;
            info.stVFrame.u32PlaneSizeValid[2] = layout.chroma_size;
        }
        else {
            info.stVFrame.u32PlaneNum = 1;
        }
        info.stVFrame.u32TotalSize = layout.total;
    }

    vp_objects::vp_hw_frame_ptr vp_mpp_device::acquire_buffer(
        int width, int height, vp_objects::vp_hw_pixel_format format) {
        if (!m_ready || width <= 0 || height <= 0) {
            return nullptr;
        }

        std::lock_guard<std::mutex> lock(m_mutex);
        vp_mpp_pool* pool = find_or_create_pool(width, height, format);
        if (pool == nullptr) {
            // ------------------------------------------------------------------
            // THE EXHAUSTION OF THE POOL IS COUNTED (the P1-e fix).
            // ------------------------------------------------------------------
            //
            // WHY:
            //
            // the pool is a pool of CMA, and the CMA of the board is 1 GiB and
            // it is SHARED by the decoders, the osd and the encoders.  it was
            // MEASURED on the board (2026-12-03): CmaFree was 88.6 MiB out
            // of 1024 MiB, that is 91.5% used.
            //
            // when the pool is empty, the drawing of the boxes FAILS, and the
            // failure was SILENT: the caller got a nullptr and the frame was
            // published without its boxes.  a deployment that loses its boxes
            // for a reason that nobody can see is a deployment that cannot be
            // diagnosed.
            //
            // the counter makes it VISIBLE.
            // ------------------------------------------------------------------
            m_pool_exhaustions++;
            if (pool != nullptr) {
                m_pool_exhaustions_by_key[pool_key(width, height, format)]++;
            }
            return nullptr;
        }

        // the frame and the list it came from are declared OUTSIDE of the
        // block below: the release callback needs them after it.
        vp_objects::vp_hw_frame_ptr frame;
        size_t frame_list_index = 0;
        unsigned long released_buffer_id = 0;

        {
            // ------------------------------------------------------------------
            // THE LIST OF THE CALLER (the port of the upstream P0-3 fix).
            // ------------------------------------------------------------------
            //
            // when no namespace is registered, the pool has ONE list and
            // every caller uses it: the historical behaviour.
            //
            // when the namespaces exist, the caller takes its block from ITS
            // OWN list only: the buffer of a namespace can never be taken by
            // another one, whatever the timing is.
            size_t list_index = pool->shared_list;
            if (!pool->ns_free_buffers.empty()) {
                int ns_index = -1;
                for (size_t i = 0; i < m_namespaces.size(); i++) {
                    if (m_namespaces[i] == t_current_namespace) {
                        ns_index = static_cast<int>(i);
                        break;
                    }
                }
                list_index = (ns_index >= 0) ? static_cast<size_t>(ns_index) : pool->shared_list;
            }
            // the frame is filled here, and its list is remembered for the
            // release callback below.
            frame_list_index = list_index;
            auto& list = pool->ns_free_buffers.empty()
                             ? pool->free_buffers
                             : pool->ns_free_buffers[list_index];
            if (list.empty()) {
                // the quota of the namespace is exhausted.  it is NOT a
                // failure of the device: the blocks exist, but they belong
                // to the OTHER namespaces, and the counter says so.
                m_pool_exhaustions++;
                m_pool_exhaustions_by_key[pool_key(width, height, format)]++;
                return nullptr;
            }

            const unsigned long buffer_id = list.back();
            list.pop_back();

            VideoFrameInfo info;
            fill_frame_info(info, buffer_id, pool->pool_id, width, height, format);

            frame = std::make_shared<vp_objects::vp_hw_frame>();
            frame->pixel_format = format;
            frame->width = width;
            frame->height = height;
            frame->stride = static_cast<int>(info.stVFrame.u32PlaneStride[0]);
            frame->plane_strides.clear();
            for (uint32_t i = 0; i < info.stVFrame.u32PlaneNum; i++) {
                frame->plane_strides.push_back(static_cast<int>(info.stVFrame.u32PlaneStride[i]));
                frame->fds.push_back(static_cast<int>(info.stVFrame.u32Fd[i]));
                frame->vir_addrs.push_back(reinterpret_cast<void*>(info.stVFrame.ulPlaneVirAddr[i]));
            }
            frame->color_range = vp_objects::vp_hw_color_range::limited;
            frame->buffer_id = m_next_buffer_id++;
            // the frame remembers the list it came from: the release gives
            // it back to THAT list, which is the isolation.
            released_buffer_id = buffer_id;
        }

        // the buffer is given back to the pool when the last reference to
        // the frame disappears.
        //
        // THE DEVICE IS KEPT ALIVE BY THE FRAME (the defect E-88d):
        //
        // the callback touches the mutex of the device, so the device must
        // not be destroyed while the frame is alive.  the callback holds a
        // shared pointer to the device: the device dies with the LAST
        // frame that it handed out, and never before.
        //
        // the callback must NOT THROW either: it is called from a
        // DESTRUCTOR (the owner of the buffer), and an exception that
        // leaves a destructor calls std::terminate: the process dies with
        // "terminate called after throwing an instance of ...".
        auto* pool_ptr = pool;
        const unsigned long id = released_buffer_id;
        std::shared_ptr<vp_hw_device> keep_alive;
        try {
            keep_alive = shared_from_this();
        }
        catch (const std::bad_weak_ptr&) {
            // the device is NOT owned by a shared pointer: it cannot be
            // kept alive.  the callback is then a no-op for the safety of
            // the process: the buffer is lost, but the process lives.
        }
        frame->buffer_owner = std::make_shared<vp_objects::vp_hw_frame::vp_hw_buffer_owner>(
            [this, pool_ptr, id, frame_list_index, keep_alive]() {
                try {
                    std::lock_guard<std::mutex> inner_lock(m_mutex);
                    // the buffer is given back to THE LIST IT CAME FROM: that
                    // is the isolation of the namespaces (the port of the
                    // upstream P0-3 fix).  When no namespace exists, the pool
                    // has a single list and this is the historical path.
                    if (!pool_ptr->ns_free_buffers.empty()) {
                        pool_ptr->ns_free_buffers[frame_list_index].push_back(id);
                    }
                    else {
                        pool_ptr->free_buffers.push_back(id);
                    }
                }
                catch (const std::exception&) {
                    // a destructor must not throw: the buffer is lost, and
                    // the process continues.
                }
            });

        return frame;
    }

    vp_objects::vp_hw_frame_ptr vp_mpp_device::blend(const vp_objects::vp_hw_frame& background,
                                                      const cv::Mat& rgba_overlay) {
        if (!m_ready) {
            return nullptr;
        }
        if (background.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            // the 2d engine of the sdk blends a nv12 background with a rgba
            // overlay: it is the combination the pipeline needs.
            return nullptr;
        }
        if (rgba_overlay.empty() || rgba_overlay.type() != CV_8UC4) {
            return nullptr;
        }
        if (rgba_overlay.cols != background.width || rgba_overlay.rows != background.height) {
            return nullptr;
        }

        // the overlay is uploaded in a dma buffer of the device: the pixels
        // are copied ONCE, from the host to the device.
        auto overlay_frame = acquire_buffer(background.width, background.height,
                                             vp_objects::vp_hw_pixel_format::RGBA8);
        if (overlay_frame == nullptr) {
            return nullptr;
        }
        {
            uint8_t* dst = reinterpret_cast<uint8_t*>(overlay_frame->vir_addr());
            const int dst_stride = overlay_frame->plane_line_bytes(0);
            for (int y = 0; y < background.height; y++) {
                memcpy(dst + static_cast<size_t>(y) * dst_stride,
                       rgba_overlay.ptr<uint8_t>(y),
                       static_cast<size_t>(background.width) * 4);
            }
        }

        // the result is a new buffer of the device.
        auto result = acquire_buffer(background.width, background.height,
                                     vp_objects::vp_hw_pixel_format::NV12);
        if (result == nullptr) {
            return nullptr;
        }

        // the descriptions the 2d engine needs.
        VideoFrameInfo background_info;
        memset(&background_info, 0, sizeof(background_info));
        background_info.eFrameType = FRAME_TYPE_COMMON;
        background_info.eModId = MPP_ID_V2D;
        background_info.stCommFrameInfo.u32Width = static_cast<U32>(background.width);
        background_info.stCommFrameInfo.u32Height = static_cast<U32>(background.height);
        background_info.stCommFrameInfo.ePixelFormat = MPP_PIXEL_FORMAT_NV12;
        background_info.stVFrame.u32PlaneNum = 2;
        background_info.stVFrame.u32PlaneStride[0] =
            static_cast<U32>(background.plane_line_bytes(0));
        background_info.stVFrame.u32PlaneStride[1] =
            static_cast<U32>(background.plane_line_bytes(1));
        background_info.stVFrame.u32PlaneSize[0] =
            background_info.stVFrame.u32PlaneStride[0] * static_cast<U32>(background.height);
        background_info.stVFrame.u32PlaneSize[1] =
            background_info.stVFrame.u32PlaneStride[1] *
            static_cast<U32>(background.plane_height(1));
        for (int i = 0; i < 2; i++) {
            if (i < static_cast<int>(background.vir_addrs.size())) {
                background_info.stVFrame.ulPlaneVirAddr[i] =
                    reinterpret_cast<UL>(background.vir_addrs[i]);
            }
            if (i < static_cast<int>(background.fds.size())) {
                background_info.stVFrame.u32Fd[i] = static_cast<U32>(background.fds[i]);
            }
        }

        VideoFrameInfo overlay_info;
        {
            std::lock_guard<std::mutex> lock(m_mutex);
            // the description of the overlay buffer is the one of the pool
            // it comes from: it is rebuilt from the frame itself, the sdk
            // does not keep a copy of it.
            overlay_info.eFrameType = FRAME_TYPE_COMMON;
            overlay_info.eModId = MPP_ID_V2D;
            overlay_info.stCommFrameInfo.u32Width = static_cast<U32>(overlay_frame->width);
            overlay_info.stCommFrameInfo.u32Height = static_cast<U32>(overlay_frame->height);
            overlay_info.stCommFrameInfo.ePixelFormat = MPP_PIXEL_FORMAT_RGBA;
            overlay_info.stVFrame.u32PlaneNum = 1;
            overlay_info.stVFrame.u32PlaneStride[0] =
                static_cast<U32>(overlay_frame->plane_line_bytes(0));
            overlay_info.stVFrame.u32PlaneSize[0] =
                overlay_info.stVFrame.u32PlaneStride[0] *
                static_cast<U32>(overlay_frame->height);
            overlay_info.stVFrame.u32PlaneSizeValid[0] = overlay_info.stVFrame.u32PlaneSize[0];
            overlay_info.stVFrame.u32Fd[0] = static_cast<U32>(overlay_frame->fd());
            overlay_info.stVFrame.ulPlaneVirAddr[0] =
                reinterpret_cast<UL>(overlay_frame->vir_addr());
        }

        VideoFrameInfo result_info;
        {
            std::lock_guard<std::mutex> lock(m_mutex);
            result_info.eFrameType = FRAME_TYPE_COMMON;
            result_info.eModId = MPP_ID_V2D;
            result_info.stCommFrameInfo.u32Width = static_cast<U32>(result->width);
            result_info.stCommFrameInfo.u32Height = static_cast<U32>(result->height);
            result_info.stCommFrameInfo.ePixelFormat = MPP_PIXEL_FORMAT_NV12;
            result_info.stVFrame.u32PlaneNum = 2;
            result_info.stVFrame.u32PlaneStride[0] =
                static_cast<U32>(result->plane_line_bytes(0));
            result_info.stVFrame.u32PlaneStride[1] =
                static_cast<U32>(result->plane_line_bytes(1));
            result_info.stVFrame.u32PlaneSize[0] =
                result_info.stVFrame.u32PlaneStride[0] * static_cast<U32>(result->height);
            result_info.stVFrame.u32PlaneSize[1] =
                result_info.stVFrame.u32PlaneStride[1] *
                static_cast<U32>(result->plane_height(1));
            result_info.stVFrame.u32Fd[0] = static_cast<U32>(result->fd());
            result_info.stVFrame.u32Fd[1] = static_cast<U32>(result->fd());
            result_info.stVFrame.ulPlaneVirAddr[0] =
                reinterpret_cast<UL>(result->vir_addrs[0]);
            result_info.stVFrame.ulPlaneVirAddr[1] =
                reinterpret_cast<UL>(result->vir_addrs[1]);
        }

        // the blending itself: the 2d engine of the device does it, the
        // picture never comes back to the host.
        V2DHandle handle = 0;
        std::lock_guard<std::mutex> lock(m_v2d_mutex);
        if (V2D_BeginJob(&handle) != 0) {
            return nullptr;
        }
        const int ret = V2D_Adv2Layers(handle, &background_info, &overlay_info, &result_info);
        V2D_EndJob(handle);
        if (ret != 0) {
            return nullptr;
        }

        result->color_range = background.color_range;
        result->pts_us = background.pts_us;
        result->key_frame = background.key_frame;
        return result;
    }

    // the hardware drawing of the boxes.
    //
    // the 2d engine of the board draws the borders of the boxes DIRECTLY in
    // the nv12 picture of the device: there is NO rgba overlay, NO upload of
    // a full screen picture in the dma memory, NO host side canvas.
    //
    // the boxes are drawn on a COPY of the picture of the device (a new
    // buffer of the same pool): the original picture is left untouched, the
    // other branches of the pipeline still read it.
    //
    // this is the way the samples of the sdk do it (see
    // mpp/sample/sample_yolo/src/v2d_preprocess.c), and it is the way that
    // makes a multi channel pipeline possible: the rgba overlay path needs
    // 48MB of dma memory per channel for the overlay alone.
    //
    // MEASURED ON THE BOARD (k3, 1920x1080):
    //
    // the drawing itself is correct (the boxes are there, in the right
    // place, in the right colour), but it is FAR SLOWER than the rgba
    // overlay of the host:
    //
    //     7 calls, 1452ms  =>  207ms per call
    //
    // the reason is in the sdk of the vendor: every task of the job is a
    // write() on /dev/v2d_dev followed by a WAIT on the fence of the task.
    // the sdk does NOT batch the tasks of a job into ONE ioctl: the job of
    // one box is five tasks (the four edges and the copy of the background),
    // so one box costs five round trips to the kernel, and the pipeline
    // waits for the fence of each one of them.
    //
    // at 207ms per frame the path is useless for a video pipeline: the
    // decoder is blocked at 10 frames instead of 30.
    //
    // the path is therefore OFF by default, and it is kept because it is the
    // only one that does not need the rgba overlay: it is the way to reach
    // five channels when the cma of the kernel is too small.
    vp_objects::vp_hw_frame_ptr vp_mpp_device::draw_boxes(const vp_objects::vp_hw_frame& background,
                                                           const std::vector<vp_hw_box>& boxes) {
        const auto draw_begin = std::chrono::steady_clock::now();
        if (!m_ready) {
            return nullptr;
        }
        if (background.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            // the 2d engine of the sdk fills in an nv12 picture.
            return nullptr;
        }
        if (boxes.empty()) {
            return nullptr;
        }

        // the result is a new buffer of the device.
        auto result = acquire_buffer(background.width, background.height,
                                     vp_objects::vp_hw_pixel_format::NV12);
        if (result == nullptr) {
            return nullptr;
        }

        // the pictures of the job: the background is read by the engine, the
        // result is written by it.
        VideoFrameInfo background_info;
        memset(&background_info, 0, sizeof(background_info));
        background_info.eFrameType = FRAME_TYPE_COMMON;
        background_info.eModId = MPP_ID_V2D;
        background_info.stCommFrameInfo.u32Width = static_cast<U32>(background.width);
        background_info.stCommFrameInfo.u32Height = static_cast<U32>(background.height);
        background_info.stCommFrameInfo.ePixelFormat = MPP_PIXEL_FORMAT_NV12;
        background_info.stVFrame.u32PlaneNum = 2;
        background_info.stVFrame.u32PlaneStride[0] =
            static_cast<U32>(background.plane_line_bytes(0));
        background_info.stVFrame.u32PlaneStride[1] =
            static_cast<U32>(background.plane_line_bytes(1));
        background_info.stVFrame.u32PlaneSize[0] =
            background_info.stVFrame.u32PlaneStride[0] * static_cast<U32>(background.height);
        background_info.stVFrame.u32PlaneSize[1] =
            background_info.stVFrame.u32PlaneStride[1] *
            static_cast<U32>(background.plane_height(1));
        for (int i = 0; i < 2; i++) {
            if (i < static_cast<int>(background.vir_addrs.size())) {
                background_info.stVFrame.ulPlaneVirAddr[i] =
                    reinterpret_cast<UL>(background.vir_addrs[i]);
            }
            if (i < static_cast<int>(background.fds.size())) {
                background_info.stVFrame.u32Fd[i] = static_cast<U32>(background.fds[i]);
            }
        }

        VideoFrameInfo result_info;
        memset(&result_info, 0, sizeof(result_info));
        result_info.eFrameType = FRAME_TYPE_COMMON;
        result_info.eModId = MPP_ID_V2D;
        result_info.stCommFrameInfo.u32Width = static_cast<U32>(result->width);
        result_info.stCommFrameInfo.u32Height = static_cast<U32>(result->height);
        result_info.stCommFrameInfo.ePixelFormat = MPP_PIXEL_FORMAT_NV12;
        result_info.stVFrame.u32PlaneNum = 2;
        result_info.stVFrame.u32PlaneStride[0] =
            static_cast<U32>(result->plane_line_bytes(0));
        result_info.stVFrame.u32PlaneStride[1] =
            static_cast<U32>(result->plane_line_bytes(1));
        result_info.stVFrame.u32PlaneSize[0] =
            result_info.stVFrame.u32PlaneStride[0] * static_cast<U32>(result->height);
        result_info.stVFrame.u32PlaneSize[1] =
            result_info.stVFrame.u32PlaneStride[1] *
            static_cast<U32>(result->plane_height(1));
        result_info.stVFrame.u32Fd[0] = static_cast<U32>(result->fd());
        result_info.stVFrame.u32Fd[1] = static_cast<U32>(result->fd());
        result_info.stVFrame.ulPlaneVirAddr[0] =
            reinterpret_cast<UL>(result->vir_addrs[0]);
        result_info.stVFrame.ulPlaneVirAddr[1] =
            reinterpret_cast<UL>(result->vir_addrs[1]);

        // the engine is driven by ONE thread at a time.
        //
        // the sdk of the vendor shares one device node and one global state
        // between all the threads of the process: two jobs that overlap
        // interleave their tasks, and the engine then draws the boxes of one
        // channel on the picture of the other one. the lock is held around
        // the WHOLE job.
        std::lock_guard<std::mutex> v2d_guard(m_v2d_mutex);

        V2DHandle handle = 0;
        if (V2D_BeginJob(&handle) != 0) {
            return nullptr;
        }

        // the picture of the background is COPIED in the result first: the
        // fill tasks of the engine draw on the result, and the result must
        // hold the picture of the background with the boxes on it.
        //
        // the copy is done by the engine itself (a bitblit), not by the cpu:
        // the picture never comes back to the host.
        V2DArea full_area;
        full_area.u16X = 0;
        full_area.u16Y = 0;
        full_area.u16W = static_cast<U16>(background.width);
        full_area.u16H = static_cast<U16>(background.height);

        int ret = V2D_AddBitblitTask(handle, &background_info, &full_area,
                                     &result_info, &full_area,
                                     V2D_CSC_MODE_BUTT);
        if (ret != 0) {
            V2D_EndJob(handle);
            return nullptr;
        }

        // the borders of the boxes.
        for (const auto& box : boxes) {
            // the rectangle is clipped to the picture: the engine refuses
            // the areas that are out of it.
            const int x = std::max(0, box.x);
            const int y = std::max(0, box.y);
            const int right = std::min(background.width, box.x + box.width);
            const int bottom = std::min(background.height, box.y + box.height);
            if ((right <= x) || (bottom <= y)) {
                continue;
            }
            const int w = right - x;
            const int h = bottom - y;

            // the thickness of the border, in pixels.
            const int thickness = std::max(1, box.thickness);

            // the colour of the border, in the nv12 domain.
            //
            // the value of the fill is a 32 bit word: for the nv12 it is
            // the luma in the low byte and the chroma in the two bytes above
            // (see the samples of the sdk: they pack a bgr colour that way).
            //
            // it is NOT const: the sdk of the vendor takes the colours by
            // pointer.
            V2DFillColor color = vp_hw_box_to_nv12_color(box);

            // the four edges of the rectangle.
            //
            // they are NOT const: the sdk of the vendor takes the areas by
            // pointer and does not promise to leave them alone.
            V2DArea top = { static_cast<U16>(x), static_cast<U16>(y),
                            static_cast<U16>(w), static_cast<U16>(std::min(thickness, h)) };
            V2DArea bottom_edge = { static_cast<U16>(x), static_cast<U16>(bottom - std::min(thickness, h)),
                                    static_cast<U16>(w), static_cast<U16>(std::min(thickness, h)) };
            V2DArea left = { static_cast<U16>(x), static_cast<U16>(y),
                             static_cast<U16>(std::min(thickness, w)), static_cast<U16>(h) };
            V2DArea right_edge = { static_cast<U16>(right - std::min(thickness, w)), static_cast<U16>(y),
                                   static_cast<U16>(std::min(thickness, w)), static_cast<U16>(h) };

            ret = V2D_AddFillTask(handle, &result_info, &top, &color);
            if (ret == 0) {
                ret = V2D_AddFillTask(handle, &result_info, &bottom_edge, &color);
            }
            if (ret == 0) {
                ret = V2D_AddFillTask(handle, &result_info, &left, &color);
            }
            if (ret == 0) {
                ret = V2D_AddFillTask(handle, &result_info, &right_edge, &color);
            }
            if (ret != 0) {
                break;
            }
        }

        // the job is sent to the engine: it does the copy and the fills.
        const int end_ret = V2D_EndJob(handle);
        if (ret != 0 || end_ret != 0) {
            return nullptr;
        }

        result->color_range = background.color_range;
        // the timestamp of the picture is CARRIED by the result: the
        // encoder of the pipeline releases the pictures that are in flight
        // with it, and a result without a timestamp would never be matched
        // with its picture: the queue would grow, and the encoder would drop
        // the pictures that do not fit in it.
        result->pts_us = background.pts_us;
        result->key_frame = background.key_frame;
        const auto draw_end = std::chrono::steady_clock::now();
        m_draw_boxes_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(draw_end - draw_begin).count());
        m_draw_boxes_calls++;
        return result;
    }

    // the packing of the colour of a border in the nv12 domain.
    //
    // the 32 bit word of a fill is: the luma in the low byte, then the
    // chroma u, then the chroma v (the nv12 order), then a zero byte.
    //
    // the conversion of the bgr of the framework to the yuv of the video is
    // the one of bt.601, the one the encoders of the board expect.
    V2DFillColor vp_hw_box_to_nv12_color(const vp_hw_box& box) {
        const double b = box.b;
        const double g = box.g;
        const double r = box.r;

        const double y = 0.299 * r + 0.587 * g + 0.114 * b;
        const double u = -0.168736 * r - 0.331264 * g + 0.5 * b + 128.0;
        const double v = 0.5 * r - 0.418688 * g - 0.081312 * b + 128.0;

        const auto clamp = [](double value) {
            const long rounded = std::lround(value);
            if (rounded < 0) {
                return static_cast<U32>(0);
            }
            if (rounded > 255) {
                return static_cast<U32>(255);
            }
            return static_cast<U32>(rounded);
        };

        V2DFillColor color;
        color.u32ColorValue = (clamp(y) & 0xFFU) |
                              ((clamp(u) & 0xFFU) << 8) |
                              ((clamp(v) & 0xFFU) << 16);
        color.enFormat = V2D_COLOR_FORMAT_NV12;
        return color;
    }

    // the drawing of the boxes with the 2d engine of the device, in ONE task.
    //
    // WHY THIS PATH EXISTS:
    //
    // the path of draw_boxes() uses the solid fill of the engine (V2D_AddFillTask)
    // for the four edges of every box.  On the k3 that fill only works when
    // the origin of the rectangle is a multiple of 16 pixels (measured: 81
    // out of 81), and the borders of the boxes are at arbitrary places: the
    // fill raises an error interrupt, the driver resets the device, and the
    // kthread of the device can die with an oops of the kernel.
    //
    // the mask has no such constraint: the borders are written by the cpu in
    // an A8 mask (one byte per pixel), and ONE blend draws all of them.
    //
    // MEASURED ON THE BOARD (k3, 1920x1080):
    //
    //     the cost of the job is CONSTANT: 3.7ms for 1 box, 3.7ms for 20
    //     boxes, and the engine raises NO error interrupt.
    //
    // the mask is a buffer of the device: it is allocated once per job and
    // given back to its pool at the end of it.
    vp_objects::vp_hw_frame_ptr vp_mpp_device::draw_boxes_v2d_mask(
        const vp_objects::vp_hw_frame& background,
        const std::vector<vp_hw_box>& boxes) {
        const auto draw_begin = std::chrono::steady_clock::now();
        if (!m_ready) {
            return nullptr;
        }
        if (background.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return nullptr;
        }
        if (boxes.empty()) {
            return nullptr;
        }

        // the result is a new buffer of the device: the background is left
        // untouched (it is shared with the detector).
        auto result = acquire_buffer(background.width, background.height,
                                     vp_objects::vp_hw_pixel_format::NV12);
        if (result == nullptr) {
            return nullptr;
        }

        // the mask: one byte per pixel of the picture.
        //
        // it is REUSED between the jobs (see m_mask_frame): the drawing of
        // this device is serialized, so no two jobs need it at once, and
        // with twelve streams the allocation per frame was what emptied the
        // pool of the osd.
        if (m_mask_frame == nullptr ||
            m_mask_width != background.width ||
            m_mask_height != background.height) {
            m_mask_frame = acquire_buffer(background.width, background.height,
                                          vp_objects::vp_hw_pixel_format::A8);
            m_mask_width = m_mask_frame ? background.width : 0;
            m_mask_height = m_mask_frame ? background.height : 0;
        }
        auto& mask = m_mask_frame;
        if (mask == nullptr) {
            return nullptr;
        }
        uint8_t* mask_vir = reinterpret_cast<uint8_t*>(mask->vir_addrs[0]);
        if (mask_vir == nullptr) {
            return nullptr;
        }
        const int mask_stride = mask->plane_line_bytes(0);

        // the mask is cleared and the borders of the boxes are written in it.
        // only the borders are touched: the rest of the mask stays at 0, so
        // the background shows through.
        memset(mask_vir, 0, static_cast<size_t>(mask_stride) * static_cast<size_t>(background.height));

        for (const auto& box : boxes) {
            // the rectangle is clipped to the picture.
            const int x = std::max(0, box.x);
            const int y = std::max(0, box.y);
            const int right = std::min(background.width, box.x + box.width);
            const int bottom = std::min(background.height, box.y + box.height);
            if ((right <= x) || (bottom <= y)) {
                continue;
            }
            const int thickness = std::max(1, box.thickness);
            const int w = right - x;
            const int h = bottom - y;

            // the four edges of the rectangle.
            const int edge_h = std::min(thickness, h);
            const int edge_w = std::min(thickness, w);

            for (int e = 0; e < 4; e++) {
                int ex = x;
                int ey = y;
                int ew = w;
                int eh = edge_h;

                switch (e) {
                case 0: break;                                  // top
                case 1: ey = bottom - edge_h; break;             // bottom
                case 2: ew = edge_w; eh = h; break;             // left
                default: ex = right - edge_w; eh = h; break;     // right
                }

                for (int row = 0; row < eh; row++) {
                    uint8_t* line = mask_vir +
                        static_cast<size_t>(ey + row) * static_cast<size_t>(mask_stride) +
                        static_cast<size_t>(ex);
                    memset(line, 255, static_cast<size_t>(ew));
                }
            }
        }

        // the foreground: the colour of the border, over the whole picture.
        //
        // the mask decides what is painted, so the colour of the foreground
        // is the colour of the border. the boxes of one frame can have
        // different colours: the first one is used, and the others are
        // ignored (the colour of the border of the pipeline is the same for
        // every box).
        const auto& first = boxes.front();
        const uint8_t border_rgba[4] = {
            static_cast<uint8_t>(first.r), static_cast<uint8_t>(first.g),
            static_cast<uint8_t>(first.b), 255U
        };

        // the descriptions of the job.
        VideoFrameInfo background_info;
        memset(&background_info, 0, sizeof(background_info));
        background_info.eFrameType = FRAME_TYPE_COMMON;
        background_info.eModId = MPP_ID_V2D;
        background_info.stCommFrameInfo.u32Width = static_cast<U32>(background.width);
        background_info.stCommFrameInfo.u32Height = static_cast<U32>(background.height);
        background_info.stCommFrameInfo.ePixelFormat = MPP_PIXEL_FORMAT_NV12;
        background_info.stVFrame.u32PlaneNum = 2;
        background_info.stVFrame.u32PlaneStride[0] =
            static_cast<U32>(background.plane_line_bytes(0));
        background_info.stVFrame.u32PlaneStride[1] =
            static_cast<U32>(background.plane_line_bytes(1));
        background_info.stVFrame.u32PlaneSize[0] =
            background_info.stVFrame.u32PlaneStride[0] * static_cast<U32>(background.height);
        background_info.stVFrame.u32PlaneSize[1] =
            background_info.stVFrame.u32PlaneStride[1] *
            static_cast<U32>(background.plane_height(1));
        for (int i = 0; i < 2; i++) {
            if (i < static_cast<int>(background.vir_addrs.size())) {
                background_info.stVFrame.ulPlaneVirAddr[i] =
                    reinterpret_cast<UL>(background.vir_addrs[i]);
            }
            if (i < static_cast<int>(background.fds.size())) {
                background_info.stVFrame.u32Fd[i] = static_cast<U32>(background.fds[i]);
            }
        }

        VideoFrameInfo result_info;
        memset(&result_info, 0, sizeof(result_info));
        result_info.eFrameType = FRAME_TYPE_COMMON;
        result_info.eModId = MPP_ID_V2D;
        result_info.stCommFrameInfo.u32Width = static_cast<U32>(result->width);
        result_info.stCommFrameInfo.u32Height = static_cast<U32>(result->height);
        result_info.stCommFrameInfo.ePixelFormat = MPP_PIXEL_FORMAT_NV12;
        result_info.stVFrame.u32PlaneNum = 2;
        result_info.stVFrame.u32PlaneStride[0] =
            static_cast<U32>(result->plane_line_bytes(0));
        result_info.stVFrame.u32PlaneStride[1] =
            static_cast<U32>(result->plane_line_bytes(1));
        result_info.stVFrame.u32PlaneSize[0] =
            result_info.stVFrame.u32PlaneStride[0] * static_cast<U32>(result->height);
        result_info.stVFrame.u32PlaneSize[1] =
            result_info.stVFrame.u32PlaneStride[1] *
            static_cast<U32>(result->plane_height(1));
        result_info.stVFrame.u32Fd[0] = static_cast<U32>(result->fd());
        result_info.stVFrame.u32Fd[1] = static_cast<U32>(result->fd());
        result_info.stVFrame.ulPlaneVirAddr[0] =
            reinterpret_cast<UL>(result->vir_addrs[0]);
        result_info.stVFrame.ulPlaneVirAddr[1] =
            reinterpret_cast<UL>(result->vir_addrs[1]);

        // the mask, as the sdk sees it.
        VideoFrameInfo mask_info;
        memset(&mask_info, 0, sizeof(mask_info));
        mask_info.eFrameType = FRAME_TYPE_COMMON;
        mask_info.eModId = MPP_ID_V2D;
        mask_info.stCommFrameInfo.u32Width = static_cast<U32>(background.width);
        mask_info.stCommFrameInfo.u32Height = static_cast<U32>(background.height);
        mask_info.stCommFrameInfo.ePixelFormat = MPP_PIXEL_FORMAT_A8;
        mask_info.stVFrame.u32PlaneNum = 1;
        mask_info.stVFrame.u32PlaneStride[0] = static_cast<U32>(mask_stride);
        mask_info.stVFrame.u32PlaneSize[0] =
            static_cast<U32>(mask_stride) * static_cast<U32>(background.height);
        mask_info.stVFrame.u32Fd[0] = static_cast<U32>(mask->fd());
        mask_info.stVFrame.ulPlaneVirAddr[0] =
            reinterpret_cast<UL>(mask->vir_addrs[0]);

        // the foreground: a picture of the size of the destination, filled
        // with the colour of the border.
        //
        // the mask decides what is painted, so the foreground only carries
        // the colour. a buffer of the device is used for it, because the
        // engine reads it through its file descriptor.
        //
        // the content of that picture is CONSTANT: it is a solid colour.
        // it is therefore built ONCE and reused, as long as the colour and
        // the geometry do not change. filling 8.3MB costs 12ms on a riscv
        // core: doing it on every frame would make the path slower than the
        // cpu drawing of the borders.
        uint8_t* foreground_vir = nullptr;
        int foreground_stride = 0;
        unsigned long foreground_fd = 0;
        {
            std::lock_guard<std::mutex> foreground_guard(m_v2d_foreground_mutex);

            // the colour is packed the way the little endian riscv expects
            // it: the byte 0 of the pixel is the least significant one.
            const uint32_t packed =
                static_cast<uint32_t>(border_rgba[0]) |
                (static_cast<uint32_t>(border_rgba[1]) << 8) |
                (static_cast<uint32_t>(border_rgba[2]) << 16) |
                (static_cast<uint32_t>(border_rgba[3]) << 24);

            const bool usable = m_v2d_foreground != nullptr &&
                                m_v2d_foreground_width == background.width &&
                                m_v2d_foreground_height == background.height &&
                                m_v2d_foreground_colour == packed;
            if (!usable) {
                m_v2d_foreground = acquire_buffer(background.width, background.height,
                                                 vp_objects::vp_hw_pixel_format::RGBA8);
                m_v2d_foreground_width = background.width;
                m_v2d_foreground_height = background.height;
                m_v2d_foreground_colour = packed;
                if (m_v2d_foreground != nullptr) {
                    uint8_t* vir = reinterpret_cast<uint8_t*>(m_v2d_foreground->vir_addrs[0]);
                    const int stride = m_v2d_foreground->plane_line_bytes(0);
                    if (vir != nullptr) {
                        // the colour is written 4 bytes at a time: a pixel is
                        // written with ONE 32 bits store instead of four 8
                        // bits stores. the buffer is 8.3MB: a byte at a time
                        // loop needs 8.3 million stores on a riscv core.
                        for (int row = 0; row < background.height; row++) {
                            uint32_t* line = reinterpret_cast<uint32_t*>(
                                vir + static_cast<size_t>(row) *
                                      static_cast<size_t>(stride));
                            for (int col = 0; col < background.width; col++) {
                                line[col] = packed;
                            }
                        }
                    }
                }
            }

            if (m_v2d_foreground == nullptr) {
                return nullptr;
            }
            foreground_vir = reinterpret_cast<uint8_t*>(m_v2d_foreground->vir_addrs[0]);
            foreground_stride = m_v2d_foreground->plane_line_bytes(0);
            foreground_fd = m_v2d_foreground->fd();
            if (foreground_vir == nullptr) {
                return nullptr;
            }
        }

        VideoFrameInfo foreground_info;
        memset(&foreground_info, 0, sizeof(foreground_info));
        foreground_info.eFrameType = FRAME_TYPE_COMMON;
        foreground_info.eModId = MPP_ID_V2D;
        foreground_info.stCommFrameInfo.u32Width = static_cast<U32>(background.width);
        foreground_info.stCommFrameInfo.u32Height = static_cast<U32>(background.height);
        foreground_info.stCommFrameInfo.ePixelFormat = MPP_PIXEL_FORMAT_RGBA;
        foreground_info.stVFrame.u32PlaneNum = 1;
        foreground_info.stVFrame.u32PlaneStride[0] = static_cast<U32>(foreground_stride);
        foreground_info.stVFrame.u32PlaneSize[0] =
            static_cast<U32>(foreground_stride) * static_cast<U32>(background.height);
        foreground_info.stVFrame.u32Fd[0] = static_cast<U32>(foreground_fd);
        foreground_info.stVFrame.ulPlaneVirAddr[0] =
            reinterpret_cast<UL>(foreground_vir);

        // the engine is driven by ONE thread at a time.
        std::lock_guard<std::mutex> v2d_guard(m_v2d_mutex);

        V2DHandle handle = 0;
        if (V2D_BeginJob(&handle) != 0) {
            return nullptr;
        }

        // ONE task for all the borders.
        const int ret = V2D_AddBoxBordersTask(handle, &background_info, &foreground_info,
                                              &mask_info, &result_info);
        if (ret != 0) {
            V2D_CancelJob(handle);
            return nullptr;
        }
        if (V2D_EndJob(handle) != 0) {
            return nullptr;
        }

        result->color_range = background.color_range;
        result->pts_us = background.pts_us;
        result->key_frame = background.key_frame;

        const auto draw_end = std::chrono::steady_clock::now();
        m_draw_boxes_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(draw_end - draw_begin).count());
        m_draw_boxes_calls++;
        return result;
    }

    // the drawing of the boxes IN PLACE, in the picture of the device.
    //
    // this is the path that removes the rgba overlay for good, and it is
    // the only one that does not need the 2d engine of the vendor.
    //
    // WHY IT WORKS:
    //
    // the buffers of the device are allocated in the dma heap of the kernel
    // (mpp/mpi/sys/dma_alloc.c), and the heap is mmap'ed in the address
    // space of the host with PROT_READ|PROT_WRITE:
    //
    //     void *vir = mmap(NULL, alloc_size, PROT_READ | PROT_WRITE,
    //                       MAP_SHARED, alloc.fd, 0);
    //
    // the cpu can therefore write the pixels of the picture of the device
    // directly, with no copy and no ioctl. the border of a box is a few
    // hundred pixels: the drawing costs a few microseconds.
    //
    // WHY IT IS FASTER THAN THE 2D ENGINE:
    //
    // the 2d engine of the vendor submits every task of a job as a write()
    // on /dev/v2d_dev followed by a wait on the fence of the task
    // (mpp/mpi/v2d/v2d.c, mpp_v2d_submit_task): one box costs five round
    // trips to the kernel (one bitblit and four fills), and the pipeline
    // waits for each one of them. it was measured at 207ms per frame.
    //
    // WHY IT IS CHEAPER THAN THE RGBA OVERLAY:
    //
    // the rgba overlay path costs, per frame and per channel:
    //
    //   - 12MB of memsets (the colour layer, the coverage layer, the rgba),
    //   - 8MB written by the merge of the two layers,
    //   - 8MB copied from the host to the dma memory of the device,
    //   - 3MB read and 3MB written by the 2d engine,
    //   - 48MB of dma memory for the pool of the overlay (6 buffers of 8MB).
    //
    // it was measured at 53ms per frame. the in place drawing costs a few
    // microseconds, and it needs NO dma memory at all.
    //
    // the picture is MODIFIED: the caller must own it exclusively.
    bool vp_mpp_device::draw_boxes_in_place(vp_objects::vp_hw_frame& picture,
                                             const std::vector<vp_hw_box>& boxes) {
        const auto draw_begin = std::chrono::steady_clock::now();
        if (!m_ready) {
            return false;
        }

        // the boxes are converted to the vocabulary of the media layer: the
        // helper of that layer knows the layout of the nv12 planes, and it
        // writes the borders where the picture lies.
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

        if (!vp_media::hw_frame_draw_boxes_nv12(picture, geometry)) {
            return false;
        }

        const auto draw_end = std::chrono::steady_clock::now();
        m_draw_boxes_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(draw_end - draw_begin).count());
        m_draw_boxes_calls++;
        return true;
    }

    // the drawing of the boxes without the rgba overlay.
    //
    // the background is copied in a buffer of the device, and the borders
    // are written directly in that copy.
    //
    // WHY THE COPY IS NEEDED:
    //
    // the picture of the decoder is SHARED: the asynchronous detector reads
    // it in its own thread, and the other branches of the pipeline read it
    // too. the drawing must not touch it.
    //
    // the copy is done by the CPU, through the mapping of the host: it is a
    // memcpy of the two planes of the nv12. it is NOT a picture that comes
    // back to the host: the pixels never leave the dma memory, only the
    // host and the device see them.
    //
    // the cost is 3MB of memory traffic, against the 30MB of the rgba
    // overlay path.
    vp_objects::vp_hw_frame_ptr vp_mpp_device::draw_boxes_without_overlay(
        const vp_objects::vp_hw_frame& background,
        const std::vector<vp_hw_box>& boxes) {
        const auto draw_begin = std::chrono::steady_clock::now();
        if (!m_ready) {
            return nullptr;
        }
        if (background.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return nullptr;
        }
        // the boxes may be EMPTY: the caller wants a copy of the picture it
        // owns exclusively, to write the labels (the text) in it. the copy
        // is the price of the exclusive ownership.

        // the result is a new buffer of the device: the background is left
        // untouched.
        auto result = acquire_buffer(background.width, background.height,
                                     vp_objects::vp_hw_pixel_format::NV12);
        if (result == nullptr) {
            return nullptr;
        }

        // the copy of the two planes.
        //
        // the picture of the device is mapped in the host: the copy is a
        // memcpy from one dma buffer to another one.
        const int luma_stride = background.plane_line_bytes(0);
        const int chroma_stride = background.plane_line_bytes(1);
        const int chroma_height = background.plane_height(1);
        const int chroma_width = background.plane_width(1);

        const uint8_t* source_luma = reinterpret_cast<const uint8_t*>(background.vir_addrs[0]);
        uint8_t* destination_luma = reinterpret_cast<uint8_t*>(result->vir_addrs[0]);
        if (source_luma == nullptr || destination_luma == nullptr) {
            return nullptr;
        }
        for (int y = 0; y < background.height; y++) {
            memcpy(destination_luma + static_cast<size_t>(y) * result->plane_line_bytes(0),
                   source_luma + static_cast<size_t>(y) * luma_stride,
                   static_cast<size_t>(background.width));
        }

        // the chroma plane.
        const uint8_t* source_chroma = nullptr;
        if (background.vir_addrs.size() > 1 && background.vir_addrs[1] != nullptr) {
            source_chroma = reinterpret_cast<const uint8_t*>(background.vir_addrs[1]);
        } else {
            source_chroma = source_luma + background.plane_offset(1);
        }
        uint8_t* destination_chroma = reinterpret_cast<uint8_t*>(result->vir_addrs[1]);
        if (source_chroma == nullptr || destination_chroma == nullptr) {
            return nullptr;
        }
        for (int y = 0; y < chroma_height; y++) {
            memcpy(destination_chroma + static_cast<size_t>(y) * result->plane_line_bytes(1),
                   source_chroma + static_cast<size_t>(y) * chroma_stride,
                   static_cast<size_t>(chroma_width) * 2);
        }

        // the borders, written where the copy lies.
        if (!draw_boxes_in_place(*result, boxes)) {
            return nullptr;
        }

        result->color_range = background.color_range;
        result->pts_us = background.pts_us;
        result->key_frame = background.key_frame;

        const auto draw_end = std::chrono::steady_clock::now();
        m_draw_boxes_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(draw_end - draw_begin).count());
        m_draw_boxes_calls++;
        return result;
    }

    // the drawing of the labels (the text) in the picture of the device.
    //
    // the text is rasterized on the host, ONCE per label (the result is
    // cached by the osd node), and it is written in the picture of the
    // device where it lies.
    //
    // the picture of the device is mmap'ed in the address space of the host
    // (the dma heap of the kernel), so the cpu can write the pixels of the
    // picture directly.
    //
    // the cost is the few thousand pixels of the labels: about 5KB of memory
    // traffic per label, against the 30MB of the full screen rgba overlay
    // that the historical path builds and uploads at every frame.
    bool vp_mpp_device::draw_labels(vp_objects::vp_hw_frame& picture,
                                    const std::vector<vp_hw_label>& labels) {
        const auto draw_begin = std::chrono::steady_clock::now();
        if (!m_ready) {
            return false;
        }
        if (labels.empty()) {
            return false;
        }
        if (picture.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            // the blit only knows the nv12.
            return false;
        }

        for (const auto& label : labels) {
            if (label.bitmap.empty()) {
                continue;
            }
            if (!label.nv12.empty() && vp_media::hw_frame_blit_label_nv12(
                    picture, label.nv12, label.x, label.y)) {
                // fast path: nv12 native, no conversion.
            } else if (!vp_media::hw_frame_blit_bgr_nv12(picture, label.bitmap,
                                                  label.x, label.y)) {
                return false;
            }
        }

        m_draw_boxes_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now() - draw_begin).count());
        m_draw_boxes_calls++;
        m_label_draw_calls++;
        return true;
    }

    // the ZERO COPY drawing of the boxes.
    //
    // WHY IT IS POSSIBLE:
    //
    // the picture of the decoder is MAPPED in the address space of the host
    // (the dma heap of the kernel is mmap'ed PROT_READ|PROT_WRITE, see
    // mpp/mpi/sys/dma_alloc.c), so the cpu can write the pixels of the
    // picture where they lie.
    //
    // the picture is SHARED: the asynchronous detector reads it in its own
    // thread while the drawing happens. the LEASE of the pixels of the
    // frame (see vp_hw_frame::vp_hw_pixel_lease) is what makes the two
    // safe:
    //
    //   - the detector takes the lease in the SHARED role while it reads
    //     the picture,
    //   - this method takes it in the EXCLUSIVE role while it writes the
    //     borders.
    //
    // the two never overlap. the cost is the WAIT of the detector, and it
    // is a few microseconds: the borders are a few hundred pixels.
    //
    // WHY IT MATTERS:
    //
    // the copy of the path above is 3.1MB of memcpy per frame, per
    // channel. at 30fps and 5 channels that is 465MB/s of memory traffic
    // for NOTHING: the pixels are copied and then only a few hundred of
    // them are changed. here the traffic is the few hundred pixels.
    bool vp_mpp_device::draw_boxes_zero_copy(vp_objects::vp_hw_frame& picture,
                                              const std::vector<vp_hw_box>& boxes,
                                              bool wait_for_readers) {
        const auto draw_begin = std::chrono::steady_clock::now();
        if (!m_ready) {
            return false;
        }
        if (boxes.empty()) {
            return false;
        }
        if (picture.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            // the in place drawing only knows the nv12.
            return false;
        }

        // the lease of the pixels: it is the coordination with the readers
        // of the picture (the detector).
        auto lease = picture.pixel_lease();
        if (lease == nullptr) {
            return false;
        }

        if (wait_for_readers) {
            lease->acquire_exclusive();
        }
        else if (!lease->try_exclusive()) {
            // a reader holds the pixels: the caller does not want to wait,
            // it falls back to the path that copies.
            return false;
        }

        // the drawing is done with the lease held: no reader can see the
        // picture while the borders are written.
        //
        // the lease is released whatever the result is: a failed drawing
        // must not leave the readers waiting forever.
        const bool drawn = draw_boxes_in_place(picture, boxes);
        lease->release_exclusive();

        if (!drawn) {
            return false;
        }

        m_zero_copy_draw_calls++;
        m_zero_copy_draw_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now() - draw_begin).count());
        return true;
    }

    // the drawing of the boxes AND the labels, in the picture of the
    // decoder, without any copy, under ONE lease.
    //
    // WHY THE TWO DRAWINGS ARE DONE TOGETHER:
    //
    // the picture of the decoder is shared with the asynchronous detector,
    // which reads it in its own thread. the lease is what makes the two
    // safe. if the boxes and the labels were drawn in two calls, the lease
    // would be released between them, and the detector could read the
    // picture while the text is written in it: the picture would show HALF
    // of the text.
    bool vp_mpp_device::draw_boxes_and_labels_zero_copy(
        vp_objects::vp_hw_frame& picture,
        const std::vector<vp_hw_box>& boxes,
        const std::vector<vp_hw_label>& labels,
        bool wait_for_readers) {
        const auto draw_begin = std::chrono::steady_clock::now();
        if (!m_ready) {
            return false;
        }
        if (picture.pixel_format != vp_objects::vp_hw_pixel_format::NV12) {
            return false;
        }

        // the lease of the pixels: it is the coordination with the readers
        // of the picture (the detector).
        auto lease = picture.pixel_lease();
        if (lease == nullptr) {
            return false;
        }

        // the wait for the lease is measured SEPARATELY: it is not work,
        // the thread is asleep while it waits.
        const auto lease_begin = std::chrono::steady_clock::now();
        if (wait_for_readers) {
            lease->acquire_exclusive();
        }
        else if (!lease->try_exclusive()) {
            // a reader holds the pixels: the caller does not want to wait,
            // it falls back to the path that copies.
            return false;
        }
        const auto lease_end = std::chrono::steady_clock::now();

        bool drawn = true;

        // the borders of the boxes.
        uint64_t box_draw_us = 0;
        uint64_t box_draw_cpu_us = 0;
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
            const auto box_begin = std::chrono::steady_clock::now();
            const uint64_t box_cpu_begin = vp_utils::thread_cpu_us();
            drawn = vp_media::hw_frame_draw_boxes_nv12(picture, geometry);
            box_draw_cpu_us = vp_utils::thread_cpu_us() - box_cpu_begin;
            box_draw_us = static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::microseconds>(
                    std::chrono::steady_clock::now() - box_begin).count());
        }

        // the text of the labels: it is written in the SAME lease.
        uint64_t label_blit_us = 0;
        uint64_t label_blit_cpu_us = 0;
        uint64_t label_pixels = 0;
        uint64_t label_blits = 0;
        if (drawn && !labels.empty()) {
            const auto label_begin = std::chrono::steady_clock::now();
            const uint64_t label_cpu_begin = vp_utils::thread_cpu_us();
            for (const auto& label : labels) {
                if (label.bitmap.empty()) {
                    continue;
                }
                label_pixels += static_cast<uint64_t>(label.bitmap.cols) *
                                static_cast<uint64_t>(label.bitmap.rows);
                label_blits++;
                if (label.nv12.empty() || !vp_media::hw_frame_blit_label_nv12(
                        picture, label.nv12, label.x, label.y)) {
                    if (!vp_media::hw_frame_blit_bgr_nv12(picture, label.bitmap,
                                                          label.x, label.y)) {
                        drawn = false;
                        break;
                    }
                }
            }
            label_blit_cpu_us = vp_utils::thread_cpu_us() - label_cpu_begin;
            label_blit_us = static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::microseconds>(
                    std::chrono::steady_clock::now() - label_begin).count());
            if (drawn) {
                m_label_draw_calls++;
            }
        }

        // the lease is released whatever the result is: a failed drawing
        // must not leave the readers waiting forever.
        lease->release_exclusive();

        if (!drawn) {
            return false;
        }

        m_zero_copy_draw_calls++;
        m_zero_copy_draw_us += static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now() - draw_begin).count());

        // the breakdown: the wait for the lease is separated from the
        // drawing itself.
        //
        // the whole struct is written under the lock: the report reads it from
        // another thread, and a field-by-field write would let it see the
        // numbers of two different frames.
        {
            std::lock_guard<std::mutex> guard(m_timing_mutex);
            m_last_zero_copy_timing.lease_wait_us = static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::microseconds>(
                    lease_end - lease_begin).count());
            m_last_zero_copy_timing.box_draw_us = box_draw_us;
            m_last_zero_copy_timing.label_blit_us = label_blit_us;
            m_last_zero_copy_timing.label_blit_cpu_us = label_blit_cpu_us;
            m_last_zero_copy_timing.box_draw_cpu_us = box_draw_cpu_us;
            m_last_zero_copy_timing.label_pixels = label_pixels;
            m_last_zero_copy_timing.label_blits = label_blits;
            m_last_zero_copy_timing.total_us = m_last_zero_copy_timing.lease_wait_us +
                                               box_draw_us + label_blit_us;
        }
        return true;
    }
}
#endif // VP_WITH_MPP
