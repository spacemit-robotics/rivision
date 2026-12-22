/*
* vpsdk_embedding.cpp
*
* the standalone WordPiece / text embedding module.  see vpsdk_embedding.h.
*/

#include "vpsdk/vpsdk_embedding.h"

#include <algorithm>
#include <cmath>
#include <cstdint>
#include <fstream>
#include <map>
#include <utility>

namespace vpsdk {

    const char* embedding_source_name(EmbeddingSource source) noexcept {
        switch (source) {
            case EmbeddingSource::ApiText: return "api_text";
            case EmbeddingSource::VlmText: return "vlm_text";
            case EmbeddingSource::ApiImage: return "api_image";
            case EmbeddingSource::TriggerSnapshot: return "trigger_snapshot";
            default: return "unknown";
        }
    }

    // the same rule as video_pipe's vp_clip_embedding::healthy(): a NaN
    // poisons comparisons, a zero vector is the answer of a failed run,
    // and a vector whose norm is not 1 was not normalised by the tower.
    bool EmbeddingRecord::healthy() const {
        if (!ok || vector.empty()) {
            return false;
        }
        double sum = 0.0;
        bool any = false;
        for (const float v : vector) {
            if (std::isnan(v) || std::isinf(v)) {
                return false;
            }
            sum += static_cast<double>(v) * v;
            if (v != 0.0f) {
                any = true;
            }
        }
        if (!any) {
            return false;
        }
        const double norm = std::sqrt(sum);
        return std::fabs(norm - 1.0) <= 1e-3;
    }

    double cosine_similarity(const std::vector<float>& a,
                             const std::vector<float>& b) {
        if (a.empty() || b.empty() || a.size() != b.size()) {
            return 0.0;
        }
        double dot = 0.0;
        double na = 0.0;
        double nb = 0.0;
        for (size_t i = 0; i < a.size(); i++) {
            const double x = a[i];
            const double y = b[i];
            if (!std::isfinite(x) || !std::isfinite(y)) {
                return 0.0;
            }
            dot += x * y;
            na += x * x;
            nb += y * y;
        }
        if (na <= 0.0 || nb <= 0.0) {
            return 0.0;
        }
        const double value = dot / std::sqrt(na * nb);
        return std::max(-1.0, std::min(1.0, value));
    }

    double best_chunk_match(const std::vector<EmbeddingRecord>& chunks,
                            const std::vector<float>& query) {
        double best = 0.0;
        for (const auto& chunk : chunks) {
            if (!chunk.healthy()) {
                continue;
            }
            best = std::max(best, cosine_similarity(chunk.vector, query));
        }
        return best;
    }

    EmbeddingRecord to_embedding_record(const OnDemandResult& result,
                                        EmbeddingSource source,
                                        const std::string& text,
                                        int chunk_index,
                                        const EmbeddingProvenance& override) {
        EmbeddingRecord record;
        record.model_id = result.model_id;
        record.source = source;
        record.text = text;
        record.chunk_index = chunk_index;
        record.normalized = result.normalized;
        record.ok = !result.failed;
        record.error = result.error;
        record.provenance.channel_index = result.channel;
        record.provenance.frame_index = result.frame_index;
        record.provenance.pts_us = result.pts_us;
        if (override.channel_index >= 0) {
            record.provenance.channel_index = override.channel_index;
        }
        if (override.frame_index >= 0) {
            record.provenance.frame_index = override.frame_index;
        }
        if (override.pts_us != 0) {
            record.provenance.pts_us = override.pts_us;
        }
        if (!override.event_id.empty()) {
            record.provenance.event_id = override.event_id;
        }
        if (result.failed) {
            return record;
        }
        // an embedding model has one main output, but a loader may report
        // several tensors: take the largest one, which is the 512 float
        // vector of a clip tower.
        for (const auto& tensor : result.outputs) {
            if (tensor.values.size() > record.vector.size()) {
                record.vector = tensor.values;
            }
        }
        if (record.vector.empty()) {
            record.ok = false;
            record.error = "the model produced no embedding vector";
            return record;
        }
        if (!record.normalized) {
            double sum = 0.0;
            bool finite = true;
            for (const float v : record.vector) {
                if (!std::isfinite(v)) {
                    finite = false;
                    break;
                }
                sum += static_cast<double>(v) * v;
            }
            if (!finite || sum <= 0.0) {
                record.ok = false;
                record.error = "the model produced a degenerate vector";
                return record;
            }
            const float norm = static_cast<float>(std::sqrt(sum));
            for (float& v : record.vector) {
                v /= norm;
            }
            record.normalized = true;
        }
        if (!record.healthy()) {
            record.ok = false;
            record.error = "the model produced a degenerate vector "
                           "(NaN, all zero or not normalised)";
        }
        return record;
    }

    class TextEmbedder::Impl {
    public:
        explicit Impl(const Options& options) : options(options) {}

        bool load(std::string& error) {
            if (ready) {
                return true;
            }
            std::string path = options.vocab_file;
            if (path.empty() || path[0] != '/') {
                path = options.model_dir.empty()
                    ? path : options.model_dir + "/" + path;
            }
            std::ifstream file(path);
            if (!file.good()) {
                error = "the vocabulary cannot be opened: " + path;
                return false;
            }
            std::string token;
            int64_t index = 0;
            while (std::getline(file, token)) {
                if (!token.empty() && token.back() == '\r') {
                    token.pop_back();
                }
                vocab[token] = index;
                if (token == "[CLS]") cls_id = index;
                if (token == "[SEP]") sep_id = index;
                if (token == "[UNK]") unk_id = index;
                if (token == "[PAD]") pad_id = index;
                index++;
            }
            if (cls_id < 0 || sep_id < 0 || unk_id < 0 || pad_id < 0) {
                error = "the vocabulary has no [CLS]/[SEP]/[UNK]/[PAD]: "
                        "it is not a bert/clip one: " + path;
                vocab.clear();
                return false;
            }
            if (options.context_length < 3) {
                error = "the context length must be at least 3";
                vocab.clear();
                return false;
            }
            ready = true;
            return true;
        }

        // -------------------------------------------------------------
        // BERT BasicTokenizer + WordPiece, over UNICODE CODE POINTS.
        //
        // NEVER iterate UTF-8 bytes here: a Chinese character is three
        // bytes (e.g. 中 = E4 B8 AD), and the old byte loop treated the
        // lead byte as punctuation, split the character into byte
        // fragments and sent every one of them to [UNK].  the product's
        // Go textemb/tokenizer.go already has the correct rule: split CJK
        // characters into individual tokens before WordPiece.
        // -------------------------------------------------------------
        static std::vector<std::string> utf8_chars(const std::string& text) {
            std::vector<std::string> chars;
            for (size_t i = 0; i < text.size();) {
                const unsigned char b = static_cast<unsigned char>(text[i]);
                size_t n = 1;
                if (b >= 0xF0) n = 4;
                else if (b >= 0xE0) n = 3;
                else if (b >= 0xC0) n = 2;
                n = std::min(n, text.size() - i);
                chars.push_back(text.substr(i, n));
                i += n;
            }
            return chars;
        }

        static bool is_cjk(const std::string& ch) {
            if (ch.empty()) return false;
            const unsigned char* p =
                reinterpret_cast<const unsigned char*>(ch.data());
            uint32_t c = 0;
            if (ch.size() == 1) c = p[0];
            else if (ch.size() == 2) c = ((p[0] & 0x1F) << 6) | (p[1] & 0x3F);
            else if (ch.size() == 3) c = ((p[0] & 0x0F) << 12) |
                                        ((p[1] & 0x3F) << 6) | (p[2] & 0x3F);
            else if (ch.size() == 4) c = ((p[0] & 0x07) << 18) |
                                        ((p[1] & 0x3F) << 12) |
                                        ((p[2] & 0x3F) << 6) | (p[3] & 0x3F);
            else return false;
            return (c >= 0x4E00 && c <= 0x9FFF) ||
                   (c >= 0x3400 && c <= 0x4DBF) ||
                   (c >= 0x20000 && c <= 0x2A6DF) ||
                   (c >= 0x2A700 && c <= 0x2B73F) ||
                   (c >= 0x2B740 && c <= 0x2B81F) ||
                   (c >= 0x2B820 && c <= 0x2CEAF) ||
                   (c >= 0xF900 && c <= 0xFAFF) ||
                   (c >= 0x2F800 && c <= 0x2FA1F);
        }

        static bool is_punctuation(const std::string& ch) {
            if (ch.size() == 1) {
                const unsigned char c = static_cast<unsigned char>(ch[0]);
                if ((c >= '!' && c <= '/') || (c >= ':' && c <= '@') ||
                    (c >= '[' && c <= '`') || (c >= '{' && c <= '~')) {
                    return true;
                }
            }
            // Unicode punctuation: CJK symbols U+3000..U+303F and
            // fullwidth forms U+FF01..U+FF65.  checked AFTER the CJK
            // split, so a CJK lead byte is never mistaken for punctuation.
            if (ch.size() == 3) {
                const unsigned char* p =
                    reinterpret_cast<const unsigned char*>(ch.data());
                if (p[0] == 0xE3 && p[1] >= 0x80 && p[1] <= 0x87) return true;
                if (p[0] == 0xEF && p[1] >= 0xBC && p[1] <= 0xBD) return true;
            }
            return false;
        }

        static bool is_space(const std::string& ch) {
            if (ch.size() == 1) {
                const unsigned char c = static_cast<unsigned char>(ch[0]);
                return c == ' ' || c == '\t' || c == '\n' || c == '\r';
            }
            // U+3000 IDEOGRAPHIC SPACE.
            return ch.size() == 3 &&
                   static_cast<unsigned char>(ch[0]) == 0xE3 &&
                   static_cast<unsigned char>(ch[1]) == 0x80 &&
                   static_cast<unsigned char>(ch[2]) == 0x80;
        }

        std::vector<int64_t> encode(const std::string& text) const {
            std::vector<int64_t> ids;
            ids.push_back(cls_id);

            // basic tokenisation: CJK characters are individual words,
            // punctuation is isolated, other characters form words.
            // ASCII is lowercased; multi-byte UTF-8 is left unchanged.
            std::vector<std::string> words;
            std::string current;
            const auto flush = [&words, &current]() {
                if (!current.empty()) {
                    words.push_back(current);
                    current.clear();
                }
            };
            for (const std::string& ch : utf8_chars(text)) {
                if (is_space(ch)) {
                    flush();
                }
                else if (is_punctuation(ch)) {
                    flush();
                    words.push_back(ch);
                }
                else if (is_cjk(ch)) {
                    flush();
                    words.push_back(ch);
                }
                else {
                    // ASCII uppercase only: a UTF-8 continuation byte is
                    // never in ['A','Z'] (all are >= 0x80).
                    if (ch.size() == 1 && ch[0] >= 'A' && ch[0] <= 'Z') {
                        current.push_back(static_cast<char>(ch[0] - 'A' + 'a'));
                    }
                    else {
                        current += ch;
                    }
                }
            }
            flush();

            // greedy longest-match WordPiece over CODE POINTS: a CJK
            // word is one character, so it matches its vocab id
            // directly; a longer Latin word may still use ## pieces.
            for (const std::string& word : words) {
                const std::vector<std::string> chars = utf8_chars(word);
                size_t start = 0;
                bool ok = true;
                std::vector<int64_t> pieces;
                while (start < chars.size()) {
                    size_t end = chars.size();
                    int64_t found = -1;
                    while (end > start) {
                        std::string piece;
                        for (size_t i = start; i < end; i++) piece += chars[i];
                        if (start > 0) piece = "##" + piece;
                        const auto it = vocab.find(piece);
                        if (it != vocab.end()) {
                            found = it->second;
                            break;
                        }
                        end--;
                    }
                    if (found < 0) {
                        ok = false;
                        break;
                    }
                    pieces.push_back(found);
                    start = end;
                }
                if (!ok) {
                    ids.push_back(unk_id);
                }
                else {
                    ids.insert(ids.end(), pieces.begin(), pieces.end());
                }
            }
            ids.push_back(sep_id);
            return ids;
        }

        std::pair<std::vector<int64_t>, std::vector<int64_t>> pad(
            const std::vector<int64_t>& ids) const {
            std::vector<int64_t> padded = ids;
            const size_t length = static_cast<size_t>(options.context_length);
            if (padded.size() > length) {
                padded.resize(length - 1);
                padded.push_back(sep_id);
            }
            std::vector<int64_t> mask(padded.size(), 1);
            while (padded.size() < length) {
                padded.push_back(pad_id);
                mask.push_back(0);
            }
            return {padded, mask};
        }

        std::vector<int64_t> chunk_ids(const std::string& text,
                                       size_t index) const {
            // the same rule as video_pipe's embed_text_chunks(): cut the
            // body between [CLS] and [SEP] into context_length - 2 ids.
            const std::vector<int64_t> raw = encode(text);
            const size_t body_size = static_cast<size_t>(options.context_length) - 2;
            const size_t body = raw.size() >= 2 ? raw.size() - 2 : 0;
            const size_t chunks = body == 0 ? 1 : (body + body_size - 1) / body_size;
            if (index >= chunks) {
                return std::vector<int64_t>();
            }
            const size_t begin = raw.size() >= 2 ? 1 : 0;
            const size_t from = begin + index * body_size;
            const size_t to = std::min(from + body_size, begin + body);
            std::vector<int64_t> ids(raw.begin() + static_cast<long>(from),
                                     raw.begin() + static_cast<long>(to));
            ids.insert(ids.begin(), cls_id);
            ids.push_back(sep_id);
            return ids;
        }

        bool chunk_tensors(const std::string& text, size_t index,
                           std::vector<TensorInput>& tensors,
                           std::string& error) const {
            tensors.clear();
            if (!ready) {
                error = "the vocabulary is not loaded";
                return false;
            }
            const std::vector<int64_t> ids = chunk_ids(text, index);
            if (ids.empty()) {
                error = "the chunk index is out of range";
                return false;
            }
            const auto padded = pad(ids);
            const auto& padded_ids = padded.first;
            const auto& mask = padded.second;

            TensorInput ids_input;
            ids_input.name = options.ids_name;
            ids_input.shape = {1, static_cast<int64_t>(padded_ids.size())};
            ids_input.type = TensorInput::ElementType::Int64;
            ids_input.values.assign(padded_ids.begin(), padded_ids.end());
            tensors.push_back(ids_input);

            TensorInput mask_input;
            mask_input.name = options.mask_name;
            mask_input.shape = {1, static_cast<int64_t>(mask.size())};
            mask_input.type = TensorInput::ElementType::Int64;
            mask_input.values.assign(mask.begin(), mask.end());
            tensors.push_back(mask_input);
            return true;
        }

        Options options;
        std::map<std::string, int64_t> vocab;
        int64_t cls_id = -1;
        int64_t sep_id = -1;
        int64_t unk_id = -1;
        int64_t pad_id = -1;
        bool ready = false;
    };

    TextEmbedder::TextEmbedder(const Options& options)
        : m_impl(new Impl(options)) {}

    TextEmbedder::~TextEmbedder() = default;

    bool TextEmbedder::load(std::string& error) {
        return m_impl->load(error);
    }

    size_t TextEmbedder::token_count(const std::string& text) const {
        if (!m_impl->ready) {
            return 0;
        }
        return m_impl->encode(text).size();
    }

    bool TextEmbedder::truncated(const std::string& text) const {
        return token_count(text) > static_cast<size_t>(m_impl->options.context_length);
    }

    size_t TextEmbedder::chunk_count(const std::string& text) const {
        const size_t tokens = token_count(text);
        if (tokens == 0) {
            return 0;
        }
        const size_t body = tokens >= 2 ? tokens - 2 : 0;
        const size_t size = static_cast<size_t>(m_impl->options.context_length) - 2;
        return body == 0 ? 1 : (body + size - 1) / size;
    }

    bool TextEmbedder::chunk_tensors(const std::string& text, size_t chunk_index,
                                     std::vector<TensorInput>& tensors,
                                     std::string& error) const {
        return m_impl->chunk_tensors(text, chunk_index, tensors, error);
    }

    bool TextEmbedder::text_tensors(const std::string& text,
                                    std::vector<TensorInput>& tensors,
                                    std::string& error) const {
        return m_impl->chunk_tensors(text, 0, tensors, error);
    }

} // namespace vpsdk
