#pragma once

#include <atomic>
#include <chrono>
#include <map>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include "vp/nodes/vp_node.h"
#include "vp/nodes/vp_detection_slot.h"
#include "vp/nodes/vp_detection_consumer.h"
#include "vp/nodes/vp_model_registry.h"
#include "vp/nodes/vp_infer_constants.h"
#include "vp/nodes/vp_core_gate.h"
#include "vp/nodes/infers/vp_lean_tracker.h"
#include "vp/objects/vp_frame_meta.h"
#include "vp/objects/vp_frame_target.h"
#include "vp/utils/vp_blob_builder.h"

/*
* ############################################################################
* vp_batch_infer_node.h
*
* a detector that merges the frames of SEVERAL CAMERAS into ONE batch.
*
* ############################################################################
* WHY:
*
* the naive way of running several cameras is one session per camera:
*
*     camera 0 -> session 0 -> 1 caller thread
*     camera 1 -> session 1 -> 1 caller thread
*     ...
*
* it works, but it is the WORST possible use of the npu:
*
*   - every session loads its own copy of the kernels in the npu,
*   - every session takes its own tcm blocks (the pool of the board has
*     only 8 of them),
*   - and, above all, EVERY CALLER THREAD SPINS while the npu computes.
*
* the measurements on the k3 (epwork/FINDINGS.md):
*
*     10 sessions of one model, 10 callers : 96.1 img/s, AI 91%, HOST 5.82 cores
*      1 session of one model, batch 5     : 103.3 img/s, AI 98%, HOST 1.00 core
*
* the throughput is the SAME and the host cpu is divided by 5. the npu is
* saturated in both cases, the difference is entirely on the host, and it is
* the price of the SPINNING of the provider.
*
* THIS NODE IS THE FIX:
*
*     camera 0 --\
*     camera 1 ---+--> ONE queue --> ONE batch --> ONE session --> ONE caller
*     camera 2 --/                                        │
*                                                          +--> the results
*                                                               are routed
*                                                               back to the
*                                                               frame they
*                                                               belong to
*
* the node does NOT own a session: it takes one from the model registry, so
* that two nodes that watch the same model share the SAME session.
*
* THE TWO FACES OF THE NODE:
*
*   - it is a SUBSCRIBER of the frames of the cameras: the frames are
*     pushed in the queue of the model and the video path goes on
*     immediately (the node is ASYNCHRONOUS, like vp_async_yolov8_detector_node).
*   - it is a PUBLISHER of the results: the targets are written in the
*     frame meta of the frame they belong to, and the frame meta is pushed
*     to the next nodes by the mechanism of the base class.
*
* THE BATCH OF THE MODEL:
*
* the npu provider of the vendor does NOT support a dynamic batch dimension:
* the batch of the session is PINNED by the first run. the model file must
* therefore declare the batch (the models are converted by
* vp_onnx_batch.h), and the node PADS the batch when the cameras do not
* fill it.
*
* ############################################################################
*/
namespace vp_nodes {

    // the options of the batch detector.
    struct vp_batch_infer_options {
        // the id of the model.
        //
        // it is the KEY of the registry: two cameras that watch the same
        // algorithm MUST use the same id.
        std::string model_id;

        // the path of the onnx model. it MUST be a model whose batch
        // dimension is static and equal to the batch of the node.
        std::string model_path;

        // the configuration and the labels of the model.
        std::string model_config_path;
        std::string labels_path;

        // the size of the input of the network.
        int input_width = 640;
        int input_height = 640;

        // the batch of the model.
        //
        // it MUST be the batch that the model file declares.
        int batch_size = 1;

        // the number of the cameras that watch the model.
        //
        // it is only a WEIGHT: the registry uses it to give the model its
        // share of the npu.
        int camera_count = 1;

        // the MAXIMUM number of the npu cores the model may use (0 when
        // there is no limit).
        //
        // WHY IT EXISTS:
        //
        // the npu of the k3 is a set of spines that the provider
        // synchronises: a session that drives more cores than its model can
        // feed is SLOWER, not faster, and the extra cores SPIN while they
        // wait (measured on the board: a batch of five pictures on eight
        // cores takes 57ms and reaches 87 fps, the same batch on two cores
        // takes 33ms and reaches 146 fps).
        //
        // the caller that knows the shape of its model declares the limit.
        int max_cores = 0;

        // ----------------------------------------------------------------
        // the AUTO selection of the batch (P1.7).
        // ----------------------------------------------------------------
        //
        // when it is true, the node CHOOSES the batch by itself: it looks
        // for the batched model of the deployment (the "_b1", "_b2", "_b4"
        // and "_b8" of the folder of the models) and it takes the SMALLEST
        // batch that covers the number of the cameras that watch the model.
        //
        // WHY IT MATTERS (the principle):
        //
        // the padding of the batch is a PURE WASTE of the computation of
        // the npu. the effective utilisation is
        //
        //     U_eff = U(B) * (N_real / B)
        //
        //     U(B) = (B * t_s / 8) / (B * t_s / 8 + c)
        //
        // where c is the fixed cost of a submission and t_s the parallel
        // part. U(B) grows with B (the fixed cost is amortised), and
        // N_real / B shrinks with B (the padding is waste): the product is
        // MAXIMIZED when B is the SMALLEST one that covers N_real.
        //
        // it is false by default: the deployment that knows its cameras
        // sets the batch explicitly, and nothing changes.
        bool auto_batch = false;

        // the time the node waits for the cameras to fill the batch, in
        // milliseconds.
        //
        // it is the LATENCY BUDGET of the merge: a camera that is late must
        // not hold the whole batch back. a partial batch is always better
        // than a late one.
        //
        // 0 means "no wait": the batch is run with the frames that are
        // there.
        int merge_timeout_ms = 20;

        // ----------------------------------------------------------------
        // the ADMISSION CONTROL of the detection.
        // ----------------------------------------------------------------
        //
        // it is the gate that decides whether a frame of a camera is
        // pushed in the queue of the model, or dropped.
        //
        // 0 (the default) means "ADAPTIVE": the decision is taken from the
        // PRESSURE of the queue of the model, and not from a wall clock.
        //
        // WHY IT MATTERS (measured on the k3, 5 cameras of 30 fps):
        //
        // five cameras of 30 fps are 150 pictures per second. the npu of
        // the k3 does a batch of five in 60ms, that is 83 pictures per
        // second. the node would then ask for more than the npu can do, and
        // the QUEUE of the model grows: the merge blocks, the frames of the
        // cameras pile up, and the DECODER of the board drops its access
        // units (the backpressure).
        //
        // WHY A WALL CLOCK IS THE WRONG TOOL:
        //
        // a fixed period per camera (the historical "infer_interval_ms")
        // imposes an ARTIFICIAL ceiling of (cameras) x (1 / period) on the
        // detection, whatever the npu can really do. it is a constant that
        // has to be guessed and re-tuned for every deployment, and it is
        // wrong by construction as soon as the number of cameras, the model
        // or the npu changes.
        //
        // the ADAPTIVE gate is the PRINCIPLED one: the frames that are
        // pushed are the frames the npu has not seen yet, and the queue
        // itself is the limit. it follows the npu automatically, and it
        // NEVER leaves the npu idle.
        //
        // a POSITIVE value means "a fixed period per camera, in
        // milliseconds": the frames that arrive too early are not detected.
        // it is kept for the deployments that need a fixed detection rate
        // (a display that must not change), and it must then be chosen
        // carefully.
        //
        // a NEGATIVE value means "NO LIMIT": every frame of the cameras is
        // pushed in the queue, and the queue drops the oldest frames when
        // it is full. it is the mode of the model centric batching: the
        // npu is fed with a continuous flow of frames.
        int infer_interval_ms = 0;

        // ----------------------------------------------------------------
        // the PER CHANNEL interval of the inference.
        // ----------------------------------------------------------------
        //
        // it is the ASYMMETRIC variant of infer_interval_ms: the interval
        // of each camera is chosen SEPARATELY.
        //
        // WHY IT EXISTS:
        //
        // a deployment often has one camera that MATTERS (the gate of a
        // site, the safety camera) and a bunch of cameras that are only
        // watched from time to time. the uniform infer_interval_ms cannot
        // express it: it is ONE number for ALL the cameras, so the critical
        // camera is throttled down to the rate of the least important one,
        // or the unimportant ones cost as much npu as the important one.
        //
        // the map is keyed by the CHANNEL of the camera (the index of the
        // camera in the pipeline, see vp_mpp_vdec_node: the channel_index
        // of the source node).
        //
        // a camera that is NOT in the map uses infer_interval_ms: the map
        // is an OVERRIDE, and not a replacement. a deployment that only
        // declares the critical camera therefore keeps the behaviour of the
        // uniform interval for all the others.
        //
        // the value of a channel is the MINIMUM delay between two
        // inferences of THAT camera, in milliseconds. 0 means "every frame
        // of this camera is inferred", and a negative value means "no
        // limit" (the frame is always pushed, and the queue drops the
        // oldest frames when it is full).
        //
        // THE EFFECT IS THE SAME AS THE UNIFORM INTERVAL, PER CAMERA: the
        // frame of a camera that arrives too early is NOT pushed in the
        // queue of the model, and the results of the last inference of that
        // camera stay in the slot (the osd draws them again, they are just
        // a bit older).
        //
        // IT IS ONLY MEANINGFUL IN THE FIXED PERIOD MODE: in the ADAPTIVE
        // mode (infer_interval_ms == 0) the gate follows the npu, and a
        // per channel wall clock would be a second, arbitrary, ceiling.
        // the per channel map is therefore IGNORED when
        // infer_interval_ms == 0, and the log says so.
        std::map<int, int> per_channel_infer_interval_ms;

        // ----------------------------------------------------------------
        // the PRIORITY of the channels.
        // ----------------------------------------------------------------
        //
        // it is the ORDER in which the cameras are served when the merge
        // builds a batch.
        //
        // WHY IT EXISTS:
        //
        // the merge of the frames is FAIR by default: it takes the freshest
        // frame of EVERY camera first, and it ROTATES the order of the
        // cameras so that no camera is ever starved (see
        // vp_model_handle::take_batch). the fairness is the right default,
        // but it makes the CRITICAL camera wait exactly like the others: its
        // frame is in the batch of the SAME cycle as the frame of the
        // camera that does not matter.
        //
        // the priority breaks that symmetry WITHOUT breaking the fairness:
        // the priority order is used to FILL the slots that are left when
        // the batch is not full, and the rotation of the fairness is kept
        // for the cameras of the SAME priority.
        //
        // the map is keyed by the CHANNEL of the camera. the cameras that
        // are NOT in the map have the DEFAULT priority (0), and they are
        // served AFTER the cameras that have a positive priority.
        //
        // it is only used when the batch is NOT big enough for one frame
        // per camera: when the batch is full, every camera has its slot
        // and the priority changes nothing.
        std::map<int, int> channel_priority;

        // ----------------------------------------------------------------
        // the PRIORITY of the MODEL (the gap G-17).
        // ----------------------------------------------------------------
        //
        // it is the ORDER in which this model competes for the npu against
        // the OTHER models. a model with a HIGHER priority takes the first
        // cores of the npu, and it keeps a core of its own when the npu is
        // oversubscribed.
        //
        // WHY IT IS HERE AND NOT ONLY IN THE SPEC:
        //
        // the node is what the application configures, and the spec is
        // what the node builds. the option is the door of the deployment.
        //
        // it is 0 by default, and 0 means "the historical order": the
        // weight of the models (the number of the cameras they watch).
        // the behaviour of the existing deployments does NOT change.
        //
        // it is ORTHOGONAL to channel_priority: the latter is the priority
        // of a camera INSIDE the model, and the former is the priority of
        // the model AMONG the models.
        int model_priority = 0;

        // ----------------------------------------------------------------
        // the MINIMUM number of frames the merge accepts.
        // ----------------------------------------------------------------
        //
        // -1 (the default) means "AUTO": the merge computes it from the
        // number of cameras that watch the model.
        //
        // AUTO is:
        //
        //     min(camera_count, batch_size)
        //
        // WHY IT MATTERS:
        //
        // the npu of the board is a pipeline of several spines, and the
        // fixed cost of a submission (the quantisation and the packing of
        // the tensors) is paid ONCE per submission. the utilisation of the
        // cores is
        //
        //     U(B) = (B * t_s / 8) / (B * t_s / 8 + c)
        //
        // and it grows with the batch B: the batch must be as BIG as
        // possible.
        //
        // but a batch must also be ready FAST: a merge that waits for its
        // last frames leaves the npu idle for the whole wait. when the
        // number of cameras is SMALLER than the batch of the model (the
        // model was converted for 8 cameras and only 3 are running), the
        // merge can NEVER fill the batch, and it pays the whole timeout
        // on every cycle, for nothing.
        //
        // with AUTO, the merge stops waiting as soon as it has the frames
        // of the cameras that are running: the npu does not wait, and the
        // padding is the same (the slots are padded either way).
        //
        // 0 means "wait for the FULL batch, and for nothing less": it is
        // the historical behaviour, and it is the right one when the
        // number of cameras is NOT known (a model that is fed by an
        // unknown number of producers).
        int min_batch_frames = -1;

        // the thresholds of the decoding.
        float score_threshold = 0.25f;
        float confidence_threshold = 0.25f;
        float nms_threshold = 0.45f;
        // the maximum number of detections kept per picture, 0 = no limit.
        int max_det = 0;
        // true to suppress per class instead of over every class.
        bool nms_per_class = false;

        // the offset of the class ids: several detectors may live in the
        // same pipeline, the offset keeps their class ids unique.
        int class_id_offset = 0;

        // the preprocessing.
        float scale = 1 / 255.0f;
        cv::Scalar mean = vp_normalization::no_mean();
        cv::Scalar std = vp_normalization::no_std();
        bool swap_rb = true;

        // the backend and its configuration.
        vp_infer_backend_type backend_type = vp_infer_backend_type::ONNXRUNTIME;
        vp_infer_backend_config backend_config;

        // publish the results in a slot instead of the frame meta.
        //
        // it is the mode of the asynchronous detectors: the results belong
        // to a frame that the pipeline has already delivered, they cannot be
        // written in it.
        bool publish_to_slot = true;

        // ----------------------------------------------------------------
        // the TRACKING of the detections.
        // ----------------------------------------------------------------
        //
        // it is OFF by default: it is an opt-in feature, and a deployment
        // that does not need the ids of the objects does not pay for it.
        //
        // WHEN IT IS ON:
        //
        // the detector gives an id to every object it detects, and it keeps
        // the trajectory of every object.  the id is written in the target
        // (vp_frame_target::track_id) and the trajectory in
        // vp_frame_target::tracks, and the osd draws them.
        //
        // WHY IT IS HERE AND NOT IN A SEPARATE NODE:
        //
        // the tracking must be done BEFORE the results are published: the
        // slot hands the SAME targets to its consumers (the osd reads them
        // with a snapshot()), and the contract of the slot is that the
        // targets are READ ONLY after the publication.  a tracker that
        // wrote the ids after the publication would be a data race: the
        // osd could read an id that is being written, and the vector of
        // the trajectory could be corrupted.
        //
        // the tracking is therefore done in the thread that decodes the
        // results, on the targets it just created, BEFORE it publishes
        // them.  it costs 3.5 microseconds for sixteen targets (measured),
        // and it needs no extra thread and no extra traversal.
        bool enable_tracking = false;

        // the number of the detections without a match after which a
        // tracker is deleted.
        int track_max_age = 30;

        // the number of the milliseconds without a match after which a
        // tracker is deleted.
        int64_t track_max_age_ms = 5000;

        // the iou above which a detection and a prediction are the same
        // object.
        double track_iou_threshold = 0.3;

        // the number of the boxes of the trajectory that are kept.
        int track_length = 30;

        // ------------------------------------------------------------------
        // the FILLING of the trajectories.
        // ------------------------------------------------------------------
        //
        // it is OFF by default, and it is the PERFORMANCE decision of the
        // deployment:
        //
        // the vector of the trajectory is COPIED with every target (the osd
        // clones every target of every frame), and it is useless when
        // nobody draws it.  the ids are always there (they are a number in
        // the label, and they cost nothing), but the HISTORY of the boxes
        // is a memory that is paid for at every frame.
        //
        // it is turned on when the deployment draws the trajectories (the
        // osd falls back on the rgba overlay of the host in that case, and
        // the cost of the overlay dwarfs the cost of the vector).
        bool fill_trajectories = false;

        // ----------------------------------------------------------------
        // the GATE of the cores.
        // ----------------------------------------------------------------
        //
        // it is OPTIONAL: a node that has no gate always runs.
        //
        // when the gate is closed, the node stops submitting to the npu:
        // the cores are borrowed by a model that runs from time to time (a
        // vlm), and the node waits until the gate is open again.
        //
        // WHY IT IS HERE AND NOT IN THE PROVIDER:
        //
        // the affinity of the cores is a property of the session, and it is
        // fixed at the creation of the session. a session cannot be told
        // "your cores are borrowed now". the only way to stop the work of a
        // session is to STOP SUBMITTING to it, and that is a decision of
        // the framework, not of the vendor library.
        //
        // the frames that arrive while the gate is closed stay in the queue
        // of the model: the queue is bounded (32 frames) and it drops the
        // OLDEST ones. a live pipeline wants the FRESHEST frames.
        vp_core_gate_ptr gate;

        // true: the node freezes its queue while the gate is closed (the
        // frame that was waiting before the borrow is kept, and it is used
        // when the gate opens again).
        //
        // false (the default): the queue keeps rolling, the frames that
        // arrive during the borrow are pushed and the oldest ones are
        // dropped. the node then works on the FRESHEST frames when the gate
        // opens.
        bool freeze_queue_on_gate = false;
    };

    class vp_batch_infer_node: public vp_node {
    public:
        vp_batch_infer_node(const std::string& node_name,
                            const vp_batch_infer_options& options,
                            std::shared_ptr<vp_detection_slot> slot = nullptr);
        ~vp_batch_infer_node();

        // start the threads of the node: it MUST be called after the
        // shared_ptr of the node has been created, because the threads take
        // their reference with shared_from_this().
        void start_threads();

        // ----------------------------------------------------------------
        // THE TYPE OF THE NODE.
        // ----------------------------------------------------------------
        //
        // the node is a DES node (a TERMINAL consumer of the frames):
        //
        //   - it CONSUMES the frames of the cameras: it reads their pixels
        //     and it publishes RESULTS (the targets), not frames,
        //   - it has NO successor: the frame path of the cameras does not
        //     go through it, it goes to the osd nodes in parallel.
        //
        // WHY IT MATTERS:
        //
        // the checker of the pipes REQUIRES that a node that has no
        // successor is a DES node ("pipe MUST ends with DES nodes"). a MID
        // node without a successor is a pipe that loses its frames: it is
        // a broken pipe, and the checker must refuse it.
        //
        // the batch detector is NOT a broken pipe: it is a legitimate
        // TERMINAL of the frame graph (it is the sink of the video path
        // of the cameras it watches), so it declares itself as one.
        //
        // the consequences are exactly the ones of a DES node:
        //
        //   - the base class does NOT push its frames to its out queue
        //     (there is nothing to push them to),
        //   - the checker accepts it as the last layer of the pipes that
        //     end on it.
        vp_node_type node_type() override {
            return vp_node_type::DES;
        }

        // ----------------------------------------------------------------
        // the input of the node.
        // ----------------------------------------------------------------

        // push the frame of a camera in the batch of the model.
        //
        // the call does NOT block: the frame is put in the queue of the
        // model and the caller goes on. the video path is never slowed down
        // by the inference.
        //
        // it is the entry point of the application: the cameras push their
        // frames here, and the node merges them into the batch of the
        // model.
        //
        // it returns the frame meta, so that it can be used in a chain of
        // subscribers.
        std::shared_ptr<vp_objects::vp_meta> submit_frame(
            std::shared_ptr<vp_objects::vp_frame_meta> meta) {
            return handle_frame_meta(std::move(meta));
        }

        // ----------------------------------------------------------------
        // the runtime state.
        // ----------------------------------------------------------------

        // the handle of the model: it is shared with the other nodes that
        // watch the same model.
        vp_model_handle_ptr model_handle() const {
            return m_handle;
        }

        // the number of the batches that were run.
        int64_t batch_count() const {
            return m_batches.load();
        }

        // ----------------------------------------------------------------
        // the number of the SUBMISSIONS to the npu.
        // ----------------------------------------------------------------
        //
        // it is NOT the number of the batches: a batch is counted when its
        // results are decoded, and the decoding happens AFTER the
        // inference, in another thread. the counter of the submissions is
        // the one that answers the question "did the node give work to the
        // npu while the cores were borrowed?".
        int64_t submission_count() const {
            return m_submissions.load();
        }

        // the number of the times the node waited for the gate.
        int64_t gate_waits() const {
            return m_gate_waits.load();
        }

        // the number of the frames that were inferred.
        int64_t inferred_frames() const {
            return m_inferred.load();
        }

        // the number of the frames that were dropped.
        int64_t dropped_frames() const {
            return m_dropped.load();
        }

        // ----------------------------------------------------------------
        // THE FAILURE OF THE LOAD OF THE MODEL.
        // ----------------------------------------------------------------
        //
        // it is EMPTY when the model is loaded (or when it was not used
        // yet), and it holds the reason of the failure otherwise.
        //
        // WHY IT EXISTS:
        //
        // the creation of the session is LAZY: it happens when the model
        // is first used.  a model whose path is wrong is therefore
        // discovered when the first picture arrives, and the application of
        // the third party sees NOTHING but a warning in the log.
        //
        // the pipeline reads it at the start(), and it REFUSES to start
        // when a model is broken: a pipeline that runs with a broken model
        // publishes nothing at all, and it looks like a pipeline that is
        // alive.
        //
        // WHY IT ASKS THE HANDLE AND NOT A COPY OF ITS OWN:
        //
        // the session belongs to the handle, and the handle is SHARED by the
        // nodes that watch the same model.  the node used to keep its own
        // copy of the reason, and that copy was only written by the worker,
        // on its first batch: a pipeline that created the session EAGERLY
        // (see vp_model_registry::seal()) then had the failure in the handle
        // and NOT in the copy, and the check passed for a model that could
        // not be loaded at all.  the handle is the single source of truth.
        std::string model_load_error() const {
            if (m_handle != nullptr) {
                return m_handle->session_error();
            }
            std::lock_guard<std::mutex> guard(m_model_error_mutex);
            return m_model_load_error;
        }

        // the id of the model that the node watches.
        //
        // it is the key of the registry, and it is what the error of the
        // load of the model must name: the application must know WHICH
        // model is broken.
        const std::string& model_id() const {
            return m_options.model_id;
        }

        // ----------------------------------------------------------------
        // the ACCOUNT of the TRACKING.
        // ----------------------------------------------------------------
        //
        // they are the MEASURES of the feature, and they must be
        // observable: a count that nobody can read is a count that nobody
        // can trust.
        // ----------------------------------------------------------------

        // the number of the frames that were tracked.
        uint64_t tracked_frames() const {
            return m_tracked_frames.load();
        }

        // the number of the DISTINCT objects that were seen, over all the
        // cameras.
        //
        // it is the raw material of a COUNT: it counts an object ONCE, even
        // when the object is seen by the three streams of the same camera.
        //
        // an object that is seen by two cameras is counted TWICE: the
        // product cannot know that the two views are the same person, and
        // counting it once would need a re-identification model that the
        // board does not have.
        int64_t tracked_objects() const {
            return m_tracked_objects.load();
        }

        // the number of the groups of the tracking: the number of the
        // SOURCE cameras that were tracked.
        int tracked_groups() const {
            return (m_trackers == nullptr) ? 0 : m_trackers->group_count();
        }

        // ----------------------------------------------------------------
        // the CHURN of the ids: the counters of the associations.
        // ----------------------------------------------------------------
        //
        // they are the MEASURE of the stability of the ids, and they say
        // WHY the ids are not stable:
        //
        //   - the matches: the detections that were associated with a
        //     tracker (they KEPT their id);
        //   - the refusals: the detections whose association was refused
        //     (they started a NEW object, and the churn is the price of
        //     the association);
        //   - the expirations: the trackers that were deleted because they
        //     were too old (the churn is the price of the age).
        //
        // a stable tracker has almost no refusals and almost no
        // expirations.
        // ----------------------------------------------------------------
        struct vp_track_counters {
            // the number of the detections that were tracked.
            int64_t detections = 0;
            // the number of the detections that kept their id.
            int64_t matched = 0;
            // the number of the detections that started a new object.
            int64_t refused = 0;
            // the number of the trackers that were deleted.
            int64_t expired = 0;
            // the number of the objects that were CREATED (the new ids).
            int64_t created = 0;
            // the number of the ids that came BACK after a miss (the
            // flapping).
            int64_t recovered = 0;
            // the number of the new trackers that were born next to a live
            // one (the split).
            int64_t duplicated = 0;
            // the number of the detections that were matched by the second
            // stage (the repair of the refusals).
            int64_t stage2 = 0;
            // the number of the calls that carried a picture that the group
            // had already seen (the twins of the fan-out).
            int64_t duplicate_frame = 0;
            // the sum of the intervals between two detections of a group
            // (the irregularity of the detection), in milliseconds.
            int64_t dt_ms_total = 0;
            // the number of the intervals that were measured.
            int64_t dt_ms_count = 0;
            // the LARGEST interval, and the distribution of all of them
            // (see the note of vp_lean_tracker::vp_trace::dt_hist).
            int64_t dt_ms_max = 0;
            int64_t dt_hist[5] = {0, 0, 0, 0, 0};
            // the best iou that a refused detection had with the PREDICTION
            // of a tracker.
            double best_refused_iou = 0.0;
            // the best iou that a refused detection had with the LAST BOX
            // that a tracker really saw.
            //
            // the two together are the DISCRIMINATOR: a high last iou with
            // a low prediction iou means that the association is right and
            // that the PREDICTION is wrong.
            double best_refused_last_iou = 0.0;
        };

        vp_track_counters track_counters() const {
            std::lock_guard<std::mutex> guard(m_track_counters_mutex);
            return m_track_counters;
        }

        // ----------------------------------------------------------------
        // the number of the frames that were INFERRED, PER CAMERA.
        // ----------------------------------------------------------------
        //
        // it is the measurement of the priority: the critical camera must
        // have a HIGHER rate than the others.
        //
        // the map is a COPY: the caller reads it while the node writes it.
        std::map<int, int64_t> inferred_by_channel() const {
            std::lock_guard<std::mutex> guard(m_per_channel_mutex);
            return m_inferred_by_channel;
        }

        // ----------------------------------------------------------------
        // the number of the frames that were DROPPED by the admission
        // control, PER CAMERA.
        // ----------------------------------------------------------------
        //
        // it is the measurement of the rate limit: a camera whose interval
        // is big drops a lot of its frames.
        std::map<int, int64_t> dropped_by_channel() const {
            std::lock_guard<std::mutex> guard(m_per_channel_mutex);
            return m_dropped_by_channel;
        }

        // the number of the frames that ARRIVED at the detector, per camera.
        std::map<int, int64_t> arrived_by_channel() const {
            std::lock_guard<std::mutex> guard(m_per_channel_mutex);
            return m_arrived_by_channel;
        }

        // ----------------------------------------------------------------
        // the STARVATION (the gap G-13).
        // ----------------------------------------------------------------
        //
        // a camera is STARVED when it had frames waiting at the moment of a
        // merge, and the merge took NONE of them.  it is invisible in the
        // "dropped" counters (it is not a drop, it is never selected), and
        // the ONLY symptom is that the rate of the camera stops.
        //
        // these counters make it VISIBLE, and they are the MEASUREMENT of
        // the fix: a bounded priority must keep them at zero.
        std::map<int, int64_t> starved_by_channel() const {
            return (m_handle != nullptr) ? m_handle->starvation_by_channel()
                                          : std::map<int, int64_t>();
        }

        std::map<int, int64_t> eligible_by_channel() const {
            return (m_handle != nullptr) ? m_handle->eligible_by_channel()
                                          : std::map<int, int64_t>();
        }

        // the slots of the batch that were taken by the freshest frame of a
        // camera (the phase 1), and the slots that were taken by the fill
        // of the leftover frames (the phase 2).
        int64_t slots_phase_one() const {
            return (m_handle != nullptr) ? m_handle->slots_phase_one() : 0;
        }

        int64_t slots_phase_two() const {
            return (m_handle != nullptr) ? m_handle->slots_phase_two() : 0;
        }

        // the ACCOUNT of the frames, per channel: where they die.
        std::map<int, int64_t> admitted_by_channel() const {
            return (m_handle != nullptr) ? m_handle->admitted_by_channel()
                                          : std::map<int, int64_t>();
        }

        std::map<int, int64_t> refused_by_channel() const {
            return (m_handle != nullptr) ? m_handle->refused_by_channel()
                                          : std::map<int, int64_t>();
        }

        std::map<int, int64_t> overflowed_by_channel() const {
            return (m_handle != nullptr) ? m_handle->overflowed_by_channel()
                                          : std::map<int, int64_t>();
        }

        std::map<int, int64_t> served_phase_one_by_channel() const {
            return (m_handle != nullptr) ? m_handle->served_phase_one_by_channel()
                                          : std::map<int, int64_t>();
        }

        std::map<int, int64_t> served_phase_two_by_channel() const {
            return (m_handle != nullptr) ? m_handle->served_phase_two_by_channel()
                                          : std::map<int, int64_t>();
        }

        // the number of the frames that were inferred for ONE camera.
        int64_t inferred_of_channel(int channel) const {
            std::lock_guard<std::mutex> guard(m_per_channel_mutex);
            const auto it = m_inferred_by_channel.find(channel);
            return (it == m_inferred_by_channel.end()) ? 0 : it->second;
        }

        // the number of the frames that were dropped for ONE camera.
        int64_t dropped_of_channel(int channel) const {
            std::lock_guard<std::mutex> guard(m_per_channel_mutex);
            const auto it = m_dropped_by_channel.find(channel);
            return (it == m_dropped_by_channel.end()) ? 0 : it->second;
        }


        // the number of the batches that were run with less frames than the
        // batch of the model (the cameras did not fill it).
        int64_t partial_batches() const {
            return m_partial_batches.load();
        }

        // ----------------------------------------------------------------
        // the FILL RATE of the batches.
        // ----------------------------------------------------------------
        //
        // it is the number of REAL frames (the frames that were not
        // padding) over the number of SLOTS that were inferred.
        //
        // it is the number that tells whether the npu is doing useful
        // work: a fill rate of 0.6 means that 40% of the computation is
        // spent on padding (the copies of the last picture).
        //
        // it is computed over the batches since the last reset.
        double fill_rate() const {
            const int64_t slots = m_batch_slots.load();
            if (slots <= 0) {
                return 0.0;
            }
            return static_cast<double>(m_batch_real_frames.load()) /
                   static_cast<double>(slots);
        }

        // the number of the slots that were inferred (the padding included).
        int64_t batch_slots() const {
            return m_batch_slots.load();
        }

        // the number of the REAL frames that were inferred (the padding
        // excluded).
        int64_t batch_real_frames() const {
            return m_batch_real_frames.load();
        }

        // the latency of the last batch, in microseconds: the time between
        // the arrival of the first frame of the batch and the publication of
        // the results.
        int64_t last_latency_us() const {
            return m_last_latency_us.load();
        }

        // the time of the last inference, in microseconds.
        int64_t last_infer_us() const {
            return m_last_infer_us.load();
        }

        // the timings of the phases of the cycle (in microseconds).
        //
        // they are the averages since the last reset: they answer the
        // question "where does the time of the cycle go?".
        void phase_timings(int64_t& cycle_us, int64_t& merge_us,
                           int64_t& blob_us, int64_t& infer_us,
                           int64_t& decode_us, int64_t& batches) const {
            int64_t peak = 0;
            phase_timings(cycle_us, merge_us, blob_us, infer_us, decode_us, batches, peak);
        }

        void phase_timings(int64_t& cycle_us, int64_t& merge_us,
                           int64_t& blob_us, int64_t& infer_us,
                           int64_t& decode_us, int64_t& batches,
                           int64_t& peak_infer_us) const {
            cycle_us = m_total_cycle_us.load();
            merge_us = m_merge_us.load();
            blob_us = m_blob_us.load();
            // the MEAN of the inference, and not the last one: a last
            // value is noise, and the mean is what can be compared with
            // the cycle.
            batches = m_batch_count.load();
            infer_us = (batches > 0)
                ? static_cast<int64_t>(m_infer_sum_us.load() / static_cast<uint64_t>(batches))
                : 0;
            // the MAX of the inference: a mean that is far below it means
            // a TAIL (a contention of the npu, or a stall), and a mean
            // close to it means a STEADY cost.
            peak_infer_us = m_infer_max_us.load();
            decode_us = m_decode_us.load();
        }

        // the slot the results are published in.
        std::shared_ptr<vp_detection_slot> slot() const {
            return m_slot;
        }

        // ----------------------------------------------------------------
        // the CONSUMERS of the results.
        // ----------------------------------------------------------------
        //
        // a consumer is a thing that wants the results of this detector
        // AND the picture they were made on: the cascade node (it crops
        // the boxes and runs a second model on the crops), a vlm (it
        // describes the scene), ...
        //
        // the consumers are NOT nodes of the frame path: they are called
        // from the decode thread of the detector, and the detector goes on
        // immediately.  a consumer that has work to do puts it in its own
        // queue and returns.
        //
        // the call happens AFTER the publication in the slot, so that the
        // osd node and the cascade node see the same results, and the
        // cascade never lags behind the drawing.
        void add_consumer(std::shared_ptr<vp_detection_consumer> consumer) {
            if (consumer == nullptr) {
                return;
            }
            std::lock_guard<std::mutex> guard(m_consumers_mutex);
            m_consumers.push_back(std::move(consumer));
        }

        // the number of the consumers of the results.
        size_t consumer_count() const {
            std::lock_guard<std::mutex> guard(m_consumers_mutex);
            return m_consumers.size();
        }

        // the report of the node: it is the answer to "why is my pipeline
        // slow?".
        std::string report() const;

        // ----------------------------------------------------------------
        // THE STOP OF THE WORKER (the defect E-88, for the batch node).
        // ----------------------------------------------------------------
        //
        // it asks the worker to leave its loop and waits for it.
        //
        // WHY THE APPLICATION MUST CALL IT BEFORE IT DESTROYS THE NODES:
        //
        // the worker of this node can be INSIDE the session of the npu
        // when the node is destroyed, and the vendor runtime of the npu
        // (libspacemit_ep.so) has a GLOBAL state: the pool of the memory
        // of the npu (the tcm, eight blocks of 384KB).
        //
        // the release of a session in the middle of the inferences of the
        // other sessions leaves that pool in a state from which the vendor
        // runtime does not recover, and the kernel of the npu then writes
        // into memory that belongs to somebody else: the process dies with
        // a SIGSEGV inside the vendor library.
        //
        // it was measured on the board with four cameras that share one
        // model:
        //
        //   Program terminated with signal SIGSEGV
        //   #0  spe_direct_conv2d_quantize_channel<...>
        //       from libspacemit_ep.so.2.0.2
        //
        // it returns true when the worker exited in time, and false when
        // the deadline was passed (the worker is then stuck in the vendor
        // runtime: the destructor detaches it).
        // ----------------------------------------------------------------
        bool stop_worker(int timeout_ms = k_worker_deadline_ms) {
            // THE SAME SEQUENCE AS THE DESTRUCTOR, BUT THE JOIN IS NOT
            // DONE HERE: the destructor does it when the node is destroyed.
            // calling the stop before the destruction of the nodes gives
            // the vendor runtime the time to finish the work that it has
            // enqueued.
            m_stop.store(true);
            m_ready_cv.notify_all();
            m_done_cv.notify_all();
            if (m_gate != nullptr) {
                m_gate->stop();
            }
            // ----------------------------------------------------------------
            // THE HANDLE IS NOT SHUT DOWN HERE.
            // ----------------------------------------------------------------
            //
            // the handle of a model is SHARED between the nodes that watch
            // it (the registry gives ONE session to N cameras), and the
            // shutdown of the handle makes it DEAD FOR EVERYBODY (the
            // frames are dropped and the worker of every user wakes up
            // with nothing to do).
            //
            // it was a REAL defect (measured on the board):
            //
            //   - pipeline A and pipeline B watch the SAME model,
            //   - A is stopped,
            //   - B is DEAD: it publishes NOTHING any more, and no error is
            //     reported anywhere.
            //
            // the handle is given up by the DESTRUCTOR of the node, and it
            // is shut down only when the last user is gone (see
            // vp_model_registry::release_user).
            return wait_for_worker_exit(timeout_ms);
        }

    private:
        // ----------------------------------------------------------------
        // THE MUTATION X2 (TEST ONLY): THE IDLE MODEL KEEPS ITS CORES.
        // ----------------------------------------------------------------
        //
        // it is OFF in the real code, and it is turned on by the
        // environment variable VP_MUTATE_EXCLUSIVE=X2.
        //
        // it exists to PROVE that the S6 group has teeth: with the
        // mutation, the session of an idle model keeps burning the cores
        // of the npu, and the S6-1-a / S6-1-d assertions MUST fail.
        //
        // it is read ONCE, at the first call.
        // ----------------------------------------------------------------
        static bool idle_mutation_enabled();

        // ----------------------------------------------------------------
        // the DROP of a frame of a camera.
        // ----------------------------------------------------------------
        //
        // it counts the drop in the TOTAL and in the PER CAMERA counters.
        //
        // the per camera counter is the measurement of the rate limit: a
        // camera whose interval is big drops a lot of its frames, and the
        // report must be able to show it.
        void count_drop(int channel);

        // the frames are pushed in the queue of the model and the video path
        // goes on immediately.
        std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(
            std::shared_ptr<vp_objects::vp_frame_meta> meta) override;

        // ----------------------------------------------------------------
        // THE LIGHTWEIGHT REFERENCE TO A FRAME.
        // ----------------------------------------------------------------
        //
        // WHY IT EXISTS (this is the P0 fix of the multi camera mode):
        //
        // the frames of the cameras carry a vp_hw_frame: a DMA buffer of
        // the decoder of the board.  the buffer is given back to the
        // decoder when the LAST reference to it disappears, and the decoder
        // has a FIXED pool of them.
        //
        // the detector of the shared batch mode used to hold the whole
        // vp_frame_meta from the moment the picture was read (blob) to the
        // moment the results were decoded and routed (decode): about
        // 110 ms.  with five cameras, that is up to 15 DMA buffers pinned
        // at the same time, and the decoder runs out of them:
        //
        //   - its input queue fills up, and the access units are refused
        //     (the backpressure): the rate of the video falls to 14-26 fps
        //     per camera,
        //   - and the reference frames of the h264 stream are lost: the
        //     decoder conceals the errors and the pictures show MACROBLOCK
        //     MOSAICS.
        //
        // the detector does NOT need the DMA buffer after the blob is
        // built: the pixels have been COPIED to the host (640x640), and
        // the routing of the results only needs the IDENTITY of the frame
        // (the channel, the frame index, the timestamp and the geometry).
        //
        // this structure is that identity.  it holds:
        //
        //   - the scalars the routing needs,
        //   - the picture the inference worked on (the host copy),
        //   - a WEAK reference to the meta (the slot publishes it, and the
        //     consumer of the detections may want the picture of the
        //     frame).
        //
        // it holds NO strong reference to the meta when the results are
        // published in the slot (the asynchronous mode): the pipeline owns
        // the frame, and the detector must not extend its life.
        struct vp_frame_ref {
            // the frame the detection was made on.
            int frame_index = -1;
            // the camera the frame belongs to.
            int channel_index = -1;
            // the SOURCE camera of the frame: the index of the PHYSICAL
            // camera the picture comes from.
            //
            // it is the key of the GROUP of the tracker: the three streams
            // of a camera (0, 5 and 10 for cam11) are the same picture,
            // and they must SHARE the ids of their tracker, or a count
            // counts the same person three times.
            //
            // it is the channel of the frame when the frame did not go
            // through a branch.
            int source_channel_index = -1;
            // the timestamp of the frame.
            uint64_t pts_us = 0;
            // the geometry of the picture of the CAMERA (not of the
            // network): the boxes are scaled back to it.
            int picture_width = 0;
            int picture_height = 0;
            // the picture the inference worked on (the host copy, at the
            // resolution of the network).
            cv::Mat infer_picture;
            // the meta of the frame.
            //
            // it is WEAK when the results go to the slot: the pipeline
            // owns the frame and the detector must not keep it alive.
            // it is STRONG when the results are written in the meta (the
            // historical, synchronous mode): the targets must be pushed
            // in a meta that is still alive.
            std::weak_ptr<vp_objects::vp_frame_meta> weak_meta;
            std::shared_ptr<vp_objects::vp_frame_meta> strong_meta;

            // the FRAME of the device, when the results go to the slot.
            //
            // it is taken while the meta is alive, and it is handed to the
            // slot so that a trigger can read the EXACT picture of the
            // detection at the full resolution of the camera.
            //
            // it is empty when the pipeline runs on the host (there is no
            // device frame), and the picture of the network is then the
            // evidence.
            std::shared_ptr<vp_objects::vp_hw_frame> hw_frame;

            // the HOST picture at the resolution of the source, when the
            // source is not a camera (a push source, a file).
            //
            // it is the second source of the evidence: the device frame is
            // preferred (it is the one the camera produced), and this one is
            // used when there is none.
            cv::Mat source_picture;

            // the meta of the frame, or null when it is gone.
            std::shared_ptr<vp_objects::vp_frame_meta> meta() const {
                if (strong_meta) {
                    return strong_meta;
                }
                return weak_meta.lock();
            }
        };

        // ----------------------------------------------------------------
        // a batch that is ready to be inferred.
        // ----------------------------------------------------------------
        //
        // the blob is built by the MERGE thread: the reading of the
        // pictures and the conversion of the host are the work of the host,
        // they must happen WHILE the npu works on the previous batch.
        struct vp_ready_batch {
            // the blob of the model: NCHW, the size of the batch of the
            // model.
            cv::Mat blob;
            // ----------------------------------------------------------------
            // the BUFFER that holds the samples of the blob.
            //
            // it is the ownership token of the tensor: the blob is a view
            // on it, and the buffer goes back to the pool of the builder
            // when the inference is over.
            //
            // WHY IT IS NEEDED:
            //
            // the merge thread builds the NEXT batch while the npu runs
            // this one, and the engine reads the tensor IN PLACE (the io
            // binding binds the memory of the blob). the buffer of a batch
            // that the npu is reading must therefore NOT be reused by the
            // next build: it is a data race otherwise, and the boxes of
            // the product jump from one frame to the next.
            // ----------------------------------------------------------------
            cv::Mat blob_buffer;
            // the frames whose picture could be read: the results of the
            // other ones are not published.
            //
            // it can be SHORTER than the batch of the model: a frame whose
            // picture cannot be read is skipped, and the batch is padded.
            //
            // it holds the LIGHTWEIGHT references (vp_frame_ref), not the
            // metas: the dma buffer of the decoder must NOT be pinned for
            // the whole duration of the inference (see vp_frame_ref).
            std::vector<vp_frame_ref> real_frames;
        };

        // ----------------------------------------------------------------
        // the result of an inference, that waits for its decoding.
        // ----------------------------------------------------------------
        //
        // the DECODING is done by a THIRD thread: it takes about 11 ms for
        // a batch of five, and it does not need the npu.
        //
        // the cycle of the pipeline is then:
        //
        //   merge (0 ms) -> blob (10 ms) -> inference (51 ms)
        //                                  -> decoding (11 ms)
        //
        // the decoding of the batch N happens WHILE the batch N+1 is
        // inferred: the cycle is the time of the inference alone.
        struct vp_done_batch {
            // the frames of the batch.
            //
            // they are the LIGHTWEIGHT references (vp_frame_ref): the dma
            // buffer of the decoder is not pinned while the npu runs and
            // while the results are decoded.
            std::vector<vp_frame_ref> real_frames;
            // the raw output of the model.
            std::vector<cv::Mat> raw_outputs;
            // the names of the outputs.
            std::vector<std::string> output_names;
        };

        // ----------------------------------------------------------------
        // the two stages of the worker.
        // ----------------------------------------------------------------
        //
        // the MERGE and the INFERENCE are done by TWO threads.
        //
        // WHY:
        //
        // the two stages have very different durations:
        //
        //   - the merge waits for the cameras to fill the batch: about
        //     23 ms for a batch of five cameras at 30 fps,
        //   - the inference of the batch takes about 49 ms on the npu.
        //
        // when they are done by the SAME thread, they are SERIALIZED and
        // the cycle of the pipeline is 23 + 49 = 72 ms: the npu waits for
        // the merge, and the merge waits for the npu.
        //
        // the measured throughput is then 5 / 72 ms = 68 img/s.
        //
        // when they are done by TWO threads, the merge of the next batch
        // happens WHILE the current batch is inferred: the cycle is
        // max(23, 49) = 49 ms, and the throughput is 5 / 49 = 102 img/s.
        //
        // it is the pipeline of the classic double buffering: the stages
        // work on different buffers and they never wait for each other.
        //
        // the merge thread is the ONLY one that takes the frames out of the
        // queue of the model, and the inference thread is the ONLY one
        // that runs the session of the npu: the session of the npu is not
        // thread safe.
        void merge_loop();
        void worker_loop();
        void decode_loop();

        // build the blob of a batch: the reading of the pictures and the
        // conversion of the host.
        //
        // it is done in the MERGE thread: the work of the host happens
        // WHILE THE npu works on the previous batch.
        //
        // it fills the LIGHTWEIGHT references (vp_frame_ref): the pixels
        // are copied to the host here, and the dma buffer of the decoder
        // is released right after.  the detector must not pin it for the
        // whole duration of the inference.
        //
        // THE BATCH IS TAKEN BY VALUE, AND IT IS EMPTIED AS IT IS READ:
        // the strong references of the metas hold the dma buffers of the
        // decoder, and they must die as soon as the pixels have been read.
        // if the caller kept them alive while it waits for the worker (it
        // waits for the whole inference, about 84 ms for a batch of five),
        // the output pool of the decoder ran out: the input queue of the
        // decoder filled up, it refused the access units (the backpressure
        // of thousands of events), and the node had to resynchronise on
        // the next key frame: the pictures were lost for a whole gop.
        bool build_blob(std::vector<std::shared_ptr<vp_objects::vp_frame_meta>> batch,
                        cv::Mat& blob,
                        cv::Mat& blob_buffer,
                        std::vector<vp_frame_ref>& real_frames);

        // run the inference of ONE batch on the npu.
        //
        // it is the ONLY function that touches the session of the npu.
        void infer_batch(vp_ready_batch& ready);

        // decode the results of ONE batch and route them back to the frames
        // they belong to.
        void decode_and_route(vp_done_batch& done);

        // ------------------------------------------------------------------
        // the TRACKING of the detections of ONE frame.
        // ------------------------------------------------------------------
        //
        // it gives an id to every detection and fills the trajectory of
        // every object.  it is called on the targets BEFORE they are
        // published, so the slot hands them out already tracked.
        //
        // the group is the SOURCE camera of the frame: the three streams of
        // a camera share their tracker, and the ids of the objects of two
        // cameras never collide.
        // ------------------------------------------------------------------
        void track_targets(int group,
                           uint64_t frame_key,
                           const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& targets);

        // the pool of the trackers: one tracker per source camera.
        //
        // it is only used when the tracking is ON.
        std::unique_ptr<vp_lean_tracker_pool> m_trackers;

        // the number of the frames that were tracked.
        std::atomic<uint64_t> m_tracked_frames{0};

        // the number of the distinct objects that were seen, over all the
        // cameras.  it is the raw material of a COUNT: it is the number of
        // the times an object was seen for the first time.
        std::atomic<int64_t> m_tracked_objects{0};

        // the counters of the associations (the measure of the churn).
        //
        // they are under a mutex because they are read by the caller (the
        // status of the node) while the worker writes them.
        mutable std::mutex m_track_counters_mutex;
        vp_track_counters m_track_counters;

        // push back in the queue of the model the frames that were frozen
        // while the cores were borrowed.
        void replay_frozen_frames();

        // read the picture of a frame at the resolution of the network.
        bool read_picture(const std::shared_ptr<vp_objects::vp_frame_meta>& meta,
                          cv::Mat& picture);

        vp_batch_infer_options m_options;

        // the handle of the model: the session is SHARED with the other
        // nodes that watch the same model.
        vp_model_handle_ptr m_handle;

        // ------------------------------------------------------------------
        // THE FAILURE OF THE LOAD OF THE MODEL.
        // ------------------------------------------------------------------
        //
        // the creation of the session is LAZY: it happens when the model is
        // first used (see ensure_session), and not when the node is built.
        //
        // the reason of the failure is therefore recorded HERE, when the
        // session fails to be created, and it is read by the pipeline at
        // the start(): a pipeline that runs with a broken model publishes
        // NOTHING, and it looks like a pipeline that is alive.
        //
        // it is guarded by the mutex of the detections.
        mutable std::mutex m_model_error_mutex;
        std::string m_model_load_error;

        // ------------------------------------------------------------------
        // the builder of the tensor of the model.
        // ------------------------------------------------------------------
        //
        // it keeps its buffer between the calls: the 23.4MB of a batch of
        // five pictures of 640x640 are allocated ONCE, and not again at
        // every batch.
        //
        // it is only used by the MERGE thread: the merge is the only
        // thread that builds a blob, so no lock is needed.
        vp_utils::vp_blob_builder m_blob_builder;

        // the MINIMUM number of frames that the merge accepts.
        //
        // it is resolved once, in the constructor: it is the number of the
        // cameras that watch the model, clamped to the batch of the model.
        int m_min_batch_frames = 1;

        // the slot the results are published in.
        std::shared_ptr<vp_detection_slot> m_slot;

        // ----------------------------------------------------------------
        // the CONSUMERS of the results.
        // ----------------------------------------------------------------
        //
        // they are called from the decode thread, right after the
        // publication in the slot.  the picture of the frame is handed
        // over too: the consumer does not have to read the camera a
        // second time.
        //
        // the vector is guarded by its mutex: the consumers are added at
        // the build time of the pipeline, and the decode thread reads it.
        mutable std::mutex m_consumers_mutex;
        std::vector<std::shared_ptr<vp_detection_consumer>> m_consumers;

        // the gate of the cores: it is null when the node always runs.
        vp_core_gate_ptr m_gate;

        // the frames that were pushed while the gate was closed.
        //
        // they are kept aside when the option freeze_queue_on_gate is set:
        // the queue of the model is not touched, and the frames that were
        // waiting before the borrow are used again when the gate opens.
        std::vector<std::shared_ptr<vp_objects::vp_frame_meta>> m_frozen_frames;
        std::mutex m_frozen_mutex;

        // the worker of the node.
        // the threads are started by start_threads(), once at most.
        std::atomic<bool> m_threads_started{false};
        std::thread m_worker;

        // the thread of the merge.
        std::thread m_merger;

        // the thread of the decoding.
        std::thread m_decoder;

        // the batches that are ready to be inferred.
        //
        // it is a QUEUE OF ONE: the merge thread prepares the next batch
        // while the worker infers the current one.
        //
        // the blob is built by the MERGE thread: the reading of the pictures
        // and the conversion of the host are the work of the host, they
        // must happen WHILE the npu works on the previous batch.
        std::deque<vp_ready_batch> m_ready;
        std::mutex m_ready_mutex;
        std::condition_variable m_ready_cv;

        // the results of the inferences that wait for their decoding.
        std::deque<vp_done_batch> m_done;
        std::mutex m_done_mutex;
        std::condition_variable m_done_cv;
        std::atomic<bool> m_stop {false};

        // ----------------------------------------------------------------
        // THE EXIT OF THE WORKER (the defect E-88).
        // ----------------------------------------------------------------
        //
        // the worker raises the flag when it leaves its loop, and the
        // destructor WAITS for it with a DEADLINE.
        //
        // the deadline is needed because the worker can be stuck FOR EVER
        // inside the inference: the call goes into the vendor runtime of
        // the npu (libspacemit_ep.so), and that runtime can block on a
        // tcm buffer that never comes (the capture of the board 168 of the
        // 2026-12-01).  an unbounded join would block the teardown of the
        // whole process for ever, and the process would keep the resources
        // it holds (the port of the rtsp server, the dma buffers of the
        // cma).
        //
        // when the deadline is passed, the thread is DETACHED: the worker
        // holds a shared pointer to the node, so the node is not freed
        // under its feet.
        // ----------------------------------------------------------------
        std::mutex m_worker_exit_mutex;
        std::condition_variable m_worker_exit_cv;
        bool m_worker_exited {false};

        // the deadline of the wait for the exit of the worker, in
        // milliseconds.  a detection costs about 60ms on the board: the
        // deadline of 5 seconds is about 80 detections.
        static constexpr int k_worker_deadline_ms = 5000;

        // wait for the worker to exit, at most "deadline_ms" milliseconds.
        //
        // it returns true when the worker exited in time, and false when
        // the deadline was passed: the caller must then DETACH the thread
        // instead of joining it (the defect E-88).
        bool wait_for_worker_exit(int deadline_ms);


        // the counters.
        std::atomic<int64_t> m_batches {0};
        std::atomic<int64_t> m_inferred {0};
        std::atomic<int64_t> m_dropped {0};
        std::atomic<int64_t> m_partial_batches {0};
        // the number of the slots that were inferred (the padding included)
        // and the number of the REAL frames among them: their ratio is the
        // FILL RATE of the batches.
        std::atomic<int64_t> m_batch_slots {0};
        std::atomic<int64_t> m_batch_real_frames {0};
        // the number of the SUBMISSIONS to the npu (it is counted right
        // before the call to the session).
        std::atomic<int64_t> m_submissions {0};
        // the number of the times the node waited for the gate.
        std::atomic<int64_t> m_gate_waits {0};
        std::atomic<int64_t> m_last_latency_us {0};
        std::atomic<int64_t> m_last_infer_us {0};
        // the SUM and the MAX of the inference: they separate a steady
        // cost from a tail (see the worker).
        std::atomic<uint64_t> m_infer_sum_us {0};
        std::atomic<int64_t> m_infer_max_us {0};

        // the timings of the phases, for the diagnosis.
        //
        // they are the AVERAGES of the batches: they answer the question
        // "where does the time of the cycle go?".
        std::atomic<int64_t> m_total_cycle_us {0};
        std::atomic<int64_t> m_merge_us {0};
        std::atomic<int64_t> m_blob_us {0};
        std::atomic<int64_t> m_decode_us {0};
        std::atomic<int64_t> m_batch_count {0};

        // the beginning of the last cycle of the worker.
        std::chrono::steady_clock::time_point m_last_cycle_begin =
            std::chrono::steady_clock::now();

        // the labels of the classes.
        std::vector<std::string> m_labels;

        // the number of the classes and of the anchors of the model, they
        // are deduced from the output of the first inference.
        int m_num_classes = 0;
        int m_num_anchors = 0;

        // the names of the outputs of the last run.
        std::vector<std::string> m_output_names;

        // the time of the arrival of the first frame of the last batch.
        std::atomic<int64_t> m_batch_start_us {0};

        // the time of the LAST detection, PER CAMERA: it is the reference of
        // the rate limit (see vp_batch_infer_options::infer_interval_ms).
        //
        // the cameras are INDEPENDENT: the limit of one of them must not
        // slow the others down, so the time is kept per channel.
        //
        // the handler of the frames is called by the thread of EACH camera,
        // so the map is guarded by a mutex.
        mutable std::mutex m_infer_time_mutex;
        std::map<int, std::chrono::steady_clock::time_point> m_last_infer_time;

        // ----------------------------------------------------------------
        // the number of the frames that were INFERRED, PER CAMERA.
        // ----------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // the total of the inferences (m_inferred) does not say WHICH camera
        // was served. the priority of a camera is a policy that must be
        // MEASURED, and the measurement is the rate of the inferences of
        // each camera.
        //
        // it is the counter that makes the asymmetric deployment
        // observable: the critical camera must have a HIGHER rate than the
        // others, and the report must be able to show it.
        //
        // the map is guarded by the mutex of the detections: it is written
        // by the worker of the node (one thread) and read by the reporter.
        mutable std::mutex m_per_channel_mutex;
        mutable std::map<int, int64_t> m_inferred_by_channel;

        // the number of the frames that were DROPPED by the admission
        // control, PER CAMERA: it is the counter of the rate limit.
        mutable std::map<int, int64_t> m_dropped_by_channel;

        // the number of the frames that ARRIVED at the detector, PER CAMERA
        // (the gap G-13): it is the FIRST term of the account of the
        // frames, and it separates the losses that are UPSTREAM of the
        // merge (the decoder, the freeze) from the ones that are inside it.
        mutable std::map<int, int64_t> m_arrived_by_channel;
    };
}
