#pragma once

#include "vp/nodes/vp_infer_backend.h"

namespace vp_nodes {
#ifdef VP_WITH_ONNXRUNTIME
    // create the onnxruntime backend.
    // it returns nullptr when the session could not be created (the model is
    // missing, the library is broken, the execution provider is unknown, ...).
    std::shared_ptr<vp_infer_backend> vp_create_onnx_backend(const std::string& model_path,
                                                              const vp_infer_backend_config& config);
#endif
}
