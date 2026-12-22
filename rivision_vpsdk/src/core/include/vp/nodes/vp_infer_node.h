

#pragma once
#include <atomic>
#include <sstream>
#include <opencv2/dnn.hpp>
#include "vp/nodes/vp_node.h"
#include "vp/nodes/vp_infer_backend.h"
#include "vp/nodes/vp_infer_constants.h"
#include "vp/nodes/vp_model_registry.h"
#include "vp/utils/vp_blob_builder.h"

namespace vp_nodes {

    // infer type
    // infer on the whole frame or small cropped image?
    enum vp_infer_type {
        PRIMARY,      // infer on the whole frame, like detector, pose estimatation
        SECONDARY     // infer on small cropped image, like classifier, feature extractor and secondary detector which need detect on small cropped images.
    };

    // base class for infer node, can't be instanstiated directly. 
    // note: 
    // the class is based on opencv::dnn module which is the default way for all deep learning inference in code, 
    // we can implement it using other backends such as tensorrt with cuda acceleration, see vp_ppocr_text_detector_node which is based on PaddlePaddle dl framework from BaiDu corporation.
    class vp_infer_node: public vp_node {
    private:
        // load labels if need
        void load_labels();
    protected:
        vp_infer_type infer_type;
        std::string model_path;
        std::string model_config_path;
        std::string labels_path;
        int input_width;
        int input_height;
        int batch_size;
        cv::Scalar mean;
        cv::Scalar std;
        float scale;
        bool swap_rb;

        // transpose channel or not, NCHW -> NHWC
        bool swap_chn;

        // protected as it can't be instanstiated directly.
        vp_infer_node(std::string node_name,
                    vp_infer_type infer_type,
                    std::string model_path,
                    std::string model_config_path = "",
                    std::string labels_path = "",
                    int input_width = 128,
                    int input_height = 128,
                    int batch_size = 1,
                    float scale = 1.0,
                    cv::Scalar mean = vp_normalization::imagenet_mean(),  // imagenet dataset
                    cv::Scalar std = vp_normalization::no_std(),
                    bool swap_rb = true,
                    bool swap_chn = false,
                    vp_infer_backend_type backend_type = vp_infer_backend_type::OPENCV_DNN,
                    vp_infer_backend_config backend_config = vp_infer_backend_config());
        
        // the 1st step, MUST implement in specific derived class.
        // prepare data for infer, fetch frames from frame meta.
        virtual void prepare(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch, std::vector<cv::Mat>& mats_to_infer) = 0;
        
        // the 2nd step, has a default implementation.
        // preprocess data, such as normalization, mean substract.
        virtual void preprocess(const std::vector<cv::Mat>& mats_to_infer, cv::Mat& blob_to_infer);

        // the 3rd step, has a default implementation.
        // infer and retrive raw outputs.
        // the outputs are NAMED: the last_output_names vector holds the name
        // of every tensor of the raw_outputs vector, in the same order. the
        // engines do not order their outputs the same way (the yunet model
        // has 12 outputs, cv::dnn sorts them alphabetically and
        // onnxruntime keeps the order of the model), the postprocess steps
        // must look their tensor up by name and never by index.
        virtual void infer(const cv::Mat& blob_to_infer, std::vector<cv::Mat>& raw_outputs);

        // find the index of an output by its name.
        // returns -1 when the output is not there.
        int find_output_index(const std::string& name) const;

        // find the index of an output by its name, with a fallback.
        //
        // the name of the output of a model depends on the exporter that
        // built it (the same architecture gives "output", "output0", "fc1",
        // "Identity", ...). the fallback is the position of the output in
        // the declaration order of the model: it is used when the name is not
        // found, it keeps the historical behaviour of the nodes and it is
        // correct for the single output models.
        //
        // the name is always preferred: the backends do not order their
        // outputs the same way (the yunet model gives 12 outputs, the cv::dnn
        // backend sorts them alphabetically and the onnxruntime backend keeps
        // the order of the model), an access by index alone would silently
        // decode the wrong tensors.
        //
        // returns -1 when the name is not found and the fallback is not
        // usable either (the inference failed, there is no output at all).
        int find_output_index_or(const std::string& name, int fallback_index) const;

        // the 4th step, MUST implement in specific derived class.
        // postprocess on raw outputs and create/update something back to frame meta again.
        virtual void postprocess(const std::vector<cv::Mat>& raw_outputs, const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch) = 0;

        // debug purpose(ms)
        virtual void infer_combinations_time_cost(int data_size, int prepare_time, int preprocess_time, int infer_time, int postprocess_time);

        // infer operations(call prepare/preprocess/infer/postprocess by default)
        // we can define new logic for infer operations by overriding it.
        virtual void run_infer_combinations(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch);

        // bring the pictures the inference needs back to the host.
        //
        // the inference engines of the framework always work on the pixels
        // of the host. a pipeline that decodes on a device holds the picture
        // in the memory of that device (the frame member of the meta is then
        // EMPTY), the picture is copied back HERE, once, and the copy is
        // cached in the meta.
        //
        // it is a no-op for the pipelines that run on the host: the picture
        // is already there.
        void ensure_cpu_frames(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch);

        // true when the node needs the picture of the meta at its FULL
        // resolution.
        //
        // it is the case of the nodes that produce results in the coordinate
        // space of the picture: the boxes of a detector are scaled back to
        // the geometry of the picture, and the geometry must be the one of
        // the ORIGINAL picture.
        //
        // it is FALSE for the nodes that work on a resized copy of the
        // picture: the picture of the device can then be read DIRECTLY at
        // the resolution of the network input, and the 6MB copy of a full hd
        // picture is avoided. this is the difference between a pipeline
        // that runs at 16fps and one that runs at 30fps on a riscv board.
        //
        // the default is true: the behaviour of the nodes that do not
        // override it does not change.
        virtual bool needs_full_resolution_picture() const {
            return true;
        }

        // true when the inference must run for the given frame.
        //
        // it is the hook the rate limited detectors use: they answer false
        // for the frames they do not infer, and the frame is published
        // WITHOUT the picture of the host being materialized.
        //
        // it is called BEFORE the picture is brought back to the host: a
        // frame that is not inferred must not pay the price of the copy.
        //
        // the default is true: every frame is inferred.
        virtual bool should_infer(const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
            (void)meta;
            return true;
        }

        // called for the frames the node does NOT infer.
        //
        // it is the hook the rate limited detectors use to publish the
        // results of the last inference in the frame that is skipped.
        //
        // the default does nothing: the frame is published without any
        // target.
        virtual void on_infer_skipped(const std::shared_ptr<vp_objects::vp_frame_meta>& meta) {
            (void)meta;
        }

        // the size of the picture the inference needs, in pixels.
        //
        // it is the size of the network input when the node works on a
        // resized copy of the picture (see needs_full_resolution_picture).
        // the picture of the device is then read DIRECTLY at that size.
        //
        // it is (0, 0) when the picture must be read at its own resolution.
        virtual cv::Size wanted_picture_size() const {
            return cv::Size(0, 0);
        }

        // the fused path: the backend does the preprocessing and the
        // inference in one call.
        //
        // it is used when the backend owns a device: the blob then never
        // exists in the NCHW layout in the host memory.
        void run_infer_combinations_fused(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch);

        // the parameters of the blob, the same ones that the preprocess step
        // uses.
        vp_infer_backend::vp_blob_params vp_blob_params_of_node() const;

        // true when the node uses the default implementation of the
        // preprocess step.
        //
        // the derived classes that have their own preprocessing logic (the
        // ones that crop the picture, the ones that use another scale, ...)
        // cannot be fused: the backend would not build the same blob.
        virtual bool vp_uses_default_preprocess() const {
            return true;
        }

        // labels as text format
        std::vector<std::string> labels;

        // the inference backend.
        //
        // it is the only place where the inference engine is reached. the
        // cv::dnn::Net is kept for the derived classes that use it directly
        // (vp_face_swap_node, vp_restoration_node, ...), the nodes that go
        // through the base class use the backend.
        std::shared_ptr<vp_infer_backend> backend;

        // the handle of the model, when the node goes through the registry.
        //
        // it holds the session: it is released with the node, and the
        // session is destroyed when the LAST node that uses the model is
        // destroyed.
        //
        // it is null when the node created its own session.
        vp_model_handle_ptr m_model_handle;

        // the names of the outputs of the last run, in the order of the
        // raw_outputs vector.
        std::vector<std::string> last_output_names;

        // the configuration of the backend, it is filled by the constructor
        // and it can be changed before the node is used.
        vp_infer_backend_config backend_config;

        // the execution provider that REALLY runs the model.
        //
        // it is empty when the backend does not report it (the cv::dnn and
        // the tensorrt ones) or when the backend is not usable.
        //
        // it is the answer to the question "does my pipeline really run on
        // the gpu?": the onnxruntime silently falls back to the cpu one when
        // the requested provider is not available, this value is the truth.
        std::string active_execution_provider;

        // the number of the inferences that were really executed.
        std::atomic<int64_t> infer_count {0};
        // the number of the inferences that failed.
        std::atomic<int64_t> infer_error_count {0};

        // opencv::dnn as backend
        // it is only loaded when the opencv backend is selected, it is kept
        // for the derived classes that use the net directly.
        cv::dnn::Net net;

        // ------------------------------------------------------------------
        // the builder of the tensor of the model.
        // ------------------------------------------------------------------
        //
        // it keeps its buffers between the calls: the tensor is not
        // allocated again at every frame.
        //
        // it is only used by the thread that runs the inference of this
        // node.
        vp_utils::vp_blob_builder m_blob_builder;

        // ------------------------------------------------------------------
        // the BUFFER of the tensor of the last build.
        //
        // it is the ownership token of the tensor: the blob is a view on
        // it, and the buffer goes back to the pool of the builder when the
        // inference is over.
        //
        // WHY IT IS A MEMBER AND NOT A LOCAL:
        //
        // the preprocess step is virtual and its signature is fixed (the
        // derived classes that have their own preprocessing override it),
        // so the buffer cannot be an output of the call. it is the member
        // that holds it, and it is released right after the inference.
        // ------------------------------------------------------------------
        cv::Mat m_blob_buffer;

        // re-implementation for one by one mode, marked as 'final' as we need not override any more in specific derived classes.
        //
        // it is NOT final any more: the asynchronous detectors override it to
        // hand the frames over to a worker thread (see
        // vp_async_yolov8_detector_node).
        virtual std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) override;
        // re-implementation for batch by batch mode, marked as 'final' as we need not override any more in specific derived classes.
        virtual void handle_frame_meta(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& meta_with_batch) override final;
    public:
        ~vp_infer_node();

        // -------------------------------------------------------------------
        // the runtime state of the inference.
        //
        // these accessors answer the questions that a user of the pipeline
        // asks when the performance is not what was expected:
        //
        //   - "does my pipeline really run on the gpu?"      ->
        //     active_execution_provider()
        //   - "is the model really loaded?"                    ->
        //     backend_usable()
        //   - "how many inferences were really executed?"     ->
        //     infer_count()
        //   - "how many of them failed?"                      ->
        //     infer_error_count()
        //   - "does the backend avoid the copies?"            ->
        //     backend_supports_io_binding()
        // -------------------------------------------------------------------

        // the execution provider that REALLY runs the model.
        //
        // it is empty when the backend does not report it (the cv::dnn and
        // the tensorrt ones). it is "CPUExecutionProvider" when the provider
        // that was asked for was not available: the onnxruntime then falls
        // back to the cpu one.
        const std::string& get_active_execution_provider() const {
            return active_execution_provider;
        }

        // true when the backend is loaded and usable.
        bool backend_usable() const {
            return backend != nullptr && backend->valid();
        }

        // true when the backend writes its outputs directly into the buffers
        // of the framework (the io binding of the onnxruntime).
        bool backend_supports_io_binding() const {
            return backend != nullptr && backend->supports_io_binding();
        }

        // the number of the inferences that were really executed.
        int64_t get_infer_count() const {
            return infer_count.load();
        }

        // the number of the inferences that failed.
        int64_t get_infer_error_count() const {
            return infer_error_count.load();
        }
    };
}