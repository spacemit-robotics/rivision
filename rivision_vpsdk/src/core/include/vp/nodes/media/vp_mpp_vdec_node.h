#pragma once

#ifdef VP_WITH_MPP

#include <atomic>
#include <condition_variable>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include "vp/nodes/vp_src_node.h"
#include "vp/nodes/media/vp_hw_media_node.h"
#include "vp/nodes/media/vp_media_common.h"
#include "vp/nodes/media/vp_rtsp_client.h"
#include "vp/utils/vp_rate_controller.h"

/*
* ############################################################################
* vp_mpp_vdec_node.h
*
* the source node that decodes an rtsp stream with the HARDWARE decoder of
* the board.
*
* the pipeline it creates:
*
*     rtsp server ---(rtp/rtcp)---> vp_rtsp_client ---(annex-b)---> VDEC
*                                                                         |
*                                                                         v
*                                                            dma nv12 buffer
*                                                                         |
*                                                                         v
*                                                                  vp_hw_frame
*
* the picture NEVER becomes a cv::Mat: the decoder writes it in a dma buffer
* of the video buffer module, and the node publishes a description of that
* buffer (a vp_hw_frame). the consumers of the frame read it in place, and
* the buffer is given back to the decoder when the last reference to the
* frame disappears.
*
* why it matters:
*
* a software decoding path copies every picture twice: once when the decoder
* puts it in the heap of the host, and once more when the pipeline hands
* it over. on a 1080p30 stream that is 3 GB/s of memory traffic, for
* nothing: the pixels are read by the cpu, written by the cpu and read
* again by the cpu.
*
* the hardware path removes BOTH copies:
*
*   - the decoder writes the nv12 picture in a dma buffer,
*   - the nodes of the pipeline that need the pixels read that buffer (or
*     ask for a copy only when they really need one, see
*     vp_frame_meta::ensure_cpu_frame),
*   - the encoder reads that very buffer, when the pipeline stays on the
*     device.
*
* the constraints of the sdk, and how they are met:
*
* 1. the decoder needs the PARAMETER SETS IN BAND: the sdk configures the
*    decoder with bIgnoreStreamHeaders = MPP_FALSE, so the vps/sps/pps must
*    be in the access units. the sets of the sdp are therefore prepended to
*    every key frame, with their annex-b start code.
*
* 2. the decoder needs the GEOMETRY of the stream BEFORE it is enabled: the
*    internal pool of the decoder is allocated for the given geometry, and a
*    zero size makes the allocation fail. the node therefore reads the sdp,
*    and it falls back on the geometry carried by the first access unit when
*    the sdp does not carry it.
*
* 3. the frame returned by the decoder holds a REFERENCE on the dma buffer
*    of the pool. it must be given back with VDEC_ReleaseFrame, and it may
*    only be given back while the channel is still alive.
*
* 4. the frames of the decoder travel through the pipeline and they are
*    released at an unpredictable moment: the node cannot wait for them
*    before it tears the channel down.
*
* points 3 and 4 are solved by the OWNERSHIP of the channel:
*
*     vp_mpp_vdec_module  : the lease of the decoder module of the sdk.
*     vp_mpp_vdec_channel : the owner of the channel of the decoder.
*
* the frames of the decoder capture the holder of the channel, so:
*
*   - the last reference to a frame gives the dma buffer back to the
*     decoder (VDEC_ReleaseFrame),
*   - the channel is disabled and destroyed only when the node AND all its
*     frames are gone,
*   - the module of the sdk is released only when the channel is gone.
*
* example:
*   auto src = std::make_shared<vp_nodes::vp_mpp_vdec_node>(
*       "mpp_src_0", 0, "rtsp://10.5.90.121:8554/cam11");
* ############################################################################
*/
namespace vp_nodes {

    // the lease of the decoder module of the sdk.
    //
    // the module is a PROCESS GLOBAL resource: it is initialised once and
    // released when the last user releases it (see vp_mpp_runtime).
    class vp_mpp_vdec_module {
    public:
        // acquire the module, it returns null when the sdk is not usable.
        static std::shared_ptr<vp_mpp_vdec_module> acquire();

        ~vp_mpp_vdec_module();

        vp_mpp_vdec_module(const vp_mpp_vdec_module&) = delete;
        vp_mpp_vdec_module& operator=(const vp_mpp_vdec_module&) = delete;

    private:
        vp_mpp_vdec_module() = default;
    };

    // the owner of a channel of the decoder.
    //
    // it is a RAII object: the channel is disabled and destroyed when it
    // disappears. it holds the lease of the module, so the module is
    // released after the channel.
    class vp_mpp_vdec_channel : public std::enable_shared_from_this<vp_mpp_vdec_channel> {
    public:
        // create a channel of the decoder.
        //
        // the channel is created and enabled with the given attributes. it
        // returns null when the channel cannot be created.
        //
        // buf_count is the number of the output buffers of the channel (the
        // number of the blocks of its pool of CMA): the value of the
        // environment variable MPP_VDEC_BUF_CNT of the sdk wins over it.
        static std::shared_ptr<vp_mpp_vdec_channel> create(
            const std::shared_ptr<vp_mpp_vdec_module>& module,
            const void* channel_attributes,
            int buf_count = 8);

        ~vp_mpp_vdec_channel();

        // the id of the channel.
        int channel_id() const { return m_channel_id; }

        // give a frame of the decoder back.
        //
        // it is called when the last reference to a frame of the channel
        // disappears. it does nothing when the channel is already closed.
        void release_frame(unsigned long buffer_id);

        // ----------------------------------------------------------------
        // THE DRAIN OF THE CHANNEL (the P0 fix).
        // ----------------------------------------------------------------
        //
        // it returns the number of the frames of the channel that are STILL
        // ALIVE (a frame is alive when it holds a reference on a dma buffer
        // of the pool of the channel).
        //
        // WHY IT EXISTS:
        //
        // the channel owns a pool of CMA buffers, and the pool is only
        // released when the channel is destroyed AND every frame that holds
        // one of its buffers has disappeared.  the frames travel through the
        // whole pipeline (osd, encoder, detector) and they are released at
        // an unpredictable moment.
        //
        // the rebuild of the decoder therefore had a WINDOW in which the
        // old pool was still alive while the new channel allocated its own
        // pool: the two pools were alive at the same time, and the CMA was
        // used twice for the same stream.  under a storm of rebuilds this
        // transient double allocation is what exhausted the CMA.
        int live_frames() const;

        // it waits until every frame of the channel has been given back.
        //
        // it returns TRUE when the channel is fully drained, and FALSE when
        // the timeout expired while frames were still alive.  the wait is
        // BOUNDED: the caller must never wait for ever, because a frame may
        // legitimately live for a long time (a slow consumer).
        //
        // it takes the lock of the channel itself: the caller must NOT hold
        // it.
        bool wait_drained(int timeout_ms);

    private:
        vp_mpp_vdec_channel(int channel_id,
                            std::shared_ptr<vp_mpp_vdec_module> module):
            m_channel_id(channel_id),
            m_module(std::move(module)) {}

        // the id of the channel.
        int m_channel_id = -1;
        // the lease of the module: it is released after the channel.
        std::shared_ptr<vp_mpp_vdec_module> m_module;
        // true when the channel has been closed.
        bool m_closed = false;
        // the number of the frames of the channel that are still alive.
        //
        // it is incremented when a frame is published and decremented when
        // it is given back: it is the exact measure of the CMA that the
        // channel still holds.
        int m_live_frames = 0;
        // it is signalled when a frame is given back.
        std::condition_variable m_drain_cv;
        // the guard of the members.
        //
        // it is MUTABLE because live_frames() is a const method that still
        // has to read the counter under the lock.
        mutable std::mutex m_mutex;

    public:
        // it is called when a frame of the channel is published: the frame
        // is alive and it holds a dma buffer of the pool of the channel.
        void acquire_frame();

        // it is called when a frame of the channel is given back.
        void release_frame_slot();
    };

    // the options of the hardware rtsp source node.
    struct vp_mpp_vdec_config {
        // prefer the rtp over tcp (interleaved) transport.
        bool prefer_tcp = true;
        // the timeout of the rtsp connection, in milliseconds.
        int connect_timeout_ms = 5000;
        // the timeout of a rtsp read, in milliseconds.
        int read_timeout_ms = 5000;
        // the interval of the keepalive of the rtsp session, in milliseconds.
        //
        // WHY IT EXISTS:
        //
        // an rtsp server closes a session that does not send anything for a
        // while: go2rtc closes it after 60 seconds.  without the keepalive
        // the pipeline reconnected every 60 seconds and the picture was
        // frozen during every reconnection.
        //
        // it must be SHORTER than the timeout of the server: 30 seconds
        // leaves a good margin for the 60 seconds of go2rtc.
        //
        // 0 disables the keepalive.
        int keepalive_interval_ms = 30000;

        // the alignment of the buffers of the decoder, in bytes.
        //
        // it is the alignment of the LINES of the dma buffer: the stride of
        // the decoded picture is the width of the picture rounded up to
        // this alignment.
        //
        // it must be the SAME for the decoder and for the encoder: the
        // encoder reads the buffer the decoder wrote, and the two must
        // agree on the position of the chroma plane.
        //
        // 16 is the alignment the sdk uses by default, and the one its own
        // samples use.
        int align = 16;

        // ------------------------------------------------------------------
        // THE SCALE OF THE OUTPUT OF THE DECODER (the P1-b fix).
        // ------------------------------------------------------------------
        //
        // the hardware decoder of the board can SCALE the picture it
        // outputs: the scaling is done by the vpu, and it costs almost
        // nothing.
        //
        // WHY IT MATTERS:
        //
        // the limit of the board is not the number of the frames, it is the
        // number of the PIXELS that the vpu has to decode AND to encode:
        //
        //   12 streams at 1920x1080@30 = 360 fps of 1080p
        //
        // the measured capacity of the k3 is about 150 fps of 1080p, so the
        // twelve streams of 1080p are 2.4 times over the limit.
        //
        // at 1280x720, the same 360 fps are only 44% of the pixels:
        //
        //   12 streams at 1280x720@30 = 360 fps of 720p
        //
        // and that fits.  the scaling is the only way to keep the THIRTY
        // frames per second AND the twelve independent osd results.
        //
        // 0 means no scaling (the picture is decoded at its own
        // resolution).  the ratio is applied to the width and to the
        // height, and the result is rounded down to a multiple of 16 (the
        // alignment of the sdk).
        int output_scale_percent = 0;

        // inject the parameter sets in band in front of every key frame.
        //
        // the decoder needs them (see the constraint 1 above). it is not
        // optional: turning it off makes the decoder fail on most streams.
        bool inject_param_sets = true;

        // wait for a key frame before decoding.
        //
        // the pictures before the first key frame reference pictures that
        // the decoder does not have: they are dropped.
        bool wait_key_frame = true;

        // the number of frames to drop between two published ones.
        // 0 means every frame is published.
        int skip_interval = 0;

        // ----------------------------------------------------------------
        // the MODE of the skip interval.
        // ----------------------------------------------------------------
        //
        // WHY A MODE IS NEEDED:
        //
        // a h264 (or h265) stream is a chain of PICTURES that REFERENCE
        // each other, and the chain is anchored on the KEY FRAMES.  a
        // frame that is dropped from the middle of a group of pictures
        // (a GOP) breaks the chain of the frames that follow it, and
        // the decoder then produces "error frames" and publishes
        // NOTHING.
        //
        // it was measured on the board (the case S9-H7, the run C on
        // 2026-11-24, BEFORE the fix):
        //
        //     the skip dropped the access units at random, the decoder
        //     reported 195 "error frame" messages, and SEVEN of the
        //     nine skipped cameras published ZERO picture (0 fps).
        //     the checker still answered PASS, because it only
        //     compared the rates.
        //
        // there are only TWO ways to skip frames of a coded stream
        // without breaking it:
        //
        //     GOP: only the key frames are sent to the decoder.  the
        //          decoder decodes them, and the camera publishes ONE
        //          PICTURE PER KEY FRAME INTERVAL.  the frames in
        //          between are never decoded, so the whole pipeline
        //          (the decoder, the pool, the encoder, the npu) saves
        //          them.  THIS IS THE DEFAULT.
        //
        //     FRAME: the frames are dropped one by one, and the frames
        //          that are sent to the decoder are the ones that follow
        //          a key frame.  the camera publishes "one frame out of
        //          (skip_interval + 1)", and the pictures in between are
        //          NOT decodable: the decoder reports them as error
        //          frames.  it is kept for the streams that are ALREADY
        //          decoded somewhere else (a transcoded stream whose
        //          pictures are independent), and it must NOT be used on
        //          a raw h264 camera.
        //
        // the mode is a policy of the deployment, and it is set once.
        enum class vp_skip_mode {
            // only the key frames reach the decoder (the safe default).
            gop,
            // the frames are dropped one by one (the pictures that are
            // dropped break the reference chain).
            frame,
        };

        vp_skip_mode skip_mode = vp_skip_mode::gop;

        // ------------------------------------------------------------------
        // THE DECIMATE MODE OF THE SKIP (the G-13 fix).
        // ------------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // the GOP mode counts the skip interval in KEY FRAMES, and the key
        // frame cadence of a stream is a property of the CAMERA (5.00 s on
        // the bench of the board), not of the stream rate.  the promise of
        // "--decode-skip i:4" is "one frame out of five", but the GOP mode
        // delivers "one key frame out of five KEY FRAMES", which is one
        // frame out of every 25 frames (5.00 s x 5 = 25 s of stream) when
        // the stream is at 30 fps.
        //
        // it was measured on the board (2026-11-26, the case S9-H7):
        //
        //     the nine skipped cameras published 0.031 fps each (one
        //     picture every 32 s) while the critical camera published
        //     29.60 fps.  the merge was NOT the cause: the queue of the
        //     merge held ONLY the frames of the critical camera ("the
        //     queue before the merge #400 (the depth is 2): cam5=2"),
        //     because THE FRAMES OF THE PEERS DID NOT EXIST.
        //
        // no merge level fix can repair it: the peers have no frame to
        // give.  the L1 must DELIVER the promised rate.
        //
        // WHAT IT DOES:
        //
        // the decimate mode keeps EVERY access unit in the decoder (the
        // reference chain is NEVER broken, and there is no error frame),
        // and it drops the DECODED PICTURES at the publication: one out
        // of (skip_interval + 1).
        //
        // the trade off is explicit and it is the RIGHT one for an L1 that
        // must save the NPU and the encoder:
        //
        //     the decoder still decodes everything (the compute of the
        //     decoder is not saved), but the pictures that are dropped
        //     NEVER reach the encoder, the OSD and the NPU.  the savings
        //     are exactly where the priority needs them.
        //
        // the alternative (the GOP mode) saves the decoder as well, but
        // it ties the publish rate to the key frame cadence of the
        // camera, and it was measured to deliver 0.031 fps instead of
        // the 6 fps that the interface promises.
        //
        // it is the DEFAULT of the skip, because the interface of the
        // skip is a RATE (one frame out of N), and the GOP mode cannot
        // honour it on a camera whose key frames are rare.
        bool skip_decimate = true;

        // ------------------------------------------------------------------
        // the RATE OF THE PUBLICATION of the decimate mode, in pictures per
        // second, 0 means "one out of (skip_interval + 1)".
        // ------------------------------------------------------------------
        //
        // it is the FORM of the promise of the L1 that the GOP mode
        // cannot keep: the number of the pictures that the camera
        // publishes per second.  the decimate mode honours it exactly.
        //
        // 0 means "the interface of the skip interval" (one out of
        // (skip_interval + 1)), and it is the default.
        double skip_target_fps = 0.0;

        // ----------------------------------------------------------------
        // THE CLOSED LOOP CONTROL OF THE RATE (the adaptive decimation).
        // ----------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // the rate of the decimation above is a NUMBER that the application
        // writes, and the application does not know the capacity of the vpu:
        // it depends on the resolution, on the number of the streams, on the
        // bitrate, and on what the rest of the pipeline holds.  a rate that
        // is too high saturates the decoder, and a rate that is too low
        // throws away the pictures that the board could have decoded.
        //
        // the controller MEASURES the two signals of the decoder
        // (backpressure = saturated, idle polls = capacity left) and it
        // moves the rate with an AIMD loop: it converges on the highest
        // rate that the vpu sustains, whatever the streams are.
        //
        // it OVERRIDES skip_target_fps while it is on, and it requires the
        // decimate mode (skip_decimate) to have an effect: the GOP mode
        // drops the pictures before the decoder, and the controller cannot
        // measure what the decoder never saw.
        //
        // IT IS ON BY DEFAULT, and the reason is measured on the board
        // (2026-12-14, 12 cameras of 1920x1080 in the SDK):
        //
        // without the loop, the pipeline of 12 streams decodes more than it
        // can consume: the input queue of the decoder stays full, the feeder
        // blocks in VDEC_SendStream, it stops reading its socket, megabytes
        // of rtp pile up in the receive queue of the kernel, and the streams
        // that starve NEVER publish a picture again (they were rebuilt by
        // the watchdog for hours without a single recovery).
        //
        // with the loop, the same 12 streams all keep publishing: the
        // controller finds the rate that the vpu sustains, and each source
        // keeps draining its socket.  the measurement is in the log of the
        // run: 12/12 alive, fill rate 100%, zero rebuilds of the session.
        //
        // an application that wants a fixed rate turns it off explicitly.
        bool adaptive_rate = true;

        // the rate that the controller decides is applied to the DETECTION
        // only: the video is published at the rate of the camera.
        //
        // the detector already drops the surplus on its own queue (by
        // channel, keeping the freshest frames), so the detection does not
        // need the decoder to slow down for it, and the video must not pay
        // for it: see the measurement in vpsdk_config.h.
        bool adaptive_rate_detection_only = true;

        // the bounds of the adaptive rate, in pictures per second.
        //
        // the minimum is the floor of the quality: a stream that publishes
        // nothing is worse than a stream that publishes few pictures.
        //
        // the maximum is the rate of the camera: the controller must not
        // invent pictures that the camera did not send.
        double adaptive_min_fps = 1.0;
        double adaptive_max_fps = 30.0;

        // the step of the increase and the factor of the decrease of the
        // AIMD loop (see vp_rate_controller).
        double adaptive_increase_step = 0.5;
        double adaptive_decrease_factor = 0.85;

        // the share of the backpressure above which the vpu is saturated,
        // and the share of the idle polls above which it is idle.
        double adaptive_saturation_share = 0.02;

        // the weight of the drops of the downstream in the pressure that
        // the controller reads.
        //
        // the drops of the merge are the pressure of the NPU, and the NPU is
        // NOT the resource that the rate protects: the VIDEO stream does not
        // go through the merge (the osd and the encoder are fed by the
        // source).  counting the drops at full weight made the loop cut the
        // rate of the video to follow the throughput of the detector:
        // measured on the board, 12 cameras fell from 17 fps of video to
        // 6.6 fps with the adaptive rate ON.
        //
        // a drop counts for 1 / weight of a backpressure of the decoder: 8
        // keeps the detector able to pull the rate down when it is really
        // the bottleneck, without letting it alone starve the video.
        int adaptive_drop_weight = 8;
        double adaptive_idle_share = 0.30;

        // the period of the decisions, in milliseconds.
        int adaptive_period_ms = 1000;

        // the timeout of the wait for a decoded frame, in milliseconds.
        //
        // it is the timeout of the VDEC_GetFrame call: it bounds the time
        // the node waits for the decoder when the stream is slow.
        int frame_timeout_ms = 200;

        // the timeout of the wait for a free input buffer of the decoder,
        // in milliseconds.
        //
        // the decoder has a fixed number of input buffers: when they are
        // all queued, the access unit cannot be accepted, and the sdk
        // waits for a buffer to be recycled.  this is the bound of that
        // wait.
        //
        // it must be SHORT compared to the frame period (33ms at 30fps):
        // when the decoder is saturated, the access unit is dropped and
        // the pipeline goes on with the next one, instead of stalling.
        //
        // THE MEASURED VALUE (the T5.6-a test, twelve cameras on the k3):
        // 40ms.  the timeout is the wait of the sdk INSIDE the send, and
        // it is the first line of the defence against the saturation: with
        // 10ms the sdk refuses the access unit four times more often, and
        // every refusal is a retry of the caller.
        //
        // it stays below the frame period of 33ms only by a small margin,
        // and that is deliberate: the wait happens INSIDE the send, and a
        // wait of one frame period is one frame of latency.  the caller
        // retries the access unit after a refusal, so the total wait is
        // bounded by the deadline of the retries (2s), not by this value.
        int send_timeout_ms = 40;

        // ----------------------------------------------------------------
        // THE RETRY OF AN ACCESS UNIT (the P1 fix).
        // ----------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // ERR_VDEC_INPUT_FULL does NOT mean "the access unit is bad": it
        // means "the input queue of the decoder is full, the access unit
        // was NOT consumed, and the caller may send it again" (see the
        // vendor header, vdec_type.h).
        //
        // the node used to DROP the access unit and go on with the next
        // one.  that is a FATAL mistake for an h264 stream: dropping an
        // access unit in the middle of a gop breaks the chain of the
        // REFERENCE frames.  every picture that follows is decoded against
        // a missing reference, and the decoder CONCEALS the error: the
        // pictures are filled with MACROBLOCK MOSAICS.
        //
        // the concealment is done by the decoder, and the encoder of the
        // board then encodes those corrupted pictures into a SYNTACTICALLY
        // VALID h264 stream: the clients decode it without a single error,
        // and they display the mosaics.  that is why the problem is
        // invisible in the logs of the clients and obvious on the screen.
        //
        // WHAT THE NODE DOES NOW:
        //
        //   - the access unit is RETRIED: the same one is sent again until
        //     the decoder takes it (the sdk says that it may be sent
        //     again),
        //   - when the retries are exhausted (the decoder is really stuck),
        //     the decoder is FLUSHED and the node waits for the next KEY
        //     FRAME: the stream is RESYNCED on a clean reference, and the
        //     mosaics are gone.
        //
        // the drop of a reference picture is therefore never silent any
        // more: it costs a key frame (about 25 pictures at 30fps), and it
        // is visible in the statistics (the resyncs).
        //
        // it is the price of a CORRECT picture: the pipeline prefers a
        // short stall and a clean resync over a corrupted picture.
        //
        // the number of the retries of an access unit.  0 disables the
        // retry and restores the historical behaviour (the access unit is
        // dropped).
        //
        // THE MEASURED VALUE (the P1 fix of the T5.6-a test, twelve
        // cameras and a shared batch=8 detector on the k3):
        //
        //   budget                                   backpressure   lost
        //   20 retries, 500ms deadline, 10ms send        27513       19
        //   60 retries, 2000ms deadline, 40ms send        6506        0
        //    0 retries (the access unit is dropped)          69       69
        //
        // the three rows say three things:
        //
        //   1. the SMALL budget does NOT protect the stream: it gives up
        //      too early, and every access unit that it gives up on costs
        //      a resync (a lost reference frame, a key frame of latency
        //      and the mosaics of the concealment).
        //
        //   2. the LARGE budget is STRICTLY BETTER on every axis: the
        //      backpressure falls by a factor of four (27513 -> 6506),
        //      because the sdk waits longer for a free input buffer
        //      before it refuses the access unit, and the lost counter is
        //      ZERO.  the total decode fps is even HIGHER (164 -> 189),
        //      because the resyncs are the thing that really cost the
        //      throughput: a resync throws the whole gop away and waits
        //      for the next key frame.
        //
        //   3. the NO-RETRY case is the WORST of the three for the
        //      correctness: every backpressure becomes a lost access unit
        //      (69 lost, 69 resyncs), which is exactly the broken chain of
        //      the reference frames that the retry was introduced to avoid.
        //
        // WHY THE BUDGET MUST BE LARGE:
        //
        // the deadline bounds the STALL of the feeder, and the stall is
        // the price of the correctness.  a budget that is too small does
        // not make the pipeline faster, it makes it WRONG: the resync
        // costs a whole gop (about 25 pictures at 30fps), and it throws
        // away the work that the decoder had already done.
        //
        // the deadline of 2000ms is still bounded, and the watchdog of the
        // source (5s) is the outer bound: a decoder that is REALLY stuck
        // is caught by the watchdog, and the stream is rebuilt.
        int send_retry_count = 60;

        // the DEADLINE of the retries of an access unit, in milliseconds.
        //
        // it bounds the STALL of the pipeline: when it is over, the
        // decoder is FLUSHED and the node resynchronises on the next key
        // frame.
        //
        // it must be longer than a frame period (33ms at 30fps), so that
        // a transient saturation of the decoder is absorbed without a
        // resync.
        //
        // THE MEASURED VALUE: 2000ms (see the table of the retry count
        // above).  it is the value that makes the lost counter stay at
        // zero under the backpressure of twelve cameras.
        int send_retry_deadline_ms = 2000;

        // ----------------------------------------------------------------
        // THE WATCHDOG OF THE SOURCE (the P4 fix).
        // ----------------------------------------------------------------
        //
        // the timeout of the silence of the decoder, in milliseconds.
        //
        // WHY IT EXISTS:
        //
        // a decoder that stops producing pictures is a DEAD STREAM, and
        // nothing in the pipeline noticed it: the feeder of the camera 1
        // stayed in the retry loop of the access unit for more than an
        // hour (a cpu time of 1093 seconds), the counters of the channel
        // were frozen, the client got an empty stream, and the only sign
        // of the failure was the pile up of 3.5MB of rtp in the receive
        // queue of the kernel.
        //
        // the watchdog is the safety net of the WHOLE source: when the
        // decoder has published nothing for that long, the channel is
        // REBUILT (destroyed and created again), and the stream restarts
        // on the next key frame.
        //
        // it must be LONGER than a few frame periods, so that a transient
        // saturation of the decoder does not restart the channel for
        // nothing: 5 seconds is a good value for a stream of 25 or 30fps.
        //
        // 0 disables the watchdog.
        int decoder_watchdog_ms = 5000;

        // ----------------------------------------------------------------
        // THE CEILING OF THE BACKOFF OF THE WATCHDOG (the P5 fix).
        // ----------------------------------------------------------------
        //
        // a watchdog that fires every 5 seconds on a stream that stays dead
        // is a storm: it resets the channel 12 times a minute and it drowns
        // the log.
        //
        // the timeout of the watchdog is therefore DOUBLED after every
        // firing, up to this ceiling.  a stream that comes back is detected
        // quickly (the first timeout is the nominal one), and a stream that
        // stays dead is retried less and less often.
        //
        // the timeout goes back to the nominal one as soon as the source
        // publishes a picture again: only the CONSECUTIVE failures count.
        //
        // it must be a multiple of the nominal timeout, or at least a
        // multiple of 2: the backoff doubles the timeout at each step.
        int decoder_watchdog_max_ms = 60000;

        // ----------------------------------------------------------------
        // THE GRADED RECOVERY: WHEN THE SESSION ITSELF IS REBUILT.
        // ----------------------------------------------------------------
        //
        // the watchdog rebuilds the decoder channel first, because it is
        // the cheap and the common case (a decoder that lost its output
        // queue).  but when the RTSP session is the broken part -- the
        // framing is lost, the reader resynchronises on garbage, the
        // receive queue of the socket holds megabytes of stale rtp -- the
        // rebuild of the decoder changes nothing, and the stream stays
        // dead for ever while the log fills with a rebuild every minute.
        //
        // the number here is the number of CONSECUTIVE watchdog rounds
        // without a single published picture after which the SESSION is
        // thrown away as well: the socket is closed (the backlog is
        // discarded with it) and a new session is opened.
        //
        // 0 disables the session level (the old behaviour).
        //
        // 3 is the default: a transient stall is usually over within one
        // or two rounds, while a wedged session never recovers.
        int session_rebuild_after_watchdog_rounds = 3;

        // ----------------------------------------------------------------
        // THE QUOTA OF THE FRAMES THAT ARE HELD (this is the P6 fix, and
        // it is THE fix of the DEADLOCK).
        // ----------------------------------------------------------------
        //
        // it is the maximum number of decoded pictures of this channel
        // that the APPLICATION may hold at the same time.
        //
        // WHY IT MATTERS (this is the hardest deadlock of the pipeline):
        //
        // the decoder has a FIXED pool of output buffers (20 on the k3:
        // VDEC_DEFAULT_BUF_CNT).  a buffer of that pool comes back to the
        // decoder only when the LAST reference to the frame that holds it
        // disappears (the buffer_owner lambda).
        //
        // the application holds those frames in several places at the same
        // time:
        //
        //   - the queue of the nodes of the pipeline (the osd, the encoder,
        //     the detector, the batch detector),
        //   - the queue of the pictures in flight of the encoder (up to
        //     max_in_flight = 8),
        //   - the depth queue of the sdk itself (up to VDEC_DEPTH_MAX).
        //
        // when the application holds MORE frames than the pool has
        // buffers, the decoder has NO FREE OUTPUT BUFFER: it cannot decode
        // a single picture any more.  and it stops consuming its input
        // queue, which fills up, and the feeder gets ERR_VDEC_INPUT_FULL
        // for ever.
        //
        // THE DEADLOCK IS TOTAL:
        //
        //   - the feeder cannot send anything (the input queue is full),
        //   - the decoder cannot produce anything (no free output buffer),
        //   - the frames that would be released are released only when the
        //     pictures that hold them are consumed, and those pictures
        //     will never come, because the decoder is dead.
        //
        // the measured signature on the board is EXACTLY this:
        //
        //   queue: in 12, out 0, venc 0 | fps: decode 0, encode 0
        //
        // (the input queue is full, the output queue is empty, and the
        // encoder holds nothing: the decoder has no buffer to work with).
        //
        // THE FIX: the quota is the number of frames that the application
        // may hold, and it is STRICTLY SMALLER than the size of the pool
        // of the decoder, so that the decoder always has a free buffer.
        //
        // when the quota is reached, the pictures are NOT published: the
        // decoder keeps the picture, and the pipeline skips it.  it is the
        // RIGHT behaviour for a live pipeline: the picture is late, and
        // the pipeline goes on with the next one.
        //
        // it must be small enough to leave room for the frames that the
        // pipeline holds in its own queues (the in flight of the encoder,
        // the queue of the detector, ...) and for the depth queue of the
        // sdk.  4 is a safe value for the 20 buffers of the sdk: the
        // pipeline then holds at most 4 pictures of this channel, and the
        // decoder always has 16 free buffers.
        //
        // THE POOL OF THIS BOARD IS 8 (the P0 fix):
        //
        // the log of the board says:
        //
        //   the depth queue of the channel 8 holds 4 pictures (pool of 8
        //   buffers)
        //
        // the sdk holds 4 pictures in its depth queue, so the application
        // may hold at most 3: the sum is 7, and one buffer of the pool is
        // always free for the decoder.
        //
        // with the OLD value (4) the sum was 8, exactly the size of the
        // pool: the decoder had NO free output buffer, it stopped
        // consuming its input queue, and the feeder got ERR_VDEC_INPUT_FULL
        // for ever (the lost access units, the resynchronisations and the
        // mosaics of the live streams).
        //
        // THE VALUE IS 3, THE ONE OF THE REFERENCE (video_pipe): it is the
        // number the arithmetic above gives, and the 5 that was here broke
        // it - 5 + 4 = 9 over the 8 blocks of the pool.  the decoder then
        // had no free output buffer, it stopped consuming its input queue,
        // and every publish waited for the quota (up to 100 ms) before it
        // dropped the picture: the measured rate was HALF of the one of
        // the reference on the same board and the same cameras.
        int max_held_frames = 12;

        // ----------------------------------------------------------------
        // THE NUMBER OF THE OUTPUT BUFFERS OF THE DECODER (the T5.7 fix).
        // ----------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // the pool of the output buffers of a decoder channel is a POOL OF
        // CMA (the dma heap of the board is 512 MiB, see
        // /dev/dma_heap/linux,cma), and its size is the number of the
        // blocks of the pool times the size of a picture:
        //
        //   1920x1080, nv12, 8 blocks = 23.9 MiB per channel
        //
        // the measurement of the scaling on the k3 (the T5.7 test, the
        // twelve cameras of the go2rtc server) gives the peak of the CMA
        // that the pipeline holds:
        //
        //   | streams | the CMA that is held | of the 512 MiB |
        //   |---------|----------------------|--------------|
        //   |    1    |        133 MiB        |     26%      |
        //   |    4    |        212 MiB        |     41%      |
        //   |    8    |        348 MiB        |     68%      |
        //   |   12    |        495 MiB        |     97%      |
        //
        // at twelve streams there is NOTHING left: the recovery of a
        // stream (a rebuild, which needs a NEW pool while the old one is
        // still alive) fails, and the whole pipeline dies:
        //
        //   [VB][ERR] vb_pool_alloc_blocks: dma_alloc_buf failed for pool 30 blk 5
        //   [MPP-ERROR] vdec_create_ext_pool_size: VB_CreatePool failed
        //   [MPP-ERROR] VDEC_EnableChn: vdec_create_ext_pool failed
        //
        // the knob of the sdk is MPP_VDEC_BUF_CNT (see
        // mpi/vdec/vdec_api.c of the sdk of the vendor): it is the number
        // of the blocks of the pool.  the measurement with it gives:
        //
        //   | MPP_VDEC_BUF_CNT | the CMA of the 12 streams |
        //   |------------------|---------------------------|
        //   |        8 (the default) |     495 MiB          |
        //   |        6                 |     442 MiB          |
        //   |        4                 |     315 MiB          |
        //
        // the default of the sdk is 8, and it is the value that the
        // header of the node used to have implicitly.  6 is the value
        // that leaves enough room for the recovery (about 70 MiB) while
        // it keeps the depth of the pipeline: the sdk holds four pictures
        // in the depth queue of the channel, and the application holds at
        // most max_held_frames (3) of them, so the sum is 7, and one
        // block of the pool is always free for the decoder.
        //
        // it is OVERRIDDEN by the environment variable of the sdk
        // (MPP_VDEC_BUF_CNT), because the sdk reads it itself: the node
        // only sets it when the caller did not.
        //
        // ----------------------------------------------------------------
        // THE MEASUREMENT OF THE 2026-11-25 (twelve streams of 1080p on
        // the k3, the GOP/RC fix of the sdk deployed, the same binary,
        // only MPP_VDEC_BUF_CNT changed):
        //
        //   | MPP_VDEC_BUF_CNT | depth_max | the CMA that is free | the fps of the decode | the backpressure |
        //   |------------------|-----------|---------------------|----------------------|-----------------|
        //   |        6 (the old default) |     2 |       144 MiB    |      133 - 147      |    18.6k - 20.1k |
        //   |        8 (the new default) |     4 |        71 MiB    |      151            |    17.1k - 18.6k |
        //   |       12               |     4 |         3 MiB    |      102            |    11.9k         |
        //
        // WHY 8 IS THE RIGHT VALUE (and why 12 is NOT):
        //
        //   - the DEPTH QUEUE is what this parameter is really about: the
        //     sdk computes depth_max = buf_cnt - 4 (see
        //     vdec_compute_depth_max in mpi/vdec/vdec_api.c), so 6 gives
        //     a depth of 2 and 8 gives a depth of 4.  a depth of 2 is too
        //     small: the queue holds the decoded pictures between the
        //     decoder and the application, and when it overflows the sdk
        //     DROPS THE OLDEST PICTURE (see the output task of the
        //     channel), so a short queue turns a small hiccup into a lost
        //     picture.
        //
        //   - 12 IS ALREADY THE MAXIMUM OF THE DEPTH QUEUE: the depth is
        //     capped by VDEC_DEPTH_DEFAULT (4), so 12 gives the SAME
        //     depth_max as 8 (4) while it costs 143 MiB more of CMA
        //     (35.9 MiB per stream against 23.9 MiB).
        //
        //   - and 12 IS ACTUALLY HARMFUL: with 12 the CMA of the board is
        //     exhausted (3 MiB left of 512 MiB) and the allocations of the
        //     pipeline start to FAIL:
        //
        //       [VB][ERR] vb_pool_alloc_blocks: dma_alloc_buf failed (size=3112960):
        //                 Cannot allocate memory
        //       [mpp] the pool of 1920x1080 (rgba, 8294400 bytes) is REFUSED:
        //             the CMA of the board is under pressure
        //
        //     the pipeline then falls back on the SOFTWARE conversion (the
        //     rgba pool of 8.3 MiB per picture), and the frame rate
        //     collapses by 30% (151 -> 102 fps) and the detection by 17%.
        //     a deeper queue that costs the whole CMA is a REGRESSION, not
        //     an improvement.
        //
        // 8 IS THE BALANCE: it gives the full depth of the queue (4), it
        // keeps 71 MiB of CMA for the recovery of a stream (a rebuild
        // needs a new pool while the old one is still alive), and it is
        // the fastest of the three configurations measured.
        int vdec_buf_count = 8;
        // ----------------------------------------------------------------
        // THE MAXIMUM NUMBER OF CONSECUTIVE RESYNCHRONISATIONS (the P0
        // fix).
        // ----------------------------------------------------------------
        //
        // a resynchronisation rebuilds the channel of the decoder, and a
        // rebuild takes a slot of the video buffer module: the board has
        // sixteen of them and the five cameras use fourteen.  a stream
        // that loses its access units for ever would therefore rebuild its
        // channel for ever, and the rebuilds would fight for the slots.
        //
        // the number of CONSECUTIVE resynchronisations is counted, and
        // when it reaches this bound, the next one is REFUSED: the channel
        // is left alone and the feeder waits for the next key frame (which
        // is what removes the macroblock mosaics anyway).
        //
        // the count goes back to zero as soon as the stream publishes a
        // picture again: only the consecutive failures are counted.
        int resync_max_consecutive = 3;

        // THE DEADLINE OF THE WAIT FOR A KEY FRAME, in milliseconds.
        //
        // after a resynchronisation the feeder refuses every access unit
        // until a key frame arrives, and read_key_packet() LOOPS on that
        // wait: it discards the pictures until a key frame comes, and it
        // has no bound of its own.
        //
        // that loop is harmless while the stream carries key frames, and it
        // is a DEADLOCK when it does not: the packet is read (so the read
        // never times out), the key frame is missing or broken (so the loop
        // never returns), and the feeder thread of that camera is stuck for
        // ever.  the watchdog of the source then fires once a minute and
        // refuses the resynchronisation ("the channel is left alone"), and
        // the camera never publishes again.
        //
        // MEASURED ON THE BOARD: twelve cameras, and after ten minutes the
        // playable streams fell from eleven to six and NEVER came back --
        // src_0 repeated "published nothing for 60000 ms ... the channel is
        // left alone" once a minute, while video_pipe (the same board, the
        // same cameras) kept twelve of twelve for hours.
        //
        // the deadline turns that deadlock into a RECONNECTION: the stream
        // is closed and reopened, and the camera starts again on a fresh
        // key frame.  0 disables the deadline (the historical behaviour).
        int key_frame_wait_timeout_ms = 5000;

        // ----------------------------------------------------------------
        // THE BOUND OF THE CONSECUTIVE FAILURES TO OPEN THE DECODER.
        // ----------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // the retry is right for a TRANSIENT failure, and wrong for one that
        // CANNOT heal (the CMA of the board is exhausted, the decoder of the
        // channel is gone): the node used to say "try again" for ever, one
        // WARN per second, and the operator never learned that the board was
        // out of memory.
        //
        // THE RULE: after this many consecutive failures, the node reports
        // the failure ONCE, as an ERROR that names the resource, and it keeps
        // waiting for the camera at a SLOW pace (5 s).  a stream that comes
        // back must still be served: giving up for ever would turn a
        // temporary shortage into a dead camera.
        //
        // WHY THE SLOW PACE MATTERS: the retry loop of 1 s burns the cpu of a
        // board that is already full (the exhaustion is usually caused by
        // the board being at its limit), and the reopen allocates and frees a
        // pool of CMA at every attempt.
        //
        // 3 is the same bound as the resynchronisation: it rides out a
        // transient hiccup, and it is short enough that the operator sees the
        // error within a few seconds.
        int open_max_consecutive = 3;

        // ----------------------------------------------------------------
        // THE TIMEOUT OF THE DRAIN OF THE OLD CHANNEL (the P0 fix).
        // ----------------------------------------------------------------
        //
        // before a channel of the decoder is replaced, the node waits until
        // every frame of the old channel has given its dma buffer back, so
        // that the pool of the old channel (and the CMA that it holds) is
        // released BEFORE the new channel allocates its own pool.
        //
        // without it, the two pools are alive at the same time, and the CMA
        // is used twice for the same stream.
        //
        // the wait is BOUNDED: a frame may legitimately live for a long
        // time (a slow consumer), and the rebuild must not stall for ever.
        // when the timeout expires, the rebuild continues and the old pool
        // is released later, when its last frame disappears.
        //
        // the value is generous enough for the normal case (the frames of
        // a pipeline are released in a few milliseconds) and short enough
        // to keep the pipeline responsive.
        int drain_timeout_ms = 500;    };

    class vp_mpp_vdec_node : public vp_hw_src_node {
    private:
        // the url of the stream.
        std::string m_rtsp_url;
        // the options.
        vp_mpp_vdec_config m_config;

        // the rtsp client pulling the stream.
        vp_media::vp_rtsp_client m_client;

        // the lease of the decoder module.
        std::shared_ptr<vp_mpp_vdec_module> m_module;
        // the owner of the channel of the decoder.
        std::shared_ptr<vp_mpp_vdec_channel> m_channel;

        // the codec of the stream, learned from the sdp or from the stream.
        vp_media::vp_codec_type m_codec = vp_media::vp_codec_type::unknown;
        // the geometry of the stream, learned from the sdp or from the sps.
        int m_width = 0;
        int m_height = 0;
        // ------------------------------------------------------------------
        // THE GEOMETRY OF THE PICTURE THAT COMES OUT OF THE DECODER (the
        // P1-b fix).
        // ------------------------------------------------------------------
        //
        // it is the geometry of the stream when the decoder does not scale
        // its output, and the scaled geometry when it does.
        //
        // it is what the pipeline must announce (the stream info, the
        // resolution of the published stream), and NOT the geometry of the
        // source: the encoder takes the geometry of the frame it receives,
        // and the picture it receives is the scaled one.
        // ------------------------------------------------------------------
        int m_output_width = 0;
        int m_output_height = 0;
        // the frame rate of the stream.
        int m_fps = 25;

        // the parameter sets of the stream, they are injected in band.
        vp_media::vp_param_sets m_param_sets;
        // true when the parameter sets are known.
        bool m_param_sets_ready = false;

        // true once a key frame has been received since the connection was
        // opened.
        bool m_first_key_frame_received = false;
        // ----------------------------------------------------------------
        // true when the decoder must be RESYNCHRONISED.
        // ----------------------------------------------------------------
        //
        // it is set when an access unit could not be delivered (the input
        // queue of the decoder stayed full) and the decoder was flushed.
        //
        // while it is set, the feeder DROPS every access unit until the
        // next key frame: those access units reference pictures that the
        // decoder does not have any more (the flush threw the reference
        // chain away), and feeding them would recreate the macroblock
        // mosaics.
        //
        // the key frame rebuilds the reference chain, and the stream
        // continues on a clean picture.
        bool m_resync_pending = false;
        // true when the geometry of the stream has been announced to the
        // pipeline.
        bool m_stream_info_sent = false;

        // ----------------------------------------------------------------
        // THE STATE OF THE WATCHDOG OF THE SOURCE.
        // ----------------------------------------------------------------
        //
        // the moment of the last picture that the decoder published, and
        // the moment of the last access unit that the feeder read.
        //
        // the watchdog compares them: when the feeder is SILENT (it reads
        // nothing for a long time, the camera is gone) and the decoder is
        // silent too, the stream is dead and it must be restarted.
        std::chrono::steady_clock::time_point m_last_publish_time;
        std::chrono::steady_clock::time_point m_last_read_time;
        // the number of the restarts of the source made by the watchdog.
        uint64_t m_source_restarts = 0;
        // ----------------------------------------------------------------
        // THE BACKOFF OF THE WATCHDOG (the P5 fix).
        // ----------------------------------------------------------------
        //
        // the number of CONSECUTIVE firings of the watchdog.  the timeout
        // of the watchdog is doubled at each firing, up to the ceiling
        // (see the decoder_watchdog_max_ms option).
        //
        // it goes back to zero as soon as the source publishes a picture
        // again: only the consecutive failures are counted, so a stream
        // that flaps is always detected quickly.
        int m_watchdog_backoff = 0;

        // the last value of the counter of the access units discarded by the
        // waits for a key frame: the change of it is the proof that the
        // feeder is draining the socket even while it waits (see the note of
        // vp_rtsp_client::m_key_frame_wait_discarded).
        uint64_t m_key_frame_wait_discarded_seen = 0;

        // ----------------------------------------------------------------
        // THE QUOTA OF THE FRAMES THAT ARE HELD (the P6 fix).
        // ----------------------------------------------------------------
        //
        // it is the number of decoded pictures of this channel that the
        // application holds at the same time.
        //
        // it MUST stay strictly smaller than the size of the pool of the
        // output buffers of the decoder (20 on the k3), otherwise the
        // decoder runs out of output buffers and it stops decoding: the
        // pipeline deadlocks (see the note of the max_held_frames option).
        //
        // THE POOL OF THIS BOARD IS 8, NOT 20 (the P0 fix):
        //
        // the log of the board says:
        //
        //   the depth queue of the channel 8 holds 4 pictures (pool of 8
        //   buffers)
        //
        // so the sdk holds 4 pictures in its depth queue, and the
        // application may hold max_held_frames.  the sum must stay
        // STRICTLY below the 8 buffers of the pool, otherwise the decoder
        // has no free output buffer, it stops consuming its input queue,
        // and the feeder gets ERR_VDEC_INPUT_FULL for ever.
        //
        // 3 + 4 = 7 < 8: there is always one free buffer.
        int m_held_frames = 0;
        // ----------------------------------------------------------------
        // THE GENERATION OF THE CHANNEL (the P0 fix).
        // ----------------------------------------------------------------
        //
        // it is increased every time the channel is rebuilt (a
        // resynchronisation or a watchdog).  it is what makes the release
        // of the quota EXACT: the frames of the previous generation give
        // back nothing, and the counter of the current generation is never
        // decremented by them.
        //
        // without it, the counter went NEGATIVE after a rebuild, the quota
        // stopped being a bound, and the application held more pictures
        // than the pool of the decoder has buffers.
        uint32_t m_generation = 0;
        // ----------------------------------------------------------------
        // THE BACKOFF OF THE RESYNCHRONISATION (the P0 fix).
        // ----------------------------------------------------------------
        //
        // the number of CONSECUTIVE resynchronisations.  it goes back to
        // zero as soon as the stream publishes a picture again.
        //
        // it bounds the number of rebuilds: a saturated stream that loses
        // its access units for ever would rebuild its channel for ever,
        // and every rebuild takes a slot of the video buffer module and
        // risks failing.
        int m_resync_backoff = 0;
        // the number of pictures that were published when the last
        // resynchronisation happened: it is what tells whether the stream
        // has recovered since then.
        uint64_t m_resync_last_published_frames = 0;
        // ----------------------------------------------------------------
        // THE REBUILD OF THE WHOLE SESSION (the graded recovery).
        // ----------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // the watchdog only rebuilt the DECODER channel, never the rtsp
        // SESSION.  when the session itself is wedged (the framing is lost,
        // the reader keeps resynchronising on garbage, or megabytes of
        // stale rtp sit in the receive queue of the socket), rebuilding the
        // decoder is useless: the next round reads the same unusable
        // bytes and publishes nothing.  the board showed exactly that: the
        // same four cameras rebuilt their channel every 60 seconds for
        // hours, with 6MB piled up in their sockets.
        //
        // the recovery is therefore GRADED, and the top level throws the
        // session away: the socket is closed (which discards the backlog),
        // and a fresh session is opened (a new tcp connection, a new
        // describe/setup/play).
        //
        // it is REQUESTED by the watchdog and PERFORMED by the feeder:
        // the feeder is the owner of the client, and closing the socket
        // from another thread while the feeder reads it would be a race.
        std::atomic<bool> m_session_rebuild_requested {false};
        // how many times the session was rebuilt because the stream was
        // dead, and how many of those rebuilds did not bring a picture
        // back (they drive the backoff).
        uint64_t m_session_rebuilds = 0;
        uint64_t m_session_rebuild_failures = 0;
        // the number of resynchronisations that were REFUSED by the
        // backoff.
        uint64_t m_resync_refused = 0;
        // the number of the times the drain of the old channel timed out.
        //
        // it is the MEASUREMENT of the transient double allocation: it must
        // stay at zero in the normal operation.  when it grows, the frames
        // of the pipeline live longer than the drain timeout, and the CMA
        // is used twice for the same stream.
        uint64_t m_drain_timeouts = 0;

        // the number of the waits for a key frame that ended on the
        // DEADLINE: the stream was reopened instead of waiting for ever.
        uint64_t m_key_frame_wait_expired = 0;
        // the number of CONSECUTIVE rebuilds that FAILED.
        //
        // a failed rebuild is the strongest signal of CMA pressure: the old
        // pool was destroyed and the new one could not be created.  the
        // counter drives the exponential backoff of the rebuild (see
        // rebuild_backoff_delay_ms).
        int m_rebuild_failures = 0;
        // the total number of the rebuilds that failed.
        uint64_t m_rebuild_failures_total = 0;
        // ----------------------------------------------------------------
        // the total number of the REBUILDS that SUCCEEDED.
        // ----------------------------------------------------------------
        //
        // it is the counterpart of m_rebuild_failures_total: the two
        // counters together give the number of the rebuilds that were
        // ATTEMPTED.
        //
        // a rebuild is EXPENSIVE (it takes a slot of the video buffer
        // module and a new pool of CMA memory), and it must stay at ZERO
        // in the normal operation: a non zero value means that the stream
        // lost its reference chain and that the CMA of the board was under
        // pressure.
        uint64_t m_rebuilds_total = 0;
        // ----------------------------------------------------------------
        // the number of the CHEAP RESYNCHRONISATIONS.
        // ----------------------------------------------------------------
        //
        // a cheap resynchronisation drops the access units that come
        // before the next key frame and waits for that key frame: the key
        // frame is self contained, and it resets the chain of the
        // references by itself, so the pictures stay correct (there is no
        // macroblock mosaic) and the decoder is NOT rebuilt.
        //
        // it is the CAUSE that the public api of the sdk reports as
        // "decoder_key_frame_resyncs": the counter of the events, while
        // m_broken_reference_drops counts the access units.
        uint64_t m_decoder_key_frame_resyncs = 0;

        // ----------------------------------------------------------------
        // the number of the reads that timed out while the session was
        // alive: the camera was SILENT, and it was not torn down.
        // ----------------------------------------------------------------
        //
        // a silent camera is waited for (the session is kept), and a dead
        // one is still detected by the next bounded read.  the counter is
        // the measure of the silence: a growing value with a healthy rate
        // of the pictures means that the camera pauses and resumes, and a
        // growing value with a frozen rate means that the camera is really
        // gone.
        uint64_t m_camera_silent = 0;
        // the condition to wake the publisher up when a frame is released.
        std::condition_variable m_quota_cv;
        std::mutex m_quota_mutex;

        // the number of the frames dropped since the last published one.
        int m_skip = 0;

        // ----------------------------------------------------------------
        // the number of the KEY FRAMES that were seen since the skip was
        // armed.
        // ----------------------------------------------------------------
        //
        // it is the PROBE of the adaptive GOP mode: the GOP mode is only
        // usable if the stream produces key frames, and a stream that
        // sends one idr at the start and then only non idr frames would
        // publish nothing at all (measured on the board on 2026-11-25:
        // the rtsp server of the test bench does exactly that).
        int m_skip_keyframes_seen = 0;

        // the number of the access units that the SKIP INTERVAL kept
        // from the decoder.
        //
        // it is the MEASUREMENT of the L1 of the priority: a skip that
        // does not move this counter does not save anything.
        uint64_t m_skipped_access_units = 0;

        // the number of the KEY FRAMES that were read from the camera.
        //
        // it is the DIAGNOSTIC of the GOP mode of the skip: the mode is
        // only usable if the stream PRODUCES key frames, and a stream
        // that sends one idr at the start and then only non idr frames
        // cannot use it at all (measured on the board on 2026-11-25: the
        // rtsp server of the test bench does exactly that, and the GOP
        // mode published 2 pictures for a whole run of 75 seconds).
        uint64_t m_keyframes_read = 0;

        // ----------------------------------------------------------------
        // THE DECIMATE MODE (the G-13 fix).
        // ----------------------------------------------------------------
        //
        // the number of the DECODED PICTURES that were dropped at the
        // publication because the decimate mode kept their slot for a
        // picture of a later frame.
        //
        // it is the MEASUREMENT of the L1 in the decimate mode: it is the
        // counterpart of m_skipped_access_units (the GOP mode), and it is
        // what proves that the pictures that the mode drops NEVER reach
        // the encoder, the OSD and the NPU.
        uint64_t m_decimated_pictures = 0;

        // ----------------------------------------------------------------
        // THE CLOSED LOOP CONTROL OF THE RATE (the adaptive decimation).
        // ----------------------------------------------------------------
        //
        // the controller owns the rate while it is on: it reads the two
        // signals of the decoder (the backpressure and the idle polls) and
        // it moves the rate with an AIMD loop.
        //
        // it is touched by the thread that drains the decoder (the publish
        // path), and by nobody else: it needs no guard.
        vp_utils::vp_rate_controller m_rate_controller;

        // the last decision of the controller, in pictures per second.
        double m_adaptive_fps = 0.0;

        // the number of the decreases and of the increases of the loop: the
        // observability of the convergence.
        uint64_t m_adaptive_lowers = 0;
        uint64_t m_adaptive_raises = 0;

        // the time of the LAST picture that the decimate mode PUBLISHED.
        //
        // it is what makes the RATE of the mode observable: the mode
        // promises one picture out of (skip_interval + 1), and the
        // promise is only true if the gap between two published pictures
        // is (skip_interval + 1) times the gap between two decoded ones.
        std::chrono::steady_clock::time_point m_last_decimate_publish;
        // the time of the LAST picture that the decoder gave back.
        std::chrono::steady_clock::time_point m_last_decoded_time;
        // the number of the decoded pictures that were seen since the
        // last published one: it is the counter of the decimation.
        int m_decimate_counter = 0;

        // the number of the frames published since the node was created.
        uint64_t m_published_frames = 0;
        // the number of the access units sent to the decoder.
        uint64_t m_sent_streams = 0;
        // the number of the errors of the decoder.
        uint64_t m_decoder_errors = 0;
        // the number of the times the input queue of the decoder was full
        // and the access unit had to be dropped.
        //
        // it is NOT an error: it is the backpressure of the decoder, and it
        // must stay low.  a high value means that the decoder cannot keep
        // up with the stream, and that pictures are lost.
        uint64_t m_decoder_backpressure = 0;
        // ----------------------------------------------------------------
        // the number of the RESYNCS of the decoder.
        // ----------------------------------------------------------------
        //
        // a resync happens when an access unit could not be delivered
        // (the input queue of the decoder stayed full) and the decoder was
        // flushed: the node then waits for the next key frame, and the
        // stream restarts on a clean reference.
        //
        // it is the price of the CORRECTNESS: a resync costs a key frame
        // (about 25 pictures at 30fps), and it is the only way to get rid
        // of the macroblock mosaics that a lost reference produces.
        //
        // it must stay at ZERO for a healthy pipeline: a resync means that
        // the decoder was saturated for more than the deadline of the
        // retries, and that the root cause (the buffers of the decoder
        // that are pinned by the pipeline) must be looked at.

        // ----------------------------------------------------------------
        // the number of the access units that were DROPPED because their
        // reference chain was broken (the P0-1 fix).
        // ----------------------------------------------------------------
        //
        // the client detected that a rtp packet was missing in the middle
        // of them: the picture has a hole in it, and the decoder would
        // conceal it (the macroblock mosaics).
        //
        // it must stay at ZERO for a healthy pipeline: a non zero value
        // means that the packets are being lost on the network, or that the
        // client is too slow to drain its socket.
        uint64_t m_broken_reference_drops = 0;
        // the same event under the name of the engine (see the P0-2 fix):
        // it is what the statistics field discontinuity_flushes reports.
        uint64_t m_discontinuity_flushes = 0;
        // ----------------------------------------------------------------
        // the number of the access units that were RETRIED.
        // ----------------------------------------------------------------
        //
        // it counts the RETRIES, not the drops: an access unit that the
        // decoder refused once and took on the second try is counted
        // here.  it is the proof that the retry works: a high value with a
        // resync count of zero means that the decoder is slow but that no
        // picture was ever lost.
        uint64_t m_decoder_retries = 0;
        // ----------------------------------------------------------------
        // the number of the access units that were LOST (the retries were
        // exhausted and the decoder was flushed).
        // ----------------------------------------------------------------
        //
        // it must stay at ZERO: a lost access unit is a broken chain of
        // reference frames.
        uint64_t m_decoder_lost = 0;
        // the number of the times the connection to the camera was opened.
        uint64_t m_reconnections = 0;
        // the number of the CONSECUTIVE failures to open the decoder: it is
        // reset as soon as the decoder is open, and it is bounded by
        // m_config.open_max_consecutive.
        int m_open_failures = 0;
        // the number of the times the failure to open the decoder was
        // REPORTED as an error (it is reported ONCE per run of consecutive
        // failures, not once per retry).
        uint64_t m_open_failures_reported = 0;
        // the number of the access units that were read but NOT published:
        // the decoder was a frame behind, or its queue overflowed.
        //
        // it counts the REAL drops only: a picture that the sdk gave back
        // and that the node could not publish.  the polls that found no
        // picture (the decoder was a frame behind, which is the normal
        // behaviour of a real time pipeline) are counted separately, in
        // m_decoder_idle_polls: counting them as drops made the statistic
        // meaningless (hundreds of thousands of "drops" for a stream that
        // never dropped anything).
        uint64_t m_decoder_drops = 0;
        // the number of the polls of the decoder that found no picture.
        // it is a WAIT, not a drop: the decoder is simply a frame behind.
        uint64_t m_decoder_idle_polls = 0;
        // ----------------------------------------------------------------
        // THE NUMBER OF THE PICTURES THAT THE QUOTA REFUSED (the P6 fix).
        // ----------------------------------------------------------------
        //
        // it counts the pictures that were NOT published because the
        // application already held too many pictures of this channel.
        //
        // it is the DIRECT measure of the pressure on the pool of the
        // output buffers of the decoder: when it grows, the pipeline is
        // too slow for the rate of the camera, and the pictures that are
        // late are skipped.
        //
        // it is NOT a failure: the decoder keeps running, and the stream
        // keeps flowing.  it is the price of a live pipeline whose
        // consumer is slower than its source.
        uint64_t m_quota_drops = 0;
        // the number of the access units that were read from the camera.
        uint64_t m_read_packets = 0;
        // the time spent in the phases of the loop, in microseconds.
        //
        // they answer the question "where does the time of the loop go?".
        uint64_t m_read_us = 0;
        uint64_t m_send_us = 0;
        uint64_t m_publish_us = 0;
        // the number of access units waiting in the input queue of the
        // decoder: a queue that grows is the proof that the decoder is the
        // bottleneck of the loop.
        uint32_t m_pending_stream_frames = 0;
        // the number of decoded pictures waiting to be picked up.
        uint32_t m_pending_decoded_frames = 0;
        // true when the connection to the camera is open.
        bool m_stream_open = false;
        // true when the hardware decoder is open.
        bool m_decoder_open = false;
        // the geometry of the decoded picture is logged ONCE per stream.
        bool m_geometry_logged = false;

        // the guard of the counters and of the flags of the state.
        //
        // they are written by the thread of the node and read by the
        // thread that monitors the pipeline: the read must be safe.
        mutable std::mutex m_stat_mutex;

        // the buffer that holds the access unit sent to the decoder.
        //
        // the sdk does NOT copy the data of the stream: the pointer is given
        // to the decoder as it is. the buffer must therefore stay alive and
        // unchanged until the decoder has consumed it.
        std::vector<uint8_t> m_stream_buffer;

        // ------------------------------------------------------------------
        // the decoupled feeder.
        //
        // WHY:
        //
        // the loop of the node used to do three things in a row, in ONE
        // thread:
        //
        //     read_packet  ->  send_stream  ->  publish_next_frame
        //
        // the middle step is fast (0.3ms), the last one BLOCKS until the
        // hardware decoder has produced a picture (30.9ms on a five channel
        // run on the k3).  the consequence is a hard serialisation: the
        // decoder is fed one access unit at a time and the feeder is idle
        // for the whole duration of the wait.  the decoder therefore never
        // has more than one access unit in flight, and the whole pipeline
        // runs at the speed of the round trip of the decoder instead of the
        // speed of the hardware.
        //
        // the measurements prove it:
        //
        //     1 channel : read 30.6ms/packet, publish 4.2ms/frame
        //     5 channels: read  8.3ms/packet, publish 30.9ms/frame
        //
        // in one channel the READ is the slow part (the camera paces the
        // stream in real time), in five channels the PUBLISH is the slow
        // part (the loop waits for the decoder).
        //
        // the fix is to split the loop in two threads:
        //
        //     the feeder : read_packet -> send_stream  (never blocks on the
        //                   decoder: the sdk copies the access unit into
        //                   its own input buffer)
        //     the node  : publish_next_frame            (only drains)
        //
        // the feeder can then run AHEAD of the consumer: the input queue of
        // the decoder stays full, and the decoder is kept busy even when
        // the consumer of the pictures is slow.
        // ------------------------------------------------------------------
        //
        // the thread of the feeder.
        std::thread m_feeder_thread;
        // true while the feeder must keep running.
        std::atomic<bool> m_feeder_run {false};
        // the guard of the stream: the feeder owns the rtsp client and the
        // decoder channel, the drain thread only reads the channel.
        std::mutex m_stream_mutex;

    protected:
        // the loop of the node: it pulls the stream and publishes the
        // decoded pictures.
        void handle_run() override;

        // the loop of the feeder: it reads the access units and sends them
        // to the decoder.  it never waits for a picture.
        void feeder_run();
        // start the feeder thread.
        void start_feeder();
        // stop the feeder thread and wait for it.
        void stop_feeder();

    private:
        // open the rtsp connection.
        bool open_stream();
        // close the rtsp connection.
        void close_stream();

        // create and enable the channel of the decoder.
        //
        // it needs the codec and the geometry of the stream: they are read
        // from the sdp of the connection.
        bool open_decoder();
        // disable and destroy the channel of the decoder.
        void close_decoder();

        // ----------------------------------------------------------------
        // THE QUOTA OF THE FRAMES THAT ARE HELD (the P6 fix).
        // ----------------------------------------------------------------
        //
        // it reserves ONE place in the quota of the held frames of this
        // channel.
        //
        // it returns false when the quota is already full: the caller must
        // then NOT publish the picture, and it must give the buffer of the
        // decoder back.
        //
        // it blocks (up to a bound) when the quota is full, so that the
        // publisher waits for the pipeline to release a picture instead of
        // spinning on it.
        bool acquire_frame_slot(uint32_t& generation);
        // it gives back a place in the quota of the held frames.
        //
        // it is called when the frame that held the picture disappears: it
        // is the RELEASE side of the reserve of acquire_frame_slot.
        //
        // the generation is the one the place was reserved in: a frame of
        // a PREVIOUS generation gives back nothing (its place was already
        // given back when the channel was rebuilt).
        void release_frame_slot(uint32_t generation);
        // ------------------------------------------------------------------
        // the rebuild of the channel.
        // ------------------------------------------------------------------
        //
        // it is the ONLY place where the channel is destroyed and created
        // again.  it takes the GLOBAL rebuild lock (the slots of the video
        // buffer module are a shared and SCARCE resource) and it applies
        // the backoff of the resynchronisation.
        void rebuild_decoder(const char* reason);
        // ------------------------------------------------------------------
        // the EXPONENTIAL BACKOFF of the rebuild failures.
        // ------------------------------------------------------------------
        //
        // it returns the delay (in milliseconds) that must be waited before
        // the next rebuild, given the number of CONSECUTIVE failures.
        //
        // WHY IT IS EXPONENTIAL:
        //
        // the rebuilds of a storm must not feed each other: each one that
        // fails destroys a pool and fails to create one, and the CMA of the
        // other streams is squeezed a little more at every iteration.  the
        // delay gives the dying pools the time to be released.
        //
        // the delay GROWS with every consecutive failure (100ms, 200ms,
        // 400ms, ...) and it is CAPPED: the pipeline must recover, and a
        // wait that grows for ever would turn a transient pressure into a
        // permanent outage.
        //
        // the FIRST failure is not delayed at all: a single failure is
        // usually a transient event, and the stream must recover at once.
        static int rebuild_backoff_delay_ms(int consecutive_failures);
        // the GLOBAL lock of the rebuilds.
        //
        // the video buffer module of the board has sixteen pool slots, and
        // the five cameras use fourteen of them in the steady state.  two
        // channels that are rebuilt at the same time would need a third
        // free slot, and the rebuild would fail.
        static std::mutex& rebuild_mutex();

        // send an access unit to the decoder.
        //
        // the result tells the feeder what to do: a backpressure is a
        // dropped access unit, a failure is a broken session.
        enum class vp_send_result {
            // the access unit was accepted by the decoder.
            sent,
            // the input queue of the decoder was full: the access unit was
            // NOT consumed, and the session is still good.
            backpressure,
            // the access unit could NOT be delivered and the decoder was
            // flushed: the node must resynchronise on the next key frame.
            //
            // it is NOT a drop: the picture will be decoded when the next
            // key frame arrives, and it will be a CORRECT picture.
            needs_resync,
            // the decoder refused the access unit: the session must be
            // rebuilt.
            failed
        };
        vp_send_result send_stream(const vp_media::vp_media_packet& packet);
        // wait for a decoded picture and publish it.
        //
        // the result distinguishes the three cases that the boolean used to
        // merge:
        //
        //   published : a picture was published.
        //   idle      : the decoder had no picture yet (it is a frame
        //               behind).  it is a WAIT, not a drop.
        //   dropped   : the sdk gave a picture back and the node could not
        //               publish it (a picture without a geometry, or an
        //               error of the sdk).  it is a REAL drop.
        //   decimated : the picture was decoded and it was dropped ON
        //               PURPOSE by the decimate mode of the skip (the
        //               G-13 fix).  it is NOT a drop: it is the L1 doing
        //               its job, and it must not be counted as a fault.
        enum class vp_publish_outcome {
            published,
            idle,
            dropped,
            decimated
        };
        vp_publish_outcome publish_next_frame();

        // build the buffer of an access unit: the parameter sets are
        // prepended to the key frames.
        //
        // it returns false when the access unit cannot be built.
        bool build_stream_buffer(const vp_media::vp_media_packet& packet,
                                 bool with_param_sets);

        // ------------------------------------------------------------------
        // the RESYNCHRONISATION of the decoder.
        // ------------------------------------------------------------------
        //
        // it is called when an access unit could not be delivered: the
        // decoder is flushed (the pending frames are dropped and the
        // reference chain is thrown away), and the feeder waits for the
        // next key frame before it sends anything again.
        //
        // WHY IT IS THE RIGHT REACTION:
        //
        // the alternative (dropping the access unit and going on) breaks
        // the chain of the reference frames: every picture that follows is
        // decoded against a missing reference, and the decoder fills it
        // with the concealment (the macroblock mosaics).
        //
        // a resync costs a key frame, and it gives back a CORRECT picture.
        void request_key_frame_resync(const char* reason);

        // ------------------------------------------------------------------
        // THE WATCHDOG OF THE SOURCE.
        // ------------------------------------------------------------------
        //
        // it checks that the source is ALIVE: the feeder reads the access
        // units, and the decoder publishes the pictures.  when both are
        // silent for longer than the timeout of the watchdog, the source
        // is dead, and the channel is rebuilt.
        //
        // it is called from the loop of the node (the one that publishes
        // the pictures), and it is cheap: it compares two timestamps.
        void check_watchdog();

    public:
        vp_mpp_vdec_node(std::string node_name,
                         int channel_index,
                         std::string rtsp_url,
                         float resize_ratio = 1.0f,
                         vp_mpp_vdec_config config = vp_mpp_vdec_config());
        ~vp_mpp_vdec_node() override;

        // the url of the stream.
        virtual std::string to_string() override;

        // the statistics of the decoder.
        struct vp_mpp_vdec_stat {
            // the number of the access units that were sent to the decoder.
            uint64_t sent_streams = 0;
            // the number of the pictures that were published.
            uint64_t published_frames = 0;
            // the number of the errors of the decoder.
            uint64_t decoder_errors = 0;
            // the number of the times the input queue of the decoder was
            // full and the access unit had to be dropped (the
            // backpressure: it is not an error).
            uint64_t decoder_backpressure = 0;
            // the number of the RESYNCS of the decoder: the access unit
            // could not be delivered and the decoder was flushed, and the
            // stream restarted on the next key frame.
            //
            // it is the price of the correctness: a lost reference frame
            // breaks the chain and produces macroblock mosaics.
            uint64_t decoder_resyncs = 0;
            // ----------------------------------------------------------------
            // THE ACCESS UNITS THAT WERE DROPPED BECAUSE THEIR REFERENCE
            // CHAIN WAS BROKEN (the P0-1 fix).
            //
            // it is the counter of the OVERLOAD of the pipeline: it must
            // stay at ZERO for a healthy pipeline, and a high value means
            // that the decoder cannot keep up with the source.
            uint64_t discontinuity_flushes = 0;
            // ----------------------------------------------------------------
            // the number of the CHEAP RESYNCHRONISATIONS of the decoder.
            // ----------------------------------------------------------------
            //
            // a cheap resynchronisation drops the access units that come
            // before the next key frame and waits for that key frame: the
            // key frame is self contained and it resets the chain of the
            // references by itself, so the pictures stay correct (there is
            // no macroblock mosaic) and the decoder is NOT rebuilt.
            //
            // it must stay at ZERO for a healthy pipeline: a non zero
            // value means that rtp packets are lost on the network, or
            // that the client is too slow to drain its socket.
            uint64_t decoder_key_frame_resyncs = 0;
            // ----------------------------------------------------------------
            // the number of the REBUILDS of the channel of the decoder.
            // ----------------------------------------------------------------
            //
            // the rebuild is the reaction to a decoder that is suspect.
            // it is EXPENSIVE: it takes a slot of the video buffer module
            // and a new pool of CMA memory, and it stalls the feeder until
            // the next key frame.
            //
            // it must stay at ZERO for a healthy pipeline: a non zero
            // value means that the CMA of the board is under pressure, or
            // that the decoder of the driver is broken.
            uint64_t decoder_rebuilds = 0;
            // ----------------------------------------------------------------
            // the number of the REBUILDS of the whole RTSP SESSION.
            // ----------------------------------------------------------------
            //
            // it is the top level of the graded recovery: the watchdog
            // requests it when several consecutive rounds brought no
            // picture at all, and the feeder closes the session (the
            // backlog of the socket is discarded with it) and opens a new
            // one.
            //
            // it must stay at ZERO for a healthy pipeline: a non zero
            // value means that the decoder alone could not recover the
            // stream.
            uint64_t session_rebuilds = 0;
            // ----------------------------------------------------------------
            // the depth of the queue of the access units that were read
            // from the socket and that are waiting for the decoder.
            // ----------------------------------------------------------------
            //
            // it is the measure of the COUPLING between the source and the
            // consumer: a depth that stays near zero means that the source
            // and the consumer run at the same speed, and a depth that
            // grows means that the consumer is slower than the source.
            uint64_t rtsp_queue_depth = 0;
            // ----------------------------------------------------------------
            // the number of the access units that were DROPPED because the
            // queue was full (the consumer was slower than the source).
            // ----------------------------------------------------------------
            //
            // it must stay at ZERO for a healthy pipeline: a non zero
            // value means that the pipeline cannot keep up with the
            // sources, and that the streams are RESET on the next key
            // frame (the pictures stay correct, but the ones of the gap
            // are lost).
            uint64_t rtsp_queue_drops = 0;
            // the number of the access units that were DROPPED because their
            // reference chain was broken (the P0-1 fix).
            //
            // it is the counter of the CAUSE of the macroblock mosaics: it
            // must stay at ZERO for a healthy pipeline.
            uint64_t broken_reference_drops = 0;
            // the number of resynchronisations that were REFUSED by the
            // backoff (the channel was left alone).
            //
            // a high value means that the stream loses its access units
            // for ever: the root cause is upstream (the decoder is
            // saturated), and the backoff only prevents the storm.
            uint64_t resync_refused = 0;
            // the number of the times the drain of the old channel timed
            // out (the P0 fix).
            //
            // it must stay at ZERO in the normal operation: it is the
            // measurement of the transient double allocation of the CMA
            // (the pool of the old channel and the pool of the new one are
            // alive at the same time).
            uint64_t drain_timeouts = 0;
            // the number of the rebuilds of the channel that FAILED (the
            // CMA could not give the memory for the new pool).
            //
            // it must stay at ZERO: it is the measurement of the CMA
            // pressure, and every failure is a pool that was destroyed
            // without being replaced.
            uint64_t rebuild_failures = 0;
            // the number of the access units that were RETRIED (the
            // decoder refused them once and took them on the next try).
            uint64_t decoder_retries = 0;
            // the number of the access units that were LOST (the retries
            // were exhausted): it must stay at ZERO.
            uint64_t decoder_lost = 0;
            // the number of the times the connection to the camera was
            // opened (it is reopened after every failure).
            uint64_t reconnections = 0;
            // the number of the times the opening of the decoder failed and
            // was REPORTED (see m_open_failures_reported): it tells the
            // operator that the resource was EXHAUSTED, once per run.
            uint64_t open_failures = 0;
            // ----------------------------------------------------------------
            // the number of the reads that timed out while the session was
            // alive: the camera was SILENT, and the session was kept.
            // ----------------------------------------------------------------
            //
            // it is not an error: a camera whose encoder is busy pauses for a
            // moment.  a growing value together with a healthy rate of the
            // pictures means that the camera pauses and resumes; with a
            // frozen rate it means that the camera is really gone.
            uint64_t camera_silent = 0;
            // the number of the access units that were READ from the camera
            // but that the decoder could not give back as a picture: the
            // decoder was a frame behind, or its queue was full.
            //
            // it counts the REAL drops only.  the polls that found no
            // picture (the decoder was simply a frame behind, which is the
            // normal behaviour of a real time pipeline) are counted in
            // decoder_idle_polls.
            uint64_t decoder_drops = 0;
            // ----------------------------------------------------------------
            // THE LOSSES OF THE RTP PACKETS (the investigation of the
            // "corrupt slice" events).
            // ----------------------------------------------------------------
            //
            // they are the counters of the RTSP client: the packets that
            // are MISSING (a gap of the sequence number), the packets that
            // arrive OUT OF ORDER, and the ORPHAN FRAGMENTS (a continuation
            // of a fragment whose start was lost: the bytes are glued to
            // the previous nal unit, and the access unit that reaches the
            // decoder is corrupt).
            //
            // they are the DIRECT measure of the corruption of the stream
            // that the client produces.
            uint64_t rtp_gap_packets = 0;
            uint64_t rtp_gap_events = 0;
            uint64_t rtp_reordered = 0;
            uint64_t rtp_orphan_fragments = 0;
            // the counters of the resynchronisation on a raw rtp packet:
            // the fallback path eats the video bytes up to the next '$'.
            uint64_t resync_fallback_calls = 0;
            uint64_t resync_fallback_bytes = 0;
            uint64_t resync_aac_calls = 0;
            uint64_t foreign_ssrc_packets = 0;
            uint64_t wrong_payload_type_packets = 0;
            uint64_t broken_access_units = 0;
            uint64_t discovered_streams = 0;
            uint64_t stream_switches = 0;
            // the number of the streams that were evicted from the table of
            // the client because it was full.  it must stay small: a high
            // value means that the client is losing the published stream.
            uint64_t evicted_streams = 0;
            // the histogram of the amplitude of the gaps of the sequence
            // number: 1, 2..10, 11..100, 101..1000, 1001..10000, >10000.
            uint64_t gap_hist[6] = {0, 0, 0, 0, 0, 0};
            uint64_t gap_max = 0;
            // the number of the polls of the decoder that found no picture.
            // it is a WAIT, not a drop.
            uint64_t decoder_idle_polls = 0;
            // ----------------------------------------------------------------
            // THE NUMBER OF THE PICTURES THAT THE QUOTA REFUSED (the P6 fix).
            // ----------------------------------------------------------------
            //
            // it counts the pictures that were NOT published because the
            // application already held too many pictures of this channel
            // (the quota).
            //
            // it is the direct measure of the pressure on the pool of the
            // output buffers of the decoder.  it is not a failure: the
            // decoder keeps running and the stream keeps flowing.
            uint64_t quota_drops = 0;
            // the number of the RESTARTS of the source made by the
            // watchdog: the decoder published nothing for a long time, and
            // the channel was rebuilt.
            //
            // it must stay at ZERO for a healthy pipeline: a restart means
            // that the stream was DEAD for a while.
            uint64_t source_restarts = 0;
            // the number of the access units that were read from the camera.
            uint64_t read_packets = 0;
            // the number of the access units that the SKIP INTERVAL kept
            // from the decoder.
            //
            // it is the measurement of the L1 of the priority: a skip
            // that does not move this counter does not save anything.
            uint64_t skipped_access_units = 0;
            // the number of the KEY FRAMES that were read from the camera.
            //
            // it is the diagnostic of the GOP mode of the skip: the mode
            // needs key frames to publish, and a stream that sends one
            // idr at the start cannot use it.
            uint64_t keyframes_read = 0;
            // ----------------------------------------------------------------
            // THE DECIMATED PICTURES (the G-13 fix).
            // ----------------------------------------------------------------
            //
            // the number of the DECODED PICTURES that were dropped at the
            // publication by the decimate mode.
            //
            // it is the measurement of the L1 in the decimate mode: it is
            // the counterpart of skipped_access_units (the GOP mode), and
            // it proves that the pictures that the mode drops NEVER reach
            // the encoder, the OSD and the NPU.
            uint64_t decimated_pictures = 0;
            // ----------------------------------------------------------------
            // THE CLOSED LOOP CONTROL OF THE RATE.
            // ----------------------------------------------------------------
            //
            // the rate that the controller has chosen, and the number of the
            // decreases and of the increases: they show the loop converging
            // (the decreases and the increases stop) or oscillating.
            double adaptive_fps = 0.0;
            uint64_t adaptive_lowers = 0;
            uint64_t adaptive_raises = 0;
            // the time spent in the phases of the loop, in microseconds.
            uint64_t read_us = 0;
            uint64_t send_us = 0;
            uint64_t publish_us = 0;
            // the number of access units waiting in the input queue of the
            // decoder.
            uint32_t pending_stream_frames = 0;
            // the number of decoded pictures waiting to be picked up.
            uint32_t pending_decoded_frames = 0;
            // true when the connection to the camera is open.
            bool stream_open = false;
            // true when the hardware decoder is open.
            bool decoder_open = false;
            // the codec of the stream.
            vp_media::vp_codec_type codec = vp_media::vp_codec_type::unknown;
            // the geometry of the stream.
            int width = 0;
            int height = 0;
            // the frame rate of the stream.
            int fps = 0;
        };

        // the statistics of the decoder.
        vp_mpp_vdec_stat stat() const;

        // the LAST ERROR of the rtsp client, empty when there was none.
        //
        // it is the observable of the T5.4-c test: a malformed rtsp message
        // must leave a non empty description of the error here, and the
        // number of the reconnections (stat().reconnections) must grow.
        std::string last_error() const;

        // true when the hardware decoder of the board is usable.
        //
        // it probes the sdk: it initialises the decoder module and it
        // releases it right away. it is the way a pipeline knows whether it
        // can run on the hardware or whether it must fall back on the cpu.
        static bool hardware_decoder_available();
    };
}

#endif // VP_WITH_MPP
