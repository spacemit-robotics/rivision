
#include <fstream>

#include "vp/nodes/vp_infer_node.h"
#include "vp/nodes/vp_model_registry.h"

namespace vp_nodes {
    vp_infer_node::vp_infer_node(std::string node_name, 
                            vp_infer_type infer_type, 
                            std::string model_path, 
                            std::string model_config_path, 
                            std::string labels_path, 
                            int input_width, 
                            int input_height, 
                            int batch_size,
                            float scale,
                            cv::Scalar mean,
                            cv::Scalar std,
                            bool swap_rb,
                            bool swap_chn,
                            vp_infer_backend_type backend_type,
                            vp_infer_backend_config backend_config):
    vp_node(node_name),
    infer_type(infer_type),
    model_path(model_path),
    model_config_path(model_config_path),
    labels_path(labels_path),
    input_width(input_width),
    input_height(input_height),
    batch_size(batch_size),
    mean(mean),
    std(std),
    scale(scale),
    swap_rb(swap_rb),
    swap_chn(swap_chn),
    backend_config(backend_config) {
        // the cv::dnn::Net is loaded too, for the derived classes that use it
        // directly (vp_face_swap_node, vp_restoration_node, ...).
        //
        // the backend is created first: it is the only place where the
        // inference engine is reached.
        //
        // THE MODEL REGISTRY:
        //
        // when the configuration names a model, the session comes from the
        // registry: the registry asks the scheduler of the npu for the
        // cores of the model, and the mask is the internal detail of the
        // session. the application NEVER writes a core mask.
        //
        // when the configuration names NO model, the node creates its own
        // session, with the provider options of the configuration. that is
        // the legacy behaviour, and it is kept: the caller that knows the
        // rules of the provider can still drive the cores itself.
        std::string error;
        if (!backend_config.model_id.empty()) {
            vp_model_spec spec;
            spec.model_id = backend_config.model_id;
            spec.model_path = model_path;
            spec.model_config_path = model_config_path;
            spec.labels_path = labels_path;
            spec.input_width = input_width;
            spec.input_height = input_height;
            spec.camera_count = backend_config.camera_count;
            spec.batch_size = batch_size;
            spec.backend_type = backend_type;
            spec.backend_config = backend_config;
            m_model_handle = vp_model_registry::instance().acquire(spec);
            // the session is NOT created here: the mask of the cores of a
            // model depends on the OTHER models, and the application must
            // have declared all of them. it is created the first time the
            // model is used (see vp_infer_node::infer), when the scheduler
            // knows the final state of the npu.
            backend = nullptr;
        }
        else {
            backend = vp_create_infer_backend(backend_type, model_path, model_config_path, backend_config, error);
        }
        if (backend == nullptr) {
            // a model that comes from the registry has NO backend yet: its
            // session is created the first time the model is used, when the
            // scheduler knows the final state of the npu. it is not an
            // error.
            if (m_model_handle == nullptr) {
                VP_WARN(vp_utils::string_format("[%s] the inference backend is not usable: %s",
                                                node_name.c_str(), error.c_str()));
            }
            else {
                VP_INFO(vp_utils::string_format(
                    "[%s] the model '%s' is registered: its session is created on the first inference",
                    node_name.c_str(), backend_config.model_id.c_str()));
            }
        }
        else {
            active_execution_provider = backend->active_execution_provider();
            VP_INFO(vp_utils::string_format("[%s] the inference backend is '%s', model=>%s",
                                            node_name.c_str(), backend->name().c_str(), model_path.c_str()));
            // the execution provider that really runs the model is reported.
            //
            // the onnxruntime silently falls back to the cpu one when the
            // requested provider is not available: the user must know that the
            // pipeline does not run on the device it was configured for.
            if (!active_execution_provider.empty()) {
                VP_INFO(vp_utils::string_format("[%s] the active execution provider is '%s'",
                                                node_name.c_str(), active_execution_provider.c_str()));
            }
        }

        // try to load network from file,
        // failing means maybe it has a custom implementation for model loading in derived class such as using other backends other than opencv::dnn.
        try {
            net = cv::dnn::readNet(model_path, model_config_path);
            #ifdef VP_WITH_CUDA
            net.setPreferableBackend(cv::dnn::DNN_BACKEND_CUDA);
            net.setPreferableTarget(cv::dnn::DNN_TARGET_CUDA);
            #endif
        }
        catch(const std::exception& e) {
            VP_WARN(vp_utils::string_format("[%s] cv::dnn::readNet load network failed!", node_name.c_str()));
        }

        // load labels if labels_path is specified
        if (labels_path != "") {
            load_labels();
        }

        assert(batch_size > 0);
        // primary infer nodes can handle frame meta batch by batch(whole frame), 
        // others can handle multi batchs ONLY inside a single frame(small croped image).
        if (infer_type == vp_infer_type::PRIMARY && batch_size > 1) {
            frame_meta_handle_batch = batch_size;
        }
    }
    
    vp_infer_node::~vp_infer_node() {
        // ----------------------------------------------------------------
        // THE USE OF THE MODEL IS GIVEN UP.
        // ----------------------------------------------------------------
        //
        // the handle of a model is SHARED between the nodes that watch it
        // (the registry gives ONE session to N cameras), and the shutdown
        // of the handle makes it DEAD FOR EVERYBODY.
        //
        // it was a REAL defect (measured on the board): stopping a
        // pipeline killed the model of the OTHER pipelines that watched it,
        // and they published NOTHING any more.
        if (m_model_handle != nullptr) {
            vp_model_registry::instance().release_user(backend_config.model_id);
            m_model_handle.reset();
        }
    }

    // handle frame meta one by one
    std::shared_ptr<vp_objects::vp_meta> vp_infer_node::handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        std::vector<std::shared_ptr<vp_objects::vp_frame_meta>> frame_meta_with_batch {meta};

        // the node decides whether the inference runs for this frame.
        //
        // the decision is taken BEFORE the picture is brought back to the
        // host: a frame that is not inferred must not pay the price of the
        // copy of the picture (about 25ms for a full hd picture on a riscv
        // core). this is what lets a rate limited detector keep the video
        // path of the pipeline at the rate of the source.
        if (!should_infer(meta)) {
            on_infer_skipped(meta);
            return meta;
        }

        ensure_cpu_frames(frame_meta_with_batch);
        // the inference is wrapped: an engine that fails (a npu that cannot
        // allocate its buffers, a model that the device refuses, ...) throws.
        // the exception must not escape the thread of the node: an
        // uncaught exception in a thread calls std::terminate and takes the
        // WHOLE process down, the stream included.
        //
        // the frame is published anyway, without its targets: a frame without
        // a detection is far better than no stream at all.
        try {
            run_infer_combinations(frame_meta_with_batch);
        }
        catch (const std::exception& e) {
            infer_error_count++;
            VP_WARN(vp_utils::string_format("[%s] the inference failed: %s",
                                            node_name.c_str(), e.what()));
        }
        catch (...) {
            infer_error_count++;
            VP_WARN(vp_utils::string_format("[%s] the inference failed with an unknown error",
                                            node_name.c_str()));
        }
        return meta;
    }

    // handle frame meta batch by batch
    void vp_infer_node::handle_frame_meta(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& meta_with_batch) {
        const auto& frame_meta_with_batch = meta_with_batch;

        // the node decides whether the inference runs for the frames of the
        // batch: see the comment of the one by one path above.
        std::vector<std::shared_ptr<vp_objects::vp_frame_meta>> to_infer;
        for (auto& meta : frame_meta_with_batch) {
            if (meta == nullptr) {
                continue;
            }
            if (!should_infer(meta)) {
                on_infer_skipped(meta);
                continue;
            }
            to_infer.push_back(meta);
        }
        if (to_infer.empty()) {
            return;
        }

        ensure_cpu_frames(to_infer);
        // the same protection as the one by one path: see the comment above.
        try {
            run_infer_combinations(to_infer);
        }
        catch (const std::exception& e) {
            infer_error_count++;
            VP_WARN(vp_utils::string_format("[%s] the inference failed: %s",
                                            node_name.c_str(), e.what()));
        }
        catch (...) {
            infer_error_count++;
            VP_WARN(vp_utils::string_format("[%s] the inference failed with an unknown error",
                                            node_name.c_str()));
        }
        // no return
    }

    // -----------------------------------------------------------------------
    // the materialization of the pictures the inference needs.
    //
    // the inference ALWAYS works on the pixels of the host: the engines read
    // a blob that lives in the memory of the host.
    //
    // a pipeline that decodes on a device holds the picture in the memory of
    // that device: the frame member of the meta is then EMPTY and the
    // picture is only described by the hardware frame. the nodes that need
    // the pixels (every one of them: the detector resizes the picture, the
    // classifier crops it, ...) would work on an empty matrix.
    //
    // the picture is therefore materialized HERE, at the single place where
    // the inference starts. the rules are:
    //
    //   - the picture is already there (every pipeline that runs on the
    //     host): nothing happens, the cost is a branch. the behaviour is
    //     EXACTLY the historical one.
    //   - the picture is in the memory of a device: it is copied to the
    //     host ONCE. the copy is cached in the meta, the other nodes of the
    //     pipeline that need the same picture reuse it.
    //   - the picture cannot be read (the device cannot give it back): the
    //     frame is dropped, it is better than inferring on an empty matrix.
    //
    // the copy is the price of the acceleration: the decoders and the
    // encoders of a board work on the memory of the board, but the inference
    // engines of the framework work on the memory of the host. a pipeline
    // that uses a device that runs the inference itself (a npu that reads
    // the dma buffers) does not pay it.
    // -----------------------------------------------------------------------
    void vp_infer_node::ensure_cpu_frames(
        const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch) {
        // the size the pictures are read at.
        //
        // it is the size of the network input when the node works on a
        // resized copy of the picture: the picture of the device is then read
        // DIRECTLY at that size, and the copy of the full hd picture (6MB,
        // about 25ms on a riscv core) is avoided.
        const cv::Size wanted = wanted_picture_size();
        const bool scaled_read = !needs_full_resolution_picture() &&
                                 wanted.width > 0 && wanted.height > 0;

        for (auto& meta : frame_meta_with_batch) {
            if (meta == nullptr) {
                continue;
            }
            // the common case: the picture is already on the host.
            if (!meta->frame.empty()) {
                continue;
            }
            // the picture is in the memory of a device: it is brought back.
            if (scaled_read && meta->hw_frame != nullptr &&
                meta->hw_frame->to_cpu_scaled) {
                // the picture is read at the resolution the inference needs.
                //
                // it goes into the infer_frame member, NOT into the frame
                // member: the frame member is the picture of the PIPELINE
                // (the osd nodes draw their overlays on it, at the geometry
                // of the stream). a picture that was resized for an
                // inference must never replace it.
                if (meta->hw_frame->to_cpu_scaled(meta->infer_frame,
                                                   wanted.width, wanted.height)) {
                    continue;
                }
                // the scaled read failed: the full resolution read is tried
                // below, the inference then works on the whole picture.
                meta->infer_frame.release();
            }
            if (meta->ensure_cpu_frame()) {
                continue;
            }
            // the picture cannot be read: the frame is dropped.
            VP_WARN(vp_utils::string_format(
                "[%s] the picture of the frame %d cannot be read on the host, the frame is skipped",
                node_name.c_str(), meta->frame_index));
            meta->frame = cv::Mat();
        }
    }

    // default implementation
    // infer batch by batch
    void vp_infer_node::infer(const cv::Mat& blob_to_infer, std::vector<cv::Mat>& raw_outputs) {
        // blob_to_infer is a 4D matrix
        // the first dim is number of batch
        if (blob_to_infer.dims != 4) {
            VP_ERROR(vp_utils::string_format("[%s] the blob to infer is not a 4D matrix", node_name.c_str()));
            return;
        }

        // THE SESSION OF THE MODEL, WHEN IT COMES FROM THE REGISTRY.
        //
        // the session is NOT created when the node is built: the mask of the
        // cores of a model depends on the OTHER models, and the application
        // must have declared all of them. it is therefore created the first
        // time the model is USED, which is here.
        //
        // the node needs the backend right now, and the backend member is
        // used by the whole inference path: it is refreshed here, once.
        if (backend == nullptr && m_model_handle != nullptr) {
            m_model_handle->ensure_session();
            backend = m_model_handle->backend();
            if (backend != nullptr) {
                active_execution_provider = backend->active_execution_provider();
                VP_INFO(vp_utils::string_format("[%s] the inference backend is '%s', model=>%s",
                                                node_name.c_str(), backend->name().c_str(), model_path.c_str()));
            }
        }

        // the backend must be usable.
        //
        // the assert that was used here is compiled out in the release
        // builds: the model load failure was then silently ignored and the
        // forward was called on an empty network, which crashed the whole
        // pipeline. the check is now explicit and the frame goes through
        // without any target.
        if (backend == nullptr || !backend->valid()) {
            VP_WARN(vp_utils::string_format("[%s] the inference backend is not usable, the inference is skipped",
                                            node_name.c_str()));
            return;
        }

        auto number_of_batch = blob_to_infer.size[0];
        if (number_of_batch <= batch_size) {
            // infer one time directly
            if (!backend->forward(blob_to_infer, last_output_names, raw_outputs)) {
                infer_error_count++;
                VP_WARN(vp_utils::string_format("[%s] the inference failed: %s",
                                                node_name.c_str(), backend->last_error().c_str()));
            }
            else {
                infer_count++;
            }
        }
        else {
            // infer more times
            int b_size[] = {batch_size, blob_to_infer.size[1], blob_to_infer.size[2], blob_to_infer.size[3]};
            auto times = (number_of_batch % batch_size) == 0 ? (number_of_batch / batch_size) : (number_of_batch / batch_size + 1);
            for (int i = 0; i < times; i++) {
                // split to small piece
                int i_hwc[] = {i * batch_size, 0, 0, 0};  // 4D
                auto ptr = blob_to_infer.ptr(i_hwc);
                cv::Mat b_blob(4, b_size, CV_32F, (void*)ptr);
                std::vector<cv::Mat> b_outputs;
                std::vector<std::string> b_names;

                if (!backend->forward(b_blob, b_names, b_outputs)) {
                    infer_error_count++;
                    VP_WARN(vp_utils::string_format("[%s] the inference failed: %s",
                                                    node_name.c_str(), backend->last_error().c_str()));
                    raw_outputs.clear();
                    return;
                }
                infer_count++;
                last_output_names = b_names;

                // first time, initialize it
                if (raw_outputs.size() == 0) {
                    // scan multi heads of output
                    for (size_t j = 0; j < b_outputs.size(); j++) {
                        if (batch_size == 1) {
                            // keep dims as usual, but change size[0] == number_of_batch
                            if (b_outputs[j].dims <= 2 && b_outputs[j].rows == 1) {
                                raw_outputs.push_back(cv::Mat(2, std::vector<int>{number_of_batch, b_outputs[j].cols}.data(), CV_32F));
                            }
                            else {
                                // dims add 1, and set size[0] == number_of_batch
                                std::vector<int> t_size;
                                t_size.push_back(number_of_batch);
                                for (int s = 0; s < b_outputs[j].dims; s++) {
                                    t_size.push_back(b_outputs[j].size[s]);
                                }
                                raw_outputs.push_back(cv::Mat(b_outputs[j].dims + 1, t_size.data(), CV_32F));
                            }
                        }
                        else {
                            // kepp dims as usual, but change size[0] == number_of_batch
                            std::vector<int> t_size;
                            t_size.push_back(number_of_batch);

                            // start from 1
                            for (int s = 1; s < b_outputs[j].dims; s++) {
                                /* code */
                                t_size.push_back(b_outputs[j].size[s]);
                            }
                            raw_outputs.push_back(cv::Mat(b_outputs[j].dims, t_size.data(), CV_32F));
                        }
                    }
                }

                if (raw_outputs.size() != b_outputs.size()) {
                    // the assert that was used here is compiled out in the
                    // release builds, the merge below would then write out
                    // of the bounds of the destination matrices.
                    VP_ERROR(vp_utils::string_format("[%s] the number of the outputs of the batch (%zu) does not match "
                                                     "the number of the outputs of the first batch (%zu)",
                                                     node_name.c_str(), b_outputs.size(), raw_outputs.size()));
                    raw_outputs.clear();
                    return;
                }
                // merge data directly
                for (size_t j = 0; j < b_outputs.size(); j++) {
                    auto& des = raw_outputs[j];
                    auto& src = b_outputs[j];

                    std::vector<int> t_size;
                    auto s_dims_n = src.dims <= 2 ? 2 : src.dims;
                    for (int s = 0; s < s_dims_n; s++) {
                        t_size.push_back(src.size[s]);
                    }

                    auto ptr = des.ptr(i * batch_size);
                    cv::Mat tmp(s_dims_n, t_size.data(), CV_32F, (void*)ptr);

                    src.copyTo(tmp);
                }
            }
        }
    }

    // find the index of an output by its name.
    // returns -1 when the output is not there.
    int vp_infer_node::find_output_index(const std::string& name) const {
        for (size_t i = 0; i < last_output_names.size(); i++) {
            if (last_output_names[i] == name) {
                return static_cast<int>(i);
            }
        }
        return -1;
    }

    // find the index of an output by its name, with a fallback.
    //
    // the name is the primary key: it is the only reliable way to find the
    // right tensor when the model has several outputs, because the backends
    // do not order them the same way.
    //
    // the fallback is the historical index. it is used when the name is not
    // found, which happens when the exporter of the model gave another name
    // to the output ("output" instead of "output0", "fc1", "Identity", ...).
    // the fallback keeps the behaviour of the nodes exactly as it was before
    // the backends were introduced.
    int vp_infer_node::find_output_index_or(const std::string& name, int fallback_index) const {
        const int index = find_output_index(name);
        if (index >= 0) {
            return index;
        }
        // the fallback is usable only when the inference produced enough
        // outputs. the caller tells how many it expects: the fallback index
        // is the position of the output in the declaration order of the
        // model, so it is bounded by the number of the outputs.
        if (fallback_index >= 0 && static_cast<size_t>(fallback_index) < last_output_names.size()) {
            VP_DEBUG(vp_utils::string_format("[%s] the output '%s' is not there, the output %d is used instead",
                                             node_name.c_str(), name.c_str(), fallback_index));
            return fallback_index;
        }
        return -1;
    }

    // default implementation
    // create a 4D matrix(n, c, h, w)
    void vp_infer_node::preprocess(const std::vector<cv::Mat>& mats_to_infer, cv::Mat& blob_to_infer) {
        // the backend can build the blob itself: it can do the work on the
        // device when it owns one (the onnxruntime with the cuda provider).
        // the resize, the normalization and the layout change then cost no
        // host memory bandwidth, which is where the time of the
        // preprocessing goes on a real pipeline.
        //
        // the backend that cannot do it (the cv::dnn one) returns false and
        // the host path below is used: the behaviour is exactly the one of
        // the historical videopipe.
        if (backend != nullptr) {
            vp_infer_backend::vp_blob_params params;
            params.scale = scale;
            params.mean = mean;
            params.std = std;
            params.swap_rb = swap_rb;
            params.size = cv::Size(input_width, input_height);

            cv::Mat backend_blob;
            if (backend->build_blob(mats_to_infer, params, backend_blob) && !backend_blob.empty()) {
                if (swap_chn) {
                    // NCHW -> NHWC
                    cv::Mat blob_to_infer_tmp;
                    cv::transposeND(backend_blob, {0, 2, 3, 1}, blob_to_infer_tmp);
                    blob_to_infer_tmp.copyTo(blob_to_infer);
                }
                else {
                    backend_blob.copyTo(blob_to_infer);
                }
                return;
            }
        }

        // ------------------------------------------------------------------
        // the host path: the tensor is built on the host.
        // ------------------------------------------------------------------
        //
        // the fast builder gives the tensor that cv::dnn::blobFromImages
        // gives (sample for sample, the contract is checked by
        // blob_builder_check), but it reuses its buffer and it writes the
        // three planes of the destination contiguously.
        //
        // it is used only when the layout stays NCHW: the transposition
        // to NHWC needs a matrix of its own anyway.
        if (!swap_chn) {
            vp_utils::vp_blob_normalization normalization;
            normalization.scale = scale;
            normalization.mean = mean;
            normalization.std = std;
            normalization.swap_rb = swap_rb;

            if (m_blob_builder.build(mats_to_infer, input_width, input_height,
                                     normalization, blob_to_infer, m_blob_buffer)) {
                return;
            }
        }

        cv::dnn::blobFromImages(mats_to_infer, blob_to_infer, scale, cv::Size(input_width, input_height), mean, swap_rb);
        if (std != cv::Scalar(1)) {
            // divide by std
        }

        // NCHW -> NHWC
        if (swap_chn) {
            cv::Mat blob_to_infer_tmp;
            cv::transposeND(blob_to_infer, {0, 2, 3, 1}, blob_to_infer_tmp);
            blob_to_infer_tmp.copyTo(blob_to_infer);
        }
    }

    void vp_infer_node::run_infer_combinations(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch) {
        /*
        * call logic by default:
        * frame_meta_with_batch -> mats_to_infer -> blob_to_infer -> raw_outputs -> frame_meta_with_batch
        */

        std::vector<cv::Mat> mats_to_infer;
        // 4D matrix
        cv::Mat blob_to_infer;
        // multi heads of output in network, raw matrix output which need to be parsed by users.
        std::vector<cv::Mat> raw_outputs;

        // start
        auto start_time = std::chrono::system_clock::now();
        // 1st step, prepare
        prepare(frame_meta_with_batch, mats_to_infer);
        auto prepare_time = std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::system_clock::now() - start_time);

        // nothing to infer
        if (mats_to_infer.size() == 0) {
            return;
        }

        // the fused path: the backend does the preprocessing and the
        // inference in one call.
        //
        // it is only possible when the backend owns a device (the
        // onnxruntime with the cuda provider) and when the node does not
        // override the preprocessing (the derived classes that have their
        // own preprocessing logic, like the ones that crop the picture, are
        // excluded).
        //
        // the backend returns false when it cannot do it: the classical path
        // below is then used, exactly as it was before.
        if (backend != nullptr && backend->valid() && vp_uses_default_preprocess()) {
            const auto fused_start = std::chrono::system_clock::now();
            if (backend->forward_with_preprocess(mats_to_infer, vp_blob_params_of_node(),
                                                 last_output_names, raw_outputs)) {
                infer_count++;
                const auto fused_time = std::chrono::duration_cast<std::chrono::milliseconds>(
                    std::chrono::system_clock::now() - fused_start).count();
                start_time = std::chrono::system_clock::now();
                // 4th step, postprocess
                postprocess(raw_outputs, frame_meta_with_batch);
                auto postprocess_time = std::chrono::duration_cast<std::chrono::milliseconds>(
                    std::chrono::system_clock::now() - start_time);
                // the preprocessing is included in the inference time here:
                // the two are not separable any more, they run on the device.
                infer_combinations_time_cost(mats_to_infer.size(), prepare_time.count(), 0,
                                             fused_time, postprocess_time.count());
                return;
            }
            // the backend could not do it: the classical path below is used.
        }

        start_time = std::chrono::system_clock::now();
        // 2nd step, preprocess
        preprocess(mats_to_infer, blob_to_infer);
        auto preprocess_time = std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::system_clock::now() - start_time);

        start_time = std::chrono::system_clock::now();
        // 3rd step, infer
        infer(blob_to_infer, raw_outputs);
        auto infer_time = std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::system_clock::now() - start_time);

        // ------------------------------------------------------------------
        // the RELEASE of the tensor.
        // ------------------------------------------------------------------
        //
        // the tensor is a view on a buffer of the pool of the builder: it
        // must be given back when the inference is over, so that the next
        // batch does not have to allocate a new one.
        //
        // it is NOT released before the inference: the engine reads the
        // tensor IN PLACE (the io binding binds the memory of the blob),
        // so the buffer must stay alive until the run is over.
        m_blob_builder.give_back(m_blob_buffer);
        m_blob_buffer.release();

        start_time = std::chrono::system_clock::now();
        // 4th step, postprocess
        postprocess(raw_outputs, frame_meta_with_batch);
        auto postprocess_time = std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::system_clock::now() - start_time);

        // end
        infer_combinations_time_cost(mats_to_infer.size(), prepare_time.count(), preprocess_time.count(), infer_time.count(), postprocess_time.count());
    }

    // the parameters of the blob, the same ones that the preprocess step
    // uses.
    vp_infer_backend::vp_blob_params vp_infer_node::vp_blob_params_of_node() const {
        vp_infer_backend::vp_blob_params params;
        params.scale = scale;
        params.mean = mean;
        params.std = std;
        params.swap_rb = swap_rb;
        params.size = cv::Size(input_width, input_height);
        return params;
    }

    // the fused path: the backend does the preprocessing and the inference.
    //
    // it is used when the backend owns a device: the blob then never exists
    // in the NCHW layout in the host memory, the pixels go from the frame to
    // the device and the engine reads them from there.
    //
    // the four steps are the same, they are simply executed by the backend
    // instead of the node. the result is identical.
    void vp_infer_node::run_infer_combinations_fused(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& frame_meta_with_batch) {
        std::vector<cv::Mat> mats_to_infer;
        std::vector<cv::Mat> raw_outputs;

        auto start_time = std::chrono::system_clock::now();
        // 1st step, prepare
        prepare(frame_meta_with_batch, mats_to_infer);
        auto prepare_time = std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::system_clock::now() - start_time);

        if (mats_to_infer.size() == 0) {
            return;
        }

        start_time = std::chrono::system_clock::now();
        // 2nd and 3rd steps, preprocess and infer, done by the backend.
        if (!backend->forward_with_preprocess(mats_to_infer, vp_blob_params_of_node(),
                                              last_output_names, raw_outputs)) {
            VP_WARN(vp_utils::string_format("[%s] the fused inference failed: %s",
                                            node_name.c_str(), backend->last_error().c_str()));
            infer_error_count++;
            return;
        }
        infer_count++;
        const auto infer_time = std::chrono::duration_cast<std::chrono::milliseconds>(
            std::chrono::system_clock::now() - start_time);

        start_time = std::chrono::system_clock::now();
        // 4th step, postprocess
        postprocess(raw_outputs, frame_meta_with_batch);
        auto postprocess_time = std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::system_clock::now() - start_time);

        // the preprocessing is included in the inference time here: they are
        // not separable any more, they run on the device.
        infer_combinations_time_cost(mats_to_infer.size(), prepare_time.count(), 0,
                                     infer_time.count(), postprocess_time.count());
    }

    // print all by default
    void vp_infer_node::infer_combinations_time_cost(int data_size, int prepare_time, int preprocess_time, int infer_time, int postprocess_time) {
        /*
        std::cout << "########## infer combinations summary ##########" << std::endl;
        std::cout << " node_name:" << node_name << std::endl;
        std::cout << " data_size:" << data_size << std::endl;
        std::cout << " prepare_time:" << prepare_time << "ms" << std::endl;
        std::cout << " preprocess_time:" << preprocess_time << "ms" << std::endl;
        std::cout << " infer_time:" << infer_time << "ms" << std::endl;
        std::cout << " postprocess_time:" << postprocess_time << "ms" << std::endl;
        std::cout << "########## infer combinations summary ##########" << std::endl;
        */

        std::ostringstream s_stream;
        s_stream << "\n########## infer combinations summary ##########\n";
        s_stream << " node_name:" << node_name << "\n";
        s_stream << " data_size:" << data_size << "\n";
        s_stream << " prepare_time:" << prepare_time << "ms\n";
        s_stream << " preprocess_time:" << preprocess_time << "ms\n";
        s_stream << " infer_time:" << infer_time << "ms\n";
        s_stream << " postprocess_time:" << postprocess_time << "ms\n";
        s_stream << "########## infer combinations summary ##########\n";     

        // to log
        VP_DEBUG(s_stream.str());
    }

    void vp_infer_node::load_labels() {
        try {
            std::ifstream label_stream(labels_path);
            for (std::string line; std::getline(label_stream, line); ) {
                if (!line.empty() && line[line.length() - 1] == '\r') {
                    line.erase(line.length() - 1);
                }
                labels.push_back(line);
            }
        }
        catch(const std::exception& e) {
            
        }  
    }
}