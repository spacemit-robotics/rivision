/*
* ############################################################################
* vpsdk_internal.h
*
* the INTERNAL header of the sdk: the bridge between the public api and the
* engine.
*
* it is NOT installed: it is the private seam of the sdk.
*
* WHY THE BRIDGE IS A SEPARATE LAYER:
*
* the public api (vpsdk::*) is plain data and plain calls: it never sees a
* cv::Mat, a vp_frame_meta or a node.  the engine (vp_nodes::*, vp_objects::*)
* is the opposite: it is built around the zero copy of the pictures and it
* knows nothing about the vocabulary of the sdk.
*
* this file is the ONLY place where the two vocabularies meet.  everything
* that translates a vp_frame_target into a vpsdk::Detection lives here, and
* nowhere else.
* ############################################################################
*/

#pragma once

#include <atomic>
#include <chrono>
#include <map>
#include <set>
#include <deque>
#include <atomic>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include <opencv2/core.hpp>

#include "vpsdk/vpsdk.h"

#include "vp/nodes/vp_node.h"
#include "vp/nodes/vp_detection_slot.h"
#include "vp/nodes/vp_detection_consumer.h"
#include "vp/nodes/vp_core_gate.h"
#include "vp/nodes/vp_app_src_node.h"
#include "vp/nodes/vp_split_node.h"
#include "vp/nodes/proc/vp_fanout_branch_node.h"
#include "vp/nodes/infers/vp_batch_infer_node.h"
#include "vp/nodes/infers/vp_text_decoder.h"
#include "vp/nodes/infers/vp_cascade_infer_node.h"
#include "vp/nodes/infers/vp_on_demand_infer_node.h"
#include "vp/nodes/media/vp_hw_device_factory.h"
#include "vp/nodes/media/vp_hw_osd_device_node.h"
#include "vp/nodes/media/vp_hw_upload_node.h"
#ifdef VP_WITH_MPP
#include "vp/nodes/media/vp_mpp_vdec_node.h"
#include "vp/nodes/media/vp_mpp_venc_node.h"
#else
#include "vp/nodes/media/vp_software_des_node.h"
#include "vp/nodes/media/vp_software_src_node.h"
#endif

namespace vpsdk {

    // the implementation of the pipeline.
    //
    // it holds the graph of the engine, the slots of the detections and the
    // thread that turns the results of the slots into the results of the
    // public api.
    struct Pipeline::Impl {
        // the configuration of the pipeline (a copy: the application may
        // destroy its own copy right after the construction).
        PipelineConfig config;

        // the nodes of the engine.
        std::vector<std::shared_ptr<vp_nodes::vp_node>> all_nodes;

        // the sources: one per camera, in the order of the configuration.
        std::vector<std::shared_ptr<vp_nodes::vp_node>> sources;

        // the detectors: one per model.
        std::vector<std::shared_ptr<vp_nodes::vp_batch_infer_node>> detectors;

        // the slots of the detections: one per model.
        std::vector<std::shared_ptr<vp_nodes::vp_detection_slot>> slots;

        // the id of the model of each slot: it is what tells the results
        // apart when a camera watches SEVERAL models (the results of the
        // two models are delivered to the SAME callback).
        //
        // it is PARALLEL to the slots: slots[i] belongs to models[i].
        std::vector<std::string> models_of_slots;

        // ----------------------------------------------------------------
        // the CASCADES: the SECONDARY models that eat the boxes of a
        // PRIMARY model.
        // ----------------------------------------------------------------
        //
        // a cascade is NOT a node of the frame path: it is a CONSUMER of
        // the results of its primary detector.  the detector hands the
        // results and the picture it worked on to the cascade, and the
        // cascade crops the boxes and runs its own model on the crops.
        //
        // it is the same thing as the vp_secondary_infer_node of
        // video_pipe, but it does not slow the video down: the frame of
        // the camera never waits for the second stage.
        //
        // the slot of a cascade holds the ENRICHED boxes: the boxes of the
        // primary model with the secondary labels of the verdict.
        std::vector<std::shared_ptr<vp_nodes::vp_cascade_infer_node>> cascades;

        // the id of the model of each cascade (it is PARALLEL to the
        // cascades).
        std::vector<std::string> models_of_cascades;

        // ----------------------------------------------------------------
        // the SLOTS THAT THE WATCHER READS.
        // ----------------------------------------------------------------
        //
        // it is the list of the (model id, slot) pairs whose results are
        // published to the application.
        //
        // it holds the slots of the PRIMARY detectors: the results of the
        // cascades are MERGED into them (see the merge of the secondary
        // labels below), and not published on their own.
        std::vector<std::pair<std::string, std::shared_ptr<vp_nodes::vp_detection_slot>>>
            watched_slots;

        // ----------------------------------------------------------------
        // the SLOTS OF THE CASCADES, indexed by the id of their PRIMARY
        // model.
        // ----------------------------------------------------------------
        //
        // a cascade publishes the ENRICHED boxes in its OWN slot: the
        // boxes of the primary model with the verdicts of the second
        // stage.
        //
        // they are NOT published to the application on their own: the
        // application must see the boxes of the primary model ONCE, with
        // all the secondary labels of the cascades that enriched them.
        //
        // several cascades can enrich the SAME primary model (a colour
        // classifier and an attribute classifier behind the same
        // detector): their secondary labels are APPENDED to the boxes of
        // the primary model, in the order of the configuration.
        std::map<std::string, std::vector<std::shared_ptr<vp_nodes::vp_detection_slot>>>
            cascade_slots_of_primary;

        // ----------------------------------------------------------------
        // the EPISODIC MODELS: the models that run ONLY when the
        // application asks for them.
        // ----------------------------------------------------------------
        //
        // they BORROW the cores of the npu exclusively while they run, and
        // the detectors that run continuously stop submitting during that
        // time.
        std::vector<std::shared_ptr<vp_nodes::vp_on_demand_infer_node>> on_demand_nodes;

        // the id of the model of each episodic model (PARALLEL to the
        // nodes).
        std::vector<std::string> models_of_on_demand;

        // the GATE of the cores: it is SHARED by the detectors, the
        // cascades and the episodic models of the pipeline.
        //
        // it is created when the pipeline declares at least one episodic
        // model, and it is null otherwise (a pipeline without episodic
        // models does not pay the cost of the gate).
        vp_nodes::vp_core_gate_ptr core_gate;

        // the TEXT DECODERS of the vlm models, shared by the path of the gguf.
        //
        // they are resident (loaded at the startup, never recreated), and
        // the mutex guards the map while the pipeline is being built.
        std::map<std::string, std::shared_ptr<vp_nodes::vp_text_decoder>> text_decoders;
        std::mutex text_decoders_mutex;

        // the callback of the episodic models: it is called from the thread
        // of the run.
        vpsdk::OnDemandCallback on_demand_callback;

        // the models that the pipeline LEFT OUT, with the reason.
        //
        // it is filled during the construction (see Pipeline::build), and it
        // never changes afterwards: the pipeline is built once.  it is the
        // answer of skipped_models(), and it is the ONLY trace of a model
        // that the deployment asked for and did not get.
        std::vector<vpsdk::SkippedModel> skipped_models;

        // the TRIGGERS of the pipeline, and the moment of their last
        // firing (the debounce).
        //
        // the moment of the last firing is the debounce, and it is read and
        // written by the thread that evaluates the triggers only.
        //
        // THE COUNTERS BELOW ARE READ FROM ANOTHER THREAD: the report walks
        // the triggers while the pipeline runs, and it used to read plain
        // integers that the detection thread was writing -- a data race, in
        // a function that the operator calls from anywhere.  they are
        // ATOMIC for that reason, and the time point above stays plain
        // because only one thread touches it.
        struct TriggerState {
            TriggerConfig config;
            std::chrono::steady_clock::time_point last_fire;
            std::atomic<uint64_t> fires{0};
            std::atomic<int> last_channel{-1};
            std::atomic<uint64_t> last_fire_us{0};
        };
        // A DEQUE, NOT A VECTOR: the state holds atomic counters, so it is
        // neither copyable nor movable, and a vector relocates its elements
        // when it grows.  a deque never moves what it already holds.
        std::deque<TriggerState> triggers;

        // ----------------------------------------------------------------
        // the state of the ON DEMAND TRIGGERS.
        // ----------------------------------------------------------------
        //
        // they are like the triggers above, but they do not deliver an
        // event to the application: they START A RUN of an episodic model.
        //
        // the moment of the last firing is the DEBOUNCE, and it is the
        // bound of the duty cycle of the cores: a trigger without a
        // debounce would stop the detectors for ever.
        //
        // THE DEBOUNCE IS PER CAMERA, NOT PER TRIGGER.
        //
        // the state below keeps the last firing of EACH CAMERA that the
        // trigger serves.  a single timestamp for the whole trigger makes
        // the debounce a GLOBAL lock: the camera that fires first owns the
        // whole window, and every other camera of the trigger is refused
        // until it expires.  with twelve cameras and a window of thirty
        // seconds, a few cameras win every window and the rest never run.
        struct OnDemandTriggerState {
            OnDemandTriggerConfig config;
            // the last firing of each camera, indexed by the channel.
            std::map<int, std::chrono::steady_clock::time_point> last_fire_of_channel;
            // the last firing of the trigger, ANY camera: it is the gate
            // of the total duty cycle (see OnDemandTriggerConfig).
            std::chrono::steady_clock::time_point last_fire;
            // the firings of the current window, and its start: they are
            // the quota of the round robin.
            std::chrono::steady_clock::time_point window_start;
            int runs_in_window = 0;
            // the cameras that have run in the current window, in order:
            // a camera that has not run yet is preferred.
            std::set<int> channels_of_window;
            // read by the report from another thread: see TriggerState.
            std::atomic<uint64_t> fires{0};
            std::atomic<int> last_channel{-1};
        };
        std::deque<OnDemandTriggerState> on_demand_triggers;

        // the number of the firings of the on demand triggers, per trigger
        // id.
        std::map<std::string, uint64_t> on_demand_trigger_fires;

        // the number of the requests that were REFUSED (the queue of the
        // episodic model was full, or there was no picture), per trigger
        // id: a refusal is not a firing, and it must be visible.
        std::map<std::string, uint64_t> on_demand_trigger_refused;

        // the SPLIT nodes: the ones that fan out the frames of a camera to
        // the several models that it watches.
        //
        // they are created only for the cameras that watch SEVERAL models:
        // a camera that watches one model has nothing to split.
        std::vector<std::shared_ptr<vp_nodes::vp_split_node>> splits;

        // ----------------------------------------------------------------
        // THE FAN-OUT BRANCHES: the ones that fan out the frames of a
        // camera to its SEVERAL PUBLISHED STREAMS.
        // ----------------------------------------------------------------
        //
        // a camera may publish SEVERAL streams (CameraConfig::publish_paths):
        // the streams are the SAME picture, published under different names.
        //
        // each stream has its OWN branch, and the branch is what clones the
        // meta and stamps the identity of the STREAM on it:
        //
        //     src_cam --> branch_0 --> osd_0 --> des_0   (/live0)
        //              --> branch_1 --> osd_1 --> des_1   (/live1)
        //
        // the branch stamps:
        //
        //   - the CHANNEL of the stream (the identity of the STREAM): the
        //     detection slot is indexed by channel, and the osd of a stream
        //     must read the results of ITS OWN stream.
        //
        //   - the SOURCE CAMERA (the identity of the SCENE): it is the key
        //     of the group of the tracker, and it is what makes the streams
        //     of a camera SHARE their ids (a count counts a person once,
        //     and not once per stream).
        //
        // the first stream of a camera does NOT need a branch: its channel
        // is the channel of the camera, and the source camera is the
        // channel itself.
        std::vector<std::shared_ptr<vp_nodes::vp_fanout_branch_node>> branches;

        // the branch of a camera (by channel), when the camera publishes
        // SEVERAL streams.
        //
        // the branches of a camera are the ones that its OWN source feeds.
        std::map<int, std::vector<std::shared_ptr<vp_nodes::vp_fanout_branch_node>>>
            branches_of_channel;

        // the osd nodes: one per camera.
        std::vector<std::shared_ptr<vp_nodes::vp_hw_osd_device_node>> osds;

        // the upload nodes: one per camera that is pushed by the
        // application.
        //
        // they are the ones that bring the pictures of the host in the
        // memory of the device, so that the hardware encoder can take them.
        std::vector<std::shared_ptr<vp_nodes::vp_hw_upload_node>> uploads;

        // the device that the pipeline uses (the hardware one on a board,
        // the software one elsewhere).
        std::shared_ptr<vp_nodes::vp_hw_device> device;

        // the destinations: one per camera that publishes something.
#ifdef VP_WITH_MPP
        std::vector<std::shared_ptr<vp_nodes::vp_mpp_venc_node>> destinations;
#else
        std::vector<std::shared_ptr<vp_nodes::vp_software_des_node>> destinations;
#endif

        // the cameras that push their frames, indexed by their channel.
        std::map<int, std::shared_ptr<vp_nodes::vp_app_src_node>> push_sources;

        // the detectors of a camera (by channel).
        //
        // a camera may watch SEVERAL models (CameraConfig::model_ids), and
        // it then has several detectors: the frames of the source are fanned
        // out to each of them.
        //
        // the map is kept for the bookkeeping (the teardown), and the
        // detectors are also in m_impl->detectors.
        std::map<int, std::vector<std::shared_ptr<vp_nodes::vp_batch_infer_node>>> detectors_of_channel;

        // the osd of a camera (by channel).
        std::map<int, std::shared_ptr<vp_nodes::vp_hw_osd_device_node>> osd_of_channel;

        // -----------------------------------------------------------------
        // the SCALE that the pipeline chose for the cameras that asked for
        // the AUTOMATIC one (output_scale_percent < 0), with the reason.
        // -----------------------------------------------------------------
        //
        // it is recorded so that report() can show the decision: the scale
        // is computed at the startup and it changes the resolution of the
        // published video, so it must not be a silent choice that only a
        // per channel Info line of the decoder remembers.
        struct auto_scale_entry {
            int channel = -1;
            int source_width = 0;
            int source_height = 0;
            int source_fps = 0;
            int scale = 0;
            int output_width = 0;
            int output_height = 0;
            std::string reason;
        };
        std::vector<auto_scale_entry> auto_scales;
        mutable std::mutex auto_scale_mutex;

        // the upload node of a camera (by channel).
        std::map<int, std::shared_ptr<vp_nodes::vp_hw_upload_node>> uploads_by_channel;

        // the destination of a camera (by channel).
#ifdef VP_WITH_MPP
        std::map<int, std::shared_ptr<vp_nodes::vp_mpp_venc_node>> destination_of_channel;
#else
        std::map<int, std::shared_ptr<vp_nodes::vp_software_des_node>> destination_of_channel;
#endif

        // the thread that watches the slots and publishes the results.
        //
        // WHY A THREAD AND NOT A CALLBACK IN THE SLOT:
        //
        // the slot is written by the thread of the detection, and it is read
        // by the thread of the osd.  a callback in the slot would be called
        // by the thread of the detection: a slow callback of the
        // application would slow the detection down, and the detection is
        // the most expensive stage of the pipeline.
        //
        // the thread of the sdk reads the slots at its own pace and drops
        // the results that are already too old: the application always
        // receives the FRESHEST result of each camera.
        std::thread watcher;

        // true while the watcher runs.
        std::atomic<bool> watching {false};

        // the moment the pipeline was started.
        std::chrono::steady_clock::time_point started_at;

        // true when the pipeline is running.
        std::atomic<bool> running {false};

        // ----------------------------------------------------------------
        // THE STATE OF THE PIPELINE.
        // ----------------------------------------------------------------
        //
        // it is NOT the same thing as "running": a pipeline that was never
        // started, a pipeline that runs and a pipeline that was STOPPED
        // are three different states, and the sdk must tell them apart.
        //
        // WHY:
        //
        // stop() RELEASES the nodes, the sessions of the npu and the
        // buffers of the device.  the pipeline cannot be started again:
        // the sources, the detectors and the destinations are GONE, and
        // the watchers of the results still hold the slots of the
        // detectors that were destroyed.
        //
        // a second start() must therefore REFUSE, and it must say why.
        // without this state, the second start() returned normally and
        // the pipeline was DEAD: it reported "running", it published no
        // result at all, and it published no stream either.
        //
        // it was measured on the board: the pipeline accepted the second
        // start, and it stayed silent for ever.
        enum class vp_pipeline_state {
            // the pipeline was built, and it was never started.
            BUILT,

            // the pipeline is running.
            RUNNING,

            // the pipeline was stopped: it cannot be started again.
            STOPPED
        };
        vp_pipeline_state state = vp_pipeline_state::BUILT;

        // the mutex that guards the state.
        //
        // it is the SAME mutex as the one of the consumed versions: the
        // two are guarded by the same lock, and the lock is never held
        // while a callback of the application runs.
        std::mutex state_mutex;

        // the number of the detections that were published, per channel.
        //
        // it is guarded by the mutex of the implementation: the atomics
        // cannot be stored in a map directly (they are not copyable, and
        // the emplacement of a map needs a copy).
        std::map<int, uint64_t> detections_by_channel;

        // the version of the slot that was consumed, per channel.
        //
        // it is the position of the reader in the history of the slot: the
        // watcher only publishes the results that it has not seen yet.
        //
        // THE KEY IS (MODEL, CHANNEL) AND NOT ONLY THE CHANNEL:
        //
        // a camera that watches SEVERAL models has one slot per model, and
        // each of them publishes its own results for that camera.  a key
        // that was only the channel would make the watcher lose the results
        // of all the models but the first one.
        std::map<std::pair<std::string, int>, uint64_t> consumed_version;

        // the version of the slots of the CASCADES that were consumed.
        //
        // it is SEPARATE from the version of the detectors: the cascade
        // publishes its enriched boxes AFTER the primary detector published
        // its own, and the two histories are independent.
        std::map<std::pair<std::string, int>, uint64_t> consumed_cascade_version;

        // the key of the consumed versions: the model and the channel.
        //
        // the model is EMPTY when the pipeline has a single model for that
        // channel, and that is the case of the applications that do not use
        // several models on the same camera.
        static std::pair<std::string, int> consumed_key(const std::string& model_id,
                                                        int channel) {
            return std::make_pair(model_id, channel);
        }

        // ----------------------------------------------------------------
        // the LAST FRAME that was published, per (model, channel).
        // ----------------------------------------------------------------
        //
        // it is the guard against the DUPLICATES: the results of a model
        // are published once per frame.
        //
        // IT IS NEEDED BY THE CASCADES:
        //
        // the cascade is ASYNCHRONOUS: it publishes its enriched boxes
        // AFTER the primary detector published its own.  when the enriched
        // result arrives, the primary result of the SAME frame is
        // published AGAIN, with the secondary labels appended.  without
        // this guard, the application would receive the boxes of the frame
        // twice: once without the verdicts of the second stage, and once
        // with them.
        std::map<std::pair<std::string, int>, int> published_frame;

        // ----------------------------------------------------------------
        // the LAST frame that was published in its ENRICHED form.
        // ----------------------------------------------------------------
        //
        // it is a SEPARATE map, and it is needed: the plain publication of
        // a frame and the ENRICHED publication of the SAME frame are two
        // different publications, and the application is meant to see
        // both (the first one carries the boxes, and the second one
        // carries the boxes with the verdicts of the second stage).
        //
        // one single map would make the enriched publication DROP the
        // plain one (or the other way round), and the verdicts of the
        // cascade would never reach the application.
        std::map<std::pair<std::string, int>, int> published_enriched_frame;

        // true when the frame was already published for that model and
        // channel.
        //
        // the "enriched" flag tells the two paths apart: the plain
        // publications and the enriched ones are counted separately.
        bool frame_already_published(const std::string& model_id,
                                     int channel,
                                     int frame_index,
                                     bool enriched = false) {
            std::lock_guard<std::mutex> guard(mutex);
            auto& frames = enriched ? published_enriched_frame : published_frame;
            const auto key = consumed_key(model_id, channel);
            const auto found = frames.find(key);
            if (found != frames.end() && found->second == frame_index) {
                return true;
            }
            frames[key] = frame_index;
            return false;
        }

        // the lock of the maps of the counters.
        mutable std::mutex mutex;

        // the average of the latencies of the detections, in microseconds.
        std::atomic<int64_t> latency_sum_us {0};
        std::atomic<uint64_t> latency_count {0};

        // the number of the results that were published, and the window of
        // the measurement of the frame rate.
        std::atomic<uint64_t> published_results {0};
        std::chrono::steady_clock::time_point fps_window_begin;
        std::mutex fps_mutex;

        // the helpers.
        void publish_result(int channel,
                            const std::string& model_id,
                            const vp_nodes::vp_detection_slot::vp_detection_result& result);
        void update_counters(const FrameResult& result);
        void watch_slots();

        // the evaluation of the TRIGGERS against a result.
        //
        // it is called from the thread that publishes the result (the
        // thread of the detection), and it calls the callback of the
        // application from that thread.
        void fire_triggers(int channel, const FrameResult& result);

        // the PICTURE of the frame that fired, for the evidence of a
        // trigger.
        //
        // IT PREFERS THE EXACT FRAME:
        //
        //   1. the device frame of the channel, converted at the FULL
        //      resolution of the camera (it is the picture the detection was
        //      made on, and the one a human looks at),
        //   2. the picture at the resolution of the network, when the device
        //      frame is gone (approximate = true, and the application is
        //      told).
        //
        // it returns an empty picture when neither is available: an event
        // without pixels is better than an event with the wrong ones.
        ImageBuffer capture_evidence(const std::string& model_id,
                                     int channel,
                                     const FrameResult& result);

        // the evaluation of the ON DEMAND TRIGGERS against a result.
        //
        // it is called from the thread that publishes the result, and it
        // STARTS a run of an episodic model.  it does NOT call the
        // application: the pipeline does the work.
        void fire_on_demand_triggers(int channel, const FrameResult& result);

        // the DELIVERY of the result of an episodic model.
        //
        // it is called from the thread of the run of the episodic model.
        void deliver_on_demand(const vp_nodes::vp_on_demand_result& result);

        // the START of a run of an episodic model.
        //
        // it does NOT block: the request is queued, and the run happens in
        // the worker of the node.
        //
        // when `inputs` is not empty, the model is fed by them (bound by
        // name) and the picture of the detector is ignored.
        bool start_on_demand_run(const std::string& model_id,
                                 int channel,
                                 int frame_index,
                                 uint64_t pts_us,
                                 const std::vector<vp_nodes::vp_on_demand_named_input>& inputs = {});

        // the policy of a model when it is not available (see
        // ModelConfig::on_unavailable).
        //
        // it is FailFast for a model that the configuration does not declare:
        // an id that nobody knows is not a model that may be skipped.
        OnUnavailable on_unavailable_of(const std::string& model_id) const {
            for (const auto& model : config.models) {
                if (model.id == model_id) {
                    return model.on_unavailable;
                }
            }
            return OnUnavailable::FailFast;
        }

        // the number of the firings of the triggers, per trigger id.
        std::map<std::string, uint64_t> trigger_fires;
    };

} // namespace vpsdk
