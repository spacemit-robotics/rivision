#pragma once

/*
* ############################################################################
* vpsdk_embedding.h
*
* a STANDALONE public module for the two embedding inputs of a search service:
*
*   clip_text   : text from an api, or text produced by a vlm;
*   clip_image  : a picture from an api, or a snapshot taken by a trigger.
*
* the core Pipeline deliberately does NOT own a CLIP/BERT tokenizer: the
* vocabulary belongs to the model bundle.  this module is included by
* vpsdk.h and shipped in libvpsdk.so, but no part of Pipeline depends on
* it.  an application that already has a tokenizer can ignore it.
*
* IT DOES NOT PRETEND THAT A NETWORK RUN IS SYNCHRONOUS:
* Pipeline::run_on_demand_model is asynchronous, so this module builds the
* named TensorInputs and the application submits them; the result is turned
* into an EmbeddingRecord in the OnDemandCallback.
* ############################################################################
*/

#include <cstdint>
#include <memory>
#include <string>
#include <vector>

#include "vpsdk/vpsdk_export.h"
#include "vpsdk/vpsdk_pipeline.h"
#include "vpsdk/vpsdk_types.h"

namespace vpsdk {

    // ---------------------------------------------------------------------
    // the SOURCE of an embedding, recorded with the vector.
    // ---------------------------------------------------------------------
    enum class VPSDK_API EmbeddingSource {
        // text submitted through an api call.
        ApiText = 0,
        // text produced by a vlm model.
        VlmText = 1,
        // a picture submitted through an api call.
        ApiImage = 2,
        // a picture captured when a trigger fired.
        TriggerSnapshot = 3,
    };

    VPSDK_API const char* embedding_source_name(EmbeddingSource source) noexcept;

    // ---------------------------------------------------------------------
    // WHERE an embedding came from, so a hit in a vector store can be
    // traced back to the frame / event that produced it.
    // ---------------------------------------------------------------------
    struct VPSDK_API EmbeddingProvenance {
        // the camera, -1 when the vector did not come from a camera.
        int channel_index = -1;
        // the frame the model ran on, -1 when unknown.
        int frame_index = -1;
        // the timestamp of that frame, in microseconds.
        uint64_t pts_us = 0;
        // the id of a trigger event, empty when there was none.
        std::string event_id;
    };

    // ---------------------------------------------------------------------
    // ONE embedding ready to be stored in FTS5 + a vector store.
    // ---------------------------------------------------------------------
    struct VPSDK_API EmbeddingRecord {
        // the id of the on demand model that produced the vector.
        std::string model_id;
        // text or image, from where.
        EmbeddingSource source = EmbeddingSource::ApiText;
        // the text that was embedded, empty for an image.
        std::string text;
        // the index of a token chunk of a long text, 0 otherwise.
        int chunk_index = 0;
        // the vector, normally 512 floats and L2 normalised.
        std::vector<float> vector;
        // true when the vector is L2 normalised (by the sdk or by the
        // conversion): a dot product of two of them is a cosine.
        bool normalized = false;
        // true when the run succeeded AND the vector is usable.
        bool ok = false;
        // the reason of a failure, empty on success.
        std::string error;
        // the frame / event the vector belongs to.
        EmbeddingProvenance provenance;

        // a vector is usable when it has no NaN/Inf, is not all zero and
        // has a norm of 1 within 1e-3 (the same rule as video_pipe's
        // vp_clip_embedding::healthy()).
        bool healthy() const;
    };

    // ---------------------------------------------------------------------
    // a helper that turns text into the tensors of a CLIP/BERT text tower.
    // ---------------------------------------------------------------------
    class VPSDK_API TextEmbedder {
    public:
        struct VPSDK_API Options {
            // the directory that holds vocab.txt.
            std::string model_dir;
            // the vocabulary, relative to model_dir when not absolute.
            std::string vocab_file = "vocab.txt";
            // the context length of the text tower (cn_clip uses 52).
            int context_length = 52;
            // the name of the input_ids tensor of the model.
            std::string ids_name = "input_ids";
            // the name of the attention_mask tensor of the model.
            std::string mask_name = "attention_mask";
        };

        explicit TextEmbedder(const Options& options);
        ~TextEmbedder();

        TextEmbedder(const TextEmbedder&) = delete;
        TextEmbedder& operator=(const TextEmbedder&) = delete;

        // load the vocabulary.  call once before the methods below;
        // idempotent on success.
        bool load(std::string& error);

        // the number of RAW tokens, [CLS] and [SEP] included, WITHOUT
        // padding and WITHOUT truncation.  it is what tells whether the
        // text fits the window.
        size_t token_count(const std::string& text) const;

        // true when token_count() is greater than context_length: a
        // single tensor would cut the tail of the text.
        bool truncated(const std::string& text) const;

        // the number of token chunks needed to keep the whole text.
        // a chunk holds at most context_length - 2 body tokens, between
        // [CLS] and [SEP] (the same rule as video_pipe's chunking).
        size_t chunk_count(const std::string& text) const;

        // the named tensors of one chunk (0-based), ready for
        // Pipeline::run_on_demand_model(model_id, tensors).  every chunk
        // is padded to context_length and has its own attention mask.
        bool chunk_tensors(const std::string& text, size_t chunk_index,
                           std::vector<TensorInput>& tensors,
                           std::string& error) const;

        // the FIRST chunk: convenient when the text fits the window.
        // for a long text, iterate chunk_count() with chunk_tensors().
        bool text_tensors(const std::string& text,
                          std::vector<TensorInput>& tensors,
                          std::string& error) const;

        class Impl;
    private:
        std::unique_ptr<Impl> m_impl;
    };

    // ---------------------------------------------------------------------
    // turn the result of a CLIP text/image tower into a storeable record.
    // it is meant to be called from an OnDemandCallback; it does not run a
    // model and it does not block.
    //
    // channel/frame/pts of the OnDemandResult are copied into the
    // provenance; `override` fills what is set (>= 0, != 0, non empty).
    // if the sdk did not normalise the vector, this function does it, so
    // every record returned with ok=true has a unit norm.
    // ---------------------------------------------------------------------
    VPSDK_API EmbeddingRecord to_embedding_record(
        const OnDemandResult& result,
        EmbeddingSource source = EmbeddingSource::ApiText,
        const std::string& text = "",
        int chunk_index = 0,
        const EmbeddingProvenance& override = EmbeddingProvenance());

    // ---------------------------------------------------------------------
    // cosine similarity of two vectors.  0 when either is empty, not
    // finite or degenerate; the vectors need not be normalised.
    // ---------------------------------------------------------------------
    VPSDK_API double cosine_similarity(const std::vector<float>& a,
                                       const std::vector<float>& b);

    // keep the MAX cosine of a query against all chunks: the rule used by
    // video_pipe's vp_clip_best_match (a document matches if SOME part of
    // it matches), measured to be better than averaging unrelated chunks.
    // records that are not ok/healthy are ignored.
    VPSDK_API double best_chunk_match(const std::vector<EmbeddingRecord>& chunks,
                                      const std::vector<float>& query);

} // namespace vpsdk
