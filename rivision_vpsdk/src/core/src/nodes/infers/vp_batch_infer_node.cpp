#include "vp/nodes/infers/vp_batch_infer_node.h"

#include <opencv2/dnn.hpp>
#include <opencv2/imgproc.hpp>

#include <fstream>
#include <mutex>

#include "vp/nodes/infers/vp_yolov8_decode.h"
#include "vp/nodes/vp_onnx_batch.h"
#include "vp/nodes/vp_core_load_monitor.h"
#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

namespace vp_nodes {

    namespace {
        // the labels of the classes, read from the file of the labels.
        std::vector<std::string> vp_read_labels(const std::string& path) {
            std::vector<std::string> labels;
            std::ifstream stream(path);
            if (!stream.good()) {
                return labels;
            }
            std::string line;
            while (std::getline(stream, line)) {
                // the carriage return of the windows files.
                while (!line.empty() && (line.back() == '\r' || line.back() == '\n')) {
                    line.pop_back();
                }
                if (!line.empty()) {
                    labels.push_back(line);
                }
            }
            return labels;
        }
    }

    vp_batch_infer_node::vp_batch_infer_node(const std::string& node_name,
                                             const vp_batch_infer_options& options,
                                             std::shared_ptr<vp_detection_slot> slot):
        vp_node(node_name),
        m_options(options),
        m_slot(std::move(slot)),
        m_gate(options.gate) {

        // ------------------------------------------------------------------
        // the model.
        // ------------------------------------------------------------------
        //
        // the node does NOT create a session: it asks the registry for the
        // model. two nodes that watch the same model_id therefore share the
        // SAME session, the SAME set of tcm blocks and the SAME caller
        // thread count.
        //
        // the registry is also the place where the cores of the npu are
        // allocated: the application never writes a core mask.
        vp_model_spec spec;
        spec.model_id = m_options.model_id;

        // ------------------------------------------------------------------
        // the resolution of the model file.
        // ------------------------------------------------------------------
        //
        // the npu provider of the vendor does NOT support a dynamic batch:
        // the batch of the session is PINNED by the first run. the batch is
        // therefore a property of the MODEL FILE, and the file that is
        // loaded must declare the batch that the node wants.
        //
        // THE APPLICATION DOES NOT HAVE TO KNOW IT:
        //
        //   the node looks for the file that declares the batch, in this
        //   order:
        //
        //     1. the file itself, when it declares the batch: the usual
        //        case, the deployment prepared the models.
        //     2. the file with the "_b<B>" suffix: the conversion of the
        //        deployment (see vp_onnx_batch.h). it is the name of the
        //        convention of the folder of the models.
        //     3. the original file, when it declares a batch of ONE: the
        //        node then PADS the batch, the images of the cameras that
        //        are missing are duplicated.
        //
        // in the three cases the node works: the developer does not have
        // to convert anything by hand, and he does not have to know in
        // which file the batch is.
        //
        // ------------------------------------------------------------------
        // THE AUTO SELECTION OF THE BATCH (P1.7).
        // ------------------------------------------------------------------
        //
        // when the option auto_batch is set, the node CHOOSES the batch by
        // itself: the smallest batch of the set that covers the number of
        // the cameras.
        //
        // WHY IT MATTERS (the principle):
        //
        // the padding of the batch is a pure WASTE of the computation of the
        // npu:
        //
        //     the waste = (B - N_real) / B
        //
        // the effective utilisation of the npu is
        //
        //     U_eff = U(B) * (N_real / B)
        //
        //     U(B)  = (B * t_s / 8) / (B * t_s / 8 + c)
        //
        // where c is the fixed cost of a submission (the quantisation and
        // the packing of the tensors) and t_s is the parallel part.
        //
        // the two factors pull in OPPOSITE directions:
        //
        //   - U(B) grows with B (the fixed cost is amortised over more
        //     pictures),
        //   - N_real / B shrinks with B (the padding is pure waste).
        //
        // the product is MAXIMIZED when B is as close to N_real as
        // possible: the deployment prepares several batches, and the runtime
        // picks the one that fits the number of the cameras that are
        // actually running.
        //
        // it is the reason the deployment prepares "_b1", "_b2", "_b4" and
        // "_b8": a product that runs 3 cameras must not pay for a batch of
        // 8.
        int resolved_batch = m_options.batch_size;
        std::string resolved_path = m_options.model_path;

        if (m_options.auto_batch && m_options.camera_count > 0) {
            const auto selected = vp_select_auto_batch(m_options.model_path,
                                                        m_options.camera_count);
            if (selected.found()) {
                resolved_batch = selected.batch;
                resolved_path = selected.path;
                VP_INFO(vp_utils::string_format(
                    "[%s] the model '%s' is loaded with the batch %d ('%s'): "
                    "it is the smallest batch that covers the %d camera(s) that "
                    "watch it (the padding of a bigger batch is a waste of the "
                    "npu)",
                    node_name.c_str(), m_options.model_id.c_str(),
                    resolved_batch, resolved_path.c_str(),
                    m_options.camera_count));
            }
            else {
                VP_WARN(vp_utils::string_format(
                    "[%s] no batched model was found for the %d camera(s) that "
                    "watch '%s': the batch %d is used and it is padded "
                    "(the deployment must convert the model, see the scripts/"
                    "mkbatch.py)",
                    node_name.c_str(), m_options.camera_count,
                    m_options.model_id.c_str(), resolved_batch));
            }
        }

        const std::string wanted_path =
            vp_batched_model_path(resolved_path, resolved_batch);
        if (resolved_batch > 1 &&
            !vp_onnx_declares_batch(resolved_path, resolved_batch) &&
            vp_onnx_declares_batch(wanted_path, resolved_batch)) {
            // the file with the suffix exists and declares the batch: it is
            // the one that must be loaded.
            resolved_path = wanted_path;
            VP_INFO(vp_utils::string_format(
                "[%s] the model '%s' is loaded with the batch %d ('%s')",
                node_name.c_str(), m_options.model_id.c_str(),
                resolved_batch, wanted_path.c_str()));
        }
        spec.model_path = resolved_path;
        spec.model_config_path = m_options.model_config_path;
        spec.labels_path = m_options.labels_path;
        spec.input_width = m_options.input_width;
        spec.input_height = m_options.input_height;
        spec.camera_count = m_options.camera_count;
        spec.batch_size = resolved_batch;
        spec.max_cores = m_options.max_cores;
        // ------------------------------------------------------------------
        // the PRIORITY of the cameras.
        // ------------------------------------------------------------------
        //
        // it is the policy of the deployment: the cameras that are declared
        // are served before the others when the batch is not full.
        spec.channel_priority = m_options.channel_priority;
        spec.model_priority = m_options.model_priority;
        spec.backend_type = m_options.backend_type;
        spec.backend_config = m_options.backend_config;
        spec.scale = m_options.scale;
        spec.mean = m_options.mean;
        spec.std = m_options.std;
        spec.swap_rb = m_options.swap_rb;

        m_handle = vp_model_registry::instance().acquire(spec);

        if (!m_options.labels_path.empty()) {
            m_labels = vp_read_labels(m_options.labels_path);
            VP_INFO(vp_utils::string_format(
                "[%s] the labels of the model are loaded: %d name(s) from '%s'",
                node_name.c_str(), static_cast<int>(m_labels.size()),
                m_options.labels_path.c_str()));
        }

        if (m_handle == nullptr) {
            VP_WARN(vp_utils::string_format(
                "[%s] the model '%s' is not usable, the detection is skipped",
                node_name.c_str(), m_options.model_id.c_str()));
        }

        // ------------------------------------------------------------------
        // the batch of the model.
        // ------------------------------------------------------------------
        //
        // the npu provider of the vendor does NOT support a dynamic batch:
        // the batch of the session is pinned by the first run. the batch of
        // the node is therefore the batch of the MODEL FILE, and the node
        // PADS the batch when the cameras do not fill it.
        //
        // a mismatch between the batch of the node and the batch of the
        // model is a configuration error: it is reported here, at the
        // startup, instead of failing in the middle of the stream.
        if (m_handle != nullptr) {
            const int model_batch = m_handle->batch_size();
            if (model_batch != resolved_batch) {
                VP_WARN(vp_utils::string_format(
                    "[%s] the batch of the node is %d but the model '%s' declares %d: "
                    "the model must be converted with the right batch (see vp_onnx_batch.h)",
                    node_name.c_str(), resolved_batch,
                    m_options.model_id.c_str(), model_batch));
            }
        }

        // ------------------------------------------------------------------
        // the MINIMUM number of frames that the merge accepts.
        // ------------------------------------------------------------------
        //
        // AUTO (-1) is resolved HERE, once: the number of cameras that
        // watch the model, clamped to the batch of the model.
        //
        // WHY IT IS RESOLVED ONCE AND NOT ON EVERY MERGE:
        //
        // the number of cameras is a property of the MODEL, and the
        // registry knows it (it is the weight that the scheduler uses to
        // give the model its share of the npu). a merge that recomputed it
        // on every cycle would be a merge that changes its behaviour in
        // the middle of the stream.
        {
            const int model_batch = (m_handle != nullptr)
                ? m_handle->batch_size() : m_options.batch_size;
            if (m_options.min_batch_frames < 0) {
                m_min_batch_frames = std::min(std::max(1, m_options.camera_count),
                                              std::max(1, model_batch));
            }
            else {
                m_min_batch_frames = std::min(m_options.min_batch_frames,
                                              std::max(1, model_batch));
            }
            VP_INFO(vp_utils::string_format(
                "[%s] the merge waits for %d frame(s) at most (the batch of the "
                "model is %d, %d camera(s) watch it)",
                node_name.c_str(), m_min_batch_frames,
                std::max(1, model_batch), m_options.camera_count));
        }

        // the two stages of the worker are started HERE: a frame that
        // arrives right after the construction of the node must find them
        // waiting for it.
        //
        // THEY ARE STARTED BY start_threads(), NOT BY THE CONSTRUCTOR:
        // the node is built by make_shared, and the weak reference that
        // shared_from_this() reads is set AFTER the constructor returns.
        // a thread started here would read that reference while
        // make_shared writes it (a data race, and a bad_weak_ptr).
        this->initialized();
    }

    // start the threads of the node: it MUST be called once the
    // shared_ptr of the node exists (see the constructor).
    void vp_batch_infer_node::start_threads() {
        bool expected = false;
        if (!m_threads_started.compare_exchange_strong(expected, true)) {
            return;
        }
        m_worker = std::thread(&vp_batch_infer_node::worker_loop, this);
        m_merger = std::thread(&vp_batch_infer_node::merge_loop, this);
        m_decoder = std::thread(&vp_batch_infer_node::decode_loop, this);
    }
    vp_batch_infer_node::~vp_batch_infer_node() {
        // the worker is stopped BEFORE the threads of the node: it must not
        // be working on a frame while the resources of the node are
        // destroyed.
        m_stop.store(true);
        // the threads that wait for a batch must be woken up: they check the
        // flag m_stop, but they sleep on a condition variable.
        m_ready_cv.notify_all();
        m_done_cv.notify_all();
        // the GATE is stopped too: the worker may be waiting for it, and
        // that wait is unbounded. without this, a gate that is closed by a
        // borrower that never gives the cores back would block the join
        // below FOREVER, and the process could not exit.
        //
        // it is the defect F12 of the test matrix.
        if (m_gate != nullptr) {
            m_gate->stop();
        }
        if (m_handle != nullptr) {
            // the handle is NOT shut down here: it may be SHARED with the
            // nodes of the OTHER pipelines that watch the same model, and
            // the shutdown of a shared handle makes it dead for everybody.
            //
            // the handle is released at the END of the destructor, when the
            // workers are joined (see below).
        }
        // ----------------------------------------------------------------
        // THE JOIN OF THE WORKER IS BOUNDED (the defect E-88).
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the worker can be INSIDE the inference when the node is
        // destroyed, and the inference is a call into the VENDOR runtime
        // of the npu (libspacemit_ep.so).  that runtime can block FOR
        // EVER: the capture of the board 168 (2026-12-01) shows the
        // worker of a camera stopped in
        //
        //   detect_one -> infer -> forward_io_bound -> RunWithBinding
        //     -> SpineGraphExecutor::Predict -> SpineThreadPool::enqueueInternal
        //
        // while a thread of the vendor was SPINNING in
        // spine_tcm_runtime_mem_try_wait() (a sched_yield loop that waits
        // for a tcm buffer that never comes).  the main thread was then
        // blocked for ever in the join, and the process NEVER EXITED.
        //
        // the join is therefore NOT unbounded: the worker is given a
        // DEADLINE, and when the deadline is passed the thread is
        // DETACHED instead of joined.
        //
        // the worker holds a shared pointer to the node (it is taken in
        // the worker itself), so the node is NOT freed under its feet: it
        // is freed when the worker finally lets go of it.
        // ----------------------------------------------------------------
        if (m_worker.joinable()) {
            // ----------------------------------------------------------------
            // THE DESTRUCTOR MAY RUN ON THE WORKER ITSELF (the defect F-35).
            // ----------------------------------------------------------------
            //
            // the worker holds a shared pointer to the node (the keep_alive
            // that is taken in worker_loop), so that the node is NOT freed
            // under the feet of the worker.  the consequence is that the
            // LAST reference to the node can be the one of the worker: when
            // the worker leaves its loop and lets go of that reference, the
            // node is DESTROYED ON THE WORKER THREAD.
            //
            // the destructor then joins the thread that is running it: the
            // join of the calling thread FAILS with
            //
            //   terminate called after throwing an instance of 'std::system_error'
            //     what():  Resource deadlock avoided
            //
            // (EDEADLK).  the process dies at the teardown, and the report
            // of the pipeline is lost.
            //
            // it was observed on the board (the teardown of a pipeline whose
            // detector was released without stopping its worker).
            //
            // the check below is therefore MANDATORY: the thread is
            // detached when the destructor runs on it (the thread is ending
            // anyway, and the memory of the node is freed by the thread
            // itself when it returns).
            //
            // IT COSTS NOTHING: the comparison of two thread ids is a
            // handful of nanoseconds, and it is done ONCE, at the teardown.
            // ----------------------------------------------------------------
            if (m_worker.get_id() == std::this_thread::get_id()) {
                VP_WARN(vp_utils::string_format(
                    "[%s] the detector is destroyed by its own worker: the "
                    "thread is DETACHED instead of joined (the join of the "
                    "calling thread would fail with EDEADLK).",
                    node_name.c_str()));
                m_worker.detach();
            }
            else if (wait_for_worker_exit(k_worker_deadline_ms)) {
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
                    node_name.c_str(), k_worker_deadline_ms));
                m_worker.detach();
            }
        }
        // the merger and the decoder are joined the same way: they can run
        // the destructor on their own thread too (the defect F-35).
        if (m_merger.joinable()) {
            if (m_merger.get_id() == std::this_thread::get_id()) {
                m_merger.detach();
            }
            else {
                m_merger.join();
            }
        }
        if (m_decoder.joinable()) {
            if (m_decoder.get_id() == std::this_thread::get_id()) {
                m_decoder.detach();
            }
            else {
                m_decoder.join();
            }
        }

        // the model is RELEASED here: the node is the owner of its use of
        // the model.
        //
        // the release is done by the node and NOT by the handle: the handle
        // is shared with the other nodes that watch the same model, and its
        // destructor cannot call the registry (the registry holds a handle
        // of its own: the destruction would be circular).
        //
        // THE HANDLE IS SHUT DOWN ONLY IF THIS NODE WAS THE LAST USER OF
        // IT:
        //
        // the handle of a model is SHARED between the nodes that watch it
        // (the registry gives ONE session to N cameras), and the shutdown
        // of the handle makes it DEAD FOR EVERYBODY (the frames are
        // dropped and the worker of every user wakes up with nothing to
        // do).
        //
        // it was a REAL defect (measured on the board):
        //
        //   - pipeline A and pipeline B watch the SAME model,
        //   - A is stopped,
        //   - B is DEAD: it publishes NOTHING any more, and no error is
        //     reported anywhere.
        //
        // the registry counts the users, and only the last one shuts the
        // handle down and gives the cores of the npu back.
        // ----------------------------------------------------------------
        // THE QUIESCENCE OF THE SESSION (the defect F-32).
        // ----------------------------------------------------------------
        //
        // the session is QUIESCED before it is released: the run of the
        // onnxruntime on a device is NOT synchronous (the provider of the
        // npu enqueues the graph on its own threads and returns), and the
        // kernel of the npu can still be EXECUTING when the session is
        // destroyed.
        //
        // the destruction of the session frees the blocks of the memory of
        // the npu (the tcm) that the kernel is writing into: the kernel
        // then writes into memory that belongs to somebody else, and the
        // process dies with a SIGSEGV inside the vendor library.
        //
        // it was measured on the board (the teardown of a pipeline whose
        // detector was released while the npu was still working):
        //
        //   Program terminated with signal SIGSEGV
        //   #0  mlir::speir::spekernel::ime2::spe_pack<...>
        //       from libspacemit_ep.so.2.0.2
        //
        // the worker of the detector has ALREADY LEFT its loop at this
        // point (it was joined just above): the kernel that is still
        // running belongs to the PROVIDER, not to the worker, and only the
        // provider can be waited for.
        //
        // the quiescence is done by the LAST user of the model only: the
        // handle is shared, and the session must not be touched while
        // another pipeline still uses it.
        if (!m_options.model_id.empty()) {
            vp_model_registry::instance().release_user(m_options.model_id);
        }
        m_handle.reset();

        deinitialized();
    }

    // the frame is pushed in the queue of the model and the video path goes
    // on IMMEDIATELY.
    //
    // the node does not block the pipeline: the inference of the frame
    // happens later, in the worker, together with the frames of the other
    // cameras.
    std::shared_ptr<vp_objects::vp_meta> vp_batch_infer_node::handle_frame_meta(
            std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        if (meta == nullptr) {
            return nullptr;
        }
        if (m_handle == nullptr) {
            // the model is not usable: the frame goes through without any
            // target.
            return meta;
        }

        // ------------------------------------------------------------------
        // the ACCOUNT of the INPUT (the gap G-13).
        // ------------------------------------------------------------------
        //
        // the number of the frames that ARRIVE at the detector, per camera.
        // it is the first term of the account: a camera that does not even
        // reach the detector cannot be inferred, and the reason is UPSTREAM
        // of the merge (the decoder, the gate of the cores, the freeze).
        {
            std::lock_guard<std::mutex> guard(m_per_channel_mutex);
            m_arrived_by_channel[meta->channel_index] += 1;
        }

        // ------------------------------------------------------------------
        // the GATE of the cores.
        // ------------------------------------------------------------------
        //
        // when the cores are borrowed and the option freeze_queue_on_gate
        // is set, the frame is kept aside instead of being pushed in the
        // queue of the model: the queue keeps the frame that was waiting
        // before the borrow, and it is used again when the gate opens.
        //
        // the default (false) is the opposite: the frame is pushed, the
        // queue rolls, and the OLDEST frames are dropped when it is full.
        // the node then works on the FRESHEST frames when the gate opens.
        if (m_options.freeze_queue_on_gate &&
            m_gate != nullptr && !m_gate->can_run()) {
            std::lock_guard<std::mutex> guard(m_frozen_mutex);
            // the buffer is bounded: it must not grow without limit.
            if (m_frozen_frames.size() >= 32) {
                m_frozen_frames.erase(m_frozen_frames.begin());
                m_dropped.fetch_add(1);
            }
            m_frozen_frames.push_back(meta);
            return meta;
        }

        // ------------------------------------------------------------------
        // the ADMISSION CONTROL of the detection.
        // ------------------------------------------------------------------
        //
        // the npu of the k3 does a batch of five pictures in 60ms, that is
        // 83 pictures per second. five cameras of 30 fps are 150 pictures
        // per second: the node would ask for twice what the npu can do.
        //
        // WHAT THE NODE DOES WITH THE SURPLUS:
        //
        // the surplus frames are pushed in the queue of the model, and the
        // queue is bounded and SHALLOW: when it is full, the OLDEST frame
        // is dropped. the node then works on the FRESHEST frames, and the
        // DECODER of the board does not drop its access units (the
        // backpressure), because the pictures it publishes are consumed.
        //
        // WHY THE ADAPTIVE GATE IS THE RIGHT ONE:
        //
        // the decision is taken from the PRESSURE of the queue: a frame is
        // dropped ONLY when the queue already holds enough frames to fill
        // the next batch. that is exactly the condition under which the
        // frame cannot change anything: the npu is going to run on the
        // frames that are ALREADY queued, and this frame would only be one
        // more frame of the backlog.
        //
        // it follows the npu AUTOMATICALLY: when the npu is fast, the queue
        // is empty and NOTHING is dropped; when the npu is slow, the queue
        // fills up and the surplus is dropped. no constant has to be
        // guessed, and there is no artificial ceiling on the detection.
        //
        // WHY IT IS CHECKED HERE, in the handler of the frames, and BEFORE
        // the picture is read from the device: a frame that is not detected
        // must not pay the price of the copy of the picture.
        //
        // the ADAPTIVE gate pushes the frame ITSELF (the decision of the
        // pressure is taken atomically with the push, see
        // vp_model_handle::push_frame_if_admitted): the flag tells the rest
        // of the handler that the frame is already in the queue.
        bool frame_is_pushed = false;
        if (m_options.infer_interval_ms >= 0) {
            const int mode = m_options.infer_interval_ms;
            if (mode == 0) {
                // ------------------------------------------------------------------
                // the ADAPTIVE gate: the pressure of the queue.
                // ------------------------------------------------------------------
                //
                // the frame is dropped only when the queue of the model is
                // already deep enough: the npu has enough work to do, and
                // this frame would only make the backlog older.
                //
                // the threshold is the batch of the model: the queue must
                // be able to hold a full batch, so that the merge NEVER
                // waits for the npu to be idle. when the queue is shorter
                // than a batch, the frame is ALWAYS accepted: the npu is
                // starving, and the frame is what it needs.
                //
                // the decision is taken ATOMICALLY with the push, and it is
                // FAIR: the frame is dropped only if the camera of the frame
                // is ALREADY represented in the queue. a camera that has no
                // frame waiting ALWAYS gets in, so that the merge can give
                // it a slot.
                //
                // WHY THE FAIRNESS MATTERS:
                //
                // the cameras push their frames in a ROUND ROBIN. the pressure
                // ALONE starves the cameras with the high numbers: they
                // always arrive when the queue is full, and they are always
                // the ones that are dropped. with 8 cameras and a batch of 5,
                // the cameras 5, 6 and 7 would NEVER be inferred: their boxes
                // would jump and their class names would disappear.
                if (m_handle != nullptr &&
                    !m_handle->push_frame_if_admitted(meta)) {
                    count_drop(meta->channel_index);
                    return meta;
                }
                frame_is_pushed = true;
            }
            else {
                // ------------------------------------------------------------------
                // the FIXED PERIOD, per camera.
                // ------------------------------------------------------------------
                //
                // it is kept for the deployments that need a fixed detection
                // rate. the cameras are INDEPENDENT: the limit of one of
                // them must not slow the others down, so the time of the
                // last detection is kept per channel.
                //
                // THE PER CHANNEL OVERRIDE:
                //
                // the uniform "mode" applies to every camera, and the map
                // of the options OVERRIDES it for the cameras that are
                // declared. it is what makes the ASYMMETRIC deployment
                // possible: one camera at the full rate (its interval is 0,
                // or a small one) and the others at a lower rate (a big
                // interval).
                //
                // the override is honoured ONLY in this branch (the fixed
                // period): in the adaptive mode the gate follows the npu,
                // and a per channel wall clock would be a second and
                // arbitrary ceiling.
                const auto now = std::chrono::steady_clock::now();
                const int channel = meta->channel_index;
                // the interval of THIS camera.
                int interval = mode;
                {
                    std::lock_guard<std::mutex> guard(m_infer_time_mutex);
                    const auto override_it = m_options.per_channel_infer_interval_ms.find(channel);
                    if (override_it != m_options.per_channel_infer_interval_ms.end()) {
                        interval = override_it->second;
                    }
                }
                if (interval < 0) {
                    // NO LIMIT for this camera: every frame is pushed, and
                    // the queue drops the oldest frames when it is full.
                    // the interval of the camera is not updated: it does
                    // not matter, the camera is never rate limited.
                }
                else {
                    std::lock_guard<std::mutex> guard(m_infer_time_mutex);
                    auto it = m_last_infer_time.find(channel);
                    if (it != m_last_infer_time.end()) {
                        const int64_t elapsed = std::chrono::duration_cast<std::chrono::milliseconds>(
                            now - it->second).count();
                        if (elapsed < interval) {
                            // too early: the frame is NOT pushed in the queue of
                            // the model. the results of the last detection stay
                            // in the slot.
                            count_drop(channel);
                            return meta;
                        }
                    }
                    m_last_infer_time[channel] = now;
                }
            }
        }

        // the timestamp of the arrival: it is the reference of the latency
        // of the batch.
        const int64_t now = std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now().time_since_epoch()).count();
        int64_t previous = m_batch_start_us.load();
        while (previous == 0 || now < previous) {
            if (m_batch_start_us.compare_exchange_weak(previous, now)) {
                break;
            }
        }

        // the frame is pushed in the queue of the model, UNLESS the adaptive
        // gate already did it (the gate takes the decision of the pressure
        // atomically with the push).
        if (!frame_is_pushed) {
            m_handle->push_frame(meta);
        }

        // the frame goes on down the pipeline: it is NOT published with the
        // targets of the detection, they are not known yet.
        return meta;
    }

    // ------------------------------------------------------------------
    // the FROZEN frames.
    // ------------------------------------------------------------------
    //
    // when the option freeze_queue_on_gate is set, the frames that arrive
    // while the cores are borrowed are kept aside instead of being pushed
    // in the queue of the model. they are pushed back when the gate opens
    // again.
    //
    // it is the mode of the requirement "the yolo stops until the vlm is
    // done, then it uses the data it had before the stop": the frame that
    // was waiting before the borrow is NOT lost.
    void vp_batch_infer_node::replay_frozen_frames() {
        if (m_frozen_frames.empty()) {
            return;
        }
        std::vector<std::shared_ptr<vp_objects::vp_frame_meta>> frames;
        {
            std::lock_guard<std::mutex> guard(m_frozen_mutex);
            if (m_frozen_frames.empty()) {
                return;
            }
            frames.swap(m_frozen_frames);
        }
        for (auto& frame : frames) {
            if (frame != nullptr && m_handle != nullptr) {
                m_handle->push_frame(frame);
            }
        }
    }

    // ------------------------------------------------------------------
    // the stage of the MERGE.
    // ------------------------------------------------------------------
    //
    // it takes the frames of the cameras and groups them into batches.
    //
    // it does NOT run the inference: the batch is handed over to the
    // worker, that infers it while this thread prepares the next one.
    void vp_batch_infer_node::merge_loop() {
        vp_utils::set_thread_name(node_name + "_merge");

        while (!m_stop.load()) {
            if (m_handle == nullptr) {
                break;
            }

            // ----------------------------------------------------------------
            // the GATE of the cores.
            // ----------------------------------------------------------------
            //
            // the cores are borrowed by a model that runs from time to time
            // (a vlm). the node must stop taking the frames of the cameras
            // while the borrow lasts: the frames would pile up in the queue
            // of the model, and the queue is bounded (the oldest ones are
            // dropped).
            //
            // the wait is on the condition variable of the gate: it does
            // NOT consume any cpu.
            //
            // it is done HERE, in the merge thread, and not in the worker:
            // the merge is the stage that TAKES the frames, it is the one
            // that must not drain the queue.
            if (m_gate != nullptr && !m_gate->can_run()) {
                m_gate->wait_open();
                // the gate is open again: the frames that were frozen
                // during the borrow are pushed back in the queue of the
                // model.
                replay_frozen_frames();
                continue;
            }

            // the batch is taken from the queue of the model: it waits for
            // the cameras to fill it, or for the timeout.
            //
            // THE MINIMUM NUMBER OF FRAMES:
            //
            // the merge stops waiting as soon as it has the number of
            // frames that the caller declared. it is the difference
            // between a npu that waits for the last frames of its batch
            // and a npu that never waits.
            const auto merge_begin = std::chrono::steady_clock::now();
            auto batch = m_handle->take_batch(m_options.merge_timeout_ms,
                                               m_min_batch_frames);
            const int64_t merge_us = std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now() - merge_begin).count();
            m_merge_us.store(merge_us);            if (batch.empty()) {
                // ----------------------------------------------------------------
                // THE MUTATION X2 (TEST ONLY): THE IDLE MODEL KEEPS ITS
                // CORES.
                // ----------------------------------------------------------------
                //
                // this is the violation of the constraint 2-2 of the user
                // ("a model must not hold the cores of the npu when it is
                // NOT running an inference"): the session of the model KEEPS
                // running on the cores of the npu even though the model does
                // not submit any frame at all.
                //
                // the real code does NOTHING here: the model has no work,
                // it does not touch the npu, and its cores are free for the
                // other models.
                //
                // the mutation runs a DUMMY inference, so that the cores of
                // the mask of the model are really burned.  the S6-1-a and
                // S6-1-d assertions must then FAIL.
                if (vp_batch_infer_node::idle_mutation_enabled() &&
                    m_handle != nullptr && m_handle->valid()) {
                    // a dummy picture of the size of the input of the model.
                    std::vector<cv::Mat> dummies(
                        static_cast<size_t>(m_handle->batch_size()),
                        cv::Mat(m_options.input_height, m_options.input_width,
                                CV_8UC3, cv::Scalar(0, 0, 0)));
                    vp_utils::vp_blob_normalization normalization;
                    normalization.scale = m_options.scale;
                    normalization.mean = m_options.mean;
                    normalization.std = m_options.std;
                    normalization.swap_rb = m_options.swap_rb;
                    cv::Mat dummy_blob;
                    cv::Mat dummy_buffer;
                    if (m_blob_builder.build(dummies, m_options.input_width,
                                             m_options.input_height, normalization,
                                             dummy_blob, dummy_buffer)) {
                        std::vector<std::string> names;
                        std::vector<cv::Mat> outputs;
                        vp_ep_scheduler::instance().note_submit_begin(m_options.model_id);
                        m_handle->backend()->forward(dummy_blob, names, outputs);
                        vp_ep_scheduler::instance().note_submit_end(m_options.model_id);
                        m_blob_builder.give_back(dummy_buffer);
                    }
                }
                continue;
            }

            // ----------------------------------------------------------------
            // the pictures and the blob are built HERE.
            // ----------------------------------------------------------------
            //
            // this is the WORK OF THE HOST: the reading of the pictures and
            // the conversion of the host (the blob) take about 8 ms for a
            // batch of five.
            //
            // they are done in the MERGE thread, and not in the inference
            // thread: the npu must work WHILE the host prepares the next
            // batch. if they were done in the inference thread, the cycle
            // of the pipeline would be 8 + 49 = 57 ms instead of 49 ms.
            vp_ready_batch ready;
            const auto blob_begin = std::chrono::steady_clock::now();
            // the batch is MOVED into build_blob: the strong references of
            // the metas (and therefore the dma buffers of the decoder) die
            // as soon as the pixels have been read on the host.  the merge
            // thread must NOT hold them while it waits for the worker: the
            // wait lasts for the WHOLE inference (about 84 ms for a batch
            // of five), and the output pool of the decoder is small: the
            // five pinned buffers made the decoder refuse the access units
            // (the backpressure) and the node had to resynchronise on the
            // next key frame, which cost a whole gop of pictures.
            if (!build_blob(std::move(batch), ready.blob, ready.blob_buffer,
                            ready.real_frames)) {
                continue;
            }
            m_blob_us.store(std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now() - blob_begin).count());

            // the batch is published for the worker.
            {
                std::unique_lock<std::mutex> lock(m_ready_mutex);
                // the queue holds ONE batch: the merge does not run ahead,
                // the frames of the cameras are the limit.
                //
                // the depth was measured again after the ZeroCopy fix: with
                // the blocking lease of InPlace gone, a depth of two gives
                // 13461 pictures in 180 s against about 76 per second for a
                // depth of one -- NO measurable gain.  the 4.8x that an
                // earlier run showed came from the interaction with the OSD,
                // and not from the depth itself.
                if (m_ready.size() >= 1) {
                    m_ready_cv.wait(lock, [this]() {
                        return m_stop.load() || m_ready.size() < 1;
                    });
                }
                if (m_stop.load()) {
                    break;
                }
                m_ready.push_back(std::move(ready));
            }
            m_ready_cv.notify_one();
        }
    }

    // ------------------------------------------------------------------
    // the stage of the INFERENCE.
    // ------------------------------------------------------------------
    //
    // it takes the batches that the merge has prepared and runs ONE
    // inference for each of them.
    //
    // it is the ONLY thread that touches the session of the npu: the
    // session is not thread safe.
    void vp_batch_infer_node::worker_loop() {
        vp_utils::set_thread_name(node_name + "_batch");

        // ----------------------------------------------------------------
        // THE NODE IS KEPT ALIVE BY THE WORKER (the defect E-88).
        // ----------------------------------------------------------------
        //
        // the worker can be stuck FOR EVER inside the inference, in the
        // vendor runtime of the npu.  when that happens the destructor
        // detaches the thread instead of joining it, and the node must
        // NOT be freed under the feet of the worker: the worker holds a
        // shared pointer to the node.
        //
        // THE TIMING OF shared_from_this():
        //
        // the worker is started by the constructor, and a node is built
        // by make_shared: the weak reference of the node is set by
        // make_shared AFTER the constructor has returned.  shared_from_this
        // therefore THROWS (bad_weak_ptr) when the worker is faster than
        // make_shared: the worker RETRIES, and the window is a few
        // microseconds.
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

        while (!m_stop.load()) {
            if (m_handle == nullptr) {
                break;
            }

            // ----------------------------------------------------------------
            // the GATE of the cores.
            // ----------------------------------------------------------------
            //
            // THE CHECK MUST BE HERE, right before the call to the session:
            // it is the only place where the work reaches the npu.
            //
            // a batch that was prepared before the borrow is still here (in
            // m_ready): it is NOT run while the gate is closed, it waits.
            //
            // the wait is on the condition variable of the gate: a caller
            // of the vendor provider that waits on the SESSION SPINS, and
            // the spinning burns a whole core of the host (the caller does
            // voluntary_ctxt_switches = 0).
            if (m_gate != nullptr && !m_gate->can_run()) {
                m_gate_waits.fetch_add(1);
                m_gate->wait_open();
                continue;
            }

            // the next batch is taken.
            vp_ready_batch ready;
            {
                std::unique_lock<std::mutex> lock(m_ready_mutex);
                m_ready_cv.wait(lock, [this]() {
                    return m_stop.load() || !m_ready.empty();
                });
                if (m_stop.load() && m_ready.empty()) {
                    break;
                }
                ready = std::move(m_ready.front());
                m_ready.pop_front();
            }
            m_ready_cv.notify_one();

            if (ready.real_frames.empty() || ready.blob.empty()) {
                continue;
            }

            // ----------------------------------------------------------------
            // the gate is checked ONE MORE TIME, after the batch was taken.
            // ----------------------------------------------------------------
            //
            // the borrow may have started while the worker was waiting for
            // the batch. the batch must not be run in that case.
            //
            // the batch is put back in the queue: it is not lost, it is run
            // when the gate opens again.
            if (m_gate != nullptr && !m_gate->can_run()) {
                std::unique_lock<std::mutex> lock(m_ready_mutex);
                m_ready.push_front(std::move(ready));
                m_ready_cv.notify_one();
                m_gate_waits.fetch_add(1);
                m_gate->wait_open();
                continue;
            }

            // ----------------------------------------------------------------
            // the REGISTRATION of the submission.
            // ----------------------------------------------------------------
            //
            // it is ATOMIC with the check of the gate: a detector that
            // checked the gate and was preempted before the registration
            // would let the borrower start its run on cores that are about
            // to be used.
            //
            // when the registration fails, the gate was closed in between:
            // the batch is put back and the worker waits.
            const bool tracked = (m_gate != nullptr);
            if (tracked && !m_gate->try_begin_submit()) {
                std::unique_lock<std::mutex> lock(m_ready_mutex);
                m_ready.push_front(std::move(ready));
                m_ready_cv.notify_one();
                m_gate_waits.fetch_add(1);
                m_gate->wait_open();
                continue;
            }

            try {
                infer_batch(ready);
            }
            catch (const std::exception& e) {
                VP_WARN(vp_utils::string_format("[%s] the batch failed: %s",
                                                node_name.c_str(), e.what()));
            }
            catch (...) {
                VP_WARN(vp_utils::string_format("[%s] the batch failed with an unknown error",
                                                node_name.c_str()));
            }

            if (tracked) {
                m_gate->note_submit_end();
            }
        }

        // ----------------------------------------------------------------
        // THE WORKER IS EXITING (the defect E-88).
        // ----------------------------------------------------------------
        //
        // the flag is raised and the condition variable is woken up, so
        // that the destructor of the node knows that the join will NOT
        // block.
        //
        // the flag is raised BEFORE the destructor waits for it: the
        // worker can exit on its own, at any moment.
        // ----------------------------------------------------------------
        {
            std::lock_guard<std::mutex> guard(m_worker_exit_mutex);
            m_worker_exited = true;
        }
        m_worker_exit_cv.notify_all();
    }

    // wait for the worker to exit, at most "deadline_ms" milliseconds.
    //
    // the wait is done on a condition variable and NOT on a join: a join
    // cannot be given a deadline, and the whole point of this function is
    // to leave the join behind.
    bool vp_batch_infer_node::wait_for_worker_exit(int deadline_ms) {
        // the flag is NOT reset here: the worker may have exited BEFORE
        // this call (it is a race: the destructor is called while the
        // worker is leaving its loop).  resetting it would lose the
        // signal, and the wait would always time out.
        std::unique_lock<std::mutex> lock(m_worker_exit_mutex);
        return m_worker_exit_cv.wait_for(
            lock, std::chrono::milliseconds(deadline_ms),
            [this] { return m_worker_exited; });
    }

    // read the picture of a frame at the resolution of the network.
    //
    // the picture of a device is read DIRECTLY at the resolution of the
    // network: the copy of a full hd picture (6MB, about 25ms on a riscv
    // core) is avoided.
    bool vp_batch_infer_node::read_picture(
            const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
            cv::Mat& picture) {
        if (meta == nullptr) {
            return false;
        }

        // the lease of the pixels: the worker holds it in the SHARED role
        // while it reads them, the osd node takes it in the EXCLUSIVE role
        // when it draws on the picture of the decoder.
        std::shared_ptr<vp_objects::vp_hw_frame::vp_hw_pixel_lease> lease;
        if (meta->hw_frame != nullptr) {
            lease = meta->hw_frame->pixel_lease();
            if (lease) {
                lease->acquire_shared();
            }
        }

        bool ok = false;
        if (m_options.input_width > 0 && m_options.input_height > 0 &&
            meta->hw_frame != nullptr && meta->hw_frame->to_cpu_scaled) {
            ok = meta->hw_frame->to_cpu_scaled(picture,
                                               m_options.input_width,
                                               m_options.input_height);
        }
        else if (meta->hw_frame != nullptr && meta->hw_frame->to_cpu) {
            ok = meta->hw_frame->to_cpu(picture);
        }
        else if (!meta->frame.empty()) {
            // the pipeline runs on the host: the picture is already there.
            if (meta->frame.cols == m_options.input_width &&
                meta->frame.rows == m_options.input_height) {
                picture = meta->frame;
            }
            else {
                cv::resize(meta->frame, picture,
                           cv::Size(m_options.input_width, m_options.input_height));
            }
            ok = !picture.empty();
        }

        if (lease) {
            lease->release_shared();
        }
        return ok && !picture.empty();
    }

    // ------------------------------------------------------------------
    // the pictures and the blob.
    // ------------------------------------------------------------------
    //
    // it is done in the MERGE thread: the work of the host happens WHILE
    // the npu works on the previous batch.
    //
    // a frame whose picture cannot be read is SKIPPED: the batch is padded
    // with the last picture that was read, so that the batch always has
    // the size that the model expects.
    bool vp_batch_infer_node::build_blob(
            std::vector<std::shared_ptr<vp_objects::vp_frame_meta>> batch,
            cv::Mat& blob,
            cv::Mat& blob_buffer,
            std::vector<vp_frame_ref>& real_frames) {
        std::vector<cv::Mat> pictures;
        // ------------------------------------------------------------------
        // THE BATCH IS TAKEN BY VALUE, AND IT IS EMPTIED AS IT IS READ.
        // ------------------------------------------------------------------
        //
        // WHY IT MATTERS (this is the P2 fix of the dma residency):
        //
        // the vector of the metas HOLDS THE DMA BUFFERS of the decoder: a
        // buffer goes back to the pool of the decoder only when the LAST
        // reference to it disappears.  the caller (the merge loop) kept the
        // vector ALIVE for the WHOLE duration of the inference (it waits
        // for the worker with the batch still in its hands, about 84 ms
        // for a batch of five).
        //
        // with five cameras, that pinned FIVE dma buffers of the decoder for
        // 84 ms, on top of the ones that the queue of the model already
        // held.  the output pool of the decoder ran out:
        //
        //   - the input queue of the decoder filled up: it refused the
        //     access units (the backpressure: thousands of events), and the
        //     retries were exhausted: the node resynchronised on the next
        //     key frame, and the pictures were lost for a whole gop,
        //   - and the frame that the detector read (the to_cpu_scaled of the
        //     2d engine) was NOT the frame that the osd drew: the boxes
        //     jumped from one camera to another.
        //
        // THE FIX: the vector is passed BY VALUE and it is EMPTIED here, as
        // the pictures are read.  the reference of the caller is the only
        // one that is left, and it is dropped when the caller releases it.
        // the dma buffer of a picture therefore goes back to the pool of the
        // decoder as soon as the pixels have been read on the host, and the
        // detector NEVER holds a dma buffer during the inference.
        // ------------------------------------------------------------------
        for (size_t i = 0; i < batch.size(); i++) {
            // the reference is MOVED out of the slot: the strong reference of
            // the meta is transferred here, and the slot is emptied.  the
            // strong reference dies at the end of the iteration, when the
            // picture is already on the host.
            auto meta = std::move(batch[i]);
            batch[i].reset();
            cv::Mat picture;
            if (!read_picture(meta, picture)) {
                m_dropped.fetch_add(1);
                continue;
            }
            // ------------------------------------------------------------------
            // THE LIGHTWEIGHT REFERENCE.
            // ------------------------------------------------------------------
            //
            // the pixels are now on the host: the picture of the device is
            // NOT needed any more by the detector.  the reference keeps only
            // the IDENTITY of the frame (the channel, the frame index, the
            // timestamp and the geometry) and a WEAK reference to the meta.
            //
            // WHY THE WEAK REFERENCE MATTERS:
            //
            // the meta of a frame of the device holds the dma buffer of the
            // decoder, and that buffer is given back ONLY when the last
            // reference to it disappears.  the detector used to hold the
            // meta for the whole duration of the batch (blob + inference +
            // decoding, about 110 ms), and with five cameras it pinned up
            // to fifteen dma buffers at the same time.  the decoder ran out
            // of them:
            //
            //   - its input queue filled up, and it refused the access
            //     units (the backpressure): the video fell to 14-26 fps,
            //   - and the reference frames of the h264 stream were lost:
            //     the decoder concealed the errors and the pictures showed
            //     MACROBLOCK MOSAICS.
            //
            // the STRONG reference is only kept when the results are
            // written in the meta (the historical, synchronous mode): the
            // targets must be pushed in a meta that is still alive.
            vp_frame_ref ref;
            ref.frame_index = meta->frame_index;
            ref.channel_index = meta->channel_index;
            // the SOURCE camera of the frame: it is the identity of the
            // SCENE, and not the identity of the stream.
            //
            // the branch of the fan-out overwrites the channel with the
            // index of the published stream (0..11) and keeps the source
            // camera here.  when there is no branch, the channel IS the
            // source camera.
            ref.source_channel_index = (meta->source_channel_index >= 0)
                ? meta->source_channel_index
                : meta->channel_index;
            ref.pts_us = meta->frame_pts_us();
            ref.picture_width = meta->picture_width();
            ref.picture_height = meta->picture_height();
            ref.infer_picture = picture;
            ref.weak_meta = meta;
            if (!m_options.publish_to_slot) {
                // the targets are pushed in the meta: it must stay alive.
                ref.strong_meta = meta;
            }
            else {
                // ----------------------------------------------------------------
                // the FRAME of the device, for the evidence of a trigger.
                // ----------------------------------------------------------------
                //
                // the meta is ALIVE here (it is the strong reference that
                // is moved out of the batch), and it is the only moment
                // where the device frame can be taken: the reference
                // below is a WEAK one, and the meta is released at the end
                // of this iteration.
                //
                // it is taken ONLY when the slot is published (the
                // asynchronous detectors): the evidence is read by the
                // trigger of the pipeline, and the synchronous mode has the
                // meta itself.
                //
                // the cost is a shared_ptr copy: the pixels are NOT copied,
                // and the buffer of the decoder is released when the slot
                // replaces the evidence at the next publication.
                if (meta->hw_frame != nullptr) {
                    ref.hw_frame = meta->hw_frame;
                }
                // ----------------------------------------------------------------
                // the HOST picture, at the resolution of the source.
                // ----------------------------------------------------------------
                //
                // a source that is not a camera (a push source, a file) has
                // NO device frame: its picture is a cv::Mat on the host, at
                // the resolution the application gave.
                //
                // it is the exact picture too, and it is preferred to the
                // picture of the network: a cv::Mat is a counted reference,
                // so the copy costs nothing (the pixels are shared, and they
                // are released when the slot replaces the evidence).
                //
                // the picture of the network is the LAST resort: it is the
                // 640x640 of the model, and it is marked approximate.
                if (!meta->frame.empty()) {
                    ref.source_picture = meta->frame;
                }
            }
            pictures.push_back(picture);
            real_frames.push_back(std::move(ref));
        }
        if (pictures.empty()) {
            return false;
        }

        // ------------------------------------------------------------------
        // the padding.
        // ------------------------------------------------------------------
        //
        // the model has a STATIC batch: the blob MUST have exactly that
        // many images, the provider refuses the session otherwise.
        //
        // the padding is done with the LAST picture that was read: the
        // results of the padded slots are DISCARDED, they are never
        // published.
        const int model_batch = m_handle->batch_size();
        if (static_cast<int>(pictures.size()) < model_batch) {
            while (static_cast<int>(pictures.size()) < model_batch) {
                pictures.push_back(pictures.back());
            }
            m_partial_batches.fetch_add(1);
        }

        // the fill rate: the number of the REAL frames over the number of
        // the slots that were inferred. the padding is a pure waste of the
        // computation of the npu, and this counter is how it is seen.
        m_batch_slots.fetch_add(model_batch);
        m_batch_real_frames.fetch_add(static_cast<int64_t>(real_frames.size()));

        // ------------------------------------------------------------------
        // the BLOB.
        // ------------------------------------------------------------------
        //
        // the blob is a NCHW matrix of the size of the batch of the model.
        //
        // it is built by the fast builder: it gives the tensor that
        // cv::dnn::blobFromImages gives (sample for sample, the contract
        // is checked by blob_builder_check), but it reuses its buffer (the
        // 23.4MB of a batch of five are not allocated again at every
        // batch) and it writes the three planes of the destination one
        // after the other, contiguously.
        //
        // the measurement on the board: 8.4ms -> 2.7ms for a batch of
        // five pictures of 640x640 (3.1 times less). it is a pure win of
        // the host time, and the host time is what the decoder and the
        // encoder compete for.
        vp_utils::vp_blob_normalization normalization;
        normalization.scale = m_options.scale;
        normalization.mean = m_options.mean;
        normalization.std = m_options.std;
        normalization.swap_rb = m_options.swap_rb;

        if (!m_blob_builder.build(pictures, m_options.input_width,
                                  m_options.input_height, normalization,
                                  blob, blob_buffer)) {
            return false;
        }
        return true;
    }

    // ------------------------------------------------------------------
    // the stage of the INFERENCE.
    // ------------------------------------------------------------------
    //
    // it runs the session of the npu and NOTHING else.
    //
    // it is the ONLY thread that touches the session of the npu: the
    // session is not thread safe.
    void vp_batch_infer_node::infer_batch(vp_ready_batch& ready) {
        // the cycle of the worker: it is the time between two inferences.
        m_total_cycle_us.store(std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now() - m_last_cycle_begin).count());
        m_last_cycle_begin = std::chrono::steady_clock::now();

        auto backend = m_handle != nullptr ? m_handle->backend() : nullptr;
        if (backend == nullptr || !backend->valid()) {
            // ----------------------------------------------------------------
            // THE FAILURE OF THE LOAD OF THE MODEL IS RECORDED.
            // ----------------------------------------------------------------
            //
            // the session is created lazily, and its creation may fail (the
            // path is wrong, the provider is missing, the file is not an
            // onnx).  the reason is recorded HERE, and it is read by the
            // pipeline at the start(): a pipeline that runs with a broken
            // model publishes NOTHING, and it looks like a pipeline that is
            // alive.
            //
            // the reason is read from the handle of the model: it is the
            // one that holds it.
            if (m_handle != nullptr) {
                const std::string reason = m_handle->session_error();
                if (!reason.empty()) {
                    std::lock_guard<std::mutex> guard(m_model_error_mutex);
                    if (m_model_load_error.empty()) {
                        m_model_load_error = reason;
                    }
                }
            }
            return;
        }

        const cv::Mat& blob = ready.blob;

        std::vector<std::string> output_names;
        std::vector<cv::Mat> raw_outputs;
        const auto infer_begin = std::chrono::steady_clock::now();

        // ----------------------------------------------------------------
        // the SUBMISSION.
        // ----------------------------------------------------------------
        //
        // the work is given to the npu here: it is the exact moment when
        // the npu is used.
        //
        // the counter of the GATE is the one that counts: it is incremented
        // under the lock of the gate, together with the check of the gate.
        // a node that counted it itself could report a submission that
        // happened while the cores were borrowed (the check and the
        // increment are not atomic).
        //
        // the scheduler is notified too: a borrower (a vlm) waits for the
        // submissions that are in flight to be over (the requirement N2).
        const bool tracked = (m_gate != nullptr);
        if (tracked) {
            m_submissions.fetch_add(1);
        }
        vp_ep_scheduler::instance().note_submit_begin(m_options.model_id);

        const bool ok = backend->forward(blob, output_names, raw_outputs);

        vp_ep_scheduler::instance().note_submit_end(m_options.model_id);

        // ------------------------------------------------------------------
        // the RELEASE of the buffer of the tensor.
        // ------------------------------------------------------------------
        //
        // the run of the session is SYNCHRONOUS: when forward() returns,
        // the engine has read the whole input. the buffer of the tensor is
        // therefore free, and it goes back to the pool of the builder.
        //
        // it MUST NOT be released before the run: the io binding binds the
        // memory of the blob, and the merge thread is already building the
        // NEXT batch (that is the whole point of the two threads).
        //
        // the buffer of the batch that is still in the queue of the model
        // (the one that was put back because the gate was closed) is NOT
        // released here: it goes back to the queue with its tensor.
        m_blob_builder.give_back(ready.blob_buffer);

        if (!ok) {
            VP_WARN(vp_utils::string_format("[%s] the inference failed: %s",
                                            node_name.c_str(), backend->last_error().c_str()));
            return;
        }
        const int64_t infer_us = std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now() - infer_begin).count();
        m_last_infer_us.store(infer_us);
        // the SUM and the MAX of the inference: the last value alone does
        // not tell whether the inference is STEADY or whether it has a
        // tail, and the two cases need different fixes.
        m_infer_sum_us.fetch_add(static_cast<uint64_t>(infer_us));
        {
            int64_t previous = m_infer_max_us.load();
            while (infer_us > previous &&
                   !m_infer_max_us.compare_exchange_weak(previous, infer_us)) {
            }
        }
        m_output_names = output_names;

        // the result is published for the thread of the decoding.
        vp_done_batch done;
        done.real_frames = std::move(ready.real_frames);
        done.raw_outputs = std::move(raw_outputs);
        done.output_names = std::move(output_names);
        {
            std::unique_lock<std::mutex> lock(m_done_mutex);
            if (m_done.size() >= 1) {
                m_done_cv.wait(lock, [this]() {
                    return m_stop.load() || m_done.size() < 1;
                });
            }
            if (m_stop.load()) {
                return;
            }
            m_done.push_back(std::move(done));
        }
        m_done_cv.notify_one();
    }

    // ------------------------------------------------------------------
    // the stage of the DECODING.
    // ------------------------------------------------------------------
    //
    // it decodes the results of the inferences and routes them back to the
    // frames they belong to.
    //
    // it is a THIRD thread: the decoding takes about 11 ms for a batch of
    // five, and it does not need the npu. doing it in the thread of the
    // inference would add it to the cycle of the npu.
    void vp_batch_infer_node::decode_loop() {
        vp_utils::set_thread_name(node_name + "_decode");

        while (!m_stop.load()) {
            vp_done_batch done;
            {
                std::unique_lock<std::mutex> lock(m_done_mutex);
                m_done_cv.wait(lock, [this]() {
                    return m_stop.load() || !m_done.empty();
                });
                if (m_stop.load() && m_done.empty()) {
                    break;
                }
                done = std::move(m_done.front());
                m_done.pop_front();
            }
            m_done_cv.notify_one();

            try {
                decode_and_route(done);
            }
            catch (const std::exception& e) {
                VP_WARN(vp_utils::string_format("[%s] the decoding failed: %s",
                                                node_name.c_str(), e.what()));
            }
            catch (...) {
                VP_WARN(vp_utils::string_format("[%s] the decoding failed with an unknown error",
                                                node_name.c_str()));
            }
        }
    }

    // decode the results of ONE batch and route them back to the frames
    // they belong to.
    void vp_batch_infer_node::decode_and_route(vp_done_batch& done) {
        const auto begin = std::chrono::steady_clock::now();
        const std::vector<vp_frame_ref>& real_frames = done.real_frames;
        std::vector<cv::Mat>& raw_outputs = done.raw_outputs;
        const std::vector<std::string>& output_names = done.output_names;

        // ------------------------------------------------------------------
        // 4. the decoding.
        // ------------------------------------------------------------------
        //
        // the output of a yolov8 model is a 3D matrix:
        //
        //     [batch, 4 + num_classes, num_anchors]
        //
        // the number of the classes and of the anchors are deduced from it.
        if (raw_outputs.empty()) {
            return;
        }
        int output_index = -1;
        for (size_t i = 0; i < output_names.size(); i++) {
            if (output_names[i] == "output0") {
                output_index = static_cast<int>(i);
                break;
            }
        }
        if (output_index < 0) {
            output_index = 0;
        }
        if (static_cast<size_t>(output_index) >= raw_outputs.size()) {
            return;
        }
        const cv::Mat& output = raw_outputs[output_index];
        if (output.dims != 3) {
            VP_WARN(vp_utils::string_format(
                "[%s] the output of the model is not a 3D matrix", node_name.c_str()));
            return;
        }
        if (m_num_classes == 0 || m_num_anchors == 0) {
            m_num_classes = output.size[1] - 4;
            m_num_anchors = output.size[2];
        }
        vp_yolov8_decode_params params;
        params.input_width = m_options.input_width;
        params.input_height = m_options.input_height;
        params.confidence_threshold = m_options.confidence_threshold;
        params.nms_threshold = m_options.nms_threshold;
        params.max_det = m_options.max_det;
        params.nms_per_class = m_options.nms_per_class;
        params.class_id_offset = m_options.class_id_offset;
        params.labels = m_labels;

        // ------------------------------------------------------------------
        // 5. the routing of the results.
        // ------------------------------------------------------------------
        //
        // the results of the slot i belong to the frame i of the batch: the
        // frame is the one that was read at that position.
        //
        // the results are published in the slot (the default) or in the
        // frame meta.
        //
        // the batch is decoded ONCE: the decoder returns the detections of
        // every picture of the batch separately, because the number of the
        // detections of a picture is not the same for every picture (the
        // nms removes a different number of boxes in every picture).
        std::vector<std::vector<vp_yolov8_detection>> per_image;
        const auto decode_begin = std::chrono::steady_clock::now();
        if (!vp_yolov8_decode_batch(raw_outputs, output_names,
                                    output_names[output_index],
                                    m_options.input_width, m_options.input_height,
                                    params, per_image)) {
            return;
        }
        m_decode_us.store(std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now() - decode_begin).count());
        m_batch_count.fetch_add(1);
        if (per_image.size() != static_cast<size_t>(output.size[0])) {
            VP_WARN(vp_utils::string_format(
                "[%s] the decoding of the batch is inconsistent", node_name.c_str()));
            return;
        }

        for (size_t i = 0; i < real_frames.size(); i++) {
            const vp_frame_ref& ref = real_frames[i];
            const auto& detections = per_image[i];

            // the targets are created.
            std::vector<std::shared_ptr<vp_objects::vp_frame_target>> targets;
            const int picture_width = ref.picture_width;
            const int picture_height = ref.picture_height;
            // ------------------------------------------------------------------
            // THE COORDINATE SPACE OF THE BOXES.
            // ------------------------------------------------------------------
            //
            // vp_yolov8_decode_batch reads the raw values of the tensor: the
            // boxes are in the coordinate space of the NETWORK (0..640 for a
            // yolov8 that works on 640x640 pictures).  they must be scaled
            // ONCE to the geometry of the picture of the CAMERA (the one
            // the osd node draws on).
            //
            // there is exactly ONE scale factor: the ratio between the
            // geometry of the camera and the geometry of the network.
            //
            // WHY THERE IS NO SECOND ONE:
            //
            // the boxes are NOT in the coordinate space of the picture the
            // inference worked on: they are in the coordinate space of the
            // NETWORK.  the picture of the network and the picture of the
            // camera have the same ASPECT here (the read is a scale, not a
            // letterbox), and applying the ratio between the camera and the
            // picture ON TOP of the ratio between the camera and the
            // network would scale the boxes TWICE (a box at x=100 would
            // land at x=900 on a 1920 wide picture).
            //
            // the historical code of this node had the two factors, but the
            // second one was ALWAYS 1.0: the picture of the inference was
            // never stored in the meta (it is a local variable of
            // read_picture), so the condition that enabled it was never
            // true.  the factor is removed here: the boxes are scaled
            // exactly as they were before, and the reasoning is written
            // down.
            const float net_scale_x = (m_options.input_width > 0)
                ? static_cast<float>(picture_width) / m_options.input_width : 1.0f;
            const float net_scale_y = (m_options.input_height > 0)
                ? static_cast<float>(picture_height) / m_options.input_height : 1.0f;

            for (const auto& detection : detections) {
                const int box_x = static_cast<int>(detection.x * net_scale_x);
                const int box_y = static_cast<int>(detection.y * net_scale_y);
                const int box_width = static_cast<int>(detection.width * net_scale_x);
                const int box_height = static_cast<int>(detection.height * net_scale_y);
                if (box_width <= 0 || box_height <= 0) {
                    continue;
                }
                auto target = std::make_shared<vp_objects::vp_frame_target>(
                    box_x, box_y, box_width, box_height,
                    detection.class_id, detection.score,
                    ref.frame_index, ref.channel_index, detection.label);
                targets.push_back(target);
            }

            // ------------------------------------------------------------------
            // THE TRACKING (before the publication).
            // ------------------------------------------------------------------
            //
            // the ids and the trajectories are written HERE, on the targets
            // that were just created, and BEFORE they are published.
            //
            // WHY HERE AND NOT IN A CONSUMER OF THE SLOT:
            //
            // the slot hands the SAME target objects to its consumers (the
            // osd reads them with a snapshot()), and its contract is that
            // the targets are READ ONLY after the publication.  a consumer
            // that wrote the ids after the publication would be a DATA
            // RACE: the osd could read an id that is being written, and the
            // vector of the trajectory could be corrupted (a std::vector
            // that is written while it is read is not a dirty read, it is a
            // corruption of the heap).
            //
            // the group is the SOURCE camera: the three streams of a camera
            // (0, 5 and 10 for cam11) share the tracker of that camera, and
            // they therefore show the SAME ids.  a count of the objects is
            // then a count of the OBJECTS and not a count of the streams.
            if (m_options.enable_tracking) {
                // ------------------------------------------------------------------
                // THE KEY OF THE PHYSICAL FRAME.
                // ------------------------------------------------------------------
                //
                // it is the TIMESTAMP of the picture of the SOURCE camera,
                // and it is what tells the tracker that the three streams
                // of the fan-out carry the SAME picture.
                //
                // the three streams of a camera have the same pts (they are
                // the same picture, cloned three times), and the tracker
                // therefore advances the state ONCE for the three of them.
                //
                // without it, the velocity of the tracker is corrected
                // three times for one movement, and the prediction flies
                // away from an object that did not move (the MEASUREMENT
                // of the board: the iou of the refusals against the
                // prediction was 0.63, and against the last box it was
                // 1.0).
                // ------------------------------------------------------------------
                track_targets(ref.source_channel_index, ref.pts_us, targets);
            }

            if (m_options.publish_to_slot && m_slot != nullptr) {
                vp_detection_slot::vp_detection_result result;
                result.valid = true;
                result.frame_index = ref.frame_index;
                result.channel_index = ref.channel_index;
                result.pts_us = ref.pts_us;
                result.width = picture_width;
                result.height = picture_height;
                result.latency_us = std::chrono::duration_cast<std::chrono::microseconds>(
                    std::chrono::steady_clock::now() - begin).count();
                result.published_at_us = std::chrono::duration_cast<std::chrono::microseconds>(
                    std::chrono::steady_clock::now().time_since_epoch()).count();
                result.targets = targets;
                // the meta of the frame the detection was made on.
                //
                // it is a WEAK reference: the pipeline owns the frame, and
                // the slot must NOT keep it alive.  it is there so that a
                // consumer that needs the PICTURE of the detection (a vlm
                // that describes the scene) can get it.
                result.meta = ref.weak_meta;
                // the picture of the frame, for the evidence of a trigger.
                //
                // the device frame is the exact picture at the FULL
                // resolution of the camera, and the picture of the network
                // is the honest fallback (it is always there, and it is
                // what the detection was really made on).
                result.hw_frame = ref.hw_frame;
                result.source_picture = ref.source_picture;
                result.infer_picture = ref.infer_picture;
                result.picture_width = ref.picture_width;
                result.picture_height = ref.picture_height;
                m_slot->publish(result);

                // ----------------------------------------------------------------
                // the CONSUMERS of the results.
                // ----------------------------------------------------------------
                //
                // they are called with the result AND the picture the
                // detector worked on (the host copy at the resolution of
                // the network).  the consumer does not have to read the
                // camera a second time: the cascade node crops the boxes
                // in that picture.
                //
                // they are called AFTER the publication in the slot, so
                // that the drawing and the cascade always see the same
                // results.
                //
                // the call MUST be quick: it is made from the decode
                // thread of the detector, and the detector is the most
                // expensive stage of the pipeline.  a consumer that has
                // work to do puts it in its own queue and returns.
                {
                    std::vector<std::shared_ptr<vp_detection_consumer>> consumers;
                    {
                        std::lock_guard<std::mutex> guard(m_consumers_mutex);
                        consumers = m_consumers;
                    }
                    for (const auto& consumer : consumers) {
                        if (consumer == nullptr) {
                            continue;
                        }
                        try {
                            consumer->on_detection(result, ref.infer_picture);
                        }
                        catch (const std::exception& e) {
                            VP_WARN(vp_utils::string_format(
                                "[%s] a consumer of the results failed: %s",
                                node_name.c_str(), e.what()));
                        }
                        catch (...) {
                            VP_WARN(vp_utils::string_format(
                                "[%s] a consumer of the results failed with an unknown error",
                                node_name.c_str()));
                        }
                    }
                }
            }
            else {
                // the targets are published in the frame meta: the frame is
                // still in the pipeline when the batch runs only if the
                // pipeline is synchronous. it is the historical behaviour.
                //
                // the meta is held STRONG in that mode (see vp_frame_ref).
                auto meta = ref.meta();
                if (meta) {
                    for (const auto& target : targets) {
                        meta->targets.push_back(target);
                    }
                }
            }
        }

        m_batches.fetch_add(1);
        m_inferred.fetch_add(static_cast<int64_t>(real_frames.size()));
        // ------------------------------------------------------------------
        // the INFERENCES PER CAMERA.
        // ------------------------------------------------------------------
        //
        // it is the measurement of the priority: the critical camera must
        // have a HIGHER rate than the others, and the report must be able
        // to show it.
        {
            std::lock_guard<std::mutex> guard(m_per_channel_mutex);
            for (const auto& ref : real_frames) {
                m_inferred_by_channel[ref.channel_index] += 1;
            }
        }
        m_last_latency_us.store(std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now() - begin).count());
        m_batch_start_us.store(0);
    }

    // ------------------------------------------------------------------
    // the TRACKING of the detections of ONE frame.
    // ------------------------------------------------------------------
    //
    // it gives an id to every detection and fills the trajectory of every
    // object.
    //
    // it is called in the thread that DECODES the results, on the targets
    // it just created, and BEFORE it publishes them: the slot therefore
    // hands out the targets already tracked, and its contract of "read
    // only after the publication" is kept.
    //
    // the group is the SOURCE camera of the frame (see the declaration of
    // the tracker): the three streams of a camera share the tracker of that
    // camera.
    // ------------------------------------------------------------------
    void vp_batch_infer_node::track_targets(
        int group,
        uint64_t frame_key,
        const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& targets) {
        if (m_trackers == nullptr) {
            m_trackers = std::make_unique<vp_lean_tracker_pool>();
        }

        // the boxes, in the flat form the tracker takes.
        std::vector<int> boxes;
        boxes.reserve(targets.size() * 4);
        for (const auto& target : targets) {
            if (target == nullptr) {
                continue;
            }
            boxes.push_back(target->x);
            boxes.push_back(target->y);
            boxes.push_back(target->width);
            boxes.push_back(target->height);
        }

        std::vector<int> ids;
        m_trackers->track(group, boxes, ids, frame_key);

        // the ids and the trajectories are written back.
        std::vector<std::array<int, 4>> rects;
        size_t index = 0;
        for (const auto& target : targets) {
            if (target == nullptr) {
                continue;
            }
            if (index >= ids.size()) {
                break;
            }
            const int id = ids[index];
            index++;
            if (id < 0) {
                continue;
            }
            target->track_id = id;

            // the trajectory: it is the history of the object, and it is
            // what the osd draws when it is told to draw the tracks.
            //
            // it is NOT filled here when the osd does not draw them: the
            // history of every object of every camera is a memory that
            // grows, and it is useless when nobody looks at it.
            //
            // the length of the trajectory is bounded (the tracker keeps
            // the last boxes), so the memory is bounded too.
            //
            // ------------------------------------------------------------------
            // THE COST OF THE TRAJECTORY DATA (the measurement of the board).
            // ------------------------------------------------------------------
            //
            // the vector of the trajectory is COPIED with every target: the
            // osd clones every target of every frame (the clone is the
            // contract of the slot: the targets are read only after the
            // publication).
            //
            // a trajectory of thirty boxes is 30 x 16 bytes = 480 bytes, and
            // it is copied for EVERY frame of EVERY stream, even when
            // nobody draws it.  with twelve streams at thirty frames per
            // second and ten objects per frame, that is 5.2 MB/s of
            // allocations and copies, for data that is never looked at.
            //
            // the trajectory is therefore only filled when the deployment
            // says that it draws it (VP_MULTI_STREAM_TRACK_LINES=1), and
            // the ids (which cost nothing: they are a number in the label)
            // are always there.
            // ------------------------------------------------------------------
            if (m_options.track_length > 0 && m_options.fill_trajectories) {
                m_trackers->track_rects(group, id, rects);
                target->tracks.clear();
                const int keep = std::min(static_cast<int>(rects.size()),
                                         m_options.track_length);
                for (int i = 0; i < keep; i++) {
                    target->tracks.push_back(vp_objects::vp_rect(
                        rects[i][0], rects[i][1], rects[i][2], rects[i][3]));
                }
            }
        }

        m_tracked_frames.fetch_add(1);
        m_tracked_objects.store(m_trackers->total_id_count());

        // ------------------------------------------------------------------
        // the COUNTERS of the associations (the measure of the churn).
        // ------------------------------------------------------------------
        //
        // they are the observable of the stability of the ids: a stable
        // tracker has almost no refusals and almost no expirations.
        {
            const auto* trace = m_trackers->trace_of(group);
            std::lock_guard<std::mutex> guard(m_track_counters_mutex);
            if (trace != nullptr) {
                m_track_counters.detections += trace->detections;
                m_track_counters.matched += trace->matched;
                m_track_counters.refused += trace->refused;
                m_track_counters.expired += trace->expired;
                m_track_counters.created += (trace->detections - trace->matched);
                m_track_counters.recovered += trace->recovered;
                m_track_counters.duplicated += trace->duplicated;
                m_track_counters.stage2 += trace->stage2;
                m_track_counters.duplicate_frame += trace->duplicate_frame;
                m_track_counters.dt_ms_total += trace->dt_ms;
                m_track_counters.dt_ms_count += 1;
                if (trace->dt_ms_max > m_track_counters.dt_ms_max) {
                    m_track_counters.dt_ms_max = trace->dt_ms_max;
                }
                for (int b = 0; b < 5; b++) {
                    m_track_counters.dt_hist[b] += trace->dt_hist[b];
                }
                if (trace->best_refused_iou > m_track_counters.best_refused_iou) {
                    m_track_counters.best_refused_iou = trace->best_refused_iou;
                }
                if (trace->best_refused_last_iou >
                    m_track_counters.best_refused_last_iou) {
                    m_track_counters.best_refused_last_iou =
                        trace->best_refused_last_iou;
                }
            }
        }
    }

    // ------------------------------------------------------------------
    // THE MUTATION X3 (TEST ONLY): THE IDLE MODEL KEEPS ITS CORES.
    // ------------------------------------------------------------------
    //
    // see the declaration in the header: it is the negative control of the
    // S6 group.  the real code never keeps the cores of an idle model.
    // ------------------------------------------------------------------
    bool vp_batch_infer_node::idle_mutation_enabled() {
        static const bool enabled = []() -> bool {
            const char* env = std::getenv("VP_MUTATE_EXCLUSIVE");
            return env != nullptr && std::strcmp(env, "X2") == 0;
        }();
        return enabled;
    }

    void vp_batch_infer_node::count_drop(int channel) {
        m_dropped.fetch_add(1);
        std::lock_guard<std::mutex> guard(m_per_channel_mutex);
        m_dropped_by_channel[channel] += 1;
    }

    std::string vp_batch_infer_node::report() const {
        std::string result;
        result += vp_utils::string_format("=== the batch detector '%s' ===\n",
                                          node_name.c_str());
        result += vp_utils::string_format(
            "  model: %s\n", m_options.model_id.c_str());
        if (m_handle != nullptr) {
            const auto& alloc = m_handle->allocation();
            result += vp_utils::string_format(
                "  npu cores: %s (%d thread(s))\n",
                alloc.affinity.empty() ? "(cpu)" : alloc.affinity.c_str(),
                alloc.intra_op_threads);
            result += vp_utils::string_format("  batch of the model: %d\n",
                                              m_handle->batch_size());
        }
        result += vp_utils::string_format(
            "  batches: %lld, frames inferred: %lld, partial batches: %lld, dropped: %lld\n",
            static_cast<long long>(m_batches.load()),
            static_cast<long long>(m_inferred.load()),
            static_cast<long long>(m_partial_batches.load()),
            static_cast<long long>(m_dropped.load()));
        // the fill rate: the padding is a waste of the computation of the
        // npu, and this is the number that shows it.
        result += vp_utils::string_format(
            "  fill rate: %.1f%% (%lld real frame(s) over %lld slot(s))\n",
            fill_rate() * 100.0,
            static_cast<long long>(m_batch_real_frames.load()),
            static_cast<long long>(m_batch_slots.load()));
        result += vp_utils::string_format(
            "  last inference: %lld us, last latency: %lld us\n",
            static_cast<long long>(m_last_infer_us.load()),
            static_cast<long long>(m_last_latency_us.load()));

        // ----------------------------------------------------------------
        // the INFERENCES PER CAMERA.
        // ----------------------------------------------------------------
        //
        // it is the measurement of the priority: when the deployment has
        // declared a priority, the critical camera must have a HIGHER rate
        // than the others, and this is the line that shows it.
        {
            const auto inferred = inferred_by_channel();
            const auto dropped = dropped_by_channel();
            if (!inferred.empty()) {
                result += "  inferences per camera:\n";
                for (const auto& entry : inferred) {
                    const auto drop_it = dropped.find(entry.first);
                    const int64_t dropped_count =
                        (drop_it == dropped.end()) ? 0 : drop_it->second;
                    result += vp_utils::string_format(
                        "    camera %d: %lld inferred, %lld dropped%s\n",
                        entry.first,
                        static_cast<long long>(entry.second),
                        static_cast<long long>(dropped_count),
                        m_options.channel_priority.count(entry.first) > 0
                            ? " (PRIORITY)"
                            : "");
                }
            }
        }

        // ----------------------------------------------------------------
        // the STARVATION (the gap G-13).
        // ----------------------------------------------------------------
        //
        // a camera that publishes pictures but is NEVER served by the merge
        // is STARVED: it is invisible in the "dropped" counters (it is not
        // a drop, it is simply never selected), and the only symptom is
        // that its rate stops.
        //
        // this report makes it VISIBLE: for every camera, the number of the
        // merges in which it HAD frames waiting, and the number of the
        // merges in which it was NOT served.
        //
        // the two phase counters explain WHY: the phase 1 (the freshest
        // frame of each camera) must serve every camera, and the phase 2
        // (the fill of the leftover slots) is the bonus of the priority.
        // a batch that is mostly phase 2 is a batch where the cameras
        // compete for the few slots that are left.
        if (m_handle != nullptr) {
            const auto starvation = m_handle->starvation_by_channel();
            const auto eligible = m_handle->eligible_by_channel();
            const int64_t phase_one = m_handle->slots_phase_one();
            const int64_t phase_two = m_handle->slots_phase_two();
            if (!eligible.empty()) {
                result += "  the starvation (the gap G-13):\n";
                result += vp_utils::string_format(
                    "    the slots of the freshest frames: %lld, the slots of "
                    "the leftover fill: %lld\n",
                    static_cast<long long>(phase_one),
                    static_cast<long long>(phase_two));
                for (const auto& entry : eligible) {
                    const auto it = starvation.find(entry.first);
                    const int64_t starved = (it == starvation.end()) ? 0 : it->second;
                    if (starved > 0) {
                        result += vp_utils::string_format(
                            "    camera %d: STARVED %lld time(s) over %lld "
                            "merge(s) with frames waiting (%.1f%%)\n",
                            entry.first,
                            static_cast<long long>(starved),
                            static_cast<long long>(entry.second),
                            100.0 * static_cast<double>(starved) /
                                static_cast<double>(entry.second));
                    }
                }
            }
        }

        // ----------------------------------------------------------------
        // the LOAD of the cores of the process (P2.9).
        // ----------------------------------------------------------------
        //
        // it is the metric that says whether the npu of this pipeline is
        // used well: it is measured from the inside of the process, so it
        // is in the log of the product and not only in a benchmark.
        {
            const auto load = vp_core_load_monitor::instance().snapshot();
            if (load.samples > 0) {
                result += vp_utils::string_format(
                    "  the load of the cores: the AI cores are at %.1f%% "
                    "(%.2f core(s) busy of %d), the host cores are at %.1f%%\n",
                    load.ai_total, load.ai_total / 100.0, load.ai_cores_total,
                    load.host_total);
            }
        }
        return result;
    }
}
