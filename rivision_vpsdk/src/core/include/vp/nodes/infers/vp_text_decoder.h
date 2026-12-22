#pragma once

#include <memory>
#include <string>
#include <vector>

#include <opencv2/core.hpp>

/*
* ############################################################################
* vp_text_decoder.h
*
* the TEXT half of a VLM: the llama.cpp of the board, embedded in the sdk.
*
* ############################################################################
* WHY IT IS IN THE SDK AND NOT IN THE APPLICATION:
*
* the sdk owns the GATE of the npu cores, and the gate is what makes the two
* halves of a vlm correct:
*
*   - the VISION encoder runs on the npu: it holds the cores, and the
*     detectors wait for it (a short, bounded work),
*   - the TEXT decoder runs on the CPU for SECONDS: it must NOT hold the
*     cores, or every detection of every camera stops for that whole time.
*
* only the sdk knows when the first half ends and the second begins.  an
* application that owns the decoder cannot make that decision, and the seam
* it used before (a callback of the application) left the fusion of the
* image tokens, the kv cache and the sampling loop to be written again by
* every integration.
*
* ############################################################################
* THE FUSION (the llava / fastvlm architecture):
*
* the prompt holds a marker (<image>) where the picture goes.  the text
* before and after it is TOKENIZED, and the picture is not: the vision
* encoder gives one EMBEDDING per image token.  the sequence that is fed to
* the decoder is therefore
*
*     [ ids of the text before ] [ embeddings of the picture ] [ ids of the text after ]
*
* the two cannot be mixed in ONE batch (a batch holds ids or embeddings),
* so the prefill is done in SEGMENTS, with the positions continuing across
* them: the kv cache carries the state, and the result is the same as a
* single batch.
*
* ############################################################################
*/
namespace vp_nodes {

    // the options of the text decoder.
    struct vp_text_decoder_options {
        // the path of the gguf of the text model.
        std::string model_path;

        // the size of the context: it holds the prompt AND the answer.
        int context_size = 2048;

        // the threads of the decode (it is a cpu work).
        int threads = 4;

        // the maximum number of the tokens that are GENERATED.
        int max_new_tokens = 64;

        // the hidden size of the text model: it must be the last dimension
        // of the output of the vision encoder (896 for the fastvlm 0.5B).
        int hidden_size = 896;

        // the prompt of the question, with the marker <image> where the
        // picture goes.
        //
        // it is the chat template of the model: a text model that expects
        // another one answers badly, and the prompt is therefore a
        // parameter and not a constant.
        std::string prompt =
            "<|im_start|>user\n<image>\n"
            "describe the picture in one short sentence<|im_end|>\n"
            "<|im_start|>assistant\n";

        // the marker of the picture in the prompt.
        std::string image_marker = "<image>";
    };

    // the decoder of the text of a vlm.
    //
    // it is OPAQUE: llama.h is a C header of a third party library, and it
    // must not leak into every translation unit that includes this header
    // (the nodes, the samples, the tests).  the ABI of the sdk must not
    // depend on the ABI of llama.cpp.
    class vp_text_decoder {
    public:
        explicit vp_text_decoder(const vp_text_decoder_options& options);
        ~vp_text_decoder();

        vp_text_decoder(const vp_text_decoder&) = delete;
        vp_text_decoder& operator=(const vp_text_decoder&) = delete;

        // load the model and create the context.
        //
        // it is the expensive step (the model is read from the disk), and it
        // is done ONCE: the decoder is resident, and the trigger only runs
        // it.
        bool load();

        // true when the model and the context are ready.
        bool ready() const;

        // the reason of the last failure.
        const std::string& last_error() const;

        // run the decoder on the image tokens of the vision encoder.
        //
        // image_tokens: one ROW per image token, one COLUMN per hidden
        // dimension (the shape [n, hidden] of the output of the encoder).
        //
        // the answer is appended to `answer`, and it is EMPTY when the decode
        // failed (a vision encoder can succeed while the text model has
        // nothing to say: the caller must check the answer and not only the
        // return value).
        bool decode(const cv::Mat& image_tokens, std::string& answer);

        // the number of the runs.
        int64_t run_count() const;

    private:
        struct impl;
        std::unique_ptr<impl> m_impl;
    };

    using vp_text_decoder_ptr = std::shared_ptr<vp_text_decoder>;
}
