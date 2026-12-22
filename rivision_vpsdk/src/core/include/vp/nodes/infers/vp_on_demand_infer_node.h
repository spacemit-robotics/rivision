#pragma once

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <deque>
#include <functional>
#include <map>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include <opencv2/core.hpp>

#include "vp/nodes/vp_detection_slot.h"
#include "vp/nodes/vp_detection_consumer.h"
#include "vp/nodes/vp_model_registry.h"
#include "vp/nodes/vp_infer_constants.h"
#include "vp/nodes/vp_core_gate.h"
#include "vp/nodes/infers/vp_text_decoder.h"
#include "vp/utils/vp_blob_builder.h"

/*
* ############################################################################
* vp_on_demand_infer_node.h
*
* an EPISODIC model: a model that runs ONLY WHEN THE APPLICATION ASKS FOR
* IT, and that BORROWS the cores of the npu exclusively while it runs.
*
* ############################################################################
* WHY:
*
* a model that is fed by the frames of the cameras runs on EVERY frame, and
* the npu is busy all the time, whether the application needs the answer or
* not.  an episodic model is the opposite: it is idle most of the time,
* and it is expensive when it runs (a vision encoder of a vlm, a heavy
* recogniser, a second opinion model).
*
* THE TWO COSTS OF AN EPISODIC MODEL:
*
*   1. the SESSION of the model costs 500ms to create and 130ms to destroy
*      (measured on the board).  a model that is created and destroyed at
*      every run would spend most of its life being created.
*
*   2. the CORES of the npu are shared with the detectors that run
*      continuously: a heavy episodic model that runs while the detectors
*      run makes the two of them fight for the cores.
*
* THE SOLUTION:
*
*   - the session of the episodic model is RESIDENT: it is created once,
*     at the startup, and it is never recreated (the "hot start"),
*
*   - the episodic model BORROWS the cores of the npu EXCLUSIVELY while it
*     runs: it closes the shared gate, it waits for the submissions that
*     are in flight to be over (the requirement N2), it runs, and it opens
*     the gate again.
*
* THE BORROW IS BOUNDED:
*
* a borrower that hangs would stop the detectors FOREVER, and a product
* whose detectors are stopped is a product that sees nothing.  the borrow
* is therefore bounded by a deadline (vp_core_gate::vp_bounded_lease), and
* the cores are given back when the deadline is over.
*
* THE PICTURE:
*
* the episodic model runs on the picture of a frame of a camera.  the
* picture is the one that the detector has ALREADY copied to the host (at
* the resolution of the network of the detector), or the one of the camera
* when the episodic model watches the video directly.
*
* ############################################################################
*/
namespace vp_nodes {

    // the options of an episodic model.
    struct vp_on_demand_infer_options {
        // the id of the model: it is the KEY of the registry.
        std::string model_id;

        // the path of the onnx model.
        std::string model_path;

        // the configuration and the labels of the model.
        std::string model_config_path;
        std::string labels_path;

        // the size of the input of the network.
        int input_width = 640;
        int input_height = 640;

        // the number of the cameras that feed the model.
        int camera_count = 1;

        // ----------------------------------------------------------------
        // the RESERVED CORES of the model.
        // ----------------------------------------------------------------
        //
        // it is the number of the npu cores the model takes when it runs.
        // 0 means "the default of the sdk" (2 cores).
        //
        // the cores are SHARED with the detectors that run continuously: a
        // session that does not submit any work uses NO npu core at all
        // (measured on the board).  the cores are therefore never wasted
        // while the episodic model is idle.
        int reserved_cores = 0;

        // ----------------------------------------------------------------
        // the TIME LIMIT of a borrow of the cores, in milliseconds.
        // ----------------------------------------------------------------
        //
        // it is the maximum duration of ONE run of the model.  when the
        // run is longer, the cores are given back to the detectors.
        //
        // 0 means "the default of the sdk" (5000ms).
        int borrow_timeout_ms = 0;

        // the PRIORITY of the borrow: it is the order in which the
        // episodic models compete for the cores (the gap G-18).
        int borrow_priority = 0;

        // the preprocessing.
        float scale = 1 / 255.0f;
        cv::Scalar mean = vp_normalization::no_mean();
        cv::Scalar std = vp_normalization::no_std();
        bool swap_rb = true;

        // ----------------------------------------------------------------
        // the KIND of the output, and how it is decoded.
        // ----------------------------------------------------------------
        //
        // it is the vpsdk::OutputKind of the public api, translated here
        // so that the engine does not include a public header.
        //
        // 0 = classifier, 1 = embedding, 2 = text.
        static constexpr int kOutputClassifier = 0;
        static constexpr int kOutputEmbedding = 1;
        static constexpr int kOutputText = 2;
        int output_kind = kOutputClassifier;

        // true when an embedding is L2 normalised by the node.
        bool normalize_output = false;

        // ----------------------------------------------------------------
        // the TEXT GENERATOR of a text model.
        // ----------------------------------------------------------------
        //
        // it is the seam of the public api: the sdk calls it with the ids
        // of the prompt and of the output, and it returns the text.
        //
        // the sdk has NO tokenizer and NO llama: the application (or the
        // library that links llama.cpp) provides the decoding, and the sdk
        // only carries the ids and the text.
        //
        // it is empty for a model that is not a text one.
        std::function<std::string(const std::vector<int64_t>& prompt_ids,
                                  const std::vector<int64_t>& output_ids)>
            text_generator;

        // the ids of the PROMPT of a text model, empty when it has none.
        std::vector<int64_t> prompt_ids;

        // the maximum number of the tokens that the text generator may
        // produce: 0 means "the default of the generator".
        int text_max_tokens = 0;

        // ----------------------------------------------------------------
        // the EMBEDDED TEXT DECODER (the second half of a vlm).
        // ----------------------------------------------------------------
        //
        // it is the llama.cpp of the sdk: when it is set, the node OWNS the
        // decode of the answer, and the seam above (text_generator) is not
        // used.
        //
        // WHY THE NODE OWNS IT (see vp_text_decoder.h): the decode is a cpu
        // work of SECONDS, and it happens AFTER the borrow of the cores is
        // given back.  the node is the only one that knows where the borrow
        // ends, so it is the only one that can start the decode at the right
        // moment.
        //
        // it is null for a model that is not a vlm (the historical case).
        std::shared_ptr<vp_text_decoder> text_decoder;

        // the backend and its configuration.
        vp_infer_backend_type backend_type = vp_infer_backend_type::ONNXRUNTIME;
        vp_infer_backend_config backend_config;

        // the limit of the cores of the npu.
        int max_cores = 0;
        int model_priority = 0;

        // true when the output of the model is a set of logits: the softmax
        // is applied before the best class is chosen.
        bool softmax = true;

        // the GATE of the cores: it is the SHARED gate of the pipeline.
        //
        // the detectors of the pipeline hold it too, and they stop
        // submitting while it is closed.
        vp_core_gate_ptr gate;
    };

    // ONE output tensor of a network, as the engine returns it.
    //
    // it is the internal twin of vpsdk::Tensor: the engine has no public
    // header, and the sdk translates it at the boundary of the api.
    struct vp_on_demand_tensor {
        // the name of the output, as the model declares it.
        std::string name;

        // the shape of the tensor, as the engine reported it.
        std::vector<int64_t> shape;

        // the elements, in the order of the memory (row major).
        std::vector<float> values;
    };

    // the RESULT of a run of an episodic model.
    struct vp_on_demand_result {
        // true when the run succeeded.
        bool ok = false;

        // the reason of the failure, empty when the run succeeded.
        std::string error;

        // the id of the model that ran.
        std::string model_id;

        // the camera the run was made on.
        int channel = -1;

        // the index of the frame the run was made on.
        int frame_index = -1;

        // the timestamp of the frame, in microseconds.
        uint64_t pts_us = 0;

        // the time the run took, in microseconds (the borrow included: it
        // is the time the detectors were stopped).
        int64_t duration_us = 0;

        // ----------------------------------------------------------------
        // the RAW outputs of the network.
        // ----------------------------------------------------------------
        //
        // ONE entry per output tensor of the model, in the order of the
        // engine, with the name and the shape the engine reported.
        //
        // IT IS THE ANSWER OF EVERY MODEL: the classifier decodes the
        // first one into a class and a score, the embedding keeps the
        // vector, the text keeps the ids.  it is empty when the model
        // produced nothing.
        std::vector<vp_on_demand_tensor> outputs;

        // true when the embedding was L2 normalised by the node.
        bool normalized = false;

        // the ANSWER of the model.
        //
        // for a classifier, it is the name of the class and the score.
        // for a model that has no class, it is the raw text of the output.
        std::string text;

        // the class id of the answer, -1 when the model has no class.
        int class_id = -1;

        // the score of the answer, in [0, 1].
        float score = 0.0f;

        // the kind of the answer: 0 = classifier, 1 = embedding, 2 = text.
        int output_kind = 0;
    };

    // the callback that receives the result of a run.
    using vp_on_demand_callback = std::function<void(const vp_on_demand_result&)>;

    // ONE named input of an episodic model, as the node consumes it.
    //
    // it is the internal twin of vpsdk::TensorInput: the values are typed
    // here (int64 for the ids, float for the picture), and the backend
    // binds them by name.
    struct vp_on_demand_named_input {
        std::string name;
        std::vector<int64_t> shape;
        // the float values (the picture, the embeddings).
        std::vector<float> values;
        // the int64 values (the ids, the mask): used when is_int64.
        std::vector<int64_t> int_values;
        bool is_int64 = false;

        // the number of the elements.
        size_t count() const {
            return is_int64 ? int_values.size() : values.size();
        }

        // the pointer to the elements, typed.
        const void* data() const {
            return is_int64
                ? static_cast<const void*>(int_values.data())
                : static_cast<const void*>(values.data());
        }
    };

    // the REQUEST of a run.
    //
    // it carries the picture the model must work on.  the picture is the
    // one that the detector has ALREADY copied to the host: the episodic
    // model does not read the camera a second time.
    struct vp_on_demand_request {
        // the camera the run is for.
        int channel = -1;

        // the index of the frame.
        int frame_index = -1;

        // the timestamp of the frame, in microseconds.
        uint64_t pts_us = 0;

        // the picture the model works on.
        cv::Mat picture;

        // ----------------------------------------------------------------
        // the explicit INPUTS, when the application gives them.
        // ----------------------------------------------------------------
        //
        // they are the whole input of the model, bound by name: the text
        // tower of a clip takes input_ids and attention_mask, and a single
        // picture cannot express that.
        //
        // when the list is NOT empty, the picture is IGNORED.
        std::vector<vp_on_demand_named_input> inputs;
    };

    class vp_on_demand_infer_node: public vp_detection_consumer {
    public:
        vp_on_demand_infer_node(const std::string& node_name,
                                const vp_on_demand_infer_options& options,
                                vp_on_demand_callback callback = nullptr);
        ~vp_on_demand_infer_node();

        // ----------------------------------------------------------------
        // ASK for a run.
        // ----------------------------------------------------------------
        //
        // it does NOT block: the request is queued, and the run happens in
        // the worker of the node.  the application goes on.
        //
        // it returns false when the request was refused (the model is not
        // usable, a run is already pending, the queue is full).
        bool request(const vp_on_demand_request& request);

        // the same thing, with the identity of the frame only: the node
        // then reads the picture of the frame itself.
        bool request(int channel, int frame_index, uint64_t pts_us,
                     const cv::Mat& picture);

        // ----------------------------------------------------------------
        // the CALLBACK of the detector.
        // ----------------------------------------------------------------
        //
        // it is called by the detector, from ITS decode thread: the call
        // must be QUICK, and it only KEEPS the picture that the detector
        // worked on.
        //
        // IT DOES NOT START A RUN:
        //
        // the runs are started by the application (Pipeline::run_on_demand_model)
        // or by the on demand triggers of the configuration.  this callback
        // only makes sure that the node HAS a picture to work on when the
        // run is asked.
        //
        // the episodic model runs on the picture that the detector worked
        // on (the host copy at the resolution of its network): the
        // episodic model does not read the camera a second time.
        void on_detection(const vp_detection_slot::vp_detection_result& result,
                          const cv::Mat& picture) override;

        // ----------------------------------------------------------------
        // the PICTURE that the node would use for a run.
        // ----------------------------------------------------------------
        //
        // it is the picture that the detector handed over most recently
        // for that camera.
        cv::Mat last_picture(int channel) const;

        // ----------------------------------------------------------------
        // the runtime state.
        // ----------------------------------------------------------------

        // true when a run is waiting or running.
        bool pending() const {
            return m_pending.load() > 0;
        }

        // the number of the runs that were really executed.
        int64_t run_count() const {
            return m_runs.load();
        }

        // the number of the runs that were REFUSED (the queue was full).
        int64_t refused_count() const {
            return m_refused.load();
        }

        // the number of the runs that FAILED.
        int64_t failed_count() const {
            return m_failed.load();
        }

        // the total time the cores were borrowed, in microseconds: it is
        // the time the detectors were stopped.
        int64_t borrowed_us() const {
            return m_borrowed_us.load();
        }

        // the report of the node.
        std::string report() const;

        // stop the worker of the node and wait for it.
        void stop();

    private:
        // the worker: it takes the requests, it borrows the cores, it runs
        // the model and it gives the cores back.
        void worker_loop();

        // run ONE request.
        void run_one(vp_on_demand_request& request);

        // the answer of the model, decoded by the KIND of the output.
        //
        // it fills the raw outputs (always) and then the decoded view of
        // them, according to m_options.output_kind:
        //
        //   - classifier: the softmax (when asked) and the argmax, in
        //     class_id / score / text,
        //   - embedding: the vector is kept as it is, and it is L2
        //     normalised when m_options.normalize_output is true,
        //   - text: the ids are given to the text generator, and its text
        //     is result.text.
        bool decode_answer(const std::vector<std::string>& output_names,
                           const std::vector<cv::Mat>& raw_outputs,
                           vp_on_demand_result& result) const;

        // the TEXT of a text model: the ids of the outputs go to the
        // generator of the application, with the ids of the prompt.
        //
        // it returns an empty string when the model has no generator: the
        // ids are then still in result.outputs, and the application
        // decodes them itself.
        std::string generate_text(const std::vector<cv::Mat>& raw_outputs) const;

        // ----------------------------------------------------------------
        // the REAL geometry of the model.
        // ----------------------------------------------------------------
        //
        // it is the size of the input of the MODEL FILE, and not the one
        // that the application declared: the provider of the npu ENFORCES
        // the shape that the model declares, and a wrong shape makes it
        // fail FATALLY.
        int real_input_width() const;
        int real_input_height() const;

        // the DELIVERY of the result to the callback.
        //
        // it is called from the worker of the node, and the callback of the
        // application must return QUICKLY.
        void deliver(const vp_on_demand_result& result);

        vp_on_demand_infer_options m_options;

        // the callback that receives the result of the run.
        vp_on_demand_callback m_callback;

        // the handle of the model: it holds the session of the npu.
        vp_model_handle_ptr m_handle;

        // the labels of the classes of the model.
        std::vector<std::string> m_labels;

        // the builder of the tensor of the model.
        vp_utils::vp_blob_builder m_blob_builder;

        // the requests that wait.
        std::deque<vp_on_demand_request> m_queue;
        mutable std::mutex m_queue_mutex;
        std::condition_variable m_queue_cv;

        // the LAST picture that the detector handed over, per camera.
        //
        // it is the picture that a run would work on when the application
        // asks for a run without giving a picture.
        mutable std::mutex m_picture_mutex;
        std::map<int, cv::Mat> m_last_pictures;

        // the worker of the node.
        std::thread m_worker;
        std::atomic<bool> m_stop {false};

        // the number of the requests that wait or run.
        std::atomic<int> m_pending {0};

        // the counters.
        std::atomic<int64_t> m_runs {0};
        std::atomic<int64_t> m_refused {0};
        std::atomic<int64_t> m_failed {0};
        std::atomic<int64_t> m_borrowed_us {0};
    };
}
