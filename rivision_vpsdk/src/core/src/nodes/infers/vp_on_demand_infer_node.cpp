#include "vp/nodes/infers/vp_on_demand_infer_node.h"

#include <algorithm>
#include <cfloat>
#include <cmath>
#include <cstring>
#include <fstream>

#include <opencv2/imgproc.hpp>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

namespace vp_nodes {

    namespace {
        // the labels of the classes, read from the file of the labels.
        std::vector<std::string> vp_on_demand_read_labels(const std::string& path) {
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

        // the default number of the cores that an episodic model borrows.
        constexpr int k_default_reserved_cores = 2;

        // the default time limit of a borrow of the cores, in
        // milliseconds.
        //
        // it is the bound of the STOP of the detectors: a borrower that
        // hangs must not stop them for ever.
        constexpr int k_default_borrow_timeout_ms = 5000;

        // the number of the requests that wait in the queue of the node.
        //
        // it is SMALL: the requests are expensive (they stop the
        // detectors), and a backlog of them is a backlog of stale
        // questions.
        constexpr size_t k_max_pending_requests = 4;
    }

    // -------------------------------------------------------------------
    // the constructor.
    // -------------------------------------------------------------------
    vp_on_demand_infer_node::vp_on_demand_infer_node(const std::string& node_name,
                                                     const vp_on_demand_infer_options& options,
                                                     vp_on_demand_callback callback):
        vp_detection_consumer(),
        m_options(options),
        m_callback(std::move(callback)) {

        // ------------------------------------------------------------------
        // the model.
        // ------------------------------------------------------------------
        //
        // the model RESERVES its cores: the reservation is a PRIORITY and
        // not a lock (the cores are shared with the detectors, they are
        // never wasted while the episodic model is idle).
        vp_model_spec spec;
        spec.model_id = m_options.model_id;
        spec.model_path = m_options.model_path;
        spec.model_config_path = m_options.model_config_path;
        spec.labels_path = m_options.labels_path;
        spec.input_width = m_options.input_width;
        spec.input_height = m_options.input_height;
        spec.camera_count = m_options.camera_count;
        spec.batch_size = 1;
        spec.max_cores = m_options.max_cores;
        spec.model_priority = m_options.model_priority;
        spec.reserved_cores = (m_options.reserved_cores > 0)
            ? m_options.reserved_cores : k_default_reserved_cores;
        spec.backend_type = m_options.backend_type;
        spec.backend_config = m_options.backend_config;
        spec.scale = m_options.scale;
        spec.mean = m_options.mean;
        spec.std = m_options.std;
        spec.swap_rb = m_options.swap_rb;

        m_handle = vp_model_registry::instance().acquire(spec);

        if (!m_options.labels_path.empty()) {
            m_labels = vp_on_demand_read_labels(m_options.labels_path);
        }

        if (m_handle == nullptr) {
            VP_WARN(vp_utils::string_format(
                "[%s] the model '%s' is not usable, the episodic model is skipped",
                node_name.c_str(), m_options.model_id.c_str()));
        }

        VP_INFO(vp_utils::string_format(
            "[%s] the episodic model '%s' is created: it reserves %d core(s), "
            "and it borrows them exclusively for at most %d ms",
            node_name.c_str(), m_options.model_id.c_str(),
            spec.reserved_cores,
            (m_options.borrow_timeout_ms > 0)
                ? m_options.borrow_timeout_ms : k_default_borrow_timeout_ms));

        m_worker = std::thread(&vp_on_demand_infer_node::worker_loop, this);
    }

    vp_on_demand_infer_node::~vp_on_demand_infer_node() {
        stop();
    }

    // -------------------------------------------------------------------
    // the STOP of the worker.
    // -------------------------------------------------------------------
    void vp_on_demand_infer_node::stop() {
        m_stop.store(true);
        m_queue_cv.notify_all();
        if (m_worker.joinable()) {
            m_worker.join();
        }
        // the gate is stopped: a borrower that is waiting for it must not
        // wait for ever, and the detectors must resume.
        if (m_options.gate != nullptr) {
            m_options.gate->stop();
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
    // the CALLBACK of the detector.
    // -------------------------------------------------------------------
    //
    // the episodic model runs on the picture that the detector worked on.
    // the call is quick: it only puts the request in the queue.
    // -------------------------------------------------------------------
    void vp_on_demand_infer_node::on_detection(
            const vp_detection_slot::vp_detection_result& result,
            const cv::Mat& picture) {
        if (picture.empty()) {
            return;
        }
        // the picture is KEPT: it is the one that a run would work on when
        // the application asks for a run without giving a picture.
        //
        // it does NOT start a run: the runs are asked by the application
        // or by the on demand triggers.
        {
            std::lock_guard<std::mutex> guard(m_picture_mutex);
            m_last_pictures[result.channel_index] = picture;
        }
    }

    // -------------------------------------------------------------------
    // the LAST picture of a camera.
    // -------------------------------------------------------------------
    cv::Mat vp_on_demand_infer_node::last_picture(int channel) const {
        std::lock_guard<std::mutex> guard(m_picture_mutex);
        const auto found = m_last_pictures.find(channel);
        if (found == m_last_pictures.end()) {
            return cv::Mat();
        }
        return found->second;
    }

    // -------------------------------------------------------------------
    // the REQUEST of a run.
    // -------------------------------------------------------------------
    bool vp_on_demand_infer_node::request(const vp_on_demand_request& request) {
        if (m_stop.load() || m_handle == nullptr) {
            m_refused.fetch_add(1);
            return false;
        }
        vp_on_demand_request copy = request;
        // ------------------------------------------------------------------
        // the PICTURE, when the run needs one.
        // ------------------------------------------------------------------
        //
        // a run with EXPLICIT inputs (the ids and the mask of a text tower)
        // is fed by the tensors of the application: it does not read the
        // picture of the camera at all, and it must NOT be refused because
        // there is none.
        //
        // a run without inputs works on the picture, and the picture is then
        // MANDATORY: it is the last one the detector handed over, or the one
        // of the request.
        if (copy.inputs.empty()) {
            if (copy.picture.empty()) {
                // the picture is NOT given: the node uses the LAST picture
                // that the detector handed over for that camera.
                //
                // it is the picture that the detector worked on: the episodic
                // model does not read the camera a second time.
                copy.picture = last_picture(copy.channel);
            }
            if (copy.picture.empty()) {
                // there is no picture at all: the run would work on nothing.
                m_refused.fetch_add(1);
                return false;
            }
        }
        {
            std::lock_guard<std::mutex> guard(m_queue_mutex);
            if (m_queue.size() >= k_max_pending_requests) {
                // the queue is FULL: the request is refused.
                //
                // it is the right answer: the requests are expensive (they
                // stop the detectors), and a backlog of them is a backlog
                // of stale questions.
                m_refused.fetch_add(1);
                return false;
            }
            m_queue.push_back(std::move(copy));
        }
        m_pending.fetch_add(1);
        m_queue_cv.notify_one();
        return true;
    }

    bool vp_on_demand_infer_node::request(int channel, int frame_index, uint64_t pts_us,
                                          const cv::Mat& picture) {
        vp_on_demand_request request;
        request.channel = channel;
        request.frame_index = frame_index;
        request.pts_us = pts_us;
        request.picture = picture;
        return this->request(request);
    }

    // -------------------------------------------------------------------
    // the worker.
    // -------------------------------------------------------------------
    void vp_on_demand_infer_node::worker_loop() {
        vp_utils::set_thread_name("on_demand_" + m_options.model_id);

        while (!m_stop.load()) {
            vp_on_demand_request request;
            {
                std::unique_lock<std::mutex> lock(m_queue_mutex);
                m_queue_cv.wait(lock, [this]() {
                    return m_stop.load() || !m_queue.empty();
                });
                if (m_stop.load() && m_queue.empty()) {
                    break;
                }
                request = std::move(m_queue.front());
                m_queue.pop_front();
            }
            try {
                run_one(request);
            }
            catch (const std::exception& e) {
                VP_WARN(vp_utils::string_format(
                    "[on_demand_%s] the run failed: %s",
                    m_options.model_id.c_str(), e.what()));
                m_failed.fetch_add(1);
            }
            catch (...) {
                VP_WARN(vp_utils::string_format(
                    "[on_demand_%s] the run failed with an unknown error",
                    m_options.model_id.c_str()));
                m_failed.fetch_add(1);
            }
            m_pending.fetch_add(-1);
        }
    }

    // -------------------------------------------------------------------
    // the run of ONE request.
    // -------------------------------------------------------------------
    void vp_on_demand_infer_node::run_one(vp_on_demand_request& request) {
        const auto begin = std::chrono::steady_clock::now();

        vp_on_demand_result result;
        result.model_id = m_options.model_id;
        result.channel = request.channel;
        result.frame_index = request.frame_index;
        result.pts_us = request.pts_us;

        // the session is created the first time the model runs: the
        // creation costs 500ms, and an episodic model that is never asked
        // for must not pay it.
        m_handle->ensure_session();

        auto backend = m_handle->backend();
        if (backend == nullptr || !backend->valid()) {
            result.ok = false;
            result.error = "the session of the model is not usable";
            m_failed.fetch_add(1);
            deliver(result);
            return;
        }

        // ------------------------------------------------------------------
        // the BORROW of the cores.
        // ------------------------------------------------------------------
        //
        // the gate is closed: the detectors that run continuously stop
        // submitting.  the borrow is BOUNDED: a borrower that hangs must
        // not stop the detectors for ever.
        //
        // the lease holds the gate for the WHOLE duration of the borrow,
        // and it gives it back when it is destroyed.
        const int timeout_ms = (m_options.borrow_timeout_ms > 0)
            ? m_options.borrow_timeout_ms : k_default_borrow_timeout_ms;

        std::unique_ptr<vp_core_gate::vp_bounded_lease> lease;
        if (m_options.gate != nullptr) {
            // the ADMISSION: the borrower must be allowed to take the
            // cores (the priority of the borrowers decides, the gap G-18).
            //
            // the wait is bounded: a borrower of a low priority must not
            // wait for ever.
            if (m_options.gate->wait_for_admission(m_options.borrow_priority,
                                                   timeout_ms) < 0) {
                // the wait was INTERRUPTED by the stop, OR the borrower
                // was refused because a holder of a higher priority had
                // the cores.
                result.ok = false;
                result.error = "the cores were held by a borrower of a higher priority";
                m_refused.fetch_add(1);
                deliver(result);
                return;
            }
            // the lease closes the gate with the priority of the
            // borrower: it closes it EXACTLY ONCE.
            lease = std::make_unique<vp_core_gate::vp_bounded_lease>(
                m_options.gate, timeout_ms, m_options.borrow_priority);

            // the REQUIREMENT N2: the borrower waits for the inferences
            // that are running on its cores to be over.
            //
            // it is the wait that makes the exclusivity REAL: the ep does
            // not allow a work item to be cancelled, and the two models
            // would otherwise fight for the same cores.
            if (!m_options.gate->wait_idle(timeout_ms)) {
                result.ok = false;
                result.error = "the cores were not free in time";
                m_failed.fetch_add(1);
                deliver(result);
                return;
            }
        }

        // ------------------------------------------------------------------
        // the INFERENCE.
        // ------------------------------------------------------------------
        //
        // the picture is resized to the input of the model: the tensor of
        // the model is always of that size.
        //
        // THE GEOMETRY IS THE ONE OF THE MODEL FILE, and not the one that
        // the application declared: the provider of the npu ENFORCES the
        // shape that the model declares, and a wrong shape makes it fail
        // FATALLY (the vendor runtime throws it from the threads of the
        // provider, and the process is terminated).
        // ------------------------------------------------------------------
        // the TWO paths: the EXPLICIT inputs, or the picture.
        // ------------------------------------------------------------------
        //
        // the explicit path is the one of a model with several inputs (the
        // text tower of a clip): the picture is not used at all, and the
        // tensors of the application are bound by name.
        //
        // the picture path is the historical one: the picture is resized,
        // it is padded to the batch of the model, and it is normalised.
        // ------------------------------------------------------------------
        if (!request.inputs.empty()) {
            std::vector<vp_infer_backend::named_input> named;
            named.reserve(request.inputs.size());
            for (const auto& one : request.inputs) {
                vp_infer_backend::named_input input;
                input.name = one.name;
                input.shape = one.shape;
                input.data = one.data();
                input.count = one.count();
                input.is_int64 = one.is_int64;
                named.push_back(std::move(input));
            }
            std::vector<std::string> named_outputs;
            std::vector<cv::Mat> named_raw;
            vp_ep_scheduler::instance().note_submit_begin(m_options.model_id);
            const bool named_ok = backend->forward(named, named_outputs, named_raw);
            vp_ep_scheduler::instance().note_submit_end(m_options.model_id);
            if (!named_ok) {
                result.ok = false;
                result.error = backend->last_error();
                m_failed.fetch_add(1);
                deliver(result);
                return;
            }
            result.ok = true;
            if (!decode_answer(named_outputs, named_raw, result)) {
                result.ok = false;
                result.error = "the output of the model could not be decoded";
                m_failed.fetch_add(1);
            }
            else {
                m_runs.fetch_add(1);
            }
            lease.reset();
            result.duration_us = std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now() - begin).count();
            m_borrowed_us.fetch_add(result.duration_us);
            deliver(result);
            return;
        }

        const int input_width = real_input_width();
        const int input_height = real_input_height();

        cv::Mat picture;
        if (request.picture.cols != input_width ||
            request.picture.rows != input_height) {
            cv::resize(request.picture, picture,
                       cv::Size(input_width, input_height));
        }
        else {
            picture = request.picture;
        }

        vp_utils::vp_blob_normalization normalization;
        normalization.scale = m_options.scale;
        normalization.mean = m_options.mean;
        normalization.std = m_options.std;
        normalization.swap_rb = m_options.swap_rb;

        cv::Mat blob;
        cv::Mat buffer;
        // ------------------------------------------------------------------
        // the BATCH of the model.
        // ------------------------------------------------------------------
        //
        // the provider of the npu does NOT support a dynamic batch: the
        // batch of the session is PINNED by the model file, and a blob whose
        // batch does not match it is REFUSED.
        //
        // the picture is therefore PADDED with itself up to the batch of the
        // model: the result of the padded slots is DISCARDED.
        // ------------------------------------------------------------------
        const int model_batch = std::max(1, m_handle->batch_size());
        std::vector<cv::Mat> batch;
        batch.reserve(static_cast<size_t>(model_batch));
        batch.push_back(picture);
        for (int i = 1; i < model_batch; i++) {
            batch.push_back(picture);
        }

        if (!m_blob_builder.build(batch, input_width,
                                  input_height, normalization,
                                  blob, buffer)) {
            result.ok = false;
            result.error = "the tensor of the model could not be built";
            m_failed.fetch_add(1);
            deliver(result);
            return;
        }

        std::vector<std::string> output_names;
        std::vector<cv::Mat> raw_outputs;
        vp_ep_scheduler::instance().note_submit_begin(m_options.model_id);
        const bool ok = backend->forward(blob, output_names, raw_outputs);
        vp_ep_scheduler::instance().note_submit_end(m_options.model_id);
        m_blob_builder.give_back(buffer);

        if (!ok) {
            result.ok = false;
            result.error = backend->last_error();
            m_failed.fetch_add(1);
            deliver(result);
            return;
        }

        result.ok = true;

        // ------------------------------------------------------------------
        // the EMBEDDED TEXT DECODER (the second half of a vlm).
        // ------------------------------------------------------------------
        //
        // THE ORDER IS THE WHOLE POINT: the borrow of the cores covers the
        // VISION encoder only, and it is given back BEFORE the answer is
        // decoded.
        //
        // the decode is the llama.cpp of the sdk, on the CPU, and it takes
        // SECONDS: holding the gate during it would stop every detector of
        // every camera for that whole time (the gate is what makes the
        // detectors wait).  the picture is therefore taken out of the
        // outputs, the cores are released, and only then is the text
        // produced.
        //
        // the detectors resume while the text model works, and they are
        // stopped again at the next trigger: that is the duty cycle that
        // the gate measures (vp_core_gate::duty_ratio).
        if (m_options.text_decoder != nullptr &&
            m_options.output_kind == vp_on_demand_infer_options::kOutputText) {
            // the image tokens are the FIRST output, of the shape
            // [1, n, hidden]: they are flattened to [n, hidden], which is
            // the shape the text decoder takes.
            cv::Mat image_tokens;
            const cv::Mat& first = raw_outputs.front();
            if (first.dims == 3) {
                const int tokens = first.size[1];
                const int hidden = first.size[2];
                image_tokens = cv::Mat(tokens, hidden, CV_32F);
                std::memcpy(image_tokens.data, first.ptr<float>(),
                            sizeof(float) * static_cast<size_t>(tokens) *
                                static_cast<size_t>(hidden));
            }
            else if (first.dims == 2) {
                image_tokens = first.clone();
            }

            if (image_tokens.empty()) {
                result.ok = false;
                result.error = "the output of the vision encoder is not a token matrix";
                m_failed.fetch_add(1);
                lease.reset();
                deliver(result);
                return;
            }

            // THE CORES ARE GIVEN BACK HERE, before the decode.
            lease.reset();

            std::string answer;
            if (!m_options.text_decoder->decode(image_tokens, answer)) {
                result.ok = false;
                // the vision encoder succeeded while the text model had
                // nothing to say: the reason is the one of the decoder.
                result.error = m_options.text_decoder->last_error();
                result.text.clear();
                m_failed.fetch_add(1);
            }
            else {
                result.text = answer;
                result.class_id = -1;
                result.score = 0.0f;
                m_runs.fetch_add(1);
            }

            result.duration_us = std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now() - begin).count();
            m_borrowed_us.fetch_add(result.duration_us);
            deliver(result);
            return;
        }

        if (!decode_answer(output_names, raw_outputs, result)) {
            // the answer could not be decoded: the run itself succeeded,
            // but there is no verdict.
            result.ok = false;
            result.error = "the output of the model could not be decoded";
            m_failed.fetch_add(1);
        }
        else {
            m_runs.fetch_add(1);
        }

        // the cores are given back BEFORE the callback of the
        // application: the callback must not delay the detectors.
        lease.reset();

        result.duration_us = std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now() - begin).count();
        m_borrowed_us.fetch_add(result.duration_us);

        deliver(result);
    }

    // -------------------------------------------------------------------
    // the REAL geometry of the model.
    // -------------------------------------------------------------------
    int vp_on_demand_infer_node::real_input_width() const {
        if (m_handle != nullptr) {
            const auto& shape = m_handle->input_shape();
            // the shape is NCHW: the width is the third dimension.
            if (shape.size() >= 3 && shape[2] > 0) {
                return static_cast<int>(shape[2]);
            }
        }
        return m_options.input_width;
    }

    int vp_on_demand_infer_node::real_input_height() const {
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
    // the DECODING of the answer.
    // -------------------------------------------------------------------
    //
    // the output of a classifier is a matrix of (1, classes): the answer
    // is the class with the highest score.  the output of a model that
    // produces a text (a vlm) is a tensor of floats: the answer is then
    // the raw numbers, and the application decodes them.
    // -------------------------------------------------------------------
    bool vp_on_demand_infer_node::decode_answer(const std::vector<std::string>& output_names,
                                                const std::vector<cv::Mat>& raw_outputs,
                                                vp_on_demand_result& result) const {
        if (raw_outputs.empty()) {
            return false;
        }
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
            return false;
        }

        // ------------------------------------------------------------------
        // the RAW outputs, ALWAYS kept.
        // ------------------------------------------------------------------
        //
        // whatever the kind is, the application gets the tensors of the
        // network: the decoded view (the class, the score, the text) is a
        // convenience of them, and an application that wants the vector
        // itself must not have to re-run the model.
        result.outputs.clear();
        result.outputs.reserve(raw_outputs.size());
        for (size_t i = 0; i < raw_outputs.size(); i++) {
            vp_on_demand_tensor tensor;
            if (i < output_names.size()) {
                tensor.name = output_names[i];
            }
            const cv::Mat& raw = raw_outputs[i];
            tensor.shape.assign(raw.size.p, raw.size.p + raw.dims);
            tensor.values.assign(raw.ptr<float>(), raw.ptr<float>() + raw.total());
            result.outputs.push_back(std::move(tensor));
        }
        result.output_kind = m_options.output_kind;

        // ------------------------------------------------------------------
        // the TEXT: it is the work of the generator of the application.
        // ------------------------------------------------------------------
        if (m_options.output_kind == vp_on_demand_infer_options::kOutputText) {
            if (!m_options.text_generator) {
                // there is no generator: the text cannot be produced, and a
                // silent empty text would look like an answer.
                result.class_id = -1;
                result.score = 0.0f;
                result.text.clear();
                return false;
            }
            // the ids of the output: the first output, as int64.
            std::vector<int64_t> output_ids;
            const cv::Mat& first = raw_outputs.front();
            const float* values = first.ptr<float>();
            output_ids.reserve(first.total());
            for (size_t k = 0; k < first.total(); k++) {
                output_ids.push_back(static_cast<int64_t>(values[k]));
            }
            result.text = m_options.text_generator(m_options.prompt_ids, output_ids);
            result.class_id = -1;
            result.score = 0.0f;
            return !result.text.empty();
        }

        // ------------------------------------------------------------------
        // the EMBEDDING: the vector is the answer, and there is NO class.
        // ------------------------------------------------------------------
        //
        // it is the fix of the silent nonsense: a 512 dimensional vector used
        // to be reduced to the index of its biggest number, that is a class
        // id that means NOTHING.
        if (m_options.output_kind == vp_on_demand_infer_options::kOutputEmbedding) {
            cv::Mat& first = const_cast<cv::Mat&>(raw_outputs.front());
            float* values = first.ptr<float>();
            const size_t count = first.total();
            result.class_id = -1;
            result.score = 0.0f;
            if (m_options.normalize_output && count > 0) {
                double sum = 0.0;
                for (size_t k = 0; k < count; k++) {
                    sum += static_cast<double>(values[k]) * values[k];
                }
                const double norm = std::sqrt(sum);
                if (norm > 0.0) {
                    for (size_t k = 0; k < count; k++) {
                        values[k] = static_cast<float>(values[k] / norm);
                    }
                    result.normalized = true;
                }
            }
            // the normalised vector is what the application receives.
            result.outputs.front().values.assign(values, values + count);
            return count > 0;
        }

        // ------------------------------------------------------------------
        // an UNKNOWN kind: it is refused, and not decoded as a classifier.
        // ------------------------------------------------------------------
        //
        // the historical decode is the classifier, and a kind that nobody
        // implements would then be answered with a class and a score that
        // look LEGAL: a wrong answer that says nothing.  the enumeration of
        // the public api is closed, so this is a programming error, and it
        // is reported as one.
        if (m_options.output_kind != vp_on_demand_infer_options::kOutputClassifier) {
            result.class_id = -1;
            result.score = 0.0f;
            result.error = "the output kind is not supported";
            return false;
        }

        cv::Mat output = raw_outputs[index];
        if (output.dims == 3 && output.size[2] == 1) {
            output = output.reshape(1, output.size[0]);
        }
        if (output.dims != 2 || output.rows < 1) {
            return false;
        }

        cv::Mat probabilities = output.row(0);
        if (m_options.softmax && probabilities.cols > 1) {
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
            return false;
        }

        result.class_id = best;
        result.score = score;
        if (static_cast<size_t>(best) < m_labels.size()) {
            result.text = m_labels[best];
        }
        return true;
    }

    // -------------------------------------------------------------------
    // the DELIVERY of the result.
    // -------------------------------------------------------------------
    void vp_on_demand_infer_node::deliver(const vp_on_demand_result& result) {
        if (!m_callback) {
            return;
        }
        try {
            m_callback(result);
        }
        catch (const std::exception& e) {
            VP_WARN(vp_utils::string_format(
                "[on_demand_%s] the callback threw an exception: %s",
                m_options.model_id.c_str(), e.what()));
        }
        catch (...) {
            VP_WARN(vp_utils::string_format(
                "[on_demand_%s] the callback threw an unknown exception",
                m_options.model_id.c_str()));
        }
    }

    // -------------------------------------------------------------------
    // the report.
    // -------------------------------------------------------------------
    std::string vp_on_demand_infer_node::report() const {
        return vp_utils::string_format(
            "  the episodic model '%s': %lld run(s), %lld refused request(s), "
            "%lld failure(s), %lld us of borrowed cores",
            m_options.model_id.c_str(),
            (long long)m_runs.load(), (long long)m_refused.load(),
            (long long)m_failed.load(), (long long)m_borrowed_us.load());
    }
}
