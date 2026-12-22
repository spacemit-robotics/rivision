#pragma once

/*
* ############################################################################
* vpsdk_types.h
*
* the DATA TYPES of the public API of the sdk.
*
* WHY THEY ARE HERE AND NOT IN THE PIPELINE HEADER:
*
* the types are the CONTRACT between the sdk and the application: they are
* the vocabulary of the results, the vocabulary of the configuration and the
* vocabulary of the errors.  they do not depend on the pipeline, and the
* pipeline does not depend on them either: a header that includes the types
* does NOT pull the engine in.
*
* they are PLAIN DATA: no cv::Mat, no vp_frame_meta, no pointer to the
* internals of the engine.  an application that receives a detection can
* serialise it, put it in a queue, send it to another process or store it,
* without knowing anything about the framework that produced it.
* ############################################################################
*/

#include "vpsdk/vpsdk_export.h"

#include <cstdint>
#include <functional>
#include <memory>
#include <stdexcept>
#include <string>
#include <vector>

namespace vpsdk {

    // ---------------------------------------------------------------------
    // the ERROR of the sdk.
    // ---------------------------------------------------------------------
    //
    // the sdk never throws the exceptions of the engine: the internals of
    // the engine use its own hierarchy (vp_excepts::vp_invalid_calling_error
    // and its friends), and the application must not have to know it.
    //
    // every failure of the public API is reported with this ONE exception,
    // and the message says what happened.
    //
    // ---------------------------------------------------------------------
    // THE TAXONOMY OF THE ERRORS (the code of the error).
    // ---------------------------------------------------------------------
    //
    // the MESSAGE is for the human (the log of the deployment), and the CODE
    // is for the PROGRAM (the application that reacts to the failure
    // without parsing the text of the message).
    //
    // WHY IT EXISTS:
    //
    // an application that must decide what to do with a failure has no
    // other choice than to compare the text of the message:
    //
    //     catch (const vpsdk::Error& e) {
    //         if (std::string(e.what()).find("no camera") != std::string::npos) {
    //             ...
    //
    // and that is FRAGILE: the message is not a contract, it is a text
    // that a translation, a refactoring or a fix of the grammar breaks
    // silently.  the code IS a contract.
    //
    // IT IS ADDITIVE:
    //
    // the code has a DEFAULT (Unknown), and the application that does not
    // use the codes behaves exactly as before: the message is still the
    // one it was, and the exception is still the one it catches.
    enum class ErrorCode {
        // the failure is not classified: it is the default, and it is
        // what an application that does not know the taxonomy sees.
        Unknown = 0,

        // ----------------------------------------------------------------
        // the CONFIGURATION is broken.
        // ----------------------------------------------------------------
        //
        // the failure was found when the pipeline was BUILT, and the
        // application MUST fix its configuration: retrying is pointless.
        InvalidConfiguration = 1,

        // ----------------------------------------------------------------
        // the HARDWARE (the decoder, the encoder, the device) is not
        // available.
        // ----------------------------------------------------------------
        //
        // the failure is about the MACHINE and not about the program: it
        // is the one that is worth a RETRY (the decoder of the board was
        // busy, the media sdk was not ready).
        HardwareUnavailable = 2,

        // ----------------------------------------------------------------
        // the MODEL could not be loaded.
        // ----------------------------------------------------------------
        //
        // the path is wrong, the file is not an onnx, the provider of the
        // npu is missing.  a retry does not help, but a DIFFERENT model
        // does.
        ModelLoadFailed = 3,

        // ----------------------------------------------------------------
        // the pipeline is in the WRONG STATE for the operation.
        // ----------------------------------------------------------------
        //
        // the pipeline was stopped, it was never started, or the
        // operation is not allowed in the current state.
        InvalidState = 4,

        // ----------------------------------------------------------------
        // the ARGUMENT of a method is wrong.
        // ----------------------------------------------------------------
        //
        // the channel does not exist, the id of the model is unknown, the
        // picture is empty.
        InvalidArgument = 5,

        // ----------------------------------------------------------------
        // the RESOURCE (the memory, the dma, the slots of the npu) is
        // exhausted.
        // ----------------------------------------------------------------
        //
        // the cma of the board is full, the pool of the device is
        // exhausted.  it is the failure that a deployment sees when it
        // asks for too many cameras.
        ResourceExhausted = 6,

        // ----------------------------------------------------------------
        // the TIMEOUT: an operation took more time than it was allowed to.
        // ----------------------------------------------------------------
        Timeout = 7,

        // ----------------------------------------------------------------
        // the pipeline is NOT RUNNING and the operation needs it.
        // ----------------------------------------------------------------
        NotRunning = 8,
    };

    class VPSDK_API Error : public std::runtime_error {
    public:
        explicit Error(const std::string& message)
            : std::runtime_error(message), m_code(ErrorCode::Unknown) {}

        Error(const std::string& message, ErrorCode code)
            : std::runtime_error(message), m_code(code) {}

        // the code of the error: it is what the application switches on.
        ErrorCode code() const noexcept { return m_code; }

        // a stable, machine readable NAME of the code.
        //
        // it is a NAME and not a number because the numbers are an
        // implementation detail that may change, and the name is what a
        // log of a deployment carries.
        const char* code_name() const noexcept;

    private:
        ErrorCode m_code;
    };

    // the NAME of a code, for the logs and for the reports.
    VPSDK_API const char* error_code_name(ErrorCode code) noexcept;

    // ---------------------------------------------------------------------
    // the GEOMETRY of a box.
    // ---------------------------------------------------------------------
    //
    // the coordinates are in the coordinate space of the PICTURE of the
    // camera (the original geometry of the stream, NOT the geometry of the
    // input of the network): the application can draw the box on the frame
    // it received, without any scaling.
    struct VPSDK_API Box {
        int x = 0;
        int y = 0;
        int width = 0;
        int height = 0;

        // the right edge of the box (x + width).
        int right() const { return x + width; }
        // the bottom edge of the box (y + height).
        int bottom() const { return y + height; }
        // the area of the box, in pixels.
        long area() const {
            return static_cast<long>(width) * static_cast<long>(height);
        }
    };

    // ---------------------------------------------------------------------
    // a PICTURE that the sdk gives to the application.
    // ---------------------------------------------------------------------
    //
    // it is the counterpart of ImageView (a picture that the application
    // pushes): the pixels are OWNED by the sdk and by the value, and they
    // are in BGR24, 3 bytes per pixel.
    //
    // it is what the evidence of a trigger is: the exact frame that fired
    // the alarm, so that the application can save it, annotate it or send
    // it, without opening the camera a second time (a second read gives the
    // frame of NOW, and not the one of the event).
    struct VPSDK_API ImageBuffer {
        // the pixels, row by row, `stride` bytes per row.
        std::vector<uint8_t> data;

        // the geometry of the picture, in pixels.
        int width = 0;
        int height = 0;

        // the number of the bytes of a row.
        //
        // it is width * 3 for a packed picture, and it can be larger (the
        // rows of a scaled conversion are aligned).
        int stride = 0;

        // the timestamp of the picture, in microseconds.
        uint64_t pts_us = 0;

        // the index of the frame it was made on.
        int frame_index = -1;

        // true when the picture was INFERRED and not read from the frame.
        //
        // it is false when the evidence is the exact frame of the camera,
        // and true when the sdk could not read it (the frame of the device
        // was gone) and fell back on the picture at the resolution of the
        // network.  the application that shows the evidence to a human
        // must know that it is not the full picture.
        bool approximate = false;

        bool empty() const { return data.empty() || width <= 0 || height <= 0; }
    };

    // ---------------------------------------------------------------------
    // ONE detection.
    // ---------------------------------------------------------------------
    //
    // it is the sdk's version of a vp_frame_target, without the parts that
    // only make sense inside the engine (the tracks of the tracker, the
    // sub targets, the embeddings).
    struct VPSDK_API Detection {
        // the geometry of the box, in the coordinate space of the picture
        // of the camera.
        Box box;

        // the id of the class of the object (the id of the label).
        int class_id = -1;

        // the confidence of the detection, in [0, 1].
        float score = 0.0f;

        // the name of the class ("person", "car", ...).
        //
        // it is empty when the model has no label file: the application
        // must then use the class_id and its own table of labels.
        std::string label;

        // the id of the track the object belongs to, -1 when the pipeline
        // has no tracker.
        int track_id = -1;

        // true when the detection belongs to the FRAME that the result
        // carries, false when it belongs to an EARLIER frame (the result is
        // reused for the frames that were not detected).
        //
        // WHY IT MATTERS:
        //
        // an asynchronous detection decouples the rate of the video from
        // the rate of the detection: the boxes that are drawn on a frame
        // may come from the frame that came before.  an application that
        // counts the objects of the frames must not count the same object
        // twice: this flag tells it that the boxes are older.
        bool stale = false;

        // ----------------------------------------------------------------
        // the SECONDARY LABELS of the detection.
        // ----------------------------------------------------------------
        //
        // they are the verdicts of the models that eat the BOXES of this
        // one (the cascade): the colour of a vehicle, the type of a plate,
        // the attributes of a person.
        //
        // they are EMPTY when the detection comes from a model that has no
        // cascade behind it: the field is additive, and an application that
        // does not use a cascade behaves exactly as before.
        //
        // they are PARALLEL to the three vectors: the label i belongs to
        // the class id i and to the score i.
        std::vector<int> secondary_class_ids;
        std::vector<float> secondary_scores;
        std::vector<std::string> secondary_labels;
    };

    // ---------------------------------------------------------------------
    // the RESULT of a detection.
    // ---------------------------------------------------------------------
    //
    // it is delivered to the application by the callback of the pipeline.
    struct VPSDK_API FrameResult {
        // the id of the camera the result belongs to.
        //
        // it is the index of the camera in the configuration of the
        // pipeline: the application knows the camera by that index.
        int channel = -1;

        // the id of the MODEL that produced the result.
        //
        // it is empty when the camera watches a single model: the
        // application that does not use several models on the same camera
        // does not need it.
        //
        // IT IS WHAT TELLS THE RESULTS APART when a camera watches
        // SEVERAL models: the results of the two models are delivered to
        // the SAME callback, and the model id is what separates them.
        std::string model_id;

        // the index of the frame of the camera the detection was made on.
        int frame_index = -1;

        // the geometry of the picture of the camera, in pixels.
        int width = 0;
        int height = 0;

        // the timestamp of the frame the detection was made on, in
        // microseconds since the epoch of the steady clock.
        //
        // it is the same clock as the one of Pipeline::uptime_ms(): the
        // application can compute the age of the result.
        uint64_t pts_us = 0;

        // the time between the dispatch of the frame and the publication of
        // its results, in microseconds.
        //
        // it is the LATENCY of the detection: the boxes of the result are
        // drawn on a picture that is that much older.
        int64_t latency_us = 0;

        // the detections themselves.
        std::vector<Detection> detections;

        // true when the result holds the detections of a frame that is NOT
        // the one that is being published (the reused detections).
        bool reused = false;
    };

    // the callback that receives the results of the detections.
    //
    // it is called from the thread of the detection: it must return QUICKLY,
    // and it must not block.  a slow callback slows the detection down, and
    // a slow detection slows the whole pipeline down.
    //
    // it must also be THREAD SAFE: the results of EVERY model of the
    // pipeline are delivered on ONE SINGLE thread (the watcher of the
    // pipeline), so the results and the triggers never race with each
    // other.  the ONLY callback that runs on another thread is the
    // callback of the episodic models (OnDemandCallback), and it is the
    // application that must synchronise the two.
    //
    // it must NOT call the methods of the pipeline that take the locks of
    // the pipeline (stats(), camera_status(), report(), ...): a callback
    // that calls them may deadlock against the thread that publishes the
    // results.
    //
    // it must NOT destroy the pipeline: it is called from a thread of the
    // pipeline, and the destruction of the pipeline waits for that thread.
    using ResultCallback = std::function<void(const FrameResult&)>;

    // ---------------------------------------------------------------------
    // the TRIGGER.
    // ---------------------------------------------------------------------
    //
    // a trigger is a CONDITION on the detections, and it is the way an
    // application reacts to an EVENT instead of to a stream.
    //
    // WHY IT EXISTS:
    //
    // the callback of the results (ResultCallback) delivers EVERY result,
    // and the application must then decide what matters to it.  a trigger
    // moves that decision INTO the sdk: the application declares WHAT it
    // waits for ("a person on the camera 2, with a score above 0.6"), and
    // the sdk delivers only the results that match.
    //
    // IT IS THE RIGHT TOOL FOR:
    //
    //   - an alarm: "a person enters the zone of the camera 3",
    //   - a recording: "a car passes, save the 10 seconds around it",
    //   - a second stage: "when a truck is detected, run the plate model",
    //   - a rate limit of the ALERTS: "at most one alarm per camera per
    //     minute", which is the DEBOUNCE of the trigger.
    //
    // THE DEBOUNCE:
    //
    // a condition that stays true (a person that stands in front of the
    // camera) would fire on every frame.  the debounce is the minimum
    // number of milliseconds between two firings of the SAME trigger: it
    // is what makes the trigger an EVENT and not a state.
    //
    // ---------------------------------------------------------------------
    struct VPSDK_API TriggerConfig {
        // the id of the trigger: it is the key of the subscription, and it
        // appears in the report.
        std::string id;

        // the cameras the trigger watches.
        //
        // an EMPTY list means "every camera of the pipeline": it is the
        // "watch every channel" mode, and it is what a trigger that looks
        // for an event anywhere in the site wants.
        std::vector<int> channels;

        // the MODELS the trigger watches.
        //
        // an EMPTY list means "every model": it is the "watch every model"
        // mode.
        //
        // WHY IT IS NEEDED:
        //
        // the results of the several models arrive at the SAME callback,
        // and a trigger that does not filter on the model would fire on
        // the results of ALL of them.  a trigger that waits for a person
        // detected by the "guard" model must NOT fire on the results of
        // the "detector" model, even when that model also detects
        // persons.
        std::vector<std::string> model_ids;

        // the id of the class the trigger waits for ("person").
        //
        // it is EMPTY when the trigger does not care about the class: the
        // condition is then only the score.
        std::string label;

        // the minimum score of a detection, in [0, 1].
        float min_score = 0.0f;

        // the minimum number of detections that match, in ONE result.
        //
        // 1 means "one detection is enough".  a higher value means "the
        // event is a GROUP: three people in the same frame".
        int min_detections = 1;

        // the minimum number of milliseconds between two firings of this
        // trigger.
        //
        // 0 means "no debounce": the trigger fires on every matching
        // result.
        int debounce_ms = 1000;

        // ----------------------------------------------------------------
        // capture the PICTURE of the frame that fires.
        // ----------------------------------------------------------------
        //
        // false (the default): the event carries the result only, and the
        // application has the boxes and the geometry.
        //
        // true: the event ALSO carries the pixels of the frame (TriggerEvent
        // ::picture), read from the frame the detection was made on.
        //
        // WHY IT IS OPT IN:
        //
        // the picture at the full resolution of the camera is a copy of
        // several megabytes on the host, and it is made on the thread of the
        // detection: a deployment that only counts the events must not pay
        // it, and one that shows the evidence asks for it.
        //
        // THE HONESTY OF THE PICTURE: when the device frame cannot be read
        // any more, the sdk falls back on the picture at the resolution of
        // the network, and ImageBuffer::approximate says so.  a silent
        // fallback would make the application believe it holds the exact
        // frame.
        bool capture_picture = false;
    };

    // ---------------------------------------------------------------------
    // the ON DEMAND TRIGGER.
    // ---------------------------------------------------------------------
    //
    // it is a trigger that STARTS A RUN of an episodic model.
    //
    // WHY IT IS A SEPARATE TYPE AND NOT A FLAG OF TriggerConfig:
    //
    // the two triggers do DIFFERENT things:
    //
    //   - a TriggerConfig DELIVERS an event to the application.  the
    //     application then decides what to do with it.  it must be quick,
    //     and it must not block.
    //
    //   - an OnDemandTriggerConfig STARTS A RUN of a model.  the run takes
    //     the cores of the npu exclusively, it lasts hundreds of
    //     milliseconds, and the detectors STOP while it lasts.  the
    //     application is NOT called: the pipeline does the work.
    //
    // mixing the two would hide a cost that the deployment must see: a
    // trigger that stops the detectors must have a debounce, and the
    // debounce of a run is a bound of the duty cycle of the cores.
    struct VPSDK_API OnDemandTriggerConfig {
        // the id of the trigger: it is the key of the subscription, and it
        // appears in the report.
        std::string id;

        // the id of the EPISODIC MODEL that the trigger starts.
        //
        // it must be the id of a model whose ModelConfig::on_demand is
        // true.
        std::string model_id;

        // the id of the model whose results the trigger WATCHES.
        //
        // it is EMPTY when the trigger watches every model: the trigger
        // then fires on the results of any model of the pipeline.
        //
        // WHY IT EXISTS:
        //
        // the results of the several models arrive at the same place, and a
        // trigger that does not filter on the model would fire on the
        // results of all of them.  a trigger that waits for a person
        // detected by the "guard" model must not fire on the results of
        // the "yard" model.
        std::string watched_model_id;

        // the cameras the trigger watches.
        //
        // an EMPTY list means "every camera of the pipeline".
        std::vector<int> channels;

        // the id of the class the trigger waits for ("person").
        //
        // it is EMPTY when the trigger does not care about the class: the
        // condition is then only the score.
        std::string label;

        // the minimum score of a detection, in [0, 1].
        float min_score = 0.0f;

        // the minimum number of detections that match, in ONE result.
        int min_detections = 1;

        // the minimum number of milliseconds between two runs of this
        // trigger.
        //
        // IT IS THE BOUND OF THE DUTY CYCLE:
        //
        //     duty <= run_time / cooldown
        //
        // a trigger without a debounce fires on EVERY matching frame, and
        // the episodic model then runs continuously: the detectors are
        // stopped for ever, and the product sees nothing.
        //
        // it is the rule that makes the exclusive borrow of the cores
        // SAFE.
        //
        // THE DEBOUNCE IS PER CAMERA: each camera of the trigger has its
        // own window, and the firing of one camera does not lock the
        // others out.  see global_debounce_ms for the bound of the TOTAL.
        int debounce_ms = 5000;

        // the minimum number of milliseconds between two firings of this
        // trigger, ANY camera: it is the bound of the TOTAL duty cycle.
        //
        // 0 (the default) means "the same as debounce_ms": the total is
        // then bounded by one run per debounce window, exactly the
        // behaviour of a single global window, and the per-camera windows
        // only decide WHICH camera gets it.
        //
        // WHY IT IS SEPARATE:
        //
        // debounce_ms alone cannot bound the total once it is per camera:
        // twelve cameras with twelve windows of their own would run twelve
        // times in a window.  this field is the ceiling that keeps the
        // detectors alive, and the per-camera windows are the fairness
        // under it.
        int global_debounce_ms = 0;

        // the maximum number of runs of this trigger in a window of the
        // global debounce, with a round robin among the cameras.
        //
        // 0 (the default): no quota, the cameras are served in the order
        // they arrive, and the global gate decides.
        //
        // n > 0: at most n runs per window, and a camera that has not run
        // in the window is PREFERRED over one that has.
        //
        // WHAT IT DOES AND DOES NOT BUY (measured on the board):
        //
        // it decides WHICH camera is served next, not HOW MANY can be
        // served.  the number is bounded by the capacity of the episodic
        // model (about twenty runs per minute for a 0.5B vlm on the k3),
        // and a quota cannot raise it.  with twelve cameras at that
        // capacity some cameras are still not served in a window, and the
        // report shows them as fires=0 with a high refused count.
        //
        // it is therefore a fairness hint, NOT a guarantee of coverage.
        int max_runs_per_window = 0;

        // the priority of the trigger, higher first.
        //
        // WHEN IT MATTERS: several triggers compete for the same episodic
        // model, and the capacity is the limit.  the triggers are then
        // evaluated in the order of their priority (and, among equals, in
        // the order of the configuration), so an alarm on an intrusion is
        // asked before a survey of an empty yard.
        //
        // WHAT IT DOES NOT DO: it does not create capacity.  a low
        // priority trigger is not starved forever -- the global gate of
        // the model is shared -- but it is served later.
        int priority = 0;
    };

    // the EVENT of a trigger.
    //
    // it carries the result that matched, so that the application does not
    // have to keep it.
    struct VPSDK_API TriggerEvent {
        // the id of the trigger that fired.
        std::string trigger_id;

        // the camera the event happened on.
        int channel = -1;

        // the result that matched.
        FrameResult result;

        // ----------------------------------------------------------------
        // the PICTURE of the frame that fired.
        // ----------------------------------------------------------------
        //
        // it is filled ONLY when the trigger asks for it
        // (TriggerConfig::capture_picture): an event that carries several
        // megabytes of pixels for every firing would be a waste for the
        // deployment that only counts them.
        //
        // it is the EXACT frame the detection was made on (the full
        // resolution of the camera), and it is approximate (the
        // ImageBuffer::approximate flag) when only the picture of the
        // network could be read.
        ImageBuffer picture;
    };

    // the callback of a trigger.
    //
    // it is called from the thread of the detection, like the callback of
    // the results: it must return QUICKLY.
    //
    // a trigger that fires is NOT counted in the results of the pipeline:
    // the counters of the results count every result, and the trigger is a
    // FILTER on top of them.
    //
    // THREAD SAFETY: the same contract as the callback of the results: it
    // must be thread safe, it must not block, and it must not call the
    // methods of the pipeline that take its locks.
    //
    // it runs on the SAME thread as the callback of the results (the
    // watcher of the pipeline): the triggers are evaluated right before
    // the callback of the results is called.
    using TriggerCallback = std::function<void(const TriggerEvent&)>;

    // ---------------------------------------------------------------------
    // ONE output tensor of a model.
    // ---------------------------------------------------------------------
    //
    // it is the raw output of a network, as a flat vector of floats plus
    // the shape it had.
    //
    // WHY IT EXISTS:
    //
    // the sdk used to report the answer of a model as a class and a score
    // ONLY, and that is the answer of a CLASSIFIER.  A MODEL THAT PRODUCES A
    // VECTOR (an embedding) or a SEQUENCE (a text) has no class, and its
    // answer was destroyed by the argmax of the classifier path: the 512
    // numbers of a clip vision tower became "class 442, score 0.0039".
    //
    // the tensor is the answer that every model can produce, and the
    // class/score is the SPECIAL CASE of it (see OnDemandResult).
    struct VPSDK_API Tensor {
        // the name of the output, as the model declares it ("output0",
        // "image_embeds", ...).  it is empty when the model has no name.
        std::string name;

        // the shape of the tensor, as the engine reported it.
        //
        // it is the shape of the OUTPUT, and it is not normalised: a model
        // that outputs (1, 512) and a model that outputs (512) both give
        // their own shape, and the dimension of the vector is the product
        // of the elements.
        std::vector<int64_t> shape;

        // the elements, in the order of the memory (row major).
        std::vector<float> values;

        // the number of the elements.
        size_t size() const { return values.size(); }
        bool empty() const { return values.empty(); }
        const float* data() const { return values.data(); }
    };

    // ---------------------------------------------------------------------
    // WHAT A MODEL PRODUCES.
    // ---------------------------------------------------------------------
    //
    // the kind is declared in the configuration of the model
    // (ModelConfig::output_kind), and it decides how the sdk decodes the
    // raw outputs of the network.
    enum class OutputKind {
        // a classifier: the output is a set of logits (or probabilities),
        // and the answer is the best class and its score.
        //
        // it is the default, and the behaviour of the models of the product
        // is unchanged.
        Classifier = 0,

        // an embedding: the output is a VECTOR (the 512 numbers of a clip
        // tower), and the answer is the vector itself.
        //
        // NO argmax is applied: the vector is passed through unchanged (it
        // is L2 normalised when ModelConfig::normalize_output is true).
        Embedding = 1,

        // a text: the output is a SEQUENCE OF IDS, and the answer is the
        // text that the tokenizer of the application decodes them into.
        //
        // the sdk does NOT decode the ids: it has no tokenizer, and the
        // tokenizer belongs to the model bundle of the application.  the
        // ids are reported as a tensor of floats (the ids are exact in a
        // float32 up to 2^24), and TextGenerator (see vpsdk_config.h) is
        // the seam that turns them into text inside the sdk.
        Text = 2,
    };

    // the NAME of a kind, for the logs and the reports.
    VPSDK_API const char* output_kind_name(OutputKind kind) noexcept;

    // ---------------------------------------------------------------------
    // the NORMALISATION of the input of a model.
    // ---------------------------------------------------------------------
    //
    // the tensor of a picture is:
    //
    //     blob = ((pixel - mean) * scale) / std
    //
    // the three per channel values are in BGR order (the order of the
    // channels of the picture), and they are PLAIN NUMBERS: the public api
    // does not carry a cv::Scalar, and an application that uses the sdk
    // does not include the opencv.
    struct VPSDK_API Normalization {
        // the factor applied to every sample.
        //
        // THE DEFAULT IS THE HISTORICAL ONE (1/255), and NOT the identity:
        // the node used to hard code it, and a Normalization{} that meant
        // "multiply by 1" would give the model a tensor 255 times too
        // large.  a model that wants the identity says so (scale = 1).
        float scale = 1.0f / 255.0f;

        // the mean SUBTRACTED, per channel (b, g, r).
        float mean[3] = {0.0f, 0.0f, 0.0f};

        // the standard deviation DIVIDED by, per channel (b, g, r).
        //
        // a channel whose std is not positive is not divided at all: the
        // historical "no std" value is (1, 0, 0), and dividing by the two
        // zeros would produce infinities.
        float std[3] = {1.0f, 1.0f, 1.0f};
    };

    // ---------------------------------------------------------------------
    // the TEXT GENERATOR.
    // ---------------------------------------------------------------------
    //
    // it is the SEAM between the sdk and the text decoding, and it is the
    // reason the sdk does not link llama.cpp:
    //
    //   - the sdk runs the NETWORK (the vision encoder, the text encoder)
    //     and it never decodes a text: it has no tokenizer, and it has no
    //     llama,
    //   - the APPLICATION provides the decoding, and it links whatever it
    //     wants (llama.cpp, a tokenizer of huggingface, a service).
    //
    // the arguments are the ids of the PROMPT and the ids that the network
    // produced; the return value is the text.
    //
    // it is called from the worker thread of the model: it must be quick
    // and thread safe.
    using TextGenerator =
        std::function<std::string(const std::vector<int64_t>& prompt_ids,
                                  const std::vector<int64_t>& output_ids)>;

    // ---------------------------------------------------------------------
    // the RESULT of a run of an EPISODIC model.
    // ---------------------------------------------------------------------
    //
    // it is delivered to the callback of the results (ResultCallback), and
    // it is told apart from a detection result by its model id and by the
    // fact that its detections carry the "labels" of the episodic model
    // (the answer of a vlm, the verdict of a heavy recogniser).
    struct VPSDK_API OnDemandResult {
        // the id of the episodic model that ran.
        std::string model_id;

        // the camera the run was made on.
        int channel = -1;

        // the index of the frame the run was made on.
        int frame_index = -1;

        // the timestamp of the frame, in microseconds.
        uint64_t pts_us = 0;

        // the time the run took, in microseconds.
        //
        // it INCLUDES the borrow of the cores: it is the time the
        // detectors were stopped.
        int64_t duration_us = 0;

        // the kind of the answer: it is the OutputKind of the model.
        OutputKind kind = OutputKind::Classifier;

        // the RAW outputs of the network, one per output tensor.
        //
        // IT IS THE ANSWER OF EVERY MODEL: the classifier reads it as the
        // logits, the embedding as the vector, the text as the ids.  it is
        // empty when the model produced nothing, and the class/score/text
        // below are then the decoded view of it.
        std::vector<Tensor> outputs;

        // true when the outputs were L2 normalised by the sdk
        // (ModelConfig::normalize_output, and only for an Embedding).
        //
        // it says what the vector IS: a normalised one has a norm of 1, and
        // a consumer that compares two vectors with a dot product needs to
        // know whether they were normalised (a dot of normalised vectors is
        // a cosine, a dot of raw ones is not).
        bool normalized = false;

        // the ANSWER of the episodic model.
        //
        // for a vlm, it is the description of the scene.  for a heavy
        // recogniser, it is the label of the object.  for a classifier, it
        // is the name of the best class.
        std::string text;

        // the class id of the answer, -1 when the model has no class (an
        // embedding, a text).
        int class_id = -1;

        // the score of the answer, in [0, 1] for a classifier, 0 otherwise.
        float score = 0.0f;

        // true when the run was refused (the model is not episodic, the
        // cores were busy, the run was refused by the debounce, ...).
        bool failed = false;

        // the reason of the failure, empty when the run succeeded.
        std::string error;
    };

    // the callback that receives the results of the EPISODIC models.
    //
    // it is called from the thread of the run (the worker of the episodic
    // model, one thread per episodic model), and it must return QUICKLY.
    //
    // it is optional: the results of an episodic model can also be
    // delivered by the callback of the results above (they carry their own
    // model id).
    //
    // THREAD SAFETY: the same contract as the callback of the results
    // (quick, non blocking, thread safe), BUT it runs on a DIFFERENT
    // thread: this is the ONLY callback of the public api that does not
    // run on the watcher of the pipeline.  an application that shares a
    // sink between this callback and the callback of the results MUST
    // synchronise it itself.
    using OnDemandCallback = std::function<void(const OnDemandResult&)>;

    // ---------------------------------------------------------------------
    // the STATUS of a camera.
    // ---------------------------------------------------------------------
    //
    // it is a snapshot: the values are the ones of the last frame that went
    // through the camera.
    struct VPSDK_API CameraStatus {
        // the id of the camera.
        int channel = -1;

        // the number of the pictures the decoder published.
        uint64_t decoded_frames = 0;

        // the number of the errors of the decoder.
        uint64_t decoder_errors = 0;

        // the number of the times the pipeline reconnected the camera.
        uint64_t reconnections = 0;

        // ----------------------------------------------------------------
        // the number of the reads that timed out while the session of the
        // camera was alive: the camera was SILENT and the session was kept.
        // ----------------------------------------------------------------
        //
        // it is not an error: a camera whose encoder is busy pauses for a
        // moment.  a growing value together with a healthy rate of the
        // frames means that the camera pauses and resumes; with a frozen
        // rate it means that the camera is really gone.
        uint64_t camera_silent = 0;

        // ----------------------------------------------------------------
        // THE ADAPTIVE RATE OF THE CAMERA.
        // ----------------------------------------------------------------
        //
        // the rate that the closed loop control has chosen, in pictures per
        // second, and the number of its decreases and of its increases.
        //
        // the loop has converged when the two counts stop growing: the rate
        // is then the highest one that the vpu sustains.  an oscillating
        // pair (a decrease followed by an increase, for ever) means that
        // the period of the control is too short for the latency of the
        // pipeline.
        double adaptive_fps = 0.0;
        uint64_t adaptive_lowers = 0;
        uint64_t adaptive_raises = 0;

        // the number of the pictures that were dropped by the backpressure
        // of the decoder (the decoder was too slow).
        uint64_t dropped_frames = 0;

        // ----------------------------------------------------------------
        // the number of the CHEAP RESYNCHRONISATIONS of the decoder.
        // ----------------------------------------------------------------
        //
        // a cheap resynchronisation drops the access units that come before
        // the next key frame and waits for that key frame: the key frame is
        // self contained and it resets the chain of the references by
        // itself, so the pictures stay correct (there is no macroblock
        // mosaic) and the decoder is NOT rebuilt.
        //
        // it must stay at ZERO for a healthy pipeline: a non zero value
        // means that rtp packets are lost on the network, or that the
        // client is too slow to drain its socket.
        //
        // IT IS THE SIGNAL OF THE PROBLEM 3 OF THE DESIGN (the packages are
        // dropped by the server when the client cannot keep up): a stream
        // that resynchronises often is a stream whose socket is not drained
        // fast enough.
        uint64_t decoder_key_frame_resyncs = 0;

        // ----------------------------------------------------------------
        // the number of the REBUILDS of the channel of the decoder.
        // ----------------------------------------------------------------
        //
        // the rebuild is the reaction to a decoder that is suspect.  it is
        // EXPENSIVE: it takes a slot of the video buffer module and a new
        // pool of 71 MiB of CMA memory, and it stalls the feeder until the
        // next key frame.
        //
        // it must stay at ZERO for a healthy pipeline: a non zero value
        // means that the CMA of the board is under pressure, or that the
        // decoder of the driver is broken.
        uint64_t decoder_rebuilds = 0;

        // ----------------------------------------------------------------
        // the number of the access units that were DROPPED because their
        // reference chain was broken (a rtp packet was missing in the
        // middle of them).
        // ----------------------------------------------------------------
        //
        // it is the CAUSE of the cheap resynchronisations: it counts the
        // access units, and the resynchronisations count the events.
        uint64_t broken_reference_drops = 0;

        // ----------------------------------------------------------------
        // the depth of the queue of the access units that were read from
        // the socket and that are waiting for the decoder.
        // ----------------------------------------------------------------
        //
        // it is the measure of the COUPLING between the source and the
        // consumer: a depth that stays near zero means that the source and
        // the consumer run at the same speed, and a depth that grows means
        // that the consumer is slower than the source.
        uint64_t rtsp_queue_depth = 0;

        // ----------------------------------------------------------------
        // the number of the access units that were DROPPED because the
        // queue was full (the consumer was slower than the source).
        // ----------------------------------------------------------------
        //
        // it must stay at ZERO for a healthy pipeline: a non zero value
        // means that the pipeline cannot keep up with the sources, and that
        // the streams are RESET on the next key frame (the pictures stay
        // correct, but the ones of the gap are lost).
        uint64_t rtsp_queue_drops = 0;

        // the number of the detections that were published for this camera.
        uint64_t detections = 0;

        // ----------------------------------------------------------------
        // THE TRACKING: the ids of the objects.
        // ----------------------------------------------------------------
        //
        // they are the counters of the tracker of the models that this
        // camera watches, and they are the OBSERVABLE of the stability of
        // the ids.
        //
        // THE NUMBER OF THE OBJECTS THAT WERE SEEN:
        //
        // it is the raw material of a COUNT: it is the number of the
        // DISTINCT objects that the tracker has ever seen, over all the
        // cameras.
        //
        // WHY IT IS NOT A COUNT OF THE PEOPLE:
        //
        // a person that is seen by two cameras is counted TWICE (they are
        // two views of the same person, and the pipeline cannot know that
        // they are the same one), but a person that is seen by SEVERAL
        // STREAMS OF THE SAME CAMERA is counted ONCE (they are the same
        // picture).  the tracker is keyed by the source camera, and that is
        // what makes the second case work.
        //
        // it is also the number of the ids that were ever given, and it
        // therefore GROWS: it is the number of the objects that ever
        // crossed the field of view, not the number of the objects that
        // are in it.
        uint64_t tracked_objects = 0;

        // ----------------------------------------------------------------
        // THE NUMBER OF THE DETECTIONS THAT KEPT THEIR ID.
        // ----------------------------------------------------------------
        //
        // it is the number of the detections that were matched to a
        // tracker that already existed.  a ratio of matched over
        // detections that is close to 1 means that the ids are STABLE.
        //
        // a ratio that is small means that the ids are CHURNING: the same
        // person gets a new id at every detection, and a count of the
        // objects is then meaningless.
        uint64_t track_matched = 0;

        // ----------------------------------------------------------------
        // THE NUMBER OF THE DETECTIONS THAT STARTED A NEW OBJECT.
        // ----------------------------------------------------------------
        //
        // it is the number of the ids that were CREATED.  it is the
        // counterpart of track_matched.
        uint64_t track_created = 0;

        // ----------------------------------------------------------------
        // THE NUMBER OF THE ASSOCIATIONS THAT WERE REFUSED.
        // ----------------------------------------------------------------
        //
        // it is the number of the detections whose iou with the prediction
        // of the tracker was below the threshold: the detection started a
        // new object instead of keeping the id of the old one.
        //
        // it is the FIRST cause of the churn of the ids, and the one that
        // the second stage of the tracker repairs.
        uint64_t track_refused = 0;

        // ----------------------------------------------------------------
        // THE DIAGNOSTIC OF THE REFUSALS.
        // ----------------------------------------------------------------
        //
        // the best iou that a refused detection had with the PREDICTION of
        // a tracker, and the best iou it had with the LAST BOX that the
        // tracker really saw.
        //
        // THE TWO NUMBERS TOGETHER SAY WHICH FIX IS NEEDED:
        //
        //   - both HIGH, and just below the threshold: the association is
        //     right and the threshold is too strict;
        //   - the last box HIGH and the prediction LOW: the association is
        //     right and the PREDICTION is what is wrong (the object moved
        //     more than the constant velocity model expects);
        //   - both LOW: the object really is somewhere else, and a new id
        //     is CORRECT.
        double track_best_refused_iou = 0.0;
        double track_best_refused_last_iou = 0.0;

        // the mean interval between two detections of a camera, in
        // milliseconds.  it is the scale of the tracker: its age is counted
        // in frames, and its prediction advances with the time.
        double track_interval_ms = 0.0;

        // the LARGEST interval, and the distribution of all of them in the
        // buckets 100 ms, 500 ms, 1 s, 2 s, beyond.  they tell a typical
        // interval apart from an occasional stall (see the note of
        // vp_lean_tracker::vp_trace::dt_hist).
        double track_interval_max_ms = 0.0;
        uint64_t track_interval_hist[5] = {0, 0, 0, 0, 0};

        // ----------------------------------------------------------------
        // THE NUMBER OF THE TRACKERS THAT WERE DELETED (too old).
        // ----------------------------------------------------------------
        //
        // it is the SECOND cause of the churn: a tracker that is too old
        // is deleted, and the next detection of its object starts a NEW
        // object with a NEW id.
        uint64_t track_expired = 0;

        // ----------------------------------------------------------------
        // THE NUMBER OF THE IDS THAT CAME BACK AFTER A MISS.
        // ----------------------------------------------------------------
        //
        // it is the measure of the FLAPPING: the same person has the id
        // 42, then 57, then 42 again.  a non zero value means that the
        // ids are not stable, and the numbers above say WHY.
        uint64_t track_recovered = 0;

        // ----------------------------------------------------------------
        // THE NUMBER OF THE NEW TRACKERS THAT WERE BORN NEXT TO A LIVE ONE.
        // ----------------------------------------------------------------
        //
        // it is the measure of the SPLIT: the two trackers then compete for
        // the same object, and the id FLIPS between them at every
        // detection.
        uint64_t track_duplicated = 0;

        // ----------------------------------------------------------------
        // THE NUMBER OF THE CALLS THAT CARRIED A PICTURE THE TRACKER HAD
        // ALREADY SEEN.
        // ----------------------------------------------------------------
        //
        // it is the PROOF that the state was not advanced twice for one
        // picture: it is the number of the TWINS of the fan-out (the
        // several streams of a camera that carry the same picture).
        //
        // it is the count that says that the streams of a camera really
        // share their tracker.
        uint64_t track_duplicate_frames = 0;

        // ----------------------------------------------------------------
        // THE NUMBER OF THE MATCHES THAT THE SECOND STAGE REPAIRED.
        // ----------------------------------------------------------------
        //
        // it is the number of the ids that were KEPT thanks to the second
        // stage of the tracker (the association against the last box that
        // the tracker really saw, and not against its prediction).
        uint64_t track_stage2 = 0;

        // the frame rate of the published stream, in frames per second.
        double fps = 0.0;

        // the latency of the stream, in milliseconds.
        int latency_ms = 0;

        // the number of the clients that watch the published stream.
        int stream_clients = 0;

        // true when the stream is really mounted (a url that does not serve
        // anything is worse than no url at all).
        bool stream_mounted = false;
    };

    // ---------------------------------------------------------------------
    // the STATISTICS of a pipeline.
    // ---------------------------------------------------------------------
    struct VPSDK_API PipelineStats {
        // the number of the cameras of the pipeline.
        int camera_count = 0;

        // the number of the models of the pipeline (the number of the
        // sessions of the npu).
        int model_count = 0;

        // the number of the inferences that were submitted to the npu.
        uint64_t inferences = 0;

        // the number of the frames that were dropped because the npu could
        // not keep up (the admission control of the detection).
        uint64_t dropped = 0;

        // the fill rate of the batches, in [0, 1].
        //
        // it is the ratio between the number of the real frames and the
        // number of the slots of the batches: the padding of a batch is a
        // pure waste of the computation of the npu, and this is the number
        // that shows it.
        double batch_fill_rate = 0.0;

        // the frame rate of the whole pipeline, in frames per second.
        double fps = 0.0;

        // the latency of the detection, in milliseconds (the average of the
        // last results).
        double detection_latency_ms = 0.0;

        // ----------------------------------------------------------------
        // WHERE THE TIME OF THE CYCLE GOES.
        // ----------------------------------------------------------------
        //
        // the cycle of a batch is the sum of the four stages below, and
        // they are the ones that tell WHICH stage to optimise: a cycle
        // that is dominated by the inference is a cycle of the npu, and a
        // cycle that is dominated by the merge or by the blob is a cycle of
        // the HOST.
        //
        // they are the averages since the start of the pipeline, in
        // microseconds, over all the models.
        double cycle_us = 0.0;
        double merge_us = 0.0;
        double blob_us = 0.0;
        double infer_us = 0.0;
        // the MAXIMUM of the inference: a mean far below it is a TAIL.
        double peak_infer_us = 0.0;
        double decode_us = 0.0;

        // ----------------------------------------------------------------
        // THE TRACKING: the ids of the objects.
        // ----------------------------------------------------------------
        //
        // they are the counters of ALL the trackers of the pipeline, and
        // they are the observable of the stability of the ids.
        //
        // the number of the DISTINCT objects that were seen, over all the
        // cameras.
        //
        // it is the raw material of a COUNT: a person that is seen by two
        // cameras is counted TWICE (they are two views of the same person,
        // and the pipeline cannot know that they are the same one), but a
        // person that is seen by SEVERAL STREAMS OF THE SAME CAMERA is
        // counted ONCE (they are the same picture).
        uint64_t tracked_objects = 0;

        // the number of the detections that KEPT their id.
        //
        // the ratio of matched over detections is the health of the
        // association: a ratio that is close to 1 means that the ids are
        // stable, and a small ratio means that they churn.
        uint64_t track_matched = 0;

        // the number of the detections that started a NEW object.
        uint64_t track_created = 0;

        // the number of the associations that were REFUSED (the iou was
        // below the threshold): the first cause of the churn of the ids.
        uint64_t track_refused = 0;

        // the number of the trackers that were DELETED (too old): the
        // second cause of the churn of the ids.
        uint64_t track_expired = 0;

        // the number of the ids that came BACK after a miss (the
        // flapping).
        uint64_t track_recovered = 0;

        // the number of the new trackers that were born next to a live one
        // (the split).
        uint64_t track_duplicated = 0;

        // the number of the calls that carried a picture that the tracker
        // had already seen (the twins of the fan-out): the proof that the
        // state was not advanced twice for one picture.
        uint64_t track_duplicate_frames = 0;

        // the number of the matches that the second stage repaired.
        uint64_t track_stage2 = 0;

        // ----------------------------------------------------------------
        // THE COST OF THE OSD (the labels).
        // ----------------------------------------------------------------
        //
        // WHY IT IS HERE:
        //
        // the label of the OSD is a bitmap in the BGR domain, and the
        // destination is an NV12 buffer of the device.  the conversion is
        // paid PER PIXEL of the label, and the text does not change between
        // two frames: it is the most expensive thing that the host does for
        // a picture that the npu has already finished.
        //
        // the engine measures it already, and without these fields the
        // integrator CANNOT see it: a deployment whose OSD eats a core per
        // stream looks exactly like one whose OSD is free.
        //
        // the three of them are cumulative since the start of the pipeline,
        // over all the streams that publish.
        //
        // the cpu time spent converting the labels, in microseconds.
        uint64_t osd_label_blit_cpu_us = 0;

        // the number of the conversions of a label.
        uint64_t osd_label_blit_calls = 0;
    };

    // ---------------------------------------------------------------------
    // the STATE of a TRIGGER.
    // ---------------------------------------------------------------------
    struct VPSDK_API TriggerStatus {
        // the id of the trigger.
        std::string id;

        // the number of times the trigger fired.
        uint64_t fires = 0;

        // the id of the last camera the trigger fired on, -1 when it never
        // fired.
        int last_channel = -1;

        // the timestamp of the last firing, in microseconds since the
        // epoch of the steady clock (the same clock as the pts of the
        // frames).
        uint64_t last_fire_us = 0;
    };

} // namespace vpsdk
