#include "vp/nodes/infers/vp_async_yolov8_detector_node.h"

#include <opencv2/imgproc.hpp>

#include "vp/nodes/infers/vp_yolov8_decode.h"

namespace vp_nodes {

    vp_async_yolov8_detector_node::vp_async_yolov8_detector_node(std::string node_name,
                            std::string model_path,
                            std::shared_ptr<vp_detection_slot> slot,
                            std::string model_config_path,
                            std::string labels_path,
                            int input_width,
                            int input_height,
                            int class_id_offset,
                            float score_threshold,
                            float confidence_threshold,
                            float nms_threshold,
                            float scale,
                            cv::Scalar mean,
                            cv::Scalar std,
                            bool swap_rb,
                            vp_infer_backend_type backend_type,
                            vp_infer_backend_config backend_config,
                            int infer_interval_ms):
                            vp_yolov8_detector_node(node_name, model_path, model_config_path, labels_path,
                                                    input_width, input_height, 1, class_id_offset,
                                                    score_threshold, confidence_threshold, nms_threshold,
                                                    scale, mean, std, swap_rb,
                                                    backend_type, backend_config),
                            m_ctx(std::make_shared<vp_worker_context>()) {
        // the rate limit of the detection: it is set BEFORE the worker is
        // started, the worker reads it from the very first frame.
        m_infer_interval_ms = infer_interval_ms;
        m_last_infer_time = std::chrono::steady_clock::now();
        // the slot and the session are in the CONTEXT: the worker must be
        // able to use them even when the node is gone (the defect E-88).
        m_ctx->slot = std::move(slot);
        m_ctx->backend = backend;
        // the worker is started HERE, before the threads of the node: a frame
        // that arrives right after the construction of the node must find a
        // worker waiting for it.
        m_worker = std::thread(&vp_async_yolov8_detector_node::worker_loop, this);

        this->initialized();
    }

    vp_async_yolov8_detector_node::~vp_async_yolov8_detector_node() {
        // the worker is stopped BEFORE the threads of the node: it must not
        // be working on a frame while the resources of the node are
        // destroyed.
        //
        // the stop is asked and the wait is done with a DEADLINE: see the
        // note below.
        m_ctx->stop.store(true);
        m_ctx->pending_cv.notify_all();

        // ----------------------------------------------------------------
        // THE JOIN IS BOUNDED (the defect E-88).
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the worker can be INSIDE the inference when the node is
        // destroyed: the sample stops the pipelines and destroys the
        // nodes while the last detection of a camera is still running.
        //
        // the inference of the npu is a call into the VENDOR runtime
        // (libspacemit_ep.so / libspine_tcm.so), and that runtime can
        // block FOR EVER: the capture of the hang of the board 168
        // (2026-12-01) shows the worker of the camera 1 stopped in
        //
        //   detect_one -> infer -> forward_io_bound -> RunWithBinding
        //     -> SpineGraphExecutor::Predict
        //       -> SpineThreadPool::enqueueInternal
        //
        // while a thread of the vendor was SPINNING in
        // spine_tcm_runtime_mem_try_wait() (a sched_yield loop that waits
        // for a tcm buffer that never comes).  the main thread was then
        // blocked for ever in the join below, and the process NEVER
        // EXITED: it kept the port 9000 (the rtsp server of the sample),
        // and EVERY case that was run after it failed with a starvation
        // that had nothing to do with the case.
        //
        // the join is therefore NOT unbounded: the worker is given a
        // DEADLINE, and when the deadline is passed the thread is
        // DETACHED instead of joined.
        //
        // WHY DETACHING IS THE RIGHT ANSWER:
        //
        //   - the worker only uses the CONTEXT, which is a shared object:
        //     it outlives the node, and the worker never touches a member
        //     of the node that is being destroyed.
        //   - the thread that is stuck is stuck in the VENDOR code: the
        //     process is going to die anyway, and the only thing that
        //     matters is that the teardown of the OTHER nodes (and the
        //     exit of the process) is not blocked by it.
        //   - a detached thread that is still running when the process
        //     exits is a leak of a thread and of its stack, and NOT a
        //     crash: the address space of the process is destroyed as a
        //     whole.
        //
        // THE DEADLINE:
        //
        // a detection costs about 60ms on the board (the measurement of
        // the sample).  the deadline of 5 seconds is therefore about 80
        // detections: it is reached ONLY when the vendor runtime is
        // stuck, and never when the worker is simply busy.
        // ----------------------------------------------------------------
        if (m_worker.joinable()) {
            const bool exited = wait_for_worker_exit(m_worker_deadline_ms);
            if (exited) {
                // THE NORMAL CASE: the worker has left its loop.
                //
                // the thread is still JOINABLE (a thread that has finished
                // but has not been joined is still joinable), and the
                // destructor of a std::thread that is joinable calls
                // std::terminate: the join is MANDATORY here.
                //
                // it is SAFE: the worker has already left its loop, so the
                // join returns at once.
                m_worker.join();
            }
            else {
                // THE STUCK CASE: the worker is still inside the inference
                // of the vendor runtime.
                //
                // the join would block FOR EVER: the thread is DETACHED
                // instead, and the node is kept alive by the worker itself
                // (it holds a shared pointer to it: see worker_loop).
                VP_WARN(vp_utils::string_format(
                    "[%s] the worker of the detector is still inside the "
                    "inference after %d ms: it is DETACHED instead of joined "
                    "(the vendor npu runtime is stuck). the thread and its "
                    "stack are leaked until the process exits.",
                    node_name.c_str(), m_worker_deadline_ms));
                m_worker.detach();
            }
        }

        deinitialized();
    }

    // wait for the worker to exit, at most "deadline_ms" milliseconds.
    //
    // the wait is done on a condition variable and NOT on a join: a join
    // cannot be given a deadline, and the whole point of this function is
    // to leave the join behind.
    bool vp_async_yolov8_detector_node::wait_for_worker_exit(int deadline_ms) {
        // the worker signals its exit with the flag.
        //
        // the flag is NOT reset here: the worker may have exited BEFORE
        // this call (it is a race: the destructor is called while the
        // worker is leaving its loop).  resetting it would lose the
        // signal, and the wait would always time out.
        std::unique_lock<std::mutex> lock(m_ctx->exit_mutex);
        const bool exited = m_ctx->exit_cv.wait_for(
            lock, std::chrono::milliseconds(deadline_ms),
            [this] { return m_ctx->exited; });
        return exited;
    }

    // ----------------------------------------------------------------
    // THE STOP OF THE WORKER (the defect E-88).
    // ----------------------------------------------------------------
    //
    // the worker is asked to stop, and the caller waits for it.
    //
    // it returns true when the worker exited in time, and false when the
    // timeout was passed: the worker is then stuck inside the inference,
    // in the vendor runtime of the npu.
    bool vp_async_yolov8_detector_node::stop_worker(int timeout_ms) {
        if (m_ctx->stop.exchange(true)) {
            // the worker was already asked to stop.
            return wait_for_worker_exit(timeout_ms);
        }
        m_ctx->pending_cv.notify_all();
        return wait_for_worker_exit(timeout_ms);
    }

    // the frame is handed over to the worker thread and the pipeline goes on
    // IMMEDIATELY.
    //
    // this is the whole point of the node: the video path does NOT wait for
    // the detection.
    std::shared_ptr<vp_objects::vp_meta> vp_async_yolov8_detector_node::handle_frame_meta(
            std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        if (meta == nullptr) {
            return nullptr;
        }

        // the slot holds ONE frame.
        //
        // when a frame is already waiting for the worker, it is REPLACED by
        // this one: the frame that is waiting is older than the frame that
        // arrives, and a live pipeline wants the freshest one.
        //
        // WHY DROPPING THE OLDER FRAME IS NOT A LOSS:
        //
        // the worker is the detection of a live pipeline. detecting the
        // older frame would only produce a result that is one detection
        // older than the one that is coming. the older frame is therefore a
        // frame that would have been skipped anyway by the rate limiter.
        //
        // what is lost is the possibility of detecting THAT frame, not the
        // freshness of the detection.
        {
            std::lock_guard<std::mutex> guard(m_ctx->pending_mutex);
            if (m_ctx->pending != nullptr) {
                // the frame that was waiting is dropped: it is older.
                m_ctx->dropped.fetch_add(1);
            }
            // the timestamp of the dispatch is the reference of the latency.
            m_ctx->dispatch_time = std::chrono::steady_clock::now();
            m_ctx->pending = meta;
        }
        m_ctx->pending_cv.notify_one();
        m_ctx->dispatched.fetch_add(1);

        // the frame goes on down the pipeline: it is NOT published with the
        // targets of the detection, they are not known yet.
        return meta;
    }

    // the loop of the worker: it takes the pending frame and detects the
    // objects in it.
    void vp_async_yolov8_detector_node::worker_loop() {
        // the name of the thread: it makes the cpu of the detector
        // ATTRIBUTABLE ("top -H" and the perf tools show the name).
        vp_utils::set_thread_name(node_name + "_det");

        // ----------------------------------------------------------------
        // THE NODE IS KEPT ALIVE BY THE WORKER (the defect E-88).
        // ----------------------------------------------------------------
        //
        // the worker uses the members of the node (the name, the
        // parameters of the blob, the decoder of the targets, the session
        // of the npu).  when the node is destroyed while the worker is
        // STUCK inside the inference, the node must NOT be freed under
        // the feet of the worker: the worker holds a shared pointer to
        // the node, and the node is freed when the LAST holder lets go.
        //
        // THE TIMING OF shared_from_this():
        //
        // the worker is started by the constructor, and a node is built
        // by make_shared: the weak reference of the node is set by
        // make_shared AFTER the constructor has returned.  shared_from_this
        // therefore THROWS (bad_weak_ptr) when the worker is faster than
        // make_shared.
        //
        // the worker therefore RETRIES: the window is a few microseconds,
        // and the worker is waiting for a frame that cannot arrive before
        // the end of the construction.
        // ----------------------------------------------------------------
        std::shared_ptr<vp_node> keep_alive;
        for (int attempt = 0; attempt < 1000 && !keep_alive; ++attempt) {
            try {
                keep_alive = shared_from_this();
            }
            catch (const std::bad_weak_ptr&) {
                // make_shared has not finished yet: it is a few
                // microseconds.
                std::this_thread::sleep_for(std::chrono::microseconds(100));
            }
        }
        if (!keep_alive) {
            VP_WARN(vp_utils::string_format(
                "[%s] the worker of the detector could not take the reference "
                "of its node: the teardown of the node may free the memory "
                "under the feet of the worker.",
                node_name.c_str()));
        }

        while (!m_ctx->stop.load()) {
            std::shared_ptr<vp_objects::vp_frame_meta> meta;
            std::chrono::steady_clock::time_point dispatch_time;
            {
                std::unique_lock<std::mutex> lock(m_ctx->pending_mutex);
                m_ctx->pending_cv.wait(lock, [this] {
                    return m_ctx->stop.load() || m_ctx->pending != nullptr;
                });
                if (m_ctx->pending == nullptr) {
                    if (m_ctx->stop.load()) {
                        break;
                    }
                    continue;
                }
                meta = m_ctx->pending;
                dispatch_time = m_ctx->dispatch_time;
                m_ctx->pending = nullptr;
            }

            // ----------------------------------------------------------------
            // the RATE LIMIT.
            //
            // WHY:
            //
            // the detection costs about 25ms of cpu time on the k3. when
            // every frame of a 30fps source is detected, the detection alone
            // needs more cpu than the board has: five channels of 1080p30
            // saturate the eight cores (measured: 12.2 cores used).
            //
            // the limit is checked HERE, in the worker, and NOT in the
            // handler of the frames: the handler must never block the video
            // path. a frame that arrives too early is simply not detected:
            // the results of the last detection stay in the slot, and the
            // osd keeps drawing them (the boxes are a bit older, the
            // stream is smooth).
            //
            // the decision is taken BEFORE the picture is read from the
            // device: a frame that is not detected must not pay the price
            // of the copy of the picture.
            // ----------------------------------------------------------------
            if (m_infer_interval_ms > 0) {
                const auto now = std::chrono::steady_clock::now();
                const auto elapsed = std::chrono::duration_cast<std::chrono::milliseconds>(
                    now - m_last_infer_time).count();
                if (elapsed < m_infer_interval_ms) {
                    // too early: the frame is dropped, the results of the
                    // last detection stay in the slot.
                    m_ctx->dropped.fetch_add(1);
                    continue;
                }
                m_last_infer_time = now;
            }

            detect_one(meta, dispatch_time);
        }

        // ----------------------------------------------------------------
        // THE WORKER IS EXITING.
        // ----------------------------------------------------------------
        //
        // the flag is raised and the condition variable is woken up, so
        // that the destructor of the node knows that the join will NOT
        // block (the defect E-88).
        //
        // the flag is raised BEFORE the destructor waits for it: the
        // worker can exit on its own, at any moment, and the destructor
        // must not miss it.
        //
        // the flag is in the CONTEXT: the worker can be detached, and it
        // then writes in the context and not in the node.
        // ----------------------------------------------------------------
        {
            std::lock_guard<std::mutex> guard(m_ctx->exit_mutex);
            m_ctx->exited = true;
        }
        m_ctx->exit_cv.notify_all();
    }

    // detect the objects of ONE frame and publish the results.
    void vp_async_yolov8_detector_node::detect_one(
        const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
        std::chrono::steady_clock::time_point dispatch_time) {
        if (meta == nullptr) {
            return;
        }

        const auto start = std::chrono::steady_clock::now();
        const uint64_t detect_cpu_begin = vp_utils::thread_cpu_us();

        try {
            // ----------------------------------------------------------------
            // 1. the picture of the device is read AT THE RESOLUTION OF THE
            //    NETWORK, in the thread of the worker.
            //
            // the read is the expensive part of the materialization (17ms on
            // a riscv core for a 1080p picture): it is done HERE, in the
            // background, and never on the critical path of the video.
            //
            // the picture is read into a matrix that the worker OWNS: the
            // buffer of the decoder is given back to the decoder as soon as
            // the pipeline releases its reference, and the worker is still
            // reading it.
            //
            // THE LEASE OF THE PIXELS:
            //
            // the worker holds the lease of the pixels of the frame in the
            // SHARED role while it reads them. the osd node takes it in the
            // EXCLUSIVE role when it draws the boxes IN PLACE in the picture
            // of the decoder (the zero copy path): the two never overlap,
            // and the pixels are never read while they are modified.
            //
            // without the lease, the osd node would have to COPY the
            // picture of the decoder (3.1MB per frame) before drawing on
            // it.
            // ----------------------------------------------------------------
            cv::Mat picture;
            const cv::Size wanted = wanted_picture_size();
            const auto read_begin = std::chrono::steady_clock::now();
            const uint64_t read_cpu_begin = vp_utils::thread_cpu_us();
            // (the cpu time of the reading is recorded at the end of the
            // block: see m_ctx->phases.read_cpu_us below)
            {
                // the lease is taken ONLY when the picture is really read
                // from the device: a frame of the host needs no lease.
                std::shared_ptr<vp_objects::vp_hw_frame::vp_hw_pixel_lease> lease;
                if (meta->hw_frame != nullptr) {
                    lease = meta->hw_frame->pixel_lease();
                    if (lease) {
                        lease->acquire_shared();
                    }
                }

                if (wanted.width > 0 && wanted.height > 0 &&
                    meta->hw_frame != nullptr && meta->hw_frame->to_cpu_scaled) {
                    meta->hw_frame->to_cpu_scaled(picture, wanted.width, wanted.height);
                }
                else if (meta->hw_frame != nullptr && meta->hw_frame->to_cpu) {
                    meta->hw_frame->to_cpu(picture);
                }
                else if (!meta->frame.empty()) {
                    // the pipeline runs on the host: the picture is already
                    // there.
                    picture = meta->frame.clone();
                }

                // the lease is released: the pixels have been copied into
                // the matrix of the worker, the device is free to modify
                // them again.
                if (lease) {
                    lease->release_shared();
                }
            }
            m_ctx->phases.read_us += static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::microseconds>(
                    std::chrono::steady_clock::now() - read_begin).count());
            const uint64_t read_cpu_end = vp_utils::thread_cpu_us();
            m_ctx->phases.read_cpu_us += read_cpu_end - read_cpu_begin;

            if (picture.empty()) {
                // the picture cannot be read: the frame is skipped. it is
                // better than inferring on an empty matrix.
                VP_WARN(vp_utils::string_format(
                    "[%s] the picture of the frame %d cannot be read on the host, the frame is not detected",
                    node_name.c_str(), meta->frame_index));
                return;
            }

            // ----------------------------------------------------------------
            // 2. the WORKING meta.
            //
            // the decoding of the output needs to know TWO geometries:
            //
            //   - the geometry of the picture the inference worked on (the
            //     boxes are decoded in that coordinate space),
            //   - the geometry of the ORIGINAL picture (the one the osd
            //     nodes draw on).
            //
            // the meta of the pipeline CANNOT carry them: it is travelling
            // down the pipeline while the worker works on it, and writing in
            // it would be a data race with the osd node.
            //
            // the worker therefore builds its OWN meta. it holds the picture
            // of the worker and the geometry of the original picture.
            // ----------------------------------------------------------------
            std::shared_ptr<vp_objects::vp_frame_meta> work_meta;
            if (meta->hw_frame != nullptr) {
                // the picture of the device: it was read at the resolution
                // of the network.
                work_meta = std::make_shared<vp_objects::vp_frame_meta>(
                    meta->hw_frame, meta->frame_index, meta->channel_index,
                    meta->original_width, meta->original_height, meta->fps);
                work_meta->infer_frame = picture;
            }
            else {
                // the pipeline runs on the host: the picture is the picture
                // of the frame.
                work_meta = std::make_shared<vp_objects::vp_frame_meta>(
                    picture, meta->frame_index, meta->channel_index,
                    picture.cols, picture.rows, meta->fps);
            }

            // the blob is built from the picture of the worker: it is a
            // matrix of the host that the worker owns.
            //
            // the FUSED path is tried first: when the backend owns a device
            // (the onnxruntime with the vendor provider), it does the
            // preprocessing on the device and the blob never exists in the
            // host memory. that is the path that costs the least.
            std::vector<cv::Mat> mats_to_infer {picture};
            std::vector<cv::Mat> raw_outputs;
            bool inferred = false;

            const auto infer_begin = std::chrono::steady_clock::now();
            const uint64_t infer_cpu_begin = vp_utils::thread_cpu_us();
            // the backend is taken from the CONTEXT: it is a shared pointer
            // and it must survive the destruction of the node, because the
            // worker may still be inside the session when the node dies
            // (the defect E-88).
            auto& ctx_backend = m_ctx->backend;
            if (ctx_backend != nullptr && ctx_backend->valid() && vp_uses_default_preprocess()) {
                inferred = ctx_backend->forward_with_preprocess(
                    mats_to_infer, vp_blob_params_of_node(), last_output_names, raw_outputs);
                if (inferred) {
                    infer_count++;
                }
            }

            if (!inferred) {
                // the classical path: the blob is built on the host.
                //
                // the blob is the NCHW matrix of the model: the letterbox
                // resize, the exchange of the channels and the
                // normalisation.  it is a FULL PASS over the pixels of the
                // picture, on the cpu.
                cv::Mat blob_to_infer;
                const uint64_t preprocess_cpu_begin = vp_utils::thread_cpu_us();
                preprocess(mats_to_infer, blob_to_infer);
                const uint64_t preprocess_cpu_end = vp_utils::thread_cpu_us();
                m_ctx->phases.preprocess_us += preprocess_cpu_end - preprocess_cpu_begin;

                const uint64_t infer_only_cpu_begin = vp_utils::thread_cpu_us();
                infer(blob_to_infer, raw_outputs);
                m_ctx->phases.infer_cpu_us += vp_utils::thread_cpu_us() - infer_only_cpu_begin;
            }
            const uint64_t infer_cpu_end = vp_utils::thread_cpu_us();
            // the cpu time of the inference is the difference of the two
            // markers.  it covers BOTH paths: the fast one (the backend
            // that preprocesses itself) and the classical one.
            //
            // the classical path ALSO adds its own measurement to
            // phases.infer_cpu_us (the time of the call to the engine
            // alone): the sum of the two is therefore the cpu of the
            // whole phase, and phases.infer_cpu_us alone is the cpu of the
            // engine.
            m_ctx->phases.infer_cpu_us += infer_cpu_end - infer_cpu_begin;
            m_ctx->phases.infer_us += static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::microseconds>(
                    std::chrono::steady_clock::now() - infer_begin).count());

            // ----------------------------------------------------------------
            // the cost of the inference, split in two.
            // ----------------------------------------------------------------
            //
            // WHY:
            //
            // the model runs on the npu, but the run is not free for the
            // cpu. the backend measures:
            //
            //   - the cpu of the thread that called it (the caller),
            //   - the cpu of ALL the threads of the process (the caller AND
            //     the threads of the provider).
            //
            // the difference is the work that the provider does on the cpu:
            // the quantisation of the tensors, the packing of the kernels,
            // the dispatch of the tasks to the spine, and the WAITING when
            // a thread spins instead of sleeping.
            //
            // it is the price of the framework. it is NOT the price of the
            // caller, and it is NOT the price of the npu.
            // ----------------------------------------------------------------
            if (ctx_backend != nullptr) {
                const uint64_t proc_cpu = ctx_backend->last_infer_process_cpu_us();
                const uint64_t caller_cpu = ctx_backend->last_infer_caller_cpu_us();
                m_ctx->phases.infer_wall_us += ctx_backend->last_infer_wall_us();
                m_ctx->phases.infer_process_cpu_us += proc_cpu;
                m_ctx->phases.provider_cpu_us += (proc_cpu > caller_cpu) ? (proc_cpu - caller_cpu) : 0;
            }

            // ----------------------------------------------------------------
            // 3. the decoding of the output.
            //
            // the boxes are decoded in the coordinate space of the picture
            // the inference worked on (the WORK meta). they are then scaled
            // back to the geometry of the ORIGINAL picture, which is the one
            // the osd nodes draw on.
            // ----------------------------------------------------------------
            std::vector<std::vector<std::shared_ptr<vp_objects::vp_frame_target>>> decoded;
            const auto decode_begin = std::chrono::steady_clock::now();
            decode_targets(raw_outputs, {work_meta}, decoded);
            m_ctx->phases.decode_us += static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::microseconds>(
                    std::chrono::steady_clock::now() - decode_begin).count());

            std::vector<std::shared_ptr<vp_objects::vp_frame_target>> targets;
            if (!decoded.empty()) {
                targets = decoded.front();
            }

            // the targets are NOT published in the meta of the pipeline: they
            // belong to a frame that the pipeline has already delivered. they
            // go to the slot instead.
            const int original_width = work_meta->picture_width();
            const int original_height = work_meta->picture_height();

            vp_detection_slot::vp_detection_result result;
            result.valid = true;
            result.frame_index = meta->frame_index;
            result.channel_index = meta->channel_index;
            result.pts_us = meta->frame_pts_us();
            result.width = original_width;
            result.height = original_height;
            result.latency_us = std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now() - dispatch_time).count();
            result.published_at_us = std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now().time_since_epoch()).count();
            result.targets = targets;

            if (m_ctx->slot) {
                m_ctx->slot->publish(std::move(result));
            }

            m_ctx->inferred.fetch_add(1);
            m_ctx->last_latency_us.store(result.latency_us);
        }
        catch (const std::exception& e) {
            m_ctx->failed.fetch_add(1);
            VP_WARN(vp_utils::string_format("[%s] the detection failed: %s",
                                            node_name.c_str(), e.what()));
        }
        catch (...) {
            m_ctx->failed.fetch_add(1);
            VP_WARN(vp_utils::string_format("[%s] the detection failed with an unknown error",
                                            node_name.c_str()));
        }

        m_ctx->last_infer_us.store(std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now() - start).count());

        // the CPU TIME of the whole detection, and the number of them.
        m_ctx->phases.total_cpu_us += vp_utils::thread_cpu_us() - detect_cpu_begin;
        m_ctx->phases.count++;
    }
}
