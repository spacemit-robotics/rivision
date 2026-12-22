#include "vp/nodes/media/vp_mpp_vdec_node.h"

#ifdef VP_WITH_MPP

#include <algorithm>
#include <atomic>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <thread>

extern "C" {
#include "sys/sys_api.h"
#include "sys/vb_api.h"
#include "vdec/vdec_api.h"
}

// the probe of the v4l2 devices of the board.
//
// the sdk exports it: it walks the /dev/video* nodes and it looks for a
// device that can turn a stream into frames (or the other way around).
// it is the ONLY reliable way to know whether the hardware codecs are
// really there: the sdk itself prints an error and keeps going when the
// device is missing, so the module can be "initialised" on a machine that
// has no board at all.
extern "C" BOOL check_v4l2_linlonv5v7();

#include "vp/nodes/media/vp_media_hw_frame.h"
#include "vp/nodes/media/vp_media_nal.h"
#include "vp/nodes/media/vp_mpp_runtime.h"
#include "vp/utils/vp_utils.h"
#include "vp/utils/logger/vp_logger.h"

namespace vp_nodes {

    // the annex-b start code, it is the delimiter of the nal units.
    //
    // the decoder needs it: the parameter sets that are injected in band
    // must be prefixed by it, otherwise the decoder does not recognise them.
    static const uint8_t VP_MPP_START_CODE[4] = {0x00, 0x00, 0x00, 0x01};

    // -------------------------------------------------------------------
    // THE PROBE OF THE KEY FRAMES (the adaptive GOP mode).
    // -------------------------------------------------------------------
    //
    // the GOP mode of the skip only works if the stream PRODUCES key
    // frames.  a stream that sends one idr at the start and then only
    // non idr frames would publish nothing at all.
    //
    // the number of key frames that are waited before the GOP mode is
    // declared usable.  it is small: the purpose is not to measure the
    // gop of the stream, it is to find out whether there is one.
    //
    // it was measured on the board (2026-11-25) that the rtsp server of
    // the test bench sends ONE idr per stream at the start and then
    // only non idr frames (cam9: 124 non idr and 1 idr in 4 seconds).
    // with a probe of two key frames, such a stream falls back on the
    // frame mode after its start, and it publishes normally.
    static const int GOP_KEYFRAME_PROBE = 2;

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_node::apply_vdec_buf_count
    // ---------------------------------------------------------------------------
    //
    // it sets the number of the output buffers of the decoder, BEFORE the
    // sdk is initialised.
    //
    // WHY IT EXISTS (the T5.7 fix):
    //
    // the pool of the output buffers of a channel is a pool of CMA, and
    // the CMA of the board is 512 MiB.  the twelve cameras of the go2rtc
    // server hold 495 MiB of it with the default of the sdk (8 blocks):
    // there is nothing left for the recovery of a stream, and a stream
    // that dies cannot be rebuilt.
    //
    // the knob of the sdk is the environment variable MPP_VDEC_BUF_CNT
    // (see mpi/vdec/vdec_api.c of the sdk of the vendor: the function
    // vdec_get_buf_cnt reads it, and it accepts a value between 2 and 64).
    //
    // WHY IT IS SET HERE AND NOT IN THE CONFIGURATION OF THE SDK:
    //
    // the sdk reads the environment when it creates the pool of a
    // channel, and it reads it EVERY TIME (there is no cached value):
    // the variable is therefore only a DEFAULT here, and the caller can
    // override it with the environment.
    //
    // it is set ONCE (the first time), because the environment of the
    // process is a global thing: changing it in the middle of the life of
    // the pipeline would make the channels of the same process use
    // different pool sizes, and the accounting of the CMA would become
    // meaningless.
    static void apply_vdec_buf_count(int count) {
        if (count < 2 || count > 64) {
            return;
        }
        // the environment of the caller wins: the sdk and the operator
        // know better than the default of the node.
        if (std::getenv("MPP_VDEC_BUF_CNT") != nullptr) {
            return;
        }
        const std::string value = std::to_string(count);
        setenv("MPP_VDEC_BUF_CNT", value.c_str(), 1);
        VP_INFO(vp_utils::string_format(
            "[mpp] the pool of the output buffers of the decoder holds %d "
            "blocks (MPP_VDEC_BUF_CNT): the CMA of the board is a shared "
            "resource and the twelve streams need less than the default of "
            "the sdk", count));
    }

    // the codec of the media layer, in the vocabulary of the sdk.
    static MppStreamCodecType to_mpp_codec(vp_media::vp_codec_type codec) {
        switch (codec) {
        case vp_media::vp_codec_type::h264: return MPP_STREAM_CODEC_H264;
        case vp_media::vp_codec_type::h265: return MPP_STREAM_CODEC_H265;
        case vp_media::vp_codec_type::mjpeg: return MPP_STREAM_CODEC_MJPEG;
        default: return MPP_STREAM_CODEC_UNKNOWN;
        }
    }

    // the codec of the sdk, in the vocabulary of the media layer.
    static vp_media::vp_codec_type from_mpp_codec(MppStreamCodecType codec) {
        switch (codec) {
        case MPP_STREAM_CODEC_H264: return vp_media::vp_codec_type::h264;
        case MPP_STREAM_CODEC_H265: return vp_media::vp_codec_type::h265;
        case MPP_STREAM_CODEC_MJPEG: return vp_media::vp_codec_type::mjpeg;
        default: return vp_media::vp_codec_type::unknown;
        }
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_module
    // ---------------------------------------------------------------------------

    std::shared_ptr<vp_mpp_vdec_module> vp_mpp_vdec_module::acquire() {
        auto& runtime = vp_mpp_runtime::instance();
        if (!runtime.acquire_vdec()) {
            VP_ERROR(vp_utils::string_format("[mpp] cannot acquire the decoder module: %s",
                                              runtime.last_error().c_str()));
            return nullptr;
        }
        return std::shared_ptr<vp_mpp_vdec_module>(new vp_mpp_vdec_module());
    }

    vp_mpp_vdec_module::~vp_mpp_vdec_module() {
        vp_mpp_runtime::instance().release_vdec();
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_channel
    // ---------------------------------------------------------------------------

    std::shared_ptr<vp_mpp_vdec_channel> vp_mpp_vdec_channel::create(
        const std::shared_ptr<vp_mpp_vdec_module>& module,
        const void* channel_attributes,
        int buf_count) {
        if (!module || channel_attributes == nullptr) {
            return nullptr;
        }

        const auto* attributes =
            static_cast<const VdecChnAttr*>(channel_attributes);

        // the size of the pool of the output buffers is set BEFORE the
        // channel is created: the sdk reads it when it creates the pool
        // (see the note of apply_vdec_buf_count).
        apply_vdec_buf_count(buf_count);

        // the channel id comes from the pool of the runtime: a channel is
        // used by one node at a time.
        const int channel_id = vp_mpp_runtime::instance().acquire_vdec_channel();
        if (channel_id < 0) {
            VP_ERROR(vp_utils::string_format("[mpp] no decoder channel is free"));
            return nullptr;
        }

        int ret = VDEC_CreateChn(channel_id, attributes);
        if (ret != ERR_VDEC_OK) {
            VP_ERROR(vp_utils::string_format("[mpp] VDEC_CreateChn(%d) failed: %d",
                                              channel_id, ret));
            vp_mpp_runtime::instance().release_vdec_channel(channel_id);
            return nullptr;
        }

        ret = VDEC_EnableChn(channel_id);
        if (ret != ERR_VDEC_OK) {
            VP_ERROR(vp_utils::string_format("[mpp] VDEC_EnableChn(%d) failed: %d",
                                              channel_id, ret));
            VDEC_DestroyChn(channel_id);
            vp_mpp_runtime::instance().release_vdec_channel(channel_id);
            return nullptr;
        }

        VP_INFO(vp_utils::string_format("[mpp] the decoder channel %d is enabled", channel_id));
        return std::shared_ptr<vp_mpp_vdec_channel>(
            new vp_mpp_vdec_channel(channel_id, module));
    }

    vp_mpp_vdec_channel::~vp_mpp_vdec_channel() {
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            if (m_closed) {
                return;
            }
            m_closed = true;
        }

        // the channel is disabled and destroyed here. it is safe: every
        // frame of the channel holds a reference on this holder, so the
        // holder is alive as long as a frame is alive, and the frames have
        // already given their dma buffers back.
        if (m_channel_id >= 0) {
            VDEC_DisableChn(m_channel_id);
            VDEC_DestroyChn(m_channel_id);
            vp_mpp_runtime::instance().release_vdec_channel(m_channel_id);
            VP_INFO(vp_utils::string_format("[mpp] the decoder channel %d is released",
                                              m_channel_id));
        }
    }

    void vp_mpp_vdec_channel::release_frame(unsigned long buffer_id) {
        std::lock_guard<std::mutex> guard(m_mutex);

        if (m_closed || m_channel_id < 0 || buffer_id == 0) {
            return;
        }
        // the dma buffer of the frame is given back to the decoder: the
        // pool may then reuse it for the next picture.
        VDEC_ReleaseFrame(m_channel_id, buffer_id);
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_channel::acquire_frame
    // ---------------------------------------------------------------------------
    //
    // it is called when a frame of the decoder is published: the frame holds
    // a dma buffer of the pool of the channel, and it will hold it until the
    // last reference to the frame disappears.
    //
    // the counter is what makes the DRAIN possible: it is the exact number
    // of the dma buffers of the pool that the channel still holds.
    void vp_mpp_vdec_channel::acquire_frame() {
        std::lock_guard<std::mutex> guard(m_mutex);
        m_live_frames++;
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_channel::release_frame_slot
    // ---------------------------------------------------------------------------
    //
    // it is called when a frame of the decoder has given its dma buffer
    // back: the pool of the channel is one buffer closer to being released.
    void vp_mpp_vdec_channel::release_frame_slot() {
        std::lock_guard<std::mutex> guard(m_mutex);
        if (m_live_frames > 0) {
            m_live_frames--;
        }
        // the waiter of the drain is woken up: it may be able to finish.
        m_drain_cv.notify_all();
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_channel::live_frames
    // ---------------------------------------------------------------------------
    int vp_mpp_vdec_channel::live_frames() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return m_live_frames;
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_channel::wait_drained
    // ---------------------------------------------------------------------------
    //
    // it waits until every frame of the channel has been given back.
    //
    // WHY THE WAIT IS BOUNDED:
    //
    // a frame may legitimately live for a long time (a slow consumer that
    // holds the picture in its queue).  the wait must therefore be bounded,
    // and the caller must be prepared to continue when the timeout expires:
    // the new channel is then created while the old one is still alive, and
    // the transient double allocation happens — but it happens ONCE and
    // with a bounded cost, instead of forever.
    bool vp_mpp_vdec_channel::wait_drained(int timeout_ms) {
        std::unique_lock<std::mutex> lock(m_mutex);

        if (m_live_frames <= 0) {
            return true;
        }

        const auto deadline = std::chrono::steady_clock::now() +
                              std::chrono::milliseconds(std::max(0, timeout_ms));
        while (m_live_frames > 0) {
            const auto now = std::chrono::steady_clock::now();
            if (now >= deadline) {
                return false;
            }
            m_drain_cv.wait_until(lock, deadline);
        }
        return true;
    }

    // ===================================================================
    // A NOTE ON THE RECOVERY OF THE CHANNEL (it is kept here, next to the
    // code of the channel, because it is the documentation of the three
    // operations that the sdk offers to recover a channel).
    // ===================================================================
    //
    // there are THREE ways to recover a channel in this sdk, and NONE of
    // them is safe on its own.  this is the summary of the whole
    // investigation, and it is the reason the rebuild is used.
    //
    // ------------------------------------------------------------------
    // 1. VDEC_Flush: it corrupts the pools of the WHOLE PROCESS.
    // ------------------------------------------------------------------
    //
    //   mpi/vdec/vdec_api.c:
    //     S32 VDEC_Flush(S32 s32ChnId) {
    //         ...
    //         S32 ret = vdec_ctx_flush(pChn->pOldCtx);
    //         vdec_requeue_ext_buffers(pChn);   // <-- the dangerous one
    //         ...
    //     }
    //
    //   the buffers of the pool of the decoder are PROCESS WIDE (the vb
    //   module is a per-process singleton), and the list of the external
    //   buffers is not the list of ONE channel: the flush of the channel 1
    //   re-queues the buffers of the channels 0, 2, 3 and 4 as well.
    //
    //   the buffers that are re-queued are the ones that were ALREADY
    //   given back (the application released them with VDEC_ReleaseFrame):
    //   the vb module then counts the references of a block that is already
    //   free, and it reports a DOUBLE RELEASE:
    //
    //     [VB][ERR] VB_RefAdd:997 RefAdd on free block handle 0x20002
    //     [VB][ERR] vb_release_ref_locked:546 double release on handle 0x20002
    //
    //   the block is corrupted for ever, and the channel that owns it
    //   decodes GARBAGE: the pictures repeat the content of the old ones
    //   (the 1-2-3, 2-3-4, 3-4-5 pattern of the client).
    //
    //   the measurement on the board is conclusive: every log that has a
    //   flush has the double release, and every log that has none is clean
    //   (flush=0 -> 0 error, flush=122 -> 5852233 errors).
    //
    // ------------------------------------------------------------------
    // 2. VDEC_Reset: it leaves the decoder WITHOUT ANY OUTPUT BUFFER.
    // ------------------------------------------------------------------
    //
    //   mpi/vdec/vdec_api.c:
    //     S32 VDEC_Reset(S32 s32ChnId) {
    //         ...
    //         S32 ret = vdec_ctx_reset(pChn->pOldCtx);   // <-- NO requeue!
    //         ...
    //     }
    //
    //   al/vcodec/linlonv5v7/linlonv5v7_dec.c:
    //     S32 al_dec_reset(ALBaseContext *ctx) {
    //         handleFlush(context->stCodec, MPP_FALSE);
    //         ...
    //     }
    //
    //   al/vcodec/linlonv5v7/linlonv5v7_codec.c:
    //     void handleFlush(Codec *codec, BOOL eof) {
    //         streamoff(codec->stInputPort);
    //         streamoff(codec->stOutputPort);      // <-- the buffers are DROPPED
    //         streamon(codec->stInputPort);
    //         usleep(5000);
    //         streamon(codec->stOutputPort);
    //         if (getPortBufferType(codec->stOutputPort) != MPP_FRAME_BUFFERTYPE_DMABUF_EXTERNAL) {
    //             queueBuffers(codec->stOutputPort, MPP_FALSE);   // <-- SKIPPED!
    //         }
    //     }
    //
    //   the streamoff of the OUTPUT port drops EVERY external buffer from
    //   the queue of the v4l2 driver, and the re-queue is SKIPPED, because
    //   the port is in the DMABUF_EXTERNAL mode (the buffers belong to the
    //   video buffer module, and the mpi layer is the one that queues
    //   them).
    //
    //   the decoder is therefore left with ZERO output buffer: it cannot
    //   decode a single picture, for ever.  the measured log is exact:
    //
    //     [MPP-DEBUG] streamoff:631 Stream off 1795056658694
    //     [MPP-DEBUG] streamon:619  Stream on 1795056658806
    //     [MPP-ERROR] dequeueBuffer:544 Failed to dequeue buffer. type=9, memory=4 errno=22 (Invalid argument)
    //     [MPP-DEBUG] al_dec_reset:878 Reset finish ========================================
    //
    //   the dequeue fails with EINVAL because there is no buffer to dequeue.
    //
    //   NOTE THE CONTRAST WITH THE FLUSH: the flush does the SAME
    //   streamoff, BUT it calls vdec_requeue_ext_buffers afterwards, which
    //   puts the external buffers BACK in the decoder.  the flush is
    //   therefore CORRECT on this point, and it is WRONG on the point of
    //   the double release.  the reset is WRONG on the point of the
    //   buffers (it never re-queues them at all).
    //
    // ------------------------------------------------------------------
    // 3. THE REBUILD (destroy the channel and create it again).
    // ------------------------------------------------------------------
    //
    //   it is the ONLY operation that leaves the decoder with a usable
    //   output queue, so it is the one that is used.
    //
    //   it costs one pool slot of the video buffer module, and the slots
    //   are a FIXED RESOURCE (16 on the k3):
    //
    //     [VB][ERR] VB_CreatePool: no free pool slot, max=16
    //     [MPP-ERROR] vdec_create_ext_pool_size: VB_CreatePool failed
    //     [MPP-ERROR] VDEC_EnableChn: vdec_create_ext_pool failed
    //
    //   the old pool is only released when the LAST frame that holds one of
    //   its buffers disappears, and the frames that are in flight in the
    //   pipeline hold them for a long time: a rebuild therefore LEAKS a
    //   pool, and the streams die when the slots are exhausted.
    //
    //   THE LEAK IS CONTROLLED BY TWO THINGS:
    //
    //     - the BACKOFF of the watchdog (the timeout is doubled at every
    //       firing, up to a ceiling): a dead stream is retried less and
    //       less often, so the number of pools that are alive at the same
    //       time stays bounded,
    //     - the QUOTA of the held pictures (see acquire_frame_slot): the
    //       frames that hold the buffers of the old pool are released
    //       PROMPTLY, because the pipeline cannot pile them up.
    //
    // ===================================================================

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_node::rebuild_mutex
    // ---------------------------------------------------------------------------
    //
    // the GLOBAL lock of the rebuilds of the channels.
    //
    // WHY IT EXISTS (the P0 fix):
    //
    // the video buffer module of the board has SIXTEEN pool slots, and a
    // decoder channel owns one of them for the whole life of the channel.
    // the five cameras use fourteen of them in the steady state (five
    // decoders, five encoders, three pools of the 2d engine and one
    // internal pool), so there are only TWO free slots.
    //
    // a rebuild destroys a channel and creates it again: it needs a free
    // slot while the old one is not released yet (the old pool is only
    // released when every frame that held one of its buffers has
    // disappeared).  two channels that are rebuilt at the same time would
    // need two free slots, and the third one would fail:
    //
    //   [VB][ERR] VB_CreatePool:787 no free pool slot, max=16
    //
    // the rebuilds are therefore taken one at a time, and the cameras wait
    // for their turn.  the wait is short: the rebuild is a destroy and a
    // create, it takes a few milliseconds.
    std::mutex& vp_mpp_vdec_node::rebuild_mutex() {
        static std::mutex instance;
        return instance;
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_node::acquire_frame_slot
    // ---------------------------------------------------------------------------
    //
    // it reserves ONE place in the quota of the pictures that this channel
    // holds.
    //
    // WHY THE QUOTA EXISTS (the P6 fix, the fix of the DEADLOCK):
    //
    // the decoder has a FIXED pool of output buffers (20 on the k3).  a
    // buffer of that pool comes back to the decoder only when the LAST
    // reference to the frame that holds it disappears.
    //
    // the application holds those frames in MANY places at the same time:
    // the queues of the nodes, the queue of the pictures in flight of the
    // encoder (8), the queue of the shared batch detector, the depth
    // queue of the sdk...
    //
    // when the application holds more pictures than the pool has buffers,
    // the decoder has NO FREE OUTPUT BUFFER: it decodes NOTHING, and it
    // stops consuming its input queue, which fills up.  the feeder then
    // gets ERR_VDEC_INPUT_FULL for ever, and the stream is DEAD:
    //
    //   queue: in 12, out 0, venc 0 | fps: decode 0, encode 0
    //
    // the quota is therefore STRICTLY SMALLER than the pool of the
    // decoder, so that the decoder always has free buffers.
    //
    // it waits for a place when the quota is full (the pipeline is
    // releasing the pictures), but it does NOT wait for ever: after a
    // bound, the picture is dropped, so that the decoder keeps running
    // and the picture that is late does not pile up.
    bool vp_mpp_vdec_node::acquire_frame_slot(uint32_t& generation) {
        const int limit = std::max(1, m_config.max_held_frames);

        std::unique_lock<std::mutex> lock(m_quota_mutex);

        // the quota is full: the application holds too many pictures of
        // this channel, and the decoder is about to run out of output
        // buffers.
        if (m_held_frames >= limit) {
            // it waits for the pipeline to release a picture.  the bound is
            // short: a picture that is waited for too long is late, and a
            // late picture is worth less than a running decoder.
            m_quota_cv.wait_for(lock, std::chrono::milliseconds(100),
                                [this, limit]() { return m_held_frames < limit; });
            if (m_held_frames >= limit) {
                return false;
            }
        }

        m_held_frames++;
        // the generation of the channel is returned: the release of the
        // frame is counted against the generation it was reserved in.
        generation = m_generation;
        return true;
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_node::release_frame_slot
    // ---------------------------------------------------------------------------
    //
    // it gives back a place in the quota of the pictures that this channel
    // holds, and it wakes the publisher up.
    //
    // it is called when the frame that held the picture disappears: the
    // release side of the reserve of acquire_frame_slot.
    //
    // WHY THE GENERATION MATTERS (the P0 fix):
    //
    // the frames of the OLD generation are still alive when the channel is
    // rebuilt (a rebuild drops the pending pictures, but the frames that
    // the pipeline holds keep their dma buffers until they disappear).
    //
    // the resynchronisation RESETS the counter (m_held_frames = 0) because
    // the frames of the old generation are gone: they are the only ones
    // that counted.  but they are NOT gone: the pipeline still holds them,
    // and their owner calls THIS function when they finally disappear.
    //
    // the OLD code then DECREMENTED the counter of the NEW generation: the
    // counter went NEGATIVE, the quota stopped being a bound, and the
    // application held more pictures than the pool of the decoder has
    // buffers.  the decoder ran out of output buffers, it stopped consuming
    // its input queue, and the feeder got ERR_VDEC_INPUT_FULL for ever:
    // the lost access units, the resynchronisations, the rebuilds, and the
    // mosaics were all the consequence of a counter that was off by the
    // number of the frames of the previous generation.
    //
    // the generation makes the release EXACT: a frame of a previous
    // generation gives back nothing (its place was already given back by
    // the reset), and a frame of the current generation gives back its
    // place exactly once.
    void vp_mpp_vdec_node::release_frame_slot(uint32_t generation) {
        {
            std::lock_guard<std::mutex> guard(m_quota_mutex);
            // the frame belongs to a previous generation: its place was
            // already given back when the channel was rebuilt.
            if (generation != m_generation) {
                return;
            }
            if (m_held_frames > 0) {
                m_held_frames--;
            }
        }
        m_quota_cv.notify_one();
    }

    // ---------------------------------------------------------------------------
    // vp_mpp_vdec_node
    // ---------------------------------------------------------------------------

    vp_mpp_vdec_node::vp_mpp_vdec_node(std::string node_name,
                                       int channel_index,
                                       std::string rtsp_url,
                                       float resize_ratio,
                                       vp_mpp_vdec_config config):
        vp_hw_src_node(node_name, channel_index, resize_ratio),
        m_rtsp_url(std::move(rtsp_url)),
        m_config(config) {
        VP_INFO(vp_utils::string_format("[%s] mpp hardware rtsp source, url=>%s",
                                        node_name.c_str(), m_rtsp_url.c_str()));
        // the controller of the rate: it is built with the bounds of the
        // configuration, and it starts at the maximum (the camera rate) so
        // that the first periods PROBE the capacity from above.
        if (m_config.adaptive_rate) {
            vp_utils::vp_rate_controller_config controller_config;
            controller_config.min_fps = m_config.adaptive_min_fps;
            controller_config.max_fps = m_config.adaptive_max_fps;
            controller_config.initial_fps = m_config.adaptive_max_fps;
            controller_config.increase_step = m_config.adaptive_increase_step;
            controller_config.decrease_factor = m_config.adaptive_decrease_factor;
            controller_config.period_ms = m_config.adaptive_period_ms;
            controller_config.saturation_share = m_config.adaptive_saturation_share;
            controller_config.idle_share = m_config.adaptive_idle_share;
            m_rate_controller = vp_utils::vp_rate_controller(controller_config);
            m_adaptive_fps = controller_config.initial_fps;
            VP_INFO(vp_utils::string_format(
                "[%s] the adaptive rate is ON: the bounds are %.1f..%.1f fps, the "
                "period is %d ms",
                node_name.c_str(), m_config.adaptive_min_fps,
                m_config.adaptive_max_fps, m_config.adaptive_period_ms));
        }
        this->initialized();
    }

    vp_mpp_vdec_node::~vp_mpp_vdec_node() {
        deinitialized();
        // the feeder is stopped here: it owns the rtsp client and the
        // decoder channel, and it must not touch them while the node is
        // being destroyed.
        stop_feeder();
        close_stream();
        // the channel is released AFTER the stream is closed: the frames
        // that are still in flight give their buffers back when the channel
        // is destroyed.
        m_channel.reset();
        m_module.reset();
    }

    // the loop of the node.
    //
    // it ONLY drains the pictures the decoder has produced.  the access
    // units are read and sent to the decoder by the feeder (see
    // feeder_run below): the two are decoupled so that the decoder is never
    // starved of access units while a picture is being waited for.
    void vp_mpp_vdec_node::handle_run() {
        // the feeder is started here: it owns the rtsp client and the
        // decoder channel.
        start_feeder();

        while (alive) {
            gate.knock();

            // the depth of the input queue of the decoder.
            //
            // it answers the question "is the loop limited by the arrival of
            // the packets or by the decoder itself?": a queue that grows is
            // the proof that the decoder is the bottleneck, a queue that
            // stays empty is the proof that the loop waits for the packets.
            {
                std::shared_ptr<vp_mpp_vdec_channel> channel;
                {
                    std::lock_guard<std::mutex> guard(m_stream_mutex);
                    channel = m_channel;
                }
                if (channel) {
                    VdecChnStatus status;
                    memset(&status, 0, sizeof(status));
                    if (VDEC_QueryStatus(channel->channel_id(), &status) == ERR_VDEC_OK) {
                        std::lock_guard<std::mutex> guard(m_stat_mutex);
                        m_pending_stream_frames = status.u32LeftStreamFrames;
                        m_pending_decoded_frames = status.u32LeftDecodedFrames;
                    }
                }
            }

            // publish the decoded pictures.
            const auto publish_begin = std::chrono::steady_clock::now();
            //
            // THE PUBLISH IS PROTECTED (the teardown fix).
            //
            // WHY:
            //
            // this loop OVERRIDES the loop of the base class, and the loop
            // of the base class wraps the handlers in a try/catch.  this
            // one did not: an exception raised by the publication (a
            // device that fails in the middle of the teardown, a buffer
            // that the sdk refuses) left the thread of the node, and
            // std::terminate() killed the whole process.
            //
            // the counters are still updated when the publication fails:
            // a failure of the publication is a drop of the picture, and
            // the pipeline must go on.
            vp_publish_outcome outcome = vp_publish_outcome::dropped;
            try {
                outcome = publish_next_frame();
            }
            catch (const std::exception& e) {
                VP_WARN(vp_utils::string_format(
                    "[%s] the publication of the picture failed: %s",
                    node_name.c_str(), e.what()));
            }
            catch (...) {
                VP_WARN(vp_utils::string_format(
                    "[%s] the publication of the picture failed with an unknown error",
                    node_name.c_str()));
            }
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                m_publish_us += static_cast<uint64_t>(std::chrono::duration_cast<
                    std::chrono::microseconds>(std::chrono::steady_clock::now() - publish_begin).count());
            }
            if (outcome == vp_publish_outcome::dropped) {
                // the decoder gave a picture back and it was NOT published:
                // this is a REAL drop (a picture without a geometry, or an
                // error of the sdk).
                //
                // it is NOT the same thing as a timeout: a timeout means the
                // decoder had no picture YET, which is the normal behaviour
                // of a pipeline that decodes in real time.  counting the
                // timeouts as drops made the statistic meaningless (it
                // showed hundreds of thousands of "drops" for a stream
                // that never dropped anything, and it hid the real drops
                // in the noise).
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                m_decoder_drops++;
            }
            else if (outcome == vp_publish_outcome::idle) {
                // the decoder had no picture yet: it is a wait, not a drop.
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                m_decoder_idle_polls++;
            }
            // the outcome "decimated" is NOT a fault: the picture was
            // dropped ON PURPOSE by the L1 (the decimate mode of the
            // skip, the G-13 fix), and it is counted by
            // m_decimated_pictures.  it must not pollute the counter of
            // the real drops.

            // ------------------------------------------------------------------
            // THE WATCHDOG OF THE SOURCE.
            // ------------------------------------------------------------------
            //
            // it is checked here, at the end of the loop of the node: the
            // loop is the one that runs all the time, whatever the state
            // of the decoder is.
            //
            // it is a no-op when the source publishes pictures (the check
            // is the comparison of two timestamps).
            check_watchdog();
        }

        // the feeder is stopped before the node goes away.
        stop_feeder();

        // send dead flag for dispatch_thread
        this->out_queue.push(nullptr);
    }

    // the loop of the feeder: it reads the access units and sends them to
    // the hardware decoder.
    //
    // it NEVER waits for a picture: that is the whole point of the split.
    // the decoder has its own input queue, and the sdk copies the access
    // unit into it (the v4l2 input buffer), so the feeder can run ahead of
    // the consumer of the pictures.
    void vp_mpp_vdec_node::feeder_run() {
        // the name of the thread: it makes the cpu of the reader
        // ATTRIBUTABLE ("top -H" and the perf tools show the name).
        vp_utils::set_thread_name(node_name + "_feed");
        while (m_feeder_run.load()) {
            gate.knock();

            // ----------------------------------------------------------------
            // THE SESSION REBUILD REQUESTED BY THE WATCHDOG.
            // ----------------------------------------------------------------
            //
            // it is done HERE, at the top of the loop, and not by the
            // watchdog itself: the feeder owns the client, and closing the
            // socket under a blocked read would be a race.  the feeder is
            // not reading right now, so the close is safe.
            //
            // the close DISCARDS the backlog of the receive queue of the
            // socket with the socket: that is the point of the whole
            // operation (the stale rtp is what the reader kept parsing).
            if (m_session_rebuild_requested.exchange(false)) {
                {
                    std::lock_guard<std::mutex> guard(m_stat_mutex);
                    m_session_rebuilds++;
                    // the fresh session gets a full nominal window: the
                    // backoff of the old one would only delay the verdict
                    // on the new one.
                    m_watchdog_backoff = 0;
                    m_last_publish_time = std::chrono::steady_clock::now();
                    m_last_read_time = m_last_publish_time;
                }
                close_decoder();
                close_stream();
                // the counters of the session start again: a fresh
                // connection has its own framing, its own gop and its own
                // cadence.
                m_first_key_frame_received = false;
                m_resync_pending = false;
                m_param_sets_ready = false;
                m_stream_info_sent = false;
                m_skip = 0;
                m_skip_keyframes_seen = 0;
                continue;
            }

            // the connection is (re)opened when it is down: the camera may
            // not be reachable yet, the connection is retried in the next
            // loop.
            if (!m_client.is_open()) {
                m_width = 0;
                m_height = 0;
                m_codec = vp_media::vp_codec_type::unknown;
                m_param_sets_ready = false;
                m_first_key_frame_received = false;
                m_stream_info_sent = false;
                m_resync_pending = false;
                m_skip = 0;
                // the probe of the GOP mode starts again: the new
                // connection may have a different key frame cadence.
                m_skip_keyframes_seen = 0;
                // the decimation starts again too: the new connection
                // has its own cadence, and the counter of the old one
                // would make the first pictures of the new stream be
                // dropped for the wrong reason.
                {
                    std::lock_guard<std::mutex> guard(m_stat_mutex);
                    m_decimate_counter = 0;
                    m_last_decimate_publish = std::chrono::steady_clock::time_point{};
                }
                close_decoder();
                {
                    std::lock_guard<std::mutex> guard(m_stat_mutex);
                    m_decoder_open = false;
                    m_stream_open = false;
                    m_reconnections++;
                }

                if (!open_stream()) {
                    VP_WARN(vp_utils::string_format(
                        "[%s] open rtsp failed: %s, try again...",
                        node_name.c_str(), m_client.last_error().c_str()));
                    std::this_thread::sleep_for(std::chrono::milliseconds(1000));
                    continue;
                }
                {
                    std::lock_guard<std::mutex> guard(m_stat_mutex);
                    m_stream_open = true;
                }

                // the decoder needs the geometry of the stream: it is only
                // known once the sdp has been parsed.
                if (!open_decoder()) {
                    // THE RETRY IS BOUNDED: a TRANSIENT failure heals by
                    // itself, and one that cannot (the CMA of the board is
                    // exhausted) does not: the node then says it ONCE, and
                    // it waits at a slow pace instead of a WARN per second.
                    m_open_failures++;
                    const bool exhausted =
                        m_open_failures >= m_config.open_max_consecutive;
                    if (exhausted) {
                        // it is reported ONCE per run of failures.
                        if (m_open_failures == m_config.open_max_consecutive) {
                            m_open_failures_reported++;
                            VP_ERROR(vp_utils::string_format(
                                "[%s] the hardware decoder cannot be opened after "
                                "%d attempt(s): the resource is EXHAUSTED (the CMA "
                                "of the board is the usual cause -- look for "
                                "'Cannot allocate memory' or 'VDEC_EnableChn failed' "
                                "in the log). the stream is kept waiting at a "
                                "slow pace, and it resumes when the resource "
                                "comes back",
                                node_name.c_str(), m_open_failures));
                        }
                    }
                    else {
                        VP_WARN(vp_utils::string_format(
                            "[%s] open the hardware decoder failed (%d/%d), "
                            "try again...",
                            node_name.c_str(), m_open_failures,
                            m_config.open_max_consecutive));
                    }
                    close_stream();
                    {
                        std::lock_guard<std::mutex> guard(m_stat_mutex);
                        m_stream_open = false;
                    }
                    // the pace: fast while the failure may be transient,
                    // slow once it is known to be a shortage (the retry must
                    // not burn the cpu of the board that is already full).
                    std::this_thread::sleep_for(std::chrono::milliseconds(
                        exhausted ? 5000 : 1000));
                    continue;
                }
                // the decoder is open: the run of the failures is over.
                m_open_failures = 0;
                {
                    std::lock_guard<std::mutex> guard(m_stat_mutex);
                    m_decoder_open = true;
                }
            }

            // read the next access unit.
            vp_media::vp_media_packet packet;
            const auto read_begin = std::chrono::steady_clock::now();
            // ----------------------------------------------------------------
            // THE RESYNCHRONISATION.
            // ----------------------------------------------------------------
            //
            // the decoder was flushed and it must be fed with a key frame
            // before anything else: the access units that come before it
            // reference pictures that the decoder does not have any more,
            // and feeding them would recreate the macroblock mosaics.
            //
            // the key frame is read with read_key_packet: the access units
            // that are dropped on the way are NOT sent to the decoder.
            if (m_resync_pending) {
                const auto wait_begin = std::chrono::steady_clock::now();
                if (!m_client.read_key_packet(packet, m_config.key_frame_wait_timeout_ms,
                                             wait_begin)) {
                    // THE DEADLINE EXPIRED: the stream carries pictures but
                    // no key frame, and waiting longer would hang the
                    // feeder for ever (see the note of the config).
                    //
                    // the stream is CLOSED and reopened instead: a fresh
                    // session starts on a key frame, and the camera comes
                    // back.
                    if (m_config.key_frame_wait_timeout_ms > 0 &&
                        m_client.last_key_frame_wait_expired()) {
                        VP_WARN(vp_utils::string_format(
                            "[%s] no key frame for %d ms: the stream is reopened",
                            node_name.c_str(), m_config.key_frame_wait_timeout_ms));
                        {
                            std::lock_guard<std::mutex> guard(m_stat_mutex);
                            m_key_frame_wait_expired++;
                        }
                        close_stream();
                        close_decoder();
                        m_resync_pending = false;
                        continue;
                    }
                    // THE SILENCE IS NOT THE DEATH: if the camera is silent
                    // while the key frame is waited for, the session is kept
                    // and the wait continues on the next iteration.
                    if (m_client.last_read_timed_out()) {
                        {
                            std::lock_guard<std::mutex> guard(m_stat_mutex);
                            m_camera_silent++;
                        }
                        continue;
                    }
                    VP_WARN(vp_utils::string_format(
                        "[%s] wait for the key frame of the resynchronisation failed: %s, "
                        "reconnecting...",
                        node_name.c_str(), m_client.last_error().c_str()));
                    close_stream();
                    close_decoder();
                    m_resync_pending = false;
                    continue;
                }
                m_resync_pending = false;
            }
            else if (!m_first_key_frame_received && m_config.wait_key_frame) {
                // the pictures before the first key frame reference pictures
                // that the decoder does not have: they are dropped.
                //
                // THE WAIT IS BOUNDED, exactly as the one of the
                // resynchronisation above.
                //
                // WHY (measured on the board, 2026-12-18): a camera that
                // delivers pictures but no usable key frame (a broken
                // reference chain, a key frame that is lost, a server that
                // sends inter frames only) left this loop reading for ever:
                // every read SUCCEEDED (the pictures arrived and were
                // discarded), so neither the timeout of the read nor the
                // watchdog could see anything wrong -- the watchdog only
                // fires when the feeder stops READING, and this loop keeps
                // reading.  the camera published NOTHING for the whole run
                // ("decoded 0, errors 0") and came back only when the stream
                // was closed for some other reason.
                //
                // the deadline turns that silent wait into a RECONNECTION:
                // the stream is closed and reopened, and the camera starts
                // again on a fresh key frame (the server sends one on the
                // new session).
                const auto wait_begin = std::chrono::steady_clock::now();
                if (!m_client.read_key_packet(packet, m_config.key_frame_wait_timeout_ms,
                                              wait_begin)) {
                    if (m_config.key_frame_wait_timeout_ms > 0 &&
                        m_client.last_key_frame_wait_expired()) {
                        VP_WARN(vp_utils::string_format(
                            "[%s] no key frame for %d ms on the FIRST mount: the stream "
                            "is reopened (the pictures were read and discarded: %llu)",
                            node_name.c_str(), m_config.key_frame_wait_timeout_ms,
                            static_cast<unsigned long long>(
                                m_client.key_frame_wait_discarded())));
                        {
                            std::lock_guard<std::mutex> guard(m_stat_mutex);
                            m_key_frame_wait_expired++;
                        }
                        close_stream();
                        close_decoder();
                        continue;
                    }
                    if (m_client.last_read_timed_out()) {
                        {
                            std::lock_guard<std::mutex> guard(m_stat_mutex);
                            m_camera_silent++;
                        }
                        continue;
                    }
                    VP_WARN(vp_utils::string_format(
                        "[%s] wait for the key frame failed: %s, reconnecting...",
                        node_name.c_str(), m_client.last_error().c_str()));
                    close_stream();
                    close_decoder();
                    continue;
                }
                m_first_key_frame_received = true;
            }
            else if (!m_client.read_packet(packet)) {
                const std::string& error = m_client.last_error();
                // ----------------------------------------------------------------
                // THE CAMERA IS SILENT, THE SESSION IS ALIVE.
                // ----------------------------------------------------------------
                //
                // a timeout of the read is NOT the death of the session: the
                // camera simply did not send anything during the wait.  the
                // session is kept, and the decoder waits for the next key
                // frame, which the camera is about to send.
                //
                // the old behaviour was the cycle: the wait timed out, the
                // session was torn down, the decoder was REBUILT, and the
                // rebuilt decoder waited for the NEXT key frame (a whole gop
                // away): the stream was frozen for several seconds, and the
                // burst that followed saturated the vpu again.
                //
                // the wait is still BOUNDED: the next iteration reads with
                // read_key_packet, and its failure closes the session as
                // before.  a camera that is really dead is therefore still
                // detected, one timeout later.
                //
                // the test is the SEMANTIC flag of the client, and not the
                // text of the error: a change of the wording of a message
                // must never change the behaviour of the pipeline.
                if (m_client.last_read_timed_out()) {
                    {
                        std::lock_guard<std::mutex> guard(m_stat_mutex);
                        m_camera_silent++;
                        if (!m_resync_pending) {
                            m_decoder_key_frame_resyncs++;
                        }
                    }
                    if (!m_resync_pending) {
                        m_resync_pending = true;
                        VP_WARN(vp_utils::string_format(
                            "[%s] the camera is silent: the session is kept, the "
                            "decoder waits for the next key frame",
                            node_name.c_str()));
                    }
                    continue;
                }
                VP_WARN(vp_utils::string_format(
                    "[%s] read packet failed: %s, reconnecting...",
                    node_name.c_str(), error.c_str()));
                close_stream();
                close_decoder();
                continue;
            }
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                m_read_packets++;
                if (packet.key_frame) {
                    m_keyframes_read++;
                }
                m_read_us += static_cast<uint64_t>(std::chrono::duration_cast<
                    std::chrono::microseconds>(std::chrono::steady_clock::now() - read_begin).count());
                // the watchdog needs to know that the feeder is ALIVE: the
                // camera is being read.
                m_last_read_time = std::chrono::steady_clock::now();
            }

            // ----------------------------------------------------------------
            // THE ACCESS UNIT WHOSE REFERENCE CHAIN IS BROKEN (the P0-1 fix).
            // ----------------------------------------------------------------
            //
            // a rtp packet was MISSING in the middle of this access unit: the
            // picture has a hole in it, and the decoder does not have the
            // reference picture of the pictures that follow.
            //
            // the access unit must NOT reach the hardware decoder: the
            // decoder does not have the reference picture, so it performs
            // the ERROR CONCEALMENT (it fills the missing macroblocks with
            // the neighbouring ones, or with a flat value).  that is the
            // MACROBLOCK MOSAIC, and it lasts until the next key frame.
            //
            // the reaction is the CHEAP resynchronisation: the access unit
            // is dropped, and the feeder waits for the next key frame.  the
            // key frame is self contained, and it resets the chain of the
            // decoder BY ITSELF: the decoder does not have to be rebuilt.
            //
            // (the rebuild is the right reaction when the DECODER itself is
            // suspect: see request_key_frame_resync.)
            // ----------------------------------------------------------------
            if (packet.broken_reference) {
                {
                    std::lock_guard<std::mutex> guard(m_stat_mutex);
                    m_broken_reference_drops++;
                    // THE SAME EVENT, UNDER THE NAME OF THE ENGINE: the
                    // chain of the references was broken before a key
                    // frame, and the access unit was dropped.  the two
                    // counters are kept so that the statistics of the sdk
                    // and the ones of the engine can be read alike.
                    m_discontinuity_flushes++;
                }
                // the access unit is NOT sent to the decoder: it has a hole
                // in it, and the decoder would conceal it.
                if (!m_resync_pending) {
                    m_resync_pending = true;
                    {
                        std::lock_guard<std::mutex> guard(m_stat_mutex);
                        // the counter of the EVENTS: the access units that
                        // were dropped are counted by
                        // m_broken_reference_drops.
                        m_decoder_key_frame_resyncs++;
                    }
                    VP_WARN(vp_utils::string_format(
                        "[%s] the decoder waits for the next key frame (a rtp "
                        "packet was missing): the access unit was dropped, and the "
                        "stream restarts on the next key frame (this is what "
                        "removes the macroblock mosaics)",
                        node_name.c_str()));
                }
                continue;
            }

            // the parameter sets may be carried by the stream itself (some
            // servers do not provide them in the sdp).
            if (!m_param_sets_ready) {
                if (vp_media::collect_param_sets(packet.data(), packet.size(),
                                                 packet.codec, m_param_sets)) {
                    m_param_sets_ready = m_param_sets.complete(packet.codec);
                    if (m_width == 0 && m_param_sets_ready) {
                        int width = 0;
                        int height = 0;
                        if (vp_media::parse_sps_resolution(m_param_sets.sps_data(),
                                                          m_param_sets.sps_size(),
                                                          packet.codec, width, height)) {
                            m_width = width;
                            m_height = height;
                        }
                    }
                }
            }

            // ----------------------------------------------------------------
            // THE SKIP INTERVAL (the L1 of the priority).
            // ----------------------------------------------------------------
            //
            // THE FRAMES ARE DROPPED **BEFORE** THEY ARE SENT TO THE
            // DECODER, and this ORDER MATTERS.
            //
            // the first implementation of the skip was placed AFTER the
            // call to "send_stream": the access unit was therefore
            // ALREADY DECODED when the skip was evaluated, and the skip
            // only prevented the PUBLISHING of the picture.
            //
            // the consequence was that the L1 of the priority was
            // INEFFECTIVE, and it was measured on the board:
            //
            //     the case S9-H7, the run with "skip 4" on the ten
            //     cameras: the decode rate of the cameras was 13.99 fps
            //     (the critical one) and 12 to 18 fps (the others),
            //     while the reference without any skip was at 14 to 18
            //     fps. NOTHING was saved.
            //
            // the L1 is supposed to save the WHOLE PIPELINE (the
            // decoder, the pool, the encoder, the npu), and it can only
            // do that if the frame never reaches the decoder.
            //
            // the counter counts the ACCESS UNITS that are dropped: the
            // rtp packets are not always one frame (a frame can be
            // split into several packets), and counting the packets
            // would make the rate depend on the codec.
            //
            // ----------------------------------------------------------------
            // THE TWO MODES (see vp_mpp_vdec_config::skip_mode).
            //
            // THE KEY FRAME IS NEVER DROPPED, IN ANY MODE:
            //
            // this is not an optimisation, it is a CORRECTNESS
            // requirement, and it was measured on the board (the case
            // S9-H7, the run C on 2026-11-24):
            //
            //     the skip dropped the access units at random, and the
            //     decoder then received a P frame that references a
            //     picture it never got -> "this is a error frame" 195
            //     times, and the camera published NOTHING (0 pictures).
            //
            //     7 of the 9 skipped cameras were at 0 fps, and the
            //     checker still answered PASS, because it only compares
            //     the RATES of the cameras.
            //
            // THE GOP MODE (the default):
            //
            //     only the KEY FRAMES are sent to the decoder.  the
            //     decoder therefore never sees a broken reference
            //     chain, and the camera publishes ONE PICTURE PER KEY
            //     FRAME INTERVAL.  the frames in between are never
            //     decoded, so the decoder, the pool, the encoder and
            //     the npu all save them: that is the WHOLE POINT of
            //     the L1.
            //
            //     the skip_interval is then the number of key frames
            //     that are dropped between two published ones: a skip
            //     of 4 means "one key frame out of five".
            //
            // THE FRAME MODE:
            //
            //     the frames are dropped one by one.  the pictures that
            //     follow a dropped one are NOT decodable, and the
            //     decoder reports them as error frames.  it is the
            //     mode of a stream whose pictures are already
            //     independent, and it is NOT the mode of a raw h264
            //     camera.
            //
            // THE DECIMATE MODE BYPASSES THIS WHOLE BLOCK (the G-13 fix):
            //
            // the decimate mode drops the DECODED PICTURES at the
            // publication, so every access unit reaches the decoder and
            // the reference chain is never broken.  the feeder must
            // therefore NOT drop anything here: the mode needs every
            // frame of the stream to compute the rate that it
            // promises.
            //
            // it is also the ONLY mode that can honour the promise of
            // the interface ("one frame out of five"): the GOP mode
            // counts the interval in KEY FRAMES, and the key frame
            // cadence of the camera (5.00 s on the bench of the board)
            // then decides the publish rate (0.031 fps instead of the
            // 6 fps that the interface promises).
            // ----------------------------------------------------------------
            if (m_config.skip_interval > 0 && !m_config.skip_decimate) {
                // a key frame is NEVER skipped: it is the anchor of the
                // reference chain, and dropping it breaks the decoder.
                //
                // the flag comes from the depacketizer of the client, which
                // knows the nal types of the stream (it is the same
                // information as the scan of the access unit, and it is
                // free: the client had to look at the nal types anyway to
                // build the access unit).
                const bool is_key = packet.key_frame;
                //
                // THE GOP MODE IS ADAPTIVE:
                //
                // the GOP mode only works if the stream HAS key frames
                // to publish.  a stream that never sends an idr after
                // its start would publish NOTHING at all.
                //
                // it was MEASURED on the board (2026-11-25): the rtsp
                // server of the test bench sends ONE idr per stream at
                // the start and then only non idr frames:
                //
                //     cam9 : 124 non idr, 1 idr in 4 seconds
                //     cam11:  97 non idr, 2 idr in 4 seconds
                //     cam13: 117 non idr, 1 idr in 4 seconds
                //     cam17: 125 non idr, 1 idr in 4 seconds
                //     cam18:  65 non idr, 1 idr in 4 seconds
                //
                // the GOP mode was therefore publishing 2 pictures for
                // the WHOLE run of 75 seconds (and 0 for the camera 9,
                // whose idr arrived before the skip was armed).
                //
                // the node therefore COUNTS the key frames it has seen
                // since the skip was armed, and it FALLS BACK on the
                // frame mode when the stream does not produce them.
                //
                // the fallback is SAFE, because the frame mode is the
                // one that drops the frames one by one, and it is the
                // mode that was measured before the fix (with the
                // error frames of the broken reference chain).
                if (m_config.skip_mode == vp_mpp_vdec_config::vp_skip_mode::gop &&
                    m_skip_keyframes_seen < GOP_KEYFRAME_PROBE) {
                    // the probe phase: the key frames are counted, and
                    // they are all sent to the decoder.
                    if (is_key) {
                        m_skip_keyframes_seen++;
                    }
                    m_skip = 0;
                }
                else if (is_key) {
                    if (m_config.skip_mode == vp_mpp_vdec_config::vp_skip_mode::gop) {
                        // the GOP mode: the key frames are the published
                        // ones, and the skip interval counts the key
                        // frames that are dropped between two of them.
                        if (m_skip < m_config.skip_interval) {
                            m_skip++;
                            {
                                std::lock_guard<std::mutex> guard(m_stat_mutex);
                                m_skipped_access_units++;
                            }
                            continue;
                        }
                        m_skip = 0;
                    }
                    else {
                        // the frame mode: the counter restarts after a
                        // key frame.
                        m_skip = 0;
                    }
                }
                else if (m_config.skip_mode == vp_mpp_vdec_config::vp_skip_mode::gop &&
                         m_skip_keyframes_seen >= GOP_KEYFRAME_PROBE) {
                    // the GOP mode, after the probe: a frame that is not
                    // a key frame is never sent to the decoder.
                    {
                        std::lock_guard<std::mutex> guard(m_stat_mutex);
                        m_skipped_access_units++;
                    }
                    continue;
                }
                else if (m_skip < m_config.skip_interval) {
                    // the frame mode: the frames are dropped one by one.
                    m_skip++;
                    {
                        std::lock_guard<std::mutex> guard(m_stat_mutex);
                        m_skipped_access_units++;
                    }
                    continue;
                }
                else {
                    m_skip = 0;
                }
            }

            // send the access unit to the decoder.
            const auto send_begin = std::chrono::steady_clock::now();
            const auto send_result = send_stream(packet);
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                m_send_us += static_cast<uint64_t>(std::chrono::duration_cast<
                    std::chrono::microseconds>(std::chrono::steady_clock::now() - send_begin).count());
            }

            if (send_result == vp_send_result::needs_resync) {
                // the access unit was LOST: the retries were exhausted and
                // the deadline was over.
                //
                // the decoder is flushed and the feeder waits for the next
                // key frame: the stream restarts on a clean reference, and
                // the pictures are CORRECT.
                //
                // the OLD behaviour was to drop the access unit and to go
                // on with the next one: the chain of the reference frames
                // was broken, and every picture that followed was filled
                // with the macroblock mosaics of the concealment of the
                // decoder.
                request_key_frame_resync("the access unit could not be delivered");
                continue;
            }

            if (send_result == vp_send_result::backpressure) {
                // the decoder was saturated: the access unit is dropped and
                // the session is kept.  the loop goes on with the next
                // access unit: a live pipeline must not stall because the
                // decoder is one picture behind.
                //
                // it is the LEGACY path: it is only reached when the retry
                // is disabled (send_retry_count == 0), because the retry
                // handles the saturation inside send_stream.
                continue;
            }

            if (send_result == vp_send_result::failed) {
                VP_WARN(vp_utils::string_format(
                    "[%s] the hardware decoder rejected the access unit, reconnecting...",
                    node_name.c_str()));
                close_stream();
                close_decoder();
                continue;
            }

            // the frame rate is deduced from the rtp timestamps, it is only
            // known after the first access units have been read.
            if (packet.fps > 0 && packet.fps != m_fps) {
                m_fps = packet.fps;
                if (m_stream_info_sent) {
                    // the geometry is the one of the OUTPUT (the scaled
                    // one when the decoder scales, see the P1-b fix).
                    const int out_width =
                        m_output_width > 0 ? m_output_width : m_width;
                    const int out_height =
                        m_output_height > 0 ? m_output_height : m_height;
                    vp_stream_info stream_info {channel_index, m_fps, out_width, out_height,
                                                to_string()};
                    publish_stream_info(stream_info);
                }
            }

            // the frames are dropped when the node is asked to.
            //
            // the skip is done BEFORE the access unit is sent to the
            // decoder (see the block above): the access unit is decoded
            // by the hardware, and a frame that is decoded costs the
            // decoder, the pool and the encoder.
        }
    }

    void vp_mpp_vdec_node::start_feeder() {
        if (m_feeder_thread.joinable()) {
            return;
        }
        m_feeder_run.store(true);
        m_feeder_thread = std::thread(&vp_mpp_vdec_node::feeder_run, this);
    }

    void vp_mpp_vdec_node::stop_feeder() {
        if (!m_feeder_thread.joinable()) {
            return;
        }
        m_feeder_run.store(false);
        // the feeder may be blocked in a read of the rtsp socket: the
        // connection is interrupted to wake it up.  interrupt() does NOT
        // release the file descriptor, so the blocked read cannot be
        // served by an unrelated socket.
        m_client.interrupt();
        m_feeder_thread.join();
    }

    bool vp_mpp_vdec_node::open_stream() {
        vp_media::vp_rtsp_client_config client_config;
        client_config.prefer_tcp = m_config.prefer_tcp;
        client_config.connect_timeout_ms = m_config.connect_timeout_ms;
        client_config.read_timeout_ms = m_config.read_timeout_ms;
        client_config.keepalive_interval_ms = m_config.keepalive_interval_ms;
        client_config.user_agent = "video_pipe/1.0";

        m_client.set_config(client_config);
        return m_client.open(m_rtsp_url);
    }

    void vp_mpp_vdec_node::close_stream() {
        m_client.close();
        std::lock_guard<std::mutex> guard(m_stat_mutex);
        m_stream_open = false;
    }

    bool vp_mpp_vdec_node::open_decoder() {
        const auto& info = m_client.stream_info();

        // the codec and the geometry come from the sdp.
        m_codec = info.codec;
        if (m_codec == vp_media::vp_codec_type::unknown) {
            VP_ERROR(vp_utils::string_format(
                "[%s] the sdp does not carry a video track", node_name.c_str()));
            return false;
        }

        // ------------------------------------------------------------------
        // THE CODEC MUST BE SUPPORTED BY THE HARDWARE DECODER.
        // ------------------------------------------------------------------
        //
        // the hardware decoder of the board decodes h264, h265 and mjpeg.
        // any other codec (aac in a video track, an unknown codec) is
        // refused here, with a message that names the codec, instead of
        // being sent to the driver: the driver would fail later, with a
        // message that does not say which codec is at fault.
        //
        // the round trip through the vocabulary of the driver (to_mpp_codec
        // and back with from_mpp_codec) is the reference of the
        // supported set: it is the same table that builds the attributes
        // of the channel, so the check and the attributes can never drift
        // apart.
        if (from_mpp_codec(to_mpp_codec(m_codec)) != m_codec) {
            VP_ERROR(vp_utils::string_format(
                "[%s] the codec of the stream (%s) is not supported by the "
                "hardware decoder of the board (h264, h265 and mjpeg are)",
                node_name.c_str(), vp_media::codec_type_to_string(m_codec).c_str()));
            return false;
        }
        m_width = info.width;
        m_height = info.height;
        if (info.fps > 0) {
            m_fps = info.fps;
        }

        // the parameter sets of the sdp are injected in band: the decoder
        // needs them.
        if (info.param_sets_ready) {
            m_param_sets = info.param_sets;
            m_param_sets_ready = true;
        }

        // the geometry is mandatory: the pool of the decoder is allocated
        // for it, and a zero size makes the allocation fail.
        if (m_width <= 0 || m_height <= 0) {
            VP_ERROR(vp_utils::string_format(
                "[%s] the geometry of the stream is unknown, the decoder cannot be opened",
                node_name.c_str()));
            return false;
        }

        // the module is acquired once: it is a process global resource.
        if (!m_module) {
            m_module = vp_mpp_vdec_module::acquire();
            if (!m_module) {
                return false;
            }
        }

        // the attributes of the channel.
        VdecChnAttr attributes;
        memset(&attributes, 0, sizeof(attributes));
        attributes.eCodecType = to_mpp_codec(m_codec);
        // the output of the decoder is nv12: it is the format the encoder
        // of the board takes, and the format the 2d engine blends on.
        attributes.eOutputPixelFormat = MPP_PIXEL_FORMAT_NV12;
        attributes.u32Align = static_cast<U32>(m_config.align);
        attributes.u32Width = static_cast<U32>(m_width);
        attributes.u32Height = static_cast<U32>(m_height);
        attributes.bIsInterlaced = MPP_FALSE;
        // the frames are reordered: the decoder outputs them in the
        // presentation order.
        attributes.bIsFrameReordering = MPP_TRUE;
        attributes.bDispErrorFrame = MPP_FALSE;

        // ------------------------------------------------------------------
        // THE SCALE OF THE OUTPUT (the P1-b fix).
        // ------------------------------------------------------------------
        //
        // the scaling is done by the vpu, INSIDE the decoder: the picture
        // that comes out is already smaller, and neither the cpu nor the
        // encoder has to touch the pixels of the full resolution.
        //
        // the dimensions are rounded DOWN to a multiple of the alignment
        // (16): the sdk requires it, and a width that is not a multiple of
        // 16 makes the encoder refuse the picture.
        // ------------------------------------------------------------------
        if (m_config.output_scale_percent > 0 &&
            m_config.output_scale_percent < 100) {
            const int align = m_config.align > 0 ? m_config.align : 16;
            const int out_width =
                ((m_width * m_config.output_scale_percent) / 100 / align) * align;
            const int out_height =
                ((m_height * m_config.output_scale_percent) / 100 / align) * align;
            if (out_width > 0 && out_height > 0 &&
                out_width < m_width && out_height < m_height) {
                attributes.stScale.bScaleEnable = MPP_TRUE;
                attributes.stScale.u32Align = static_cast<U32>(align);
                attributes.stScale.u32Width = static_cast<U32>(out_width);
                attributes.stScale.u32Height = static_cast<U32>(out_height);
                m_output_width = out_width;
                m_output_height = out_height;
                VP_INFO(vp_utils::string_format(
                    "[%s] the decoder scales its output: %dx%d --> %dx%d (%d%%)",
                    node_name.c_str(), m_width, m_height,
                    out_width, out_height, m_config.output_scale_percent));
            }
        }
        attributes.u32RotateDegree = 0;

        // ------------------------------------------------------------------
        // THE SIZE OF THE POOL OF THE DECODER (the supply fix).
        // ------------------------------------------------------------------
        //
        // the pool is a pool of CMA, and its cost is the number of the
        // blocks times the size of a picture.  the quota of the frames
        // that the application holds is what keeps the pool fed with free
        // buffers, and it is measured in PICTURES, not in megabytes: the
        // pool must therefore hold
        //
        //     the quota (max_held_frames) + the depth queue of the sdk (4)
        //
        // and one block more for the decoder itself.
        //
        // THE BUDGET IS KEPT BY THE BYTES: the 8 blocks of a 1080p channel
        // that the sdk uses by default are the CMA budget of a channel
        // (23.9 MiB).  the picture of a SCALED channel is smaller, and the
        // same budget therefore pays for MORE blocks:
        //
        //     blocks = 8 * (the pixels of the source) / (the pixels of the
        //                published picture), bounded to [8, 16]
        //
        // 16 is the bound: it is the quota of 12 plus the depth of 4, and
        // a bigger pool would only cost the CMA of the recovery.
        int buf_count = m_config.vdec_buf_count;
        if (m_output_width > 0 && m_output_height > 0 &&
            m_height > 0 && m_width > 0) {
            const int64_t src_pixels =
                static_cast<int64_t>(m_width) * static_cast<int64_t>(m_height);
            const int64_t out_pixels = static_cast<int64_t>(m_output_width) *
                                       static_cast<int64_t>(m_output_height);
            if (out_pixels > 0 && src_pixels > out_pixels) {
                const int scaled = static_cast<int>(
                    8 * src_pixels / out_pixels);
                const int bounded = std::min(16, std::max(8, scaled));
                if (bounded > buf_count) {
                    buf_count = bounded;
                }
            }
        }

        auto channel = vp_mpp_vdec_channel::create(m_module, &attributes,
                                                   buf_count);

        // ------------------------------------------------------------------
        // THE QUOTA OF THE HELD PICTURES FOLLOWS THE POOL.
        // ------------------------------------------------------------------
        //
        // the invariant of the decoder is
        //
        //     the quota + the depth queue of the sdk (4) < the pool
        //
        // and both sides are now computed: the pool from the geometry
        // (above), and the quota from the configuration.  the quota is
        // therefore BOUNDED here by the pool that was really created,
        // so that the two can never disagree again - the disagreement is
        // exactly the starvation that was measured (the quota of 3 with a
        // depth of 4 left ONE block for the decoder, and the twelve
        // streams published half of what the board can do).
        {
            const int bound = buf_count - 4 - 1;
            if (bound >= 1 && m_config.max_held_frames > bound) {
                VP_INFO(vp_utils::string_format(
                    "[%s] the quota of the held pictures is %d, bounded by the "
                    "pool of %d blocks",
                    node_name.c_str(), bound, buf_count));
                m_config.max_held_frames = bound;
            }
        }
        if (!channel) {
            return false;
        }
        {
            std::lock_guard<std::mutex> guard(m_stream_mutex);
            m_channel = channel;
        }

        VP_INFO(vp_utils::string_format(
            "[%s] the hardware decoder is open, chn=>%d, codec=>%s, %dx%d",
            node_name.c_str(), channel->channel_id(),
            vp_media::codec_type_to_string(m_codec).c_str(), m_width, m_height));

        // the geometry of the stream is announced to the pipeline.
        this->original_width = m_width;
        this->original_height = m_height;
        this->original_fps = m_fps;

        // the geometry is the one of the OUTPUT (the scaled one when the
        // decoder scales, see the P1-b fix): the encoder takes the
        // geometry of the frame it receives.
        const int out_width = m_output_width > 0 ? m_output_width : m_width;
        const int out_height = m_output_height > 0 ? m_output_height : m_height;

        vp_stream_info stream_info {channel_index, m_fps, out_width, out_height, to_string()};
        publish_stream_info(stream_info);
        m_stream_info_sent = true;

        return true;
    }

    void vp_mpp_vdec_node::close_decoder() {
        // ------------------------------------------------------------------
        // THE DRAIN OF THE OLD CHANNEL (the P0 fix).
        // ------------------------------------------------------------------
        //
        // WHY IT IS HERE AND NOT IN open_decoder():
        //
        // the channel owns a POOL of CMA buffers, and the pool is only
        // released when the channel is DESTROYED.  the channel is destroyed
        // when the last holder of it disappears, and the holders are: the
        // node (m_channel) and every frame that was published by it (they
        // capture the holder of the channel so that they can give their dma
        // buffer back while the channel is still enabled).
        //
        // so m_channel.reset() alone does NOT release the CMA: the frames
        // that are still travelling in the pipeline keep the pool alive.
        //
        // the rebuild (rebuild_decoder) then called open_decoder() right
        // away, and the NEW channel allocated its OWN pool while the OLD
        // pool was still alive: the two pools existed at the same time, and
        // the CMA was used TWICE for the same stream.
        //
        // under a storm of rebuilds (which is exactly what happens when the
        // CMA is already under pressure) this transient double allocation
        // is the difference between "the rebuild succeeds" and "the rebuild
        // fails because the CMA cannot give 8 MB of contiguous pages".
        //
        // THE FIX:
        //
        // the old channel is DRAINED before the new one is created: the
        // node waits until every frame of the old channel has given its dma
        // buffer back.  the old pool is then released, and the CMA that it
        // held is available for the new one.
        //
        // THE WAIT IS BOUNDED:
        //
        // a frame may legitimately live for a long time (a slow consumer
        // that holds the picture in its queue).  the drain therefore has a
        // deadline: when it expires, the rebuild continues anyway.  the
        // transient double allocation then happens, but it is BOUNDED (one
        // pool) instead of UNBOUNDED (a leak that grows with every
        // rebuild).
        //
        // the frames of the OLD channel are tracked by the channel itself
        // (m_live_frames), and the counter is decremented by the buffer
        // owner of every frame.
        std::shared_ptr<vp_mpp_vdec_channel> old_channel;
        {
            std::lock_guard<std::mutex> guard(m_stream_mutex);
            old_channel = std::move(m_channel);
        }

        if (old_channel) {
            const int live = old_channel->live_frames();
            if (live > 0) {
                const bool drained =
                    old_channel->wait_drained(m_config.drain_timeout_ms);
                if (drained) {
                    VP_INFO(vp_utils::string_format(
                        "[%s] the old decoder channel is drained (%d frames released), "
                        "its pool is released before the new one is created",
                        node_name.c_str(), live));
                } else {
                    VP_WARN(vp_utils::string_format(
                        "[%s] the drain of the old decoder channel timed out after %d ms "
                        "(%d frames still alive): the old pool and the new one are "
                        "alive at the same time",
                        node_name.c_str(), m_config.drain_timeout_ms,
                        old_channel->live_frames()));
                    {
                        std::lock_guard<std::mutex> guard(m_stat_mutex);
                        m_drain_timeouts++;
                    }
                }
            }
        }

        // the node does not hold the channel any more: the channel is
        // destroyed when the last frame that holds it disappears.
        old_channel.reset();

        std::lock_guard<std::mutex> guard(m_stat_mutex);
        m_decoder_open = false;
    }

    bool vp_mpp_vdec_node::build_stream_buffer(const vp_media::vp_media_packet& packet,
                                                bool with_param_sets) {
        m_stream_buffer.clear();

        // the parameter sets are prepended to the key frames: the decoder
        // needs them in band.
        //
        // they are the sets of the sdp (or the ones collected from the
        // stream), and they are prefixed by their annex-b start code.
        if (with_param_sets && m_config.inject_param_sets && m_param_sets_ready) {
            const auto append_set = [&](const uint8_t* data, size_t size) {
                if (data == nullptr || size == 0) {
                    return;
                }
                m_stream_buffer.insert(m_stream_buffer.end(), VP_MPP_START_CODE,
                                       VP_MPP_START_CODE + sizeof(VP_MPP_START_CODE));
                m_stream_buffer.insert(m_stream_buffer.end(), data, data + size);
            };

            append_set(m_param_sets.vps_data(), m_param_sets.vps_size());
            append_set(m_param_sets.sps_data(), m_param_sets.sps_size());
            append_set(m_param_sets.pps_data(), m_param_sets.pps_size());
        }

        // the access unit itself.
        m_stream_buffer.insert(m_stream_buffer.end(), packet.data(),
                               packet.data() + packet.size());

        return !m_stream_buffer.empty();
    }

    vp_mpp_vdec_node::vp_send_result
    vp_mpp_vdec_node::send_stream(const vp_media::vp_media_packet& packet) {
        std::shared_ptr<vp_mpp_vdec_channel> channel;
        {
            std::lock_guard<std::mutex> guard(m_stream_mutex);
            channel = m_channel;
        }
        if (!channel) {
            return vp_send_result::failed;
        }

        // the parameter sets are injected in front of the key frames only:
        // they are needed once, at the start of a gop.
        const bool with_param_sets = packet.key_frame;
        if (!build_stream_buffer(packet, with_param_sets)) {
            return vp_send_result::failed;
        }

        StreamBufferInfo stream;
        memset(&stream, 0, sizeof(stream));
        stream.pu8Addr = m_stream_buffer.data();
        stream.u32Size = static_cast<U32>(m_stream_buffer.size());
        stream.bKeyFrame = packet.key_frame ? MPP_TRUE : MPP_FALSE;
        stream.bEndOfStream = MPP_FALSE;
        stream.eCodecType = to_mpp_codec(packet.codec);
        stream.u64PTS = packet.pts_us;

        // ------------------------------------------------------------------
        // THE RETRY OF THE ACCESS UNIT.
        // ------------------------------------------------------------------
        //
        // the sdk documents ERR_VDEC_INPUT_FULL as follows (see
        // vdec_type.h): "the access unit was NOT consumed and the caller
        // may send it again. the caller retries the SAME access unit, and
        // the session is kept."
        //
        // the access unit is therefore sent AGAIN, and it is the SAME one:
        // the buffer of the stream is not rebuilt, and the payload is not
        // touched.  the decoder takes it as soon as one of its input
        // buffers is recycled, which happens as soon as it has decoded a
        // picture.
        //
        // WHY THE RETRY AND NOT THE DROP:
        //
        // the access unit of an h264 stream is not independent: the
        // pictures of a gop reference the previous ones.  dropping an
        // access unit in the middle of a gop breaks the chain of the
        // references, and EVERY picture that follows is decoded against a
        // missing reference.  the decoder conceals the error by repeating
        // the blocks of the neighbouring pictures: that is the MACROBLOCK
        // MOSAIC.
        //
        // the concealment happens INSIDE the decoder, and the encoder of
        // the board then encodes the corrupted picture into a valid h264
        // stream.  the clients decode it without an error, and they show
        // the mosaic: the symptom is invisible in the logs of the client.
        //
        // the retry is bounded by a DEADLINE: when the decoder is really
        // stuck (it happens when the pipeline pins all its dma buffers),
        // the node does not stall for ever.  it flushes the decoder and
        // asks for a resynchronisation (see request_key_frame_resync): the stream
        // restarts on the next key frame, and it is CORRECT.
        const int max_retries = std::max(0, m_config.send_retry_count);
        const auto deadline = std::chrono::steady_clock::now() +
                              std::chrono::milliseconds(std::max(0, m_config.send_retry_deadline_ms));

        // ------------------------------------------------------------------
        // THE ABSOLUTE BOUND OF THE LOOP (the P4 fix).
        // ------------------------------------------------------------------
        //
        // the deadline above is checked BETWEEN two attempts, and the
        // attempt itself blocks in the driver for send_timeout_ms.  that
        // is enough to bound the loop in theory, but NOT in practice: the
        // driver may block for an unbounded time when its queue is in a
        // bad state, and the loop then never comes back to check the
        // deadline.
        //
        // the measurement on the board is the proof: the feeder of the
        // camera 1 (the thread 1679487, the decoder channel 0) stayed in
        // this loop for MORE THAN AN HOUR, with a cpu time of 1093 seconds
        // (it was the hottest thread of the process), and the counters of
        // the channel were FROZEN:
        //
        //   pictures: 24063, backpressure: 43992, retries: 43992, lost: 0
        //
        // the equality of backpressure and retries, with a lost count of
        // zero, is the signature of a loop that never returns: the
        // backpressure is counted, and the retries are counted, but the
        // "lost" branch (the one that ends the loop) is never taken.
        //
        // the consequence was a DEAD STREAM: the socket of the camera was
        // not read any more (3.5MB of rtp piled up in the receive queue
        // of the kernel), the decoder produced nothing, and the client
        // got an empty stream.
        //
        // the loop is therefore bounded by an ABSOLUTE number of attempts,
        // and the sleep between the attempts is not a spin.
        const int hard_attempts = std::max(1, m_config.send_retry_count) + 1;

        int retries = 0;
        int attempts = 0;
        while (true) {
            // the timeout of the send: it bounds the wait of the decoder
            // when its input queue is full (the backpressure).
            //
            // it is NOT zero: with zero, the sdk gives up on the first
            // backpressure, and the caller has to reconnect.  the wait is
            // short enough to stay inside the frame period, and long
            // enough for the driver to recycle an input buffer.
            const int ret = VDEC_SendStream(channel->channel_id(), &stream,
                                            static_cast<U32>(m_config.send_timeout_ms));
            attempts++;
            if (ret == ERR_VDEC_OK) {
                {
                    std::lock_guard<std::mutex> guard(m_stat_mutex);
                    m_sent_streams++;
                    if (retries > 0) {
                        m_decoder_retries += static_cast<uint64_t>(retries);
                    }
                }
                return vp_send_result::sent;
            }

            if (ret != ERR_VDEC_INPUT_FULL) {
                {
                    std::lock_guard<std::mutex> guard(m_stat_mutex);
                    m_decoder_errors++;
                    if (retries > 0) {
                        m_decoder_retries += static_cast<uint64_t>(retries);
                    }
                }
                VP_WARN(vp_utils::string_format("[%s] VDEC_SendStream failed: %d",
                                                node_name.c_str(), ret));
                return vp_send_result::failed;
            }

            // ------------------------------------------------------------------
            // the BACKPRESSURE of the decoder.
            // ------------------------------------------------------------------
            //
            // the input queue of the decoder is full: the access unit was
            // NOT consumed.  it is NOT a failure of the stream and it does
            // NOT require a reconnect.
            //
            // the OLD behaviour was to DROP the access unit and to go on
            // with the next one.  it kept the RATE of the video, but it
            // broke the chain of the reference frames, and the pictures
            // that followed were filled with the macroblock mosaics of the
            // concealment of the decoder.
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                m_decoder_backpressure++;
            }

            // the retries are exhausted, or the deadline is over: the
            // access unit is LOST and the decoder must be resynchronised.
            //
            // the ABSOLUTE bound is checked too: it is the one that cannot
            // be defeated by a driver that blocks for ever (see the note
            // above).
            if (retries >= max_retries ||
                attempts >= hard_attempts ||
                std::chrono::steady_clock::now() >= deadline) {
                {
                    std::lock_guard<std::mutex> guard(m_stat_mutex);
                    m_decoder_lost++;
                    m_decoder_retries += static_cast<uint64_t>(retries);
                }
                return vp_send_result::needs_resync;
            }

            // the same access unit is sent again.
            retries++;
            // a short wait, so that the loop does not spin on the sdk:
            // the decoder needs a fraction of a millisecond to recycle an
            // input buffer.
            std::this_thread::sleep_for(std::chrono::microseconds(200));
        }
    }

    // ------------------------------------------------------------------
    // the RESYNCHRONISATION of the decoder.
    // ------------------------------------------------------------------
    //
    // it is called when an access unit could not be delivered: the decoder
    // is REBUILT (the pending pictures are dropped and the chain of the
    // reference frames is thrown away), and the feeder waits for the next
    // key frame before it sends anything again.
    //
    // WHY IT IS THE RIGHT REACTION:
    //
    // the alternative (dropping the access unit and going on with the
    // next one) breaks the chain of the reference frames: every picture
    // that follows is decoded against a missing reference, and the decoder
    // fills it with the concealment (the macroblock mosaics).
    //
    // a resync costs a key frame, and it gives back a CORRECT picture.
    //
    // ------------------------------------------------------------------
    // WHY THE CHANNEL IS REBUILT AND NOT FLUSHED (the P4 fix):
    //
    // the SDK offers VDEC_Flush() to throw away the pending pictures of a
    // channel.  it MUST NOT BE USED HERE, and the reason is a hard one:
    //
    //   [MPP-DEBUG] al_dec_flush:895 Flush finish =====
    //   [MPP-ERROR] queueBuffer:505 Failed to queue buffer. type = 9
    //   [MPP-ERROR] vdec_requeue_ext_buffers:669 requeue: queue buf 0 failed, ret=-102
    //   [VB][ERR]   VB_RefAdd:997 RefAdd on free block handle 0x20002
    //   [VB][ERR]   vb_release_ref_locked:546 double release on handle 0x20002
    //
    // the flush makes the SDK re-queue the output buffers of the decoder.
    // but the buffers of the pool of the decoder are PROCESS WIDE (the vb
    // module is a per-process singleton: "VB_Init: per-process ref=6"),
    // and the list of the external buffers is not the list of ONE channel:
    // the flush of the channel 1 re-queues the buffers of the channels 0, 2,
    // 3 and 4 as well (the function is called vdec_requeue_ext_buffers, and
    // the "ext" buffers are the ones of the whole process).
    //
    // the buffers that are re-queued are the ones that were ALREADY given
    // back (the application released them with VDEC_ReleaseFrame, and the
    // frames that hold them have died): the vb module then counts the
    // references of a block that is already free, and it reports a DOUBLE
    // RELEASE.  the block is corrupted for ever, and the channel that owns
    // it decodes GARBAGE: the pictures of the stream repeat the content of
    // the old ones (the 1-2-3, 2-3-4, 3-4-5 pattern of the client).
    //
    // the measurement on the board is conclusive: every log that has a
    // flush has the double release, and every log that has none is clean
    // (flush=0 -> 0 error, flush=122 -> 5852233 errors).
    //
    // ------------------------------------------------------------------
    // WHY THE CHANNEL IS REBUILT AND NOT RESET (this is the P6 fix, and it
    // is THE MOST IMPORTANT FINDING OF THE WHOLE INVESTIGATION):
    //
    // VDEC_Reset looked PERFECTLY safe on the surface: it discards the
    // pending pictures and the reference chain of the channel, and it does
    // NOT touch the pool of the buffers (so it does not leak a pool slot).
    //
    // it is FATAL, and the reason is in the sdk:
    //
    //   mpi/vdec/vdec_api.c:
    //     S32 VDEC_Reset(S32 s32ChnId) {
    //         ...
    //         S32 ret = vdec_ctx_reset(pChn->pOldCtx);   // <-- NO requeue!
    //         ...
    //     }
    //
    //   al/vcodec/linlonv5v7/linlonv5v7_dec.c:
    //     S32 al_dec_reset(ALBaseContext *ctx) {
    //         handleFlush(context->stCodec, MPP_FALSE);
    //         ...
    //     }
    //
    //   al/vcodec/linlonv5v7/linlonv5v7_codec.c:
    //     void handleFlush(Codec *codec, BOOL eof) {
    //         streamoff(codec->stInputPort);
    //         streamoff(codec->stOutputPort);      // <-- the buffers are DROPPED
    //         streamon(codec->stInputPort);
    //         usleep(5000);
    //         streamon(codec->stOutputPort);
    //         if (getPortBufferType(codec->stOutputPort) != MPP_FRAME_BUFFERTYPE_DMABUF_EXTERNAL) {
    //             queueBuffers(codec->stOutputPort, MPP_FALSE);   // <-- SKIPPED!
    //         }
    //     }
    //
    // the streamoff of the OUTPUT port drops EVERY external buffer from
    // the queue of the v4l2 driver, and the re-queue is SKIPPED, because
    // the port is in the DMABUF_EXTERNAL mode (the buffers belong to the
    // video buffer module, and the mpi layer is the one that queues them).
    //
    // the decoder is therefore left with ZERO output buffer: it cannot
    // decode a single picture, for ever.  the measured log is exact:
    //
    //   [MPP-DEBUG] streamoff:631 Stream off 1795056658694
    //   [MPP-DEBUG] streamon:619  Stream on 1795056658806
    //   [MPP-ERROR] dequeueBuffer:544 Failed to dequeue buffer. type=9, memory=4 errno=22 (Invalid argument)
    //   [MPP-DEBUG] al_dec_reset:878 Reset finish ========================================
    //
    // the dequeue fails with EINVAL because there is no buffer to dequeue.
    //
    // NOTE THE CONTRAST WITH VDEC_Flush: the flush does the SAME
    // streamoff, BUT it calls vdec_requeue_ext_buffers afterwards, which
    // puts the external buffers BACK in the decoder.  the flush is
    // therefore CORRECT on this point, and it is WRONG on the point of the
    // double release.  the reset is WRONG on the point of the buffers (it
    // never re-queues them at all).
    //
    // CONCLUSION: the REBUILD (destroy and create again) is the only
    // operation that leaves the decoder with a usable output queue, and it
    // is the one that is used.
    // ------------------------------------------------------------------
    void vp_mpp_vdec_node::request_key_frame_resync(const char* reason) {
        {
            std::lock_guard<std::mutex> guard(m_stat_mutex);
            m_decoder_key_frame_resyncs++;
        }
        VP_WARN(vp_utils::string_format(
            "[%s] the decoder waits for the next key frame (%s): the access unit "
            "was lost, the stream restarts on the next key frame (this is what "
            "removes the macroblock mosaics)",
            node_name.c_str(), reason ? reason : "unknown"));

        // ------------------------------------------------------------------
        // THE DECODER IS NOT REBUILT.
        // ------------------------------------------------------------------
        //
        // the feeder waits for the next key frame: the access units that
        // come before it reference pictures that the decoder does not have
        // any more, and feeding them would recreate the mosaics.
        //
        // WHY NOT A REBUILD (it was the behaviour of the sdk):
        //
        // the decoder is HEALTHY: the key frame resets its chain of the
        // references by itself.  a rebuild is EXPENSIVE -- it takes the cma
        // of a new pool and it stalls the feeder for a whole gop -- and it
        // throws away a working decoder.  the rebuild is kept for the
        // suspect decoder (see rebuild_decoder and its callers), not for a
        // stream that lost a packet.
        m_resync_pending = true;
    }

    // ------------------------------------------------------------------
    // vp_mpp_vdec_node::rebuild_backoff_delay_ms
    // ------------------------------------------------------------------
    //
    // the delay grows with every consecutive failure and it is capped.
    //
    // the sequence is 0, 200, 400, 800, 1600, 2000, 2000, ... milliseconds.
    //
    // the FIRST failure is not delayed: a single failure is usually a
    // transient event (a slot that was taken by another camera), and the
    // stream must recover at once.
    int vp_mpp_vdec_node::rebuild_backoff_delay_ms(int consecutive_failures) {
        if (consecutive_failures <= 1) {
            return 0;
        }
        // 200ms * 2^(failures - 2), capped at 2000ms.
        constexpr int kBaseDelayMs = 200;
        constexpr int kMaxDelayMs = 2000;
        int shift = consecutive_failures - 2;
        if (shift > 16) {
            shift = 16; // the cap below makes the shift irrelevant beyond this
        }
        int delay = kBaseDelayMs << shift;
        if (delay > kMaxDelayMs || delay <= 0) {
            delay = kMaxDelayMs;
        }
        return delay;
    }

    // ------------------------------------------------------------------
    // vp_mpp_vdec_node::rebuild_decoder
    // ------------------------------------------------------------------
    //
    // it rebuilds the channel of the decoder, and it is the ONLY place
    // where the channel is destroyed and created again.
    //
    // WHY IT IS A SINGLE FUNCTION (the P0 fix):
    //
    // the resynchronisation and the watchdog did the SAME thing (destroy
    // the channel, create it again, reset the quota, wait for the next key
    // frame) but in TWO places, and they had drifted apart: the
    // resynchronisation had no serialisation and no backoff, while the
    // watchdog had both.  the resynchronisation is the one that fires the
    // most (502 times against 37 for the watchdog on the board), so the
    // two paths are now the same path.
    //
    // WHY THE REBUILD IS SERIALISED:
    //
    // the video buffer module of the board has SIXTEEN pool slots, and a
    // decoder channel owns one of them for the WHOLE life of the channel:
    // it is given back only when the channel is destroyed AND every frame
    // that held one of its buffers has disappeared.
    //
    // the measured occupancy of the board is:
    //
    //   5 decoder pools + 5 encoder pools + 3 pools of the 2d engine
    //   + 1 internal pool = 14 of the 16 slots
    //
    // there are therefore only TWO free slots, and a rebuild that happens
    // while another channel is being rebuilt needs one of them.  with five
    // cameras that resynchronise at the same time, the slots run out and
    // the rebuild FAILS:
    //
    //   [VB][ERR] VB_CreatePool:787 no free pool slot, max=16
    //   [MPP-ERROR] VDEC_EnableChn:1530 vdec_create_ext_pool failed for
    //   chn 8, ret=-2006
    //
    // the rebuild is therefore taken under a GLOBAL lock: the cameras take
    // their turn, and the slots are taken and released one at a time.
    //
    // WHY THE BACKOFF:
    //
    // the resynchronisation was fired 502 times on the board in 47
    // minutes, and every one of them destroyed and created a channel.  a
    // stream that is saturated rebuilds its channel again and again, and
    // each rebuild is a chance to fail (no free pool slot) and a chance to
    // make the situation worse.
    //
    // the number of CONSECUTIVE resynchronisations is counted, and the
    // next one is REFUSED when it happens too soon after the previous one:
    // the channel is left alone, and the feeder waits for the next key
    // frame (which is what removes the mosaics anyway).
    //
    // the counter goes back to zero as soon as the stream publishes a
    // picture again: only the consecutive failures are counted.
    void vp_mpp_vdec_node::rebuild_decoder(const char* reason) {
        // ------------------------------------------------------------------
        // THE BACKOFF OF THE RESYNCHRONISATION (the P0 fix).
        // ------------------------------------------------------------------
        {
            std::lock_guard<std::mutex> guard(m_stat_mutex);
            // the stream is ALIVE: it published a picture since the last
            // resynchronisation.  the count of the pictures is used, and
            // NOT the time of the last publication: the watchdog resets
            // that time when it fires, and the backoff would then never
            // accumulate.
            if (m_published_frames > m_resync_last_published_frames) {
                m_resync_backoff = 0;
            }
            else if (m_resync_backoff >= m_config.resync_max_consecutive) {
                // THE REFUSAL IS NOT PERMANENT (the one hour fix).
                //
                // the channel is left alone for ONE ROUND of the watchdog,
                // and the budget is given back afterwards: a stream that
                // stays dead for ever is worse than a stream that retries
                // too often, and the refusal used to be FINAL (the counter
                // was only reset by a published picture, which a dead
                // stream never publishes).
                VP_WARN(vp_utils::string_format(
                    "[%s] the resynchronisation is refused (%s): %d consecutive "
                    "resynchronisations without a single published picture, the "
                    "channel is left alone for this round (the feeder waits for the "
                    "next key frame)",
                    node_name.c_str(), reason ? reason : "unknown",
                    m_resync_backoff));
                m_resync_refused++;
                m_resync_pending = true;
                // the budget of the next round.
                m_resync_backoff = 0;
                m_resync_last_published_frames = m_published_frames;
                return;
            }
            m_resync_backoff++;
            m_resync_last_published_frames = m_published_frames;
        }

        // ------------------------------------------------------------------
        // THE BACKOFF OF THE REBUILD FAILURES (the P0 fix).
        // ------------------------------------------------------------------
        //
        // WHY IT IS NEEDED:
        //
        // a rebuild that FAILS is the most expensive event of the whole
        // pipeline: the old channel has already been destroyed (the CMA of
        // its pool is going to be released), and the new one could not be
        // created (the CMA could not give a contiguous block).  the stream
        // is then DEAD, and the feeder reconnects and asks for a resync,
        // which asks for a rebuild, which fails again...
        //
        // that loop is a POSITIVE FEEDBACK: every iteration destroys a
        // pool and fails to create one, and the pools of the OTHER streams
        // are still alive.  the measured evidence on the board is the
        // cascade of the 13:53 and 14:06 windows: 15 rebuilds in 30
        // seconds, and the CMA at 85% with the 32 slots of the video
        // buffer module FULL.
        //
        // the rebuild that fails must therefore NOT be retried immediately:
        // the node waits, and the wait GROWS with every consecutive
        // failure (the EXPONENTIAL BACKOFF).  the wait gives the CMA the
        // time to be released by the pools that ARE dying, and it gives
        // the other streams the time to finish their own rebuild.
        //
        // the wait is CAPPED: the pipeline must recover, and a wait that
        // grows for ever would turn a transient pressure into a permanent
        // outage.
        //
        // the delay is taken BEFORE the rebuild (and not after a failure),
        // so that the first failure of a burst is already slowed down.
        {
            int delay = 0;
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                if (m_rebuild_failures > 0) {
                    delay = rebuild_backoff_delay_ms(m_rebuild_failures);
                }
            }
            if (delay > 0) {
                VP_WARN(vp_utils::string_format(
                    "[%s] the rebuild is delayed by %d ms (%d consecutive rebuild "
                    "failures): the CMA is under pressure and the rebuilds must "
                    "not feed each other",
                    node_name.c_str(), delay, m_rebuild_failures));
                // the sleep is done WITHOUT the lock of the statistics: the
                // wait must not block the other threads of the node (the
                // publisher, the feeder).
                //
                // it is interruptible: the stop of the node ends the wait.
                const auto deadline = std::chrono::steady_clock::now() +
                                      std::chrono::milliseconds(delay);
                while (std::chrono::steady_clock::now() < deadline) {
                    std::this_thread::sleep_for(std::chrono::milliseconds(20));
                    if (!m_feeder_run.load()) {
                        break;
                    }
                }
            }
        }

        // ------------------------------------------------------------------
        // THE SERIALISATION OF THE REBUILD (the P0 fix).
        // ------------------------------------------------------------------
        std::lock_guard<std::mutex> rebuild_guard(rebuild_mutex());

        close_decoder();
        if (!open_decoder()) {
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                m_rebuild_failures++;
                m_rebuild_failures_total++;
            }
            VP_WARN(vp_utils::string_format(
                "[%s] the decoder could not be rebuilt after %s, reconnecting...",
                node_name.c_str(), reason ? reason : "unknown"));
            close_stream();
        }
        else {
            // the rebuild SUCCEEDED: the failures are forgotten.
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                m_rebuild_failures = 0;
                // the counter of the rebuilds that succeeded: it is the
                // counterpart of m_rebuild_failures_total.
                m_rebuilds_total++;

                // THE BACKOFF IS RESET BY A SUCCESSFUL REBUILD.
                //
                // it used to be reset ONLY when a picture was published,
                // and that is a DEADLOCK for a stream that publishes
                // nothing: the counter stayed at the ceiling, every later
                // resynchronisation was refused ("the channel is left
                // alone"), and the camera never came back.
                //
                // MEASURED ON THE BOARD: after one hour, src_8 was refused
                // thirty five times in a row, once a minute, and its
                // stream was lost for good, while every other camera (whose
                // key frame deadline fired and reopened its stream)
                // recovered.
                //
                // a rebuild that SUCCEEDS has just given the decoder a
                // fresh channel: it is a new attempt, and it deserves the
                // full budget of the backoff.
                m_resync_backoff = 0;
                m_resync_last_published_frames = m_published_frames;
            }
        }

        // the quota of the held pictures is reset: the frames of the old
        // channel are gone, and their places must not stay reserved.
        //
        // THE GENERATION IS INCREASED (the P0 fix): the frames of the old
        // generation are still alive in the pipeline, and they will give
        // their place back when they disappear.  without the generation,
        // they would decrement the counter of the new generation, and the
        // quota would stop being a bound.
        {
            std::lock_guard<std::mutex> guard(m_quota_mutex);
            m_held_frames = 0;
            m_generation++;
        }
        m_quota_cv.notify_all();

        // the feeder waits for the next key frame: the access units that
        // come before it reference pictures that the decoder does not have
        // any more, and feeding them would recreate the mosaics.
        m_resync_pending = true;
    }

    // ------------------------------------------------------------------
    // THE WATCHDOG OF THE SOURCE.
    // ------------------------------------------------------------------
    //
    // it is called from the loop that publishes the pictures, and it
    // watches the WHOLE source: the feeder (the access units) and the
    // decoder (the pictures).
    //
    // WHY IT EXISTS (the P4 fix):
    //
    // a source that stops producing is a DEAD STREAM, and nothing noticed
    // it.  the measurement on the board is the proof:
    //
    //   - the feeder of the camera 1 stayed in the retry loop for more
    //     than an hour, with a cpu time of 1093 seconds (it was the
    //     hottest thread of the process),
    //   - the counters of the channel were FROZEN (pictures: 24063,
    //     backpressure: 43992, lost: 0),
    //   - the client received NOTHING (the rtp bytes of the stream were
    //     zero),
    //   - and the only visible sign was the pile up of 3.5MB of rtp in
    //     the receive queue of the kernel: the feeder was not reading the
    //     socket any more.
    //
    // the watchdog rebuilds the channel when the source is silent for
    // longer than its timeout.  the rebuild is the SAFE operation (see
    // request_key_frame_resync): it gives the channel a new pool of output buffers,
    // and the stream restarts on the next key frame.
    //
    // it is a WATCHDOG: it only acts when the source is REALLY dead, and
    // it is bounded by the same timeout as the encoder (5 seconds).
    //
    // ------------------------------------------------------------------
    // WHY THE CHANNEL IS RESET AND NOT REBUILT (this is the P5 fix):
    //
    // the rebuild was the operation of the P4 fix, and it was WRONG: it
    // asked the video buffer module for a NEW pool of dma buffers every
    // time, and the slots of that module are a FIXED RESOURCE (16 on the
    // k3):
    //
    //   [VB][ERR] VB_CreatePool: no free pool slot, max=16
    //   [MPP-ERROR] vdec_create_ext_pool_size: VB_CreatePool failed
    //   [MPP-ERROR] VDEC_EnableChn: vdec_create_ext_pool failed
    //
    // the old pool is only released when the LAST frame that holds one of
    // its buffers disappears, and the frames that are in flight in the
    // pipeline hold them for a long time.  the rebuild therefore LEAKS a
    // pool per rebuild.
    //
    // the measurement on the board is conclusive:
    //
    //   - the watchdog of the source of the camera 1 fired 7259 times,
    //   - the video buffer module ran out of its 16 slots,
    //   - the 232 "VB_CreatePool failed" errors are all on the channels
    //     that were rebuilt,
    //   - and the stream of the camera 1 was frozen at 31581 pictures
    //     with 0 fps, while the four other streams ran at 28-30 fps.
    //
    // the watchdog now RESETS the channel: the pending pictures and the
    // reference chain are thrown away (that is what the rebuild did), and
    // the pool of the buffers is KEPT: no slot is ever consumed, and the
    // recovery can happen as many times as it is needed.
    // ------------------------------------------------------------------
    // ------------------------------------------------------------------
    // THE BACKOFF OF THE WATCHDOG (this is the P5 fix).
    // ------------------------------------------------------------------
    //
    // a watchdog that fires every 5 seconds on a stream that stays dead
    // is a STORM: it rebuilds (or resets) the channel 12 times a minute,
    // and it drowns the log.
    //
    // the timeout is therefore DOUBLED after every firing, up to a
    // ceiling: a stream that comes back is detected quickly (the first
    // timeout is the nominal one), and a stream that stays dead is
    // retried less and less often.
    //
    // the timeout goes back to the nominal one as soon as the source
    // publishes a picture again: the backoff only counts the CONSECUTIVE
    // failures.
    // ------------------------------------------------------------------
    void vp_mpp_vdec_node::check_watchdog() {
        const int timeout_ms = m_config.decoder_watchdog_ms;
        if (timeout_ms <= 0) {
            return;
        }

        const auto now = std::chrono::steady_clock::now();

        // the effective timeout: it is the nominal one, doubled after every
        // consecutive firing, up to the ceiling.
        //
        // THE WATCHDOG MUST BE LONGER THAN THE GOP OF THE CAMERA.
        //
        // its recovery destroys the decoder channel, which throws the chain
        // of the reference frames away: the stream then waits for the next
        // key frame, which comes one gop later, and publishes nothing during
        // that whole time.  with a timeout that is shorter than (or equal
        // to) the gop, the watchdog fires AGAIN during the wait, throws the
        // channel away again, and the camera never publishes a picture: it
        // is a self sustaining loop, and it is why a different camera is
        // dead after every restart (whichever one loses the race).
        //
        // the gop that was measured on THIS stream is therefore the floor of
        // the timeout (two gops, so that a wait spans a gop and a half with
        // margin).
        int effective_timeout_ms = timeout_ms;
        {
            std::lock_guard<std::mutex> guard(m_stat_mutex);
            // the gop of the camera is the floor of the timeout (see the
            // note above, and vp_rtsp_client::deadline_for).
            //
            // TWO gops, not one: the recovery of the watchdog destroys the
            // reference chain, and the stream then waits for the NEXT key
            // frame, which comes a whole gop later.  a floor of one gop
            // would put the next firing exactly on the key frame, and the
            // race would decide again.
            effective_timeout_ms = vp_media::vp_rtsp_client::deadline_for(
                effective_timeout_ms, m_client.key_frame_interval_ms(), 2, 1);
            if (m_last_publish_time.time_since_epoch().count() == 0) {
                // the first picture has not been published yet: the source
                // is starting, it is not dead.
                m_last_publish_time = now;
                m_last_read_time = now;
                return;
            }
            if (m_watchdog_backoff > 0) {
                effective_timeout_ms = std::max(effective_timeout_ms, std::min(
                    m_config.decoder_watchdog_max_ms,
                    timeout_ms << std::min(m_watchdog_backoff, 10)));
            }
        }
        const auto timeout = std::chrono::milliseconds(effective_timeout_ms);

        // the decoder publishes nothing for a long time: the source is
        // dead.
        if (now - m_last_publish_time < timeout) {
            return;
        }

        // the feeder is not reading the camera either: the source is
        // really dead (a camera that is gone, a decoder that is stuck).
        //
        // THE WAIT FOR A KEY FRAME READS TOO: while the feeder waits for the
        // key frame of a resynchronisation, the access units it consumes do
        // not reach the main loop, and m_last_read_time is therefore NOT
        // refreshed by them.  the counter of the wait is the evidence that
        // the socket is being drained, and a source that is being read is
        // not a dead source (see the note of m_key_frame_wait_discarded).
        uint64_t wait_discarded = 0;
        {
            std::lock_guard<std::mutex> guard(m_stat_mutex);
            wait_discarded = m_client.key_frame_wait_discarded();
            if (wait_discarded != m_key_frame_wait_discarded_seen) {
                m_key_frame_wait_discarded_seen = wait_discarded;
                m_last_read_time = now;
            }
        }
        if (now - m_last_read_time < timeout) {
            return;
        }

        {
            std::lock_guard<std::mutex> guard(m_stat_mutex);
            m_source_restarts++;
            // the reference is reset: the watchdog must not fire again
            // while the channel is being recovered.
            m_last_publish_time = now;
            m_last_read_time = now;
            // the backoff is increased: the next firing waits twice as
            // long (up to the ceiling).
            m_watchdog_backoff++;
        }

        VP_WARN(vp_utils::string_format(
            "[%s] the source has published nothing for %d ms: the decoder channel "
            "is rebuilt (the stream was dead)",
            node_name.c_str(), effective_timeout_ms));

        // ------------------------------------------------------------------
        // THE REBUILD OF THE CHANNEL.
        // ------------------------------------------------------------------
        //
        // it is the SAME operation as the one of the resynchronisation (see
        // vp_mpp_vdec_node::rebuild_decoder): the channel is DESTROYED and
        // CREATED again, because it is the only operation that gives the
        // decoder a usable output queue (see the note of
        // vp_mpp_vdec_channel::reset: VDEC_Reset leaves the decoder without
        // any output buffer, because handleFlush does a streamoff of the
        // output port and skips the re-queue of the external buffers).
        //
        // the function takes the GLOBAL rebuild lock and it resets the
        // quota with the generation, so the two paths cannot drift apart
        // any more.
        rebuild_decoder("the watchdog");

        // ------------------------------------------------------------------
        // THE GRADED RECOVERY: THE SESSION ITSELF.
        // ------------------------------------------------------------------
        //
        // the rebuild above only recreates the DECODER channel.  when the
        // RTSP session is the broken part, that rebuild changes nothing:
        // the next round reads the same unusable bytes, and the stream
        // stays dead while the watchdog fires again and again (the board
        // showed a rebuild every 60 seconds, for hours, on four cameras).
        //
        // the session is therefore thrown away after a few consecutive
        // rounds without a single published picture.  it is only REQUESTED
        // here: the feeder owns the client, and it performs the rebuild at
        // a point where it is not reading the socket.
        if (m_config.session_rebuild_after_watchdog_rounds > 0) {
            int rounds = 0;
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                rounds = m_watchdog_backoff;
            }
            if (rounds >= m_config.session_rebuild_after_watchdog_rounds) {
                VP_WARN(vp_utils::string_format(
                    "[%s] %d consecutive watchdog rounds without a picture: the "
                    "RTSP session is rebuilt as well (the socket is closed, the "
                    "backlog is discarded)",
                    node_name.c_str(), rounds));
                m_session_rebuild_requested.store(true);
            }
        }
    }

    vp_mpp_vdec_node::vp_publish_outcome vp_mpp_vdec_node::publish_next_frame() {
        // the channel is snapshotted under the guard: the feeder may close
        // it at any time (a failure of the stream makes it reopen).  the
        // snapshot keeps the channel ALIVE for the duration of the call:
        // the channel is reference counted, and it is only disabled and
        // destroyed when the last reference disappears.
        std::shared_ptr<vp_mpp_vdec_channel> channel;
        {
            std::lock_guard<std::mutex> guard(m_stream_mutex);
            channel = m_channel;
        }
        if (!channel) {
            return vp_publish_outcome::idle;
        }

        VideoFrameInfo info;
        memset(&info, 0, sizeof(info));

        const int ret = VDEC_GetFrame(channel->channel_id(), &info,
                                      static_cast<U32>(m_config.frame_timeout_ms));
        if (ret != ERR_VDEC_OK) {
            if (ret == ERR_VDEC_TIMEOUT || ret == ERR_VDEC_NO_FRAME) {
                // no picture yet: the decoder is a frame behind, it is the
                // normal behaviour of a pipeline that decodes in real time.
                // it is a WAIT, not a drop.
                return vp_publish_outcome::idle;
            }
            if (ret == ERR_VDEC_EOS) {
                return vp_publish_outcome::idle;
            }
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                m_decoder_errors++;
            }
            VP_WARN(vp_utils::string_format("[%s] VDEC_GetFrame failed: %d",
                                            node_name.c_str(), ret));
            return vp_publish_outcome::dropped;
        }

        // the geometry of the picture, it is the geometry of the stream.
        const int width = static_cast<int>(info.stVdecFrameInfo.stCommFrameInfo.u32Width);
        const int height = static_cast<int>(info.stVdecFrameInfo.stCommFrameInfo.u32Height);
        if (width <= 0 || height <= 0) {
            VP_WARN(vp_utils::string_format(
                "[%s] the decoded picture has no geometry, it is dropped", node_name.c_str()));
            m_channel->release_frame(info.ulBufferId);
            return vp_publish_outcome::dropped;
        }

        // ------------------------------------------------------------------
        // THE DECIMATE MODE OF THE SKIP (the G-13 fix).
        // ------------------------------------------------------------------
        //
        // WHY IT IS HERE, and not in the feeder:
        //
        // the GOP mode of the skip drops the access units BEFORE the
        // decoder, and it saves the compute of the decoder.  it cannot
        // honour the promise of the interface ("one frame out of
        // (skip_interval + 1)"), because the skip interval is counted in
        // KEY FRAMES and the key frame cadence is a property of the
        // camera (5.00 s on the bench of the board): the skipped cameras
        // published 0.031 fps instead of the 6 fps that the interface
        // promises, and their frames NEVER EXISTED, so the merge had
        // nothing to arbitrate.
        //
        // the decimate mode drops the DECODED PICTURES, at the
        // publication: the reference chain is never broken (every access
        // unit reaches the decoder), and the rate that is promised is
        // the rate that is delivered.
        //
        // the pictures that are dropped here NEVER reach the encoder, the
        // OSD and the NPU: the savings are exactly where the priority of
        // the L1 needs them (the NPU is the scarce resource).
        //
        // THE RATE:
        //
        // the mode publishes one picture out of (skip_interval + 1), and
        // it can also publish at an EXPLICIT rate (skip_target_fps),
        // which is the form of the promise that a deployment can state
        // in pictures per second.
        if ((m_config.skip_interval > 0 && m_config.skip_decimate) || m_config.adaptive_rate) {
            bool publish = true;
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                const auto now = std::chrono::steady_clock::now();

                // ----------------------------------------------------------------
                // THE CLOSED LOOP (the adaptive rate).
                // ----------------------------------------------------------------
                //
                // the controller reads the two signals of the decoder, which
                // are the counters below (they are guarded by this very
                // mutex), and it decides the rate of the next period.
                //
                // it runs HERE because this is the point where a picture is
                // about to be consumed: the backpressure and the idle polls
                // of the period are exactly the ones that this stream has
                // produced.
                if (m_config.adaptive_rate) {
                    const uint64_t now_us = static_cast<uint64_t>(
                        std::chrono::duration_cast<std::chrono::microseconds>(
                            now.time_since_epoch()).count());
                    // THE PRESSURE OF THE VPU IS NOT ONLY THE DECODER.
                    //
                    // the backpressure of the input queue of the decoder is
                    // one signal, but the drops of the queues of the node
                    // are the other one: the out queue drops when the
                    // DOWNSTREAM (the merge of the detector, the npu) is
                    // slower than the rate of the publication.  a stream
                    // whose pictures are dropped downstream is publishing
                    // too fast, exactly as a stream whose access units meet
                    // a full decoder.
                    //
                    // the two are summed: both mean "the rate is above what
                    // the pipeline can take".
                    //
                    // THE DROPS OF THE DOWNSTREAM ARE WEIGHTED, THOUGH.
                    //
                    // the drops of the merge are the pressure of the NPU,
                    // and the NPU is NOT the resource that this rate
                    // protects: the pictures that the merge drops are the
                    // ones that would not be detected, and the VIDEO stream
                    // does not go through the merge at all (the osd and the
                    // encoder are fed by the source).  counting them at
                    // full weight made the loop cut the rate of the CAMERA
                    // (and therefore the rate of the PUBLISHED VIDEO) to
                    // follow the throughput of the detector: measured on the
                    // board, 12 cameras fell from 17 fps of video to 6.6 fps
                    // with the adaptive rate ON.
                    //
                    // the drops therefore count for a FRACTION: they still
                    // pull the rate down when the detector is really the
                    // bottleneck, but they cannot alone starve the video.
                    const uint64_t dropped_total =
                        static_cast<uint64_t>(this->dropped_frame_count());
                    const uint64_t weighted_drops =
                        dropped_total / std::max<uint64_t>(1, m_config.adaptive_drop_weight);
                    const auto decision = m_rate_controller.update(
                        m_sent_streams, m_decoder_backpressure + weighted_drops,
                        m_decoder_idle_polls, now_us);
                    m_adaptive_fps = decision.fps;
                    if (decision.why == vp_utils::vp_rate_controller_decision::reason::lower) {
                        m_adaptive_lowers++;
                    }
                    else if (decision.why == vp_utils::vp_rate_controller_decision::reason::raise) {
                        m_adaptive_raises++;
                    }
                }

                // the rate of the publication: the controller owns it when it
                // is on, the explicit target otherwise.
                //
                // WHEN THE RATE IS FOR THE DETECTION ONLY, the VIDEO is not
                // decimated at all: the detector drops the surplus on its
                // own queue (by channel, keeping the freshest frames), and
                // the pictures that the user WATCHES keep flowing at the
                // rate of the camera.
                const double target_fps = (m_config.adaptive_rate && !m_config.adaptive_rate_detection_only)
                    ? m_adaptive_fps
                    : m_config.skip_target_fps;

                m_decimate_counter++;
                if (target_fps > 0.0) {
                    // the EXPLICIT rate: the picture is published when the
                    // gap since the last one is at least the period of
                    // the target.
                    const double period_s = 1.0 / target_fps;
                    const auto period = std::chrono::duration_cast<
                        std::chrono::steady_clock::duration>(
                        std::chrono::duration<double>(period_s));
                    publish = (m_last_decimate_publish.time_since_epoch().count() == 0) ||
                              (now - m_last_decimate_publish >= period);
                }
                else {
                    // the INTERFACE of the skip interval: one picture out
                    // of (skip_interval + 1).
                    publish = (m_decimate_counter % (m_config.skip_interval + 1)) == 0;
                }
                if (publish) {
                    m_last_decimate_publish = now;
                    m_decimate_counter = 0;
                }
                else {
                    m_decimated_pictures++;
                }
                m_last_decoded_time = now;
            }
            if (!publish) {
                // the picture is given back to the decoder at once: it is
                // not published, so nobody will release it.
                channel->release_frame(info.ulBufferId);
                return vp_publish_outcome::decimated;
            }
        }

        // the description of the dma buffer, in the vocabulary of the
        // framework.
        auto frame = std::make_shared<vp_objects::vp_hw_frame>();
        frame->pixel_format = vp_objects::vp_hw_pixel_format::NV12;
        frame->width = width;
        frame->height = height;
        frame->pts_us = info.stVFrame.u64PTS;
        frame->color_range = vp_objects::vp_hw_color_range::limited;

        // the planes of the picture.
        //
        // the decoder gives ONE dma buffer for the whole picture: the
        // chroma plane follows the luma one in the same buffer.
        const uint32_t plane_count =
            info.stVFrame.u32PlaneNum > 0 ? info.stVFrame.u32PlaneNum : 1;
        const uint32_t stride =
            info.stVFrame.u32PlaneStride[0] > 0
                ? info.stVFrame.u32PlaneStride[0]
                : static_cast<uint32_t>(m_config.align > 0
                                            ? ((width + m_config.align - 1) / m_config.align) * m_config.align
                                            : width);
        frame->stride = static_cast<int>(stride);
        frame->plane_strides.clear();
        frame->fds.clear();
        frame->vir_addrs.clear();

        for (uint32_t i = 0; i < plane_count && i < 2; i++) {
            // THE STRIDE OF EACH PLANE.
            //
            // the sdk gives a stride PER PLANE: the luma of the nv12 is
            // 1920 bytes wide and the chroma is INTERLEAVED, so it is also
            // 1920 bytes wide, but the two strides are NOT the same in
            // every configuration (a decoder that works on a buffer whose
            // chroma is aligned differently gives a different stride for
            // the chroma).
            //
            // the code used to force the stride of the luma on the chroma
            // as well: the blit of the labels then wrote the chroma of a
            // line at the wrong place, and it walked out of the buffer
            // (the SIGSEGV of the shared batch mode).
            //
            // the stride of the sdk is used as it is, and the fallback
            // (the stride of the luma) is only used when the sdk does not
            // give one.
            const uint32_t plane_stride =
                info.stVFrame.u32PlaneStride[i] > 0
                    ? info.stVFrame.u32PlaneStride[i]
                    : stride;
            frame->plane_strides.push_back(static_cast<int>(plane_stride));
            frame->fds.push_back(static_cast<int>(info.stVFrame.u32Fd[i]));
            frame->vir_addrs.push_back(
                reinterpret_cast<void*>(info.stVFrame.ulPlaneVirAddr[i]));
        }

        // ----------------------------------------------------------------
        // THE QUOTA OF THE HELD PICTURES (the P6 fix).
        // ----------------------------------------------------------------
        //
        // the place in the quota is reserved BEFORE the picture is
        // published, and it is given back when the frame disappears (the
        // lambda of the buffer owner below).
        //
        // the quota is what keeps the decoder ALIVE: it guarantees that
        // the application never holds more pictures than the pool of the
        // output buffers of the decoder has, so the decoder always has a
        // free buffer and it never stops decoding.
        //
        // when the quota is full, the picture is NOT published and its
        // buffer is given back to the decoder: the pipeline skips a late
        // picture and it goes on, which is the right behaviour for a live
        // pipeline.
        uint32_t slot_generation = 0;
        const bool has_slot = acquire_frame_slot(slot_generation);
        if (!has_slot) {
            {
                std::lock_guard<std::mutex> guard(m_stat_mutex);
                m_quota_drops++;
            }
            // the buffer is given back to the decoder: it is not published,
            // so nobody will release it.
            channel->release_frame(info.ulBufferId);
            return vp_publish_outcome::dropped;
        }

        // the owner of the buffer: the dma buffer is given back to the
        // decoder when the last reference to the frame disappears.
        //
        // the holder of the channel is captured: the channel is alive as
        // long as the frame is, and the frame gives its buffer back while
        // the channel is still enabled.
        //
        // the place in the quota is given back here too: it is the release
        // side of the reserve of acquire_frame_slot, and it is what wakes
        // the publisher up when the pipeline is behind.
        //
        // the SNAPSHOT taken at the top of the function is used here, and
        // NOT m_channel: the feeder may have reset it in the meantime (a
        // failure of the stream makes it reopen the connection), and the
        // lambda would then dereference a null pointer.
        const unsigned long buffer_id = info.ulBufferId;
        //
        // THE SELF REFERENCE IS WEAK (the teardown fix).
        //
        // WHY:
        //
        // the STRONG capture of shared_from_this() creates a REFERENCE
        // CYCLE: the node holds the frames of its queues, and the frame
        // holds the node.  the node is then never released by the count of
        // the references, and its destructor only runs when the frames
        // happen to be gone.
        //
        // it is WORSE than a leak: the destructor of the node JOINS the
        // thread of the node, and that thread calls publish_next_frame(),
        // which calls shared_from_this().  at that moment the count of the
        // strong references is ZERO (the destructor is running), so
        // shared_from_this() THROWS std::bad_weak_ptr, the exception leaves
        // the thread of the node, and std::terminate() kills the process
        // with SIGABRT:
        //
        //   terminate called after throwing an instance of 'std::bad_weak_ptr'
        //
        // it happens at the END of the run, after the encoder has been
        // released, so it looks like a fault of the encoder: it is not.
        //
        // the weak reference fixes both problems: it does not create a
        // cycle, and it does not throw when the node is gone.  the release
        // of the quota is skipped when the node is dead: nobody waits for
        // it any more.
        frame->buffer_owner = std::make_shared<vp_objects::vp_hw_frame::vp_hw_buffer_owner>(
            [channel, buffer_id, slot_generation,
             self = weak_from_this()]() {
                channel->release_frame(buffer_id);
                // the drain counter of the channel is decremented: the
                // channel may now be drained (and its pool released) if
                // this was the last live frame.
                channel->release_frame_slot();
                const auto locked = self.lock();
                if (locked) {
                    std::static_pointer_cast<vp_mpp_vdec_node>(locked)
                        ->release_frame_slot(slot_generation);
                }
            });

        // ----------------------------------------------------------------
        // THE GEOMETRY OF THE BUFFER.
        // ----------------------------------------------------------------
        //
        // it is logged ONCE per stream: it is the proof that the strides
        // and the addresses of the planes are the ones the sdk gave.
        //
        // it matters because the blit of the labels writes the chroma of
        // the picture: it walks the buffer with the strides of the planes,
        // and a wrong stride walks out of the buffer (a SIGSEGV).
        if (!m_geometry_logged) {
            m_geometry_logged = true;
            VP_INFO(vp_utils::string_format(
                "[%s] the geometry of the decoded picture: %dx%d, stride=>%d, "
                "planes=>%u, strides=>[%d %d], chroma at +%d bytes",
                node_name.c_str(), width, height, frame->stride,
                plane_count,
                frame->plane_strides.size() > 0 ? frame->plane_strides[0] : 0,
                frame->plane_strides.size() > 1 ? frame->plane_strides[1] : 0,
                (frame->vir_addrs.size() > 1 && frame->vir_addrs[1] != nullptr)
                    ? static_cast<int>(
                        reinterpret_cast<const uint8_t*>(frame->vir_addrs[1]) -
                        reinterpret_cast<const uint8_t*>(frame->vir_addrs[0]))
                    : -1));
        }

        // the callback that reads the picture on the host: it is only
        // called when a node really needs the pixels.
        vp_media::attach_hw_frame_cpu_reader(frame);

        // ----------------------------------------------------------------
        // THE DRAIN COUNTER OF THE CHANNEL (the P0 fix).
        // ----------------------------------------------------------------
        //
        // the frame is alive and it holds a dma buffer of the pool of the
        // channel: the channel is counted as holding one more live frame.
        // it is decremented by the buffer owner when the last reference to
        // the frame disappears.
        //
        // it is what makes the drain of close_decoder() exact: the rebuild
        // waits until the old channel holds no frame any more, so its pool
        // (and its CMA) is released BEFORE the new channel allocates its
        // own.
        channel->acquire_frame();

        {
            std::lock_guard<std::mutex> guard(m_stat_mutex);
            m_published_frames++;
            // the watchdog needs to know that the source is ALIVE.
            m_last_publish_time = std::chrono::steady_clock::now();
            // the source is alive again: the backoff of the watchdog goes
            // back to the nominal timeout.  only the CONSECUTIVE failures
            // are counted, so a stream that flaps does not stay on a long
            // timeout for ever.
            m_watchdog_backoff = 0;
            // the session rebuild worked: the failure streak is over.
            m_session_rebuild_failures = 0;
        }
        publish_hw_frame(frame, m_fps);
        return vp_publish_outcome::published;
    }

    std::string vp_mpp_vdec_node::to_string() {
        return m_rtsp_url;
    }

    // the statistics of the decoder.
    vp_mpp_vdec_node::vp_mpp_vdec_stat vp_mpp_vdec_node::stat() const {
        vp_mpp_vdec_stat result;

        std::lock_guard<std::mutex> guard(m_stat_mutex);
        result.sent_streams = m_sent_streams;
        result.published_frames = m_published_frames;
        result.decoder_errors = m_decoder_errors;
        result.decoder_backpressure = m_decoder_backpressure;
        // THE TWO ARE NOT THE SAME EVENT, and the assignment must not be
        // swapped:
        //
        //   decoder_resyncs           the REBUILDS of the channel (the
        //                              decoder is sick, and it is expensive)
        //   decoder_key_frame_resyncs  the CHEAP resynchronisations (the
        //                              stream is sick: a lost access unit)
        //
        // they were swapped, which made a report read the rebuild of a
        // channel as a lost packet (and the reverse).
        result.decoder_resyncs = m_rebuilds_total;
        result.decoder_key_frame_resyncs = m_decoder_key_frame_resyncs;
        result.decoder_rebuilds = m_rebuilds_total;
        result.session_rebuilds = m_session_rebuilds;
        // the depth of the queue of the access units that wait for the
        // decoder: it is the measure of the coupling between the source
        // and the consumer.
        result.rtsp_queue_depth = m_pending_stream_frames;
        // the access units that were dropped because that queue was full.
        result.rtsp_queue_drops = m_decoder_backpressure;
        result.broken_reference_drops = m_broken_reference_drops;
        result.discontinuity_flushes = m_discontinuity_flushes;
        result.resync_refused = m_resync_refused;
        result.drain_timeouts = m_drain_timeouts;
        result.rebuild_failures = m_rebuild_failures_total;
        result.decoder_retries = m_decoder_retries;
        result.decoder_lost = m_decoder_lost;
        result.reconnections = m_reconnections;
        result.open_failures = m_open_failures_reported;
        result.camera_silent = m_camera_silent;
        result.decoder_drops = m_decoder_drops;
        result.rtp_gap_packets = m_client.rtp_gap_packets();
        result.rtp_gap_events = m_client.rtp_gap_events();
        result.rtp_reordered = m_client.rtp_reordered();
        result.rtp_orphan_fragments = m_client.rtp_orphan_fragments();
        result.resync_fallback_calls = m_client.resync_fallback_calls();
        result.resync_fallback_bytes = m_client.resync_fallback_bytes();
        result.resync_aac_calls = m_client.resync_aac_calls();
        result.foreign_ssrc_packets = m_client.foreign_ssrc_packets();
        result.wrong_payload_type_packets = m_client.wrong_payload_type_packets();
        result.broken_access_units = m_client.broken_access_units();
        result.discovered_streams = m_client.discovered_streams();
        result.stream_switches = m_client.stream_switches();
        result.evicted_streams = m_client.evicted_streams();
        for (int i = 0; i < 6; i++) {
            result.gap_hist[i] = m_client.gap_hist(i);
        }
        result.gap_max = m_client.gap_max();
        result.decoder_idle_polls = m_decoder_idle_polls;
        result.quota_drops = m_quota_drops;
        result.source_restarts = m_source_restarts;
        result.read_packets = m_read_packets;
        result.skipped_access_units = m_skipped_access_units;
        result.keyframes_read = m_keyframes_read;
        result.decimated_pictures = m_decimated_pictures;
        result.adaptive_fps = m_adaptive_fps;
        result.adaptive_lowers = m_adaptive_lowers;
        result.adaptive_raises = m_adaptive_raises;
        result.read_us = m_read_us;
        result.send_us = m_send_us;
        result.publish_us = m_publish_us;
        result.pending_stream_frames = m_pending_stream_frames;
        result.pending_decoded_frames = m_pending_decoded_frames;
        result.stream_open = m_stream_open;
        result.decoder_open = m_decoder_open;
        result.codec = m_codec;
        result.width = m_width;
        result.height = m_height;
        result.fps = m_fps;
        return result;
    }

    // the last error of the rtsp client.
    //
    // it is the observable of the T5.4-c test: the client is the only one
    // that sees the bytes of the network, and it is the one that reports
    // the malformed message.
    std::string vp_mpp_vdec_node::last_error() const {
        return m_client.last_error();
    }

    // true when the hardware decoder of the board is usable.
    //
    // it PROBES the board in two steps:
    //
    //   1. the v4l2 devices of the codecs: the sdk walks the /dev/video*
    //      nodes and it looks for a device that can turn a stream into
    //      frames. it is the only reliable probe: the sdk itself prints an
    //      error and KEEPS GOING when the device is missing, so the
    //      decoder module can be "initialised" on a machine that has no
    //      board at all.
    //   2. the decoder module of the sdk: it initialises the shared
    //      memory, the dma heap and the pools of the video buffer module.
    //
    // it is the way a pipeline knows whether it can run on the hardware or
    // whether it must fall back on the cpu path. the probe is cheap and it
    // does not disturb the other nodes: the runtime is reference counted,
    // the module is really released only when the last user releases it.
    bool vp_mpp_vdec_node::hardware_decoder_available() {
        // the codecs of the board.
        if (check_v4l2_linlonv5v7() != MPP_TRUE) {
            VP_ERROR(vp_utils::string_format(
                "[mpp] no hardware codec was found on this machine (/dev/video* is missing)"));
            return false;
        }

        auto module = vp_mpp_vdec_module::acquire();
        if (!module) {
            return false;
        }
        // the module is released here: the runtime releases the sdk itself
        // when the last user is gone.
        module.reset();
        return true;
    }
}

#endif // VP_WITH_MPP
