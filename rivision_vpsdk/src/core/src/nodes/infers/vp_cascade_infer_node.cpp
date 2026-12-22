#include "vp/nodes/infers/vp_cascade_infer_node.h"

#include <algorithm>
#include <cfloat>
#include <cmath>
#include <fstream>

#include <opencv2/imgproc.hpp>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

namespace vp_nodes {

    namespace {
        // the labels of the classes, read from the file of the labels.
        std::vector<std::string> vp_cascade_read_labels(const std::string& path) {
            std::vector<std::string> labels;
            std::ifstream stream(path);
            if (!stream.good()) {
                return labels;
            }
            std::string line;
            while (std::getline(stream, line)) {
                while (!line.empty() && (line.back() == '\r' || line.back() == '\n')) {
                    line.pop_back();
                }
                if (!line.empty()) {
                    labels.push_back(line);
                }
            }
            return labels;
        }

        // the number of the runs that wait in the queue of the cascade.
        //
        // it is bounded: the cascade is a SECONDARY stage, and it must
        // never make the PRIMARY detector wait.  a queue that is full
        // means that the secondary stage is slower than the primary one,
        // and the right answer is to DROP the run: a late verdict is worth
        // less than a fresh detection.
        constexpr size_t k_default_pending_capacity = 8;
    }

    // -------------------------------------------------------------------
    // the constructor.
    // -------------------------------------------------------------------
    vp_cascade_infer_node::vp_cascade_infer_node(const std::string& node_name,
                                                 const vp_cascade_infer_options& options,
                                                 std::shared_ptr<vp_detection_slot> output_slot):
        vp_detection_consumer(),
        m_options(options),
        m_slot(std::move(output_slot)) {

        // ------------------------------------------------------------------
        // the model.
        // ------------------------------------------------------------------
        //
        // the node does NOT create the session: it asks the registry for
        // the model, exactly like the other infer nodes of the framework.
        // two nodes that watch the same model_id share the SAME session,
        // and the cores of the npu are given to the models by the
        // scheduler.
        vp_model_spec spec;
        spec.model_id = m_options.model_id;
        spec.model_path = m_options.model_path;
        spec.model_config_path = m_options.model_config_path;
        spec.labels_path = m_options.labels_path;
        spec.input_width = m_options.input_width;
        spec.input_height = m_options.input_height;
        spec.camera_count = m_options.camera_count;
        // the batch of a cascade is the batch of the MODEL FILE: the crops
        // are grouped in batches of that size, and the batch is padded
        // when there are not enough crops.  the real batch is read from
        // the handle when the session is created.
        spec.batch_size = 1;
        spec.max_cores = m_options.max_cores;
        spec.model_priority = m_options.model_priority;
        spec.backend_type = m_options.backend_type;
        spec.backend_config = m_options.backend_config;
        spec.scale = m_options.scale;
        spec.mean = m_options.mean;
        spec.std = m_options.std;
        spec.swap_rb = m_options.swap_rb;

        m_handle = vp_model_registry::instance().acquire(spec);

        if (!m_options.labels_path.empty()) {
            m_labels = vp_cascade_read_labels(m_options.labels_path);
        }

        if (m_handle == nullptr) {
            VP_WARN(vp_utils::string_format(
                "[%s] the model '%s' is not usable, the cascade is skipped",
                node_name.c_str(), m_options.model_id.c_str()));
        }

        VP_INFO(vp_utils::string_format(
            "[%s] the cascade '%s' is created: it eats the boxes of the "
            "primary model, %d class(es) watched, padding %d, min box %dx%d",
            node_name.c_str(), m_options.model_id.c_str(),
            static_cast<int>(m_options.applies_to_class_ids.size()),
            m_options.crop_padding,
            m_options.min_box_width, m_options.min_box_height));

        m_worker = std::thread(&vp_cascade_infer_node::worker_loop, this);
    }

    vp_cascade_infer_node::~vp_cascade_infer_node() {
        stop();
    }

    // -------------------------------------------------------------------
    // the STOP of the worker.
    // -------------------------------------------------------------------
    void vp_cascade_infer_node::stop() {
        m_stop.store(true);
        m_pending_cv.notify_all();
        if (m_worker.joinable()) {
            m_worker.join();
        }
        if (m_handle != nullptr) {
            // ----------------------------------------------------------------
            // THE HANDLE IS SHUT DOWN ONLY IF THIS NODE WAS THE LAST USER.
            // ----------------------------------------------------------------
            //
            // the handle of a model is SHARED between the nodes that watch
            // it (the registry gives ONE session to N cameras), and the
            // shutdown of the handle makes it DEAD FOR EVERYBODY.
            //
            // it was a REAL defect (measured on the board): stopping a
            // pipeline killed the model of the OTHER pipelines that watched
            // it, and they published NOTHING any more.
            vp_model_registry::instance().release_user(m_options.model_id);
            m_handle.reset();
        }
    }

    // -------------------------------------------------------------------
    // the OFFER of a result of the primary detector.
    // -------------------------------------------------------------------
    void vp_cascade_infer_node::on_detection(
            const vp_detection_slot::vp_detection_result& result,
            const cv::Mat& picture) {
        offer(result, picture);
    }

    bool vp_cascade_infer_node::offer(const vp_detection_slot::vp_detection_result& result,
                                      const cv::Mat& picture) {
        if (m_stop.load() || m_handle == nullptr) {
            return false;
        }
        // ------------------------------------------------------------------
        // the PICTURE is the one that the primary detector worked on.
        // ------------------------------------------------------------------
        //
        // it is the host copy at the resolution of the network of the
        // primary detector.  the cascade crops the boxes in it: it does
        // NOT copy the picture of the camera a second time (a full hd
        // picture costs 6MB and about 25ms on a riscv core).
        //
        // it is empty when the primary detector works on the host and the
        // picture could not be read: the run is then refused, because
        // there is nothing to crop.
        if (picture.empty()) {
            m_refused.fetch_add(1);
            return false;
        }

        std::unique_lock<std::mutex> lock(m_pending_mutex);
        const size_t capacity = (m_options.pending_capacity > 0)
            ? static_cast<size_t>(m_options.pending_capacity)
            : k_default_pending_capacity;
        if (m_pending.size() >= capacity) {
            // the queue is FULL: the run is dropped.
            //
            // it is the right answer: the cascade is a secondary stage,
            // and a late verdict describes a scene that has moved.  the
            // detection of the primary stage is not delayed by it.
            m_refused.fetch_add(1);
            return false;
        }
        vp_pending_run run;
        run.result = result;
        run.picture = picture;
        m_pending.push_back(std::move(run));
        lock.unlock();
        m_pending_cv.notify_one();
        return true;
    }

    // -------------------------------------------------------------------
    // the POLICY of the second stage.
    // -------------------------------------------------------------------
    bool vp_cascade_infer_node::need_apply(const vp_objects::vp_frame_target& target) const {
        // the SIZE: a box that is too small is not worth a run of the npu.
        if (m_options.min_box_width > 0 && target.width < m_options.min_box_width) {
            return false;
        }
        if (m_options.min_box_height > 0 && target.height < m_options.min_box_height) {
            return false;
        }
        // the CLASSES: an empty list means "every class".
        if (m_options.applies_to_class_ids.empty()) {
            return true;
        }
        return std::find(m_options.applies_to_class_ids.begin(),
                         m_options.applies_to_class_ids.end(),
                         target.primary_class_id) != m_options.applies_to_class_ids.end();
    }

    // -------------------------------------------------------------------
    // the CROP of a box.
    // -------------------------------------------------------------------
    //
    // the boxes of the primary detector are in the coordinate space of the
    // CAMERA (they are scaled back to it before they are published), and
    // the picture of the crops is the picture of the NETWORK: the boxes
    // are scaled once more, and the crop is taken.
    cv::Mat vp_cascade_infer_node::crop_of(const vp_objects::vp_frame_target& target,
                                           const cv::Mat& picture,
                                           int camera_width) const {
        if (picture.empty()) {
            return cv::Mat();
        }

        // ------------------------------------------------------------------
        // the SCALE from the camera to the picture of the crops.
        // ------------------------------------------------------------------
        //
        // the boxes are in the geometry of the CAMERA, and the picture is
        // the one of the NETWORK of the primary detector.  the ratio is
        // the one of the two geometries.
        //
        // when the geometry of the camera is unknown (the result did not
        // carry it), the boxes are taken as they are: the picture is then
        // assumed to be in the geometry of the camera, which is the case of
        // the pipelines that run on the host.
        float scale = 1.0f;
        if (camera_width > 0 && picture.cols > 0 && camera_width != picture.cols) {
            scale = static_cast<float>(picture.cols) / static_cast<float>(camera_width);
        }

        // the box in the picture of the crops.
        int x = static_cast<int>(target.x * scale);
        int y = static_cast<int>(target.y * scale);
        int w = static_cast<int>(target.width * scale);
        int h = static_cast<int>(target.height * scale);

        if (w <= 0 || h <= 0) {
            return cv::Mat();
        }

        // ------------------------------------------------------------------
        // the PADDING.
        // ------------------------------------------------------------------
        //
        // the object is often bigger than the box that the detector found,
        // and a tight crop cuts its borders.  the padding is applied and
        // then the box is CLIPPED to the picture.
        const int pad = m_options.crop_padding;
        if (pad != 0) {
            x -= pad;
            y -= pad;
            w += pad * 2;
            h += pad * 2;
        }
        x = std::max(x, 0);
        y = std::max(y, 0);
        w = std::min(w, picture.cols - x);
        h = std::min(h, picture.rows - y);

        if (w <= 0 || h <= 0) {
            return cv::Mat();
        }

        return picture(cv::Rect(x, y, w, h));
    }

    // -------------------------------------------------------------------
    // the REAL geometry of the model.
    // -------------------------------------------------------------------
    //
    // the shape of the input of the MODEL FILE, and not the one that the
    // application declared.
    //
    // the shape is read from the handle, and the handle reads it from the
    // session at its creation (the provider of the npu erases the shapes
    // of the tensors, and they cannot be read back from the runtime).
    int vp_cascade_infer_node::real_input_width() const {
        if (m_handle != nullptr) {
            const auto& shape = m_handle->input_shape();
            // the shape is NCHW: the width is the third dimension.
            if (shape.size() >= 3 && shape[2] > 0) {
                return static_cast<int>(shape[2]);
            }
        }
        return m_options.input_width;
    }

    int vp_cascade_infer_node::real_input_height() const {
        if (m_handle != nullptr) {
            const auto& shape = m_handle->input_shape();
            // the shape is NCHW: the height is the second dimension.
            if (shape.size() >= 2 && shape[1] > 0) {
                return static_cast<int>(shape[1]);
            }
        }
        return m_options.input_height;
    }

    // -------------------------------------------------------------------
    // the worker.
    // -------------------------------------------------------------------
    void vp_cascade_infer_node::worker_loop() {
        vp_utils::set_thread_name("cascade_" + m_options.model_id);

        while (!m_stop.load()) {
            vp_pending_run run;
            {
                std::unique_lock<std::mutex> lock(m_pending_mutex);
                m_pending_cv.wait(lock, [this]() {
                    return m_stop.load() || !m_pending.empty();
                });
                if (m_stop.load()) {
                    break;
                }
                run = std::move(m_pending.front());
                m_pending.pop_front();
            }
            try {
                run_one(run);
            }
            catch (const std::exception& e) {
                VP_WARN(vp_utils::string_format(
                    "[cascade_%s] the run failed: %s",
                    m_options.model_id.c_str(), e.what()));
                m_failed.fetch_add(1);
            }
            catch (...) {
                VP_WARN(vp_utils::string_format(
                    "[cascade_%s] the run failed with an unknown error",
                    m_options.model_id.c_str()));
                m_failed.fetch_add(1);
            }
        }
    }

    // -------------------------------------------------------------------
    // the run of ONE result.
    // -------------------------------------------------------------------
    void vp_cascade_infer_node::run_one(vp_pending_run& run) {
        if (m_handle == nullptr) {
            m_failed.fetch_add(1);
            return;
        }

        // ------------------------------------------------------------------
        // the GATE of the cores.
        // ------------------------------------------------------------------
        //
        // the cascade obeys the gate like the detectors do: when an
        // episodic model borrows the cores of the npu, the cascade stops
        // submitting too, and the two never fight for the same cores.
        //
        // the wait is on the CONDITION VARIABLE of the gate: a caller of
        // the vendor provider that waits on the SESSION SPINS, and the
        // spinning burns a whole core of the host.
        if (m_options.gate != nullptr && !m_options.gate->can_run()) {
            m_gate_waits.fetch_add(1);
            m_options.gate->wait_open();
            if (m_stop.load()) {
                return;
            }
        }

        // the session is created the first time the cascade has work: the
        // creation costs 500ms, and a cascade that never runs must not pay
        // it.
        m_handle->ensure_session();

        // ------------------------------------------------------------------
        // the REAL GEOMETRY OF THE MODEL.
        // ------------------------------------------------------------------
        //
        // the size of the input and the batch of the model are the ones of
        // the MODEL FILE, and not the ones that the application declared.
        //
        // WHY IT MATTERS (a crash that was measured on the board):
        //
        // the provider of the npu ENFORCES the shape that the model
        // declares.  a cascade that resizes its crops to 224x224 while
        // the model is a 640x640 one makes the provider fail with
        //
        //   operator compile failed at node (/model.22/dfl/Reshape)
        //   The input tensor cannot be reshaped to the requested shape.
        //
        // and the failure is FATAL: the vendor runtime throws it from the
        // threads of the provider, and the exception cannot be caught by
        // the framework: the process is terminated (std::terminate).
        //
        // the geometry is therefore read from the model itself, and the
        // crops are resized to it.
        const int input_width = real_input_width();
        const int input_height = real_input_height();

        auto backend = m_handle->backend();
        if (backend == nullptr || !backend->valid()) {
            m_failed.fetch_add(1);
            return;
        }

        // ------------------------------------------------------------------
        // the CROPS.
        // ------------------------------------------------------------------
        //
        // the boxes that must be classified are selected by the policy of
        // the second stage (the classes and the minimum size), and every
        // one of them is cropped out of the picture of the primary
        // detector.
        //
        // EVERY target is CLONED, and not only the classified ones: the
        // cascade publishes the WHOLE set of the boxes of the primary
        // detector, and the boxes that were not classified are published
        // as they are.  a box that disappears from the picture because it
        // was not watched by the second stage would be a bug that the
        // operator sees as "the detector loses the objects".
        std::vector<cv::Mat> crops;
        std::vector<std::shared_ptr<vp_objects::vp_frame_target>> enriched;

        // the target that each crop belongs to: it is the index of the
        // target in the vector above.
        std::vector<size_t> crop_target;

        for (const auto& target : run.result.targets) {
            if (target == nullptr) {
                continue;
            }
            // the target is CLONED: the primary detector shares its targets
            // with the osd, and the osd reads them while the cascade
            // enriches them.  mutating them in place would be a data race.
            enriched.push_back(target->clone());

            if (!need_apply(*target)) {
                continue;
            }
            const cv::Mat crop = crop_of(*target, run.picture, run.result.width);
            if (crop.empty()) {
                continue;
            }
            // the crop is resized to the input of the second stage: the
            // tensor of the model is always of that size.
            cv::Mat resized;
            if (crop.cols != input_width || crop.rows != input_height) {
                cv::resize(crop, resized,
                           cv::Size(input_width, input_height));
            }
            else {
                resized = crop;
            }
            crop_target.push_back(enriched.size() - 1);
            crops.push_back(std::move(resized));
        }

        if (crops.empty()) {
            // nothing to classify: the result is published AS IS (the
            // boxes of the primary stage are not lost).
            m_empty.fetch_add(1);
            publish_enriched(run, enriched);
            return;
        }

        // ------------------------------------------------------------------
        // the GROUPS.
        // ------------------------------------------------------------------
        //
        // the npu provider does NOT support a dynamic batch: the batch of
        // the session is pinned by the model file.  the crops are therefore
        // grouped in batches of the declared size, and the last group is
        // padded.
        const int model_batch = std::max(1, m_handle->batch_size());
        const size_t groups = (crops.size() + model_batch - 1) / model_batch;

        std::vector<int> best_class(crops.size(), -1);
        std::vector<float> best_score(crops.size(), 0.0f);

        for (size_t group = 0; group < groups; group++) {
            if (m_stop.load()) {
                return;
            }
            const size_t first = group * model_batch;
            std::vector<cv::Mat> batch;
            batch.reserve(model_batch);
            for (size_t i = first; i < first + static_cast<size_t>(model_batch); i++) {
                if (i < crops.size()) {
                    batch.push_back(crops[i]);
                }
                else {
                    // the PADDING: the model declares a static batch, and
                    // the provider refuses a blob whose batch does not
                    // match.  the result of the padded slot is DISCARDED.
                    batch.push_back(crops.back());
                }
            }

            // the tensor.
            vp_utils::vp_blob_normalization normalization;
            normalization.scale = m_options.scale;
            normalization.mean = m_options.mean;
            normalization.std = m_options.std;
            normalization.swap_rb = m_options.swap_rb;

            cv::Mat blob;
            cv::Mat buffer;
            if (!m_blob_builder.build(batch, input_width,
                                      input_height, normalization,
                                      blob, buffer)) {
                m_failed.fetch_add(1);
                continue;
            }

            // the inference.
            std::vector<std::string> output_names;
            std::vector<cv::Mat> raw_outputs;
            // the gate is notified of the submission: the borrower (an
            // episodic model) waits for the submissions that are in flight
            // to be over (the requirement N2).
            const bool tracked = (m_options.gate != nullptr);
            if (tracked && !m_options.gate->try_begin_submit()) {
                // the gate was closed in between: the group is dropped, and
                // the cascade tries again with the next one.
                m_gate_waits.fetch_add(1);
                continue;
            }
            vp_ep_scheduler::instance().note_submit_begin(m_options.model_id);
            const bool ok = backend->forward(blob, output_names, raw_outputs);
            vp_ep_scheduler::instance().note_submit_end(m_options.model_id);
            if (tracked) {
                m_options.gate->note_submit_end();
            }
            // the tensor is free again: the run of the session is
            // synchronous, and the engine has read the whole input.
            m_blob_builder.give_back(buffer);

            if (!ok || raw_outputs.empty()) {
                m_failed.fetch_add(1);
                continue;
            }

            // ------------------------------------------------------------------
            // the DECODING.
            // ------------------------------------------------------------------
            //
            // the output of a classifier is a matrix of (batch, classes):
            // one row per crop, one column per class.  the verdict of a
            // crop is the class with the highest score.
            //
            // the output is looked up BY NAME, and the index is only the
            // fallback: the engines do not order their outputs the same
            // way.
            int index = -1;
            for (size_t i = 0; i < output_names.size(); i++) {
                if (output_names[i] == "output0" || output_names[i] == "output") {
                    index = static_cast<int>(i);
                    break;
                }
            }
            if (index < 0) {
                index = 0;
            }
            if (index >= static_cast<int>(raw_outputs.size())) {
                m_failed.fetch_add(1);
                continue;
            }

            cv::Mat output = raw_outputs[index];
            if (output.dims == 3 && output.size[2] == 1) {
                output = output.reshape(1, output.size[0]);
            }
            if (output.dims != 2) {
                VP_WARN(vp_utils::string_format(
                    "[cascade_%s] the output of the model is not a 2D matrix",
                    m_options.model_id.c_str()));
                m_failed.fetch_add(1);
                continue;
            }

            for (size_t i = 0; i < batch.size() && i < static_cast<size_t>(output.rows); i++) {
                const size_t crop_index = first + i;
                if (crop_index >= crops.size()) {
                    break;   // the padded slot: its result is discarded
                }
                cv::Mat probabilities = output.row(static_cast<int>(i));
                if (m_options.softmax) {
                    // the softmax: the output of the model is a set of
                    // LOGITS, and the score that the sdk reports must be a
                    // probability.
                    float max_prob = -FLT_MAX;
                    for (int k = 0; k < probabilities.cols; k++) {
                        max_prob = std::max(max_prob, probabilities.at<float>(k));
                    }
                    double sum = 0.0;
                    for (int k = 0; k < probabilities.cols; k++) {
                        const double value = std::exp(
                            static_cast<double>(probabilities.at<float>(k)) - max_prob);
                        probabilities.at<float>(k) = static_cast<float>(value);
                        sum += value;
                    }
                    if (sum > 0.0) {
                        for (int k = 0; k < probabilities.cols; k++) {
                            probabilities.at<float>(k) =
                                static_cast<float>(probabilities.at<float>(k) / sum);
                        }
                    }
                }
                int best = -1;
                float score = -1.0f;
                for (int k = 0; k < probabilities.cols; k++) {
                    const float value = probabilities.at<float>(k);
                    if (value > score) {
                        score = value;
                        best = k;
                    }
                }
                if (best < 0) {
                    continue;
                }
                best_class[crop_index] = best;
                best_score[crop_index] = score;
            }
        }

        // ------------------------------------------------------------------
        // the ENRICHMENT.
        // ------------------------------------------------------------------
        //
        // the verdict of the second stage is attached to the box of the
        // primary stage: the SECONDARY labels of the target carry it.
        //
        // the verdict is attached to the target that the crop belongs to,
        // and NOT to the crop itself: the boxes that were not classified
        // keep the boxes of the primary stage untouched.
        for (size_t i = 0; i < best_class.size(); i++) {
            if (best_class[i] < 0 || i >= crop_target.size()) {
                continue;
            }
            const size_t target_index = crop_target[i];
            if (target_index >= enriched.size()) {
                continue;
            }
            enriched[target_index]->secondary_class_ids.push_back(best_class[i]);
            enriched[target_index]->secondary_scores.push_back(best_score[i]);
            if (static_cast<size_t>(best_class[i]) < m_labels.size()) {
                enriched[target_index]->secondary_labels.push_back(m_labels[best_class[i]]);
            }
            else {
                enriched[target_index]->secondary_labels.push_back("");
            }
        }

        publish_enriched(run, enriched);
        m_runs.fetch_add(1);
        m_classified.fetch_add(static_cast<int64_t>(crops.size()));
    }

    // -------------------------------------------------------------------
    // the PUBLICATION of the enriched boxes.
    // -------------------------------------------------------------------
    void vp_cascade_infer_node::publish_enriched(
            const vp_pending_run& run,
            const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& enriched) {
        if (m_slot == nullptr) {
            return;
        }
        vp_detection_slot::vp_detection_result result;
        result.valid = true;
        result.frame_index = run.result.frame_index;
        result.channel_index = run.result.channel_index;
        result.pts_us = run.result.pts_us;
        // the geometry is the one of the CAMERA: the boxes are in it, and
        // the osd scales them if the picture it draws on has another
        // geometry.
        result.width = run.result.width;
        result.height = run.result.height;
        result.latency_us = run.result.latency_us;
        result.published_at_us = std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now().time_since_epoch()).count();
        result.targets = enriched;
        result.meta = run.result.meta;
        m_slot->publish(std::move(result));

        // ------------------------------------------------------------------
        // the CONSUMERS of the ENRICHED results.
        // ------------------------------------------------------------------
        //
        // a cascade that is the PRIMARY of another cascade consumes the
        // enriched boxes here: it receives the boxes with the verdicts of
        // this stage, and it appends its own.
        //
        // the PICTURE is the one that the primary detector worked on: the
        // consumer crops in it, and it does not read the camera a second
        // time.
        if (!m_consumers.empty()) {
            vp_detection_slot::vp_detection_result enriched_result;
            enriched_result.valid = true;
            enriched_result.frame_index = run.result.frame_index;
            enriched_result.channel_index = run.result.channel_index;
            enriched_result.pts_us = run.result.pts_us;
            enriched_result.width = run.result.width;
            enriched_result.height = run.result.height;
            enriched_result.latency_us = run.result.latency_us;
            enriched_result.targets = enriched;
            enriched_result.meta = run.result.meta;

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
                    consumer->on_detection(enriched_result, run.picture);
                }
                catch (const std::exception& e) {
                    VP_WARN(vp_utils::string_format(
                        "[cascade_%s] a consumer of the enriched results failed: %s",
                        m_options.model_id.c_str(), e.what()));
                }
                catch (...) {
                    VP_WARN(vp_utils::string_format(
                        "[cascade_%s] a consumer of the enriched results failed "
                        "with an unknown error", m_options.model_id.c_str()));
                }
            }
        }
    }

    // -------------------------------------------------------------------
    // the report.
    // -------------------------------------------------------------------
    std::string vp_cascade_infer_node::report() const {
        return vp_utils::string_format(
            "  the cascade '%s': %lld run(s), %lld box(es) classified, "
            "%lld refused offer(s), %lld empty run(s), %lld failure(s)",
            m_options.model_id.c_str(),
            (long long)m_runs.load(), (long long)m_classified.load(),
            (long long)m_refused.load(), (long long)m_empty.load(),
            (long long)m_failed.load());
    }
}
