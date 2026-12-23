#pragma once

#include <atomic>
#include <condition_variable>
#include <deque>
#include <map>
#include <memory>
#include <mutex>
#include <string>
#include <vector>

#include "vp/nodes/vp_infer_backend.h"
#include "vp/nodes/vp_ep_scheduler.h"
#include "vp/objects/vp_frame_meta.h"

/*
* ############################################################################
* vp_model_registry.h
*
* the CENTRAL registry of the inference models of a pipeline.
*
* ############################################################################
* WHY:
*
* a multi camera pipeline that runs several algorithms has a LOT of sessions
* and a LOT of copies of the SAME model:
*
*     cameraA = yolo_1 + yolo_2
*     cameraB = yolo_2 + yolo_3 + yolo_4
*     ...
*
* the naive implementation creates ONE SESSION PER (camera, model) PAIR: 10
* pairs mean 10 sessions of the SAME model, 10 sets of tcm blocks, 10 sets of
* kernels loaded in the npu, and 10 caller threads that SPIN while they wait
* for the npu.
*
* the measurements on the spacemit k3 (the FINDINGS of the epwork folder):
*
*   - 10 sessions of one model, one caller each:
*       96.1 img/s, AI 91%, HOST 5.82 cores
*   - 1 session of the same model, batch of 5, one caller:
*       103.3 img/s, AI 98%, HOST 1.00 core
*
* the throughput is the SAME, but the host cpu is divided by 5. the reason is
* that the caller of the vendor provider SPINS while the npu computes: the
* number of the spinning threads is the number of the cores of the host that
* the pipeline burns.
*
* the registry is the answer: there is ONE session PER MODEL, and the frames
* of the cameras that watch the model are MERGED into the batch axis of that
* session.
*
* THE CONTRACT OF THE REGISTRY:
*
*   - the registry OWNS the sessions. a node does not create a session: it
*     asks the registry for the model and gets a HANDLE.
*   - the registry REFCOUNTS the handles: the session is destroyed when the
*     last node that uses the model releases it.
*   - the registry gives the SAME session to the nodes that share the model,
*     and it guarantees that the cores of the npu are allocated ONCE.
*
* ############################################################################
*/
namespace vp_nodes {

    // the handle of a model.
    //
    // it is what a node holds. it is a shared pointer: the copies of it
    // share the same session.
    class vp_model_handle;
    using vp_model_handle_ptr = std::shared_ptr<vp_model_handle>;

    // the description of a model, given by the application.
    //
    // the application NEVER gives a core mask: the registry asks the
    // scheduler for the cores of the model and the mask is an internal
    // detail of the session.
    struct vp_model_spec {
        // the id of the model: the KEY of the registry. two cameras that
        // watch the same algorithm MUST use the same id.
        std::string model_id;

        // the path of the onnx model.
        std::string model_path;

        // the configuration of the model (the json of videopipe).
        std::string model_config_path;

        // the labels of the model.
        std::string labels_path;

        // the size of the input of the network.
        int input_width = 640;
        int input_height = 640;

        // the number of the cameras that watch the model.
        //
        // it is only a WEIGHT: the registry uses it to give the model its
        // share of the npu. it is not a limit.
        int camera_count = 1;

        // the batch of the model.
        //
        // it must be the batch of the MODEL FILE: the npu provider of the
        // vendor does NOT support a dynamic batch (the batch dimension is
        // pinned by the first run of the session).
        //
        // 1 means "the model is not a batched one".
        int batch_size = 1;

        // the backend and its configuration.
        vp_infer_backend_type backend_type = vp_infer_backend_type::ONNXRUNTIME;
        vp_infer_backend_config backend_config;

        // the preprocessing.
        float scale = 1.0f;
        cv::Scalar mean = cv::Scalar();
        cv::Scalar std = cv::Scalar(1, 1, 1, 1);
        bool swap_rb = true;

        // ----------------------------------------------------------------
        // the RESERVATION of the cores.
        // ----------------------------------------------------------------
        //
        // it is for the models that run from time to time (a vlm).
        //
        // when it is greater than ZERO, the model RESERVES that many cores
        // of the npu. the reservation is a PRIORITY and not a LOCK: the
        // cores are shared with the other models (they are used by the
        // detectors all the time), and the reserved model takes them when
        // it runs.
        //
        // the number of the cores is a SEMANTIC parameter: the application
        // never writes a core mask.
        //
        // WHY IT MATTERS:
        //
        // the affinity of the cores is fixed at the creation of the
        // session, and a session that does not submit any work uses no
        // npu core (measured). so the cores of a reserved model are NOT
        // wasted while it is idle, and its session never has to be
        // recreated (the "hot start": 500 ms of creation, 111 ms of first
        // inference, 130 ms of destruction).
        int reserved_cores = 0;

        // the MAXIMUM number of the npu cores this model may use (0 when
        // there is no limit).
        //
        // WHY IT EXISTS:
        //
        // the npu of the k3 is a set of spines that the provider
        // synchronises: a session that drives more cores than its model can
        // feed is SLOWER, not faster (measured: a batch of five pictures on
        // eight cores takes 57ms, the same batch on two cores takes 33ms,
        // and the extra cores SPIN while they wait).
        //
        // the caller that knows the shape of its model declares the limit,
        // the scheduler honours it.
        int max_cores = 0;

        // ----------------------------------------------------------------
        // the PRIORITY of the cameras of this model.
        // ----------------------------------------------------------------
        //
        // it is the ORDER in which the cameras are served when the merge
        // builds a batch. the cameras with a HIGHER priority are served
        // FIRST, and the cameras of the SAME priority keep the rotating
        // fairness.
        //
        // WHY IT EXISTS:
        //
        // the merge is fair by default (every camera gets its slot, and the
        // order rotates so that no camera is starved). that is the right
        // default, but a deployment that has ONE camera that matters (a
        // safety camera, the gate of a site) needs that camera to be
        // served BEFORE the others when the batch is not big enough for one
        // frame per camera.
        //
        // it is a MAP and not a number: the priority is a property of the
        // CHANNEL (the camera), and the cameras that are not declared have
        // the DEFAULT priority (0).
        //
        // it is only used when the batch is NOT big enough for one frame
        // per camera: when the batch is full, every camera has its slot and
        // the priority changes nothing.
        std::map<int, int> channel_priority;

        // ----------------------------------------------------------------
        // the PRIORITY of the MODEL (the gap G-17).
        // ----------------------------------------------------------------
        //
        // it is the ORDER in which this model competes for the npu against
        // the OTHER models. a model with a HIGHER priority is served
        // FIRST: it takes the first cores of the npu, and it keeps a core
        // of its own when the npu is oversubscribed.
        //
        // WHY IT IS SEPARATE FROM channel_priority:
        //
        // channel_priority is the priority of a CAMERA inside ONE model:
        // it decides the order of the cameras when the merge builds the
        // batch. model_priority is the priority of the MODEL among the
        // models: it decides who gets the npu when they all want it.
        //
        // the two are ORTHOGONAL: a deployment may have a critical camera
        // of a background model (a channel priority), and a background
        // camera of a critical model (a model priority).
        //
        // IT IS 0 BY DEFAULT:
        //
        // 0 is the DEFAULT priority, and the default order of the models
        // is then the historical one: the weight (the number of the
        // cameras). so the behaviour of the existing deployments does NOT
        // change, and the priority is OPT-IN.
        //
        // IT IS A POLICY AND NOT A GUARANTEE:
        //
        // the npu is the bottleneck: the priority decides the ORDER, and
        // not the throughput. a model of a low priority is not starved by a
        // model of a high priority (the sum of the allocations always
        // fits), but it gets a smaller share of the npu.
        int model_priority = 0;
    };

    // the registry of the models of a process.
    class vp_model_registry {
    public:
        // the registry of the process.
        static vp_model_registry& instance();

        // get the handle of a model.
        //
        // the first call creates the session, the next ones return the same
        // one. the number of the callers of a model is counted: the session
        // is destroyed when the last one releases it.
        //
        // it NEVER returns nullptr: when the model cannot be loaded, the
        // handle it returns is NOT usable and the node degrades gracefully
        // (the frames go through without any target).
        vp_model_handle_ptr acquire(const vp_model_spec& spec);

        // ----------------------------------------------------------------
        // seal the registry.
        // ----------------------------------------------------------------
        //
        // create the sessions of the models that have none yet.
        //
        // the application calls it when it has declared ALL of its models:
        // the scheduler can then give every model its final mask (the
        // cores of the npu are shared between the models in the proportion
        // of the cameras they watch).
        //
        // it is OPTIONAL: the sessions are also created automatically the
        // first time a model is used. sealing them early is better: the
        // masks are then the final ones.
        void seal();

        // create the session of a model.
        //
        // it is called by vp_model_handle::ensure_session().
        std::shared_ptr<vp_infer_backend> create_session(
            const vp_model_spec& spec,
            const vp_ep_allocation& alloc,
            std::string& error);

        // release a model.
        //
        // it is called by the handle itself when it is destroyed: the
        // application does not have to do anything.
        void release(const std::string& model_id);

        // ----------------------------------------------------------------
        // release_user -- a user of a model gives up its use of it.
        // ----------------------------------------------------------------
        //
        // it is called by the destructor of a node that watches the model.
        //
        // THE SHUTDOWN OF THE HANDLE HAPPENS ONLY WHEN THE LAST USER IS
        // GONE:
        //
        // the handle of a model is SHARED between the nodes that watch it
        // (one session for N cameras), and the shutdown of the handle
        // makes it DEAD FOR EVERYBODY (the frames are dropped and the
        // worker wakes up with nothing to do).
        //
        // it was a REAL defect (measured on the board):
        //
        //   - pipeline A and pipeline B watch the SAME model,
        //   - A is stopped,
        //   - B is DEAD: it publishes NOTHING any more, and no error is
        //     reported anywhere.
        //
        // the counter of the users is therefore decremented here, and the
        // handle is shut down ONLY when the counter reaches zero.
        //
        // it returns true when the handle was really shut down (the caller
        // was the last one).
        bool release_user(const std::string& model_id);

        // the number of the models that are loaded.
        size_t loaded_model_count() const;

        // ----------------------------------------------------------------
        // the models whose session could NOT be created.
        // ----------------------------------------------------------------
        //
        // it is the answer of seal() that the application can READ: the id
        // of every model whose session failed, with the reason.
        //
        // WHY IT IS ON THE REGISTRY AND NOT ON A NODE:
        //
        // the failure belongs to the HANDLE, and the handle is shared by
        // every node that watches the model -- and some models have no
        // node of the frame path at all (a cascade, an episodic model).  a
        // check that walks the list of the DETECTORS therefore misses them
        // entirely: a broken cascade or a broken vlm passed the check of
        // start() and failed silently on its first use.
        //
        // the registry is the only place that knows EVERY model, so the
        // check of the pipeline reads the answer from here.
        std::vector<std::pair<std::string, std::string>> session_failures() const;

        // the number of the sessions that are alive.
        size_t live_session_count() const;

        // ----------------------------------------------------------------
        // note_session_created -- it counts a REAL creation of a session.
        // ----------------------------------------------------------------
        //
        // it is called by the handle when its session is built, and it
        // keeps the allocation that was given to the backend: it is the
        // allocation of the LIVE session (the affinity of the cores of a
        // session is pinned at the creation).
        void note_session_created(const vp_ep_allocation& alloc);

        // ----------------------------------------------------------------
        // the ALLOCATION OF THE LIVE SESSION OF ONE MODEL.
        // ----------------------------------------------------------------
        //
        // it is the allocation that was given to the BACKEND when the
        // session of THAT MODEL was created, and NOT the current plan of
        // the scheduler.
        //
        // WHY IT IS PER MODEL AND NOT THE GLOBAL SLOT (the defect E-98):
        //
        // "live_allocation()" is ONE global slot: it holds the allocation
        // of the LAST session that was created in the WHOLE registry.  it
        // is therefore NOT the mask of the model under test: a session
        // created later (for another model, or for the same model)
        // OVERWRITES it.
        //
        // the consequence was a VACUOUS assertion: the check compared
        // the plan of the model with the global slot, and the two were
        // EQUAL whenever a session had been created in between, whatever
        // the plan was.  it PASSED on the board even when the live session
        // was really running on a different set of cores.
        //
        // this accessor is keyed by the model, so it cannot be
        // overwritten by another model.
        //
        // it returns false when the model has no live session.
        bool live_allocation_of(const std::string& model_id,
                                vp_ep_allocation& out) const;

        // ----------------------------------------------------------------
        // simulate_live_repin -- the MUTATION HARNESS OF THE LIVE SESSION
        // (TEST ONLY, the defect E-98).
        // ----------------------------------------------------------------
        //
        // it simulates a framework that DOES re-apply a new affinity to a
        // running session: the live allocation of the model is overwritten
        // with the current plan of the scheduler.
        //
        // it is a NO-OP unless the environment variable VP_MUTATE_DYNAMIC
        // is "Y4".
        //
        // WHY IT EXISTS:
        //
        // the assertion that compares the mask of the live session with
        // the mask of the plan is EXPECTED TO FAIL on the real code (the
        // vendor pins the affinity at the creation of the session).  an
        // assertion that is expected to fail must be PROVEN capable of
        // passing, or it might be failing for the wrong reason.
        void simulate_live_repin(const std::string& model_id);

        // ----------------------------------------------------------------
        // the number of the REAL CREATIONS of a session.
        // ----------------------------------------------------------------
        //
        // WHY IT EXISTS (the negative control of the 2026-12-01):
        //
        // the assertion S4-1-a of the scenario matrix is "the change of
        // the number of the cores did NOT rebuild the session".  the
        // obvious measure, "live_session_count()", counts the HANDLES of
        // the models: a handle exists as soon as the model is declared,
        // and the count NEVER changes, whatever the code does.  an
        // assertion on it is a VACUOUS one: it always passes, and a check
        // that always passes gives the false assurance that the
        // constraint is watched.
        //
        // this counter counts the ACTUAL creations of a session (the
        // call of create_session() that succeeded).  if the number of the
        // cores changes and the counter grows, the session was rebuilt.
        //
        // it is a COUNTER, and not a log: the logger is asynchronous, and
        // a log that is written by another thread cannot be read back
        // reliably.
        int64_t session_creation_count() const;

        // ----------------------------------------------------------------
        // the ALLOCATION OF THE LIVE SESSION.
        // ----------------------------------------------------------------
        //
        // it is the allocation that was given to the BACKEND when the
        // session was created, and NOT the current plan of the
        // scheduler.
        //
        // WHY IT MATTERS (the finding of the 2026-12-01):
        //
        // the affinity of the cores of a session is PINNED at the
        // creation: the provider of the vendor takes
        // "SPACEMIT_EP_INTRA_THREAD_AFFINITY" when the session is built,
        // and it does NOT read it again.  a change of the plan of the
        // scheduler therefore does NOT change the cores that a LIVE
        // session really uses.
        //
        // the two numbers are therefore DIFFERENT, and the difference is
        // the honest answer to the question of the requirement 2-3 of the
        // user ("the next inference can use 4 cores"): the PLAN can
        // change at any time, but the live session keeps its cores until
        // it is recreated.
        //
        // it is empty when the session does not exist yet.
        vp_ep_allocation live_allocation() const;

        // the report of the registry: it is logged and it is the answer to
        // the questions of the user of the pipeline.
        std::string report() const;

        // the scheduler of the npu.
        vp_ep_scheduler& scheduler() {
            return vp_ep_scheduler::instance();
        }

    private:
        vp_model_registry() = default;

        // the state of ONE model of the registry.
        struct vp_model_entry {
            vp_model_spec spec;
            vp_model_handle_ptr handle;
            // the number of the users of the model.
            int refcount = 0;
            // the allocation of the cores of the npu for this model.
            vp_ep_allocation alloc;
        };

        mutable std::mutex m_mutex;
        std::map<std::string, vp_model_entry> m_models;

        // ----------------------------------------------------------------
        // the number of the REAL creations of a session.
        // ----------------------------------------------------------------
        //
        // it counts the creations that REALLY happened (the successful
        // calls of create_session()), and NOT the handles: the number of
        // the handles never changes, and an assertion on it is a VACUOUS
        // one (see session_creation_count()).
        // it is guarded by m_bookkeeping_mutex (NOT by m_mutex: see the
        // comment of m_bookkeeping_mutex below).
        mutable int64_t m_session_creations = 0;

        // ----------------------------------------------------------------
        // the ALLOCATION OF THE LIVE SESSION (the last one that was built).
        // ----------------------------------------------------------------
        //
        // it is the allocation that was given to the backend, and NOT the
        // current plan of the scheduler: the affinity of the cores of a
        // session is PINNED at the creation.
        //
        // it is the honest measure of the requirement 2-3 of the user.
        //
        // it is guarded by m_bookkeeping_mutex.
        mutable vp_ep_allocation m_live_allocation;

        // ----------------------------------------------------------------
        // the ALLOCATION OF THE LIVE SESSION, PER MODEL (the defect E-98).
        // ----------------------------------------------------------------
        //
        // it is the map of the allocation that was really given to the
        // backend, keyed by the id of the model.
        //
        // WHY IT EXISTS:
        //
        // the global slot "m_live_allocation" holds the LAST creation in
        // the WHOLE registry, and a test that compares the plan of ONE
        // model with it is comparing the plan with a state that another
        // model may have overwritten: the assertion is then VACUOUS.
        //
        // it is guarded by m_bookkeeping_mutex, like the counter and the
        // global slot.
        mutable std::map<std::string, vp_ep_allocation> m_live_allocations;


        // ----------------------------------------------------------------
        // the lock of the BOOKKEEPING of the creations.
        // ----------------------------------------------------------------
        //
        // it guards the counter of the creations and the allocation of the
        // live session, and NOTHING ELSE.
        //
        // WHY IT IS NOT THE LOCK OF THE REGISTRY (the deadlock of the
        // 2026-12-01):
        //
        // the registry has TWO locks, and they must never be nested the
        // wrong way round:
        //
        //   - m_mutex          : the MAP of the models (the registry)
        //   - m_creation_mutex : the CREATION of the sessions (the vendor)
        //
        // the paths that use them are:
        //
        //   seal()               holds m_mutex         -> ensure_session()
        //   ensure_session()     holds m_creation_mutex -> create_session()
        //   note_session_created() held m_mutex        <-- THE CYCLE
        //
        // the cycle was a REAL deadlock, and it was not a rare race: it
        // was a SELF deadlock on the deterministic path "the application
        // seals the registry", which EVERY sample does before it starts
        // its sources.  the board waited forever for a mutex that could
        // never be released, and every case of the matrix timed out.
        //
        // the bookkeeping therefore has its OWN lock, and it is taken by
        // the two functions that write it and by the two that read it,
        // and by NOTHING else.  it is never held while the registry or
        // the creation are held, and it never holds them: the cycle is
        // impossible.
        //
        // it is cheap: the counter is written ONCE per session (a few
        // times per run), and it is read a few times.
        mutable std::mutex m_bookkeeping_mutex;

        // ----------------------------------------------------------------
        // the lock of the creation of the sessions.
        // ----------------------------------------------------------------
        //
        // the creation of a session is SERIALIZED.
        //
        // WHY:
        //
        // the vendor provider of the npu has a GLOBAL state: the driver
        // loads the kernels and it configures the tcm blocks of the whole
        // board. the measurement on the k3 is clear: when FIVE sessions are
        // created at the SAME TIME with the masks 8;9, 10;11, 12;13, 14
        // and 15, only the LAST one works on its own core: the four
        // others fall back on the host, and the npu is used at 12% while
        // the host burns 5.9 cores.
        //
        // when the sessions are created ONE AFTER THE OTHER, each one
        // takes the tcm blocks and the cores of its mask, and the npu is
        // used at 94% with 2.4 cores of the host.
        //
        // the lock is held during the creation (500 ms per session): it is
        // a cost of the STARTUP, and it is the price of a npu that is
        // really used.
        std::mutex m_creation_mutex;

        // the number of the sessions that are alive.
        //
        // it is the version WITHOUT the lock: it is called by report(),
        // which already holds the lock.
        size_t live_session_count_locked() const;

        friend class vp_model_handle;
    };

    // the handle of a model.
    //
    // it holds the backend (the session) and the queues of the frames that
    // wait for it.
    class vp_model_handle {
    public:
    public:
        // the handle is created by the registry only.
        //
        // it is public because it is built with std::make_shared, which does
        // not go through the friendship of the class. the handle is never
        // created by the application: the application takes it from the
        // registry.
        vp_model_handle() = default;

        ~vp_model_handle();

        // the backend of the model: it is the session.
        //
        // it is null when the model failed to load.
        std::shared_ptr<vp_infer_backend> backend() const {
            return m_backend;
        }

        // true when the model is usable.
        // the model is usable.
        //
        // it does NOT create the session: the creation is done by the
        // worker, not by the video path (it takes 500 ms, the creation
        // loads the kernels in the npu).
        bool valid() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_backend != nullptr && m_backend->valid();
        }

        // the id of the model.
        const std::string& model_id() const {
            return m_spec.model_id;
        }

        // the batch of the model.
        int batch_size() const {
            return m_batch_size;
        }

        // the allocation of the cores of the npu for this model.
        const vp_ep_allocation& allocation() const {
            return m_allocation;
        }

        // the number of the frames that are waiting for the model.
        size_t pending_count() const;

        // the session of the model is ready.
        //
        // it does NOT create the session: it only tells whether it is
        // there.
        bool session_ready() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_session_state == vp_session_state::READY;
        }

        // ----------------------------------------------------------------
        // the REASON of the failure of the creation of the session.
        // ----------------------------------------------------------------
        //
        // it is EMPTY when the session is ready.
        //
        // WHY IT EXISTS:
        //
        // the creation of the session is LAZY: it happens when the model
        // is first used, and not when the pipeline is built.  a model
        // whose path is wrong is therefore discovered LATE, and the
        // application of the third party must be told WHY.
        //
        // it is the message of the last failure of the creation, and it is
        // the raw material of the error ModelLoadFailed of the public api.
        std::string session_error() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_session_error;
        }

        // ----------------------------------------------------------------
        // the creation of the session.
        // ----------------------------------------------------------------
        //
        // the session is created the first time the model is used: the mask
        // of the cores of a model depends on the other models, and the
        // application must have declared all of them.
        //
        // it is called automatically by push_frame() and by take_batch(),
        // the application does not have to call it.
        void ensure_session();

        // ----------------------------------------------------------------
        // the QUEUE of the frames that wait for the model.
        // ----------------------------------------------------------------
        //
        // the frames of the cameras that watch the model are pushed here,
        // and the worker of the model takes them BY BATCH: it waits until it
        // has batch_size frames (or until the waiting time is over), and it
        // runs ONE inference for the whole batch.
        //
        // it is the merge that makes the batching possible.
        // ----------------------------------------------------------------
        void push_frame(std::shared_ptr<vp_objects::vp_frame_meta> meta);

        // ----------------------------------------------------------------
        // the ADMISSION of a frame: the gate of the pressure of the queue.
        // ----------------------------------------------------------------
        //
        // it is the DECISION of the pressure, taken ATOMICALLY with the
        // push: the frame is pushed in the queue and TRUE is returned, or it
        // is DROPPED and FALSE is returned.
        //
        // THE RULE:
        //
        // the frame is dropped ONLY when BOTH conditions hold:
        //
        //   1. the queue already holds enough frames to fill the next batch
        //      (the npu has enough work to do: this frame would only make
        //      the backlog older), and
        //   2. the camera of the frame is ALREADY represented in the queue
        //      (the camera already has a frame that waits for the npu: this
        //      frame would be a SECOND frame of a camera that is already
        //      served).
        //
        // WHY THE SECOND CONDITION IS NEEDED:
        //
        // the cameras push their frames in a ROUND ROBIN, and the condition 1
        // ALONE starves the cameras with the high numbers: they always
        // arrive when the queue is full, and they are always the ones that
        // are dropped. with 8 cameras and a batch of 5, the cameras 5, 6
        // and 7 would NEVER be inferred (their boxes would jump and their
        // class names would disappear).
        //
        // the condition 2 makes the gate FAIR: the camera that is NOT in the
        // queue ALWAYS gets its frame in, so that the merge can give it a
        // slot (the merge visits the cameras in a rotating order, see
        // take_batch).
        bool push_frame_if_admitted(std::shared_ptr<vp_objects::vp_frame_meta> meta);

        // take a batch of the frames that wait for the model.
        //
        // it waits until:
        //   - the batch is full (or MIN_FRAMES frames are there), or
        //   - the timeout is over (the pipeline must not wait for a camera
        //     that is late: a partial batch is always better than a late
        //     one).
        //
        // it returns an empty vector when the model is destroyed.
        //
        // IT TAKES THE FRESHEST FRAME OF EACH CAMERA FIRST:
        //
        // the frames of the cameras are pushed in ONE queue, and the queue
        // is a FIFO: the frames that are taken are REMOVED from the queue
        // (the queue holds the frames that have not been inferred yet).
        //
        // the merge takes ONE frame PER CAMERA first (the FRESHEST of each
        // one), and fills the remaining slots with the oldest frames that
        // are left. a camera that is not in the batch keeps the results of
        // its PREVIOUS detection (or none at all), and that is the normal
        // behaviour of a live stream whose detection is slower than its
        // frames: picking the oldest frames would systematically starve the
        // slowest camera, because its frames are the ones that have been
        // waiting the longest.
        //
        // the cameras are visited in a ROTATING order: the next batch starts
        // after the camera that was served last, so no camera can be
        // starved (a fixed order would give the cameras with the low
        // numbers every slot of every batch).
        //
        // the batch axis is a MERGE AXIS: the batch can hold several frames
        // of the SAME camera. that is CORRECT, because the results are
        // routed back to the frames by their index in the batch
        // (real_frames[i]), and not by the camera.
        //
        // THE MINIMUM NUMBER OF FRAMES:
        //
        // it is the number of frames the caller is willing to wait for.
        // the default (0) means "wait for the FULL batch": the batch is
        // the one that amortizes the fixed cost of a submission of the npu
        // over the biggest number of pictures.
        //
        // a smaller number is used by the caller when the npu is the
        // BOTTLENECK: the queue is never empty, and waiting for the last
        // frames of the batch would let the npu idle for nothing. it is
        // the difference between "the npu works 59ms and waits 40ms" and
        // "the npu works 59ms and waits 0ms".
        std::vector<std::shared_ptr<vp_objects::vp_frame_meta>> take_batch(
            int timeout_ms, int min_frames = 0);

        // ----------------------------------------------------------------
        // the PRIORITY of the channels of this model.
        // ----------------------------------------------------------------
        //
        // it is the ORDER in which the cameras are served when the merge
        // builds a batch: the cameras with a HIGHER priority are served
        // FIRST, and the cameras of the SAME priority keep the rotating
        // fairness (see take_batch).
        //
        // WHY IT EXISTS:
        //
        // the merge is fair by default: every camera gets its slot, and the
        // order rotates so that no camera is ever starved. that is the right
        // default, but a deployment that has ONE camera that matters (a
        // safety camera, the gate of a site) needs that camera to be
        // served BEFORE the others when the batch is not big enough for one
        // frame per camera.
        //
        // it is a MAP and not a number: the priority is a property of the
        // CHANNEL (the camera), and the cameras that are not declared have
        // the DEFAULT priority (0).
        //
        // it is set ONCE, when the model is acquired: it is the policy of
        // the deployment, and not a runtime knob.
        void set_channel_priority(const std::map<int, int>& priority) {
            m_channel_priority = priority;
        }

        // the priority of the channels of this model.
        const std::map<int, int>& channel_priority() const {
            return m_channel_priority;
        }

        // the priority of a channel (0 when it is not declared).
        int priority_of(int channel) const {
            const auto it = m_channel_priority.find(channel);
            return (it == m_channel_priority.end()) ? 0 : it->second;
        }

        // stop the queue: the pending frames are released and the waiters
        // are woken up.
        //
        // IT MUST BE CALLED ONLY BY THE OWNER OF THE HANDLE.
        //
        // WHY:
        //
        // the handle of a model is SHARED: the registry gives the SAME
        // handle to every node that watches the model (that is the point
        // of the registry: one session for N cameras), and it counts the
        // users (see the refcount of the registry).
        //
        // a shutdown() sets m_stopped, and m_stopped makes the handle
        // DEAD FOR EVERYBODY: push_frame() drops the frames, take_batch()
        // returns an empty batch, and the worker of every node that shares
        // the handle wakes up with nothing to do.
        //
        // it was a REAL defect (measured on the board):
        //
        //   - pipeline A and pipeline B watch the SAME model,
        //   - A is stopped,
        //   - B is DEAD: it publishes nothing any more, and no error is
        //     reported anywhere.
        //
        // the destructor of a node therefore asks the REGISTRY whether it
        // is the last user, and only the last user shuts the handle down
        // (see vp_model_registry::release_user).
        void shutdown();

        // ----------------------------------------------------------------
        // the QUIESCENCE of the session (the defect F-32).
        // ----------------------------------------------------------------
        //
        // it waits for the work that the execution provider has ENQUEUED to
        // be really over, so that the session (and the memory of the npu
        // that it owns) can be destroyed safely.
        //
        // WHY IT IS A SEPARATE METHOD AND NOT A PART OF shutdown():
        //
        // the destructor of the handle calls shutdown(), and the registry
        // calls it too when the last user is gone.  the first call sets the
        // flag 'm_stopped' and the second one returned early: the
        // quiescence was therefore SKIPPED in the case that matters (the
        // destruction of the session), and the npu was still running its
        // kernel when its memory was freed (the SIGSEGV inside
        // libspacemit_ep.so).
        //
        // it is idempotent on the backend side: the wait of the npu is
        // cheap when nothing is in flight.
        void quiesce_session();

        // ----------------------------------------------------------------
        // IS THE HANDLE STILL ALIVE?
        // ----------------------------------------------------------------
        //
        // a node whose handle was shut down by another one must DEGRADE
        // GRACEFULLY: it must not push the frames into a dead queue, and
        // it must not wait for a batch that will never come.
        bool stopped() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_stopped;
        }

        // the number of the frames that were dropped because the queue was
        // full.
        int64_t dropped_frames() const {
            return m_dropped.load();
        }

        // the number of the batches that were run.
        int64_t batch_count() const {
            return m_batches.load();
        }

        // the number of the frames that were inferred.
        int64_t inferred_frames() const {
            return m_inferred.load();
        }

        // ----------------------------------------------------------------
        // the MEASUREMENT of the starvation (the gap G-13).
        // ----------------------------------------------------------------
        //
        // a camera is STARVED when it had frames waiting at the moment of
        // a merge, and the merge took NONE of them.
        //
        // the counters are the PROOF that the priority is bounded: a
        // deployment that declares a priority must keep the critical
        // camera fast AND keep the other cameras served.
        std::map<int, int64_t> starvation_by_channel() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_starved_by_channel;
        }

        std::map<int, int64_t> eligible_by_channel() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_eligible_by_channel;
        }

        // the number of the slots of the batch that were taken by the
        // freshest frame of a camera (the phase 1), and the number of the
        // slots that were taken by the fill of the leftover frames (the
        // phase 2).
        int64_t slots_phase_one() const {
            return m_slots_phase_one.load();
        }

        int64_t slots_phase_two() const {
            return m_slots_phase_two.load();
        }

        // the ACCOUNT of the frames, per channel (the gap G-13).
        //
        // every frame of a camera goes through three steps, and each of
        // them can lose it: the GATE refuses it, the OVERFLOW of the queue
        // drops the oldest frame (of another camera), and the MERGE does
        // not select it.
        //
        // the account says where the frames of each camera die.
        std::map<int, int64_t> admitted_by_channel() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_admitted_by_channel;
        }

        std::map<int, int64_t> refused_by_channel() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_refused_by_channel;
        }

        std::map<int, int64_t> overflowed_by_channel() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_overflowed_by_channel;
        }

        std::map<int, int64_t> served_phase_one_by_channel() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_served_phase_one_by_channel;
        }

        std::map<int, int64_t> served_phase_two_by_channel() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_served_phase_two_by_channel;
        }

        // the shape of the input of the model, as the APPLICATION knows it.
        //
        // WHY:
        //
        // the vendor provider of the npu ERASES the shape of the tensors of
        // the session: the shape cannot be read back from the runtime, and
        // asking for it crashes the process.
        //
        // the shape is therefore CACHED HERE, in the host, at the moment the
        // session is created. the application reads it from here and never
        // asks the runtime.
        const std::vector<int64_t>& input_shape() const {
            return m_input_shape;
        }

        // the shapes of the outputs of the model, in the same way.
        const std::vector<std::vector<int64_t>>& output_shapes() const {
            return m_output_shapes;
        }

    private:
        friend class vp_model_registry;

        vp_model_spec m_spec;
        std::shared_ptr<vp_infer_backend> m_backend;
        vp_ep_allocation m_allocation;

        // the shapes, cached in the host.
        std::vector<int64_t> m_input_shape;
        std::vector<std::vector<int64_t>> m_output_shapes;

        // the batch of the model: it is the batch of the MODEL FILE.
        int m_batch_size = 1;

        // the queue of the frames.
        //
        // IT IS A PLAIN FIFO: the frames of the cameras that watch the
        // model are pushed here, and the merge takes them by batch.
        //
        // the batch axis is a MERGE axis: the batch can hold several frames
        // of the SAME camera, and the results are routed back to the frames
        // by their index in the batch (real_frames[i]), and never by the
        // camera. a slot per camera is therefore NOT needed, and it is
        // WORSE: it caps the batch at the number of the cameras and throws
        // away the frames of the busy ones, which is exactly the waste that
        // the model centric batching (scripts/mkbatch.py) removes.
        mutable std::mutex m_mutex;
        std::condition_variable m_cv;
        std::deque<std::shared_ptr<vp_objects::vp_frame_meta>> m_pending;

        // the channel of the LAST camera that was served by take_batch.
        //
        // it is the CURSOR of the rotating priority of the merge: the next
        // batch starts AFTER this camera, so the service goes around the
        // cameras and NO camera can be starved (a fixed order would give
        // the cameras with the low numbers every slot of every batch).
        //
        // it is read and written under the lock of the handle.
        int m_last_served_channel = -1;

        // ----------------------------------------------------------------
        // the PRIORITY of the channels of this model.
        // ----------------------------------------------------------------
        //
        // it is the policy of the deployment: it is set once, when the
        // model is acquired, and it is read under the lock of the handle.
        //
        // the cameras that are not declared have the DEFAULT priority (0),
        // and they are served AFTER the cameras that have a positive one.
        std::map<int, int> m_channel_priority;

        // ----------------------------------------------------------------
        // the NUMBER of the cameras that watch this model.
        // ----------------------------------------------------------------
        //
        // it is the number of the DISTINCT channels that the merge must
        // wait for (the gap G-13): the merge must not be satisfied by the
        // frames of a single camera, however fast that camera is.
        //
        // it is set once, when the model is acquired.
        int m_camera_count = 1;

        bool m_stopped = false;

        // the state of the session of the model.
        //
        // it protects the creation against the races: the first caller
        // creates the session, the other ones wait for it (they do not
        // spin: the creation takes 500 ms).
        enum class vp_session_state {
            CREATED,   // not created yet
            CREATING,  // the creation is in progress
            READY,     // the session is usable
            FAILED,    // the model cannot be loaded
        };
        vp_session_state m_session_state = vp_session_state::CREATED;
        // the reason of the failure of the creation of the session: it is
        // empty when the session is ready.
        std::string m_session_error;
        std::condition_variable m_session_cv;

        // the maximum number of the frames that wait for the model.
        //
        // it is bounded: a model that is slower than the cameras that watch
        // it must not accumulate an unbounded backlog.
        //
        // THE DEPTH IS max(batch, cameras):
        //
        // the merge builds a batch that holds ONE frame per camera first
        // (the freshest of each one, see take_batch). a depth that is
        // smaller than the number of the cameras would make the cameras
        // that do not fit simply never detected.
        //
        // WHY THE DEPTH IS A BOUND AND NOT A FIXED NUMBER:
        //
        // the depth is the LATENCY of the pipeline, and it is also the
        // number of the BUFFERS OF THE DECODER that the queue holds: a
        // frame keeps its buffer until the last reference to it
        // disappears. the decoder has a FIXED pool of buffers: the more of
        // them the queue holds, the fewer the decoder can use, and the more
        // access units it drops (the backpressure).
        //
        // the depth must therefore be able to hold one frame of every
        // camera (or the cameras that do not fit are never detected), and
        // nothing more.
        //
        // the measurements on the spacemit k3 (5 cameras, a batch of 5):
        //
        //   depth 32: fill rate 93.1%, 87 partial batches, decode 87.5 fps
        //   depth  5: fill rate 99.5%, 1-10 partial batches, decode 133 fps
        //
        // it is set by vp_model_registry::acquire(), from the batch of the
        // model and the number of the cameras that watch it.
        size_t m_max_pending = 8;

        std::atomic<int64_t> m_dropped {0};
        std::atomic<int64_t> m_batches {0};
        std::atomic<int64_t> m_inferred {0};

        // ----------------------------------------------------------------
        // the STARVATION COUNTERS (the gap G-13).
        // ----------------------------------------------------------------
        //
        // a camera that is STARVED (it publishes pictures, but the merge
        // NEVER takes its frames) is INVISIBLE in the existing counters:
        //
        //   - it is not a "drop": the frame is not refused by the gate, it
        //     is simply never SELECTED by the merge,
        //   - it is not a "dropped" of the queue either: the queue drops
        //     the OLDEST frame when it is full, and that one may be
        //     another camera's.
        //
        // the ONLY symptom is the rate of the camera (it stops), and the
        // fill rate of the batch (the slots that are padding).
        //
        // these counters make the defect VISIBLE, and they are the
        // MEASUREMENT of the fix: a bounded priority must keep them at
        // zero while the critical camera keeps its extra rate.
        //
        // they are per CHANNEL:
        //   m_starved_by_channel: the number of times the merge took NO
        //     frame of the camera although the camera HAD frames waiting.
        //   m_eligible_by_channel: the number of times the camera had
        //     frames waiting at the moment of the merge.
        //     (the ratio is the fraction of the merges in which the
        //     camera was served.)
        std::map<int, int64_t> m_starved_by_channel;
        std::map<int, int64_t> m_eligible_by_channel;

        // ----------------------------------------------------------------
        // the ACCOUNT of the frames, PER CHANNEL (the gap G-13).
        // ----------------------------------------------------------------
        //
        // every frame of a camera goes through three steps, and each of
        // them can LOSE the frame:
        //
        //   1. the GATE refuses it (the camera is already represented and
        //      the queue is under pressure),
        //   2. the OVERFLOW of the queue drops the OLDEST frame (the
        //      frame of another camera!),
        //   3. the MERGE does not select it (the batch is full).
        //
        // the account says, for every camera, how many frames it LOST at
        // each step.  it is the MEASUREMENT that says WHERE the frames
        // die, and it is therefore the measurement of the fix.
        //
        // WITHOUT IT, a starved camera is invisible: the "dropped" counter
        // of the node does NOT include the overflow of the queue (the node
        // never reads the counter of the handle), and a frame that the
        // merge does not select is not a drop at all.
        std::map<int, int64_t> m_admitted_by_channel;
        std::map<int, int64_t> m_refused_by_channel;
        std::map<int, int64_t> m_overflowed_by_channel;
        std::map<int, int64_t> m_served_phase_one_by_channel;
        std::map<int, int64_t> m_served_phase_two_by_channel;

        // the number of the slots of the batch that were taken by the
        // FRESHEST frame of a camera (the phase 1 of the merge), and the
        // number of the slots that were taken by the fill of the leftover
        // frames (the phase 2).  a batch that is mostly phase 2 means
        // that the cameras are competing for the few slots that are left.
        std::atomic<int64_t> m_slots_phase_one {0};
        std::atomic<int64_t> m_slots_phase_two {0};
    };
}
