#pragma once

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <deque>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include "vp/nodes/infers/vp_yolov8_detector_node.h"
#include "vp/nodes/vp_detection_slot.h"
#include "vp/utils/vp_utils.h"

/*
* ############################################################################
* vp_async_yolov8_detector_node.h
*
* a yolov8 detector that runs the inference in a thread of its OWN.
*
* ############################################################################
* WHY:
*
* the synchronous detector is the bottleneck of a live video pipeline:
*
*     vdec --(nv12 dma)--> yolo --(cpu/npu)--> osd --(nv12 dma)--> venc
*
* every stage of the VIDEO path is a buffer of the device, and every one of
* them costs a few milliseconds. the detection costs 60ms on the npu of the
* board (17ms to read the picture of the device at the resolution of the
* network, 34ms for the inference, 8ms for the decoding of its output).
*
* the detector is in the MIDDLE of the chain, so its cost is paid by the
* WHOLE pipeline: the frames wait for their detection before they reach the
* encoder. a source that runs at 30fps and a detector that runs at 16fps
* produce a stream of 16fps: the output has the frame rate of the detector,
* not the one of the camera.
*
* that is the classic symptom of a synchronous pipeline: everything is
* serialized, the fast stages wait for the slow one.
*
* THIS NODE BREAKS THE SERIALIZATION:
*
*   - the handle thread of the node does NOT infer. it hands the frame over
*     to a worker thread and returns IMMEDIATELY: the frame goes on down
*     the pipeline at the rate of the source.
*
*   - the worker thread does the whole detection: the picture is read at the
*     resolution of the network, the inference runs, the output is decoded.
*     none of that is on the critical path of the video any more.
*
*   - the results are published in a vp_detection_slot, NOT in the frame
*     meta. they belong to a frame that the pipeline has already delivered:
*     the osd node draws the FRESHEST results it finds.
*
* the price of the decoupling is the LATENCY of the boxes: they are drawn on
* a picture that is 60ms older than the one they were computed on. it is
* measured and reported (last_latency()).
*
* the picture of the device is read by the worker, into a matrix that the
* worker OWNS:
*
* the buffer of the decoder is given back to the decoder when the LAST
* reference to it disappears. the worker holds one while it reads the
* picture, so the decoder cannot reuse the buffer under its feet. the price
* is that the buffer of the decoder is held 60ms longer: it is the price of
* the zero copy, and it is the price that matters on a device with a small
* pool of buffers.
* ############################################################################
*/
namespace vp_nodes {

    class vp_async_yolov8_detector_node: public vp_yolov8_detector_node {
    private:
        // ----------------------------------------------------------------
        // the BREAKDOWN of the work of the detector.
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the detector is the biggest consumer of the cpu of the pipeline
        // after the osd.  it has FOUR phases that can each be expensive:
        //
        //   - read: the picture of the device is read on the host (nv12 ->
        //     bgr, and a resize), it is a full pass over the pixels,
        //   - preprocess: the blob is built (letterbox, normalisation),
        //   - infer: the inference itself (the npu of the board, but the
        //     backend also does the pre and the post processing on the
        //     cpu when the model is not fused),
        //   - decode: the boxes are decoded and the non maxima are
        //     suppressed.
        //
        // the counters are the CPU TIME (the thread was running), and the
        // wall time is measured apart: the difference is the preemption
        // of the thread by the other ones.
        //
        // they are the measure that tells where the cpu of the detector
        // really goes.
        struct vp_detect_phases {
            // the reading of the picture of the device, in microseconds.
            uint64_t read_us = 0;
            // the CPU TIME of the reading of the picture of the device, in
            // microseconds.
            //
            // it is the CPU time of the copy of the pixels of the device
            // into the memory of the host: it is the price of the zero
            // copy that is NOT zero, and it is the part of the reading
            // that the npu does not hide.
            uint64_t read_cpu_us = 0;
            // the building of the blob, in microseconds.
            uint64_t preprocess_us = 0;
            // the CPU TIME of the building of the blob, in microseconds.
            uint64_t preprocess_cpu_us = 0;
            // the inference itself, in microseconds.
            uint64_t infer_us = 0;
            // the CPU TIME of the inference itself (the npu waits do not
            // consume the cpu), in microseconds.
            uint64_t infer_cpu_us = 0;
            // the decoding of the boxes, in microseconds.
            uint64_t decode_us = 0;
            // the CPU TIME of the whole detection, in microseconds.
            uint64_t total_cpu_us = 0;
            // the number of the detections.
            uint64_t count = 0;

            // ----------------------------------------------------------------
            // the cost of the inference ITSELF.
            // ----------------------------------------------------------------
            //
            // WHY:
            //
            // the question "the model runs on the npu, why does the pipeline
            // burn the cpu?" is answered by the difference between these
            // numbers:
            //
            //   - infer_cpu_us: the cpu time of the thread that called the
            //     engine (the building of the blob, the copy of the outputs),
            //   - provider_cpu_us: the cpu time of ALL the threads of the
            //     process during the run. the difference with the previous
            //     one is the work that the PROVIDER does on the cpu: the
            //     quantisation of the tensors, the packing of the kernels,
            //     the dispatch of the tasks to the spine.
            //
            // it is the price of the FRAMEWORK, not the price of the caller.
            uint64_t infer_wall_us = 0;
            uint64_t infer_process_cpu_us = 0;
            uint64_t provider_cpu_us = 0;
        };

    public:
        // the breakdown of the work of the detector.
        vp_detect_phases detect_phases() const {
            return m_ctx->phases;
        }

    private:
        // ----------------------------------------------------------------
        // THE STATE OF THE DETECTOR.
        // ----------------------------------------------------------------
        //
        // the state that the HANDLE thread touches (the pending frame, the
        // slot, the counters) lives in the CONTEXT of the worker, and the
        // context is SHARED: it outlives the node when the worker is
        // detached (the defect E-88).  see the context below.
        //
        // the rate limit is the only state that stays here: it is written
        // once, before the worker is started, and it is read by the worker
        // through the context.
        // ----------------------------------------------------------------

        // ----------------------------------------------------------------
        // the RATE LIMIT of the detection.
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the asynchronous detector runs the detection in a thread of its
        // own: the video path is never blocked by it. but the detection
        // itself is NOT free: on the k3 the inference costs about 25ms of
        // cpu time, and the detection of EVERY frame of a 30fps source
        // saturates the board (measured: 5 channels of 1080p30 with the
        // detection on every frame use 12.2 cores of the 8 of the board).
        //
        // the rate limit is therefore NOT a luxury: it is what keeps the
        // board alive. a detection every "infer_interval_ms" milliseconds
        // is enough for a live pipeline: the boxes are a bit older, the
        // stream is smooth.
        //
        // the value is a MINIMUM interval between two detections. 0 means
        // no limit: every frame is detected.
        int m_infer_interval_ms = 0;

        // the time of the last detection that really ran.
        std::chrono::steady_clock::time_point m_last_infer_time;

        // true when the worker must stop.
        //
        // the flag is in the CONTEXT: the worker must be able to read it
        // even when the node is gone (the defect E-88).
        //
        // the thread of the worker.
        std::thread m_worker;

        // the deadline of the wait for the exit of the worker, in
        // milliseconds.  a detection costs about 60ms on the board: the
        // deadline of 5 seconds is about 80 detections.
        static constexpr int m_worker_deadline_ms = 5000;

        // ----------------------------------------------------------------
        // THE CONTEXT OF THE WORKER (the defect E-88).
        // ----------------------------------------------------------------
        //
        // WHY A CONTEXT AND NOT THE MEMBERS OF THE NODE:
        //
        // the worker can be STUCK FOR EVER inside the inference: the call
        // goes into the vendor runtime of the npu (libspacemit_ep.so), and
        // that runtime can block on a tcm buffer that never comes.
        //
        // the capture of the board 168 of the 2026-12-01 shows it:
        //
        //   detect_one -> infer -> forward_io_bound -> RunWithBinding
        //     -> SpineGraphExecutor::Predict -> SpineThreadPool::enqueueInternal
        //
        // with a thread of the vendor SPINNING in
        // spine_tcm_runtime_mem_try_wait() (a sched_yield loop).
        //
        // when the worker is stuck, the destructor of the node CANNOT join
        // it: the join would block the teardown of the whole process for
        // ever, and the process would keep the port of its rtsp server and
        // the dma buffers of the cma.  every case that is run after it
        // then fails with a starvation that has nothing to do with it.
        //
        // the worker is therefore DETACHED when the deadline is passed.
        // but a detached thread that uses the members of a node that has
        // been destroyed is a CRASH: the context holds everything the
        // worker touches, and it is a SHARED object: it outlives the node.
        //
        // WHAT THE CONTEXT HOLDS:
        //
        //   - the flag that stops the worker,
        //   - the pending frame and its mutex,
        //   - the slot where the results are published,
        //   - the counters of the detection,
        //   - the backend (the session of the npu): it is a shared pointer,
        //     and the worker holds it while it runs.
        //
        // the node keeps the same members for its OWN use (the handle
        // thread publishes the frames), but the worker only uses the
        // context.
        // ----------------------------------------------------------------
        struct vp_worker_context {
            // true when the worker must stop.
            std::atomic<bool> stop {false};

            // the mutex of the pending frames.
            std::mutex pending_mutex;

            // the condition variable the worker waits on.
            std::condition_variable pending_cv;

            // ONE frame that waits for the worker.
            std::shared_ptr<vp_objects::vp_frame_meta> pending;

            // the time of the dispatch of the pending frame.
            std::chrono::steady_clock::time_point dispatch_time;

            // the slot where the results are published.
            std::shared_ptr<vp_detection_slot> slot;

            // the backend (the session of the npu).  the worker holds it
            // while it runs: the session must not be destroyed under its
            // feet.
            std::shared_ptr<vp_infer_backend> backend;

            // the mutex of the exit of the worker.
            std::mutex exit_mutex;

            // the condition variable the destructor waits on.
            std::condition_variable exit_cv;

            // true when the worker has left its loop.
            bool exited {false};

            // the BREAKDOWN of the work of the detector.
            vp_detect_phases phases;

            // the counters of the detection.
            std::atomic<int64_t> dispatched {0};
            std::atomic<int64_t> dropped {0};
            std::atomic<int64_t> inferred {0};
            std::atomic<int64_t> failed {0};
            std::atomic<int64_t> last_infer_us {0};
            std::atomic<int64_t> last_latency_us {0};
        };

        // the context of the worker: it is SHARED, so that it outlives the
        // node when the worker is detached.
        std::shared_ptr<vp_worker_context> m_ctx;

        // the loop of the worker: it takes the pending frame and detects
        // the objects in it.
        void worker_loop();

        // wait for the worker to exit, at most "deadline_ms" milliseconds.
        //
        // it returns true when the worker exited in time, and false when
        // the deadline was passed: in that case the caller must DETACH the
        // thread instead of joining it (the defect E-88).
        bool wait_for_worker_exit(int deadline_ms);

        // detect the objects of ONE frame and publish the results.
        //
        // it is wrapped: an engine that fails must not take the whole
        // process down.
        void detect_one(const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                        std::chrono::steady_clock::time_point dispatch_time);

    protected:
        // the node handles the frames ITSELF: it hands them over to the
        // worker thread and publishes the results in the slot.
        //
        // the pipeline is NEVER blocked by the detection: the frame goes on
        // down the pipeline while the inference runs in the background.
        std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(
            std::shared_ptr<vp_objects::vp_frame_meta> meta) override;

        // the osd nodes read the results of the detection in the slot.
        //
        // they are NOT published in the frame meta: they belong to a frame
        // that the pipeline has already delivered.
        //
        // this hook keeps the base class happy: the node does not decode
        // anything itself, the decoding is done by the worker.
        void on_targets_decoded(const std::shared_ptr<vp_objects::vp_frame_meta>& frame_meta,
                                const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& targets) override {
            (void)frame_meta;
            (void)targets;
        }

    public:
        vp_async_yolov8_detector_node(std::string node_name,
                            std::string model_path,
                            std::shared_ptr<vp_detection_slot> slot,
                            std::string model_config_path = "",
                            std::string labels_path = "",
                            int input_width = 640,
                            int input_height = 640,
                            int class_id_offset = 0,
                            float score_threshold = 0.25,
                            float confidence_threshold = 0.25,
                            float nms_threshold = 0.45,
                            float scale = 1 / 255.0,
                            cv::Scalar mean = vp_normalization::no_mean(),
                            cv::Scalar std = vp_normalization::no_std(),
                            bool swap_rb = true,
                            vp_infer_backend_type backend_type = vp_infer_backend_type::OPENCV_DNN,
                            vp_infer_backend_config backend_config = vp_infer_backend_config(),
                            int infer_interval_ms = 0);
        ~vp_async_yolov8_detector_node();

        // the rate limit of the detection: the minimum interval between two
        // detections, in milliseconds.
        //
        // 0 means no limit: every frame is detected.
        //
        // WHY:
        //
        // the detection is the biggest consumer of the cpu of the pipeline
        // (about 25ms of cpu time per detection on the k3). the rate limit
        // is what keeps several channels alive on the same board.
        void set_infer_interval_ms(int interval_ms) {
            m_infer_interval_ms = interval_ms;
            m_last_infer_time = std::chrono::steady_clock::now();
        }

        // the rate limit of the detection, in milliseconds.
        int infer_interval_ms() const { return m_infer_interval_ms; }

        // the slot the results are published in.
        std::shared_ptr<vp_detection_slot> slot() const { return m_ctx->slot; }

        // the number of the frames that were handed over to the worker.
        int64_t dispatched_frames() const { return m_ctx->dispatched.load(); }

        // the number of the frames that were dropped because the worker was
        // busy.
        int64_t dropped_frames() const { return m_ctx->dropped.load(); }

        // the number of the detections that were really performed.
        int64_t inferred_frames() const { return m_ctx->inferred.load(); }

        // the number of the detections that failed.
        int64_t failed_frames() const { return m_ctx->failed.load(); }

        // the duration of the last detection, in microseconds.
        int64_t last_infer_duration() const { return m_ctx->last_infer_us.load(); }

        // the latency of the last result, in microseconds.
        int64_t last_latency() const { return m_ctx->last_latency_us.load(); }

        // ----------------------------------------------------------------
        // THE STOP OF THE WORKER (the defect E-88).
        // ----------------------------------------------------------------
        //
        // the worker is stopped and the caller waits for it, at most
        // "timeout_ms" milliseconds.
        //
        // WHY IT IS A PUBLIC METHOD AND NOT ONLY A DESTRUCTOR:
        //
        // the SESSION of the npu must not be destroyed while another
        // pipeline still runs an inference: the vendor runtime of the npu
        // (libspacemit_ep.so) has a GLOBAL state (the pool of tcm), and
        // the destruction of a session in the middle of the inferences of
        // the other sessions leaves the pool in a state from which the
        // vendor runtime does not recover: it SPINS in
        // spine_tcm_runtime_mem_try_wait() for ever.
        //
        // the application therefore stops the detectors of ALL of its
        // pipelines FIRST, and destroys them afterwards.  the order is:
        //
        //   1. detach_recursively() on every source: the frames stop
        //      flowing,
        //   2. stop_worker() on every detector: the workers leave their
        //      loops and the sessions are not used any more,
        //   3. the destruction of the nodes: the sessions are released.
        //
        // it returns true when the worker exited in time, and false when
        // the timeout was passed (the worker is then stuck in the vendor
        // runtime: see the destructor).
        bool stop_worker(int timeout_ms);
    };
}
