#pragma once

/*
* ############################################################################
* vpsdk_pipeline.h
*
* the PUBLIC API of the sdk.
*
* ############################################################################
* WHAT THE SDK IS:
*
* a video analytics pipeline that runs on an edge board:
*
*     rtsp camera --> hardware decoder --> detection (npu) --> osd
*                  --> hardware encoder --> rtsp server --> the clients
*
* the whole video path stays in the memory of the device: the picture is
* never copied to the heap of the host between the decoder and the encoder.
* the ONLY copy is the one the inference needs, and it is made ONCE, on
* demand, at the resolution of the input of the network.
*
* ############################################################################
* WHAT THE API HIDES:
*
* the internals of the engine (the node graph, the queues, the dma
* buffers, the sessions of the npu, the rtsp server) are NOT in the public
* headers.  an application that uses the sdk:
*
*   - does not inherit from anything,
*   - does not attach the nodes to each other,
*   - does not know what a node is,
*   - does not include the headers of the engine,
*   - does not link against the opencv (unless it pushes frames itself).
*
* the configuration is DATA and the results are DATA: the two of them are
* the whole contract.
*
* ############################################################################
* THE THREADS:
*
* a pipeline owns several threads (the decoder, the merge of the batches,
* the inference, the osd, the encoder, the rtsp server).  they are all
* stopped by stop() and by the destructor of the pipeline.
*
* the callback of the results is called from the thread of the detection:
* it must be quick and it must not block.
* ############################################################################
* THE THREAD SAFETY (the contract of the methods):
*
*   - the CONSTRUCTOR and the DESTRUCTOR are NOT thread safe: the pipeline
*     must be built before it is shared, and it must be destroyed when
*     nobody uses it any more.
*
*   - start() and stop() ARE thread safe with respect to each other: they
*     are guarded by the mutex of the state of the pipeline.  start() on a
*     running pipeline does nothing, and stop() on a stopped pipeline does
*     nothing.
*
*   - start() is NOT safe with respect to the other methods: it must be
*     called before the pipeline is used.
*
*   - ALL the READERS (running(), stream_url(), camera_status(),
*     camera_statuses(), stats(), trigger_statuses(), report(),
*     uptime_ms(), on_demand_pending()) are thread safe: they can be
*     called from any thread, and from any number of threads, at any
*     time, while the pipeline runs.
*
*   - push_frame() and run_on_demand_model() are thread safe: they can be
*     called from any thread.  they do NOT block.
*
*   - the CALLBACKS are called from the threads of the pipeline: they must
*     be thread safe, and they must not call the methods of the pipeline
*     that take the locks of the pipeline (a deadlock is possible).
*
*   - the destructor waits for the threads: it must not be called from a
*     callback (a callback that destroys the pipeline destroys the thread
*     that calls it).
* ############################################################################
*/

#include "vpsdk/vpsdk_export.h"

#include <memory>
#include <string>
#include <vector>

#include "vpsdk/vpsdk_config.h"
#include "vpsdk/vpsdk_types.h"

namespace vpsdk {

    // ---------------------------------------------------------------------
    // a VIEW of a picture that the application pushes.
    // ---------------------------------------------------------------------
    // it is the ONLY type of the public api that carries pixels, and it is
    // a VIEW: the sdk does NOT copy it (the copy is made once, when the
    // frame enters the pipeline).
    //
    // the pixels are in BGR24 (the order of the channels of the opencv), 3
    // bytes per pixel.
    struct VPSDK_API ImageView {
        // the first byte of the picture.
        //
        // it must stay ALIVE until push_frame() returns.
        const uint8_t* data = nullptr;

        // the geometry of the picture, in pixels.
        int width = 0;
        int height = 0;

        // the number of the bytes of a row of the picture.
        //
        // 0 means "width * 3" (the rows are packed).
        int stride = 0;

        // the timestamp of the picture, in microseconds since the epoch of
        // the steady clock.
        //
        // 0 means "the sdk stamps it itself".
        int64_t pts_us = 0;

        // the number of the bytes of a row, resolved.
        int effective_stride() const {
            return stride > 0 ? stride : width * 3;
        }

        // true when the view holds a usable picture.
        bool valid() const {
            return data != nullptr && width > 0 && height > 0;
        }
    };

    // ---------------------------------------------------------------------
    // ONE named input tensor of a model.
    // ---------------------------------------------------------------------
    //
    // it is the generalisation of the picture: a model that takes SEVERAL
    // inputs (the text tower of a clip takes input_ids AND attention_mask,
    // both int64) cannot be fed by a single cv::Mat, and the sdk used to
    // have ONE input only (forward(blob)).
    //
    // THE VALUES ARE FLOATS, AND THE INT64 IS THE CASE THAT MATTERS:
    //
    // the ids of a tokenizer are integers, and a float32 represents every
    // integer up to 2^24 EXACTLY (the vocabulary of every model is far
    // below that).  the type field says what the model expects, and the
    // backend reinterprets the values as that type: an int64 input is
    // filled from the floats, exactly.
    struct VPSDK_API TensorInput {
        // the name of the input, as the model declares it ("input_ids",
        // "attention_mask", "pixel_values", ...).
        //
        // it must be the name of the model: the backend binds by name.
        std::string name;

        // the shape of the tensor, in the order of the model.
        std::vector<int64_t> shape;

        // the elements, in the order of the memory (row major).
        //
        // the size must be the product of the shape.
        std::vector<float> values;

        // the type of the elements, as the model declares it.
        enum class ElementType {
            // a float32 tensor: the values are given as they are.
            Float32 = 0,
            // an int64 tensor: the values are converted (a token id).
            Int64 = 1,
            // an int32 tensor: the values are converted.
            Int32 = 2,
        };
        ElementType type = ElementType::Float32;

        // true when the tensor is usable: a name, a shape and the values.
        bool valid() const {
            if (name.empty() || shape.empty()) {
                return false;
            }
            int64_t count = 1;
            for (const int64_t dim : shape) {
                if (dim <= 0) {
                    return false;
                }
                count *= dim;
            }
            return static_cast<int64_t>(values.size()) == count;
        }
    };

    // ---------------------------------------------------------------------
    // a model that the pipeline left out.
    // ---------------------------------------------------------------------
    //
    // it is what Pipeline::skipped_models() returns for every model whose
    // ModelConfig::on_unavailable is Skip and that could not be made
    // available.
    //
    // WHY THE APPLICATION MUST READ IT:
    //
    // a pipeline that loses a model still runs, and it looks healthy: the
    // frames flow, the report says "running", and the detections of the lost
    // model are simply absent.  the reason ("the gguf is truncated", "the
    // onnx is not there") is the difference between a deployment that works
    // and a deployment that silently does half of its job.
    struct VPSDK_API SkippedModel {
        // the id of the model, as the configuration declares it.
        std::string model_id;

        // the kind of the failure, from the taxonomy of ErrorCode
        // (ModelLoadFailed for a model that could not be loaded).
        ErrorCode code = ErrorCode::Unknown;

        // the human readable reason: it names the file and the failure.
        std::string reason;

        // true when the failure is about the model of the npu, false when
        // it is about the text decoder of a vlm (the gguf).
        //
        // the two are different files of the same model, and the operator
        // fixes them in different places.
        bool text_decoder = false;
    };

    // ---------------------------------------------------------------------
    // the PIPELINE.
    // ---------------------------------------------------------------------
    class VPSDK_API Pipeline {
    public:
        // build a pipeline from a configuration.
        //
        // it does NOT start anything: the pipeline is built, its structure
        // is checked, and the application starts it when it is ready.
        //
        // it throws a vpsdk::Error when the configuration is broken (a
        // camera that watches an unknown model, a duplicate id of a model,
        // a model without a path, ...).
        explicit Pipeline(const PipelineConfig& config);

        ~Pipeline();

        // the pipeline cannot be copied: it owns threads and dma buffers.
        Pipeline(const Pipeline&) = delete;
        Pipeline& operator=(const Pipeline&) = delete;

        // -----------------------------------------------------------------
        // START the pipeline.
        // -----------------------------------------------------------------
        //
        // it is idempotent: starting a pipeline that is already running
        // does nothing.
        //
        // it throws a vpsdk::Error when the pipeline cannot be started
        // (the hardware decoder is not available on this machine, the
        // model cannot be loaded, ...).
        //
        // IT THROWS A vpsdk::Error WHEN THE PIPELINE WAS STOPPED.
        //
        // a pipeline that was stopped CANNOT be started again: the stop
        // released the decoders, the encoders, the sessions of the npu and
        // the buffers of the device, and they are gone.  the application
        // must build a NEW pipeline.
        //
        // (it was measured on the board: without this check, the second
        // start returned normally, the pipeline reported that it was
        // running, and it published NOTHING at all, for ever.  a silent
        // pipeline is worse than a refused one.)
        //
        // THREAD SAFETY: it is safe with respect to stop(), and it must
        // not be called concurrently with the other methods.
        void start();

        // -----------------------------------------------------------------
        // STOP the pipeline.
        // -----------------------------------------------------------------
        //
        // it is idempotent, and it is called by the destructor of the
        // pipeline.  it waits for the threads to leave: the streams are
        // closed and the dma buffers are given back to the device.
        //
        // IT IS FINAL: a stopped pipeline cannot be started again (see
        // start() above).
        //
        // THREAD SAFETY: it is safe with respect to start(), and it is
        // safe to call it twice (it is idempotent).  it WAITS for the
        // threads to leave, and it must not be called from a callback.
        void stop();

        // true when the pipeline is running.
        //
        // it is the state of the pipeline and not only a flag: a pipeline
        // that was built and never started, and a pipeline that was
        // stopped, are NOT running.
        //
        // THREAD SAFETY: it is safe to call it from any thread, at any
        // time, while the pipeline runs.
        bool running() const;

        // -----------------------------------------------------------------
        // PUSH a picture into the pipeline.
        // -----------------------------------------------------------------
        //
        // it is the entry point of the applications that have their own
        // source of pictures (a camera driver, a file, a network socket, a
        // test harness).
        //
        // it only works for the cameras whose url is EMPTY: a camera with
        // a url is fed by the decoder of the pipeline, and pushing a
        // picture into it would fight the decoder.
        //
        // it returns false when the picture was refused (the camera is not
        // a push camera, the picture is empty, the pipeline is not running).
        //
        // IT DOES NOT BLOCK: the picture is put in the queue of the
        // pipeline, and the caller goes on.  the queue is bounded: when the
        // pipeline is slower than the caller, the OLDEST pictures are
        // dropped, and a live pipeline wants the freshest pictures.
        //
        // THREAD SAFETY: it is safe to call it from any thread, and from
        // any number of threads at the same time.
        bool push_frame(int channel, const ImageView& image);

        // -----------------------------------------------------------------
        // the URL of the stream of a camera.
        // -----------------------------------------------------------------
        //
        // it is empty when the camera publishes nothing, or when its stream
        // is not mounted yet.
        //
        // THE HONESTY OF THE URL:
        //
        // the url is only returned when the stream is REALLY mounted: a url
        // that does not serve anything is worse than no url at all.
        //
        // THREAD SAFETY: it is safe to call it from any thread.
        std::string stream_url(int channel) const;

        // -----------------------------------------------------------------
        // ASK AN EPISODIC MODEL TO RUN.
        // -----------------------------------------------------------------
        //
        // it starts a run of a model whose ModelConfig::on_demand is true.
        // the model takes the cores of the npu EXCLUSIVELY while it runs,
        // and the detectors that run continuously STOP submitting during
        // that time.
        //
        // IT DOES NOT BLOCK:
        //
        // the request is queued, and the run happens in the worker of the
        // model.  the application goes on, and it receives the result
        // through the callback of the results (or through the callback of
        // the on demand results).
        //
        // IT IS THE MANUAL TRIGGER:
        //
        // the on demand triggers of the configuration (see
        // PipelineConfig::on_demand_triggers) ask for the runs by
        // themselves, when a detection matches.  this method is the MANUAL
        // counterpart: the application decides, for itself, when the
        // episodic model must run (a request that arrives on the network, a
        // plan that is replayed, a test).
        //
        // it returns false when the request was refused (the model is
        // unknown, it is not episodic, a run is already pending, ...).
        //
        // THREAD SAFETY: it is safe to call it from any thread.
        bool run_on_demand_model(const std::string& model_id);

        // -----------------------------------------------------------------
        // ASK AN EPISODIC MODEL TO RUN, with explicit inputs.
        // -----------------------------------------------------------------
        //
        // it is the same run as above, with the INPUTS given by the
        // application instead of the last picture of the detector.
        //
        // WHY IT EXISTS:
        //
        // a model is not always "a picture in, a class out".  the text tower
        // of a clip takes input_ids AND attention_mask (two int64 tensors),
        // and a vlm takes the embeddings of the picture AND the ids of the
        // prompt.  the single picture of the detector cannot express that,
        // and the sdk had no way to feed them.
        //
        // THE INPUTS ARE THE WHOLE INPUT OF THE MODEL: they are bound by
        // name, and the model must declare exactly those names.  the
        // picture of the detector is NOT added.
        //
        // it returns false when the request was refused (the model is
        // unknown, it is not episodic, a run is already pending, an input is
        // not valid, ...).
        //
        // THREAD SAFETY: it is safe to call it from any thread.
        bool run_on_demand_model(const std::string& model_id,
                                 const std::vector<TensorInput>& inputs);

        // -----------------------------------------------------------------
        // true when an episodic model is waiting for a run.
        // -----------------------------------------------------------------
        //
        // it is the answer to "is the pipeline busy?": an application that
        // pushes a stream of requests uses it to avoid piling them up.
        //
        // THREAD SAFETY: it is safe to call it from any thread.
        bool on_demand_pending(const std::string& model_id) const;

        // -----------------------------------------------------------------
        // the STATUS of a camera.
        // -----------------------------------------------------------------
        //
        // it throws a vpsdk::Error when the channel is unknown.
        //
        // THREAD SAFETY: it is safe to call it from any thread.
        CameraStatus camera_status(int channel) const;

        // the status of EVERY camera, in the order of the configuration.
        //
        // THREAD SAFETY: it is safe to call it from any thread.
        std::vector<CameraStatus> camera_statuses() const;

        // -----------------------------------------------------------------
        // the STATISTICS of the pipeline.
        // -----------------------------------------------------------------
        //
        // THREAD SAFETY: it is safe to call it from any thread.  the
        // counters it reads are updated by the threads of the pipeline,
        // and they are therefore APPROXIMATE: they are a snapshot of a
        // moving system, and two calls in a row can return two different
        // values.
        PipelineStats stats() const;

        // -----------------------------------------------------------------
        // the STATUS of the TRIGGERS.
        // -----------------------------------------------------------------
        //
        // it is a snapshot of the number of the firings of each trigger.
        //
        // it is the answer to the question of the operator: "did the alarm
        // fire?  how many times?".
        //
        // THREAD SAFETY: it is safe to call it from any thread.
        std::vector<TriggerStatus> trigger_statuses() const;

        // -----------------------------------------------------------------
        // the REPORT of the pipeline.
        // -----------------------------------------------------------------
        //
        // it is a human readable text: the allocation of the cores of the
        // npu, the sessions that are alive, the counters of the detection.
        //
        // it is the answer to the question of the operator: "what is
        // running, and how fast is it?".
        //
        // THREAD SAFETY: it is safe to call it from any thread.
        std::string report() const;

        // -----------------------------------------------------------------
        // the MODELS that the pipeline left out.
        // -----------------------------------------------------------------
        //
        // it is the list of the models whose ModelConfig::on_unavailable is
        // Skip and that could not be made available: the pipeline runs with
        // the rest of its models, and this is the only way for the
        // application to know WHICH one is missing and WHY.
        //
        // it is EMPTY for a pipeline where everything loaded, and it is
        // always empty when every model is FailFast (a failure would have
        // thrown instead).
        //
        // THREAD SAFETY: it is safe to call it from any thread, and the list
        // does not change after the construction of the pipeline.
        std::vector<SkippedModel> skipped_models() const;

        // -----------------------------------------------------------------
        // the UPTIME of the pipeline, in milliseconds.
        // -----------------------------------------------------------------
        //
        // it is the clock of the pts of the frames: the application can
        // compare it with the pts of a result to know the age of that
        // result.
        //
        // THREAD SAFETY: it is safe to call it from any thread.
        int64_t uptime_ms() const;

    private:
        struct Impl;
        std::unique_ptr<Impl> m_impl;

        // -----------------------------------------------------------------
        // THE RELEASE OF THE NODES (the defect F-32).
        // -----------------------------------------------------------------
        //
        // it drops the shared pointers of the nodes of the pipeline, and the
        // destructors of the nodes give the use of the models back (the
        // sessions of the npu are shut down when the last user is gone).
        //
        // it is called by stop(), even when the pipeline was never started:
        // the nodes of a pipeline that was never started still hold the
        // handles of the models, and those handles keep the sessions of the
        // npu alive.  the session was then destroyed by the vendor at the
        // EXIT of the process, while the threads of the provider of the npu
        // could still be executing a kernel into the memory of the npu, and
        // the process died with a SIGSEGV inside the vendor library.
        //
        // it is idempotent: the second call finds empty lists.
        void release_nodes();
    };

} // namespace vpsdk
