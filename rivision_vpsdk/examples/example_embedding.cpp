/*
* example_embedding.cpp
*
* the four ways a search service produces a CLIP embedding, using the
* standalone embedding module of the sdk:
*
*   1. clip_text  from an api string;
*   2. clip_text  from the text a vlm generated (OnDemandResult::text);
*   3. clip_image from an api picture;
*   4. clip_image from a snapshot taken when a trigger fired.
*
* the point of the example is the CONTRACT, not a live network run: it can
* be compiled and run without an npu and without any model.  with a real
* pipeline, the tensors below are submitted with
* Pipeline::run_on_demand_model(id, tensors) and the vectors are taken from
* the OnDemandCallback (to_embedding_record) and written to FTS5 + a vector
* store.
*/
#include <cmath>
#include <fstream>
#include <iostream>
#include <string>
#include <vector>

#include "vpsdk/vpsdk.h"

namespace {

    void print_record(const vpsdk::EmbeddingRecord& record) {
        std::cout << "  source=" << vpsdk::embedding_source_name(record.source)
                  << " model=" << record.model_id
                  << " chunk=" << record.chunk_index
                  << " text=\"" << record.text << "\""
                  << " dim=" << record.vector.size()
                  << " normalized=" << (record.normalized ? "yes" : "no")
                  << " healthy=" << (record.healthy() ? "yes" : "no")
                  << " channel=" << record.provenance.channel_index
                  << " frame=" << record.provenance.frame_index
                  << " event=" << record.provenance.event_id << "\n";
    }

    std::string make_vocab(const std::string& path) {
        std::ofstream out(path);
        out << "[PAD]\n[UNK]\n[CLS]\n[SEP]\n"
            << "a\nred\ncar\npasses\na\nwhite\ntruck\n"
            << "snapshot\ntrigger\n";
        return path;
    }

} // namespace

int main() {
    // ---- 1. clip_text from an api string -------------------------------
    const std::string vocab = make_vocab("/tmp/example_embedding_vocab.txt");
    vpsdk::TextEmbedder::Options options;
    options.vocab_file = vocab;
    options.context_length = 12;
    vpsdk::TextEmbedder embedder(options);
    std::string error;
    if (!embedder.load(error)) {
        std::cerr << "cannot load vocab: " << error << "\n";
        return 1;
    }
    std::vector<vpsdk::TensorInput> tensors;
    if (!embedder.text_tensors("a red car", tensors, error)) {
        std::cerr << "cannot tokenize: " << error << "\n";
        return 1;
    }
    std::cout << "[1] api text -> " << tensors[0].name << " "
              << tensors[0].shape[1] << " ids, " << tensors[1].name << " mask\n";

    // with a live pipeline:
    //   pipeline.run_on_demand_model("clip_text", tensors);
    // and in the OnDemandCallback:
    //   auto record = vpsdk::to_embedding_record(result, ApiText, "a red car");
    //   index_fts5(record.model_id, record.text);
    //   index_vector(record.model_id, record.vector);
    vpsdk::OnDemandResult api_result;
    api_result.model_id = "clip_text";
    api_result.normalized = false;  // the helper normalises it
    api_result.outputs.push_back({"output0", {1, 3}, {0.1f, 0.2f, 0.3f}});
    const auto api_record = vpsdk::to_embedding_record(
        api_result, vpsdk::EmbeddingSource::ApiText, "a red car");
    print_record(api_record);

    // a long text is cut by TOKENS (context_length - 2 body tokens per
    // chunk), the same rule as video_pipe's embed_text_chunks().
    const std::string long_text = "a red car passes a white truck";
    std::cout << "[1b] long text: " << embedder.token_count(long_text)
              << " tokens, " << embedder.chunk_count(long_text) << " chunks\n";

    // ---- 2. clip_text from the text of a vlm ---------------------------
    // the sdk never tokenizes a vlm: it reports the generated text in
    // OnDemandResult::text (or decodes it with TextGenerator).  the SAME
    // embedder embeds that text: one module, two sources.
    vpsdk::OnDemandResult vlm_result;
    vlm_result.model_id = "vlm";
    vlm_result.text = "a white truck";
    std::vector<vpsdk::TensorInput> vlm_tensors;
    if (embedder.text_tensors(vlm_result.text, vlm_tensors, error)) {
        std::cout << "[2] vlm text \"" << vlm_result.text << "\" -> "
                  << vlm_tensors[0].values.size() << " ids\n";
    }
    vpsdk::OnDemandResult vlm_clip_result;
    vlm_clip_result.model_id = "clip_text";
    vlm_clip_result.normalized = false;
    vlm_clip_result.outputs.push_back({"output0", {1, 3}, {0.3f, 0.2f, 0.1f}});
    print_record(vpsdk::to_embedding_record(
        vlm_clip_result, vpsdk::EmbeddingSource::VlmText, vlm_result.text));

    // ---- 3. clip_image from an api picture -----------------------------
    // a picture is not tokenized: preprocess it for the vision tower
    // (224x224, clip mean/std, rgb) and submit it as one float tensor:
    //   TensorInput pixels;
    //   pixels.name = "pixel_values";
    //   pixels.shape = {1, 3, 224, 224};
    //   pixels.values = ...;   // from the application's image decoder
    //   pipeline.run_on_demand_model("clip_vision", {pixels});
    vpsdk::OnDemandResult api_image_result;
    api_image_result.model_id = "clip_vision";
    api_image_result.normalized = false;
    api_image_result.outputs.push_back({"output0", {1, 3}, {0.2f, 0.1f, 0.3f}});
    print_record(vpsdk::to_embedding_record(
        api_image_result, vpsdk::EmbeddingSource::ApiImage));

    // ---- 4. clip_image from a trigger snapshot -------------------------
    // a trigger fires in the watcher thread; capture a frame there (the
    // application owns the buffer), hand it to the vision tower, and
    // record the SOURCE and the PROVENANCE so a hit can be traced back to
    // the camera/frame/event that produced it:
    vpsdk::OnDemandResult snapshot_result;
    snapshot_result.model_id = "clip_vision";
    snapshot_result.channel = 7;
    snapshot_result.frame_index = 12345;
    snapshot_result.pts_us = 987654321;
    snapshot_result.normalized = false;
    snapshot_result.outputs.push_back({"output0", {1, 3}, {0.2f, 0.1f, 0.3f}});
    vpsdk::EmbeddingProvenance event;
    event.event_id = "trigger-42";
    print_record(vpsdk::to_embedding_record(
        snapshot_result, vpsdk::EmbeddingSource::TriggerSnapshot,
        "", 0, event));

    // ---- retrieval -----------------------------------------------------
    // a query against chunks keeps the MAX cosine (a document matches if
    // some chunk matches), as in video_pipe's clip_best_match.  records
    // that are not healthy are ignored.
    std::vector<vpsdk::EmbeddingRecord> chunks;
    chunks.push_back(api_record);
    chunks.push_back(vpsdk::to_embedding_record(
        vlm_clip_result, vpsdk::EmbeddingSource::VlmText, "a white truck", 1));
    std::cout << "[5] best chunk match="
              << vpsdk::best_chunk_match(chunks, {0.1f, 0.2f, 0.3f})
              << "\n";
    return 0;
}
