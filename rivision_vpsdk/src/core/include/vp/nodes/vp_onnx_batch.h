#pragma once

#include <string>
#include <utility>
#include <vector>

/*
* ############################################################################
* vp_onnx_batch.h
*
* the CONVERSION of an onnx model to a batched one.
*
* ############################################################################
* WHY:
*
* the provider of the npu of the spacemit boards does NOT support a dynamic
* batch dimension. the measurement is unambiguous:
*
*   - a model that declares a batch of 1 (or a symbolic one) produces a
*     tensor of ONE image, whatever the shape of the input is: the batch
*     dimension is PINNED by the first run of the session;
*   - a model that declares a batch of B produces a tensor of B images, and
*     it REFUSES a blob whose batch is not B ("Got invalid dimensions for
*     input: images ... Got: 1 Expected: 4").
*
* the batch is therefore a property of the MODEL FILE: the application
* cannot change it at runtime, and it must not have to know about it.
*
* the conversion is done ONCE, at the deployment, by the tool of this folder
* (see vp_onnx_batch.cpp and the script mkbatch.py). the runtime does NOT
* convert anything: the conversion of a model costs a second and it would
* be done at every start of the pipeline.
*
* THE CONVERSION IS SAFE:
*
* the conversion was verified on the reference engine (the x86 cpu provider
* of the onnxruntime): the outputs of a slot of a batch are BIT IDENTICAL to
* the outputs of the single run of the same picture (max|diff| = 0).
*
* it is the NPU that is NOT bit exact under batching: the quantisation
* points of the qdq model depend on the shape of the tensor. the effect was
* measured on a real picture (data/bus.jpg):
*
*   - the class scores: the max difference is 0.02 (they are stable),
*   - the box coordinates: the max difference is 1 to 8 pixels in the 640
*     space, and it grows with the index of the slot of the batch.
*
* the detections themselves are NOT affected: the same objects are found,
* with an IoU above 0.94 and the same class.
*
* ############################################################################
*/
namespace vp_nodes {

    // the path of the batched model of a model, for a given batch.
    //
    // it is the path of the original model with "_b<B>" inserted before the
    // extension:
    //
    //     ./models/model_zoo/vision/yolov8/yolov8n.onnx   ->   ./models/model_zoo/vision/yolov8/yolov8n_b4.onnx
    //
    // the function returns the path of the original model when the batch is
    // 1 (a batch of 1 needs no conversion) or when the file already exists
    // (the conversion is done once, at the deployment).
    std::string vp_batched_model_path(const std::string& model_path, int batch_size);

    // the batch that the model file DECLARES (0 when it is unknown, when
    // the file cannot be read, or when the batch is symbolic).
    //
    // it is the batch that the provider of the npu will PIN: the runtime
    // cannot change it, and it must know it to pick the right file.
    int vp_onnx_declared_batch(const std::string& model_path);

    // true when the model file declares a batch of "batch_size".
    //
    // it reads the shape of the input of the model from the protobuf of the
    // onnx file, WITHOUT the onnxruntime: the answer is needed before the
    // session is created, and the runtime of the vendor provider erases the
    // shapes.
    //
    // it returns false when the file cannot be read or when the model
    // declares a symbolic batch.
    bool vp_onnx_declares_batch(const std::string& model_path, int batch_size);

    // ----------------------------------------------------------------
    // the DISCOVERY of the batched models of a directory.
    // ----------------------------------------------------------------
    //
    // it returns the pairs (batch, path) of the files of the directory of
    // the model whose name is the name of the model with the "_b<B>"
    // suffix, sorted by the batch (the smallest first).
    //
    // it works from ANY file of the family: a caller that gives
    // "yolov8n.q_b2.onnx" still finds "yolov8n.q_b5.onnx".
    //
    // it is EMPTY when the directory cannot be read: the caller then falls
    // back on the hardcoded list of the powers of two.
    //
    // it is the DISCOVERY that makes the deployment free to convert a
    // model to ANY batch (3, 5, 6, 7...): the runtime finds the files
    // whatever their batch is, and it does not have to know in advance
    // what the deployment prepared.
    std::vector<std::pair<int, std::string>> vp_discover_batched_models(
        const std::string& model_path);

    // ----------------------------------------------------------------
    // the AUTO SELECTION of the batch (P1.7).
    // ----------------------------------------------------------------
    //
    // it finds the model file whose batch is the SMALLEST one that covers
    // the number of the cameras.
    //
    // WHY IT MATTERS:
    //
    // the batch of the npu is a property of the MODEL FILE (the provider
    // pins it, and it refuses a blob whose batch does not match). the
    // padding of the batch is therefore a pure WASTE of the computation of
    // the npu:
    //
    //     the waste = (B - N_real) / B
    //
    // with B = 8 and 3 cameras running, 62% of the computation of the npu
    // is spent on padding. the fill rate metric of vp_batch_infer_node
    // measures it, and this function is the fix.
    //
    // the deployment prepares SEVERAL files (the scripts/mkbatch.py
    // converts a model to "_b<B>", for ANY B), and the runtime picks the
    // one that fits the number of the cameras:
    //
    //     B = min { k : k >= N_cameras }
    //
    // WHY THE DISCOVERY AND NOT A LIST:
    //
    // the conversion of a model to a batch costs a deployment step (a
    // second per model), and the set of the batches must be small. the
    // powers of two cover the range with 4 files, and the waste of the
    // padding of the next power of two is at most 50%.
    //
    // but the list of the powers of two is a GUESS about what the
    // deployment did, and the deployment is FREE to prepare another batch:
    // the scripts/mkbatch.py takes the batch as an argument. a wrong guess
    // is expensive: the pipeline would load the batch of 8 while the batch
    // of 5 is on the disk, and it would pay (8 - 5) / 8 = 37% of padding
    // for nothing.
    //
    // it is not a theoretical risk: the repository ships a
    // "yolov8n.q_b5.onnx" (a batch of 5) and the scripts/bench_batch_ab.sh
    // runs FIVE cameras.
    //
    // the runtime therefore DISCOVERS the files of the directory of the
    // model: every file whose name is the name of the model with the
    // "_b<B>" suffix is a candidate, and the batch B is the one that the
    // file DECLARES (the suffix is only a hint, the declaration is the
    // truth). the list of the powers of two is only the FALLBACK, used
    // when the directory cannot be read.
    //
    // the RETURNED BATCH:
    //
    //   - it is 0 when NO file of the set can be found: the caller then
    //     keeps the batch it declared, and the node pads the batch (the
    //     historical behaviour, which always works),
    //   - it is the batch of the file that was found.
    //
    // the RETURNED PATH:
    //
    //   - it is the path of the file that declares the batch, when there is
    //     one (the usual case: the deployment prepared the models),
    //   - it is the path with the "_b<B>" suffix, when that file is the
    //     one that declares the batch.
    struct vp_auto_batch {
        // the batch of the model that was found (0 when there is none).
        int batch = 0;
        // the path of the model that was found (empty when there is none).
        std::string path;
        // true when a model was found.
        bool found() const {
            return batch > 0 && !path.empty();
        }
    };

    // the batchs that the deployment prepares.
    //
    // IT IS A DEFAULT, NOT A WHITELIST:
    //
    // the deployment is free to convert a model to ANY batch (the
    // scripts/mkbatch.py takes the batch as an argument: it is not limited
    // to the powers of two). a hardcoded list would therefore be a
    // GUESS about what the deployment did, and a wrong guess is expensive:
    // the pipeline would load the batch of 8 while the batch of 5 is on the
    // disk, and it would pay 37% of padding for nothing.
    //
    // it is kept for the callers that want the historical behaviour, and
    // it is the FALLBACK of the selection when the files cannot be
    // discovered (see vp_select_auto_batch).
    extern const int vp_auto_batch_candidates[];

    // the number of the candidates of the auto selection.
    extern const int vp_auto_batch_candidate_count;

    // find the model that fits the number of the cameras.
    //
    // the MODEL PATH is the path of the original model (the one without a
    // suffix): the function looks for the file that declares the batch in
    // the order of the candidates.
    //
    // THE DISCOVERY:
    //
    // the function DISCOVERS the files of the directory of the model: every
    // file whose name is the name of the model with the "_b<B>" suffix is a
    // candidate, and the batch B is the one that the file DECLARES (it is
    // read from the protobuf of the file: the suffix is only a hint, the
    // declaration is the truth).
    //
    // it is the reason why the list of 3/5/6/7 is not a gap: the files are
    // found whatever their batch is, and the runtime does not have to know
    // in advance what the deployment prepared.
    //
    // it NEVER fails: it returns an empty result when no file is found,
    // and the caller keeps its own batch.
    vp_auto_batch vp_select_auto_batch(const std::string& model_path,
                                        int camera_count);

    // ----------------------------------------------------------------
    // the RESOLUTION of the batch of a model for a given number of
    // pictures that are fed to it.
    // ----------------------------------------------------------------
    //
    // it answers ONE question: "the model that is on the disk, can it
    // take the pictures that the caller wants to give to it?"
    //
    // WHY IT EXISTS:
    //
    // the batch of the session of the npu is PINNED by the model file, and
    // the provider REFUSES a blob whose batch does not match:
    //
    //     [Warn] [onnxruntime] the run failed: Got invalid dimensions for
    //            input: images for the following indices
    //            index: 0 Got: 1 Expected: 5
    //
    // the failure is SILENT and it is DANGEROUS: the pipeline keeps
    // running, the streams are published, they show the fps, and they show
    // NO BOX AT ALL. it looks like a rendering bug, and it is not: the
    // detections simply do not exist.
    //
    // the caller therefore asks the resolver BEFORE it creates any
    // session, and it refuses to start when the answer is "no".
    //
    // ----------------------------------------------------------------
    // the RESULT of the resolution.
    // ----------------------------------------------------------------
    struct vp_batch_resolution {
        // the batch that the caller MUST feed: it is the batch that the
        // model file DECLARES.
        int declared_batch = 0;
        // the file that must be loaded: it is the file of the family whose
        // name declares the batch (it can be the file of the caller).
        std::string path;
        // true when the file declares EXACTLY the batch that the caller
        // wants to feed.
        bool exact = false;
        // the batch that the caller wants to feed (its input).
        int wanted_batch = 0;
    };

    // it resolves the batch of the model for "wanted_batch" pictures.
    //
    // the rules are the following:
    //
    //   1. the batch that the caller wants is the number of the pictures
    //      that it feeds to the session. it is a HARD requirement: the
    //      blob must have exactly that many images.
    //
    //   2. the file that is loaded MUST declare that batch. the runtime
    //      cannot change the batch of the session, and it cannot pad the
    //      blob to the batch of the model either: the padding is the job
    //      of the node that merges the frames (vp_batch_infer_node), and
    //      only when the caller declares that it wants a padded batch.
    //
    //   3. when the file of the caller declares another batch, the family
    //      of the file is searched for the file that declares the wanted
    //      batch: the name of the family is the name of the file with the
    //      "_b<B>" suffix removed.
    //
    // it returns a result whose "exact" is false when no file of the
    // family declares the wanted batch: the caller MUST NOT start, it
    // would fail silently.
    vp_batch_resolution vp_resolve_batch(const std::string& model_path,
                                          int wanted_batch);
}
