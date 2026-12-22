#pragma once

#include <string>

namespace vp_nodes {

    // -----------------------------------------------------------------------
    // the relaxation of the static input shape of an onnx model.
    //
    // why:
    //
    // the yunet models declare a static input shape (the 2022mar one is
    // [1, 3, 120, 160], the 2023mar one is [1, 3, 640, 640]) but their
    // network is fully convolutional: it runs at any resolution.
    //
    // the two engines do not agree on this point:
    //
    //   - cv::dnn ignores the declared shape of the model: the blob that is
    //     given to the network decides of the resolution. this is what the
    //     historical videopipe does, the picture is fed at its native size.
    //
    //   - onnxruntime enforces the declared shape: a blob of another size is
    //     rejected with "Got invalid dimensions for input".
    //
    // the difference is not a detail: it is the difference between a face
    // detector that runs on the frames of the pipeline and one that cannot
    // run at all.
    //
    // the relaxation is done on the protobuf of the model: the fixed
    // dimensions of the input (and of the outputs) are replaced by symbolic
    // ones. the rest of the model is left untouched, the network itself does
    // not change.
    //
    // the result is written next to the original model, the name of the
    // original one is suffixed with "_dynamic.onnx". the file is reused when
    // it already exists, the conversion is done once.
    //
    // the function returns the path of the model to load:
    //   - the path of the original model when the relaxation is not needed
    //     (the model already has a dynamic shape) or when it failed (the
    //     caller then logs the error of the engine).
    //   - the path of the relaxed model otherwise.
    // -----------------------------------------------------------------------
    std::string vp_relax_onnx_input_shape(const std::string& model_path);
}
