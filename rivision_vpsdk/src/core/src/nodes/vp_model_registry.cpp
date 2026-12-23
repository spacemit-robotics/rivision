#include "vp/nodes/vp_model_registry.h"

#include <algorithm>
#include <chrono>
#include <atomic>
#include <thread>
#include <cstdlib>
#include <cstring>
#include <functional>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

namespace vp_nodes {

    // -------------------------------------------------------------------
    // the MUTATION HARNESS (TEST ONLY).
    // -------------------------------------------------------------------
    //
    // the environment variable VP_MUTATE selects the mutation:
    //
    //   "" (unset)  -> the real code, nothing is mutated
    //   "M9"        -> the priority bypass of the gate is DISABLED
    //   "M9a"       -> the bypass is disabled AND the priority is not used
    //                  at all (the merge is the plain fair one)
    //   "M10"       -> the priority sorting of the merge is disabled (the
    //                  bypass of the gate stays)
    //   "M11"       -> ONLY the priority fill of the leftover slots is
    //                  disabled (M4); the order of the cameras (M3) stays
    //
    // it is read ONCE, at the first call, so the cost in the hot path is a
    // single atomic load.
    //
    // WHY IT EXISTS:
    //
    // a scenario that PASSES on the real code proves NOTHING unless the
    // mutation that breaks the mechanism makes it FAIL. the harness makes
    // the attribution possible with ONE build: the same binary is run with
    // different values of the variable.
    static int vp_mutation_id() {
        static const int id = []() -> int {
            const char* env = std::getenv("VP_MUTATE");
            if (env == nullptr || env[0] == '\0') {
                return 0;
            }
            if (std::strcmp(env, "M9") == 0) {
                return 9;
            }
            if (std::strcmp(env, "M9a") == 0) {
                return 10;
            }
            if (std::strcmp(env, "M10") == 0) {
                return 11;
            }
            if (std::strcmp(env, "M11") == 0) {
                return 12;
            }
            return 0;
        }();
        return id;
    }

    // the priority of a channel, as the merge sees it.
    //
    // M9a and M10 erase the priority: every camera goes back to the
    // default priority, and the merge therefore becomes the plain fair
    // one (the one of the code before the priority was introduced).
    static int vp_mutated_priority(int priority) {
        const int mutation = vp_mutation_id();
        if (mutation == 10 || mutation == 11) {
            return 0;
        }
        return priority;
    }

    // -------------------------------------------------------------------
    // the handle.
    // -------------------------------------------------------------------

    vp_model_handle::~vp_model_handle() {
        // the handle does NOT notify the registry here.
        //
        // WHY:
        //
        // the registry holds a handle of its own (the session is shared), so
        // the destruction of the handle is NOT the destruction of the
        // session. if the handle called the registry from its destructor,
        // two things would go wrong:
        //
        //   - the registry would be destroyed while it destroys its own
        //     handles: the handle would call a registry that is half
        //     destroyed (the crash "double free or corruption" on the exit
        //     of the process).
        //   - the release would happen WHILE the registry holds its lock,
        //     and the registry is not reentrant.
        //
        // the owner of the node (the application) releases the model
        // EXPLICITLY instead: see vp_batch_infer_node::~vp_batch_infer_node.
        shutdown();

        // ----------------------------------------------------------------
        // THE LAST QUIESCENCE (the defect F-32).
        // ----------------------------------------------------------------
        //
        // the shutdown above did it, but it is done AGAIN here: the
        // destructor of the handle is the LAST moment at which the session
        // is known to be alive, and it is the moment at which the backend
        // (and the Ort::Session that it holds) is about to be destroyed.
        //
        // the wait is idempotent on the backend side: it is cheap when
        // nothing is in flight.
        quiesce_session();
    }

    size_t vp_model_handle::pending_count() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return m_pending.size();
    }

    // -------------------------------------------------------------------
    // the creation of the session.
    // -------------------------------------------------------------------
    //
    // the session is created the first time the model is used, and not when
    // the model is registered.
    //
    // WHY:
    //
    // the mask of the cores of a model depends on the OTHER models: the
    // scheduler shares the cores of the npu between them, in the
    // proportion of the cameras they watch. a session that is created
    // before the application has declared ALL of its models would freeze
    // a mask that is not the final one, and the model would run on the
    // wrong cores.
    //
    // the creation is done ONCE: the flag m_session_ready is set under the
    // lock of the handle, and the other threads wait for it.
    void vp_model_handle::ensure_session() {
        {
            std::unique_lock<std::mutex> lock(m_mutex);
            // the session is already there: nothing to do.
            if (m_session_state == vp_session_state::READY) {
                return;
            }
            // the creation is in progress by ANOTHER thread: wait for it.
            //
            // the wait is on the CONDITION VARIABLE of the handle, and not
            // on a spin: the creation takes 500 ms (the kernels are
            // loaded in the npu), a spin would burn a core of the host.
            if (m_session_state == vp_session_state::CREATING) {
                m_session_cv.wait(lock, [this]() {
                    return m_session_state == vp_session_state::READY ||
                           m_session_state == vp_session_state::FAILED;
                });
                return;
            }
            // this thread does the creation.
            m_session_state = vp_session_state::CREATING;
        }

        // the allocation is refreshed: the scheduler knows the final state
        // of the npu now.
        //
        // a RESERVED model (a vlm) gets its cores from reserve() and not
        // from allocate(): the reservation is a priority and not a lock, the
        // cores are shared with the other models.
        //
        // the PRIORITY of the model (the gap G-17) is given to the
        // scheduler: it is the order in which the models compete for the
        // npu.
        vp_ep_allocation alloc = (m_spec.reserved_cores > 0)
            ? vp_ep_scheduler::instance().reserve(
                  m_spec.model_id, m_spec.reserved_cores, m_spec.camera_count,
                  m_spec.model_priority)
            : vp_ep_scheduler::instance().allocate(
                  m_spec.model_id, m_spec.camera_count, m_spec.batch_size,
                  m_spec.max_cores, m_spec.model_priority);

        // the creation of the sessions is SERIALIZED: the vendor provider
        // has a global state, and the sessions that are created at the same
        // time fight for it (the npu falls back on the host).
        std::string error;
        std::shared_ptr<vp_infer_backend> backend;
        {
            std::lock_guard<std::mutex> creation(vp_model_registry::instance().m_creation_mutex);
            backend = vp_model_registry::instance().create_session(m_spec, alloc, error);
        }

        // ----------------------------------------------------------------
        // THE LOCK OF THE CHOICE OF THE PAIR (the defect E-67).
        // ----------------------------------------------------------------
        //
        // the scheduler took the lock of the choice of the pair of the tcm
        // for a moment, and it REGISTERED the pair as taken by this model.
        //
        // it is NOT held here: a lock that was held until the creation of
        // the session DEADLOCKED the process against itself (reserve() is
        // called twice for the same model, and `flock` is a lock of the
        // open file description: two descriptors of the same file in the
        // same process conflict).  the measured symptom was a process that
        // hung in `flock()` with no output at all.
        //
        // the pair is given back when the model is released (see
        // vp_ep_scheduler::release).
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            m_backend = backend;
            m_allocation = alloc;

            // ----------------------------------------------------------------
            // THE COUNT OF THE REAL CREATIONS (the negative control of the
            // 2026-12-01).
            // ----------------------------------------------------------------
            //
            // the assertion S4-1-a ("the change of the number of the cores
            // did NOT rebuild the session") needs a counter that counts
            // the creations that REALLY happened.  the number of the
            // handles never changes, and it is therefore useless for that
            // assertion.
            //
            // the count is done HERE, when the session is built, and not
            // when the handle is created.
            if (backend != nullptr) {
                vp_model_registry::instance().note_session_created(alloc);
            }

            // the shapes are CACHED HERE, in the host.
            //
            // the provider of the npu erases them: they cannot be read back
            // from the runtime later.
            if (backend != nullptr) {
                m_input_shape = backend->input_shape();
                m_output_shapes = backend->output_shapes();
                const int real_batch = backend->batch_size();
                if (real_batch > 0) {
                    m_batch_size = real_batch;
                }
            }
            m_session_state = (backend != nullptr) ? vp_session_state::READY
                                                   : vp_session_state::FAILED;
            // the reason of the failure is KEPT: the application of the
            // third party must be told WHY the model is not there (the
            // path is wrong, the provider is missing, the file is not an
            // onnx), and not only that it is not there.
            m_session_error = (backend != nullptr) ? std::string() : error;
        }
        // the threads that were waiting are woken up.
        m_session_cv.notify_all();

        if (backend == nullptr) {
            VP_WARN(vp_utils::string_format(
                "[model-registry] the model '%s' cannot be loaded: %s",
                m_spec.model_id.c_str(), error.c_str()));
            return;
        }

        VP_INFO(vp_utils::string_format(
            "[model-registry] the model '%s' is loaded: %d camera(s), cores '%s', "
            "%d thread(s), batch %d",
            m_spec.model_id.c_str(), m_spec.camera_count,
            alloc.affinity.empty() ? "(cpu)" : alloc.affinity.c_str(),
            alloc.intra_op_threads, m_batch_size));
    }

    void vp_model_handle::push_frame(std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        if (meta == nullptr) {
            return;
        }
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            if (m_stopped) {
                return;
            }
            // ------------------------------------------------------------------
            // the queue is a PLAIN FIFO.
            // ------------------------------------------------------------------
            //
            // the batch axis of the session is a MERGE AXIS: the frames of
            // the cameras that watch the model are concatenated into it, and
            // the results are routed back to the frames by their INDEX in
            // the batch (real_frames[i]), and NEVER by the camera.
            //
            // this is the contract of the model centric batching of
            // scripts/mkbatch.py: the batch of the model file is a static
            // dimension, and the frames of the cameras are MERGED into it.
            // the merge makes no assumption about the camera of a slot.
            //
            // WHY A FIFO AND NOT A SLOT PER CAMERA:
            //
            // a slot per camera (the freshest frame of each camera, and
            // nothing else) CAPS the batch at the number of the cameras:
            // the frames of the cameras that are fast are thrown away while
            // the npu waits, and the amortisation of the fixed cost of a
            // submission (the quantisation and the packing of the tensors)
            // is lost. the whole point of mkbatch.py is that the npu always
            // has a FULL batch of REAL frames.
            //
            // the FIFO has none of these drawbacks: the batch is made of
            // the frames that are really waiting, whatever their camera,
            // and the frames that are taken are REMOVED from the queue, so
            // a frame is NEVER inferred twice.
            //
            // WHY THE QUEUE IS BOUNDED:
            //
            // a model that is slower than the cameras that watch it must
            // not accumulate an unbounded backlog. the OLDEST frame is
            // dropped when the queue is full: a live stream wants the
            // FRESHEST frames.
            //
            // WHY THE QUEUE IS BOUNDED TO A SMALL NUMBER:
            //
            // the frames of the queue hold the BUFFERS of the decoder: a
            // frame keeps its buffer until the last reference to it
            // disappears. the decoder has a FIXED pool of buffers: the
            // more of them the queue holds, the fewer the decoder can use,
            // and the more access units it drops (the backpressure).
            if (m_pending.size() >= m_max_pending) {
                m_pending.pop_front();
                m_dropped.fetch_add(1);
            }
            m_pending.push_back(meta);
        }
        m_cv.notify_one();
    }

    bool vp_model_handle::push_frame_if_admitted(
            std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        if (meta == nullptr) {
            return false;
        }
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            if (m_stopped) {
                return false;
            }

            // ------------------------------------------------------------------
            // the PRESSURE of the queue.
            // ------------------------------------------------------------------
            //
            // the queue must be able to hold a full batch: the merge NEVER
            // waits for the npu to be idle, and the npu always has real
            // frames to work on.
            const bool pressure = m_pending.size() >= static_cast<size_t>(m_batch_size);

            // ------------------------------------------------------------------
            // is the camera ALREADY represented in the queue?
            // ------------------------------------------------------------------
            //
            // this is the FAIRNESS of the gate: a camera that already has a
            // frame that waits for the npu does not need a SECOND one, but a
            // camera that has NO frame in the queue ALWAYS gets in.
            //
            // WHY IT MATTERS:
            //
            // the cameras push their frames in a ROUND ROBIN. the condition
            // on the pressure ALONE starves the cameras with the high
            // numbers: they always arrive when the queue is full, and they
            // are always the ones that are dropped. with 8 cameras and a
            // batch of 5, the cameras 5, 6 and 7 would NEVER be inferred:
            // their boxes would jump and their class names would disappear.
            //
            // the check is O(depth): the depth is max(batch, cameras), which
            // is small (5 to 16 in the real deployments), so the scan is
            // cheaper than the copy of the picture that the frame would
            // pay if it were accepted.
            bool represented = false;
            if (pressure) {
                for (const auto& frame : m_pending) {
                    if (frame != nullptr && frame->channel_index == meta->channel_index) {
                        represented = true;
                        break;
                    }
                }
            }

            // ------------------------------------------------------------------
            // the PRIORITY BYPASSES the fairness of the gate.
            // ------------------------------------------------------------------
            //
            // the fairness says: "a camera that already has a frame in the
            // queue does not need a SECOND one". that is the right rule
            // for the EQUAL cameras: the queue holds one frame per camera,
            // and the npu has a full batch of DISTINCT cameras.
            //
            // it is the WRONG rule for a camera that has a PRIORITY:
            //
            //   - the deployment wants that camera at the MAXIMUM rate,
            //   - and the batch axis is a MERGE axis: a camera may have
            //     SEVERAL frames in the same batch (see take_batch, the
            //     merge takes the freshest frame of each camera first and
            //     then fills the remaining slots with the frames that are
            //     left),
            //   - so the extra frames of the critical camera are exactly
            //     the ones that let it keep its rate while the other
            //     cameras are throttled down.
            //
            // WITHOUT THIS BYPASS the priority is INEFFECTIVE:
            //
            // the critical camera is pushed in the queue, the queue is full
            // (the other nine cameras fill it), and every frame of the
            // critical camera after the first one is DROPPED by the gate.
            // the critical camera then has exactly ONE frame in the queue,
            // like every other camera, and its rate is the rate of the
            // merge, not the rate it was promised.
            //
            // the bypass is bounded: the queue is still bounded by
            // m_max_pending, and the OLDEST frame is still dropped when it
            // is full. the critical camera therefore cannot make the queue
            // grow without limit, and the backpressure of the decoders is
            // preserved.
            const int priority = priority_of(meta->channel_index);
            const bool bypass = priority > 0 && m_channel_priority.size() > 1;

            // M9: the bypass of the gate is disabled.
            // M9a: the bypass is disabled AND the priority is not used at all.
            const int mutation = vp_mutation_id();
            const bool effective_bypass =
                (mutation == 9 || mutation == 10) ? false : bypass;

            if (pressure && represented && !effective_bypass) {
                // the frame cannot change anything: the npu has a full batch
                // of work, and the camera is already served by the queue.
                m_refused_by_channel[meta->channel_index] += 1;
                return false;
            }

            // the queue is bounded: the OLDEST frame is dropped when it is
            // full (a live stream wants the FRESHEST frames).
            if (m_pending.size() >= m_max_pending) {
                // the OVERFLOW: the OLDEST frame is dropped, and it belongs
                // to a camera.  it is the frame of a camera that is NOT the
                // one that pushes now, and it is a LOSS that the "dropped"
                // counter of the node does NOT report.
                m_overflowed_by_channel[m_pending.front()->channel_index] += 1;
                m_pending.pop_front();
                m_dropped.fetch_add(1);
            }
            m_admitted_by_channel[meta->channel_index] += 1;
            m_pending.push_back(meta);
        }
        m_cv.notify_one();
        return true;
    }

    std::vector<std::shared_ptr<vp_objects::vp_frame_meta>> vp_model_handle::take_batch(
        int timeout_ms, int min_frames) {
        std::vector<std::shared_ptr<vp_objects::vp_frame_meta>> batch;

        std::unique_lock<std::mutex> lock(m_mutex);

        // the batch of the model: it is the batch of the MODEL FILE.
        const int want = std::max(1, m_batch_size);

        // ------------------------------------------------------------------
        // the MINIMUM number of frames the caller accepts.
        // ------------------------------------------------------------------
        //
        // it is clamped to the batch of the model: a minimum that is
        // bigger than the batch would make the wait endless.
        //
        // WHY IT EXISTS:
        //
        // the npu is a pipeline of several spines, and the fixed cost of a
        // submission (the quantisation and the packing of the tensors) is
        // paid ONCE per submission. the utilisation of the cores is
        //
        //     U(B) = (B * t_s / 8) / (B * t_s / 8 + c)
        //
        // and it grows with B. so the BATCH must be as big as possible.
        //
        // but the batch must also be filled FAST: a batch that waits for
        // its last frames leaves the npu idle for the whole wait. the
        // caller says how many frames it is ready to work with, and the
        // merge stops waiting as soon as it has them.
        const int min_want = std::min(want, std::max(1, min_frames));

        // ------------------------------------------------------------------
        // the LATENCY BUDGET of the merge.
        // ------------------------------------------------------------------
        //
        // the merge of the frames of the cameras waits for the cameras that
        // are the slowest. a camera that is late must not stop the whole
        // batch: a partial batch is always better than a late one, the
        // frames that are there are inferred now and the next batch picks
        // the rest.
        //
        // the timeout is therefore the LATENCY BUDGET of the merge.
        const auto deadline = std::chrono::steady_clock::now() +
                              std::chrono::milliseconds(std::max(0, timeout_ms));

        // ------------------------------------------------------------------
        // the wait for the batch.
        // ------------------------------------------------------------------
        //
        // the merge waits until the queue holds enough frames (min_want),
        // or until the timeout is over.
        //
        // WHY THE SIZE OF THE QUEUE IS THE GATE:
        //
        // the frames that are taken are REMOVED from the queue: the queue
        // holds the frames that have not been inferred yet. its size is
        // therefore the exact number of the frames that are available, and
        // it is the gate that needs no extra counter.
        //
        // WHY THERE IS NO GENERATION COUNTER:
        //
        // the slot per camera needed one (the merge had to know that the
        // slots held NEW frames and not the ones it had already taken).
        // a FIFO does not: the frames it takes are REMOVED from the queue,
        // so the queue can never hand the same frame twice.
        //
        // ------------------------------------------------------------------
        // THE DISTINCT CAMERAS (the gap G-13).
        // ------------------------------------------------------------------
        //
        // the size of the queue is NOT the right gate, and it is the
        // reason of the starvation that was measured on the board
        // (2026-11-26).
        //
        // the gate was "the queue holds min_want frames".  a camera that
        // publishes FOUR times more than the others satisfies that gate
        // ALONE: the queue holds its five frames, the merge does not wait
        // at all, and the frames of the nine other cameras (which arrive
        // later, because they are published less often) are NEVER part of
        // a batch.
        //
        // the measurement (ten cameras, the camera 5 publishing four times
        // more than the others, and NO priority at all):
        //
        //   the camera 5    : 30.48 fps
        //   the nine others : 0.00 fps   <-- evicted
        //   the fill rate   : 45.5%      <-- the npu was HALF IDLE
        //   the merge time  : 40092 us   <-- the FULL TIMEOUT, every cycle
        //
        // the fill rate is the proof that the npu was not short of work:
        // the slots that were not filled with a real frame were PADDING.
        //
        // THE FIX: the gate counts the DISTINCT CAMERAS, not the frames.
        // the merge waits until the queue holds frames of enough DIFFERENT
        // cameras to fill the batch, and the cameras that are slow are
        // therefore waited for (up to the latency budget).
        //
        // the timeout stays the safety net: when the cameras really do not
        // publish, the merge does not wait forever, it builds a partial
        // batch.
        //
        // WHY THE DISTINCT CAMERAS AND NOT A FIXED NUMBER:
        //
        // the number of the cameras that the model watches is known
        // (m_camera_count), and the batch of the model is known.  the gate
        // is therefore "the queue holds a frame of min(cameras, batch)
        // DIFFERENT cameras".  when the batch is big enough for every
        // camera, the gate is the same as before (every camera has a
        // slot), and when it is not, the merge waits for the cameras that
        // do not have a slot yet.
        const int distinct_want = std::min(m_camera_count, min_want);
        while (!m_stopped) {
            // the number of the DISTINCT cameras in the queue.
            int distinct = 0;
            {
                std::vector<int> seen;
                seen.reserve(m_pending.size());
                for (const auto& frame : m_pending) {
                    if (frame == nullptr) {
                        continue;
                    }
                    if (std::find(seen.begin(), seen.end(), frame->channel_index) ==
                        seen.end()) {
                        seen.push_back(frame->channel_index);
                    }
                }
                distinct = static_cast<int>(seen.size());
            }
            if (distinct >= distinct_want) {
                break;
            }
            if (timeout_ms <= 0) {
                break;
            }
            const auto now = std::chrono::steady_clock::now();
            if (now >= deadline) {
                break;
            }
            m_cv.wait_until(lock, deadline);
        }

        if (m_stopped) {
            return batch;
        }

        // ------------------------------------------------------------------
        // the creation of the session.
        // ------------------------------------------------------------------
        //
        // the session is created HERE, in the worker of the model, and not
        // in the video path: the creation takes 500 ms (the kernels are
        // loaded in the npu).
        //
        // IT IS DONE WHEN THE FIRST FRAMES ARRIVE, AND NOT WHEN THE WORKER
        // STARTS: the worker starts when the node is built, and the
        // application builds its nodes one after the other. the set of the
        // models is therefore only complete when the frames flow.
        //
        // this matters because the cores of the npu are shared BETWEEN the
        // models, in the proportion of the cameras they watch: a session
        // that is created too early would freeze a mask that is not the
        // final one, and the model would run on the wrong cores.
        //
        // the lock is RELEASED while the session is created: the creation
        // takes 500 ms, the lock must not be held during that time.
        if (!m_pending.empty() && m_session_state == vp_session_state::CREATED) {
            lock.unlock();
            ensure_session();
            lock.lock();
        }

        // ------------------------------------------------------------------
        // the batch is taken.
        // ------------------------------------------------------------------
        //
        // the queue is a FIFO (see push_frame) and the frames that are taken
        // are REMOVED from it: the queue holds the frames that have not been
        // inferred yet.
        //
        // the merge axis is a MERGE axis: the batch can hold several frames
        // of the SAME camera, and that is CORRECT, because the results are
        // routed back to the frames by their index in the batch
        // (real_frames[i]), and never by the camera.
        //
        // THE MERGE PICKS THE FRAMES, IT NEVER JUST TAKES THE OLDEST:
        //
        // the batch is the MERGE of the cameras, and a camera that is not
        // in the batch keeps the results of its PREVIOUS detection: its
        // boxes jump and its class names disappear.
        // taking the OLDEST frames of the queue would systematically starve
        // the camera that is the slowest, because its frames are the ones
        // that have been waiting the longest.
        //
        // the merge therefore takes ONE frame PER CAMERA first (the FRESHEST
        // of each one), and fills the remaining slots with the oldest frames
        // that are left. the batch is therefore both FRESH (every camera is
        // represented) and FULL (the npu is never idle).
        //
        // THE ORDER OF THE CAMERAS IS A ROTATING ONE, NOT THE CHANNEL ORDER:
        //
        // the cameras are visited in the order of their CHANNEL, but the
        // visit STARTS AFTER the camera that was served LAST. the order of
        // the channel alone would be a FIXED PRIORITY: the cameras with the
        // low numbers would take every slot of every batch, and the cameras
        // with the high numbers would NEVER be inferred.
        //
        // the cursor makes the priority ROTATE: the camera that was served
        // last is the one that waits the longest for its turn. the service
        // therefore goes around the cameras, and NO camera can be starved.
        //
        // the cursor is the channel of the LAST camera of the last batch.
        // it is a member of the handle, and it is only read and written
        // under the lock of the handle (this method holds it).
        //
        // THE MEASUREMENT (5 cameras, a batch of 5):
        //
        //   the oldest frames : fill rate 87.4%, 324 partial batches
        //   this pick         : fill rate 99.8%,   3 partial batches
        //
        // THE SIMULATION (the fairness is checked for every combination of
        // cameras and batch, with a real FIFO and a real drop of the oldest
        // frame when the queue is full):
        //
        //   cams= 5 want= 4 -> every camera served 320 times, fill 100%
        //   cams= 8 want= 5 -> every camera served 250 times, fill 100%
        //   cams=10 want= 8 -> every camera served 320 times, fill 100%
        {
            const size_t count = std::min(static_cast<size_t>(want), m_pending.size());
            batch.reserve(count);
            // ------------------------------------------------------------------
            // the TRACE of the queue (the gap G-13).
            // ------------------------------------------------------------------
            //
            // the composition of the queue at the moment of the merge is
            // the FACT that explains the starvation: the frames that the
            // merge finds are the frames it can serve, and the cameras
            // that are not in the queue are the cameras that are STARVED.
            //
            // it is printed ONCE (the first ten merges), because it is a
            // diagnostic, not a metric.
            {
                static std::atomic<int> traced {0};
                const int n = traced.fetch_add(1);
                // every 100th merge: the first ones are empty (the pipeline
                // is starting), and they say nothing about the steady state.
                if (n % 100 == 0) {
                    std::map<int, int> composition;
                    for (const auto& frame : m_pending) {
                        composition[frame->channel_index] += 1;
                    }
                    std::string line = vp_utils::string_format(
                        "[model-registry] the queue before the merge #%d "
                        "(the depth is %zu, the batch is %d): ",
                        n, m_pending.size(), want);
                    for (const auto& entry : composition) {
                        line += vp_utils::string_format("cam%d=%d ",
                                                        entry.first, entry.second);
                    }
                    VP_INFO(line);
                }
            }
            // ------------------------------------------------------------------
            // the FRESHEST frame of each camera.
            // ------------------------------------------------------------------
            //
            // the frames of a camera are compared by their frame index: it
            // is the counter of the SOURCE of the camera, so it is
            // comparable between the frames of one camera.
            std::map<int, std::shared_ptr<vp_objects::vp_frame_meta>> freshest;
            for (const auto& frame : m_pending) {
                const int channel = frame->channel_index;
                auto it = freshest.find(channel);
                if (it == freshest.end()) {
                    freshest.emplace(channel, frame);
                }
                else if (frame->frame_index > it->second->frame_index) {
                    it->second = frame;
                }
            }
            // ------------------------------------------------------------------
            // the ORDER in which the cameras are served.
            // ------------------------------------------------------------------
            //
            // it is the order of the channels, ROTATED so that the visit
            // starts after the camera that was served last (see the comment
            // above).
            //
            // THE PRIORITY IS APPLIED FIRST (when the deployment declares
            // one):
            //
            // the cameras are sorted by DECREASING priority, and the
            // rotation of the fairness is applied INSIDE each group of
            // cameras of the SAME priority. the priority therefore breaks
            // the symmetry between the cameras WITHOUT breaking the
            // fairness inside a group: the cameras of the default priority
            // keep going around the cameras, and none of them is starved.
            //
            // WHY THE PRIORITY ONLY MATTERS WHEN THE BATCH IS NOT FULL:
            //
            // the first loop takes ONE frame per camera, and it stops when
            // the batch is full. when the batch is big enough for every
            // camera, every camera has its slot and the order changes
            // nothing. the priority matters when the batch is SMALLER than
            // the number of the cameras: the critical camera must then be
            // among the ones that are served.
            std::vector<int> order;
            order.reserve(freshest.size());
            for (const auto& entry : freshest) {
                order.push_back(entry.first);
            }
            // the rotation of the fairness: it is applied PER GROUP of
            // priority, so that the fairness is kept inside a group.
            //
            // the groups are the DISTINCT priorities, in DECREASING order.
            std::vector<int> priorities;
            for (const int channel : order) {
                const int priority = vp_mutated_priority(priority_of(channel));
                if (std::find(priorities.begin(), priorities.end(), priority) ==
                    priorities.end()) {
                    priorities.push_back(priority);
                }
            }
            std::sort(priorities.begin(), priorities.end(), std::greater<int>());

            std::vector<int> ordered;
            ordered.reserve(order.size());
            for (const int priority : priorities) {
                // the cameras of THIS priority.
                std::vector<int> group;
                for (const int channel : order) {
                    if (vp_mutated_priority(priority_of(channel)) == priority) {
                        group.push_back(channel);
                    }
                }
                // the rotation of the fairness, INSIDE the group.
                if (!group.empty() && m_last_served_channel >= 0) {
                    const auto it = std::upper_bound(group.begin(), group.end(),
                                                     m_last_served_channel);
                    if (it != group.end()) {
                        std::rotate(group.begin(), it, group.end());
                    }
                }
                ordered.insert(ordered.end(), group.begin(), group.end());
            }
            order = ordered;            // the slots that are taken by the freshest frames.
            std::vector<bool> taken(m_pending.size(), false);
            // the number of the slots that the phase 1 (the freshest frame
            // of each camera) takes.
            size_t phase_one = 0;
            for (const int channel : order) {
                if (batch.size() >= count) {
                    break;
                }
                // the FRESHEST frame of the camera: it is the LAST one
                // that was pushed for this camera.
                for (size_t i = m_pending.size(); i-- > 0;) {
                    if (m_pending[i]->channel_index == channel) {
                        batch.push_back(m_pending[i]);
                        taken[i] = true;
                        phase_one++;
                        m_served_phase_one_by_channel[channel] += 1;
                        break;
                    }
                }
            }
            // ------------------------------------------------------------------
            // the MEASUREMENT of the starvation (the gap G-13).
            // ------------------------------------------------------------------
            //
            // a camera that HAS frames waiting, but whose frames are NOT
            // in the batch, is STARVED.  the count is made HERE, right
            // after the phase 1, because the phase 1 is the phase that
            // MUST serve every camera: the phase 2 (the fill of the
            // leftover slots) is a BONUS, and a camera that is not served
            // by the phase 1 is a camera that the batch did not have room
            // for.
            {
                std::map<int, bool> served;
                for (const auto& frame : batch) {
                    served[frame->channel_index] = true;
                }
                for (const auto& entry : freshest) {
                    m_eligible_by_channel[entry.first] += 1;
                    if (!served[entry.first]) {
                        m_starved_by_channel[entry.first] += 1;
                    }
                }
            }
            // the remaining slots are filled with the frames that are left:
            // they are the ones that have been waiting the longest, and they
            // are the ones that must go first anyway.
            //
            // THE PRIORITY IS APPLIED HERE TOO:
            //
            // the remaining frames are sorted by DECREASING priority of
            // their channel, and the frames of the SAME priority keep the
            // FIFO order (the oldest first). the critical camera therefore
            // gets its EXTRA slots (the batch axis is a MERGE axis: a camera
            // may have several frames in the same batch) BEFORE the frames
            // of the cameras that do not matter.
            //
            // this is the mechanism that makes the "one camera at the full
            // rate, the others at a lower rate" possible: the critical
            // camera accumulates the frames that the others do not use.
            // M11: ONLY the priority fill of the leftover slots is disabled
            // (M4). the order of the cameras (M3) stays.
            //
            // ------------------------------------------------------------------
            // THE BOUND OF THE PRIORITY (the gap G-13).
            // ------------------------------------------------------------------
            //
            // the fill above is a GREEDY sort: it takes the frames of the
            // critical camera FIRST, with NO limit.  the critical camera
            // therefore takes EVERY slot that is left, and the other
            // cameras are completely evicted from the batch.
            //
            // it was MEASURED on the board (2026-11-26, the scenario of
            // the case S9-H7: ten cameras, the camera 5 with the priority,
            // the nine others skipped by their decoder):
            //
            //   the critical camera : 29.99 fps
            //   the nine others     : 0.00 fps   <-- evicted
            //   the fill rate       : 48%       <-- the npu is HALF IDLE
            //   the partial batches : 726 over 883 batches (82%)
            //
            // the npu was NOT short of work: it was HALF IDLE while nine
            // cameras were starving.  the fill rate is the proof: the slots
            // that were not filled with a real frame were PADDING.
            //
            // THE FIX: the priority is a RATE, not a MONOPOLY.  a camera
            // that has a priority may take MORE slots than the others, but
            // it may not take ALL of them: the leftover slots are shared
            // with the cameras that are still waiting.
            //
            // the bound is a FRACTION of the batch: the leftover slots are
            // filled by priority, but a camera may not take more than
            // MAX_SHARE_OF_THE_BATCH of the slots of a batch.  the other
            // slots go to the cameras that are waiting, in the order of
            // their priority.
            //
            // WHY A FRACTION AND NOT A FIXED NUMBER:
            //
            // the batch of the model is a CONSTANT (5 in the real
            // deployments), and the number of the cameras varies (10, 12,
            // 16).  a fixed number of slots would starve the peers as soon
            // as the batch grows.  a FRACTION is scale invariant: the
            // critical camera keeps the same SHARE of the npu whatever the
            // size of the batch and the number of the cameras.
            //
            // WHY THE BOUND IS NOT "1 SLOT":
            //
            // the point of the priority is that the critical camera is
            // FASTER than the others, not that it is the only one that is
            // inferred.  with a bound of one slot, the critical camera
            // would have exactly the same rate as the others (the phase 1
            // already gives one slot to every camera), and the priority
            // would be useless.  the bound must leave the critical camera
            // MORE slots than a peer, but not all of them.
            const size_t max_share = (count + 1) / 2;   // half of the batch, rounded up.
            std::map<int, int> taken_by_channel;    // the slots that each camera has.
            for (const auto& frame : batch) {
                taken_by_channel[frame->channel_index] += 1;
            }
            // the number of the slots that the phase 2 takes.
            size_t phase_two = 0;
            const bool priority_leftover_fill =
                (vp_mutation_id() == 12) ? false : true;
            if (!m_channel_priority.empty() && priority_leftover_fill) {
                std::vector<size_t> remaining;
                for (size_t i = 0; i < m_pending.size(); i++) {
                    if (!taken[i]) {
                        remaining.push_back(i);
                    }
                }
                // the frames of the same priority keep their FIFO order: the
                // sort is STABLE (std::stable_sort).
                std::stable_sort(remaining.begin(), remaining.end(),
                                 [this](size_t a, size_t b) {
                                     return vp_mutated_priority(priority_of(m_pending[a]->channel_index)) >
                                            vp_mutated_priority(priority_of(m_pending[b]->channel_index));
                                 });
                for (const size_t i : remaining) {
                    if (batch.size() >= count) {
                        break;
                    }
                    // ------------------------------------------------------------------
                    // THE BOUND: a camera may not take more than its share.
                    // ------------------------------------------------------------------
                    //
                    // the frames of the OTHER cameras are not skipped: the
                    // loop goes on, and the next camera that is under its
                    // share takes the slot.  the bound therefore REDISTRIBUTES
                    // the slots, it does not waste them.
                    const int channel = m_pending[i]->channel_index;
                    if (static_cast<size_t>(taken_by_channel[channel]) >= max_share) {
                        continue;
                    }
                    batch.push_back(m_pending[i]);
                    taken[i] = true;
                    taken_by_channel[channel] += 1;
                    phase_two++;
                    m_served_phase_two_by_channel[m_pending[i]->channel_index] += 1;
                }
            }
            else {
                for (size_t i = 0; i < m_pending.size() && batch.size() < count; i++) {
                    if (!taken[i]) {
                        batch.push_back(m_pending[i]);
                        taken[i] = true;
                        phase_two++;
                        m_served_phase_two_by_channel[m_pending[i]->channel_index] += 1;
                    }
                }
            }
            m_slots_phase_one.fetch_add(static_cast<int64_t>(phase_one));
            m_slots_phase_two.fetch_add(static_cast<int64_t>(phase_two));
            // the composition of the BATCH (what the npu really inferred).
            {
                static std::atomic<int> traced {0};
                const int n = traced.fetch_add(1);
                if (n % 100 == 0) {
                    std::map<int, int> composition;
                    for (const auto& frame : batch) {
                        composition[frame->channel_index] += 1;
                    }
                    std::string line = vp_utils::string_format(
                        "[model-registry] the batch #%d (the size is %zu): ",
                        n, batch.size());
                    for (const auto& entry : composition) {
                        line += vp_utils::string_format("cam%d=%d ",
                                                        entry.first, entry.second);
                    }
                    VP_INFO(line);
                }
            }
            // the frames that are taken are REMOVED from the queue.
            //
            // the taken vector is indexed by the ORIGINAL position in the
            // queue, and the erase SHIFTS the elements: the index must
            // therefore follow the shift, otherwise the frames that are
            // NOT taken are erased too (they would be lost WITHOUT being
            // inferred, and the pipeline would see holes).
            {
                std::deque<std::shared_ptr<vp_objects::vp_frame_meta>> kept;
                size_t taken_count = 0;
                for (size_t i = 0; i < m_pending.size(); i++) {
                    if (taken[i]) {
                        taken_count++;
                    }
                    else {
                        kept.push_back(m_pending[i]);
                    }
                }
                // the number of the frames that are taken MUST be the number
                // of the frames of the batch: it is the proof that no frame
                // is lost and that no frame is inferred twice.
                if (taken_count != batch.size()) {
                    VP_WARN(vp_utils::string_format(
                        "[model-registry] the merge took %zu frame(s) but marked %zu: "
                        "the queue is rebuilt",
                        batch.size(), taken_count));
                }
                m_pending.swap(kept);
            }
            // the CURSOR of the rotating priority: the next batch starts
            // AFTER the camera that was served last.
            if (!batch.empty()) {
                m_last_served_channel = batch.back()->channel_index;
            }
        }
        if (!batch.empty()) {
            m_batches.fetch_add(1);
            m_inferred.fetch_add(static_cast<int64_t>(batch.size()));
        }
        return batch;
    }

    void vp_model_handle::shutdown() {
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            if (m_stopped) {
                // the queue is already stopped: the quiescence is done
                // anyway (see below), because it is the LAST chance to wait
                // for the npu before the session is destroyed.
                quiesce_session();
                return;
            }
            m_stopped = true;
            m_pending.clear();
        }
        m_cv.notify_all();

        // ----------------------------------------------------------------
        // THE QUIESCENCE OF THE SESSION (the defect F-32).
        // ----------------------------------------------------------------
        //
        // the run of the onnxruntime on a device is NOT synchronous: the
        // provider of the npu enqueues the graph on its own threads and
        // returns, and the kernel of the npu can still be EXECUTING when
        // the session is destroyed.
        //
        // the destruction of the session frees the blocks of the memory of
        // the npu (the tcm) that the kernel is writing into: the kernel
        // then writes into memory that belongs to somebody else, and the
        // process dies with a SIGSEGV inside the vendor library.
        //
        // it was measured on the board:
        //
        //   Program terminated with signal SIGSEGV
        //   #0  mlir::speir::spekernel::ime2::spe_pack<...>
        //       from libspacemit_ep.so.2.0.2
        //
        // the wait is done HERE, and not by the node, because the HANDLE is
        // the owner of the session: it is the only object that knows when
        // the last user is gone.
        //
        // IT IS DONE AFTER THE LOCK IS RELEASED: the wait can take a while,
        // and the registry is not reentrant.
        quiesce_session();
    }

    // -------------------------------------------------------------------
    // the quiescence of the session (the defect F-32).
    // -------------------------------------------------------------------
    //
    // it waits for the work that the provider has ENQUEUED to be over.
    //
    // WHY IT IS A SEPARATE METHOD:
    //
    // the destructor of the handle calls shutdown(), and the registry calls
    // it too when the last user is gone.  the FIRST call sets the flag
    // 'm_stopped' and the SECOND one returned early: the quiescence was
    // therefore SKIPPED in the case that matters (the destruction of the
    // session), and the npu was still running the kernel when its memory
    // was freed.
    //
    // it is a separate method so that the quiescence is done EVERY time,
    // and it is idempotent on the backend side (the wait of the npu is
    // cheap when nothing is in flight).
    // -------------------------------------------------------------------
    void vp_model_handle::quiesce_session() {
        if (m_backend != nullptr) {
            m_backend->quiesce();
        }
    }

    // -------------------------------------------------------------------
    // the registry.
    // -------------------------------------------------------------------

    vp_model_registry& vp_model_registry::instance() {
        // the registry is NEVER destroyed on purpose: it is a singleton
        // that lives as long as the process.
        //
        // WHY:
        //
        // the registry holds the sessions of the models, and the sessions
        // hold the resources of the npu (the tcm blocks). the destruction
        // of the sessions at the exit of the process is done by the
        // operating system (the driver reclaims everything), and it MUST
        // NOT be done at the exit of the static destructors: the order of
        // the destruction of the static objects is not defined, and the
        // destruction of the sessions at that point corrupts the heap
        // ("double free or corruption" on the exit of the process).
        //
        // the object is therefore allocated and NEVER deleted.
        static vp_model_registry* registry = new vp_model_registry();
        return *registry;
    }

    // -------------------------------------------------------------------
    // the creation of the session of a model.
    // -------------------------------------------------------------------
    //
    // the session is created with the allocation that the scheduler gives
    // to the model.
    std::shared_ptr<vp_infer_backend> vp_model_registry::create_session(
        const vp_model_spec& spec,
        const vp_ep_allocation& alloc,
        std::string& error) {
        // the backend configuration is completed with the allocation.
        vp_infer_backend_config config = spec.backend_config;

        // the npu is only used when the backend is the onnxruntime one and
        // the execution provider is the one of the npu.
        const bool is_npu = (spec.backend_type == vp_infer_backend_type::ONNXRUNTIME) &&
                            (config.execution_provider == "Spacemit" ||
                             config.execution_provider == "SpaceMIT");
        if (is_npu) {
            // the number of the threads of the provider MUST be the number
            // of the cores of the mask: the provider refuses the session
            // otherwise ("intra_thread_affinity size mismatch: expected 2,
            // got 1").
            //
            // the number of the threads of the onnxruntime itself is 1: the
            // work is done by the threads of the provider, the threads of
            // the runtime would only add contention.
            config.intra_op_threads = 1;
            config.provider_options["SPACEMIT_EP_INTRA_THREAD_NUM"] =
                std::to_string(alloc.intra_op_threads);
            config.provider_options["SPACEMIT_EP_INTER_THREAD_NUM"] =
                std::to_string(alloc.inter_op_threads);
            if (!alloc.affinity.empty()) {
                config.provider_options["SPACEMIT_EP_INTRA_THREAD_AFFINITY"] =
                    alloc.affinity;
            }

            // THE OVERRIDE OF THE EXPERIMENT (G-21).
            //
            // the options of the vendor provider are the LEVERS of the
            // cpu of the pipeline: the provider does the preprocessing
            // and the quantisation of the weights ON THE HOST, and that
            // work is the real price of the npu (it is NOT a spin: the
            // stacks of the hot threads are the cpu kernels of the
            // provider).
            //
            // the environment variables below OVERRIDE the allocation of
            // the scheduler, so that the cost of every option can be
            // measured on the board WITHOUT editing the source.
            //
            // the default (nothing set) is the behaviour of the product:
            // the allocation of the scheduler decides.
            if (const char* env = std::getenv("VP_EP_INTRA_THREAD_NUM")) {
                if (env[0] != '\0') {
                    config.provider_options["SPACEMIT_EP_INTRA_THREAD_NUM"] = env;
                }
            }
            if (const char* env = std::getenv("VP_EP_INTRA_THREAD_AFFINITY")) {
                if (env[0] != '\0') {
                    config.provider_options["SPACEMIT_EP_INTRA_THREAD_AFFINITY"] = env;
                }
            }
            if (const char* env = std::getenv("VP_EP_PREFER_CORE_ARCH")) {
                if (env[0] != '\0') {
                    config.provider_options["SPACEMIT_EP_PREFER_CORE_ARCH"] = env;
                }
            }
        }

        return vp_create_infer_backend(spec.backend_type,
                                        spec.model_path,
                                        spec.model_config_path,
                                        config,
                                        error);
    }

    vp_model_handle_ptr vp_model_registry::acquire(const vp_model_spec& spec) {
        std::lock_guard<std::mutex> guard(m_mutex);

        auto it = m_models.find(spec.model_id);
        if (it != m_models.end()) {
            // the model is already there: the session is SHARED.
            //
            // this is the whole point of the registry: two cameras that
            // watch the same algorithm share ONE session, ONE set of tcm
            // blocks and ONE set of kernels in the npu.
            it->second.refcount++;
            if (spec.camera_count > it->second.spec.camera_count) {
                it->second.spec.camera_count = spec.camera_count;
            }
            // ------------------------------------------------------------------
            // the PRIORITY of the cameras is MERGED.
            // ------------------------------------------------------------------
            //
            // the model is shared, and the second caller may declare the
            // priority of a camera that the first one did not declare. the
            // priorities are therefore merged, and the HIGHEST one wins for
            // a camera that is declared twice.
            //
            // the merge is done here, and NOT in the node: the node that
            // acquires the model second does not know the priorities of the
            // first one.
            if (!spec.channel_priority.empty()) {
                for (const auto& entry : spec.channel_priority) {
                    const int current = it->second.handle->priority_of(entry.first);
                    if (entry.second > current) {
                        it->second.handle->set_channel_priority(
                            [&]() {
                                auto merged = it->second.handle->channel_priority();
                                merged[entry.first] = entry.second;
                                return merged;
                            }());
                    }
                }
                it->second.spec.channel_priority = it->second.handle->channel_priority();
            }
            // the number of the cameras that watch the model: the shared
            // model is watched by MORE cameras than the first caller
            // declared, and the merge waits for that many DISTINCT cameras
            // (the gap G-13).
            if (spec.camera_count > it->second.handle->m_camera_count) {
                it->second.handle->m_camera_count = spec.camera_count;
            }
            VP_INFO(vp_utils::string_format(
                "[model-registry] the model '%s' is shared (%d user(s))",
                spec.model_id.c_str(), it->second.refcount));
            return it->second.handle;
        }

        // ------------------------------------------------------------------
        // the model is new.
        // ------------------------------------------------------------------
        //
        // the application does NOT give a core mask: the scheduler decides
        // it, from the number of the cameras that watch the model and from
        // the state of the npu.
        //
        // this is the place where the "8;9;10;11;12;13;14;15" of the
        // application code disappears: it is an internal detail of the
        // session.
        //
        // THE SESSION IS NOT CREATED YET:
        //
        // the mask of a model depends on the OTHER models: the scheduler
        // shares the cores of the npu between them, in the proportion of
        // the cameras they watch. a session that is created too early
        // would freeze a mask that is not the final one.
        //
        // the session is therefore created the first time the model is
        // USED (see vp_model_handle::ensure_session), or when the
        // application seals the registry (see vp_model_registry::seal).
        //
        // a RESERVED model (a vlm) is the exception: its mask does not
        // depend on the other models, it is the set of the cores it
        // reserves, and those cores are SHARED with the other models. it is
        // allocated here.
        vp_ep_allocation alloc;
        if (spec.reserved_cores > 0) {
            alloc = vp_ep_scheduler::instance().reserve(
                spec.model_id, spec.reserved_cores, spec.camera_count,
                spec.model_priority);
        }
        else {
            alloc = vp_ep_scheduler::instance().allocate(
                spec.model_id, spec.camera_count, spec.batch_size,
                spec.max_cores, spec.model_priority);
        }

        auto handle = std::make_shared<vp_model_handle>();
        handle->m_spec = spec;
        handle->m_allocation = alloc;
        handle->m_batch_size = std::max(1, spec.batch_size);
        // ------------------------------------------------------------------
        // the DEPTH of the queue of the model.
        // ------------------------------------------------------------------
        //
        // it is the BIGGER of the batch of the model and the number of the
        // cameras that watch it:
        //
        //   depth = max(batch, cameras)
        //
        // WHY:
        //
        // the depth is the BIGGER of the batch of the model and the number of
        // the cameras that watch it:
        //
        //   depth = max(batch, cameras)
        //
        // WHY THE CAMERAS COUNT:
        //
        // the batch that the merge builds holds ONE frame per camera first
        // (the freshest of each one, see take_batch). a depth that is
        // smaller than the number of the cameras would make the cameras
        // that do not fit simply never detected.
        //
        // the depth is a bound, and the queue rarely reaches it: the frames
        // that are taken are REMOVED from the queue, so the queue holds the
        // frames that the npu has not seen yet.
        //
        // WHY IT IS NOT DEEPER:
        //
        // the frames of the queue hold the BUFFERS of the decoder: the
        // buffer of a frame is given back to the decoder when the last
        // reference to the frame disappears. the decoder has a FIXED pool:
        // the more of its buffers the queue holds, the fewer it can use, and
        // the more access units it drops (the backpressure).
        {
            const size_t batch = static_cast<size_t>(handle->m_batch_size);
            const size_t cameras = static_cast<size_t>(std::max(1, spec.camera_count));
            handle->m_max_pending = std::max(batch, cameras);
            // the number of the cameras that watch this model: the merge
            // waits for that many DISTINCT cameras (the gap G-13), and it
            // must not be satisfied by the frames of a single camera.
            handle->m_camera_count = static_cast<int>(cameras);

            // ------------------------------------------------------------------
            // the DEPTH IS DEEPER WHEN THERE ARE PRIORITISED CAMERAS.
            // ------------------------------------------------------------------
            //
            // the depth is max(batch, cameras): enough for one frame per
            // camera, which is what the FAIR merge needs.
            //
            // a camera that has a PRIORITY needs MORE: its extra frames are
            // what let it keep its rate while the other cameras are
            // throttled down (the batch axis is a MERGE axis, and the
            // critical camera takes several slots of the same batch).
            //
            // the depth is therefore raised to (batch + the number of the
            // prioritised cameras): the critical camera can hold one extra
            // frame per batch, and the queue stays BOUNDED.
            //
            // WHY IT MUST STAY BOUNDED:
            //
            // the frames of the queue hold the BUFFERS of the decoder: a
            // frame keeps its buffer until the last reference to it
            // disappears, and the decoder has a FIXED pool of them. a
            // deeper queue means fewer buffers for the decoder, and more
            // access units dropped (the backpressure).
            //
            // the depth is therefore raised only by the number of the
            // PRIORITISED cameras (and not by the number of the frames
            // they may accumulate): it is a SMALL, BOUNDED increase.
            if (!spec.channel_priority.empty()) {
                handle->m_max_pending += spec.channel_priority.size();
            }

            // ------------------------------------------------------------------
            // THE DEPTH MULTIPLIER: THE QUEUE MUST HOLD A BACKLOG.
            // ------------------------------------------------------------------
            //
            // WHY (the measurement of the 2026-12-17, twelve streams on the
            // k3, the batch of 12, the depth 12):
            //
            //   the batches: 1136, the PARTIAL batches: 1029 (90%)
            //   the fill rate: 66.5% (9094 real over 13668 slots)
            //   the merge time: 15 us  <-- the merge did NOT wait at all
            //
            // the diagnosis is NOT the gate and NOT the timeout: the merge
            // takes the WHOLE queue at every cycle (the depth is exactly the
            // batch), so the queue is EMPTY when it starts the next one. the
            // twelve cameras then deliver about 120 fps in total, that is
            // 2 to 3 frames per 20 ms of budget, and the batch of 12 is
            // filled with 2 or 3 frames: the npu runs a third of its batch.
            //
            // the reference implementation (video_pipe on the node 76) runs
            // the SAME twelve streams with a fill rate of 98 to 99.98%: its
            // queue is a BACKLOG, and the backlog is what keeps the batch
            // full while the cameras are uneven.
            //
            // A DEPTH THAT IS A MULTIPLE OF THE BATCH IS THE FIX: the merge
            // takes one batch, and at least (multiplier - 1) batches are
            // left in the queue for the next cycle. the frames that wait are
            // the FRESHEST ones (the overflow drops the oldest), so the
            // latency does not grow with the depth: it grows with the time
            // that a frame spends in the queue, and the queue drains at the
            // rate of the npu.
            //
            // WHY IT IS STILL BOUNDED:
            //
            // the frames of the queue hold the buffers of the decoder (see
            // above). the multiplier is therefore small (2 by default), and
            // the depth of the queue is still smaller than the pool of the
            // decoder: 24 slots over the 8 blocks of the pool is the same
            // order as the depth that the reference uses.
            //
            // IT IS A KNOB (VP_QUEUE_DEPTH_MULT) so that the two depths can
            // be compared on the board with ONE build.
            {
                const char* env = std::getenv("VP_QUEUE_DEPTH_MULT");
                const int mult = (env != nullptr && env[0] != '\0') ? std::atoi(env) : 2;
                if (mult > 1) {
                    handle->m_max_pending *= static_cast<size_t>(mult);
                }
            }
        }

        // ------------------------------------------------------------------
        // the PRIORITY of the cameras of this model.
        // ------------------------------------------------------------------
        //
        // it is the policy of the deployment: it is set once, when the model
        // is acquired, and the merge uses it to serve the cameras in the
        // order of the deployment.
        if (!spec.channel_priority.empty()) {
            handle->set_channel_priority(spec.channel_priority);
            VP_INFO(vp_utils::string_format(
                "[model-registry] the model '%s' has %zu prioritised camera(s): "
                "they are served before the others when the batch is not full",
                spec.model_id.c_str(), spec.channel_priority.size()));
        }

        vp_model_entry entry;
        entry.spec = spec;
        entry.handle = handle;
        entry.refcount = 1;
        entry.alloc = alloc;
        m_models[spec.model_id] = entry;

        VP_INFO(vp_utils::string_format(
            "[model-registry] the model '%s' is registered: %d camera(s), batch %d",
            spec.model_id.c_str(), spec.camera_count, handle->m_batch_size));

        return handle;
    }

    // create the sessions of the models that have none yet.
    //
    // the application calls it when the set of the models is complete: the
    // scheduler can then give every model its final mask.
    void vp_model_registry::seal() {
        std::lock_guard<std::mutex> guard(m_mutex);
        for (auto& item : m_models) {
            if (item.second.handle != nullptr) {
                item.second.handle->ensure_session();
            }
        }
    }

    bool vp_model_registry::release_user(const std::string& model_id) {
        // ----------------------------------------------------------------
        // THE USER GIVES UP ITS USE OF THE MODEL.
        // ----------------------------------------------------------------
        //
        // the handle of a model is SHARED: the registry gives the SAME
        // handle to every node that watches the model.  the shutdown of the
        // handle makes it DEAD FOR EVERYBODY (push_frame() drops the
        // frames and the worker of every user wakes up with nothing to
        // do).
        //
        // it was a REAL defect (measured on the board):
        //
        //   - pipeline A and pipeline B watch the SAME model,
        //   - A is stopped,
        //   - B is DEAD: it publishes NOTHING any more, and no error is
        //     reported anywhere.
        //
        // the handle is therefore shut down ONLY when the LAST user is
        // gone, and the session of the npu is destroyed at the same time.
        // ----------------------------------------------------------------
        vp_model_handle_ptr dead;
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            auto it = m_models.find(model_id);
            if (it == m_models.end()) {
                // the model is not in the registry any more: the session is
                // already gone, and the handle is dead.
                return true;
            }
            if (it->second.refcount > 0) {
                it->second.refcount--;
            }
            if (it->second.refcount > 0) {
                // there are OTHER users: the handle must stay alive.
                //
                // this is the fix of the defect: the node that goes away
                // does NOT kill the model of the other pipelines.
                return false;
            }
            // the last user is gone: the session is destroyed and the cores
            // of the npu are given back.
            //
            // the destruction of the session frees the tcm blocks
            // IMMEDIATELY (measured: the pool goes back to 8/8 free right
            // after).
            dead = it->second.handle;
            it->second.handle.reset();
            m_models.erase(it);
        }

        // ----------------------------------------------------------------
        // THE LIVE SESSION OF THIS MODEL IS GONE (the defect E-98).
        // ----------------------------------------------------------------
        //
        // the map of the live allocations must not keep the mask of a
        // model whose session was destroyed: a test that reads it
        // afterwards would measure a session that does not exist any
        // more.
        {
            std::lock_guard<std::mutex> guard(m_bookkeeping_mutex);
            m_live_allocations.erase(model_id);
        }

        // the handle is shut down and the session is destroyed OUTSIDE of
        // the lock of the registry: the destruction is expensive, and the
        // registry is not reentrant.
        if (dead != nullptr) {
            dead->shutdown();
        }
        dead.reset();

        vp_ep_scheduler::instance().release(model_id);
        VP_INFO(vp_utils::string_format(
            "[model-registry] the model '%s' is released, its cores are free",
            model_id.c_str()));
        return true;
    }

    void vp_model_registry::release(const std::string& model_id) {
        // the handle of the model is taken OUT of the map BEFORE the lock is
        // released: the destruction of the session is expensive (it frees
        // the tcm blocks of the npu) and it must not be done while the
        // registry is locked.
        vp_model_handle_ptr dead;
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            auto it = m_models.find(model_id);
            if (it == m_models.end()) {
                return;
            }
            it->second.refcount--;
            if (it->second.refcount > 0) {
                return;
            }
            // the last user is gone: the session is destroyed and the cores
            // of the npu are given back.
            //
            // the destruction of the session frees the tcm blocks
            // IMMEDIATELY (measured: the pool goes back to 8/8 free right
            // after).
            dead = it->second.handle;
            it->second.handle.reset();
            m_models.erase(it);
        }

        // ----------------------------------------------------------------
        // THE LIVE SESSION OF THIS MODEL IS GONE (the defect E-98).
        // ----------------------------------------------------------------
        //
        // the map of the live allocations must not keep the mask of a
        // model whose session was destroyed: a test that reads it
        // afterwards would measure a session that does not exist any
        // more.
        {
            std::lock_guard<std::mutex> guard(m_bookkeeping_mutex);
            m_live_allocations.erase(model_id);
        }

        // the session is destroyed OUTSIDE of the lock.
        dead.reset();

        vp_ep_scheduler::instance().release(model_id);
        VP_INFO(vp_utils::string_format(
            "[model-registry] the model '%s' is released, its cores are free",
            model_id.c_str()));
    }

    size_t vp_model_registry::loaded_model_count() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return m_models.size();
    }

    // -------------------------------------------------------------------
    // session_failures -- every model whose session could not be created.
    // -------------------------------------------------------------------
    //
    // it walks the models of the registry, and not the nodes of a pipeline:
    // a cascade and an episodic model have no detector, and a check that
    // walked the detectors missed them (a broken vlm was accepted at the
    // start, and it failed on its first use).
    //
    // the reason is read from the HANDLE, which is the single source of
    // truth of the state of the session (see vp_model_handle::ensure_session).
    std::vector<std::pair<std::string, std::string>>
    vp_model_registry::session_failures() const {
        std::vector<std::pair<std::string, std::string>> failures;
        std::lock_guard<std::mutex> guard(m_mutex);
        for (const auto& item : m_models) {
            if (item.second.handle == nullptr) {
                continue;
            }
            const std::string error = item.second.handle->session_error();
            if (!error.empty()) {
                failures.emplace_back(item.first, error);
            }
        }
        return failures;
    }

    // -------------------------------------------------------------------
    // note_session_created -- it counts a REAL creation of a session.
    // -------------------------------------------------------------------
    //
    // it is called by the handle when its session is really built, and it
    // keeps the allocation that was given to the backend.
    //
    // WHY THE ALLOCATION IS KEPT HERE:
    //
    // the affinity of the cores of a session is PINNED at the creation:
    // the provider of the vendor takes
    // "SPACEMIT_EP_INTRA_THREAD_AFFINITY" when the session is built, and
    // it does not read it again.  the plan of the scheduler may change at
    // any time, but the LIVE session keeps the cores it was created with.
    //
    // keeping the allocation of the last creation is therefore the honest
    // measure of what a live session really uses.
    void vp_model_registry::note_session_created(const vp_ep_allocation& alloc) {
        // ----------------------------------------------------------------
        // THE LOCK IS NOT THE LOCK OF THE REGISTRY (the deadlock of the
        // 2026-12-01).
        // ----------------------------------------------------------------
        //
        // this function is called from ensure_session(), which is called
        // from seal() WHILE THE REGISTRY IS LOCKED, and from the creation
        // path.  locking the registry here was a SELF deadlock: the
        // mutex of the registry is NOT recursive, and the run hung on
        // the deterministic path "the application seals the registry".
        //
        // the bookkeeping has its own lock, and it is never taken while
        // the registry or the creation are held.
        std::lock_guard<std::mutex> guard(m_bookkeeping_mutex);
        m_session_creations++;
        m_live_allocation = alloc;
        // ----------------------------------------------------------------
        // THE SAME ALLOCATION, KEYED BY THE MODEL (the defect E-98).
        // ----------------------------------------------------------------
        //
        // the global slot above is the LAST creation in the whole
        // registry, and a test that reads it to know the mask of ONE
        // model reads the state of ANOTHER model when that other model
        // was created later.
        //
        // the map is the reliable answer: it is keyed by the id of the
        // model, and it can only be written by the creation of the
        // session of THAT model.
        m_live_allocations[alloc.model_id] = alloc;
    }

    // -------------------------------------------------------------------
    // the ALLOCATION OF THE LIVE SESSION OF ONE MODEL (the defect E-98).
    // -------------------------------------------------------------------
    //
    // it is the allocation that was really given to the backend when the
    // session of THAT model was created.
    //
    // it is the honest measure of the requirement 2-3: the plan of the
    // scheduler can be replanned at any time, but the live session keeps
    // the cores it was created with.
    bool vp_model_registry::live_allocation_of(const std::string& model_id,
                                               vp_ep_allocation& out) const {
        std::lock_guard<std::mutex> guard(m_bookkeeping_mutex);
        const auto it = m_live_allocations.find(model_id);
        if (it == m_live_allocations.end()) {
            return false;
        }
        out = it->second;
        return true;
    }

    // -------------------------------------------------------------------
    // simulate_live_repin -- the MUTATION HARNESS OF THE LIVE SESSION
    // (the defect E-98, TEST ONLY).
    // -------------------------------------------------------------------
    //
    // WHAT IT DOES:
    //
    // it OVERWRITES the allocation of the live session of a model with
    // the CURRENT PLAN of the scheduler: it simulates a framework that
    // DOES re-apply a new affinity to a running session.
    //
    // WHY IT IS NEEDED:
    //
    // the assertion that compares the mask of the live session with the
    // mask of the plan is EXPECTED TO FAIL on the real code: the vendor
    // library pins the affinity at the creation of the session and does
    // not read it again, so the live session does NOT follow the plan.
    //
    // an assertion that is EXPECTED to fail cannot be trusted blindly: it
    // might be failing for the WRONG reason (a typo, a race, a broken
    // read-back).  this hook proves that the assertion CAN pass: when the
    // live session really follows the plan, the assertion passes.
    //
    // it is a NO-OP unless the environment variable VP_MUTATE_DYNAMIC is
    // "Y4".
    void vp_model_registry::simulate_live_repin(const std::string& model_id) {
        const char* env = std::getenv("VP_MUTATE_DYNAMIC");
        if (env == nullptr || std::strcmp(env, "Y4") != 0) {
            return;
        }
        vp_ep_allocation plan;
        if (!vp_ep_scheduler::instance().allocation_of(model_id, plan)) {
            return;
        }
        std::lock_guard<std::mutex> guard(m_bookkeeping_mutex);
        auto it = m_live_allocations.find(model_id);
        if (it == m_live_allocations.end()) {
            return;
        }
        VP_WARN(vp_utils::string_format(
            "[model-registry] MUTATION Y4: the live session of '%s' is "
            "re-pinned on the plan '%s' (the real code does NOT do this)",
            model_id.c_str(), plan.affinity.c_str()));
        it->second = plan;
    }

    size_t vp_model_registry::live_session_count() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return live_session_count_locked();
    }

    // -------------------------------------------------------------------
    // the number of the REAL creations of a session.
    // -------------------------------------------------------------------
    //
    // WHY IT IS A COUNTER AND NOT A COUNT OF THE HANDLES:
    //
    // the handles exist as soon as the models are declared, and their
    // number never changes: an assertion on it is ALWAYS true, and it is
    // the kind of assertion that gives the false assurance that the
    // constraint is watched (the negative control of the 2026-12-01 found
    // exactly that in the executor of the S4 group).
    //
    // the counter counts the creations that REALLY happened: it is
    // incremented once per successful create_session().
    int64_t vp_model_registry::session_creation_count() const {
        // the lock is the one of the BOOKKEEPING (see note_session_created):
        // the readers must not nest inside the lock of the registry.
        std::lock_guard<std::mutex> guard(m_bookkeeping_mutex);
        return m_session_creations;
    }

    // -------------------------------------------------------------------
    // the ALLOCATION OF THE LIVE SESSION.
    // -------------------------------------------------------------------
    //
    // it is the allocation that was given to the backend when the session
    // was created.  it is NOT the current plan of the scheduler: the
    // affinity of the cores of a session is PINNED at the creation, and
    // the plan may change without the live session following it.
    //
    // WHY IT MATTERS:
    //
    // it is the honest answer to the requirement 2-3 of the user.  the
    // plan of the scheduler can be replanned at any time, but a live
    // session keeps the cores it was created with, and the framework has
    // NO path that re-applies a new affinity to a live session.
    //
    // the difference between the two numbers is therefore the MEASURE of
    // what a dynamic change of the number of the cores really does.
    vp_ep_allocation vp_model_registry::live_allocation() const {
        // the lock is the one of the BOOKKEEPING (see note_session_created):
        // the readers must not nest inside the lock of the registry.
        std::lock_guard<std::mutex> guard(m_bookkeeping_mutex);
        return m_live_allocation;
    }

    size_t vp_model_registry::live_session_count_locked() const {
        size_t count = 0;
        for (const auto& item : m_models) {
            if (item.second.handle != nullptr && item.second.handle->session_ready()) {
                count++;
            }
        }
        return count;
    }

    std::string vp_model_registry::report() const {
        std::lock_guard<std::mutex> guard(m_mutex);

        std::string result;
        result += "=== the model registry ===\n";
        result += vp_utils::string_format(
            "  %zu model(s) loaded, %zu session(s) alive\n",
            m_models.size(), live_session_count_locked());
        for (const auto& item : m_models) {
            const auto& h = item.second.handle;
            const auto& a = item.second.alloc;
            result += vp_utils::string_format(
                "    %-24s users=%-3d cameras=%-3d cores=%-20s threads=%d batch=%d\n",
                item.first.c_str(), item.second.refcount, item.second.spec.camera_count,
                a.affinity.empty() ? "(cpu)" : a.affinity.c_str(),
                a.intra_op_threads, h != nullptr ? h->batch_size() : a.batch_size);
        }
        return result;
    }
}
