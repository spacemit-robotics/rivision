/*
* ############################################################################
* vpsdk_pipeline.cpp
*
* the implementation of the public api of the sdk.
*
* ############################################################################
* THE TOPOLOGY THAT THE SDK BUILDS:
*
* the sdk builds the graph of the engine from the configuration, and it is
* ALWAYS the same graph:
*
*     source(camera) --> detector(model) --> (the results)
*           |
*           +------> osd(camera) --> destination(camera)   (the video)
*
* the detector is SHARED: the cameras that watch the same model are the
* predecessors of the SAME detector node.  the frames of the cameras are
* merged into the batch axis of the session of the model, and the results
* are routed back to the camera they belong to (the slot keeps one result
* per channel).
*
* WHY THE FRAME PATH DOES NOT GO THROUGH THE DETECTOR:
*
* the detector is asynchronous: it hands the frame over to its worker and
* the frame goes on.  the video path is therefore never blocked by the
* inference, and the stream keeps the rate of the source (30fps) while the
* detection runs at its own rate (13Hz on the npu of a K3).
*
* the boxes of the detection are then a bit older than the picture they are
* drawn on: that is the price of the decoupling, and it is the price every
* industrial vision pipeline pays.
* ############################################################################
*/

#include "vpsdk_internal.h"

#include <algorithm>
#include <chrono>
#include <cstdio>
#include <cstring>
#include <set>
#include <sstream>

#include <opencv2/imgproc.hpp>

#include "vp/nodes/vp_model_registry.h"
#include "vp/nodes/vp_ep_scheduler.h"
#include "vp/nodes/vp_split_node.h"
#ifdef VP_WITH_MPP
#include "vp/nodes/media/vp_mpp_runtime.h"
#include "vp/nodes/media/vp_mpp_vdec_node.h"
#include "vp/nodes/media/vp_mpp_venc_node.h"
#else
#include "vp/nodes/media/vp_software_src_node.h"
#include "vp/nodes/media/vp_software_des_node.h"
#endif
#include "vp/utils/logger/vp_logger.h"

namespace vpsdk {

    namespace {

        // -----------------------------------------------------------------
        // the ERRORS OF THE PUBLIC API (the taxonomy of the codes).
        // -----------------------------------------------------------------
        //
        // the CODE is what the application switches on, and the MESSAGE is
        // what the human reads.  the message alone is not a contract: it is
        // a text that a refactoring or a fix of the grammar breaks
        // silently.
        //
        // the helpers below build the error with its code, so that the code
        // and the message cannot drift apart: the classification is made at
        // the place where the failure is detected.
        // -----------------------------------------------------------------
        Error configuration_error(const std::string& message) {
            return Error(message, ErrorCode::InvalidConfiguration);
        }

        Error hardware_error(const std::string& message) {
            return Error(message, ErrorCode::HardwareUnavailable);
        }

        Error model_error(const std::string& message) {
            return Error(message, ErrorCode::ModelLoadFailed);
        }

        Error state_error(const std::string& message) {
            return Error(message, ErrorCode::InvalidState);
        }

        Error argument_error(const std::string& message) {
            return Error(message, ErrorCode::InvalidArgument);
        }

        // -----------------------------------------------------------------
        // the level of the log, from its name.
        // -----------------------------------------------------------------
        vp_utils::vp_log_level parse_log_level(const std::string& name) {
            if (name == "error") return vp_utils::vp_log_level::ERROR;
            if (name == "warn" || name == "warning") return vp_utils::vp_log_level::WARN;
            if (name == "debug") return vp_utils::vp_log_level::DEBUG;
            return vp_utils::vp_log_level::INFO;
        }

        // -----------------------------------------------------------------
        // the MODELS that a camera watches.
        // -----------------------------------------------------------------
        //
        // it is the model_id, and then the model_ids of the list.
        //
        // the list is ADDITIVE: a camera that does not use it watches the
        // single model of its model_id, exactly as before.
        //
        // the duplicates are removed: a camera that declares the same
        // model twice watches it once.
        std::vector<std::string> models_of_camera(const CameraConfig& camera) {
            std::vector<std::string> models;
            if (!camera.model_id.empty()) {
                models.push_back(camera.model_id);
            }
            for (const auto& model : camera.model_ids) {
                if (std::find(models.begin(), models.end(), model) == models.end()) {
                    models.push_back(model);
                }
            }
            return models;
        }

        // -----------------------------------------------------------------
        // the PATHS that a camera publishes.
        // -----------------------------------------------------------------
        //
        // it is the publish_path, and then the publish_paths of the list.
        //
        // the list is ADDITIVE: a camera that does not use it publishes
        // exactly one stream, exactly as before.
        //
        // the empty paths are removed: a path that is empty would create an
        // encoder that publishes nothing, and a node without a successor is
        // rejected by the check of the pipeline.
        //
        // the duplicates are removed as well: two encoders that publish the
        // same path would fight for it (the second one would fail to mount
        // it), and the deployment would get ONE stream for TWO encoders.
        std::vector<std::string> publish_paths_of_camera(const CameraConfig& camera) {
            std::vector<std::string> paths;
            const auto add = [&paths](const std::string& path) {
                if (path.empty()) {
                    return;
                }
                if (std::find(paths.begin(), paths.end(), path) == paths.end()) {
                    paths.push_back(path);
                }
            };
            add(camera.publish_path);
            for (const auto& path : camera.publish_paths) {
                add(path);
            }
            return paths;
        }

        // true when the path names an existing file.
        //
        // a model path is a file that the deployment put there: it may be
        // RELATIVE (the examples use "./models/..."), and it is therefore
        // resolved against the working directory of the process.
        bool model_file_exists(const std::string& path) {
            std::FILE* file = std::fopen(path.c_str(), "rb");
            if (file == nullptr) {
                return false;
            }
            std::fclose(file);
            return true;
        }

        // -----------------------------------------------------------------
        // the type of the backend, from the configuration.
        // -----------------------------------------------------------------
        vp_nodes::vp_infer_backend_type to_backend_type(Backend backend) {
            switch (backend) {
                case Backend::OpenCvDnn:
                    return vp_nodes::vp_infer_backend_type::OPENCV_DNN;
                case Backend::OnnxRuntime:
                default:
                    return vp_nodes::vp_infer_backend_type::ONNXRUNTIME;
            }
        }

        // -----------------------------------------------------------------
        // the configuration of the backend, from the configuration of the
        // model.
        // -----------------------------------------------------------------
        vp_nodes::vp_infer_backend_config to_backend_config(const ModelConfig& model) {
            vp_nodes::vp_infer_backend_config config;
            config.execution_provider = model.execution_provider;
            config.intra_op_threads = model.intra_op_threads;
            config.provider_options = model.provider_options;
            config.io_binding_mode = vp_nodes::vp_io_binding_mode::AUTO;
            // the provider that was asked for must be the one that runs:
            // a silent fallback to the cpu would hide a broken deployment.
            config.verify_execution_provider = true;
            return config;
        }

        // -----------------------------------------------------------------
        // the AUTO scale of the decoder, from the capacity of the vpu.
        // -----------------------------------------------------------------
        //
        // THE COST OF A PICTURE IS NOT PROPORTIONAL TO ITS PIXELS.  it is
        // fitted on this board from twelve 1080p streams at four scales:
        //
        //     t = A_MS + B_MS_PER_MPIX * megapixels(picture)
        //
        //   | scale | megapixels | measured | the model |
        //   |-------|------------|----------|-----------|
        //   |  100% |    2.07    |  154.5   |   154.5   |
        //   |   85% |    1.49    |  182.9   |   184.5   |
        //   |   67% |    0.92    |  217.2   |   225.6   |
        //   |   50% |    0.51    |  270.4   |   273.3   |
        //
        // the pixels fall by four between 100% and 50%, and the rate rises
        // by 1.75 only: the FIXED cost (A_MS) is most of the picture at a
        // small scale.  a table of "8 cameras" or "12 cameras" cannot know
        // that, and the source says how many pictures there are and how
        // big they are.
        //
        // the same fit holds for the sdk: it was measured again here, and
        // twelve 1080p streams gave about 156 fps (against 154.5) and the
        // half scale about 264 (against 270.4).
        //
        // the constants are of THIS board and of the decode + osd +
        // encode path: they are the identity card of the measurement, not a
        // law of the chip.
        int auto_output_scale(int cameras, int source_width,
                              int source_height, int source_fps,
                              std::string* reason = nullptr) {
            if (cameras <= 0 || source_width <= 0 || source_height <= 0 ||
                source_fps <= 0) {
                if (reason != nullptr) {
                    *reason = "the geometry or the rate of the source is "
                              "unknown: the source is kept";
                }
                return 0;
            }
            constexpr double A_MS = 2.80;
            constexpr double B_MS_PER_MPIX = 1.77;
            // the capacity is a peak measured alone, and the board is never
            // alone (the npu, the temperature, the other processes): a
            // scale that fills the vpu at 100% leaves no room for the
            // jitter, and the queues then drop.  the target is 85%.
            constexpr double UTILISATION = 0.85;

            const double demand_fps = static_cast<double>(cameras) * source_fps;

            const auto predicted_fps = [](int w, int h) {
                const double mp = (static_cast<double>(w) * h) / 1e6;
                return 1000.0 / (A_MS + B_MS_PER_MPIX * mp);
            };

            // the FLOOR: never below 50%, and never below the scale that
            // keeps the picture at 640x640 (the input of the detector: a
            // smaller picture loses the small objects before the network
            // ever sees them).  the model was fitted on 50..100% only, and
            // a value that was never measured must not be chosen by a
            // formula.
            int floor_scale = 50;
            {
                const int by_width = (640 * 100 + source_width - 1) / source_width;
                const int by_height = (640 * 100 + source_height - 1) / source_height;
                floor_scale = std::max(floor_scale, std::max(by_width, by_height));
            }

            // the LARGEST scale whose predicted rate carries the demand;
            // when even the smallest one does not, the smallest is taken
            // and the board does what it can.
            int chosen = floor_scale;
            for (int s = 100; s >= floor_scale; s--) {
                const int w = ((source_width * s / 100) / 16) * 16;
                const int h = ((source_height * s / 100) / 16) * 16;
                if (w <= 0 || h <= 0) {
                    continue;
                }
                chosen = s;
                if (predicted_fps(w, h) * UTILISATION >= demand_fps) {
                    break;
                }
            }
            if (reason != nullptr) {
                const int w = ((source_width * chosen / 100) / 16) * 16;
                const int h = ((source_height * chosen / 100) / 16) * 16;
                std::ostringstream text;
                text << cameras << " camera(s) at " << source_width << "x"
                     << source_height << " @ " << source_fps << "fps demand "
                     << static_cast<int>(demand_fps) << "fps; "
                     << chosen << "% is the largest scale predicted to carry "
                     << static_cast<int>(predicted_fps(w, h) * UTILISATION)
                     << "fps at 85% of the vpu";
                if (chosen == floor_scale) {
                    text << " -- it is the FLOOR (the detector needs 640 "
                            "pixels), the board will do what it can";
                }
                *reason = text.str();
            }
            return chosen;
        }

        // -----------------------------------------------------------------
        // the options of the osd, from the configuration of the pipeline.
        // -----------------------------------------------------------------
        vp_nodes::vp_hw_osd_options to_osd_options(const OsdConfig& osd) {
            vp_nodes::vp_hw_osd_options options;
            options.fallback_to_cpu = osd.fallback_to_cpu;
            options.wait_for_zero_copy = osd.wait_for_zero_copy;
            options.auto_device = true;
            // the labels and the mask are the two paths that keep the drawing
            // on the device: they are wired here, otherwise they are never
            // reachable from a deployment.
            options.device_labels = osd.device_labels;
            options.v2d_mask_boxes = osd.v2d_mask_boxes;
            options.draw_once_per_camera = osd.draw_once_per_camera;

            switch (osd.draw_mode) {
                case OsdConfig::DrawMode::Overlay:
                    options.hardware_boxes = false;
                    options.in_place_boxes = false;
                    options.zero_copy_boxes = false;
                    break;
                case OsdConfig::DrawMode::Device2d:
                    options.hardware_boxes = true;
                    options.in_place_boxes = false;
                    options.zero_copy_boxes = false;
                    break;
                case OsdConfig::DrawMode::ZeroCopy:
                    options.hardware_boxes = false;
                    options.in_place_boxes = true;
                    options.zero_copy_boxes = true;
                    break;
                case OsdConfig::DrawMode::InPlace:
                default:
                    options.hardware_boxes = false;
                    options.in_place_boxes = true;
                    options.zero_copy_boxes = false;
                    break;
            }
            return options;
        }

    }

    // ---------------------------------------------------------------------
    // the translation of a result of the engine into a result of the sdk.
    // ---------------------------------------------------------------------
    void Pipeline::Impl::publish_result(
        int channel,
        const std::string& model_id,
        const vp_nodes::vp_detection_slot::vp_detection_result& result) {
        if (!result.valid) {
            return;
        }

        FrameResult frame_result;
        frame_result.channel = channel;
        // the model that produced the result: it is what tells the results
        // apart when a camera watches SEVERAL models.
        frame_result.model_id = model_id;
        frame_result.frame_index = result.frame_index;
        frame_result.width = result.width;
        frame_result.height = result.height;
        frame_result.pts_us = result.pts_us;
        frame_result.latency_us = result.latency_us;

        frame_result.detections.reserve(result.targets.size());
        for (const auto& target : result.targets) {
            if (target == nullptr) {
                continue;
            }
            Detection detection;
            detection.box.x = target->x;
            detection.box.y = target->y;
            detection.box.width = target->width;
            detection.box.height = target->height;
            detection.class_id = target->primary_class_id;
            detection.score = target->primary_score;
            detection.label = target->primary_label;
            detection.track_id = target->track_id;
            // ----------------------------------------------------------------
            // the SECONDARY LABELS: the verdicts of the cascade.
            // ----------------------------------------------------------------
            //
            // they are the labels of the models that eat the boxes of this
            // one.  they are EMPTY when the model has no cascade behind
            // it: the field is additive, and an application that does not
            // use a cascade behaves exactly as before.
            detection.secondary_class_ids = target->secondary_class_ids;
            detection.secondary_scores = target->secondary_scores;
            detection.secondary_labels = target->secondary_labels;
            frame_result.detections.push_back(std::move(detection));
        }

        // -------------------------------------------------------------------
        // the CASCADES.
        // -------------------------------------------------------------------
        //
        // the verdicts of the cascades are NOT merged here: the enriched
        // result of the cascade is published DIRECTLY by the watcher of
        // the cascades (see watch_slots), and it already carries the boxes
        // of the primary model with the secondary labels appended.
        //
        // WHY IT MATTERS:
        //
        // a merge here would APPEND the labels a SECOND time (the cascade
        // clones the boxes of the primary model and appends the labels to
        // the clones, and the merge would append them once more), and the
        // application would see every label twice.
        //
        // it would also MIX the frames: the merge matches the boxes by
        // their index, and the index of a box of a frame is the index of a
        // box of ANOTHER frame when the cascade is late.
        // -------------------------------------------------------------------

        update_counters(frame_result);

        // the TRIGGERS are evaluated BEFORE the callback of the results:
        // an event is more important than a result, and the application
        // that only cares about the events pays nothing for the results.
        fire_triggers(channel, frame_result);

        // the ON DEMAND TRIGGERS are evaluated too: they start the runs of
        // the episodic models.
        fire_on_demand_triggers(channel, frame_result);

        if (config.on_result) {
            try {
                config.on_result(frame_result);
            }
            catch (const std::exception& e) {
                // the callback of the application must NOT take the pipeline
                // down: a fault in the application is a fault of the
                // application.
                VP_WARN(vp_utils::string_format(
                    "[vpsdk] the callback of the results threw an exception: %s",
                    e.what()));
            }
            catch (...) {
                VP_WARN("[vpsdk] the callback of the results threw an unknown exception");
            }
        }
    }

    void Pipeline::Impl::update_counters(const FrameResult& result) {
        {
            std::lock_guard<std::mutex> guard(mutex);
            auto found = detections_by_channel.find(result.channel);
            if (found == detections_by_channel.end()) {
                found = detections_by_channel.emplace(result.channel, 0ULL).first;
            }
            found->second += result.detections.size();
        }
        latency_sum_us.fetch_add(result.latency_us);
        latency_count.fetch_add(1);
        published_results.fetch_add(1);
    }

    // ---------------------------------------------------------------------
    // the PICTURE of the frame that fired (the evidence of a trigger).
    // ---------------------------------------------------------------------
    //
    // THE ORDER OF PREFERENCE, and the honesty of the fallback:
    //
    //   1. the DEVICE frame of the channel, converted at the FULL
    //      resolution of the camera.  it is the exact picture the
    //      detection was made on.
    //   2. the picture at the resolution of the NETWORK, when the device
    //      frame is gone.  it is the same scene, a smaller one, and
    //      approximate is set.
    //   3. nothing at all, when neither is available.
    //
    // WHY THE CONVERSION HOLDS THE LEASE:
    //
    // the pixels of the device are read while the osd may want to write
    // them.  the lease is taken in the SHARED role for the read (the same
    // role the detector uses), and it is released at once: the read is a
    // conversion of one frame, and holding the lease longer would stall
    // the video thread.
    // ---------------------------------------------------------------------
    ImageBuffer Pipeline::Impl::capture_evidence(const std::string& model_id,
                                                 int channel,
                                                 const FrameResult& result) {
        ImageBuffer picture;
        picture.pts_us = result.pts_us;
        picture.frame_index = result.frame_index;

        // the slot of the model: the evidence is per channel, and it is
        // the frame of the last detection of THAT model.
        std::shared_ptr<vp_nodes::vp_detection_slot> slot;
        for (size_t i = 0; i < watched_slots.size(); i++) {
            if (watched_slots[i].first == model_id) {
                slot = watched_slots[i].second;
                break;
            }
        }
        if (slot == nullptr) {
            return picture;
        }

        const auto evidence = slot->evidence(channel);

        // ------------------------------------------------------------------
        // the evidence must belong to the frame of the EVENT.
        // ------------------------------------------------------------------
        //
        // the evidence is the LAST detection of the channel, and the event is
        // not necessarily the last one: the watcher may lag (it delivers only
        // the newest result of a batch), and a cascade publishes at the NEXT
        // stage.  a picture of ANOTHER frame is WORSE than no picture: the
        // boxes and the pixels would not match, and the application would
        // store correct metadata with wrong evidence.
        if (evidence.frame_index >= 0 &&
            result.frame_index >= 0 &&
            evidence.frame_index != result.frame_index) {
            return picture;
        }

        // ------------------------------------------------------------------
        // 1. the exact frame of the device, at the full resolution.
        // ------------------------------------------------------------------
        if (evidence.hw_frame != nullptr) {
            cv::Mat full;
            bool ok = false;
            if (evidence.hw_frame->to_cpu) {
                evidence.hw_frame->acquire_pixel_read();
                ok = evidence.hw_frame->to_cpu(full);
                evidence.hw_frame->release_pixel_read();
            }
            if (ok && !full.empty()) {
                picture.width = full.cols;
                picture.height = full.rows;
                picture.stride = static_cast<int>(full.step);
                picture.data.assign(full.data,
                                    full.data + static_cast<size_t>(full.step) * full.rows);
                return picture;
            }
        }

        // ------------------------------------------------------------------
        // 2. the host picture at the resolution of the source.
        // ------------------------------------------------------------------
        //
        // a source that is not a camera (a push source, a file) has no device
        // frame: its picture is a cv::Mat on the host, and it is the exact
        // one too.
        if (!evidence.source_picture.empty()) {
            const cv::Mat& full = evidence.source_picture;
            picture.width = full.cols;
            picture.height = full.rows;
            picture.stride = static_cast<int>(full.step);
            picture.data.assign(full.data,
                                full.data + static_cast<size_t>(full.step) * full.rows);
            return picture;
        }

        // ------------------------------------------------------------------
        // 3. the picture of the network: the honest fallback.
        // ------------------------------------------------------------------
        if (!evidence.infer_picture.empty()) {
            const cv::Mat& small = evidence.infer_picture;
            picture.width = small.cols;
            picture.height = small.rows;
            picture.stride = static_cast<int>(small.step);
            picture.data.assign(small.data,
                                small.data + static_cast<size_t>(small.step) * small.rows);
            picture.approximate = true;
            return picture;
        }

        // ------------------------------------------------------------------
        // 4. nothing: the event has no pixels.
        // ------------------------------------------------------------------
        return picture;
    }

    // ---------------------------------------------------------------------
    // the evaluation of the TRIGGERS.
    // ---------------------------------------------------------------------
    //
    // a trigger is a CONDITION on the detections: the application declares
    // what it waits for, and only the results that match are delivered to
    // its callback.
    //
    // THE ORDER OF THE EVALUATION:
    //
    // the triggers are evaluated in the order of the configuration, and the
    // first one that matches fires.  a trigger whose condition is a
    // SUBSET of the condition of another one must therefore be declared
    // first.
    //
    // THE DEBOUNCE:
    //
    // a condition that stays true (a person that stands in front of the
    // camera) would fire on every frame.  the debounce is the minimum
    // number of milliseconds between two firings of the SAME trigger: it is
    // what makes the trigger an EVENT and not a state.
    //
    // THE THREAD:
    //
    // it is called from the thread that publishes the result (the thread of
    // the detection), and the callback of the application is called from
    // that thread as well: it must return QUICKLY.
    // ---------------------------------------------------------------------
    void Pipeline::Impl::fire_triggers(int channel, const FrameResult& result) {
        if (triggers.empty()) {
            return;
        }

        const auto now = std::chrono::steady_clock::now();

        for (auto& trigger : triggers) {
            // ----------------------------------------------------------------
            // the MODELS the trigger watches.
            // ----------------------------------------------------------------
            //
            // an empty list means "every model".
            //
            // it is what separates the triggers of a camera that watches
            // SEVERAL models: a trigger that waits for a person detected
            // by the "guard" model must not fire on the results of the
            // "detector" model.
            if (!trigger.config.model_ids.empty()) {
                const bool watched = std::find(trigger.config.model_ids.begin(),
                                               trigger.config.model_ids.end(),
                                               result.model_id) != trigger.config.model_ids.end();
                if (!watched) {
                    continue;
                }
            }

            // ----------------------------------------------------------------
            // the cameras the trigger watches.
            // ----------------------------------------------------------------
            //
            // an empty list means "every camera".
            if (!trigger.config.channels.empty()) {
                const bool watched = std::find(trigger.config.channels.begin(),
                                               trigger.config.channels.end(),
                                               channel) != trigger.config.channels.end();
                if (!watched) {
                    continue;
                }
            }

            // ----------------------------------------------------------------
            // the DEBOUNCE: the trigger does not fire twice in a row.
            // ----------------------------------------------------------------
            if (trigger.config.debounce_ms > 0) {
                const auto elapsed = std::chrono::duration_cast<std::chrono::milliseconds>(
                    now - trigger.last_fire).count();
                if (elapsed < trigger.config.debounce_ms) {
                    continue;
                }
            }

            // ----------------------------------------------------------------
            // the CONDITION: the detections that match.
            // ----------------------------------------------------------------
            //
            // the count of the matching detections is the number of the
            // detections of the result that pass the label and the score.
            int matches = 0;
            for (const auto& detection : result.detections) {
                if (!trigger.config.label.empty() && detection.label != trigger.config.label) {
                    continue;
                }
                if (detection.score < trigger.config.min_score) {
                    continue;
                }
                matches++;
            }

            if (matches < trigger.config.min_detections) {
                continue;
            }

            // ----------------------------------------------------------------
            // it FIRES.
            // ----------------------------------------------------------------
            trigger.last_fire = now;
            trigger.fires++;
            trigger.last_channel = channel;
            trigger.last_fire_us = result.pts_us;

            {
                std::lock_guard<std::mutex> guard(mutex);
                trigger_fires[trigger.config.id] = trigger.fires;
            }

            if (config.on_trigger) {
                TriggerEvent event;
                event.trigger_id = trigger.config.id;
                event.channel = channel;
                event.result = result;
                if (trigger.config.capture_picture) {
                    event.picture = capture_evidence(result.model_id, channel, result);
                }
                try {
                    config.on_trigger(event);
                }
                catch (const std::exception& e) {
                    VP_WARN(vp_utils::string_format(
                        "[vpsdk] the callback of the triggers threw an exception: %s",
                        e.what()));
                }
                catch (...) {
                    VP_WARN("[vpsdk] the callback of the triggers threw an unknown exception");
                }
            }
        }
    }

    // ---------------------------------------------------------------------
    // the DELIVERY of the result of an EPISODIC model.
    // ---------------------------------------------------------------------
    //
    // it is called from the thread of the run of the episodic model (the
    // worker of the node), and it calls the callback of the application
    // from that thread: it must return QUICKLY.
    //
    // IT DOES NOT GO THROUGH THE SLOT:
    //
    // the result of an episodic model is NOT a detection: it is the answer
    // of a model (the description of a scene, the verdict of a heavy
    // recogniser).  it has no box, and it does not belong to a frame that
    // the osd could draw.
    // ---------------------------------------------------------------------
    void Pipeline::Impl::deliver_on_demand(
            const vp_nodes::vp_on_demand_result& raw) {
        OnDemandResult result;
        result.model_id = raw.model_id;
        result.channel = raw.channel;
        result.frame_index = raw.frame_index;
        result.pts_us = raw.pts_us;
        result.duration_us = raw.duration_us;
        result.text = raw.text;
        result.class_id = raw.class_id;
        result.score = raw.score;
        result.normalized = raw.normalized;
        result.kind = static_cast<OutputKind>(raw.output_kind);
        result.outputs.reserve(raw.outputs.size());
        for (const auto& tensor : raw.outputs) {
            Tensor one;
            one.name = tensor.name;
            one.shape = tensor.shape;
            one.values = tensor.values;
            result.outputs.push_back(std::move(one));
        }
        result.failed = !raw.ok;
        result.error = raw.error;

        if (on_demand_callback) {
            try {
                on_demand_callback(result);
            }
            catch (const std::exception& e) {
                VP_WARN(vp_utils::string_format(
                    "[vpsdk] the callback of the on demand results threw an exception: %s",
                    e.what()));
            }
            catch (...) {
                VP_WARN("[vpsdk] the callback of the on demand results threw an unknown exception");
            }
        }
    }

    // ---------------------------------------------------------------------
    // the evaluation of the ON DEMAND TRIGGERS.
    // ---------------------------------------------------------------------
    //
    // an on demand trigger STARTS A RUN of an episodic model: it does NOT
    // call the application, the pipeline does the work.
    //
    // it is called from the thread that publishes the result (the thread of
    // the detection), and the run itself happens in the worker of the
    // episodic model: the detection thread is NOT blocked.
    // ---------------------------------------------------------------------
    void Pipeline::Impl::fire_on_demand_triggers(int channel,
                                                 const FrameResult& result) {
        if (on_demand_triggers.empty() || on_demand_nodes.empty()) {
            return;
        }

        const auto now = std::chrono::steady_clock::now();

        // ----------------------------------------------------------------
        // the ORDER of the evaluation: the priority, higher first.
        // ----------------------------------------------------------------
        //
        // the vector of the triggers is NOT reordered: the report prints it
        // in the order of the configuration, and an operator must find what
        // he wrote.  the order of the evaluation is an index, rebuilt for
        // every result -- it is a handful of entries, and a stale index
        // would be a worse bug than the cost.
        std::vector<size_t> order;
        order.reserve(on_demand_triggers.size());
        for (size_t i = 0; i < on_demand_triggers.size(); i++) {
            order.push_back(i);
        }
        std::stable_sort(order.begin(), order.end(),
                         [this](size_t a, size_t b) {
                             return on_demand_triggers[a].config.priority >
                                    on_demand_triggers[b].config.priority;
                         });

        for (const size_t index : order) {
            auto& trigger = on_demand_triggers[index];
            // ----------------------------------------------------------------
            // the MODEL the trigger WATCHES.
            //
            // an empty one means "every model".
            // ----------------------------------------------------------------
            if (!trigger.config.watched_model_id.empty() &&
                trigger.config.watched_model_id != result.model_id) {
                continue;
            }

            // ----------------------------------------------------------------
            // the cameras the trigger watches: an empty list means "every
            // camera".
            // ----------------------------------------------------------------
            if (!trigger.config.channels.empty() &&
                std::find(trigger.config.channels.begin(),
                          trigger.config.channels.end(),
                          channel) == trigger.config.channels.end()) {
                continue;
            }

            // ----------------------------------------------------------------
            // the DEBOUNCE: it is the bound of the duty cycle of the cores.
            //
            // a trigger without a debounce would start a run on EVERY
            // matching frame, and the episodic model would then run
            // continuously: the detectors would be stopped for ever.
            // the debounce is enforced at the construction of the pipeline
            // (a trigger without one is a configuration error).
            //
            // TWO WINDOWS, AND WHY BOTH:
            //
            //   - the window of the CAMERA bounds how often ONE camera
            //     asks: a camera that just ran waits its turn.
            //   - the window of the TRIGGER bounds the TOTAL: without it,
            //     twelve cameras with twelve windows would run twelve
            //     times in a window, and the detectors would starve.
            //
            // a single window for the whole trigger (the old behaviour)
            // bounds the total but lets the first camera of each window
            // own it: the others are refused for the whole window, and a
            // few cameras win every time.
            // ----------------------------------------------------------------
            const int global_ms = trigger.config.global_debounce_ms > 0
                                      ? trigger.config.global_debounce_ms
                                      : trigger.config.debounce_ms;
            if (global_ms > 0) {
                const auto elapsed = std::chrono::duration_cast<std::chrono::milliseconds>(
                    now - trigger.last_fire).count();
                if (elapsed < global_ms) {
                    continue;
                }
            }
            if (trigger.config.debounce_ms > 0) {
                const auto found = trigger.last_fire_of_channel.find(channel);
                if (found != trigger.last_fire_of_channel.end()) {
                    const auto elapsed = std::chrono::duration_cast<std::chrono::milliseconds>(
                        now - found->second).count();
                    if (elapsed < trigger.config.debounce_ms) {
                        continue;
                    }
                }
            }

            // ----------------------------------------------------------------
            // the CONDITION.
            // ----------------------------------------------------------------
            int matches = 0;
            for (const auto& detection : result.detections) {
                if (!trigger.config.label.empty() &&
                    detection.label != trigger.config.label) {
                    continue;
                }
                if (detection.score < trigger.config.min_score) {
                    continue;
                }
                matches++;
            }
            if (matches < trigger.config.min_detections) {
                continue;
            }

            // ----------------------------------------------------------------
            // the QUOTA of the window, and the round robin.
            // ----------------------------------------------------------------
            //
            // the window of the quota is the global one: when it expires,
            // the count and the set of the cameras that ran start again.
            if (global_ms > 0 &&
                std::chrono::duration_cast<std::chrono::milliseconds>(
                    now - trigger.window_start).count() >= global_ms) {
                trigger.window_start = now;
                trigger.runs_in_window = 0;
                trigger.channels_of_window.clear();
            }
            if (trigger.config.max_runs_per_window > 0) {
                // the quota is spent: no camera runs until the window
                // expires.
                if (trigger.runs_in_window >= trigger.config.max_runs_per_window) {
                    continue;
                }
                // the FAIRNESS: a camera that has not run in this window is
                // preferred over one that has.  the preference is a hold of
                // at most the length of the window, and it is what stops a
                // busy camera from taking every slot.
                if (trigger.runs_in_window > 0 &&
                    trigger.channels_of_window.count(channel) != 0 &&
                    (int)trigger.channels_of_window.size() <
                        trigger.config.max_runs_per_window) {
                    continue;
                }
            }

            // ----------------------------------------------------------------
            // it FIRES: the run of the episodic model is asked.
            // ----------------------------------------------------------------
            //
            // THE ORDER MATTERS: the request is made FIRST, and the state of
            // the trigger is updated ONLY when it was accepted.
            //
            // the request is refused when the queue of the episodic model is
            // full or when there is no picture: counting it as a firing
            // would spend the debounce and the quota of the window on a run
            // that never happened, and the camera would then be silent for a
            // whole window with nothing to show for it.  it is also why a
            // refusal used to be INVISIBLE: the return value was dropped.
            const bool accepted = start_on_demand_run(trigger.config.model_id, channel,
                                                      result.frame_index, result.pts_us);
            if (!accepted) {
                std::lock_guard<std::mutex> guard(mutex);
                on_demand_trigger_refused[trigger.config.id]++;
                continue;
            }

            trigger.last_fire = now;
            trigger.last_fire_of_channel[channel] = now;
            trigger.runs_in_window++;
            trigger.channels_of_window.insert(channel);
            trigger.fires++;
            trigger.last_channel = channel;

            {
                std::lock_guard<std::mutex> guard(mutex);
                on_demand_trigger_fires[trigger.config.id] = trigger.fires;
            }
        }
    }

    // ---------------------------------------------------------------------
    // the START of a run of an EPISODIC model.
    // ---------------------------------------------------------------------
    //
    // it asks the node of the model to run, and the node borrows the cores
    // of the npu exclusively while it runs.
    //
    // IT DOES NOT BLOCK: the request is queued, and the run happens in the
    // worker of the node.
    // ---------------------------------------------------------------------
    bool Pipeline::Impl::start_on_demand_run(const std::string& model_id,
                                             int channel,
                                             int frame_index,
                                             uint64_t pts_us,
                                             const std::vector<vp_nodes::vp_on_demand_named_input>& inputs) {
        // the node of the model.
        std::shared_ptr<vp_nodes::vp_on_demand_infer_node> node;
        for (size_t i = 0; i < on_demand_nodes.size(); i++) {
            if (i < models_of_on_demand.size() && models_of_on_demand[i] == model_id) {
                node = on_demand_nodes[i];
                break;
            }
        }
        if (node == nullptr) {
            VP_WARN(vp_utils::string_format(
                "[vpsdk] the run of the model '%s' was asked, but the model is "
                "not episodic", model_id.c_str()));
            return false;
        }

        // the PICTURE of the run.
        //
        // the episodic model runs on the picture that the detector has
        // ALREADY copied to the host: the node keeps the last one, and the
        // request uses it when the application does not give one.
        //
        // the request is therefore valid even when the picture is not yet
        // available: the node refuses it, and the refusal is counted.
        vp_nodes::vp_on_demand_request request;
        request.channel = channel;
        request.frame_index = frame_index;
        request.pts_us = pts_us;
        request.inputs = inputs;

        return node->request(request);
    }

    // ---------------------------------------------------------------------
    // the thread that watches the slots.
    // ---------------------------------------------------------------------
    //
    // it reads the results of the slots and it publishes them.
    //
    // WHY IT READS THE HISTORY AND NOT THE LAST RESULT:
    //
    // the slot keeps the LAST result of each channel (a register) and a
    // bounded HISTORY of the results.  the watcher uses the history: a
    // result that is published while the watcher was busy is not lost.
    //
    // WHY IT KEEPS ONLY THE FRESHEST RESULT WHEN IT FELL BEHIND:
    //
    // a live pipeline wants the FRESHEST boxes: a box that is 500ms old
    // describes a scene that has moved.  when the watcher falls behind (the
    // callback of the application is slow), it delivers only the last
    // result of the batch instead of a series of stale ones.
    void Pipeline::Impl::watch_slots() {
        while (watching.load()) {
            bool published_any = false;

            // ----------------------------------------------------------------
            // the SLOTS THAT ARE READ: the slots of the detectors.
            // ----------------------------------------------------------------
            //
            // the results of the CASCADES are NOT published on their own:
            // their secondary labels are merged into the boxes of the
            // primary model (see the merge in publish_result), and the
            // application sees every object ONCE.
            //
            // the cascade slots are watched SEPARATELY (below): a cascade
            // publishes its enriched boxes AFTER the primary detector
            // published its own, and the frame must then be published
            // again with the verdicts of the second stage.
            // ----------------------------------------------------------------
            for (const auto& entry : watched_slots) {
                const auto& slot = entry.second;
                if (slot == nullptr) {
                    continue;
                }
                // the model of this slot: it is what tells the results
                // apart when a camera watches SEVERAL models.
                const std::string model_id = entry.first;

                // the channels of the slot: the ones that have published at
                // least one result.
                const auto channels = slot->published_channels();
                for (const int channel : channels) {
                    uint64_t version = 0;
                    {
                        std::lock_guard<std::mutex> guard(mutex);
                        version = consumed_version[consumed_key(model_id, channel)];
                    }

                    // the results that were published after the version the
                    // watcher consumed.
                    auto readout = slot->read_history(channel, version);
                    if (readout.results.empty()) {
                        continue;
                    }

                    if (readout.results.size() > 1) {
                        // the watcher fell behind: only the freshest result
                        // is worth delivering.
                        publish_result(channel, model_id, readout.results.back());
                    }
                    else {
                        publish_result(channel, model_id, readout.results.front());
                    }
                    published_any = true;
                    {
                        std::lock_guard<std::mutex> guard(mutex);
                        consumed_version[consumed_key(model_id, channel)] = readout.last_version;
                    }
                }
            }

            // ----------------------------------------------------------------
            // the CASCADES: the re-publication of the frames they enriched.
            // ----------------------------------------------------------------
            //
            // a cascade is ASYNCHRONOUS: it publishes its enriched boxes
            // AFTER the primary detector published its own.  when the
            // enriched result arrives, the result of the primary frame is
            // published AGAIN, with the secondary labels appended.
            //
            // IT IS NOT A DUPLICATE: the frame index is the same, and the
            // application can recognise the update.  the boxes are the
            // SAME boxes, enriched with the verdicts of the second stage.
            //
            // WHY IT IS NEEDED:
            //
            // without it, the application would receive the boxes of the
            // frame WITHOUT the verdicts of the cascade, and it would
            // never see them.  the secondary labels are the whole point of
            // the cascade.
            // ----------------------------------------------------------------
            for (const auto& entry : cascade_slots_of_primary) {
                const std::string& model_id = entry.first;
                for (const auto& cascade_slot : entry.second) {
                    if (cascade_slot == nullptr) {
                        continue;
                    }
                    const auto channels = cascade_slot->published_channels();
                    for (const int channel : channels) {
                        uint64_t version = 0;
                        {
                            std::lock_guard<std::mutex> guard(mutex);
                            version = consumed_cascade_version[consumed_key(model_id, channel)];
                        }

                        auto readout = cascade_slot->read_history(channel, version);
                        if (readout.results.empty()) {
                            continue;
                        }

                        {
                            std::lock_guard<std::mutex> guard(mutex);
                            consumed_cascade_version[consumed_key(model_id, channel)] =
                                readout.last_version;
                        }

                        // ----------------------------------------------------------------
                        // the frame that was enriched.
                        // ----------------------------------------------------------------
                        //
                        // the ENRICHED result of the cascade is published
                        // DIRECTLY: it holds the boxes of the primary model
                        // (the cascade clones them) with the verdicts of the
                        // second stage appended.
                        //
                        // WHY IT IS NOT READ BACK FROM THE SLOT OF THE
                        // PRIMARY DETECTOR:
                        //
                        // the slot of the primary detector is a "last
                        // writer wins" register: by the time the cascade
                        // publishes its verdict, the detector has already
                        // published SEVERAL other frames, and the snapshot of
                        // the slot is a LATER frame.  reading it back would
                        // therefore drop the verdicts of the second stage
                        // (the frame indexes would not match, and the
                        // application would NEVER see a single secondary
                        // label).
                        //
                        // this was a REAL defect: it was measured on the
                        // board, and the cascade classified 98 boxes while
                        // the application saw ZERO secondary label.
                        const auto& enriched = readout.results.back();

                        // the guards: the frame of the primary model must be
                        // the one that was published, and it must not have
                        // been published twice.
                        if (!enriched.valid) {
                            continue;
                        }
                        if (frame_already_published(model_id, channel,
                                                    enriched.frame_index,
                                                    true)) {
                            // the frame was already published: the verdicts
                            // of the second stage are a late update of a
                            // frame that the application already has.
                            continue;
                        }
                        publish_result(channel, model_id, enriched);
                        published_any = true;
                    }
                }
            }

            // the wait: the watcher sleeps a little when nothing happened.
            if (!published_any) {
                std::this_thread::sleep_for(std::chrono::milliseconds(2));
            }
        }
    }

    // ---------------------------------------------------------------------
    // the CONSTRUCTOR.
    // ---------------------------------------------------------------------
    Pipeline::Pipeline(const PipelineConfig& config)
        : m_impl(std::make_unique<Impl>()) {
        m_impl->config = config;

        // -------------------------------------------------------------------
        // 1. the validation of the configuration.
        // -------------------------------------------------------------------
        //
        // the failures are reported HERE, when the pipeline is BUILT: a
        // broken configuration is a mistake of the application, and it must
        // not wait until the run time to be discovered.
        if (config.cameras.empty()) {
            throw configuration_error("the pipeline has no camera");
        }
        if (config.models.empty()) {
            throw configuration_error("the pipeline has no model");
        }

        // the ids of the models: they are the keys of the sharing of the
        // sessions of the npu, and they must be unique.
        std::map<std::string, const ModelConfig*> models_by_id;
        for (const auto& model : config.models) {
            if (model.id.empty()) {
                throw configuration_error("a model of the pipeline has no id");
            }
            if (model.model_path.empty()) {
                throw configuration_error("the model '" + model.id + "' has no model_path");
            }
            if (models_by_id.count(model.id) > 0) {
                throw configuration_error("the id of the model '" + model.id +
                            "' is used by several models: it must be unique");
            }
            // the FILE must exist: a path that points at nothing used to
            // build a pipeline whose session failed silently, and the
            // application then ran a detector that detected nothing,
            // with no error at all.  A mistake of the deployment (a
            // model that was not copied, a relative path from the wrong
            // directory) must be told when the pipeline is BUILT.
            if (!model_file_exists(model.model_path)) {
                throw configuration_error("the model file of '" + model.id +
                            "' does not exist: '" + model.model_path +
                            "' (the working directory is the one of the "
                            "process: the examples expect ./models/)");
            }
            models_by_id[model.id] = &model;
        }

        // -------------------------------------------------------------------
        // the CASCADES: the models that eat the boxes of another model.
        // -------------------------------------------------------------------
        //
        // a model whose input_model is not empty is a SECONDARY model: it
        // does not watch the video, it watches the boxes of the model of
        // that id.
        //
        // the id must exist, and the model it points at must be a PRIMARY
        // one: a cascade of a cascade is a mistake of the application (the
        // third stage would have to eat the boxes of the second stage, and
        // the second stage does not publish boxes of its own).
        for (const auto& model : config.models) {
            if (model.input_model.empty()) {
                continue;
            }
            if (models_by_id.count(model.input_model) == 0) {
                throw configuration_error("the model '" + model.id +
                            "' eats the boxes of the unknown model '" +
                            model.input_model + "'");
            }
            const auto& primary = models_by_id[model.input_model];
            if (!primary->input_model.empty()) {
                throw configuration_error("the model '" + model.id +
                            "' eats the boxes of the model '" + model.input_model +
                            "', which is itself a cascade: a cascade of a "
                            "cascade is not supported");
            }
        }

        // a model that is EPISODIC must NOT be a cascade: the two modes
        // contradict each other (a cascade is fed by the boxes of another
        // model, an episodic model is fed by the application).
        for (const auto& model : config.models) {
            if (model.on_demand && !model.input_model.empty()) {
                throw configuration_error("the model '" + model.id +
                            "' is both episodic and a cascade: the two modes "
                            "contradict each other");
            }
        }

        // the channels of the cameras and of ALL their published streams:
        // they are the keys of the results, of the slots, of the osd and of
        // the destinations, so a collision silently overwrites one of them.
        //
        // the first stream reuses the channel of the camera; every extra
        // stream derives its channel as camera.channel + s (see the branch
        // creation and the osd of the streams).  BOTH must be unique: a
        // camera 0 with three streams owns 0, 1 and 2, so a camera whose
        // own channel is 1 would collide with that extra stream.
        std::set<int> channels;
        for (const auto& camera : config.cameras) {
            const auto paths = publish_paths_of_camera(camera);
            // s == 0 is the camera itself (and its first published stream).
            // s >= 1 is an extra stream, one per extra publish path.  a
            // camera with no path still reserves its own channel via s == 0.
            const size_t stream_count = std::max<size_t>(1, paths.size());
            for (size_t s = 0; s < stream_count; s++) {
                const int channel = camera.channel + static_cast<int>(s);
                if (channels.count(channel) > 0) {
                    throw configuration_error(
                        "the channel " + std::to_string(channel) +
                        " is used by several cameras or published streams"
                        " (camera " + std::to_string(camera.channel) +
                        "): the channel must be unique across cameras and"
                        " across the streams derived from them");
                }
                channels.insert(channel);
            }

            // the models of the camera: the model_id and the model_ids.
            //
            // a camera must watch AT LEAST one model, and every model it
            // watches must be a model of the configuration.
            const auto models = models_of_camera(camera);
            if (models.empty()) {
                throw configuration_error("the camera " + std::to_string(camera.channel) +
                            " watches no model");
            }
            for (const auto& model : models) {
                if (models_by_id.count(model) == 0) {
                    throw configuration_error("the camera " + std::to_string(camera.channel) +
                                " watches the unknown model '" + model + "'");
                }
                // ----------------------------------------------------------------
                // A CAMERA MUST NOT WATCH A CASCADE.
                // ----------------------------------------------------------------
                //
                // a model whose input_model is not empty is a SECONDARY
                // model: it does not watch the video, it eats the BOXES of
                // another model.  it therefore has NO detector, and a
                // camera that "watches" it receives NOTHING for it.
                //
                // WHY IT MATTERS:
                //
                // without this check, the configuration is accepted and the
                // deployment discovers the problem MUCH later: the boxes of
                // the secondary model never appear in the published
                // picture, and the application does not know why.  the
                // secondary model is not broken: it works, and it publishes
                // its verdicts in the slot of its PRIMARY model (the osd
                // draws them).  what the camera declared is simply not a
                // thing that can be watched.
                //
                // the RIGHT WAY to ask for the verdicts of a cascade is to
                // watch its PRIMARY model: the secondary labels are then
                // appended to the boxes of the primary model (see
                // Detection::secondary_labels).
                const auto& watched = models_by_id[model];
                if (!watched->input_model.empty()) {
                    throw configuration_error("the camera " + std::to_string(camera.channel) +
                                " watches the model '" + model +
                                "', which is a CASCADE (it eats the boxes of "
                                "the model '" + watched->input_model +
                                "'): a camera cannot watch a cascade, it must "
                                "watch its primary model");
                }
                if (watched->on_demand) {
                    throw configuration_error("the camera " + std::to_string(camera.channel) +
                                " watches the model '" + model +
                                "', which is EPISODIC (it runs on demand and "
                                "it does not watch the video): a camera cannot "
                                "watch an episodic model");
                }
            }

            // ----------------------------------------------------------------
            // the MODELS THAT THE OSD DRAWS.
            // ----------------------------------------------------------------
            //
            // a model of the list of the osd that the camera does NOT watch
            // is a mistake of the application: the deployment asked for the
            // boxes of a model that will never run for that camera, and it
            // must know it at the BUILD time, not when it looks at the
            // published picture and sees that the boxes are missing.
            if (!config.osd.draw_models.empty()) {
                for (const auto& model : config.osd.draw_models) {
                    if (models_by_id.count(model) == 0) {
                        throw configuration_error("the osd draws the unknown model '" + model +
                                    "'");
                    }
                    if (std::find(models.begin(), models.end(), model) == models.end()) {
                        throw configuration_error("the osd draws the model '" + model +
                                    "' but the camera " +
                                    std::to_string(camera.channel) +
                                    " does not watch it");
                    }
                }
            }
        }

        // -------------------------------------------------------------------
        // the TRIGGERS: they are validated HERE, when the pipeline is BUILT.
        // -------------------------------------------------------------------
        //
        // a trigger that watches an unknown camera, or that has no id, is a
        // mistake of the application: it must not wait until the run time
        // to be discovered.
        std::set<std::string> trigger_ids;
        for (const auto& trigger : config.triggers) {
            if (trigger.id.empty()) {
                throw configuration_error("a trigger of the pipeline has no id");
            }
            if (!trigger_ids.insert(trigger.id).second) {
                throw configuration_error("the id of the trigger '" + trigger.id +
                            "' is used by several triggers: it must be unique");
            }
            if (trigger.min_detections < 1) {
                throw configuration_error("the trigger '" + trigger.id +
                            "' must wait for at least one detection");
            }
            for (const int channel : trigger.channels) {
                if (channels.count(channel) == 0) {
                    throw configuration_error("the trigger '" + trigger.id +
                                "' watches the unknown camera " +
                                std::to_string(channel));
                }
            }
            for (const auto& model : trigger.model_ids) {
                if (models_by_id.count(model) == 0) {
                    throw configuration_error("the trigger '" + trigger.id +
                                "' watches the unknown model '" + model + "'");
                }
            }
        }

        // -------------------------------------------------------------------
        // the ON DEMAND TRIGGERS: they are validated HERE too.
        // -------------------------------------------------------------------
        //
        // an on demand trigger that watches an unknown model, or that asks
        // for a model that is not episodic, is a mistake of the
        // application: it must not wait until the run time to be
        // discovered.
        std::set<std::string> on_demand_trigger_ids;
        for (const auto& trigger : config.on_demand_triggers) {
            if (trigger.id.empty()) {
                throw configuration_error("an on demand trigger of the pipeline has no id");
            }
            if (!on_demand_trigger_ids.insert(trigger.id).second) {
                throw configuration_error("the id of the on demand trigger '" + trigger.id +
                            "' is used by several triggers: it must be unique");
            }
            if (trigger.model_id.empty()) {
                throw configuration_error("the on demand trigger '" + trigger.id +
                            "' asks for no model");
            }
            const auto found = models_by_id.find(trigger.model_id);
            if (found == models_by_id.end()) {
                throw configuration_error("the on demand trigger '" + trigger.id +
                            "' asks for the unknown model '" + trigger.model_id + "'");
            }
            if (!found->second->on_demand) {
                throw configuration_error("the on demand trigger '" + trigger.id +
                            "' asks for the model '" + trigger.model_id +
                            "', which is not episodic (its on_demand is false)");
            }
            if (trigger.min_detections < 1) {
                throw configuration_error("the on demand trigger '" + trigger.id +
                            "' must wait for at least one detection");
            }
            if (trigger.debounce_ms <= 0) {
                // ----------------------------------------------------------------
                // the DEBOUNCE IS NOT OPTIONAL FOR AN ON DEMAND TRIGGER.
                // ----------------------------------------------------------------
                //
                // the trigger STOPS the detectors while the episodic model
                // runs.  a trigger without a debounce fires on EVERY
                // matching frame, and the episodic model then runs
                // continuously: the detectors are stopped for ever, and
                // the product sees nothing.
                //
                // it is the rule that makes the exclusive borrow of the
                // cores SAFE, and it is enforced here: a deployment that
                // wants a continuous run must not use a trigger, it must
                // use a model that is not episodic.
                throw configuration_error("the on demand trigger '" + trigger.id +
                            "' must have a debounce: the episodic model stops "
                            "the detectors while it runs");
            }
            for (const int channel : trigger.channels) {
                if (channels.count(channel) == 0) {
                    throw configuration_error("the on demand trigger '" + trigger.id +
                                "' watches the unknown camera " +
                                std::to_string(channel));
                }
            }
            if (!trigger.watched_model_id.empty() &&
                models_by_id.count(trigger.watched_model_id) == 0) {
                throw configuration_error("the on demand trigger '" + trigger.id +
                            "' watches the unknown model '" +
                            trigger.watched_model_id + "'");
            }
        }

        // -------------------------------------------------------------------
        // THE ATTACHMENT OF THE CASCADES AND OF THE EPISODIC MODELS.
        // -------------------------------------------------------------------
        //
        // the cascades and the episodic models are NOT nodes of the frame
        // path: they are CONSUMERS of the results of a detector, and they
        // are attached to it with add_consumer() and not with
        // attach_to().
        //
        // WHY THEY NEED THEIR OWN CHECK:
        //
        // the check of the structure of the pipeline (check_pipeline) only
        // walks the graph of the FRAME path, and it therefore knows NOTHING
        // about these two kinds of nodes.  a cascade whose primary model
        // does not exist, or an episodic model that is attached to nobody,
        // would be accepted here and would then silently do nothing at run
        // time: the cascade would never crop anything, and the episodic
        // model would refuse every request ("0 run(s), N refused
        // request(s)") without any hint about the reason.
        //
        // the checks below are therefore made HERE, when the pipeline is
        // BUILT, and the failure is a vpsdk::Error.
        for (const auto& model : config.models) {
            // ----------------------------------------------------------------
            // the CASCADE: its primary model must be a PRIMARY model, and
            // that model must have a detector.
            // ----------------------------------------------------------------
            if (!model.input_model.empty()) {
                const auto primary = models_by_id.find(model.input_model);
                if (primary == models_by_id.end()) {
                    // the unknown primary model is already reported by the
                    // check above: it is not reported twice.
                    continue;
                }
                if (primary->second->on_demand) {
                    throw configuration_error("the model '" + model.id +
                                "' eats the boxes of the model '" +
                                model.input_model +
                                "', which is EPISODIC: an episodic model does "
                                "not publish boxes, a cascade cannot eat them");
                }
                // the primary model must be WATCHED by at least one camera:
                // a detector that no camera watches never runs, and a
                // cascade that eats its boxes would never be triggered.
                bool watched_by_a_camera = false;
                for (const auto& camera : config.cameras) {
                    const auto watched = models_of_camera(camera);
                    if (std::find(watched.begin(), watched.end(),
                                  model.input_model) != watched.end()) {
                        watched_by_a_camera = true;
                        break;
                    }
                }
                if (!watched_by_a_camera) {
                    throw configuration_error("the model '" + model.id +
                                "' eats the boxes of the model '" +
                                model.input_model +
                                "', which no camera watches: the cascade would "
                                "never run");
                }
            }

            // ----------------------------------------------------------------
            // the EPISODIC MODEL: it must be attached to a detector, or it
            // will never receive a picture.
            // ----------------------------------------------------------------
            if (model.on_demand) {
                // the rules of the attachment (see the wiring below):
                //
                //   1. the watched models of the on demand triggers,
                //   2. the other models of the cameras that watch it,
                //   3. the manual mode: the other models of ANY camera.
                //
                // a model that satisfies NONE of them is isolated: it would
                // refuse every request, and the reason would not be
                // visible anywhere.
                bool attachable = false;
                for (const auto& trigger : config.on_demand_triggers) {
                    if (trigger.model_id == model.id &&
                        !trigger.watched_model_id.empty()) {
                        attachable = true;
                        break;
                    }
                }
                if (!attachable) {
                    for (const auto& camera : config.cameras) {
                        const auto watched = models_of_camera(camera);
                        for (const auto& other : watched) {
                            if (other != model.id) {
                                attachable = true;
                                break;
                            }
                        }
                        if (attachable) {
                            break;
                        }
                    }
                }
                if (!attachable) {
                    throw configuration_error("the episodic model '" + model.id +
                                "' is attached to nobody: it would refuse every "
                                "request.  it must be started by an on demand "
                                "trigger (with a watched_model_id), or a camera "
                                "must watch another model of the pipeline");
                }
            }
        }

        // -------------------------------------------------------------------
        // 2. the log.
        // -------------------------------------------------------------------
        //
        // the ENVIRONMENT wins over the configuration, for the two knobs
        // that an operator of a deployment MUST be able to change without
        // rebuilding the application:
        //
        //   VPSDK_LOG_LEVEL  the level of the log of the framework
        //   VPSDK_LOG_FILE   the file of the log (it is empty by default)
        //
        // WHY IT MATTERS FOR THE FILE:
        //
        // the file of the log is also the file that receives the traces of
        // the media sdk (see 2b below).  an operator who wants to keep the
        // traces of the vendor must be able to turn the file on from the
        // command line, without touching the code of the application.
        // -------------------------------------------------------------------
        std::string log_level = config.log_level;
        if (const char* from_env = std::getenv("VPSDK_LOG_LEVEL")) {
            if (std::strlen(from_env) > 0) {
                log_level = from_env;
            }
        }
        std::string log_file = config.log_file;
        if (const char* from_env = std::getenv("VPSDK_LOG_FILE")) {
            if (std::strlen(from_env) > 0) {
                log_file = from_env;
            }
        }

        VP_SET_LOG_TO_CONSOLE(config.log_to_console);
        VP_SET_LOG_LEVEL(parse_log_level(log_level));
        VP_SET_LOG_INCLUDE_CODE_LOCATION(false);
        VP_SET_LOG_INCLUDE_THREAD_ID(false);
        VP_SET_LOG_FILE(log_file);
        vp_utils::vp_logger::get_logger().init();

        // -------------------------------------------------------------------
        // 2b. the LEVEL of the log of the MEDIA sdk.
        // -------------------------------------------------------------------
        //
        // the media sdk of spacemit writes its own traces ("[MPP-DEBUG]",
        // "[MPP-INFO]", "[MPP-ERROR]"), and it writes them REGARDLESS of
        // the level of the log of the framework.
        //
        // WITHOUT THIS CALL, a pipeline of four cameras at 25 fps produced
        // hundreds of lines of vendor traces per second, and they drowned
        // the lines of the framework: the report of the pipeline was
        // unreadable, and the errors of the deployment were invisible.
        //
        // the level of the media sdk is a process global thing: it is set
        // here, ONCE, and it is not changed afterwards.
        // -------------------------------------------------------------------
#ifdef VP_WITH_MPP
        vp_nodes::vp_mpp_runtime::instance().set_log_level(log_level);
#endif

        // -------------------------------------------------------------------
        // 3. the DEVICE of the pipeline.
        // -------------------------------------------------------------------
        //
        // the factory picks the hardware device of the board when it is
        // really there (the dma heap of the kernel, the pools of the video
        // buffer module, the 2d engine), and the software one otherwise.
        //
        // the SAME device is shared by the osd and by the upload nodes: the
        // pools of the dma buffers must be shared, otherwise every node
        // would allocate its own buffers and the memory of the device would
        // blow up.
        m_impl->device = vp_nodes::vp_make_hw_device();
        VP_INFO(vp_utils::string_format(
            "[vpsdk] the device of the pipeline is '%s'%s",
            m_impl->device ? m_impl->device->name().c_str() : "(none)",
            (m_impl->device && vp_nodes::hw_device_is_hardware(m_impl->device))
                ? " (the hardware one)" : " (the software one)"));

        // -------------------------------------------------------------------
        // THE HARDWARE DEVICE IS REQUIRED BY THE PUBLICATION.
        // -------------------------------------------------------------------
        //
        // a camera that PUBLISHES a stream needs the hardware device: the
        // encoder of the board and the osd of the device write into the
        // dma memory of the device.
        //
        // on a machine that has no board (a host of the tests), the device
        // is the software one, and the publication CANNOT work.  the
        // pipeline must say so instead of starting and publishing nothing.
        // -------------------------------------------------------------------
        {
            bool needs_device = false;
            for (const auto& camera : config.cameras) {
                if (!publish_paths_of_camera(camera).empty()) {
                    needs_device = true;
                    break;
                }
            }
            if (needs_device && m_impl->device != nullptr &&
                !vp_nodes::hw_device_is_hardware(m_impl->device)) {
                throw hardware_error(
                    "the camera of this pipeline publishes a stream, and the "
                    "hardware device of the board is not available on this "
                    "machine: the sdk needs the media sdk of the board and the "
                    "dma heap of the kernel.  a pipeline whose cameras are "
                    "pushed by the application, and that publishes nothing, "
                    "does not need it.");
            }
        }

        // -------------------------------------------------------------------
        // 3b. the PRE-FLIGHT of the models.
        // -------------------------------------------------------------------
        //
        // WHY IT IS DONE HERE, BEFORE ANY NODE IS CREATED:
        //
        // the load of a model is the one step that the SDK does EAGERLY (the
        // text decoder of a vlm is a resident file that is read at the
        // startup), and it is the one that fails for reasons that are NOT
        // the configuration: the gguf is missing, it is truncated, the
        // memory is short.
        //
        // when the application says that such a model may be LEFT OUT (see
        // ModelConfig::on_unavailable), the pipeline must know it BEFORE it
        // builds the triggers, the osd and the cameras that refer to it:
        // pruning them afterwards would mean walking the whole graph again,
        // and forgetting one of them would leave a dangling reference.
        //
        // the set below is the single source of truth: everything that
        // follows asks it, and nothing refers to a model that is in it.
        std::set<std::string> unavailable_models;
        {
            // ONE LOAD PER DISTINCT FILE: two vlm models often share the
            // same gguf, and the second one must not read the file again.
            for (const auto& model : config.models) {
                // the text decoder is a thing of the EPISODIC models: they
                // are the ones that run a vlm on demand.  a detector never
                // gets one, and the pre-flight must not load a file that the
                // build below would not use.
                if (!model.on_demand || model.text_model_path.empty()) {
                    continue;
                }
                std::shared_ptr<vp_nodes::vp_text_decoder> decoder;
                {
                    std::lock_guard<std::mutex> guard(m_impl->text_decoders_mutex);
                    const auto found = m_impl->text_decoders.find(model.text_model_path);
                    if (found != m_impl->text_decoders.end()) {
                        decoder = found->second;
                    }
                }
                if (decoder == nullptr) {
                    vp_nodes::vp_text_decoder_options decoder_options;
                    decoder_options.model_path = model.text_model_path;
                    decoder_options.context_size = model.text_context_size;
                    decoder_options.threads = model.text_threads;
                    decoder_options.max_new_tokens = model.text_max_tokens;
                    decoder_options.hidden_size = model.text_hidden_size;
                    if (!model.text_prompt.empty()) {
                        decoder_options.prompt = model.text_prompt;
                    }
                    auto created = std::make_shared<vp_nodes::vp_text_decoder>(
                        decoder_options);
                    if (!created->load()) {
                        // ------------------------------------------------------------------
                        // THE DECODER COULD NOT BE LOADED.
                        // ------------------------------------------------------------------
                        //
                        // the model is not available: the gguf is missing, it is
                        // truncated, it is not a gguf, or the memory is short.
                        //
                        // THE APPLICATION DECIDES what that means:
                        //
                        //   FailFast: it is an error of the pipeline.  It is NOT an
                        //             InvalidArgument: the configuration is right,
                        //             the model is what failed.
                        //
                        //   Skip    : the model is left out, the pipeline runs with
                        //             the rest of its models, and the reason is kept
                        //             for skipped_models().  A vlm that enriches an
                        //             alarm is an EXTRA, and the alarm is still worth
                        //             raising without its description.
                        const std::string reason =
                            "the text decoder of the model '" + model.id +
                            "' cannot be loaded: " + created->last_error();
                        if (model.on_unavailable == OnUnavailable::FailFast) {
                            throw vpsdk::Error(reason, vpsdk::ErrorCode::ModelLoadFailed);
                        }
                        VP_WARN(vp_utils::string_format(
                            "[vpsdk] %s (the model is SKIPPED, see "
                            "ModelConfig::on_unavailable)", reason.c_str()));
                        SkippedModel skipped;
                        skipped.model_id = model.id;
                        skipped.code = ErrorCode::ModelLoadFailed;
                        skipped.reason = reason;
                        skipped.text_decoder = true;
                        m_impl->skipped_models.push_back(std::move(skipped));
                        unavailable_models.insert(model.id);
                        continue;
                    }
                    decoder = created;
                    std::lock_guard<std::mutex> guard(m_impl->text_decoders_mutex);
                    m_impl->text_decoders.emplace(model.text_model_path, decoder);
                }
            }
        }

        // -------------------------------------------------------------------
        // the STATE of the TRIGGERS.
        // -------------------------------------------------------------------
        //
        // the moment of the last firing is set to the EPOCH: the first
        // result that matches therefore fires immediately, and the
        // debounce only applies to the firings that follow it.
        for (const auto& trigger : config.triggers) {
            // ----------------------------------------------------------------
            // a trigger that watches a model that is NOT THERE is not created.
            // ----------------------------------------------------------------
            //
            // it would never fire: the results of a model that was left out
            // are never published, and the trigger would wait for them for
            // ever.  it would also appear in the report as a trigger that
            // fires zero times, which is exactly the misleading state that
            // skipped_models() exists to avoid.
            //
            // the pruning is the JSON of the configuration, not the code:
            // the application is told which model is missing, and the
            // trigger is silently absent because the model it describes is
            // absent too.
            {
                bool watches_unavailable = false;
                for (const auto& model_id : trigger.model_ids) {
                    if (unavailable_models.count(model_id) > 0) {
                        watches_unavailable = true;
                        break;
                    }
                }
                if (watches_unavailable) {
                    VP_WARN(vp_utils::string_format(
                        "[vpsdk] the trigger '%s' watches a model that was "
                        "skipped: it is not created", trigger.id.c_str()));
                    continue;
                }
            }
            // the state holds atomic counters: it is neither copyable nor
            // movable, so it is built IN PLACE.
            m_impl->triggers.emplace_back();
            m_impl->triggers.back().config = trigger;
            m_impl->triggers.back().last_fire = std::chrono::steady_clock::time_point{};
        }

        // -------------------------------------------------------------------
        // the STATE of the ON DEMAND TRIGGERS.
        // -------------------------------------------------------------------
        for (const auto& trigger : config.on_demand_triggers) {
            // the same rule as above: the trigger of a skipped model would
            // ask for a run that can never happen.
            if (unavailable_models.count(trigger.model_id) > 0) {
                VP_WARN(vp_utils::string_format(
                    "[vpsdk] the on demand trigger '%s' asks for a model that "
                    "was skipped: it is not created", trigger.id.c_str()));
                continue;
            }
            // see above: the atomic counters forbid a move.
            m_impl->on_demand_triggers.emplace_back();
            m_impl->on_demand_triggers.back().config = trigger;
            m_impl->on_demand_triggers.back().last_fire =
                std::chrono::steady_clock::time_point{};
        }

        // -------------------------------------------------------------------
        // 4. the DETECTORS: one per model.
        // -------------------------------------------------------------------
        //
        // the number of the cameras that watch a model is the WEIGHT of the
        // model in the allocation of the cores of the npu: the runtime
        // gives the cores to the models by their weight, and the
        // application never writes a core mask.
        //
        // a camera that watches SEVERAL models counts ONCE for each of
        // them: the frames of that camera are merged into the batch of
        // each of the models.
        std::map<std::string, int> cameras_per_model;
        for (const auto& camera : config.cameras) {
            for (const auto& model : models_of_camera(camera)) {
                cameras_per_model[model]++;
            }
        }
        // -------------------------------------------------------------------
        // the PRIORITY of the cameras, PER MODEL.
        // -------------------------------------------------------------------
        //
        // the priority of a camera is the order in which it is served when
        // the merge builds a batch that is not full: the critical camera is
        // served first, and the fairness of the rotation is kept for the
        // cameras of the SAME priority.
        //
        // it is a property of the camera INSIDE its model, and it is
        // therefore a map per model: the map of the options of the node
        // holds the cameras of THAT node only.
        //
        // a camera that watches several models has its priority in EACH of
        // them: it is the critical camera of every model it watches.
        std::map<std::string, std::map<int, int>> priority_per_model;
        for (const auto& camera : config.cameras) {
            for (const auto& model : models_of_camera(camera)) {
                priority_per_model[model][camera.channel] = camera.priority;
            }
        }

        // -------------------------------------------------------------------
        // the GATE of the cores.
        // -------------------------------------------------------------------
        //
        // it is created ONCE for the pipeline, and it is shared by the
        // detectors, the cascades and the episodic models.
        //
        // it exists only when the pipeline declares at least one EPISODIC
        // model: a pipeline without episodic models does not pay the cost
        // of the gate (a mutex and a condition variable per pipeline).
        bool has_on_demand = false;
        for (const auto& model : config.models) {
            if (model.on_demand) {
                has_on_demand = true;
                break;
            }
        }
        if (has_on_demand) {
            m_impl->core_gate = std::make_shared<vp_nodes::vp_core_gate>();
        }

        std::map<std::string, size_t> detector_index;
        for (const auto& model : config.models) {
            // ------------------------------------------------------------------
            // the models that do NOT get a detector.
            // ------------------------------------------------------------------
            //
            //   - a CASCADE (input_model is not empty) does not watch the
            //     video: it eats the boxes of another model.  it has no
            //     detector, it is a CONSUMER of the results of its
            //     primary detector.
            //
            //   - an EPISODIC model (on_demand is true) does not watch the
            //     video either: it runs when the application asks for it.
            //     it has no detector, and it never receives a frame.
            if (!model.input_model.empty() || model.on_demand) {
                continue;
            }
            vp_nodes::vp_batch_infer_options options;
            options.model_id = model.id;
            options.model_path = model.model_path;
            options.labels_path = model.labels_path;
            options.model_config_path = model.model_config_path;
            options.input_width = model.input_width;
            options.input_height = model.input_height;
            options.camera_count = cameras_per_model[model.id];
            options.backend_type = to_backend_type(model.backend);
            options.backend_config = to_backend_config(model);
            options.merge_timeout_ms = 20;
            options.infer_interval_ms = model.infer_interval_ms;
            options.per_channel_infer_interval_ms = model.per_channel_infer_interval_ms;
            options.score_threshold = model.score_threshold;
            options.confidence_threshold = model.score_threshold;
            options.nms_threshold = model.nms_threshold;
            options.max_det = model.max_det;
            options.nms_per_class = model.nms_per_class;
            options.model_priority = model.model_priority;
            // ------------------------------------------------------------------
            // the TRACKING of the detections.
            // ------------------------------------------------------------------
            //
            // it is done in the thread that decodes the results, on the
            // targets it just created, and BEFORE it publishes them: the
            // slot therefore hands out the targets already tracked, and the
            // contract of the slot ("read only after the publication") is
            // kept.
            options.enable_tracking = model.enable_tracking;
            options.fill_trajectories = model.fill_trajectories;
            // ------------------------------------------------------------------
            // the LIMITS of the model.
            // ------------------------------------------------------------------
            //
            // the MAXIMUM number of cores: the scheduler caps the cores of
            // this model, and the cores that are left are given to the other
            // models.  it is the knob that makes a model FASTER when the npu
            // is oversubscribed (a session that drives more cores than its
            // model can feed is SLOWER, not faster).
            options.max_cores = model.max_cores;
            // the PRIORITY of the cameras of this model: the cameras are
            // served in that order when the batch is not full.
            {
                const auto found = priority_per_model.find(model.id);
                if (found != priority_per_model.end()) {
                    options.channel_priority = found->second;
                }
            }
            // the results are published in the SLOT and not in the frame
            // meta: the detection is asynchronous, and the results belong
            // to a frame that the pipeline has already delivered.
            options.publish_to_slot = true;
            // the AUTO batch: the runtime picks the smallest batched model
            // of the folder that covers the number of the cameras.
            options.auto_batch = (model.batch_size <= 0);
            options.batch_size = (model.batch_size > 0) ? model.batch_size : 1;
            // ------------------------------------------------------------------
            // the GATE of the cores.
            // ------------------------------------------------------------------
            //
            // the detector obeys the gate: it stops submitting to the npu
            // while an episodic model borrows the cores.
            //
            // it is null when the pipeline has no episodic model: a
            // detector that always runs does not pay the cost of the gate.
            options.gate = m_impl->core_gate;

            auto slot = std::make_shared<vp_nodes::vp_detection_slot>();
            auto detector = std::make_shared<vp_nodes::vp_batch_infer_node>(
                "detector_" + model.id, options, slot);
            // the threads take their reference on the node: they are
            // started once the shared_ptr exists (see start_threads).
            detector->start_threads();

            detector_index[model.id] = m_impl->detectors.size();
            m_impl->detectors.push_back(detector);
            m_impl->slots.push_back(slot);
            m_impl->models_of_slots.push_back(model.id);
            m_impl->all_nodes.push_back(detector);
        }

        // -------------------------------------------------------------------
        // 4b. the CASCADES: the SECONDARY models.
        // -------------------------------------------------------------------
        //
        // a model whose input_model is not empty is a SECONDARY model: it
        // does not watch the video, it watches the BOXES of the model of
        // that id.
        //
        // it is NOT a node of the frame path: it is a CONSUMER of the
        // results of its primary detector.  the detector hands the results
        // and the picture it worked on to the cascade, and the cascade
        // crops the boxes and runs its own model on the crops.
        //
        // WHY IT IS NOT A NODE OF THE FRAME PATH:
        //
        // the detector of this framework is ASYNCHRONOUS: it publishes its
        // results in a slot, and the frame of the pipeline goes on without
        // waiting for the npu.  a cascade that was in the frame path would
        // have to wait for the detection of the frame it is cropping, and
        // the video would then run at the rate of the SLOWEST stage.
        //
        // the enriched boxes are published in the slot of the cascade, and
        // the osd draws THAT slot: the picture shows the verdicts of the
        // second stage.
        std::map<std::string, size_t> cascade_index;
        for (const auto& model : config.models) {
            if (model.input_model.empty()) {
                continue;
            }
            vp_nodes::vp_cascade_infer_options options;
            options.model_id = model.id;
            options.model_path = model.model_path;
            options.labels_path = model.labels_path;
            options.model_config_path = model.model_config_path;
            options.input_width = model.input_width;
            options.input_height = model.input_height;
            options.applies_to_class_ids = model.applies_to_class_ids;
            options.crop_padding = model.crop_padding;
            options.min_box_width = model.min_box_width;
            options.min_box_height = model.min_box_height;
            options.softmax = model.softmax;
            options.backend_type = to_backend_type(model.backend);
            options.backend_config = to_backend_config(model);
            options.model_priority = model.model_priority;
            options.max_cores = model.max_cores;
            // the GATE of the cores: the cascade obeys it like the
            // detectors do.
            options.gate = m_impl->core_gate;
            // the number of the cameras that feed the PRIMARY model: it is
            // the weight of the cascade in the allocation of the cores.
            {
                const auto found = cameras_per_model.find(model.input_model);
                options.camera_count = (found != cameras_per_model.end()) ? found->second : 1;
            }

            auto slot = std::make_shared<vp_nodes::vp_detection_slot>();
            auto cascade = std::make_shared<vp_nodes::vp_cascade_infer_node>(
                "cascade_" + model.id, options, slot);

            cascade_index[model.id] = m_impl->cascades.size();
            m_impl->cascades.push_back(cascade);
            m_impl->models_of_cascades.push_back(model.id);
            // ----------------------------------------------------------------
            // the slot of the cascade: it holds the ENRICHED boxes.
            // ----------------------------------------------------------------
            //
            // it is indexed by the id of the PRIMARY model, and NOT by the
            // id of the cascade: the enriched boxes ARE the boxes of the
            // primary model, with the verdicts of the second stage.
            //
            // several cascades can enrich the SAME primary model: their
            // slots are APPENDED to the list of the primary model, and
            // their secondary labels are appended to the boxes of the
            // primary model, in the order of the configuration.
            // ----------------------------------------------------------------
            m_impl->cascade_slots_of_primary[model.input_model].push_back(slot);
        }

        // -------------------------------------------------------------------
        // the SLOTS THAT THE WATCHER READS.
        // -------------------------------------------------------------------
        //
        // they are the slots of the detectors: the results of the cascades
        // are MERGED into them (see the merge of the secondary labels), and
        // they are not published on their own.
        for (size_t i = 0; i < m_impl->slots.size(); i++) {
            if (i >= m_impl->models_of_slots.size()) {
                continue;
            }
            m_impl->watched_slots.emplace_back(m_impl->models_of_slots[i],
                                                m_impl->slots[i]);
            // ----------------------------------------------------------------
            // the EVIDENCE: it is kept only when a trigger of this model
            // asks for the picture of the event.
            // ----------------------------------------------------------------
            //
            // see TriggerConfig::capture_picture and
            // vp_detection_slot::set_evidence_enabled: the kept frame holds
            // a dma buffer of the decoder, and the quota of a channel is 3.
            {
                bool wants_picture = false;
                for (const auto& trigger : m_impl->triggers) {
                    if (!trigger.config.capture_picture) {
                        continue;
                    }
                    if (trigger.config.model_ids.empty() ||
                        std::find(trigger.config.model_ids.begin(),
                                  trigger.config.model_ids.end(),
                                  m_impl->models_of_slots[i]) != trigger.config.model_ids.end()) {
                        wants_picture = true;
                        break;
                    }
                }
                m_impl->slots[i]->set_evidence_enabled(wants_picture);
            }
        }

        // -------------------------------------------------------------------
        // 4c. the EPISODIC MODELS: the models that run on demand.
        // -------------------------------------------------------------------
        //
        // they are NOT fed by the frames of the cameras: the application
        // asks for their runs (Pipeline::run_on_demand_model), or the on
        // demand triggers of the configuration do it.
        //
        // they BORROW the cores of the npu exclusively while they run, and
        // the detectors stop submitting during that time.
        //
        // the GATE is SHARED: it is created once for the pipeline (see
        // above), and the detectors, the cascades and the episodic models
        // all hold it.
        //
        // the callback of the episodic models: it is the callback of the
        // results of the public api, and it is called from the thread of
        // the run.
        m_impl->on_demand_callback = config.on_demand_result;

        std::map<std::string, size_t> on_demand_index;
        for (const auto& model : config.models) {
            if (!model.on_demand) {
                continue;
            }
            // ----------------------------------------------------------------
            // a model that the pre-flight LEFT OUT gets no node.
            // ----------------------------------------------------------------
            //
            // its decoder could not be loaded, and the pipeline runs without
            // it: no node means that nothing can run it, that no trigger can
            // find it, and that the picture of the detectors is not copied
            // for a consumer that does not exist.
            if (unavailable_models.count(model.id) > 0) {
                continue;
            }
            vp_nodes::vp_on_demand_infer_options options;
            options.model_id = model.id;
            options.model_path = model.model_path;
            options.labels_path = model.labels_path;
            options.model_config_path = model.model_config_path;
            options.input_width = model.input_width;
            options.input_height = model.input_height;
            options.reserved_cores = model.reserved_cores;
            options.borrow_timeout_ms = model.borrow_timeout_ms;
            options.borrow_priority = model.model_priority;
            options.backend_type = to_backend_type(model.backend);
            options.backend_config = to_backend_config(model);
            options.model_priority = model.model_priority;
            options.max_cores = model.max_cores;
            options.softmax = model.softmax;
            options.gate = m_impl->core_gate;
            // the preprocessing of the model: it is the tensor the model
            // expects, and it used to be hard coded in the node.
            options.scale = model.input_normalization.scale;
            options.mean = cv::Scalar(model.input_normalization.mean[0],
                                      model.input_normalization.mean[1],
                                      model.input_normalization.mean[2]);
            options.std = cv::Scalar(model.input_normalization.std[0],
                                     model.input_normalization.std[1],
                                     model.input_normalization.std[2]);
            options.swap_rb = model.input_swap_rb;
            // the kind of the answer and its decoding.
            options.output_kind = static_cast<int>(model.output_kind);
            options.normalize_output = model.normalize_output;
            // the seam of the text models.
            options.text_generator = model.text_generator;
            options.text_max_tokens = model.text_max_tokens;
            options.prompt_ids = model.prompt_ids;

            // ----------------------------------------------------------------
            // the EMBEDDED text decoder of a vlm.
            // ----------------------------------------------------------------
            //
            // it is created ONCE per pipeline and SHARED by the models that
            // ask for the same gguf: the model is read from the disk, and a
            // second copy would cost the memory and the load time for
            // nothing.
            //
            // the decoder is resident: it is loaded here (at the startup of
            // the pipeline) and it is never recreated, exactly like the
            // session of the npu.  the trigger then only runs it.
            if (!model.text_model_path.empty()) {
                std::lock_guard<std::mutex> guard(m_impl->text_decoders_mutex);
                auto found = m_impl->text_decoders.find(model.text_model_path);
                if (found == m_impl->text_decoders.end()) {
                    // ------------------------------------------------------------------
                    // THE DECODER IS NOT THERE.
                    // ------------------------------------------------------------------
                    //
                    // the pre-flight (see above) loads every decoder, and it
                    // either threw or left the model out.  a model that
                    // reaches this point with a decoder that was not loaded
                    // is a model that was SKIPPED: its node is not created.
                    continue;
                }
                options.text_decoder = found->second;
            }

            auto node = std::make_shared<vp_nodes::vp_on_demand_infer_node>(
                "on_demand_" + model.id, options,
                [impl = m_impl.get()](const vp_nodes::vp_on_demand_result& result) {
                    impl->deliver_on_demand(result);
                });

            on_demand_index[model.id] = m_impl->on_demand_nodes.size();
            m_impl->on_demand_nodes.push_back(node);
            m_impl->models_of_on_demand.push_back(model.id);
        }

        // -------------------------------------------------------------------
        // 4d. the ATTACHMENT of the cascades and of the episodic models to
        // their primary detectors.
        // -------------------------------------------------------------------
        //
        // they are CONSUMERS of the results of the primary detector: they
        // are attached to it, and not to the source of the frames.
        for (const auto& model : config.models) {
            if (!model.input_model.empty()) {
                const auto primary = detector_index.find(model.input_model);
                const auto cascade = cascade_index.find(model.id);
                if (primary != detector_index.end() && cascade != cascade_index.end()) {
                    m_impl->detectors[primary->second]->add_consumer(
                        m_impl->cascades[cascade->second]);
                }
            }
            if (model.on_demand) {
                // ----------------------------------------------------------------
                // the DETECTOR that feeds the episodic model.
                // ----------------------------------------------------------------
                //
                // the episodic model is not fed by the frames of the
                // cameras: it runs on demand, and it works on the LAST
                // picture that a detector handed over for that camera.
                //
                // the detector it hangs from is the one of the WATCHED
                // MODEL of the on demand triggers that start it:
                //
                //   - the trigger "describe_the_person" watches the model
                //     "guard": the episodic model eats the pictures of the
                //     "guard".
                //
                // the OLD RULE WAS WRONG, and it was measured on the
                // board: the episodic model was attached to a detector only
                // when a CAMERA watched the episodic model, and the
                // episodic model is never watched by a camera (it does not
                // watch the video).  the result was that the episodic
                // model NEVER received a picture, and every request was
                // REFUSED ("4 refused request(s), 0 run(s)").
                //
                // the SECOND rule (a camera that watches the episodic model
                // together with another one) is kept: it is the case of a
                // camera that watches the episodic model and a detector.
                std::set<std::string> primary_ids;

                // the rule 1: the watched models of the triggers.
                for (const auto& trigger : config.on_demand_triggers) {
                    if (trigger.model_id != model.id) {
                        continue;
                    }
                    if (trigger.watched_model_id.empty()) {
                        continue;
                    }
                    primary_ids.insert(trigger.watched_model_id);
                }

                // the rule 2: a camera that watches the episodic model and
                // another one.
                for (const auto& camera : config.cameras) {
                    const auto models = models_of_camera(camera);
                    if (std::find(models.begin(), models.end(), model.id) == models.end()) {
                        continue;
                    }
                    for (const auto& other : models) {
                        if (other != model.id) {
                            primary_ids.insert(other);
                        }
                    }
                }

                // the rule 3: the MANUAL mode.
                //
                // the application asks for a run by itself
                // (Pipeline::run_on_demand_model), and it does not need any
                // trigger.  the episodic model must therefore hang from the
                // detector of the cameras: it is the detector that hands it
                // the pictures it works on.
                //
                // without this rule, a manual run is always REFUSED, even
                // when the cameras are full of pictures.
                //
                // WHY IT IS ONE DETECTOR PER CAMERA AND NOT ALL OF THEM:
                //
                // the episodic model keeps the LAST picture of every
                // channel it is attached to, and the picture it works on is
                // the one of the channel of the request.  attaching it to
                // EVERY detector of EVERY camera therefore multiplies the
                // copies of the pictures it keeps by the number of the
                // models, for NOTHING: the channels are the same.
                //
                // it also multiplies the CALLS of on_detection: the
                // episodic model is called once per detector per frame,
                // and the copies it does not need are pure waste of the
                // memory and of the bandwidth of the pictures.
                //
                // the rule is therefore narrowed to the FIRST detector of
                // EACH camera: one detector per camera is enough to feed
                // the episodic model, and every channel of every camera
                // keeps a picture.
                if (primary_ids.empty()) {
                    for (const auto& camera : config.cameras) {
                        for (const auto& other : models_of_camera(camera)) {
                            if (other == model.id) {
                                continue;
                            }
                            // only a model that HAS a detector can feed
                            // the episodic model: a cascade has no
                            // detector, and it cannot hand over a picture.
                            if (detector_index.find(other) == detector_index.end()) {
                                continue;
                            }
                            primary_ids.insert(other);
                            break;
                        }
                    }
                }

                const auto episodic = on_demand_index.find(model.id);
                for (const auto& primary_id : primary_ids) {
                    const auto primary = detector_index.find(primary_id);
                    if (primary == detector_index.end() ||
                        episodic == on_demand_index.end()) {
                        continue;
                    }
                    m_impl->detectors[primary->second]->add_consumer(
                        m_impl->on_demand_nodes[episodic->second]);
                }
            }
        }

        // -------------------------------------------------------------------
        // 4. the CAMERAS: the sources, the osd and the destinations.
        // -------------------------------------------------------------------
        for (const auto& camera : config.cameras) {
            // ----------------------------------------------------------------
            // the PATHS that the camera publishes.
            // ----------------------------------------------------------------
            //
            // it is the publish_path and the publish_paths of the list: a
            // camera may publish SEVERAL streams, and they are the SAME
            // picture under different names.
            const auto publish_paths = publish_paths_of_camera(camera);
            // the channel of the FIRST stream of the camera: it is the
            // channel of the camera itself.
            //
            // the streams that follow get their own channels, and those
            // channels are the ones of the PUBLISHED STREAMS (they are the
            // identity of the STREAM, and not the identity of the camera).
            const int first_stream_channel = camera.channel;

            // ----------------------------------------------------------------
            // the source.
            // ----------------------------------------------------------------
            std::shared_ptr<vp_nodes::vp_node> source;
            std::shared_ptr<vp_nodes::vp_hw_upload_node> upload;
            if (camera.url.empty()) {
                // the application pushes the frames: the source is the
                // application node.
                auto app_src = std::make_shared<vp_nodes::vp_app_src_node>(
                    "src_" + std::to_string(camera.channel), camera.channel, 30);
                m_impl->push_sources[camera.channel] = app_src;
                source = app_src;

                // the pictures that the application pushes live in the
                // memory of the host, and the hardware encoder of the board
                // cannot take them: they are uploaded in the memory of the
                // device first.
                //
                // ONE UPLOAD PER PUBLISHED STREAM, not one per camera:
                // the branch stamps the channel of ITS stream before the
                // upload, and the upload must carry that stamp to the osd
                // and to the encoder.  a single shared upload fed by the
                // source would make all the streams read the results of
                // the FIRST one.
                if (!publish_paths.empty() &&
                    m_impl->device != nullptr && m_impl->device->ready()) {
                    for (size_t s = 0; s < publish_paths.size(); s++) {
                        const int stream_channel =
                            camera.channel + static_cast<int>(s);
                        auto stream_upload =
                            std::make_shared<vp_nodes::vp_hw_upload_node>(
                                "upload_" + std::to_string(stream_channel),
                                stream_channel, m_impl->device);
                        m_impl->uploads.push_back(stream_upload);
                        m_impl->uploads_by_channel[stream_channel] =
                            stream_upload;
                        m_impl->all_nodes.push_back(stream_upload);
                    }
                    // keep the camera-channel alias for stream 0, which is
                    // also s == 0.  the code that looks up by camera.channel
                    // therefore finds the upload of the MAIN stream.
                    upload = m_impl->uploads_by_channel[camera.channel];
                }
            }
            else {
#ifdef VP_WITH_MPP
                // the decoder of the board: the pictures stay in the memory
                // of the device, they are never copied to the host.
                vp_nodes::vp_mpp_vdec_config vdec_config;
                vdec_config.prefer_tcp = true;
                vdec_config.wait_key_frame = true;
                // the adaptive rate: the decoder measures the pressure of the
                // vpu and it moves the rate of the publication.  it needs the
                // decimate mode, which drops the pictures AFTER the decoder
                // (the reference chain is never broken).
                vdec_config.adaptive_rate = camera.adaptive_rate;
                vdec_config.adaptive_rate_detection_only = camera.adaptive_rate_detection_only;
                vdec_config.adaptive_min_fps = camera.adaptive_min_fps;
                vdec_config.adaptive_max_fps = camera.adaptive_max_fps;
                // the scale of the output: it is the knob of the twelve
                // camera deployments (see CameraConfig::output_scale_percent).
                // the vpu scales while it decodes, so the smaller picture
                // costs less at every stage that follows.
                //
                // A NEGATIVE value is AUTO: the scale is chosen from the
                // capacity of the vpu (see auto_output_scale).
                int scale = camera.output_scale_percent;
                if (scale < 0) {
                    std::string reason;
                    scale = auto_output_scale(
                        static_cast<int>(m_impl->config.cameras.size()),
                        camera.source_width, camera.source_height,
                        camera.source_fps, &reason);
                    // the decision is recorded for report(): a scale that
                    // the pipeline chose changes the resolution of the
                    // published video, and the operator must be able to
                    // see it and to argue with it.
                    Impl::auto_scale_entry entry;
                    entry.channel = camera.channel;
                    entry.source_width = camera.source_width;
                    entry.source_height = camera.source_height;
                    entry.source_fps = camera.source_fps;
                    entry.scale = scale;
                    const int align = scale > 0 ? 16 : 1;
                    entry.output_width =
                        ((camera.source_width * scale / 100) / align) * align;
                    entry.output_height =
                        ((camera.source_height * scale / 100) / align) * align;
                    entry.reason = reason;
                    {
                        std::lock_guard<std::mutex> guard(m_impl->auto_scale_mutex);
                        m_impl->auto_scales.push_back(entry);
                    }
                }
                vdec_config.output_scale_percent = scale;
                if (camera.adaptive_rate) {
                    // the decimate mode: the pictures are dropped AFTER the
                    // decoder, so the reference chain is never broken and
                    // the controller measures what the decoder really saw.
                    vdec_config.skip_decimate = true;
                }
                source = std::make_shared<vp_nodes::vp_mpp_vdec_node>(
                    "src_" + std::to_string(camera.channel),
                    camera.channel, camera.url, 1.0f, vdec_config);
#else
                // the software decoder: the pictures are decoded on the
                // host.  it is the build WITHOUT the media sdk of the
                // board (the option VPSDK_WITH_MPP is OFF), the one of
                // the tests and of the static analysis.
                vp_nodes::vp_software_src_config src_config;
                src_config.prefer_tcp = true;
                source = std::make_shared<vp_nodes::vp_software_src_node>(
                    "src_" + std::to_string(camera.channel),
                    camera.channel, camera.url, 1.0f, src_config);
#endif
            }
            m_impl->sources.push_back(source);
            m_impl->all_nodes.push_back(source);

            // the detectors of the camera: it may watch SEVERAL models.
            for (const auto& model : models_of_camera(camera)) {
                const auto found = detector_index.find(model);
                if (found == detector_index.end()) {
                    continue;
                }
                m_impl->detectors_of_channel[camera.channel].push_back(
                    m_impl->detectors[found->second]);
            }

            // ----------------------------------------------------------------
            // THE SEVERAL STREAMS OF THE CAMERA.
            // ----------------------------------------------------------------
            //
            // a camera may publish SEVERAL streams (CameraConfig::publish_paths):
            // the streams are the SAME picture, published under different
            // names.
            //
            // each stream after the FIRST one gets:
            //
            //   - its own CHANNEL (the identity of the STREAM), which is
            //     the channel of the camera plus the index of the stream,
            //   - its own BRANCH (vp_fanout_branch_node), which clones the
            //     meta of the camera and stamps the channel of the stream
            //     and the SOURCE camera (the identity of the SCENE) on it,
            //   - its own OSD and its own ENCODER.
            //
            // WHY THE BRANCH IS WHAT MAKES THE IDS WORK:
            //
            // the detector of the camera is SHARED by the streams (a
            // second decoder of the same stream would fight for the cma of
            // the board), and the detector publishes its results under the
            // channel of the frame it worked on.
            //
            // without the branch, the three streams would publish under
            // the SAME channel, the osd of the stream 1 would read the
            // results of the stream 0, and the boxes of a stream would land
            // on the picture of another one.
            //
            // the branch also stamps the SOURCE camera, and that is the key
            // of the group of the tracker: the streams of a camera SHARE
            // their tracker, and therefore their ids.  a count counts a
            // person ONCE and not once per stream.
            //
            // the first stream does NOT need a branch: its channel is the
            // channel of the camera, and the source camera is the channel
            // itself.
            std::vector<std::shared_ptr<vp_nodes::vp_fanout_branch_node>> branches_of_camera;
            for (size_t s = 1; s < publish_paths.size(); s++) {
                const int stream_channel = camera.channel + static_cast<int>(s);
                auto branch = std::make_shared<vp_nodes::vp_fanout_branch_node>(
                    "fanout_" + std::to_string(camera.channel) + "_" +
                        std::to_string(s),
                    stream_channel);
                m_impl->branches.push_back(branch);
                m_impl->all_nodes.push_back(branch);
                branches_of_camera.push_back(branch);
            }
            if (!branches_of_camera.empty()) {
                m_impl->branches_of_channel[camera.channel] = branches_of_camera;
            }

            // ----------------------------------------------------------------
            // the osd and the destination of EVERY stream.
            // ----------------------------------------------------------------
            //
            // the osd is created for the cameras that PUBLISH: the detections of
            // a camera that is not published can still be watched by the
            // application, but they do not need to be DRAWN anywhere, and an
            // osd node without a successor is a node that the check of the
            // pipeline rejects:
            //
            //   the pipeline is broken: pipe MUST ends with DES nodes! the
            //   node 'osd_0' has no next node.
            //
            // it was measured on the board with a pipeline that watches the
            // cameras without publishing them (the "archive" pipeline of the
            // orchestration example): the construction of the pipeline
            // failed.
            //
            // it is NOT created when the drawing is disabled: the picture of
            // the decoder then goes straight to the encoder.
            for (size_t s = 0; s < publish_paths.size(); s++) {
                const int stream_channel = (s == 0)
                    ? first_stream_channel
                    : camera.channel + static_cast<int>(s);
                std::shared_ptr<vp_nodes::vp_hw_osd_device_node> osd;
                if (config.osd.enabled) {
                    osd = std::make_shared<vp_nodes::vp_hw_osd_device_node>(
                        "osd_" + std::to_string(stream_channel),
                        config.osd.font_path,
                        to_osd_options(config.osd));
                    // the osd and the upload nodes SHARE the device: the pools
                    // of the dma buffers must be shared, otherwise every node
                    // would allocate its own buffers and the memory of the
                    // device would blow up.
                    if (m_impl->device != nullptr) {
                        osd->set_device(m_impl->device);
                    }
                    osd->osd_style().show_bbox = config.osd.show_bbox;
                    osd->osd_style().show_label = config.osd.show_label;
                    // ----------------------------------------------------------------
                    // THE ID OF THE TRACK.
                    // ----------------------------------------------------------------
                    //
                    // it is the part of the tracking that the BUSINESS needs:
                    // the id of the object, drawn in front of its label ("#42
                    // person 0.87").
                    //
                    // the ids of the SEVERAL STREAMS of a camera are the SAME
                    // (the tracker is keyed by the source camera), and the
                    // operator sees the same id in the three streams of a
                    // camera.
                    //
                    // it does NOT turn the tracking off: the ids are still
                    // computed and they are still reported in the Detection of
                    // the public api.  only the DRAWING of the id is affected.
                    osd->osd_style().show_track_id = config.osd.show_track_id;
                    osd->osd_style().bbox_thickness = config.osd.bbox_thickness;
                    osd->osd_style().label_font_size = config.osd.label_font_size;
                    osd->set_show_fps(config.osd.show_fps);
                    // ----------------------------------------------------------------
                    // THE TRAJECTORIES AND THE SUB TARGETS.
                    // ----------------------------------------------------------------
                    //
                    // they are the two things that the 2d engine of the device
                    // CANNOT draw: they need the whole picture (a line, or a box
                    // of a sub target, is not the border of a rectangle of the
                    // target).
                    //
                    // as soon as one of them is asked for, the osd node builds
                    // the FULL SCREEN rgba overlay of the host and lets the
                    // device blend it: 8MB of upload in the dma memory per
                    // frame, two full screen memsets and a full screen pixel
                    // loop on the cpu.  it is also the path that produces a
                    // SOLID GREEN picture when the pool of the device is under
                    // pressure.
                    //
                    // they are therefore OFF by default, and the deployment that
                    // wants them turns them on knowingly.
                    osd->osd_style().show_tracks = config.osd.show_tracks;
                    osd->osd_style().show_sub_targets = config.osd.show_sub_targets;
                    // ----------------------------------------------------------------
                    // THE FUSION OF THE RESULTS OF SEVERAL MODELS.
                    // ----------------------------------------------------------------
                    //
                    // a camera may watch SEVERAL models, and the osd draws the
                    // boxes of ALL of them: the targets of the slots are
                    // CONCATENATED, and they are drawn exactly like the targets
                    // of a single model.
                    //
                    // WHY THE READING SIDE AND NOT A NODE OF THE GRAPH:
                    //
                    // a node that would merge the results of the branches would
                    // have to receive the FRAMES of every branch and to rebuild
                    // the picture: the video would then run at the rate of the
                    // SLOWEST model, and the decoupling that keeps the video at
                    // the rate of the source would be lost.  the fusion is
                    // therefore done when the osd reads the slots.
                    //
                    // THE LIST OF THE MODELS TO DRAW:
                    //
                    // an EMPTY list means "the main model only" (the historical
                    // behaviour).  otherwise the list is EXPLICIT: the osd
                    // binds the slot of every model of the list that the camera
                    // watches.
                    {
                        const auto models = models_of_camera(camera);
                        // ----------------------------------------------------------------
                        // the SLOT OF A MODEL THAT HAS A CASCADE.
                        // ----------------------------------------------------------------
                        //
                        // it is the slot of the CASCADE, and not the slot of the
                        // detector: the cascade publishes the ENRICHED boxes
                        // (the boxes of the primary model with the verdicts of
                        // the second stage), and they are the SAME boxes.
                        //
                        // the slot of the detector is NOT bound as well: the osd
                        // would then draw every object TWICE.
                        //
                        // the price is a LATENCY: the boxes of the enriched
                        // result arrive one stage later than the boxes of the
                        // detector.  it is the price of the cascade, and it is
                        // the price of the second stage in every framework.
                        auto slot_of_model = [this](const std::string& model_id,
                                                    size_t detector_pos) {
                            const auto cascaded = m_impl->cascade_slots_of_primary.find(model_id);
                            if (cascaded != m_impl->cascade_slots_of_primary.end() &&
                                !cascaded->second.empty() && cascaded->second[0] != nullptr) {
                                return cascaded->second[0];
                            }
                            return m_impl->slots[detector_pos];
                        };

                        if (config.osd.draw_models.empty()) {
                            // the historical path: the slot of the main model.
                            const auto found = detector_index.find(camera.model_id);
                            if (found != detector_index.end()) {
                                osd->set_detection_slot(
                                    slot_of_model(camera.model_id, found->second));
                            }
                        }
                        else {
                            for (const auto& model : config.osd.draw_models) {
                                const auto found = detector_index.find(model);
                                if (found == detector_index.end()) {
                                    continue;
                                }
                                // the model must be watched by THIS camera: the
                                // osd of the camera 1 must not draw the boxes of
                                // a model that only the camera 2 watches.
                                if (std::find(models.begin(), models.end(), model) == models.end()) {
                                    continue;
                                }
                                osd->bind_detection_slot(model,
                                    slot_of_model(model, found->second));
                            }
                            // the fusion path: the legacy slot is NOT set, the
                            // bindings hold every model that is drawn.
                            //
                            // a model of the list that the camera does NOT
                            // watch is simply not drawn: the list is the
                            // EXPLICIT policy of the deployment, and a camera
                            // that does not watch a model cannot draw it.
                        }
                    }
                }

                if (osd != nullptr) {
                    m_impl->osds.push_back(osd);
                    m_impl->osd_of_channel[stream_channel] = osd;
                    m_impl->all_nodes.push_back(osd);
                }

                // ----------------------------------------------------------------
                // the destination of the stream.
                // ----------------------------------------------------------------
                //
                // it is one encoder per stream: the streams are independent
                // publications, and each of them has its own bitrate and
                // its own gop.
                //
                // the rtsp server is SHARED by the encoders that publish on
                // the SAME port (the registry of the servers of the
                // process), and the streams of a camera are published on
                // the same port by default.
                {
                    const int publish_port = camera.publish_port > 0 ? camera.publish_port : 9000;
#ifdef VP_WITH_MPP
                    vp_nodes::vp_mpp_venc_config venc_config;
                    venc_config.bitrate_kbps = camera.bitrate_kbps;
                    venc_config.gop_size = camera.gop_size;
                    auto des = std::make_shared<vp_nodes::vp_mpp_venc_node>(
                        "des_" + std::to_string(stream_channel),
                        stream_channel,
                        publish_paths[s],
                        publish_port,
                        venc_config);
#else
                    // the software encoder: it is the build WITHOUT the
                    // media sdk of the board (the option VPSDK_WITH_MPP is
                    // OFF), the one of the tests and of the static
                    // analysis.
                    vp_nodes::vp_software_des_config des_config;
                    des_config.bitrate_kbps = camera.bitrate_kbps;
                    des_config.gop_size = camera.gop_size;
                    auto des = std::make_shared<vp_nodes::vp_software_des_node>(
                        "des_" + std::to_string(stream_channel),
                        stream_channel,
                        publish_paths[s],
                        publish_port,
                        des_config);
#endif
                    m_impl->destinations.push_back(des);
                    m_impl->destination_of_channel[stream_channel] = des;
                    m_impl->all_nodes.push_back(des);
                }
            }
        }

        // -------------------------------------------------------------------
        // 5. the WIRING of the graph.
        // -------------------------------------------------------------------
        //
        // the detector is attached to the source of EVERY camera that
        // watches it: the node accepts several predecessors, and the frames
        // of the cameras are merged into the batch of the model.
        //
        // the node that FEEDS the osd is the upload node for the cameras
        // that are pushed by the application (the pictures are in the
        // memory of the host, they must be brought in the memory of the
        // device first), and the source itself for the others.
        for (size_t i = 0; i < config.cameras.size(); i++) {
            const auto& camera = config.cameras[i];
            const auto& source = m_impl->sources[i];

            // ----------------------------------------------------------------
            // THE FAN OUT OF THE STREAMS: the branch of the camera.
            // ----------------------------------------------------------------
            //
            // a camera that publishes SEVERAL streams has ONE branch per
            // extra stream, and the branch is fed by the source of the
            // camera:
            //
            //     src_cam --> branch_1 --> detector
            //              --> branch_2 --> detector
            //
            // the branch clones the meta and stamps the channel of the
            // stream on it, so that the boxes of a stream land on the
            // picture of THAT stream and on no other one.
            //
            // the DETECTOR is fed by the branches and not by the source:
            // the frames of the extra streams must be detected as well, and
            // they must be published under the channel of their stream.
            //
            // the source camera is stamped by the branch, and it is the KEY
            // of the group of the tracker: the streams of a camera SHARE
            // their tracker, and therefore their ids.
            {
                const auto branches_it = m_impl->branches_of_channel.find(camera.channel);
                if (branches_it != m_impl->branches_of_channel.end()) {
                    // THE DRAW ONCE PER CAMERA: the branch is fed by the OSD
                    // of the camera, and not by the source.
                    //
                    // the osd of the camera draws the boxes of the SOURCE
                    // channel - it must therefore see the picture BEFORE the
                    // branch stamps the channel of the stream on it - and the
                    // branches clone the picture that is ALREADY drawn. the
                    // osd of a branch is then a pass-through (see
                    // draw_once_per_camera in the osd).
                    //
                    // without the option, every branch draws its own copy of
                    // the picture, which is the copy that costs the memcpy.
                    std::shared_ptr<vp_nodes::vp_node> branch_input = source;
                    if (config.osd.enabled && config.osd.draw_once_per_camera) {
                        const auto camera_osd_it =
                            m_impl->osd_of_channel.find(camera.channel);
                        if (camera_osd_it != m_impl->osd_of_channel.end()) {
                            branch_input = camera_osd_it->second;
                        }
                    }
                    for (const auto& branch : branches_it->second) {
                        if (branch == nullptr) {
                            continue;
                        }
                        // the branch is fed by the source of the camera,
                        // or by its osd: the streams are the SAME picture,
                        // and they all need it.
                        branch->attach_to({branch_input});
                    }
                }
            }

            // ----------------------------------------------------------------
            // THE FAN OUT: the source feeds EVERY model that the camera
            // watches.
            // ----------------------------------------------------------------
            //
            // a camera that watches several models is attached to several
            // detectors: the frames of the source are pushed to each of
            // them, and each detector makes its own copy of the frames it
            // needs.
            //
            // WHY IT MATTERS:
            //
            // the alternative is SEVERAL PIPELINES that decode the same
            // stream: the cma of the board is the scarce resource (a 1080p
            // pool is 8MB), and the second decoder of a stream that is
            // already taken fights with the first one ("the stream was
            // dead", and the decoder is rebuilt every five seconds).
            //
            // with the fan out, the stream is decoded ONCE.
            //
            // WHY A SPLIT NODE AND NOT THE SOURCE ITSELF:
            //
            // the default distribution of a node pushes the SAME pointer of
            // the meta to all its subscribers: the two detectors would then
            // write their targets in the SAME vector of the SAME frame,
            // from two threads.  it is a data race, and the reallocation of
            // the vector crashes the pipeline.
            //
            // the split node with the deep copy gives EACH detector its own
            // frame: the PIXELS are still shared (the copy of the picture
            // is the expensive part, and it is not done twice), but the
            // list of the targets is the property of the branch.
            {
                const auto models = models_of_camera(camera);
                if (models.size() > 1) {
                    // the split is created only when the camera watches
                    // SEVERAL models: a camera that watches one model has
                    // nothing to split.
                    auto split = std::make_shared<vp_nodes::vp_split_node>(
                        "split_" + std::to_string(camera.channel),
                        false,   // not by channel index
                        true);   // with a deep copy: the branches are safe
                    m_impl->splits.push_back(split);
                    m_impl->all_nodes.push_back(split);
                    // the split is fed by the source.
                    split->attach_to({source});

                    for (const auto& model : models) {
                        const auto found = detector_index.find(model);
                        if (found == detector_index.end()) {
                            continue;
                        }
                        auto detector = m_impl->detectors[found->second];
                        detector->attach_to({split});

                        // THE EXTRA STREAMS OF THE CAMERA.
                        //
                        // a camera that watches several models and
                        // publishes several streams must have its extra
                        // streams detected as well: the split feeds the
                        // detectors with the camera channel, and the
                        // branches feed them with the channel of EACH
                        // stream (camera.channel + s).  the slot of the
                        // model then holds a result for every stream, and
                        // the osd of that stream can draw its own boxes.
                        const auto branches_it =
                            m_impl->branches_of_channel.find(camera.channel);
                        if (branches_it != m_impl->branches_of_channel.end()) {
                            for (const auto& branch : branches_it->second) {
                                if (branch != nullptr) {
                                    detector->attach_to({branch});
                                }
                            }
                        }
                    }
                }
                else {
                    for (const auto& model : models) {
                        const auto found = detector_index.find(model);
                        if (found == detector_index.end()) {
                            continue;
                        }
                        // the detector is attached to the SOURCE: the
                        // inference works on the picture of the host, and
                        // the copy it needs is made from the picture of the
                        // source.
                        m_impl->detectors[found->second]->attach_to({source});
                        // ----------------------------------------------------------------
                        // THE BRANCHES OF THE SEVERAL STREAMS.
                        // ----------------------------------------------------------------
                        //
                        // a camera that publishes SEVERAL streams must have
                        // its EXTRA streams detected as well, and the branch
                        // is what gives them the channel of their stream.
                        //
                        // the detector therefore takes SEVERAL
                        // predecessors: the source (the first stream) and
                        // the branches (the extra streams).  the node
                        // accepts several predecessors, and the frames of
                        // the streams are merged into the batch of the
                        // model.
                        //
                        // the SOURCE CAMERA is stamped by the branch, and it
                        // is the KEY of the group of the tracker: the
                        // streams of a camera SHARE their tracker, and
                        // therefore their ids.  a count counts a person
                        // ONCE and not once per stream.
                        const auto branches_it =
                            m_impl->branches_of_channel.find(camera.channel);
                        if (branches_it != m_impl->branches_of_channel.end()) {
                            for (const auto& branch : branches_it->second) {
                                if (branch == nullptr) {
                                    continue;
                                }
                                m_impl->detectors[found->second]->attach_to({branch});
                            }
                        }
                    }
                }
            }

            // the node that feeds the osd of the MAIN stream.
            std::shared_ptr<vp_nodes::vp_node> video_source = source;
            const auto upload_it = m_impl->uploads_by_channel.find(camera.channel);
            if (upload_it != m_impl->uploads_by_channel.end()) {
                video_source = upload_it->second;
                // the upload of the FIRST stream is fed by the source: each
                // extra stream has its OWN upload, fed by its branch (see
                // the loop of the extra streams below).
                video_source->attach_to({source});
            }

            // the osd is attached to the video source as well: the frame
            // path of the camera does NOT go through the detector (the
            // detection is asynchronous).
            //
            // when the drawing is disabled, there is no osd node: the
            // destination is attached to the source directly.
            std::shared_ptr<vp_nodes::vp_node> video_output = video_source;
            const auto osd_it = m_impl->osd_of_channel.find(camera.channel);
            if (osd_it != m_impl->osd_of_channel.end()) {
                osd_it->second->attach_to({video_source});
                video_output = osd_it->second;
            }

            // the destination is attached to the osd.
            const auto des_it = m_impl->destination_of_channel.find(camera.channel);
            if (des_it != m_impl->destination_of_channel.end()) {
                des_it->second->attach_to({video_output});
            }

            // ----------------------------------------------------------------
            // THE SEVERAL STREAMS OF THE CAMERA.
            // ----------------------------------------------------------------
            //
            // each extra stream has its OWN osd and its OWN encoder, and
            // they are fed by the BRANCH of the stream:
            //
            //     src_cam --> branch_s --> osd_s --> des_s
            //
            // the branch clones the meta and stamps the channel of the
            // stream on it, and the osd reads the results of THAT channel:
            // the boxes of a stream land on the picture of that stream, and
            // on no other one.
            //
            // the SOURCE CAMERA is stamped by the branch as well, and it is
            // the KEY of the group of the tracker: the streams of a camera
            // SHARE their tracker, and therefore their ids.
            {
                const auto branches_it =
                    m_impl->branches_of_channel.find(camera.channel);
                if (branches_it != m_impl->branches_of_channel.end()) {
                    for (size_t s = 0; s < branches_it->second.size(); s++) {
                        const auto& branch = branches_it->second[s];
                        if (branch == nullptr) {
                            continue;
                        }
                        // the channel of the stream is the one the branch
                        // stamps.
                        const int stream_channel = branch->branch_channel();

                        // the input of the osd of the stream: the branch,
                        // or the upload of THAT STREAM when the application
                        // pushes the pictures.
                        //
                        // there is ONE upload per stream, and it is fed by
                        // the BRANCH, not by the source: the branch stamps
                        // channel = camera.channel + s, and the upload
                        // carries that stamp to the osd and to the slot.
                        // a shared upload fed by the source would give
                        // every stream the results of the FIRST one.
                        std::shared_ptr<vp_nodes::vp_node> stream_input = branch;
                        const auto upload_it2 =
                            m_impl->uploads_by_channel.find(stream_channel);
                        if (upload_it2 != m_impl->uploads_by_channel.end()) {
                            stream_input = upload_it2->second;
                            stream_input->attach_to({branch});
                        }

                        const auto stream_osd_it =
                            m_impl->osd_of_channel.find(stream_channel);
                        std::shared_ptr<vp_nodes::vp_node> stream_output = stream_input;
                        if (stream_osd_it != m_impl->osd_of_channel.end()) {
                            stream_osd_it->second->attach_to({stream_input});
                            stream_output = stream_osd_it->second;
                        }

                        const auto stream_des_it =
                            m_impl->destination_of_channel.find(stream_channel);
                        if (stream_des_it != m_impl->destination_of_channel.end()) {
                            stream_des_it->second->attach_to({stream_output});
                        }
                    }
                }
            }
        }

        // -------------------------------------------------------------------
        // 6. the CHECK of the structure of the pipeline.
        // -------------------------------------------------------------------
        if (config.check_pipeline) {
            std::vector<std::shared_ptr<vp_nodes::vp_node>> roots;
            for (const auto& source : m_impl->sources) {
                roots.push_back(source);
            }
            try {
                vp_nodes::vp_node::check_pipeline(
                    roots, vp_nodes::vp_check_mode::LENIENT, m_impl->all_nodes);
            }
            catch (const std::exception& e) {
                throw configuration_error(std::string("the pipeline is broken: ") + e.what());
            }
        }
    }

    // ---------------------------------------------------------------------
    // the DESTRUCTOR.
    // ---------------------------------------------------------------------
    Pipeline::~Pipeline() {
        stop();
    }

    // ---------------------------------------------------------------------
    // THE RELEASE OF THE NODES (the defect F-32).
    // ---------------------------------------------------------------------
    //
    // it drops the shared pointers of the nodes of the pipeline, and the
    // destructors of the nodes do the real work: they stop their threads,
    // they give the dma buffers back to the device, and they GIVE THE USE
    // OF THE MODELS BACK (the release_user of the registry).
    //
    // WHY IT IS A METHOD OF ITS OWN:
    //
    // the stop() of a pipeline that was never started returns EARLY: there
    // is nothing to stop.  but the nodes of that pipeline still hold the
    // handles of the models, and those handles keep the sessions of the npu
    // alive.
    //
    // the early return used to skip the release of the nodes, and the
    // consequence was MEASURED on the board:
    //
    //   - the refcount of the model never came back to zero,
    //   - the session of the npu was therefore never shut down,
    //   - the QUIESCENCE of the session (the wait for the work that the
    //     provider of the npu has enqueued) was NEVER done,
    //   - and the session was destroyed by the vendor at the EXIT of the
    //     process, while the threads of the provider could still be
    //     EXECUTING a kernel into the memory of the npu:
    //
    //       Program terminated with signal SIGSEGV
    //       #0  mlir::speir::spekernel::ime2::spe_mmt4d_quantize<...>
    //           from libspacemit_ep.so.2.0.2
    //
    // the crash was INTERMITTENT (4 runs out of 10 died), and it happened
    // AFTER all the checks of the program had passed: it was the teardown
    // of the process that died.
    //
    // it is IDEMPOTENT: the lists are empty after the first call, and the
    // second call does nothing.
    // ---------------------------------------------------------------------
    void Pipeline::release_nodes() {
        // ----------------------------------------------------------------
        // THE WORKERS OF THE DETECTORS ARE STOPPED FIRST (the defect F-32).
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the worker of a detector holds a SHARED POINTER on the detector
        // itself (the keep_alive of vp_batch_infer_node::worker_loop): the
        // node cannot be destroyed while its worker is running.
        //
        // the worker is stopped by stop_worker(), and stop_worker() was
        // only called by the FULL stop(): a pipeline that was stopped
        // without ever running kept its worker alive, and therefore kept
        // its detector alive, and therefore kept the handle of the model
        // alive (the thing that keeps the session of the npu alive).
        //
        // the consequence was MEASURED on the board: the refcount of the
        // model never came back to zero, the session of the npu was never
        // shut down, its QUIESCENCE was never done, and the session was
        // destroyed by the vendor at the EXIT of the process while the
        // threads of the provider could still be executing a kernel into
        // the memory of the npu (SIGSEGV inside the vendor library).
        //
        // stop_worker() is IDEMPOTENT: the second call does nothing.
        for (auto& detector : m_impl->detectors) {
            if (detector == nullptr) {
                continue;
            }
            detector->stop_worker();
        }

        // ----------------------------------------------------------------
        // THE GRAPH IS DETACHED THEN.
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the list of the subscribers of a node holds a SHARED POINTER on
        // every node it pushes to.  the source of a camera therefore holds
        // the detector, and the detector holds the handle of the model (the
        // thing that keeps the session of the npu alive).
        //
        // the lists of the pipeline are cleared, but the source kept the
        // detector alive: the destructor of the detector was therefore
        // NEVER called for a pipeline that was stopped without ever
        // running (the walk of the graph is only done by the full stop()).
        //
        // the detachment is done on EVERY node, and not only on the
        // sources: the source of a PUSH camera (a camera whose pictures are
        // pushed by the application) is not in the list of the sources, and
        // it kept its subscribers (and therefore the detectors) alive.
        //
        // it is done HERE, and it is IDEMPOTENT: the second call finds nodes
        // that have no subscriber any more, and it does nothing.
        for (const auto& node : m_impl->all_nodes) {
            if (node == nullptr) {
                continue;
            }
            node->detach_recursively();
        }

        // the ORDER matters: the destinations first (they hold the buffers
        // of the pictures), then the osd, then the sources, then the
        // detectors (they hold the sessions of the npu).
        m_impl->destinations.clear();
        m_impl->destination_of_channel.clear();
        m_impl->osds.clear();
        m_impl->osd_of_channel.clear();
        m_impl->uploads.clear();
        m_impl->uploads_by_channel.clear();
        // the splits are released BEFORE the sources: a split holds the
        // frames of its branches.
        m_impl->splits.clear();
        // the branches are released too: they hold the frames of their
        // streams, and they are between the source and the osd.
        m_impl->branches.clear();
        m_impl->branches_of_channel.clear();
        m_impl->sources.clear();
        m_impl->push_sources.clear();
        m_impl->detectors.clear();
        m_impl->detectors_of_channel.clear();
        m_impl->cascades.clear();
        m_impl->models_of_cascades.clear();
        m_impl->on_demand_nodes.clear();
        m_impl->models_of_on_demand.clear();
        m_impl->core_gate.reset();
        m_impl->slots.clear();
        m_impl->models_of_slots.clear();
        m_impl->all_nodes.clear();
    }

    // ---------------------------------------------------------------------
    // START.
    // ---------------------------------------------------------------------
    void Pipeline::start() {
        if (m_impl->running.load()) {
            return;
        }

        // -------------------------------------------------------------------
        // A PIPELINE THAT WAS STOPPED CANNOT BE STARTED AGAIN.
        // -------------------------------------------------------------------
        //
        // WHY:
        //
        // stop() RELEASES everything that the pipeline was made of:
        //
        //   - the sources (the decoders of the board, the servers of rtsp),
        //   - the detectors (the sessions of the npu),
        //   - the destinations (the encoders of the board, the servers of
        //     rtsp),
        //   - the slots of the results.
        //
        // the pipeline is therefore a HUSK after a stop(): there is no
        // node left to start, and the watchers of the results still hold
        // the slots of the detectors that were destroyed.
        //
        // THE BEHAVIOUR WITHOUT THIS CHECK (it was measured on the board):
        //
        //   - the second start() returned NORMALLY: no error, no warning,
        //   - the pipeline reported "running",
        //   - it published NO result at all, for ever,
        //   - it published NO stream either,
        //   - the report was EMPTY (no model loaded, no session alive).
        //
        // in other words: the application believed it had a working
        // pipeline, and it had a SILENT one.  this is the worst kind of
        // failure for a deployment: it is not a crash, it is not an error,
        // it is the absence of everything.
        //
        // THE FIX:
        //
        // the second start() throws a vpsdk::Error that says what happened
        // and what the application must do (build a new pipeline).
        // -------------------------------------------------------------------
        {
            std::lock_guard<std::mutex> guard(m_impl->state_mutex);
            if (m_impl->state == Pipeline::Impl::vp_pipeline_state::STOPPED) {
                throw state_error(
                    "this pipeline was stopped and it cannot be started again: "
                    "the stop released the decoders, the encoders, the sessions "
                    "of the npu and the buffers of the device, and they are gone. "
                    "a stopped pipeline is a husk: it would report that it runs "
                    "and it would publish nothing at all. "
                    "build a NEW pipeline instead (a new vpsdk::Pipeline with "
                    "the configuration you want).");
            }
        }

        // -------------------------------------------------------------------
        // the hardware decoder is probed BEFORE the pipeline is started.
        // -------------------------------------------------------------------
        //
        // a machine that has no board cannot run the pipelines that use the
        // decoder, and it must say so instead of pretending to publish a
        // stream.
#ifdef VP_WITH_MPP
        bool needs_decoder = false;
        for (const auto& camera : m_impl->config.cameras) {
            if (!camera.url.empty()) {
                needs_decoder = true;
                break;
            }
        }
        if (needs_decoder && !vp_nodes::vp_mpp_vdec_node::hardware_decoder_available()) {
            throw hardware_error(
                "the hardware decoder of the board is not available on this machine: "
                "the sdk needs the media sdk of the board and the dma heap of the kernel. "
                "a pipeline whose cameras are pushed by the application does not need it.");
        }
#endif

        // -------------------------------------------------------------------
        // THE MODELS ARE VERIFIED BEFORE THE PIPELINE IS STARTED.
        // -------------------------------------------------------------------
        //
        // WHY:
        //
        // the creation of the session of a model is LAZY: it happens when
        // the model is first used, and not when the pipeline is built.  a
        // model whose path is wrong is therefore discovered when the first
        // picture arrives, and the application of the third party sees
        // NOTHING but a warning in the log.
        //
        // a pipeline that runs with a broken model is the WORST case: it
        // reports that it runs, it publishes a stream, and it publishes NO
        // detection at all, for ever.  the application believes that the
        // model is fine, and the deployment sees a camera that never sees
        // anything.
        //
        // the pipeline therefore REFUSES to start when a model is broken,
        // and the error says WHICH model and WHY.
        // -------------------------------------------------------------------
        //
        // THE SESSIONS ARE CREATED HERE, AND NOT BY THE FIRST FRAME.
        //
        // WHY: the check below reads the failure of the creation of a
        // session, and a session that was never created has no failure to
        // report -- it is EMPTY, and the check would pass for a model that
        // cannot be loaded at all.  the check used to be exactly that: a
        // check of a field that only the first batch of the worker could
        // fill, so it always passed, and the broken model was discovered
        // later, silently.
        //
        // IT IS SAFE TO DO IT NOW: the mask of the cores of a model depends
        // on the OTHER models, and this is the first moment where the whole
        // set of them is registered (the pipeline is built).  It is the
        // moment that vp_model_registry::seal() was written for.
        //
        // THE PRICE IS THE STARTUP TIME: the creation of a session takes
        // about 500 ms (the kernels are loaded in the npu), and it is paid
        // once per distinct model.  A pipeline that starts is a pipeline
        // that will run, and 500 ms once is cheaper than a camera that
        // silently detects nothing for ever.
        vp_nodes::vp_model_registry::instance().seal();
        {
            // ------------------------------------------------------------------
            // EVERY broken model is examined, and not only the first one.
            // ------------------------------------------------------------------
            //
            // the loop used to stop at the first failure, and a pipeline with
            // two broken models then reported one of them and threw -- or,
            // with the Skip policy, left the second one running with a dead
            // session, which is the silent camera that this whole block is
            // for.
            //
            // IT READS THE REGISTRY, AND NOT THE DETECTORS.
            //
            // the failure belongs to the HANDLE of the model, and some models
            // have no detector at all: a CASCADE eats the boxes of another
            // model, and an EPISODIC model (a vlm) runs only when it is
            // asked.  a loop over m_impl->detectors never saw them, so a
            // broken cascade or a broken vlm was accepted here and failed
            // silently on its first use -- the exact defect that this block
            // exists to prevent.  the registry knows every model.
            for (const auto& failure :
                 vp_nodes::vp_model_registry::instance().session_failures()) {
                const std::string& broken_model = failure.first;
                const std::string& reason = failure.second;
                // ------------------------------------------------------------------
                // THE APPLICATION DECIDES, exactly as it does at the build time.
                // ------------------------------------------------------------------
                //
                // the policy of the model is applied here too, and the two
                // paths must agree, otherwise the same broken file would be
                // fatal for one model and not for another.
                const OnUnavailable policy = m_impl->on_unavailable_of(broken_model);
                if (policy == OnUnavailable::FailFast) {
                    throw model_error(
                        "the model '" + broken_model + "' cannot be loaded: " + reason +
                        ". the pipeline is not started: it would run, and it would "
                        "publish NO detection at all.");
                }
                // ------------------------------------------------------------------
                // the model is LEFT OUT: its worker is stopped, and the reason is
                // kept.
                // ------------------------------------------------------------------
                //
                // WHY THE WORKER IS STOPPED: a detector whose session failed
                // still consumes the frames of its cameras (it pops them from
                // the queue, builds the batch, and fails in the inference): the
                // cameras would be decoded and thrown away by a model that
                // cannot see anything, and the other models of the same
                // pipeline would never get those frames.
                VP_WARN(vp_utils::string_format(
                    "[vpsdk] the model '%s' cannot be loaded: %s (the model is "
                    "SKIPPED, see ModelConfig::on_unavailable)",
                    broken_model.c_str(), reason.c_str()));
                // the node of the frame path, if this model has one: the
                // cascade and the episodic model are stopped by the teardown,
                // and a detector must stop taking frames NOW.
                for (const auto& detector : m_impl->detectors) {
                    if (detector != nullptr && detector->model_id() == broken_model) {
                        detector->stop_worker();
                        break;
                    }
                }
                SkippedModel skipped;
                skipped.model_id = broken_model;
                skipped.code = ErrorCode::ModelLoadFailed;
                skipped.reason = reason;
                skipped.text_decoder = false;
                m_impl->skipped_models.push_back(std::move(skipped));
            }
        }

        m_impl->started_at = std::chrono::steady_clock::now();
        {
            std::lock_guard<std::mutex> guard(m_impl->fps_mutex);
            m_impl->fps_window_begin = m_impl->started_at;
        }

        // the watcher of the slots.
        m_impl->watching.store(true);
        m_impl->watcher = std::thread([this]() {
            m_impl->watch_slots();
        });

        // the sources are started LAST: the threads of the other nodes must
        // be waiting when the first picture arrives.
        for (const auto& source : m_impl->sources) {
            auto src_node = std::dynamic_pointer_cast<vp_nodes::vp_src_node>(source);
            if (src_node != nullptr) {
                src_node->start();
            }
        }

        m_impl->running.store(true);

        // the state becomes RUNNING: the pipeline is alive, and it is the
        // only state from which a stop() is expected.
        {
            std::lock_guard<std::mutex> guard(m_impl->state_mutex);
            m_impl->state = Pipeline::Impl::vp_pipeline_state::RUNNING;
        }
    }

    // ---------------------------------------------------------------------
    // STOP.
    // ---------------------------------------------------------------------
    void Pipeline::stop() {
        if (!m_impl->running.load() && !m_impl->watching.load()) {
            // the pipeline was never started, or it was already stopped.
            //
            // the state is set to STOPPED in any case: a pipeline that was
            // built and never started is a husk too (its nodes exist, but
            // nothing was ever started in them), and a second start() must
            // be refused.
            {
                std::lock_guard<std::mutex> guard(m_impl->state_mutex);
                if (m_impl->state != Pipeline::Impl::vp_pipeline_state::STOPPED) {
                    m_impl->state = Pipeline::Impl::vp_pipeline_state::STOPPED;
                }
            }

            // ----------------------------------------------------------------
            // THE NODES ARE RELEASED ANYWAY (the defect F-32).
            // ----------------------------------------------------------------
            //
            // WHY:
            //
            // the nodes of the pipeline hold the HANDLES of the models, and
            // the handle of a model is what keeps the session of the npu
            // alive (see vp_model_registry).
            //
            // the early return above used to skip the release of the nodes:
            // the destructor of the detector (and therefore the
            // release_user() that gives the use of the model back) was
            // NEVER called for a pipeline that was stopped without ever
            // running.
            //
            // the consequence was MEASURED on the board: the refcount of
            // the model never came back to zero, the session of the npu was
            // therefore never shut down, the QUIESCENCE was never done,
            // and the session was destroyed by the vendor at the EXIT of the
            // process, while the threads of the provider of the npu could
            // still be EXECUTING a kernel into the memory of the npu:
            //
            //   Program terminated with signal SIGSEGV
            //   #0  mlir::speir::spekernel::ime2::spe_mmt4d_quantize<...>
            //       from libspacemit_ep.so.2.0.2
            //
            // the crash was INTERMITTENT (4 runs out of 10 died), and it
            // happened AFTER all the checks of the program had passed: it
            // was the teardown of the process that died.
            //
            // the release of the nodes is IDEMPOTENT: the second stop() of a
            // pipeline that was already stopped finds empty lists, and it
            // does nothing.
            release_nodes();

            return;
        }

        m_impl->running.store(false);

        // the watcher is stopped first: it must not publish a result while
        // the pipeline is being torn down.
        m_impl->watching.store(false);
        if (m_impl->watcher.joinable()) {
            m_impl->watcher.join();
        }

        // the sources are stopped first: no new picture enters the pipeline.
        //
        // the sources are DETACHED RECURSIVELY: the links between the nodes
        // are removed first, the queues are closed, the threads are woken
        // up and they exit, and the destruction that follows finds no live
        // link.  without it, a node can be destroyed while its successor is
        // still pushing to it, and the teardown of several pipelines at the
        // same time DEADLOCKS.
        for (const auto& source : m_impl->sources) {
            auto src_node = std::dynamic_pointer_cast<vp_nodes::vp_src_node>(source);
            if (src_node != nullptr) {
                src_node->stop();
            }
            source->detach_recursively();
        }

        // ----------------------------------------------------------------
        // THE DETECTORS ARE STOPPED, AND THEY ARE STOPPED TOGETHER (F-33).
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the worker of a detector can be INSIDE the session of the npu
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
        //   #0  mlir::speir::spekernel::ime2::spe_direct_conv2d_quantize_channel<...>
        //       from libspacemit_ep.so.2.0.2
        //   #10 vp_batch_infer_node::infer_batch(...)
        //   #11 vp_batch_infer_node::worker_loop()
        //
        // the ORDER is therefore:
        //
        //   1. the sources are detached: the frames stop flowing,
        //   2. stop_worker() on EVERY detector: the workers leave their
        //      loops and the sessions are not used any more,
        //   3. the destruction of the nodes: the sessions are released, and
        //      no inference is running any more.
        //
        // NO QUIESCENCE OF THE SESSION IS NEEDED HERE:
        //
        // the run of the onnxruntime on a device is NOT synchronous (the
        // provider of the npu enqueues the graph on its own threads), so
        // the kernel of the npu can still be executing when the session is
        // destroyed.  the wait that would be needed for that is done by
        // the DETECTOR ITSELF: stop_worker() waits for the worker to leave
        // its loop, and the worker only leaves its loop when it is OUTSIDE
        // the session.  the session is therefore destroyed when no kernel
        // of the npu runs for it any more.
        // ----------------------------------------------------------------
        for (auto& detector : m_impl->detectors) {
            if (detector == nullptr) {
                continue;
            }
            detector->stop_worker();
        }

        // ----------------------------------------------------------------
        // THE CASCADES AND THE EPISODIC MODELS ARE STOPPED TOO.
        // ----------------------------------------------------------------
        //
        // they are stopped BEFORE the detectors: they are CONSUMERS of the
        // results of the detectors, and a consumer that is still running
        // while the detector is destroyed would read a slot that no longer
        // exists.
        //
        // the gate is stopped as well: the threads that wait for it must
        // be woken up, whatever the state of the borrows (the defect F12).
        // ----------------------------------------------------------------
        for (auto& cascade : m_impl->cascades) {
            if (cascade != nullptr) {
                cascade->stop();
            }
        }
        for (auto& node : m_impl->on_demand_nodes) {
            if (node != nullptr) {
                node->stop();
            }
        }
        if (m_impl->core_gate != nullptr) {
            m_impl->core_gate->stop();
        }

        // the nodes are released: the shared pointers of the implementation
        // are dropped, and the destructors of the nodes stop their threads
        // and give the dma buffers back to the device.
        //
        // the ORDER matters: the destinations first (they hold the buffers
        // of the pictures), then the osd, then the sources, then the
        // detectors (they hold the sessions of the npu).
        release_nodes();

        // ----------------------------------------------------------------
        // THE SLOTS THAT THE WATCHERS READ ARE RELEASED TOO.
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // watched_slots and cascade_slots_of_primary hold SHARED POINTERS
        // to the slots of the detectors.  the slots are cleared just
        // above, but the two lists were NOT: they kept the slots alive,
        // and the watchers of the results (the thread of the watcher, and
        // the consumers of the cascades) would have read a slot that
        // belongs to a detector that no longer exists.
        //
        // it was NOT a crash (the shared pointer keeps the slot alive), but
        // it was a LEAK of the whole result state of the pipeline: the
        // slots, and the frames they hold, stayed in memory until the
        // pipeline itself was destroyed.
        //
        // it is also the reason why a second start() could not work: the
        // watcher would have published the results of the OLD detector
        // (which no longer infers anything), and never the new ones.
        // ----------------------------------------------------------------
        m_impl->watched_slots.clear();
        m_impl->cascade_slots_of_primary.clear();

        // the counters of the results are reset: a pipeline that is
        // stopped has published nothing, and the report of a stopped
        // pipeline must not claim that it detected a thousand objects.
        {
            std::lock_guard<std::mutex> guard(m_impl->mutex);
            m_impl->detections_by_channel.clear();
            m_impl->consumed_version.clear();
            m_impl->consumed_cascade_version.clear();
        }

        // ----------------------------------------------------------------
        // THE STANDARD ERROR IS RESTORED.
        // ----------------------------------------------------------------
        //
        // the traces of the media sdk were redirected to the file of the
        // log (see vp_mpp_runtime::redirect_vendor_traces).  the standard
        // error of the process is restored here, so that the application
        // that writes on it keeps working after the pipeline is gone.
        //
        // it is done LAST: the destruction of the nodes above produces the
        // traces of the vendor (the release of the channels), and they
        // must still land in the log file.
        // ----------------------------------------------------------------
#ifdef VP_WITH_MPP
        vp_nodes::vp_mpp_runtime::instance().restore_vendor_traces();
#endif

        // ----------------------------------------------------------------
        // THE STATE BECOMES STOPPED.
        // ----------------------------------------------------------------
        //
        // it is the LAST thing that stop() does: everything above
        // released the resources of the pipeline, and the pipeline is now
        // a husk.  a second start() will find this state and it will
        // refuse, with a message that says what to do.
        // ----------------------------------------------------------------
        {
            std::lock_guard<std::mutex> guard(m_impl->state_mutex);
            m_impl->state = Pipeline::Impl::vp_pipeline_state::STOPPED;
        }
    }

    bool Pipeline::running() const {
        // ----------------------------------------------------------------
        // THE TRUTH, AND NOT ONLY THE FLAG.
        // ----------------------------------------------------------------
        //
        // the flag "running" says that the pipeline was started and that
        // it was not stopped.  it does NOT say that the pipeline WORKS:
        // a pipeline whose sources died (a camera that was unplugged) is
        // still "running".
        //
        // what this function answers is the question that the application
        // really asks: "is my pipeline alive?".  the answer is the state
        // of the pipeline, and the state is the truth:
        //
        //   BUILT   -> it was never started: it is not running.
        //   RUNNING -> it is running.
        //   STOPPED -> it was stopped: it is NOT running, and it will
        //              never run again.
        //
        // before the fix, this function returned the flag only, and a
        // pipeline that had been stopped and started again reported that
        // it was running while it published NOTHING.
        // ----------------------------------------------------------------
        std::lock_guard<std::mutex> guard(m_impl->state_mutex);
        return m_impl->state == Pipeline::Impl::vp_pipeline_state::RUNNING;
    }

    // ---------------------------------------------------------------------
    // PUSH a picture.
    // ---------------------------------------------------------------------
    bool Pipeline::push_frame(int channel, const ImageView& image) {
        if (!image.valid()) {
            return false;
        }
        const auto found = m_impl->push_sources.find(channel);
        if (found == m_impl->push_sources.end()) {
            // the camera is not a push camera: it is fed by the decoder of
            // the pipeline, and pushing a picture into it would fight the
            // decoder.
            return false;
        }
        if (!m_impl->running.load()) {
            return false;
        }

        // the picture is wrapped in a cv::Mat that does NOT own the memory:
        // the copy is made once, when the frame enters the pipeline.
        cv::Mat view(image.height, image.width, CV_8UC3,
                     const_cast<void*>(static_cast<const void*>(image.data)),
                     image.effective_stride());
        std::vector<cv::Mat> frames {view};
        // the timestamp of the picture travels with the frame: the results
        // of the detections are stamped with it, and the application can
        // compute the age of every result it receives.
        //
        // a pts_us of 0 (or a negative one) means "the sdk stamps the
        // frame itself": the node then uses the steady clock.
        const uint64_t stamp = (image.pts_us > 0)
            ? static_cast<uint64_t>(image.pts_us)
            : 0ULL;
        return found->second->push_frames(std::move(frames), stamp);
    }

    // ---------------------------------------------------------------------
    // the URL of a stream.
    // ---------------------------------------------------------------------
    std::string Pipeline::stream_url(int channel) const {
        const auto found = m_impl->destination_of_channel.find(channel);
        if (found == m_impl->destination_of_channel.end()) {
            return "";
        }
        const auto& des = found->second;
        if (!des->is_stream_mounted()) {
            // the url of a stream that is not mounted does not serve
            // anything: it is worse than no url at all.
            return "";
        }
        return des->stream_url();
    }

    // ---------------------------------------------------------------------
    // the status of a camera.
    // ---------------------------------------------------------------------
    CameraStatus Pipeline::camera_status(int channel) const {
        CameraStatus status;
        status.channel = channel;

        bool found_camera = false;
        size_t camera_index = 0;
        for (size_t i = 0; i < m_impl->config.cameras.size(); i++) {
            if (m_impl->config.cameras[i].channel == channel) {
                found_camera = true;
                camera_index = i;
                break;
            }
        }
        if (!found_camera) {
            throw argument_error("the channel " + std::to_string(channel) + " is unknown");
        }

        // the decoder.
        {
#ifdef VP_WITH_MPP
            auto vdec = std::dynamic_pointer_cast<vp_nodes::vp_mpp_vdec_node>(
                m_impl->sources[camera_index]);
#else
            auto vdec = std::dynamic_pointer_cast<vp_nodes::vp_software_src_node>(
                m_impl->sources[camera_index]);
#endif
            if (vdec != nullptr) {
                const auto stat = vdec->stat();
                status.decoded_frames = stat.published_frames;
                status.decoder_errors = stat.decoder_errors;
                status.reconnections = stat.reconnections;
                status.camera_silent = stat.camera_silent;
                status.adaptive_fps = stat.adaptive_fps;
                status.adaptive_lowers = stat.adaptive_lowers;
                status.adaptive_raises = stat.adaptive_raises;
                status.dropped_frames = stat.decoder_backpressure + stat.decoder_drops;
                // the health of the chain of the references.
                //
                // the three counters are the diagnostic of the three
                // failures of a stream, from the cheapest to the most
                // expensive:
                //
                //   broken_reference_drops  : the packets are lost on the
                //                              network (or the client is
                //                              too slow to drain its
                //                              socket),
                //   key_frame_resyncs        : the stream restarted on a key
                //                              frame (cheap, the pictures
                //                              are correct),
                //   rebuilds                 : the decoder was rebuilt
                //                              (expensive, the CMA was
                //                              under pressure).
                status.broken_reference_drops = stat.broken_reference_drops;
                status.decoder_key_frame_resyncs = stat.decoder_key_frame_resyncs;
                status.decoder_rebuilds = stat.decoder_rebuilds;
                // the coupling between the source and the consumer.
                status.rtsp_queue_depth = stat.rtsp_queue_depth;
                status.rtsp_queue_drops = stat.rtsp_queue_drops;
            }
        }

        // the detections.
        {
            std::lock_guard<std::mutex> guard(m_impl->mutex);
            const auto found = m_impl->detections_by_channel.find(channel);
            if (found != m_impl->detections_by_channel.end()) {
                status.detections = found->second;
            }
        }

        // ----------------------------------------------------------------
        // THE TRACKING: the ids of the objects.
        // ----------------------------------------------------------------
        //
        // they are the counters of the trackers of the MODELS that this
        // camera watches.
        //
        // WHY THE MODELS AND NOT THE CAMERA:
        //
        // the tracker lives in the DETECTOR (the tracker is keyed by the
        // source camera, and the detector is the one that owns it), and a
        // camera that watches SEVERAL models has one tracker per model.
        // the counters of the camera are therefore the sum of the counters
        // of its models.
        {
            const auto found = m_impl->detectors_of_channel.find(channel);
            if (found != m_impl->detectors_of_channel.end()) {
                for (const auto& detector : found->second) {
                    if (detector == nullptr) {
                        continue;
                    }
                    const auto counters = detector->track_counters();
                    status.track_matched += static_cast<uint64_t>(counters.matched);
                    status.track_created += static_cast<uint64_t>(counters.created);
                    status.track_refused += static_cast<uint64_t>(counters.refused);
                    status.track_expired += static_cast<uint64_t>(counters.expired);
                    status.track_recovered += static_cast<uint64_t>(counters.recovered);
                    status.track_duplicated += static_cast<uint64_t>(counters.duplicated);
                    status.track_duplicate_frames +=
                        static_cast<uint64_t>(counters.duplicate_frame);
                    status.track_stage2 += static_cast<uint64_t>(counters.stage2);
                    // the diagnostic of the refusals: the two ious together
                    // say whether the fix is the threshold or the prediction.
                    status.track_best_refused_iou =
                        std::max(status.track_best_refused_iou, counters.best_refused_iou);
                    status.track_best_refused_last_iou =
                        std::max(status.track_best_refused_last_iou,
                                 counters.best_refused_last_iou);
                    // the interval between two detections: the scale of the
                    // tracker (its age counts frames, its prediction moves
                    // with the time).
                    if (counters.dt_ms_count > 0) {
                        status.track_interval_ms =
                            static_cast<double>(counters.dt_ms_total) /
                            static_cast<double>(counters.dt_ms_count);
                    }
                    status.track_interval_max_ms =
                        std::max(status.track_interval_max_ms,
                                 static_cast<double>(counters.dt_ms_max));
                    for (int b = 0; b < 5; b++) {
                        status.track_interval_hist[b] +=
                            static_cast<uint64_t>(counters.dt_hist[b]);
                    }
                    // the number of the DISTINCT objects that were seen:
                    // it is the number of the ids that were ever given, and
                    // it is the raw material of a count.
                    status.tracked_objects +=
                        static_cast<uint64_t>(detector->tracked_objects());
                }
            }
        }

        // the published stream.
        const auto des_it = m_impl->destination_of_channel.find(channel);
        if (des_it != m_impl->destination_of_channel.end()) {
            const auto& des = des_it->second;
            status.stream_clients = des->client_count();
            status.stream_mounted = des->is_stream_mounted();
            status.fps = des->output_fps();
            status.latency_ms = des->output_latency_ms();
        }

        return status;
    }

    std::vector<CameraStatus> Pipeline::camera_statuses() const {
        std::vector<CameraStatus> result;
        result.reserve(m_impl->config.cameras.size());
        for (const auto& camera : m_impl->config.cameras) {
            result.push_back(camera_status(camera.channel));
        }
        return result;
    }

    // ---------------------------------------------------------------------
    // the statistics of the pipeline.
    // ---------------------------------------------------------------------
    PipelineStats Pipeline::stats() const {
        PipelineStats stats;
        stats.camera_count = static_cast<int>(m_impl->config.cameras.size());
        stats.model_count = static_cast<int>(m_impl->config.models.size());

        // the counters of the detection: they are the ones of the models.
        int64_t inferences = 0;
        int64_t dropped = 0;
        double fill_rate = 0.0;
        int models_with_rate = 0;
        for (const auto& detector : m_impl->detectors) {
            if (detector == nullptr) {
                continue;
            }
            inferences += detector->inferred_frames();
            dropped += detector->dropped_frames();
            fill_rate += detector->fill_rate();
            models_with_rate++;
        }
        stats.inferences = static_cast<uint64_t>(inferences);
        stats.dropped = static_cast<uint64_t>(dropped);
        stats.batch_fill_rate = (models_with_rate > 0)
            ? fill_rate / models_with_rate : 0.0;

        // ----------------------------------------------------------------
        // THE PHASES OF THE CYCLE: they are averaged over the models.
        // ----------------------------------------------------------------
        //
        // the infer stage is the LAST inference and the other stages are
        // the averages, so the sum of the fields is an APPROXIMATION of the
        // cycle: it is exact enough to tell which stage dominates, which is
        // what the fields are for.
        {
            double cycle = 0.0, merge = 0.0, blob = 0.0, infer = 0.0, decode = 0.0;
            double peak_infer = 0.0;
            int counted = 0;
            for (const auto& detector : m_impl->detectors) {
                if (detector == nullptr) {
                    continue;
                }
                int64_t c = 0, m = 0, b = 0, i = 0, d = 0, batches = 0, peak = 0;
                detector->phase_timings(c, m, b, i, d, batches, peak);
                if (batches <= 0) {
                    continue;
                }
                // the totals are divided by the number of the batches: the
                // phase accessors hold the SUM over the batches, and the
                // mean of a batch is what can be compared with the latency.
                cycle += static_cast<double>(c) / batches;
                merge += static_cast<double>(m) / batches;
                blob += static_cast<double>(b) / batches;
                infer += static_cast<double>(i);
                peak_infer += static_cast<double>(peak);
                decode += static_cast<double>(d) / batches;
                counted++;
            }
            if (counted > 0) {
                stats.cycle_us = cycle / counted;
                stats.merge_us = merge / counted;
                stats.blob_us = blob / counted;
                stats.infer_us = infer / counted;
                stats.peak_infer_us = peak_infer / counted;
                stats.decode_us = decode / counted;
            }
        }

        // ----------------------------------------------------------------
        // THE TRACKING: the ids of the objects.
        // ----------------------------------------------------------------
        //
        // they are the counters of ALL the trackers of the pipeline.
        //
        // EACH DETECTOR HAS ITS OWN POOL of trackers (the pool is created
        // by the detector, and it is NOT shared with the other detectors),
        // so the counters of the detectors are ADDITIVE: the ids of two
        // models never collide, and the objects of two models are two
        // different populations.
        //
        // it is the id of the MODEL that tells the two populations apart,
        // and it is reported in the FrameResult of the public api
        // (FrameResult::model_id).
        {
            for (const auto& detector : m_impl->detectors) {
                if (detector == nullptr) {
                    continue;
                }
                const auto counters = detector->track_counters();
                stats.track_matched += static_cast<uint64_t>(counters.matched);
                stats.track_created += static_cast<uint64_t>(counters.created);
                stats.track_refused += static_cast<uint64_t>(counters.refused);
                stats.track_expired += static_cast<uint64_t>(counters.expired);
                stats.track_recovered += static_cast<uint64_t>(counters.recovered);
                stats.track_duplicated += static_cast<uint64_t>(counters.duplicated);
                stats.track_duplicate_frames +=
                    static_cast<uint64_t>(counters.duplicate_frame);
                stats.track_stage2 += static_cast<uint64_t>(counters.stage2);
                stats.tracked_objects +=
                    static_cast<uint64_t>(detector->tracked_objects());
            }
        }

        // the frame rate of the pipeline: it is measured on the results that
        // were published, over a window of half a second.
        {
            std::lock_guard<std::mutex> guard(m_impl->fps_mutex);
            const auto now = std::chrono::steady_clock::now();
            const double elapsed = std::chrono::duration_cast<std::chrono::microseconds>(
                now - m_impl->fps_window_begin).count() / 1000000.0;
            if (elapsed > 0.5) {
                stats.fps = static_cast<double>(m_impl->published_results.load()) / elapsed;
                m_impl->published_results.store(0);
                m_impl->fps_window_begin = now;
            }
        }

        // the latency of the detection.
        const uint64_t count = m_impl->latency_count.load();
        if (count > 0) {
            stats.detection_latency_ms = static_cast<double>(
                m_impl->latency_sum_us.load()) / static_cast<double>(count) / 1000.0;
        }

        // -----------------------------------------------------------------
        // the cost of the OSD: it is summed over the streams, because the
        // integrator sees ONE number for the pipeline.
        // -----------------------------------------------------------------
        //
        // the counters of a node are atomic and they only grow, so the sum
        // is taken without a lock: a value that is read in the middle of a
        // blit is off by one blit at most, and the point of the field is
        // the ORDER of magnitude, not the last digit.
        for (const auto& osd : m_impl->osds) {
            if (osd == nullptr) {
                continue;
            }
            stats.osd_label_blit_cpu_us += osd->zero_copy_label_blit_cpu_us();
            stats.osd_label_blit_calls += osd->zero_copy_label_blits();
        }

        return stats;
    }

    // ---------------------------------------------------------------------
    // the status of the triggers.
    // ---------------------------------------------------------------------
    std::vector<TriggerStatus> Pipeline::trigger_statuses() const {
        std::vector<TriggerStatus> result;
        result.reserve(m_impl->triggers.size());

        std::lock_guard<std::mutex> guard(m_impl->mutex);
        for (const auto& trigger : m_impl->triggers) {
            TriggerStatus status;
            status.id = trigger.config.id;
            const auto found = m_impl->trigger_fires.find(trigger.config.id);
            status.fires = (found != m_impl->trigger_fires.end()) ? found->second : 0;
            status.last_channel = trigger.last_channel;
            status.last_fire_us = trigger.last_fire_us;
            result.push_back(std::move(status));
        }
        return result;
    }

    // ---------------------------------------------------------------------
    // ASK AN EPISODIC MODEL TO RUN.
    // ---------------------------------------------------------------------
    //
    // it starts a run of a model whose ModelConfig::on_demand is true.
    // the model takes the cores of the npu EXCLUSIVELY while it runs, and
    // the detectors that run continuously stop submitting during that
    // time.
    //
    // IT DOES NOT BLOCK: the request is queued, and the run happens in the
    // worker of the model.
    //
    // it returns false when the request was refused (the model is unknown,
    // it is not episodic, the queue of the node is full, ...).
    // ---------------------------------------------------------------------
    bool Pipeline::run_on_demand_model(const std::string& model_id) {
        // the model must exist and it must be episodic.
        bool episodic = false;
        for (const auto& model : m_impl->config.models) {
            if (model.id == model_id) {
                episodic = model.on_demand;
                break;
            }
        }
        for (const auto& skipped : m_impl->skipped_models) {
            if (skipped.model_id == model_id) {
                VP_WARN(vp_utils::string_format(
                    "[vpsdk] the run of the model '%s' was asked, but the model "
                    "was SKIPPED when the pipeline was built: %s",
                    model_id.c_str(), skipped.reason.c_str()));
                return false;
            }
        }
        if (!episodic) {
            VP_WARN(vp_utils::string_format(
                "[vpsdk] the run of the model '%s' was asked, but the model is "
                "not episodic (its on_demand is false)", model_id.c_str()));
            return false;
        }

        // the channel of the run: the first camera of the pipeline, unless
        // the model watches a specific one.
        int channel = -1;
        for (const auto& camera : m_impl->config.cameras) {
            const auto models = models_of_camera(camera);
            if (std::find(models.begin(), models.end(), model_id) != models.end()) {
                channel = camera.channel;
                break;
            }
        }
        if (channel < 0 && !m_impl->config.cameras.empty()) {
            channel = m_impl->config.cameras.front().channel;
        }

        return m_impl->start_on_demand_run(model_id, channel, -1, 0);
    }

    // ---------------------------------------------------------------------
    // the run of an episodic model on EXPLICIT inputs.
    // ---------------------------------------------------------------------
    //
    // it is the generalisation of the run above: the application gives the
    // inputs (the ids and the mask of a text tower), and the picture of the
    // detector is not used.
    //
    // it validates the inputs BEFORE queueing: an invalid tensor is a
    // mistake of the application, and it is reported at once (the queue
    // would accept it and the run would fail later, with no way to tell
    // which input was wrong).
    // ---------------------------------------------------------------------
    bool Pipeline::run_on_demand_model(const std::string& model_id,
                                       const std::vector<TensorInput>& inputs) {
        if (inputs.empty()) {
            throw argument_error("the inputs of the run are empty");
        }
        for (const auto& input : inputs) {
            if (!input.valid()) {
                throw argument_error(
                    "the input '" + input.name + "' is not valid: the values "
                    "must be the product of the shape, and the name must not be empty");
            }
        }

        // the model must exist and it must be episodic.
        bool episodic = false;
        for (const auto& model : m_impl->config.models) {
            if (model.id == model_id) {
                episodic = model.on_demand;
                break;
            }
        }
        // a model that was LEFT OUT is not runnable, whatever its
        // configuration says: the answer is the same as the one above.
        for (const auto& skipped : m_impl->skipped_models) {
            if (skipped.model_id == model_id) {
                VP_WARN(vp_utils::string_format(
                    "[vpsdk] the run of the model '%s' was asked, but the model "
                    "was SKIPPED when the pipeline was built: %s",
                    model_id.c_str(), skipped.reason.c_str()));
                return false;
            }
        }
        if (!episodic) {
            VP_WARN(vp_utils::string_format(
                "[vpsdk] the run of the model '%s' was asked, but the model is "
                "not episodic (its on_demand is false)", model_id.c_str()));
            return false;
        }

        // the translation to the internal twin: the id tensors are converted
        // here, once, and not in the worker thread of the model.
        std::vector<vp_nodes::vp_on_demand_named_input> named;
        named.reserve(inputs.size());
        for (const auto& input : inputs) {
            vp_nodes::vp_on_demand_named_input one;
            one.name = input.name;
            one.shape = input.shape;
            if (input.type == TensorInput::ElementType::Float32) {
                one.values = input.values;
            }
            else {
                one.is_int64 = true;
                one.int_values.reserve(input.values.size());
                for (const float value : input.values) {
                    one.int_values.push_back(static_cast<int64_t>(value));
                }
            }
            named.push_back(std::move(one));
        }

        return m_impl->start_on_demand_run(model_id, -1, -1, 0, named);
    }

    // ---------------------------------------------------------------------
    // true when an episodic model is waiting for a run.
    // ---------------------------------------------------------------------
    bool Pipeline::on_demand_pending(const std::string& model_id) const {
        for (size_t i = 0; i < m_impl->on_demand_nodes.size(); i++) {
            if (i < m_impl->models_of_on_demand.size() &&
                m_impl->models_of_on_demand[i] == model_id) {
                return m_impl->on_demand_nodes[i]->pending();
            }
        }
        return false;
    }

    // ---------------------------------------------------------------------
    // the report of the pipeline.
    // ---------------------------------------------------------------------
    std::string Pipeline::report() const {
        std::ostringstream out;
        out << "################ vpsdk report ################\n";
        out << " the version of the sdk: " << vpsdk::version() << "\n";
        out << " the cameras: " << m_impl->config.cameras.size() << "\n";
        out << " the models: " << m_impl->config.models.size() << "\n";

        // -------------------------------------------------------------------
        // the SCALE of the decoders that asked for AUTOMATIC.
        // -------------------------------------------------------------------
        //
        // a scale that was chosen by the pipeline is a decision the
        // operator must be able to see and to argue with: it changes the
        // resolution of the published video, and the only trace of it used
        // to be one Info line of the decoder, per channel, lost in the
        // boot log.
        if (!m_impl->auto_scales.empty()) {
            out << "\n=== the automatic scale of the decoders ===\n";
            std::lock_guard<std::mutex> guard(m_impl->auto_scale_mutex);
            for (const auto& entry : m_impl->auto_scales) {
                out << "  camera " << entry.channel
                    << "  " << entry.source_width << "x" << entry.source_height
                    << " @ " << entry.source_fps << "fps"
                    << " --> scale " << entry.scale << "%"
                    << " (" << entry.output_width << "x" << entry.output_height << ")"
                    << "  because " << entry.reason << "\n";
            }
        }

        out << "\n" << vp_nodes::vp_ep_scheduler::instance().report() << "\n";
        out << "\n" << vp_nodes::vp_model_registry::instance().report() << "\n";

        for (const auto& detector : m_impl->detectors) {
            if (detector != nullptr) {
                out << "\n" << detector->report() << "\n";
            }
        }

        // -------------------------------------------------------------------
        // the CASCADES: the secondary models.
        // -------------------------------------------------------------------
        if (!m_impl->cascades.empty()) {
            out << "\n=== the cascades ===\n";
            for (const auto& cascade : m_impl->cascades) {
                if (cascade != nullptr) {
                    out << "\n" << cascade->report() << "\n";
                }
            }
        }

        // -------------------------------------------------------------------
        // the EPISODIC MODELS: the models that run on demand.
        // -------------------------------------------------------------------
        if (!m_impl->on_demand_nodes.empty()) {
            out << "\n=== the episodic models ===\n";
            for (const auto& node : m_impl->on_demand_nodes) {
                if (node != nullptr) {
                    out << "\n" << node->report() << "\n";
                }
            }
            // the GATE of the cores: it is the price of the borrows.
            if (m_impl->core_gate != nullptr) {
                out << "\n" << m_impl->core_gate->report() << "\n";
            }
        }

        // -------------------------------------------------------------------
        // the TRIGGERS: their number of firings.
        // -------------------------------------------------------------------
        //
        // it is the answer to the question of the operator: "did the alarm
        // fire?  how many times?".
        if (!m_impl->triggers.empty()) {
            out << "\n=== the triggers ===\n";
            std::lock_guard<std::mutex> guard(m_impl->mutex);
            for (const auto& trigger : m_impl->triggers) {
                const auto found = m_impl->trigger_fires.find(trigger.config.id);
                const uint64_t fires = (found != m_impl->trigger_fires.end())
                    ? found->second : 0;
                out << "  " << trigger.config.id
                    << "  fires=" << fires;
                if (!trigger.config.channels.empty()) {
                    out << "  cameras=";
                    for (size_t i = 0; i < trigger.config.channels.size(); i++) {
                        if (i > 0) {
                            out << ",";
                        }
                        out << trigger.config.channels[i];
                    }
                }
                else {
                    out << "  cameras=ALL";
                }
                if (!trigger.config.label.empty()) {
                    out << "  label=" << trigger.config.label;
                }
                if (!trigger.config.model_ids.empty()) {
                    out << "  models=";
                    for (size_t i = 0; i < trigger.config.model_ids.size(); i++) {
                        if (i > 0) {
                            out << ",";
                        }
                        out << trigger.config.model_ids[i];
                    }
                }
                else {
                    out << "  models=ALL";
                }
                out << "  min_score=" << trigger.config.min_score
                    << "  min_detections=" << trigger.config.min_detections
                    << "  debounce=" << trigger.config.debounce_ms << "ms\n";
            }
        }

        // -------------------------------------------------------------------
        // the ON DEMAND TRIGGERS: their number of firings.
        // -------------------------------------------------------------------
        if (!m_impl->on_demand_triggers.empty()) {
            out << "\n=== the on demand triggers ===\n";
            std::lock_guard<std::mutex> guard(m_impl->mutex);
            for (const auto& trigger : m_impl->on_demand_triggers) {
                const auto found = m_impl->on_demand_trigger_fires.find(trigger.config.id);
                const uint64_t fires = (found != m_impl->on_demand_trigger_fires.end())
                    ? found->second : 0;
                const auto refused_found =
                    m_impl->on_demand_trigger_refused.find(trigger.config.id);
                const uint64_t refused = (refused_found != m_impl->on_demand_trigger_refused.end())
                    ? refused_found->second : 0;
                out << "  " << trigger.config.id
                    << "  model=" << trigger.config.model_id
                    << "  watches=" << (trigger.config.watched_model_id.empty()
                                        ? "ALL" : trigger.config.watched_model_id)
                    << "  fires=" << fires
                    << "  refused=" << refused
                    << "  min_score=" << trigger.config.min_score
                    << "  min_detections=" << trigger.config.min_detections
                    << "  debounce=" << trigger.config.debounce_ms << "ms\n";
            }
        }

        // -------------------------------------------------------------------
        // THE TRACKING: the ids of the objects.
        // -------------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // the ids are the part of the detection that the BUSINESS needs:
        // a count of the objects is a count of the ids, and the ids are
        // only worth something when they are STABLE.
        //
        // the report tells the operator whether they are stable, and it
        // says WHY when they are not:
        //
        //   refused  : the associations were refused (the iou was below the
        //              threshold): the fix is in the association.
        //   expired  : the trackers were too old: the fix is in the age.
        //   duplicated: the new trackers were born next to a live one (the
        //              split): the ids flip between them.
        //   recovered: the ids came back after a miss (the flapping).
        //
        // the ratio of matched over detections is the health of the
        // association: a ratio that is close to 1 means that the ids are
        // stable.
        {
            const auto tracking_stats = stats();
            const bool tracking_on =
                tracking_stats.track_matched > 0 ||
                tracking_stats.track_created > 0 ||
                tracking_stats.track_refused > 0 ||
                tracking_stats.track_expired > 0;
            if (tracking_on) {
                out << "\n=== the tracking of the objects ===\n";
                const uint64_t detections =
                    tracking_stats.track_matched + tracking_stats.track_created;
                out << "  the objects: " << tracking_stats.tracked_objects
                    << " (the ids that were ever given)\n";
                out << "  the detections: " << detections
                    << " | matched: " << tracking_stats.track_matched
                    << " | created: " << tracking_stats.track_created << "\n";
                out << "  the churn: refused: " << tracking_stats.track_refused
                    << " | expired: " << tracking_stats.track_expired
                    << " | duplicated: " << tracking_stats.track_duplicated
                    << " | recovered: " << tracking_stats.track_recovered << "\n";
                out << "  the fan-out: the twins: "
                    << tracking_stats.track_duplicate_frames
                    << " | the repairs of the second stage: "
                    << tracking_stats.track_stage2 << "\n";
                if (detections > 0) {
                    const double ratio =
                        static_cast<double>(tracking_stats.track_matched) /
                        static_cast<double>(detections);
                    out << "  the stability of the ids: " << (ratio * 100.0)
                        << "% of the detections kept their id\n";
                }
            }
        }

        // -------------------------------------------------------------------
        // THE DRAWING OF THE BOXES (the osd of the device).
        // -------------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // the osd of the device has THREE ways of drawing the boxes, and they
        // are NOT equivalent: they differ by the memory traffic, by the cpu
        // and by the risk of a green frame (the rgba overlay path asks the
        // 2d engine of the device to blend a full screen picture, and it
        // produces a SOLID GREEN frame when the pool of the device is under
        // pressure).
        //
        // the report tells the operator WHICH path is really taken: the
        // counters of the paths that are not taken must stay at zero, and
        // the counter of the path that IS taken tells its cost.
        if (!m_impl->osds.empty()) {
            out << "\n=== the drawing of the boxes ===\n";
            for (const auto& osd : m_impl->osds) {
                if (osd == nullptr) {
                    continue;
                }
                out << "  the frames: " << osd->processed_frames()
                    << " | in place: " << osd->inplace_draw_frames()
                    << " (" << osd->inplace_draw_us() / 1000 << "ms)"
                    << " | zero copy: " << osd->zero_copy_frames()
                    << " | overlay: " << osd->overlay_frames()
                    << " | hardware boxes: " << osd->hardware_box_frames()
                    << "\n";
                out << "  the labels: " << osd->label_frames()
                    << " (" << osd->label_us() / 1000 << "ms)"
                    << " | the failures of the labels: " << osd->label_failures()
                    << " | the cache of the labels: " << osd->label_cache_hits()
                    << " hits, " << osd->label_cache_misses() << " misses\n";
                out << "  the failures: the blends: " << osd->blend_failures()
                    << " | the hardware boxes: " << osd->hardware_box_failures()
                    << " | the exhaustion of the pool: " << osd->pool_exhaustions()
                    << "\n";
            }
        }

        // -------------------------------------------------------------------
        // the MODELS THAT WERE LEFT OUT.
        // -------------------------------------------------------------------
        //
        // a model that the configuration asked for and that the pipeline did
        // not get is the first thing the operator must see: the pipeline
        // runs, and it does less than what the deployment believes.
        if (!m_impl->skipped_models.empty()) {
            out << "\n=== the models that were skipped ===\n";
            for (const auto& skipped : m_impl->skipped_models) {
                out << "  " << skipped.model_id
                    << "  (" << (skipped.text_decoder ? "the text decoder" : "the model")
                    << ", " << error_code_name(skipped.code) << ")"
                    << "  because " << skipped.reason << "\n";
            }
        }

        out << "################ vpsdk report ################\n";
        return out.str();
    }

    std::vector<SkippedModel> Pipeline::skipped_models() const {
        return m_impl->skipped_models;
    }

    int64_t Pipeline::uptime_ms() const {
        if (m_impl->started_at == std::chrono::steady_clock::time_point()) {
            return 0;
        }
        return std::chrono::duration_cast<std::chrono::milliseconds>(
            std::chrono::steady_clock::now() - m_impl->started_at).count();
    }

    // ---------------------------------------------------------------------
    // the NAMES of the CODES of the errors.
    // ---------------------------------------------------------------------
    //
    // the name is a CONTRACT (it appears in the logs of the deployments
    // and in the reports), and the number is not (it is an implementation
    // detail that may change when a code is inserted in the middle of the
    // enumeration).
    const char* error_code_name(ErrorCode code) noexcept {
        switch (code) {
            case ErrorCode::Unknown:              return "Unknown";
            case ErrorCode::InvalidConfiguration: return "InvalidConfiguration";
            case ErrorCode::HardwareUnavailable:  return "HardwareUnavailable";
            case ErrorCode::ModelLoadFailed:      return "ModelLoadFailed";
            case ErrorCode::InvalidState:         return "InvalidState";
            case ErrorCode::InvalidArgument:      return "InvalidArgument";
            case ErrorCode::ResourceExhausted:    return "ResourceExhausted";
            case ErrorCode::Timeout:              return "Timeout";
            case ErrorCode::NotRunning:           return "NotRunning";
        }
        return "Unknown";
    }

    const char* Error::code_name() const noexcept {
        return error_code_name(m_code);
    }

    // ---------------------------------------------------------------------
    // the NAME of an OutputKind.
    // ---------------------------------------------------------------------
    //
    // it is a CONTRACT like the name of an error code: it appears in the
    // logs and in the JSON of the worker, and the number is not.
    const char* output_kind_name(OutputKind kind) noexcept {
        switch (kind) {
            case OutputKind::Classifier: return "classifier";
            case OutputKind::Embedding:  return "embedding";
            case OutputKind::Text:       return "text";
        }
        return "classifier";
    }

} // namespace vpsdk
