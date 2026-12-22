// tests of the STANDALONE embedding module (the public API, shared library).
#include <gtest/gtest.h>

#include <algorithm>
#include <cmath>
#include <fstream>
#include <string>

#include "vpsdk/vpsdk.h"

namespace {

    std::string write_vocab() {
        const std::string path = "/tmp/vpsdk_embedding_vocab.txt";
        std::ofstream out(path);
        out << "[PAD]\n[UNK]\n[CLS]\n[SEP]\n"
            << "hello\nworld\nrun\n##ning\ncamera\n"
            << "a\nb\n";
        out.close();
        return path;
    }

    std::string write_chinese_vocab() {
        // a minimal cn_clip-style vocabulary: every Chinese character is
        // its own token and also has a ## continuation form.
        const std::string path = "/tmp/vpsdk_embedding_zh_vocab.txt";
        std::ofstream out(path);
        out << "[PAD]\n[UNK]\n[CLS]\n[SEP]\n"
            << "中\n文\n摄\n像\n头\n白\n色\n汽\n车\n";
        for (const char* ch : {"中", "文", "摄", "像", "头",
                               "白", "色", "汽", "车"}) {
            out << "##" << ch << "\n";
        }
        out.close();
        return path;
    }

    vpsdk::TextEmbedder make_embedder(const std::string& vocab_path) {
        vpsdk::TextEmbedder::Options options;
        options.vocab_file = vocab_path;
        options.context_length = 8;
        return vpsdk::TextEmbedder(options);
    }

} // namespace

TEST(EmbeddingHelper, load_and_tokenize) {
    const auto path = write_vocab();
    auto embedder = make_embedder(path);
    std::string error;
    ASSERT_TRUE(embedder.load(error)) << error;

    std::vector<vpsdk::TensorInput> tensors;
    ASSERT_TRUE(embedder.text_tensors("hello world", tensors, error)) << error;
    ASSERT_EQ(tensors.size(), 2u);
    EXPECT_EQ(tensors[0].name, "input_ids");
    EXPECT_EQ(tensors[1].name, "attention_mask");
    EXPECT_EQ(tensors[0].type, vpsdk::TensorInput::ElementType::Int64);
    EXPECT_EQ(tensors[0].shape[1], 8);
    EXPECT_EQ(tensors[0].values.size(), 8u);
    // [CLS](2) hello(4) world(5) [SEP](3) [PAD](0)...
    EXPECT_EQ(tensors[0].values[0], 2);
    EXPECT_EQ(tensors[0].values[1], 4);
    EXPECT_EQ(tensors[0].values[2], 5);
    EXPECT_EQ(tensors[0].values[3], 3);
    EXPECT_EQ(tensors[0].values[4], 0);
    EXPECT_EQ(tensors[1].values[3], 1);
    EXPECT_EQ(tensors[1].values[4], 0);
}

TEST(EmbeddingHelper, wordpiece_and_unknown) {
    const auto path = write_vocab();
    auto embedder = make_embedder(path);
    std::string error;
    ASSERT_TRUE(embedder.load(error)) << error;

    std::vector<vpsdk::TensorInput> tensors;
    ASSERT_TRUE(embedder.text_tensors("running xyz", tensors, error)) << error;
    // run(6) ##ning(7) [UNK](1)
    EXPECT_EQ(tensors[0].values[1], 6);
    EXPECT_EQ(tensors[0].values[2], 7);
    EXPECT_EQ(tensors[0].values[3], 1);
}

TEST(EmbeddingHelper, token_semantics_and_chunks) {
    const auto path = write_vocab();
    auto embedder = make_embedder(path);
    std::string error;
    ASSERT_TRUE(embedder.load(error)) << error;

    // a long unknown word is ONE [UNK]: raw token count is 3, and it does
    // not fit the 8 token window after [CLS]/[UNK]/[SEP].
    const std::string long_word(100, 'a');
    EXPECT_EQ(embedder.token_count(long_word), 3u);
    EXPECT_FALSE(embedder.truncated("hello world"));
    EXPECT_FALSE(embedder.truncated(long_word));  // 3 tokens <= window
    EXPECT_EQ(embedder.chunk_count(long_word), 1u);

    std::vector<vpsdk::TensorInput> tensors;
    ASSERT_TRUE(embedder.text_tensors(long_word, tensors, error));
    EXPECT_EQ(tensors[0].values.size(), 8u);
    EXPECT_EQ(tensors[1].values[3], 0);  // only 3 real tokens

    // a text of many short KNOWN words is cut by TOKENS, not by words:
    // 6 body tokens per chunk (context_length - 2).
    const std::string many = "a a a a a a a a a a a a a a";
    EXPECT_EQ(embedder.token_count(many), 16u);
    EXPECT_TRUE(embedder.truncated(many));
    EXPECT_EQ(embedder.chunk_count(many), 3u);
    ASSERT_TRUE(embedder.chunk_tensors(many, 0, tensors, error)) << error;
    EXPECT_EQ(tensors[0].values[0], 2);  // [CLS]
    EXPECT_EQ(tensors[0].values[7], 3);  // [SEP] at the end of chunk 0
    ASSERT_TRUE(embedder.chunk_tensors(many, 2, tensors, error)) << error;
    EXPECT_EQ(tensors[0].values[0], 2);
    // an out of range chunk is an ERROR, not a silent first chunk.
    EXPECT_FALSE(embedder.chunk_tensors(many, 3, tensors, error));
    EXPECT_FALSE(error.empty());
}

TEST(EmbeddingHelper, record_health_and_provenance) {
    vpsdk::OnDemandResult result;
    result.model_id = "clip_vision";
    result.channel = 3;
    result.frame_index = 42;
    result.pts_us = 123456;
    result.outputs.push_back({"output0", {1, 2}, {3.0f, 4.0f}});

    vpsdk::EmbeddingProvenance override;
    override.event_id = "trigger-7";
    const auto record = vpsdk::to_embedding_record(
        result, vpsdk::EmbeddingSource::TriggerSnapshot, "", 0, override);
    ASSERT_TRUE(record.ok);
    EXPECT_TRUE(record.healthy());
    EXPECT_TRUE(record.normalized);  // the sdk did not normalise: the helper did
    EXPECT_FLOAT_EQ(record.vector[0], 0.6f);
    EXPECT_FLOAT_EQ(record.vector[1], 0.8f);
    EXPECT_EQ(record.provenance.channel_index, 3);
    EXPECT_EQ(record.provenance.frame_index, 42);
    EXPECT_EQ(record.provenance.pts_us, 123456u);
    EXPECT_EQ(record.provenance.event_id, "trigger-7");

    vpsdk::OnDemandResult bad;
    bad.model_id = "clip_text";
    bad.outputs.push_back({"output0", {1, 2}, {0.0f, 0.0f}});
    const auto zero = vpsdk::to_embedding_record(bad);
    EXPECT_FALSE(zero.ok);
    EXPECT_FALSE(zero.healthy());
    EXPECT_FALSE(zero.error.empty());

    vpsdk::OnDemandResult nan;
    nan.outputs.push_back({"output0", {1, 2},
                           {std::nanf(""), 1.0f}});
    const auto nan_record = vpsdk::to_embedding_record(nan);
    EXPECT_FALSE(nan_record.ok);
    EXPECT_FALSE(nan_record.healthy());
}

TEST(EmbeddingHelper, cosine_and_best_match) {
    std::vector<vpsdk::EmbeddingRecord> chunks(3);
    chunks[0].ok = true;
    chunks[0].vector = {1.0f, 0.0f};
    chunks[1].ok = true;
    chunks[1].vector = {0.0f, 1.0f};
    chunks[2].ok = true;
    chunks[2].vector = {0.0f, 0.0f};  // degenerate: ignored
    EXPECT_DOUBLE_EQ(vpsdk::cosine_similarity({1, 0}, {1, 0}), 1.0);
    EXPECT_DOUBLE_EQ(vpsdk::cosine_similarity({1, 0}, {0, 1}), 0.0);
    EXPECT_DOUBLE_EQ(vpsdk::best_chunk_match(chunks, {0, 1}), 1.0);

    vpsdk::OnDemandResult text;
    text.model_id = "clip_text";
    text.normalized = false;  // the helper normalises it
    text.outputs.push_back({"output0", {1, 2}, {3.0f, 4.0f}});
    const auto record = vpsdk::to_embedding_record(
        text, vpsdk::EmbeddingSource::VlmText, "a cat", 0);
    EXPECT_TRUE(record.ok);
    EXPECT_TRUE(record.normalized);
    EXPECT_TRUE(record.healthy());
    EXPECT_EQ(record.source, vpsdk::EmbeddingSource::VlmText);
    EXPECT_EQ(record.text, "a cat");
    EXPECT_EQ(record.vector.size(), 2u);
    EXPECT_FLOAT_EQ(record.vector[0], 0.6f);  // {3,4} normalised by the helper
    EXPECT_FLOAT_EQ(record.vector[1], 0.8f);
}

// ---------------------------------------------------------------------
// THE CHINESE REGRESSION: this test goes RED on the byte-wise tokenizer.
// cn_clip treats each CJK character as ONE token; a UTF-8 byte loop
// splits it into three fragments and sends all of them to [UNK].
// ---------------------------------------------------------------------
TEST(EmbeddingHelper, chinese_is_one_token_per_character) {
    const auto path = write_chinese_vocab();
    vpsdk::TextEmbedder::Options options;
    options.vocab_file = path;
    options.context_length = 32;
    vpsdk::TextEmbedder embedder(options);
    std::string error;
    ASSERT_TRUE(embedder.load(error)) << error;

    // [PAD]0 [UNK]1 [CLS]2 [SEP]3 中4 文5 摄6 像7 头8 白9 色10 汽11 车12
    const std::string text = "中文摄像头拍了一辆白色汽车";
    // chars present in the fixture: 中 文 摄 像 头 白 色 汽 车;
    // 拍/了/一/辆 are missing -> [UNK], which is CORRECT for this fixture.
    std::vector<vpsdk::TensorInput> tensors;
    ASSERT_TRUE(embedder.text_tensors(text, tensors, error)) << error;
    const auto& ids = tensors[0].values;
    ASSERT_EQ(ids.size(), 32u);
    EXPECT_EQ(ids[0], 2);    // [CLS]
    EXPECT_EQ(ids[1], 4);    // 中  (NOT [UNK])
    EXPECT_EQ(ids[2], 5);    // 文  (NOT [UNK])
    EXPECT_EQ(ids[3], 6);    // 摄
    EXPECT_EQ(ids[4], 7);    // 像
    EXPECT_EQ(ids[5], 8);    // 头
    EXPECT_EQ(ids[6], 1);    // 拍 -> [UNK], correct for this fixture
    // the exact position of the remaining KNOWN characters depends on
    // how many consecutive unknown CJK runs are merged into one [UNK];
    // the contract is that every known character survives as its id.
    for (int id : {4, 5, 6, 7, 8, 9, 10, 11, 12}) {
        EXPECT_NE(std::find(ids.begin(), ids.end(), id), ids.end());
    }

    // every character known to the fixture must survive the tokenizer:
    // "中文摄像头" has no [UNK] at all.
    ASSERT_TRUE(embedder.text_tensors("中文摄像头", tensors, error)) << error;
    EXPECT_EQ(tensors[0].values[1], 4);
    EXPECT_EQ(tensors[0].values[2], 5);
    EXPECT_EQ(tensors[0].values[3], 6);
    EXPECT_EQ(tensors[0].values[4], 7);
    EXPECT_EQ(tensors[0].values[5], 8);
    EXPECT_EQ(tensors[0].values[6], 3);

    // mixed Chinese + ASCII: Chinese stays per-character, ASCII is
    // lowercased and WordPiece still splits on word boundaries.
    ASSERT_TRUE(embedder.text_tensors("白色 CAR", tensors, error)) << error;
    EXPECT_EQ(tensors[0].values[1], 9);
    EXPECT_EQ(tensors[0].values[2], 10);
    EXPECT_EQ(tensors[0].values[3], 1);  // "car" is missing -> [UNK]
    EXPECT_EQ(tensors[0].values[4], 3);

    // full-width Chinese punctuation is isolated, not merged into a word.
    ASSERT_TRUE(embedder.text_tensors("中文，摄像头", tensors, error)) << error;
    EXPECT_EQ(tensors[0].values[1], 4);
    EXPECT_EQ(tensors[0].values[2], 5);
    EXPECT_EQ(tensors[0].values[3], 1);  // ，not in the fixture -> [UNK]
    EXPECT_EQ(tensors[0].values[4], 6);
}
