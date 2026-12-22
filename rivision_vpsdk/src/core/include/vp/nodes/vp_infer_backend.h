#pragma once

#include <map>
#include <memory>
#include <string>
#include <vector>

#include <opencv2/core.hpp>

namespace vp_nodes {

    /*
    * ############################################################################
    * vp_infer_backend.h
    *
    * the abstraction of an inference backend.
    *
    * why:
    *
    * the infer nodes of videopipe are split into four steps:
    *
    *     prepare() -> preprocess() -> infer() -> postprocess()
    *
    * only the third step touches the inference engine. the first, the second
    * and the fourth ones are backend agnostic:
    *
    *   - prepare() reads the pictures of the frame metas, it does not know
    *     anything about the engine.
    *   - preprocess() builds a NCHW float tensor, it is a pure memory
    *     operation (cv::dnn::blobFromImages is not part of any engine, it
    *     only happens to live in the cv::dnn namespace).
    *   - postprocess() decodes the raw outputs of the network into the
    *     vp_frame_target objects of videopipe, which are the types of the
    *     framework itself and not the types of an engine.
    *
    * the backend information is therefore fully gone at the boundary of the
    * postprocess step. the interface below is the single place where the
    * engines meet.
    *
    * the implementations:
    *
    *   - vp_opencv_dnn_backend : the cv::dnn engine, the historical and the
    *     default one. it is always available.
    *   - vp_onnx_backend       : the onnxruntime engine. it brings the
    *     execution providers (cpu, cuda, tensorrt, cann, rknn, ...), the
    *     graph optimizations, the io binding and the hardware acceleration.
    *
    * the outputs are returned BY NAME: the engines do not order their outputs
    * the same way. the yunet model has 12 outputs, cv::dnn returns them
    * sorted alphabetically (bbox_16, bbox_32, bbox_8, cls_16, ...) while
    * onnxruntime keeps the order of the model (cls_8, cls_16, cls_32, obj_8,
    * ...). an access by index would silently decode the wrong tensors.
    * ############################################################################
    */

    // the type of the backend an infer node runs on.
    enum class vp_infer_backend_type {
        // the cv::dnn engine of opencv. it is the default one, it is always
        // available and it is the historical behaviour of videopipe.
        OPENCV_DNN = 0,
        // the onnxruntime engine. it is only available when the library is
        // compiled in (VP_WITH_ONNXRUNTIME).
        ONNXRUNTIME = 1,
        // the native tensorrt engine. it is only available when the library
        // is compiled in (VP_WITH_TRT) and it needs a gpu.
        //
        // note: the tensorrt acceleration of the onnx models does not need
        // this backend: the onnxruntime backend runs them on the tensorrt
        // execution provider ("execution_provider" = "Tensorrt"). this
        // backend is for the serialized engines (.engine files) that the
        // third party tools build.
        TENSORRT = 2,
    };

    // the name of a backend type, for the logs and the error messages.
    std::string vp_infer_backend_type_to_string(vp_infer_backend_type type);

    // how the io binding of the backend is used.
    //
    // the io binding lets the engine write its outputs DIRECTLY into the
    // buffers that the framework owns: one copy of every output tensor is
    // removed.
    enum class vp_io_binding_mode {
        // the backend decides.
        //
        // the io binding is used when the model really runs on a device (the
        // cuda, the tensorrt, the cann and the rknn providers): the outputs
        // then travel from the device to the host memory once instead of
        // twice, which is where the gain is.
        //
        // it is NOT used on the cpu provider: the measurement shows that the
        // binding is then a pure overhead (the engine writes in place but the
        // binding bookkeeping costs more than the copy it saves).
        AUTO = 0,
        // the io binding is used, whatever the provider is.
        ENABLED = 1,
        // the io binding is never used.
        DISABLED = 2,
    };

    // the configuration of an inference backend.
    //
    // the fields that a given backend does not understand are ignored, they
    // are kept in the configuration so that the caller does not have to know
    // which backend it is talking to.
    struct vp_infer_backend_config {
        // the number of threads the backend uses internally (0 = let the
        // backend decide).
        //
        // this MUST be set explicitly when several infer nodes run
        // concurrently in the same process: the default of onnxruntime is the
        // number of the physical cores, and four concurrent sessions then
        // create 32 computing threads on a 16 logical core machine. the
        // measured result is a 45% loss against the opencv backend.
        // the rule of thumb is: physical_cores / concurrent_sessions.
        int intra_op_threads = 0;

        // the execution provider of the onnxruntime backend: "CPU", "CUDA",
        // "Tensorrt", "CANN", "Rknn", "Dml", "NNAPI", "QNN", ...
        // it is ignored by the other backends.
        std::string execution_provider = "CPU";

        // the provider specific options (the key/value pairs of the provider
        // options of onnxruntime). it is ignored by the other backends.
        std::map<std::string, std::string> provider_options;

        // the graph optimization level of the onnxruntime backend:
        // "disable", "basic", "extended", "all". it is ignored by the other
        // backends.
        std::string graph_optimization_level = "all";

        // use the arena allocator of onnxruntime. it makes the allocations
        // faster but it reserves a big pool per session (100 MB and more).
        // it is disabled by default because several concurrent sessions then
        // eat a lot of memory.
        bool enable_mem_pattern = false;

        // save the optimized model next to the original one and reuse it.
        // it makes the startup faster on the second run.
        std::string optimized_model_path = "";

        // use the io binding of the onnxruntime backend.
        //
        // the io binding lets the engine write its outputs DIRECTLY into the
        // buffers that videopipe owns: the outputs of the engine are not
        // copied into the cv::Mat objects of the framework any more.
        //
        // the numbers are identical to the ones of the classical path (the
        // very same kernels are executed), the gain is in the memory traffic:
        // the outputs of the engine are copied once (device to host) instead
        // of twice (device to the engine buffer, then engine buffer to the
        // cv::Mat).
        //
        // the measurement shows that the binding is a pure overhead on the cpu
        // provider: the mode AUTO (the default) therefore enables it only
        // when the model really runs on a device.
        //
        // it is ignored by the other backends.
        vp_io_binding_mode io_binding_mode = vp_io_binding_mode::AUTO;

        // the id of the device the execution provider uses (the gpu id for
        // the cuda and the tensorrt providers, the npu id for the cann and
        // the rknn ones). it is ignored by the other backends.
        int device_id = 0;

        // check at runtime that the execution provider that was asked for is
        // really the one that runs the model.
        //
        // the onnxruntime does NOT fail when an execution provider is not
        // available: it logs a warning and falls back to the cpu one. the
        // result is a pipeline that runs on the cpu while the user believes
        // it runs on the gpu. the check reads the providers that the library
        // really has and reports the difference.
        bool verify_execution_provider = true;

        // ----------------------------------------------------------------
        // the id of the MODEL, when the node goes through the registry.
        // ----------------------------------------------------------------
        //
        // EMPTY (the default): the node creates its OWN session, with the
        // provider options of the configuration above. the application then
        // owns the affinity of the cores of the npu, and it must know the
        // rules of the provider.
        //
        // NOT EMPTY: the node asks the model registry for the session of
        // that model. the registry asks the scheduler of the npu for the
        // cores of the model, and the mask is the internal detail of the
        // session: the application NEVER writes a core mask.
        //
        // it is what makes several cameras share the cores of the npu
        // WITHOUT fighting for them: the scheduler gives each model its
        // share, in the proportion of the cameras it watches.
        //
        // two nodes with the SAME model id share the SAME session.
        std::string model_id = "";

        // the number of the cameras that watch the model.
        //
        // it is only a WEIGHT: the registry uses it to give the model its
        // share of the npu. it is not a limit.
        int camera_count = 1;
    };

    // the abstraction of an inference backend.
    class vp_infer_backend {
    public:
        virtual ~vp_infer_backend() = default;

        // run the network on the blob and fill the raw outputs.
        //
        // the blob is a 4D NCHW float matrix, it is the very same tensor for
        // all the backends.
        //
        // the outputs are returned by name: the output_names vector holds the
        // name of every tensor of the raw_outputs vector, in the same order.
        //
        // returns false when the network is not usable (the model failed to
        // load, the session is broken, the shapes do not match, ...). the
        // caller then skips the inference and lets the picture go through: the
        // pipeline stays alive and the error is logged.
        virtual bool forward(const cv::Mat& blob,
                             std::vector<std::string>& output_names,
                             std::vector<cv::Mat>& raw_outputs) = 0;

        // ------------------------------------------------------------------
        // ONE input of a run, bound by NAME.
        // ------------------------------------------------------------------
        //
        // a model can declare several inputs (the text tower of a clip:
        // input_ids and attention_mask), and a single blob cannot express
        // them.
        struct named_input {
            std::string name;
            std::vector<int64_t> shape;
            const void* data = nullptr;
            // the number of the elements (not the bytes).
            size_t count = 0;
            // true when the elements are int64, false when they are float32.
            bool is_int64 = false;
        };

        // the forward of the EXPLICIT inputs, bound by name.
        //
        // the default implementation refuses: a backend that does not bind by
        // name cannot run a multi input model, and a false is better than a
        // wrong answer.
        virtual bool forward(const std::vector<named_input>& inputs,
                             std::vector<std::string>& output_names,
                             std::vector<cv::Mat>& raw_outputs) {
            (void)inputs;
            (void)output_names;
            (void)raw_outputs;
            return false;
        }

        // true when the backend is usable, false when the model failed to
        // load or the session could not be created.
        virtual bool valid() const = 0;

        // the name of the backend ("opencv_dnn", "onnxruntime", ...).
        virtual std::string name() const = 0;

        // the type of the backend.
        virtual vp_infer_backend_type type() const = 0;

        // the last error of the backend, an empty string when there was none.
        virtual std::string last_error() const = 0;

        // the execution provider that REALLY runs the model.
        //
        // it is the name of the provider that the library actually used: the
        // onnxruntime silently falls back to the cpu one when the requested
        // provider is not available, so the requested one and the real one can
        // differ. it is empty when the backend has no notion of execution
        // provider (the cv::dnn and the tensorrt ones).
        virtual std::string active_execution_provider() const {
            return "";
        }

        // true when the backend can run the model without copying the data
        // around (the io binding of the onnxruntime).
        virtual bool supports_io_binding() const {
            return false;
        }

        // ----------------------------------------------------------------
        // THE QUIESCENCE OF THE BACKEND (the defect F-32).
        // ----------------------------------------------------------------
        //
        // it waits for the work that the execution provider has ENQUEUED to
        // be really over, so that the session can be destroyed safely.
        //
        // WHY IT EXISTS:
        //
        // the call of the onnxruntime that runs a model on a device is NOT
        // synchronous when the device is an accelerator with its own thread
        // pool: the call ENQUEUES the graph on the threads of the provider
        // and returns.  the provider of the npu of the board
        // (libspacemit_ep.so) works exactly like that: the run returns when
        // the work is QUEUED, and the kernel
        // (spe_direct_conv2d_quantize_channel) is still executing in the
        // threads of the vendor.
        //
        // the destruction of the session while that kernel runs frees the
        // blocks of the memory of the npu (the tcm) that the kernel is
        // writing into: the kernel then writes into memory that belongs to
        // somebody else, and the process dies with a SEGFAULT inside the
        // vendor library.  it was measured on the board with four cameras
        // that share one model:
        //
        //   Program terminated with signal SIGSEGV
        //   #0  spe_direct_conv2d_quantize_channel<...>
        //       from libspacemit_ep.so.2.0.2
        //
        // and the capture of the core proved that the worker of the detector
        // had ALREADY LEFT (it is not in the threads of the core), while
        // the eight threads of the vendor were still running the kernel.
        // the session was therefore destroyed while the npu was still
        // working on it.
        //
        // the backends that run on the host are synchronous: the default
        // implementation does nothing, and it is correct for them.
        virtual void quiesce(int timeout_ms = 5000) {
            (void)timeout_ms;
        }

        // ----------------------------------------------------------------
        // the COST of the inferences.
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the question "the model runs on the npu, why does the pipeline
        // burn the cpu?" is answered by three numbers:
        //
        //   - the wall time: how long the run took,
        //   - the cpu time of the CALLING thread: what the caller paid,
        //   - the cpu time of ALL the threads of the process: what the whole
        //     inference really cost.
        //
        // the difference between the last one and the second one is the work
        // that the provider does in the threads of its own: it is the price
        // of the framework, not the price of the caller.
        //
        // the backends that do not measure it return 0.
        virtual uint64_t last_infer_wall_us() const { return 0; }
        virtual uint64_t last_infer_caller_cpu_us() const { return 0; }
        virtual uint64_t last_infer_process_cpu_us() const { return 0; }
        virtual uint64_t total_infer_process_cpu_us() const { return 0; }
        virtual uint64_t infer_run_count() const { return 0; }

    // the shape of the input tensor of the model, as the engine sees it.
    //
    // it is empty when the backend does not know it (the cv::dnn one:
    // the resolution is given by the caller of the node, not by the
    // model). the onnxruntime enforces the shape that the model declares,
    // a caller that wants to feed the model must know it.
    //
    // WHY IT IS CACHED IN THE HOST:
    //
    // some execution providers (the one of the npu of the spacemit boards)
    // ERASE the shape metadata of the tensors of the session: reading it
    // back from the runtime either returns an empty shape or crashes the
    // process. the shape is therefore read ONCE, at the creation of the
    // session, and it is kept here. the application reads it from the
    // registry and never touches the runtime.
    virtual std::vector<int64_t> input_shape() const {
        return {};
    }

    // the shapes of the output tensors of the model, as the engine sees them.
    //
    // it is empty when the backend does not know them.
    virtual std::vector<std::vector<int64_t>> output_shapes() const {
        return {};
    }

    // the batch of the model, as the engine sees it.
    //
    // it is 1 when the model is not a batched one.
    //
    // WHY IT MATTERS:
    //
    // the provider of the npu of the spacemit boards does NOT support a
    // dynamic batch dimension: the batch of the session is PINNED by the
    // first run, and every run after that returns a tensor of that batch,
    // whatever the shape of the input is. the application must therefore
    // know the batch of the model to build the blob and to decode the
    // outputs.
    virtual int batch_size() const {
        return 1;
    }

    // the parameters of the construction of the blob.
    //
    // they are the ones of cv::dnn::blobFromImages: the scale, the mean
    // that is subtracted, the standard deviation that is divided, the
    // exchange of the blue and the red channels and the size of the input
    // of the network.
    struct vp_blob_params {
        // the scale: the value is multiplied by it.
        float scale = 1.0f;
        // the mean: it is subtracted from the value.
        cv::Scalar mean = cv::Scalar();
        // the standard deviation: the value is divided by it.
        cv::Scalar std = cv::Scalar(1, 1, 1, 1);
        // exchange the first and the last channel (BGR to RGB).
        bool swap_rb = true;
        // the size of the input of the network.
        cv::Size size = cv::Size();
    };

    // build the blob of the inference from the pictures.
    //
    // the blob is the 4D NCHW float matrix that the engine expects. it is
    // the LAST step that is still on the host: the engine copies it to the
    // device when the provider is a device one.
    //
    // the base implementation does the work on the host, with
    // cv::dnn::blobFromImages. a backend that owns a device (the onnxruntime
    // with the cuda provider) can override it and build the blob directly on
    // the device: the resize, the normalization and the layout change then
    // cost no host memory bandwidth at all.
    //
    // the default implementation returns false: the caller then does the work
    // itself, exactly as it did before the backends were introduced.
    virtual bool build_blob(const std::vector<cv::Mat>& mats,
                            const vp_blob_params& params,
                            cv::Mat& blob) {
        (void)mats;
        (void)params;
        (void)blob;
        return false;
    }

    // run the whole inference, the preprocessing included.
    //
    // it is the path that does NOT touch the host memory between the
    // pictures and the engine: the backend builds the blob on its device,
    // binds it and runs the model. it is the only path where the pixels of
    // the frames never reach the host memory in the NCHW layout.
    //
    // the default implementation returns false: the caller then does the
    // preprocessing and the inference itself, exactly as it did before.
    virtual bool forward_with_preprocess(const std::vector<cv::Mat>& mats,
                                         const vp_blob_params& params,
                                         std::vector<std::string>& output_names,
                                         std::vector<cv::Mat>& raw_outputs) {
        (void)mats;
        (void)params;
        (void)output_names;
        (void)raw_outputs;
        return false;
    }
};

    // create a backend of the given type.
    // it returns nullptr when the backend is not available in this build (the
    // onnxruntime library is not compiled in) or when the model failed to
    // load. the caller checks the null pointer and degrades gracefully.
    std::shared_ptr<vp_infer_backend> vp_create_infer_backend(vp_infer_backend_type type,
                                                              const std::string& model_path,
                                                              const std::string& model_config_path,
                                                              const vp_infer_backend_config& config,
                                                              std::string& error);
}
