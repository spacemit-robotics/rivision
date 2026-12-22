#include "vp/nodes/vp_infer_backend.h"

#include <opencv2/dnn.hpp>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"
#include "vp/nodes/vp_onnx_backend.h"

namespace vp_nodes {

    std::string vp_infer_backend_type_to_string(vp_infer_backend_type type) {
        switch (type) {
            case vp_infer_backend_type::OPENCV_DNN:
                return "opencv_dnn";
            case vp_infer_backend_type::ONNXRUNTIME:
                return "onnxruntime";
            case vp_infer_backend_type::TENSORRT:
                return "tensorrt";
            default:
                return "unknown";
        }
    }

    // -----------------------------------------------------------------------
    // the cv::dnn backend, the historical and the default one.
    //
    // it wraps the cv::dnn::Net exactly as the vp_infer_node used to do, the
    // behaviour is identical.
    // -----------------------------------------------------------------------
    class vp_opencv_dnn_backend : public vp_infer_backend {
    private:
        cv::dnn::Net net;
        // the names of the outputs, they are needed because the callers must
        // not rely on the order of the outputs.
        std::vector<std::string> out_names;
        std::string error;

    public:
        vp_opencv_dnn_backend(const std::string& model_path,
                              const std::string& model_config_path,
                              const vp_infer_backend_config& config) {
            try {
                net = cv::dnn::readNet(model_path, model_config_path);
#ifdef VP_WITH_CUDA
                net.setPreferableBackend(cv::dnn::DNN_BACKEND_CUDA);
                net.setPreferableTarget(cv::dnn::DNN_TARGET_CUDA);
#else
                // the cuda backend of cv::dnn is deprecated since opencv 4.2
                // and it is only compiled in when VP_WITH_CUDA is set. the
                // backend is left on its default value (the cpu one) when the
                // cuda support is not there.
                (void)config;
#endif
            }
            catch (const std::exception& e) {
                error = std::string("cv::dnn::readNet failed: ") + e.what();
                VP_WARN(vp_utils::string_format("[opencv_dnn] cannot load the network '%s': %s",
                                                model_path.c_str(), e.what()));
                return;
            }
            if (net.empty()) {
                error = "the network is empty after the load";
                VP_WARN(vp_utils::string_format("[opencv_dnn] the network '%s' is empty after the load",
                                                model_path.c_str()));
                return;
            }
            out_names = net.getUnconnectedOutLayersNames();
        }

        bool valid() const override {
            return !net.empty();
        }

        std::string name() const override {
            return "opencv_dnn";
        }

        vp_infer_backend_type type() const override {
            return vp_infer_backend_type::OPENCV_DNN;
        }

        std::string last_error() const override {
            return error;
        }

        bool forward(const cv::Mat& blob,
                     std::vector<std::string>& output_names,
                     std::vector<cv::Mat>& raw_outputs) override {
            if (!valid()) {
                return false;
            }
            if (blob.dims != 4) {
                error = "the blob is not a 4D matrix";
                return false;
            }
            try {
                net.setInput(blob);
                // the names of the outputs are read AFTER the setInput: in
                // opencv 4.6 the call fails with an empty outputBlobs
                // assertion when it is done before.
                out_names = net.getUnconnectedOutLayersNames();
                net.forward(raw_outputs, out_names);
            }
            catch (const std::exception& e) {
                error = std::string("the forward failed: ") + e.what();
                raw_outputs.clear();
                return false;
            }
            output_names = out_names;
            return true;
        }
    };

    // -----------------------------------------------------------------------
    // the factory.
    // -----------------------------------------------------------------------
    std::shared_ptr<vp_infer_backend> vp_create_infer_backend(vp_infer_backend_type type,
                                                              const std::string& model_path,
                                                              const std::string& model_config_path,
                                                              const vp_infer_backend_config& config,
                                                              std::string& error) {
        switch (type) {
            case vp_infer_backend_type::OPENCV_DNN: {
                auto backend = std::make_shared<vp_opencv_dnn_backend>(model_path, model_config_path, config);
                if (!backend->valid()) {
                    error = backend->last_error();
                    return nullptr;
                }
                error = "";
                return backend;
            }
            case vp_infer_backend_type::ONNXRUNTIME: {
#ifdef VP_WITH_ONNXRUNTIME
                auto backend = vp_create_onnx_backend(model_path, config);
                if (!backend || !backend->valid()) {
                    error = backend ? backend->last_error() : "the onnxruntime backend is not available";
                    return nullptr;
                }
                error = "";
                return backend;
#else
                error = "the onnxruntime backend is not compiled in, rebuild with VP_WITH_ONNXRUNTIME=ON";
                VP_WARN(vp_utils::string_format("[%s] %s", "onnxruntime", error.c_str()));
                return nullptr;
#endif
            }
            case vp_infer_backend_type::TENSORRT: {
#ifdef VP_WITH_TRT
                auto backend = vp_create_tensorrt_backend(model_path, config);
                if (!backend || !backend->valid()) {
                    error = backend ? backend->last_error() : "the tensorrt backend is not available";
                    return nullptr;
                }
                error = "";
                return backend;
#else
                error = "the tensorrt backend is not compiled in, rebuild with VP_WITH_TRT=ON";
                VP_WARN(vp_utils::string_format("[%s] %s", "tensorrt", error.c_str()));
                return nullptr;
#endif
            }
            default:
                error = "unknown backend type";
                return nullptr;
        }
    }
}
