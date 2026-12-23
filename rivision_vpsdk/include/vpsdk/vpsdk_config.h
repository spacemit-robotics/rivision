#pragma once

/*
* ############################################################################
* vpsdk_config.h
*
* the CONFIGURATION of a pipeline.
*
* WHY IT IS A PLAIN STRUCTURE AND NOT A BUILDER:
*
* the configuration of a pipeline is DATA: it is read from a file, it is
* filled by the application, and it is copied into the pipeline.  a builder
* would add a layer of code without adding a single possibility, and it
* would make the configuration harder to serialise.
*
* the structure is FLAT and it has NO POINTER to the internals: an
* application can build it, copy it, store it and compare it without
* knowing anything about the engine.
* ############################################################################
*/

#include "vpsdk/vpsdk_export.h"

#include <map>
#include <string>
#include <vector>

#include "vpsdk/vpsdk_types.h"

namespace vpsdk {

    // ---------------------------------------------------------------------
    // the backend of the inference.
    // ---------------------------------------------------------------------
    enum class Backend {
        // the onnxruntime, with the execution provider that is asked for.
        //
        // it is the backend of the boards: the execution provider "Spacemit"
        // runs the models on the npu.
        OnnxRuntime,

        // the engine of the opencv (cv::dnn).
        //
        // it is the fallback: it is always available, and it is the
        // historical behaviour of the framework.
        OpenCvDnn,
    };

    // ---------------------------------------------------------------------
    // what the pipeline does when a model cannot be made available.
    // ---------------------------------------------------------------------
    //
    // it is a field of ModelConfig, and it is PER MODEL: the detectors of a
    // pipeline are not all as important as each other.  a detector that
    // disappears stops the product, while a vlm that enriches an alarm is
    // an EXTRA: the alarm is still worth raising without its description.
    //
    // WHY IT EXISTS:
    //
    // without it, the only way to run a pipeline with an enriching model was
    // to RECONSTRUCT the whole pipeline without it.  the reconstruction
    // restarts the decoders, drops the frames in flight, and races with the
    // threads of the pipeline that is being torn down -- it is a cure that is
    // worse than the disease for a model that is only an extra.
    enum class OnUnavailable {
        // the failure is an error of the pipeline: the construction of the
        // pipeline throws a vpsdk::Error (see ErrorCode).
        //
        // it is the DEFAULT, and the behaviour of an application that does
        // not know this field is unchanged.
        FailFast,

        // the model is SKIPPED: the pipeline is built without it, and it
        // runs with the rest of its models.
        //
        // THE PIPELINE CLEANS UP AFTER IT: a trigger that watches the
        // model, the osd that draws it and the on demand index that points
        // at it are pruned, so that nothing refers to a model that does not
        // exist.
        //
        // THE APPLICATION IS TOLD: Pipeline::skipped_models() names the
        // model and the reason.  a silent skip is not allowed: a pipeline
        // that quietly loses a detector looks like a pipeline that detects
        // nothing, and the deployment has no way to tell them apart.
        Skip,
    };

    // ---------------------------------------------------------------------
    // the configuration of the inference of ONE model.
    // ---------------------------------------------------------------------
    struct VPSDK_API ModelConfig {
        // the id of the model.
        //
        // it is the KEY of the sharing: two cameras that declare the SAME
        // id share the SAME session of the npu, the same set of blocks of
        // tcm and the same thread of the caller.  this is the single most
        // important knob of the sdk: one session per model instead of one
        // session per camera divides the cpu of the host by the number of
        // the cameras.
        //
        // it must be unique among the models of a pipeline.
        std::string id;

        // the path of the onnx model.
        std::string model_path;

        // the path of the labels (one class per line). it is optional.
        std::string labels_path;

        // the path of the configuration of the model (the json of the
        // labels, when the deployment has one). it is optional.
        std::string model_config_path;

        // the size of the input of the network.
        int input_width = 640;
        int input_height = 640;

        // the batch of the model.
        //
        // IT MUST BE THE BATCH THAT THE MODEL FILE DECLARES: the provider of
        // the npu does not support a dynamic batch dimension, the batch of
        // the session is pinned by the first run.
        //
        // 0 means "AUTO": the runtime picks the smallest batched model of
        // the folder of the models that covers the number of the cameras
        // that watch this model (the files named "_b1", "_b2", "_b4" and
        // "_b8").  it is the RIGHT default: the padding of a batch is a
        // pure waste of the computation of the npu.
        int batch_size = 0;

        // the backend of the inference.
        Backend backend = Backend::OnnxRuntime;

        // the execution provider of the onnxruntime.
        //
        // "Spacemit" is the npu of the boards, "CPU" is the processor.
        //
        // it is ignored when the backend is OpenCvDnn.
        std::string execution_provider = "Spacemit";

        // the minimum delay between two detections of ONE camera, in
        // milliseconds.
        //
        // 0 means "ADAPTIVE": the decision is taken from the PRESSURE of
        // the queue of the model, and not from a wall clock.  the frames
        // that are pushed are the frames the npu has not seen yet, and the
        // queue itself is the limit.  it follows the npu automatically and
        // it NEVER leaves the npu idle.
        //
        // a NEGATIVE value means "NO LIMIT": every frame is pushed, and the
        // queue drops the oldest ones when it is full.
        //
        // a POSITIVE value means "a fixed period": it is an artificial
        // ceiling that has to be re-tuned for every deployment.
        int infer_interval_ms = 0;

        // the minimum delay between two detections, PER CAMERA.
        //
        // it is the override of infer_interval_ms for the cameras that are
        // in the map: a deployment often has one camera that MATTERS (the
        // gate of a site) and a bunch of cameras that are only watched
        // from time to time.
        std::map<int, int> per_channel_infer_interval_ms;

        // the confidence threshold of the detection, in [0, 1].
        float score_threshold = 0.25f;

        // the threshold of the nms, in [0, 1].
        float nms_threshold = 0.45f;

        // the maximum number of detections that are kept per picture.
        // 0 means "no limit".
        int max_det = 0;

        // true to run the nms per class instead of over every class.
        // false keeps the historical, class agnostic suppression.
        bool nms_per_class = false;

        // the number of the threads of the session of the onnxruntime.
        //
        // it MUST be set explicitly when several models run at the same
        // time: the default of the onnxruntime is the number of the
        // physical cores, and four concurrent sessions then create 32
        // computing threads on a 16 logical core machine.
        //
        // 0 means "the default of the onnxruntime".
        int intra_op_threads = 0;

        // the options of the execution provider (the key/value pairs of the
        // provider options of the onnxruntime).
        std::map<std::string, std::string> provider_options;

        // the priority of the MODEL among the models of the pipeline.
        //
        // it is the order in which the models compete for the npu: a model
        // with a HIGHER priority takes the first cores of the npu, and it
        // keeps a core of its own when the npu is oversubscribed.
        int model_priority = 0;

        // the MAXIMUM number of the npu cores that this model may use.
        //
        // 0 means "no limit": the scheduler gives the model as many cores as
        // it needs.
        //
        // WHY IT EXISTS:
        //
        // the npu of the k3 is a set of spines that the provider
        // synchronises: a session that drives MORE cores than its model can
        // feed is SLOWER, not faster, and the extra cores SPIN while they
        // wait.  it was measured on the board: a batch of five pictures on
        // eight cores takes 57ms and reaches 87 fps, the same batch on two
        // cores takes 33ms and reaches 146 fps.
        //
        // it is therefore the knob that makes a model FASTER when the npu is
        // oversubscribed: it caps the cores of THIS model, and the cores
        // that are left are given to the other models.
        //
        // the limit is applied BY THE SCHEDULER, and not by the application:
        // the application never writes a core mask.
        int max_cores = 0;

        // what the pipeline does when THIS model cannot be made available
        // (see OnUnavailable).
        //
        // FailFast (the default): the construction of the pipeline throws.
        // Skip: the model is left out, the pipeline runs with the others,
        // and Pipeline::skipped_models() tells the application why.
        //
        // it applies to the load of the model of the npu AND to the load of
        // the text decoder of a vlm: they are both "this model is not
        // available", and the application should not have to tell them
        // apart.
        OnUnavailable on_unavailable = OnUnavailable::FailFast;

        // ----------------------------------------------------------------
        // the TRACKING of the detections.
        // ----------------------------------------------------------------
        //
        // it is OFF by default, and it is an opt-in feature: a deployment
        // that does not need the ids of the objects does not pay for it.
        //
        // WHEN IT IS ON:
        //
        // the detector gives an id to every object it detects, and the id is
        // reported in the Detection of the public api (Detection::track_id)
        // and drawn in the label of the box when the osd shows it.
        //
        // the ids are keyed by the SOURCE camera: when a camera publishes
        // SEVERAL streams (the fan-out), the streams of a camera share the
        // ids of their tracker, and a count of the objects counts a person
        // ONCE and not once per stream.
        //
        // WHY IT IS HERE AND NOT IN A SEPARATE NODE:
        //
        // the tracking must be done BEFORE the results are published: the
        // slot hands the SAME targets to its consumers, and its contract is
        // that the targets are READ ONLY after the publication.  a tracker
        // that wrote the ids after the publication would be a data race.
        //
        // the tracking costs 14.35 microseconds for sixteen targets
        // (measured on the board), and it needs no extra thread.
        bool enable_tracking = false;

        // ----------------------------------------------------------------
        // the FILLING of the TRAJECTORIES.
        // ----------------------------------------------------------------
        //
        // it is OFF by default, and it MUST stay off unless the deployment
        // draws the trajectories.
        //
        // WHY:
        //
        //   - the 2d engine of the device draws the borders of the boxes and
        //     the TEXT, but it CANNOT draw a LINE: the trajectories force
        //     the osd to fall back on the rgba overlay of the host, that is
        //     30MB of picture per frame and a copy of the whole picture to
        //     the host.
        //   - the measurement of the board (the same build, the same
        //     topology, 12 streams): with the trajectories the throughput of
        //     the product falls from 157 to 68 decode fps, and 99% of the
        //     frames go through the cpu overlay path (113ms per frame).
        //   - the vector of the trajectory is COPIED with every target (the
        //     osd clones every target of every frame), and it is useless
        //     when nobody draws it.
        //
        // the ids do NOT need it: they are a number in the label, and they
        // go through the fast path of the device.
        bool fill_trajectories = false;

        // ----------------------------------------------------------------
        // the CASCADE: the model that EATS THE BOXES of another model.
        // ----------------------------------------------------------------
        //
        // AN EMPTY STRING (the default) means "this model watches the
        // WHOLE FRAME": it is a PRIMARY model, and it is fed by the frames
        // of the cameras, exactly as before.
        //
        // A NON EMPTY STRING means "this model is a SECONDARY model: it
        // does not watch the video, it watches the BOXES of the model of
        // that id".
        //
        // WHY IT EXISTS:
        //
        // a real deployment often needs TWO stages:
        //
        //   stage 1: a DETECTOR finds the objects (a person, a vehicle, a
        //            plate).  it runs on the whole frame, and it is the
        //            expensive stage.
        //   stage 2: a CLASSIFIER refines the objects (the colour of the
        //            vehicle, the emotion of the face, the type of the
        //            plate).  it runs on the CROP of every object, and it
        //            is cheap because the crops are small.
        //
        // THE BENEFIT IS THE COMPUTATION, NOT THE ACCURACY:
        //
        // the second stage only sees the objects that the first stage
        // found, and it never sees the background: the work it does is
        // proportional to the number of the objects, and NOT to the number
        // of the pixels of the scene.  a classifier that would have to
        // scan the whole picture does not have to.
        //
        // THE EXAMPLE:
        //
        //     vpsdk::ModelConfig detector;
        //     detector.id = "detector";
        //     detector.model_path = "yolov8n.onnx";
        //
        //     vpsdk::ModelConfig classifier;
        //     classifier.id = "classifier";
        //     classifier.model_path = "vehicle_color.onnx";
        //     classifier.input_model = "detector";   // <-- the cascade
        //     classifier.crop_padding = 10;
        //     classifier.applies_to_class_ids = {2};  // the vehicles only
        //
        // the results of the classifier are attached to the targets of the
        // detector: the SECONDARY labels of a target carry the verdict of
        // the classifier ("red", "blue", ...).
        //
        // WHY IT IS A STRING AND NOT A POINTER:
        //
        // the configuration is DATA, and it must be serialisable: the id of
        // the model of the first stage is the key of the sharing of the
        // sessions of the npu, and it is the only thing the two stages have
        // to agree on.
        std::string input_model;

        // ----------------------------------------------------------------
        // the CLASSES that the secondary model is applied to.
        // ----------------------------------------------------------------
        //
        // AN EMPTY LIST means "EVERY class": the secondary model is run on
        // every box that the first stage found.
        //
        // a non empty list means "ONLY those classes": the second stage is
        // then run on the vehicles and NOT on the people, and it does not
        // waste its time on the objects it cannot classify.
        //
        // the ids are the ids of the CLASSES of the FIRST stage (the ids of
        // the labels of the detector), and not the names: the names depend
        // on the file of the labels, and the ids do not.
        std::vector<int> applies_to_class_ids;

        // ----------------------------------------------------------------
        // the PADDING of the crop, in pixels.
        // ----------------------------------------------------------------
        //
        // the crop of a box is padded by that many pixels on each side
        // before it is fed to the secondary model: the object is often
        // bigger than the box that the detector found, and a tight crop
        // cuts the borders of the object.
        //
        // 0 means "NO PADDING": the crop is exactly the box.
        int crop_padding = 10;

        // ----------------------------------------------------------------
        // the MINIMUM SIZE of a box that the secondary model is applied to.
        // ----------------------------------------------------------------
        //
        // a box that is smaller than these thresholds is NOT cropped and
        // NOT fed to the secondary model: the crop of a tiny box is a few
        // pixels, and the inference of the secondary model on it is a pure
        // waste of the npu (and it is often wrong: the object is too small
        // to be classified).
        //
        // 0 means "NO LIMIT".
        int min_box_width = 0;
        int min_box_height = 0;

        // ----------------------------------------------------------------
        // the ON DEMAND MODE: the model does NOT run continuously.
        // ----------------------------------------------------------------
        //
        // false (the default) means "this model runs on every frame": it is
        // a detector, and it is fed by the frames of the cameras.
        //
        // true means "this model runs ONLY WHEN THE APPLICATION ASKS FOR
        // IT": it is an episodic model (a vlm, a heavy recogniser, a
        // second opinion model), and it is fed by the frames of the
        // cameras ONLY when a run is pending.
        //
        // WHY IT EXISTS:
        //
        // a model that is fed by the frames of the cameras runs on EVERY
        // frame, and the npu is busy all the time, whether the application
        // needs the answer or not.  an episodic model is the opposite: it
        // is idle most of the time, and it is expensive when it runs.
        //
        // THE TWO COSTS OF AN EPISODIC MODEL:
        //
        //   1. the SESSION of the model costs 500ms to create and 130ms to
        //      destroy (measured on the board).  a model that is created
        //      and destroyed at every run would spend most of its life
        //      being created.
        //   2. the CORES of the npu are shared with the detectors that run
        //      continuously: a heavy episodic model that runs while the
        //      detectors run makes the two of them fight for the cores.
        //
        // THE SOLUTION OF THE SDK:
        //
        //   - the session of an episodic model is RESIDENT: it is created
        //     once, at the startup, and it is never recreated (the "hot
        //     start"),
        //   - the episodic model BORROWS the cores of the npu EXCLUSIVELY
        //     while it runs (see reserved_cores and the gate of the cores),
        //     and the detectors that run continuously STOP submitting while
        //     the borrow lasts.
        //
        // THE EXAMPLE:
        //
        //     vpsdk::ModelConfig vlm;
        //     vlm.id = "vlm";
        //     vlm.model_path = "vision_encoder.onnx";
        //     vlm.on_demand = true;            // <-- the episodic model
        //     vlm.reserved_cores = 4;           // <-- the cores it borrows
        //
        //     // the application asks for a run:
        //     pipeline.run_on_demand_model("vlm");
        //
        // WHEN IT IS NOT USED:
        //
        // an on demand model that is declared but never asked for is IDLE:
        // it does not consume a single core of the npu, and it does not slow
        // the detectors down.  the session is resident, and it costs the
        // memory of the model, and nothing else.
        bool on_demand = false;

        // ----------------------------------------------------------------
        // the RESERVED CORES of an on demand model.
        // ----------------------------------------------------------------
        //
        // it is the number of the npu cores the model takes when it runs.
        // 0 means "the default of the sdk" (2 cores).
        //
        // WHY IT IS A SEMANTIC PARAMETER AND NOT A MASK:
        //
        // the affinity of the cores is fixed at the creation of a session,
        // and the application must never write a core mask: it is an
        // internal detail of the session.  the number is a WISH, and the
        // scheduler decides the real mask.
        //
        // WHY THE CORES ARE SHARED:
        //
        // the cores of an episodic model are SHARED with the detectors that
        // run continuously: a session that does not submit any work uses
        // NO npu core at all (measured on the board).  the cores are
        // therefore never wasted while the episodic model is idle, and the
        // detectors do not lose their throughput.
        //
        // it only has an effect when on_demand is true.
        int reserved_cores = 0;

        // ----------------------------------------------------------------
        // the TIME LIMIT of a borrow of the cores.
        // ----------------------------------------------------------------
        //
        // it is the maximum duration of one run of an on demand model, in
        // milliseconds.  when the run is longer, the cores are given back
        // to the detectors and the run is aborted.
        //
        // WHY IT EXISTS:
        //
        // the borrow of the cores STOPS the detectors: they do not submit
        // anything while the episodic model runs.  a borrower that hangs
        // (a deadlock in the provider, an exception that is swallowed, a
        // model that never returns) would stop the detectors FOREVER, and a
        // product whose detectors are stopped is a product that sees
        // nothing.
        //
        // 0 means "the default of the sdk" (5000ms).
        int borrow_timeout_ms = 0;

        // ----------------------------------------------------------------
        // the SOFTMAX of the output of a secondary model.
        // ----------------------------------------------------------------
        //
        // it only has an effect for a CASCADE model (a model whose
        // input_model is not empty).
        //
        // true (the default) means "the output of the model is a set of
        // logits: the softmax is applied before the best class is chosen".
        //
        // false means "the output is already a set of probabilities".
        //
        // it matters because the score that the sdk reports is the score of
        // the best class, and a raw logit is not a probability: a
        // classifier that is fed a logit would report a score of 3.7 (or of
        // -2.1), and the triggers of the pipeline would compare it with
        // their thresholds.
        bool softmax = true;

        // ----------------------------------------------------------------
        // the PREPROCESSING of the input: the tensor the model expects.
        // ----------------------------------------------------------------
        //
        // the tensor of a picture is:
        //
        //     blob = ((pixel - mean) * scale) / std
        //
        // and the three numbers are a property of the MODEL, not of the
        // pipeline: a detector of the product is trained with
        // (1/255, no mean), and the vision tower of a clip with its own
        // mean and std (0.48145466 / 0.4578275 / 0.40821073 and
        // 0.26862954 / 0.26130258 / 0.27577711).
        //
        // they used to be HARD CODED in the node (1/255, no mean, no std,
        // swap rgb), and a model of another normalisation was silently fed
        // the wrong tensor: its embeddings were wrong and nothing said so.
        //
        // THE DEFAULTS ARE THE HISTORICAL ONES, so a deployment that does
        // not set them behaves exactly as before.
        //
        // std is applied ONLY when it is a real one: the "no std" value is
        // (1, 0, 0) in the historical code, and a channel whose std is not
        // positive is divided by nothing.
        Normalization input_normalization;

        // true when the red and the blue of the source are swapped before
        // the tensor is built: the models are trained on rgb and the
        // pictures are bgr, so it is true for most of them.
        bool input_swap_rb = true;

        // ----------------------------------------------------------------
        // the KIND of the output, and how it is decoded.
        // ----------------------------------------------------------------
        //
        // it is what the model PRODUCES, and it decides how the raw outputs
        // of the network are turned into the answer:
        //
        //   - Classifier (the default): the answer is the best class and
        //     its score.  it is the behaviour of the models of the product.
        //   - Embedding: the answer is the VECTOR itself (the 512 numbers
        //     of a clip tower), and there is NO argmax.  normalising it is
        //     the job of normalize_output below.
        //   - Text: the answer is a SEQUENCE of ids, and the text is
        //     produced by text_generator (below).
        OutputKind output_kind = OutputKind::Classifier;

        // true to L2 normalise the vector of an Embedding model.
        //
        // it has no effect on the other kinds.
        //
        // WHY IT MATTERS: a dot product of two normalised vectors is a
        // cosine similarity, and a dot product of raw ones is not: the
        // vector store of the application compares the vectors it is given,
        // and it must know whether they were normalised (OnDemandResult
        // reports it in `normalized`).
        bool normalize_output = false;

        // ----------------------------------------------------------------
        // the TEXT GENERATOR of a Text model.
        // ----------------------------------------------------------------
        //
        // it is the SEAM between the sdk and the text decoding, and it is
        // the reason the sdk does not link llama.cpp:
        //
        //   - the sdk runs the network (the vision encoder, the text
        //     encoder) and it NEVER decodes a text: it has no tokenizer and
        //     no llama,
        //   - the application provides the decoding, and it links
        //     whatever it wants (llama.cpp, a tokenizer of huggingface,
        //     a remote service).
        //
        // the signature is the ids in, the text out: the sdk gives the ids
        // of the prompt (prompt_ids) and the ids that the network produced,
        // and takes the text back.
        //
        // it is called from the worker thread of the model, and it must be
        // quick and thread safe.
        //
        // it is EMPTY by default: a Text model without a generator still
        // reports its ids in OnDemandResult::outputs, and the application
        // decodes them itself.
        TextGenerator text_generator;

        // the ids of the PROMPT of a Text model, empty when it has none.
        //
        // they are given to the text generator with the ids of the output.
        std::vector<int64_t> prompt_ids;

        // the maximum number of the tokens that the text generator may
        // produce.  0 means "the default of the generator".
        //
        // it is ENFORCED when the sdk owns the decoder (see
        // text_model_path): it is the max_new_tokens of the decode loop.
        // with the seam (text_generator) the sdk cannot enforce it, it only
        // carries it so that the deployment configures it in ONE place.
        int text_max_tokens = 0;

        // -----------------------------------------------------------------
        // the EMBEDDED text decoder of a vlm (llama.cpp, inside the sdk).
        // -----------------------------------------------------------------
        //
        // WHY IT IS A FIELD OF THE SDK AND NOT A CALLBACK:
        //
        // the decode of the answer is a CPU work of SECONDS, and it must
        // happen AFTER the borrow of the npu cores is given back: the
        // detectors wait while the vlm holds the gate, and holding it for
        // the decode would stop every camera for that whole time.
        //
        // the sdk owns the gate, so it is the only one that knows where the
        // borrow ends.  it therefore owns the decoder too, and the fusion of
        // the image tokens into the prompt (the llava/fastvlm splice) is
        // written ONCE here instead of in every integration.
        //
        // EMPTY (the default): the model uses the seam above
        // (text_generator), and the historical behaviour is kept.
        std::string text_model_path;

        // the hidden size of the text model: it must be the LAST dimension
        // of the output of the vision encoder (896 for the fastvlm 0.5B).
        int text_hidden_size = 896;

        // the threads of the decode (it is a cpu work).
        int text_threads = 4;

        // the size of the context of the text model: it holds the prompt
        // AND the answer.
        int text_context_size = 2048;

        // the prompt of the question, with <image> where the picture goes.
        //
        // it is the chat template of the model, and an empty value keeps the
        // default of the sdk (the fastvlm/llava one).
        std::string text_prompt;
    };

    // ---------------------------------------------------------------------
    // the configuration of ONE camera.
    // ---------------------------------------------------------------------
    struct VPSDK_API CameraConfig {
        // the id of the camera.
        //
        // it is the index of the camera in the vector of the cameras of the
        // pipeline: it is the channel of the frames and the channel of the
        // results.
        int channel = 0;

        // the url of the stream of the camera (rtsp://...).
        //
        // it is empty when the frames are pushed by the application (see
        // Pipeline::push_frame).
        std::string url;

        // the scale of the output of the decoder, in percent (100 = the
        // resolution of the source, 50 = half of it on both axes).
        //
        // WHY IT EXISTS, AND WHY IT IS THE FIRST KNOB OF A TWELVE CAMERA
        // DEPLOYMENT:
        //
        // the vpu decodes and the vpu encodes, and the two of them are the
        // SAME silicon: a 1080p stream costs about twice the pixels of a
        // 720p one at every stage of the path (the decode, the osd, the
        // encode).  it was measured on the board: TWELVE 1080p streams
        // publish 11 to 16 pictures per second each, while FOUR publish 30
        // -- with NO model at all, so the limit is the video path and not
        // the inference.
        //
        // 0 means NO scaling: the picture keeps the resolution of its
        // source.  it is the default, because a deployment that does not
        // ask for a smaller picture must not silently get one.
        //
        // A NEGATIVE value means AUTO: the pipeline chooses the scale from
        // the number of the cameras, the geometry of the source and its
        // rate (see source_width/source_height/source_fps below), with the
        // capacity model of the vpu that was measured on this board.  it is
        // the mode of a deployment that does not want to guess.
        //
        // the ratio is applied to the width and to the height, and the
        // result is rounded down to a multiple of 16.
        int output_scale_percent = 0;

        // the geometry and the rate of the SOURCE, used by the AUTO scale
        // (they are ignored when output_scale_percent is not negative).
        //
        // they are HINTS: the decoder learns the real geometry when it
        // opens the stream, but the scale is decided BEFORE it opens, so a
        // wrong hint costs a wrong scale and not a failure.  1080p at 25
        // fps is the common case of a deployment of this board.
        int source_width = 1920;
        int source_height = 1080;
        int source_fps = 25;

        // the id of the model this camera watches.
        //
        // it must be the id of a model of the configuration of the        // pipeline.  several cameras may watch the SAME model: they then
        // share its session and the frames of the cameras are merged into
        // the batch axis of that session.
        std::string model_id;

        // the OTHER models this camera watches.
        //
        // IT IS EMPTY IN THE SIMPLE CASE, AND THE CAMERA THEN WATCHES ONLY
        // THE MODEL OF model_id.
        //
        // WHY IT EXISTS:
        //
        // a real deployment often wants SEVERAL models on the SAME stream:
        // a camera that watches people AND vehicles, or a camera whose
        // first model finds the objects and whose second model classifies
        // them.
        //
        // with ONE model per camera, that deployment needs either:
        //
        //   - SEVERAL PIPELINES, and each one decodes the stream AGAIN:
        //     the cma of the board is the scarce resource, and a second
        //     decoder of a 1080p stream is 8MB of cma, plus a second
        //     connection to the rtsp server.  it was measured on the board:
        //     the source of the second pipeline reports "the stream was
        //     dead" and rebuilds its decoder every five seconds.
        //
        //   - or a PUSH SOURCE, and the application decodes the stream
        //     once and feeds the pipelines by itself: it works, but the
        //     application must then own the decoding, and it must copy
        //     every picture.
        //
        // with a LIST of models, the stream is decoded ONCE, and the frames
        // are fanned out to the detectors: the source has several
        // successors, and each detector takes its own copy of the frames.
        // the decoder and the cma are paid once.
        //
        // THE EXAMPLE:
        //
        //     vpsdk::CameraConfig camera;
        //     camera.channel = 0;
        //     camera.url = "rtsp://...";
        //     camera.model_id = "detector";       // the first model
        //     camera.model_ids = {"classifier"};  // and another one
        //
        // the results of the two models are delivered to the SAME callback,
        // and the application tells them apart by the model id.
        //
        // WHY IT IS A SEPARATE FIELD AND NOT A CHANGE OF model_id:
        //
        // model_id is a STRING and it is the key that the existing
        // applications use.  a list would break them.  the list is
        // additive: an application that does not use it behaves exactly as
        // before.
        std::vector<std::string> model_ids;

        // the path of the stream that this camera publishes.
        //
        // it is empty when the camera does not publish anything (the
        // results are then delivered by the callback only).
        std::string publish_path;

        // ----------------------------------------------------------------
        // THE ADAPTIVE RATE OF THE CAMERA.
        // ----------------------------------------------------------------
        //
        // the decoder measures the pressure of the vpu (the backpressure of
        // its input queue) and the idle time, and it moves the rate of the
        // pictures that it PUBLISHES: it converges on the highest rate that
        // the vpu sustains.
        //
        // WHY IT MATTERS:
        //
        // the rate used to be a number that the application wrote, and the
        // application does not know the capacity of the vpu: it depends on
        // the resolution, on the number of the streams, on the bitrate and
        // on what the rest of the pipeline holds.  a rate that is too high
        // saturates the decoder, and a rate that is too low throws away the
        // pictures that the board could have decoded.
        //
        // IT IS ON BY DEFAULT, and the reason is measured on the board
        // (2026-12-15, 12 cameras of 1920x1080 in the SDK):
        //
        // without the loop, the pipeline decodes more than it can consume:
        // the input queue of the decoder stays full, the feeder blocks in
        // VDEC_SendStream, the receive queue of its socket grows to
        // megabytes, and the streams that starve never publish a picture
        // again (2357 rebuilds of the session in one 70 minute run, 3 of the
        // 12 cameras dead).
        //
        // with the loop, the same 12 streams all keep publishing: the
        // controller finds the rate that the vpu sustains, and every source
        // keeps draining its socket.
        //
        // a deployment that wants a FIXED rate turns it off explicitly.
        bool adaptive_rate = true;

        // ----------------------------------------------------------------
        // WHAT THE ADAPTIVE RATE IS ALLOWED TO SLOW DOWN.
        // ----------------------------------------------------------------
        //
        // the rate of the decoder feeds BOTH the detection and the video
        // that is published, and they have very different needs: the
        // detection is the expensive one (the npu), and the video is the one
        // that the user WATCHES.
        //
        // when this is true (the default), the rate that the controller
        // decides is applied to the DETECTION only: the pictures of the
        // video keep flowing at the rate of the camera, and the detector
        // drops the surplus on its own queue (it already does, by channel,
        // and it keeps the freshest frames).
        //
        // when it is false, the historical behaviour is kept: the
        // controller slows the publication down, and the video with it.
        //
        // WHY THE DEFAULT IS TRUE:
        //
        // measured on the board with twelve 1080p cameras, the adaptive
        // rate cut the video from 17 fps to 6.6 fps while the detections
        // per second did not improve: the video lost two thirds of its
        // pictures, and the bitrate fell from 2.4 Mbps to 0.55 Mbps (a
        // visibly worse picture), for a detector that was already
        // saturated either way.
        bool adaptive_rate_detection_only = true;

        // the bounds of the adaptive rate, in pictures per second.
        //
        // the minimum is the floor of the quality (a stream that publishes
        // nothing is worse than one that publishes few pictures), and the
        // maximum is the rate of the camera (the controller must not invent
        // pictures that the camera did not send).
        double adaptive_min_fps = 1.0;
        double adaptive_max_fps = 30.0;

        // ----------------------------------------------------------------
        // THE SEVERAL STREAMS OF ONE CAMERA.
        // ----------------------------------------------------------------
        //
        // a real deployment publishes SEVERAL streams out of ONE camera:
        // the same picture is republished under different names (a low
        // resolution for a wall display and a high resolution for the
        // recorder), or the same picture is published to several consumers.
        //
        // this list declares the ADDITIONAL paths of the camera, and it is
        // ADDITIVE: a camera that does not use it publishes exactly one
        // stream, exactly as before.
        //
        // WHY THE STREAMS OF A CAMERA MUST SHARE THEIR TRACK IDS:
        //
        // the streams are the SAME picture, and they are detected
        // INDEPENDENTLY (each stream has its own detector and its own
        // boxes).  a tracker that is keyed by the STREAM gives three
        // different ids to the same person (one per stream), and a count
        // counts him three times.  the tracker of the sdk is keyed by the
        // SOURCE CAMERA (the identity of the SCENE), and the streams of a
        // camera therefore share the ids of their tracker: a count counts
        // a person ONCE, and the three streams show the SAME id.
        //
        // it is the same rule as the one of the OSD: the boxes of a stream
        // are the boxes of the camera, drawn on the picture of that stream.
        //
        // THE EXAMPLE:
        //
        //     vpsdk::CameraConfig camera;
        //     camera.channel = 0;
        //     camera.url = "rtsp://...";
        //     camera.model_id = "detector";
        //     camera.publish_path = "/live0";
        //     camera.publish_paths = {"/live1", "/live2"};
        //
        // the three streams carry the same picture and the same ids, and
        // they are three independent encoders.
        //
        // WHY A LIST AND NOT A CHANGE OF publish_path:
        //
        // publish_path is a STRING and it is the key that the existing
        // applications use.  a list would break them.  the list is
        // additive: an application that does not use it behaves exactly as
        // before.
        std::vector<std::string> publish_paths;

        // the port of the rtsp server that publishes the stream.
        //
        // 0 means "the default of the sdk" (9000).  several cameras may
        // publish on the SAME port: they then share the same server.
        int publish_port = 0;

        // the target bitrate of the published stream, in kbit/s.
        int bitrate_kbps = 4096;

        // the number of the frames between two key frames of the published
        // stream.
        //
        // the gop is counted in FRAMES, so its DURATION depends on the rate
        // the stream really produces: twenty five frames are one second at
        // 25 fps, and three seconds at 8 fps.  a client that joins the
        // stream waits for a key frame before it can show anything, so a
        // long gop is a long black screen, and a client that gives up in
        // between reports the stream as broken.
        //
        // it is the reason of the default: ten frames keep the wait short
        // even when the board is loaded, and the cost of the extra key
        // frames is small at the bitrates of the publication.
        int gop_size = 10;

        // ----------------------------------------------------------------
        // THE SIZE OF THE PUBLISHED PICTURE.
        // ----------------------------------------------------------------
        //
        // it is NOT a configuration: the published picture has ALWAYS the
        // size of the source, and this is not an accident.
        //
        // WHY:
        //
        //   - the decoder writes its dma buffers with the geometry of the
        //     stream it receives, and the osd blends its overlays in
        //     place, IN THE DEVICE MEMORY: the picture that reaches the
        //     encoder is the picture of the camera, byte for byte, and the
        //     encoder opens its stream with the geometry of the frame it
        //     receives.
        //
        //   - a scaling between the decoder and the encoder would have to
        //     be done by the cpu (a copy of every picture on the host),
        //     or by a resizer of the device that the sdk does not have in
        //     its pipeline.
        //
        //   - the scale that the decoder itself can do (the vpu scales for
        //     almost free) is the only one that is allowed, and it is NOT
        //     exposed here on purpose: it changes the geometry of the
        //     source itself, and the deployment that needs it must know
        //     that the published stream is smaller than the stream of the
        //     camera.
        //
        // the published stream is therefore ALWAYS the size of the source,
        // and the deployments that need a smaller stream must scale it at
        // the source (the camera itself, or the decoder).
        //
        // the published frame rate is the MEASURED frame rate of the
        // source (meta->fps), for the same reason.
        // ----------------------------------------------------------------

        // the priority of the camera INSIDE its model.
        //
        // it is the order in which the cameras are served when the merge
        // builds a batch that is not full: the critical camera is served
        // first, and the fairness of the rotation is kept for the cameras
        // of the SAME priority.
        int priority = 0;
    };

    // ---------------------------------------------------------------------
    // the configuration of the OSD (the drawing of the detections).
    // ---------------------------------------------------------------------
    struct VPSDK_API OsdConfig {
        // the drawing of the detections.
        //
        // when it is OFF, the osd node is NOT created at all: the picture
        // of the decoder goes straight to the encoder.
        //
        // it is the switch that tells whether a problem comes from the
        // drawing or from the rest of the pipeline, and it is useful to the
        // applications that want the raw picture of the camera.
        bool enabled = true;

        // ----------------------------------------------------------------
        // the MODELS whose boxes are drawn on the published picture.
        // ----------------------------------------------------------------
        //
        // AN EMPTY LIST MEANS "ONLY THE MAIN MODEL": the osd draws the
        // boxes of the model_id of the camera, exactly as it did before
        // this option existed.  a deployment that does not use it behaves
        // exactly as before.
        //
        // WHY IT EXISTS:
        //
        // a camera may watch SEVERAL models (CameraConfig::model_ids), and
        // the deployment usually wants to SEE the boxes of all of them: a
        // camera that watches a person detector and a vehicle detector must
        // show both, otherwise the published stream does not show what the
        // pipeline knows.
        //
        // WITHOUT IT, the application had to draw the boxes of the
        // additional models ITSELF, on the frames it received, and to push
        // the annotated frames back into the pipeline: that is a copy of
        // every picture on the host, and it defeats the zero copy path of
        // the video.
        //
        // THE EXAMPLE:
        //
        //     vpsdk::OsdConfig osd;
        //     osd.draw_models = {"detector", "classifier"};
        //
        // the boxes of the two models are drawn together, and the results
        // of the two models are delivered to the SAME callback, where the
        // application tells them apart by the model id.
        //
        // A MODEL ID THAT THE CAMERA DOES NOT WATCH IS IGNORED: the osd
        // simply draws nothing for it.
        //
        // WHY IT IS A LIST AND NOT A BOOLEAN:
        //
        // "draw all the models" would draw the boxes of a model that the
        // deployment does not want to show (a debug model, a model of
        // another camera). the list is EXPLICIT, and it is the policy of
        // the deployment.
        std::vector<std::string> draw_models;

        // draw the boxes of the detections.
        bool show_bbox = true;

        // draw the label (the name of the class and the score) of the
        // detections.
        bool show_label = true;

        // ------------------------------------------------------------------
        // draw the ID of the TRACK in front of the label of the box.
        //
        // it is ON by default, and it is what makes the id of the object
        // visible in the published stream ("#42 person 0.87").
        //
        // WHY IT MATTERS:
        //
        // the id is the part of the tracking that the BUSINESS needs: it is
        // what tells the objects apart, and it is what a count of the
        // objects is built on.  the ids of the streams of a camera are the
        // same (see CameraConfig::publish_paths), and the operator sees the
        // same id in the three streams of a camera.
        //
        // WHY IT IS A SWITCH:
        //
        // the id is a PART OF THE TEXT of the label, and the text is the
        // key of the cache of the rasterized labels of the hardware path.
        // a deployment that does not want the id in the picture turns it
        // off, and it gets the labels that are the same from one frame to
        // the next (a stable cache), which is the fast path.
        //
        // it does NOT turn the tracking off: the ids are still computed
        // and they are still reported in the Detection of the public api
        // (Detection::track_id).  only the DRAWING of the id is affected.
        // ------------------------------------------------------------------
        bool show_track_id = true;

        // draw the status line (the frame rate and the number of the
        // objects) in the top left corner of the picture.
        bool show_fps = true;

        // ------------------------------------------------------------------
        // draw the TRAJECTORY of the tracker of every detection.
        //
        // WHY IT IS OFF BY DEFAULT:
        //
        // the trajectory and the boxes of the sub targets are the two things
        // that the 2d engine of the device CANNOT draw: they need the whole
        // picture (a line, or a box of a sub target, is not a border of a
        // rectangle of the target).  as soon as one of them is asked for, the
        // osd node must build the FULL SCREEN rgba overlay of the host and
        // let the device blend it: 8MB of upload in the dma memory per
        // frame, two full screen memsets, and a full screen pixel loop on
        // the cpu.
        //
        // the price of that path is not only the cpu: the measurement on the
        // board showed that the blend of the overlay produces a SOLID GREEN
        // picture when the pool of the device is under pressure (the 2d
        // engine accepts the job and writes a green frame instead of the
        // picture).
        //
        // a deployment that wants the trajectories pays for them knowingly:
        // it turns this on, and it gets the slow path.
        // ------------------------------------------------------------------
        bool show_tracks = false;

        // ------------------------------------------------------------------
        // draw the boxes of the SUB TARGETS (the objects inside the objects:
        // the wheels of a car, the faces of a person).
        //
        // it is the same trade-off as the trajectories: the sub targets are
        // not the borders of the target, and they need the rgba overlay of
        // the host.
        // ------------------------------------------------------------------
        bool show_sub_targets = false;

        // the thickness of the border of the boxes, in pixels.
        int bbox_thickness = 2;

        // the size of the text of the labels, in pixels.
        int label_font_size = 20;

        // the path of the font of the labels.
        //
        // it is empty when the labels are drawn with the Hershey font of
        // the opencv (no font file is needed, but no chinese text either).
        std::string font_path;

        // HOW THE BOXES ARE DRAWN.
        //
        // the three modes are the three generations of the drawing, and
        // they are NOT equivalent: they differ by the memory traffic and by
        // the latency.
        enum class DrawMode {
            // the boxes are drawn on an rgba overlay that the device
            // blends in the picture.
            //
            // it is the historical path: 30MB of memory traffic and about
            // 53ms per frame on a 1080p picture of a K3, and a pool of 48MB
            // of dma memory per channel.
            Overlay,

            // the boxes are drawn by the 2d engine of the device.
            //
            // the drawing is correct, but the sdk of the vendor waits for
            // the fence of every task of the job: 207ms per frame on a K3.
            // it is NOT usable for a live pipeline.
            Device2d,

            // the boxes are drawn IN PLACE, directly in the picture of the
            // device.
            //
            // the picture of the device is mmap'ed in the address space of
            // the host, so the cpu writes the pixels where they lie: a few
            // microseconds, no dma memory for the overlay, and the 2d
            // engine of the device is not used at all.
            //
            // it is the DEFAULT and the right mode for a live pipeline.
            //
            // THE LAST SENTENCE IS NO LONGER TRUE (it is kept for the
            // history): InPlace waits for the lease of the pixels with
            // acquire_exclusive(), and the detector holds that lease while
            // it reads the picture, so the video thread sleeps until the
            // inference is done reading.  measured on the board: 19
            // pictures per second against 75 for ZeroCopy.  the default is
            // therefore ZeroCopy.
            InPlace,

            // the boxes are drawn in the picture of the DECODER itself, and
            // not even a copy of the picture is made.
            //
            // the coordination with the detector is done by the LEASE of
            // the pixels of the frame: the detector holds it while it reads
            // the picture, the osd holds it while it writes the borders.
            //
            // it is the fastest path (nothing is copied at all), and it is
            // the one that requires the detection to be asynchronous.
            ZeroCopy,
        };

        // the mode of the drawing of the boxes.
        //
        // THE DEFAULT IS ZeroCopy, AND IT IS A MEASURED CHOICE:
        //
        // InPlace waits for the lease of the pixels with acquire_exclusive(),
        // and the detector holds that lease while it reads the picture: the
        // video thread of a camera therefore SLEEPS until the inference has
        // finished reading the whole picture, on every frame, for every
        // camera.  ZeroCopy tries the lease and falls back to the copy when
        // the detector holds it, so the video thread never waits.
        //
        // MEASURED ON THE BOARD (twelve 1080p cameras, batch 4, publishing):
        //
        //   InPlace   : 3735 pictures in 200 s   (~19 per second)
        //   ZeroCopy  : 11196 pictures in 150 s  (~75 per second)
        //   no osd    : 11494 pictures in 150 s  (~77 per second)
        //
        // so the drawing with ZeroCopy is nearly FREE (75 against 77), and
        // InPlace costs three quarters of the throughput.
        DrawMode draw_mode = DrawMode::ZeroCopy;

        // fall back to the drawing on the cpu when the device cannot draw.
        //
        // it is on by default: a frame that cannot be annotated is still
        // published, it is just slower.  turn it off for a pipeline that
        // must be strictly zero copy (a frame that cannot be annotated is
        // then not published at all).
        bool fallback_to_cpu = true;

        // wait for the readers of the picture (the detector) before the
        // borders are written.
        //
        // it is only meaningful in the ZeroCopy mode.  when it is off, the
        // drawing falls back to the copy of the picture when a reader is
        // busy.
        bool wait_for_zero_copy = true;

        // draw the text of the labels with the DEVICE (the 2d engine), and
        // not with the cpu.
        //
        // WHY IT MATTERS (measured on the board, the 2026-12-17, twelve
        // streams): the rasterisation of the label on the host costs 0.8 to
        // 2.8 ms per frame, and it runs on EVERY camera at the same time. it
        // is the reason of the whole rgba overlay fallback as well: the osd
        // node refuses its hardware paths (the boxes of the 2d engine AND
        // the mask of the v2d) as soon as a label must be drawn and the
        // device cannot draw it (see needs_cpu_overlay).
        bool device_labels = true;

        // draw the boxes as an A8 MASK with the 2d engine (the mode 4 of the
        // reference sample).
        //
        // it is the path that keeps the zero copy when the rgba overlay
        // pool cannot be created, and it is the cheapest drawing of the
        // device: the cost is constant (3.7 ms for 1 box and for 20 boxes).
        bool v2d_mask_boxes = false;

        // draw the picture ONCE per camera and let the branches of the
        // several published streams reuse the drawn picture.
        //
        // WHY: the drawing is what forces every branch to hold its own copy
        // of the picture. with one drawing per camera, the branches publish
        // the picture of the source as it is: this is where the memcpy of
        // 500 MB/s and the rasterization of the labels disappear.
        //
        // it does nothing when a camera is published once.
        bool draw_once_per_camera = false;
    };

    // ---------------------------------------------------------------------
    // the PROFILE of a workload: the intent, instead of the knobs.
    // ---------------------------------------------------------------------
    //
    // the knobs of an on demand trigger (the debounce, the tokens, the
    // threads of the text model) are the interface of the SCHEDULER, and
    // an operator who wants "every camera, every minute" should not have
    // to know what a thread is.
    //
    // a profile is a STARTING POINT, never a lock: it fills the fields of
    // the trigger, and any field set afterwards WINS.
    //
    // THE NUMBERS COME FROM THE MEASUREMENTS ON THE K3 (a 0.5B vlm, twelve
    // cameras): the episodic model serves about twenty runs per minute,
    // and one run takes about three seconds.  a profile cannot raise that
    // capacity -- no configuration can -- it only spends it well.
    enum class WorkloadProfile {
        // every camera is surveyed, and the text is short: the coverage
        // is the goal, and the latency of one run matters less.
        Patrol,

        // the events matter: a short debounce, a priority on the important
        // triggers, and a short text.
        Alert,

        // the default: a middle ground.
        Balanced,
    };

    // fills the knobs of the trigger from the profile and the number of
    // the cameras it serves.
    //
    // THE FIELDS THAT ARE FILLED: debounce_ms, global_debounce_ms,
    // max_runs_per_window and priority.  the model and the text knobs
    // (max_tokens, text_threads) are NOT here: they belong to the
    // ModelConfig of the episodic model, and see
    // apply_profile(ModelConfig&, ...).
    //
    // it is idempotent: applying it twice is applying it once, unless the
    // fields were changed in between.
    VPSDK_API void apply_profile(OnDemandTriggerConfig& trigger,
                                 WorkloadProfile profile,
                                 int camera_count);

    // fills the knobs of the TEXT model from the profile and the number of
    // the cameras: max_tokens and text_threads.
    //
    // the fields are filled ONLY when they are still the defaults of
    // ModelConfig: an explicit value set by the application wins.
    VPSDK_API void apply_profile(ModelConfig& model,
                                 WorkloadProfile profile,
                                 int camera_count);

    // ---------------------------------------------------------------------
    // the configuration of a PIPELINE.
    // ---------------------------------------------------------------------
    struct VPSDK_API PipelineConfig {
        // the cameras of the pipeline.
        std::vector<CameraConfig> cameras;

        // the models of the pipeline.
        std::vector<ModelConfig> models;

        // the drawing of the detections.
        OsdConfig osd;

        // the callback that receives the results of the detections.
        //
        // it is optional: a pipeline that only publishes the annotated
        // streams does not need it.
        ResultCallback on_result;

        // the TRIGGERS of the pipeline.
        //
        // a trigger is a CONDITION on the detections: the application
        // declares what it waits for ("a person on the camera 2, with a
        // score above 0.6"), and the sdk delivers only the results that
        // match.
        //
        // it is optional: a pipeline that consumes every result through the
        // callback above does not need it.
        std::vector<TriggerConfig> triggers;

        // the callback that receives the events of the triggers.
        //
        // it is called from the thread of the detection, like the callback
        // of the results: it must return QUICKLY.
        //
        // it is optional: a pipeline that only counts the triggers (the
        // report does it) does not need it.
        TriggerCallback on_trigger;

        // ----------------------------------------------------------------
        // the ON DEMAND TRIGGERS of the pipeline.
        // ----------------------------------------------------------------
        //
        // an on demand trigger is a trigger that ASKS AN EPISODIC MODEL TO
        // RUN when its condition is met.
        //
        // WHY IT EXISTS:
        //
        // the triggers of the pipeline above DELIVER events to the
        // application: the application decides what to do with them.  an on
        // demand trigger does something else: it starts a run of an
        // episodic model (a vlm, a heavy recogniser), and that model takes
        // the cores of the npu exclusively while it runs.
        //
        // THE EXAMPLE:
        //
        //     vpsdk::PipelineConfig config;
        //
        //     vpsdk::ModelConfig vlm;
        //     vlm.id = "vlm";
        //     vlm.model_path = "vision_encoder.onnx";
        //     vlm.on_demand = true;
        //     vlm.reserved_cores = 4;
        //     config.models.push_back(vlm);
        //
        //     vpsdk::OnDemandTriggerConfig trigger;
        //     trigger.id = "describe_the_scene";
        //     trigger.model_id = "vlm";            // the model to run
        //     trigger.watched_model_id = "guard";  // the detector to watch
        //     trigger.label = "person";
        //     trigger.min_score = 0.6f;
        //     config.on_demand_triggers.push_back(trigger);
        //
        // the pipeline then runs the vlm by itself every time a person is
        // detected by the "guard" model with a score above 0.6, and the
        // result of the run is delivered to the callback of the results.
        //
        // IT IS OPTIONAL: a pipeline that asks for the runs by itself (see
        // Pipeline::run_on_demand_model) does not need it.
        std::vector<OnDemandTriggerConfig> on_demand_triggers;

        // ----------------------------------------------------------------
        // the callback that receives the results of the EPISODIC models.
        // ----------------------------------------------------------------
        //
        // it is called from the thread of the run, and it must return
        // QUICKLY.
        //
        // IT IS OPTIONAL: the results of an episodic model are also
        // delivered by the callback of the results above (they carry their
        // own model id), and an application that uses only that one does
        // not need this callback.
        OnDemandCallback on_demand_result;

        // the log of the framework goes to the console.
        bool log_to_console = true;

        // the log of the framework goes to this file.
        //
        // it is empty when the log does not go to a file.
        //
        // IT ALSO RECEIVES THE TRACES OF THE MEDIA SDK.
        //
        // the media sdk of spacemit writes its own traces ("[MPP-DEBUG]",
        // ...) on the standard output of the process, and the level of the
        // vendor cannot be changed for the plugins of the codec (they hold
        // their own copy of the logger).  when this field is not empty,
        // the sdk redirects the standard output to this file: the traces
        // of the vendor land in the file, and the console keeps only the
        // lines of the framework.
        //
        // the environment variable VPSDK_LOG_FILE overrides this field.
        std::string log_file;

        // the LEVEL of the log: "error", "warn", "info", "debug", "trace".
        //
        // it is "info" by default: the debug level of the framework writes
        // one line per frame, and it is not readable.
        //
        // the environment variable VPSDK_LOG_LEVEL overrides this field.
        std::string log_level = "info";

        // VERIFY the structure of the pipeline before it is started.
        //
        // it throws a vpsdk::Error when the pipeline is broken (a cycle, a
        // node without a successor that is not a sink, ...).  it is on by
        // default: a broken pipeline is reported when it is BUILT, and not
        // when it misbehaves at run time.
        bool check_pipeline = true;

        // the seed of the random generator of the engine.
        //
        // it is only used by the tools that need a deterministic behaviour.
        int random_seed = 0;
    };

} // namespace vpsdk
