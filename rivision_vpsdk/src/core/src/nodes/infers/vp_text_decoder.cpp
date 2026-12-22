#include "vp/nodes/infers/vp_text_decoder.h"

#include <atomic>
#include <cstring>
#include <mutex>
#include <vector>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

#include "llama.h"

namespace vp_nodes {

    // ------------------------------------------------------------------
    // the opaque implementation: it is the only place that sees llama.h.
    // ------------------------------------------------------------------
    struct vp_text_decoder::impl {
        vp_text_decoder_options options;

        llama_model* model = nullptr;
        llama_context* context = nullptr;
        const llama_vocab* vocab = nullptr;

        // the position of the next token in the kv cache: the prefill
        // leaves it after the prompt, and every generated token advances it.
        llama_pos n_past = 0;

        // THE PREFIX OF THE LAST RUN, and the position it ended at.
        //
        // the prompt of a deployment is CONSTANT (it is the chat template),
        // so the tokens before the picture are the same at every run: their
        // kv is kept, and only the picture and what follows it are dropped.
        // a different prompt is a miss, and the cache is cleared as before.
        std::vector<llama_token> prefix_tokens;
        llama_pos prefix_length = 0;

        std::mutex mutex;
        std::atomic<int64_t> runs {0};
        std::string last_error;

        ~impl() {
            if (context != nullptr) {
                llama_free(context);
            }
            if (model != nullptr) {
                llama_model_free(model);
            }
        }
    };

    vp_text_decoder::vp_text_decoder(const vp_text_decoder_options& options) :
        m_impl(new impl()) {
        m_impl->options = options;
    }

    vp_text_decoder::~vp_text_decoder() = default;

    bool vp_text_decoder::load() {
        std::lock_guard<std::mutex> guard(m_impl->mutex);
        if (m_impl->context != nullptr) {
            return true;
        }
        if (m_impl->options.model_path.empty()) {
            m_impl->last_error = "the path of the text model is empty";
            return false;
        }

        llama_backend_init();

        llama_model_params model_params = llama_model_default_params();
        // the text model runs on the CPU: the npu is for the vision
        // encoder and the detectors, and the decode is the long cpu work
        // that must not hold the cores.
        model_params.n_gpu_layers = 0;

        m_impl->model = llama_model_load_from_file(
            m_impl->options.model_path.c_str(), model_params);
        if (m_impl->model == nullptr) {
            m_impl->last_error = "the text model cannot be loaded: " +
                                 m_impl->options.model_path;
            return false;
        }
        m_impl->vocab = llama_model_get_vocab(m_impl->model);

        llama_context_params context_params = llama_context_default_params();
        context_params.n_ctx = static_cast<uint32_t>(m_impl->options.context_size);
        context_params.n_batch = static_cast<uint32_t>(m_impl->options.context_size);
        context_params.n_threads = m_impl->options.threads;
        context_params.n_threads_batch = m_impl->options.threads;
        // the embeddings are GIVEN by the vision encoder: the decoder must
        // not look them up itself.
        context_params.embeddings = false;

        m_impl->context = llama_init_from_model(m_impl->model, context_params);
        if (m_impl->context == nullptr) {
            m_impl->last_error = "the context of the text model cannot be created";
            return false;
        }
        VP_INFO(vp_utils::string_format(
            "[text-decoder] the decoder is loaded: %s (%d thread(s), the context %d)",
            m_impl->options.model_path.c_str(), m_impl->options.threads,
            m_impl->options.context_size));
        return true;
    }

    bool vp_text_decoder::ready() const {
        std::lock_guard<std::mutex> guard(m_impl->mutex);
        return m_impl->context != nullptr;
    }

    const std::string& vp_text_decoder::last_error() const {
        return m_impl->last_error;
    }

    int64_t vp_text_decoder::run_count() const {
        return m_impl->runs.load();
    }

    bool vp_text_decoder::decode(const cv::Mat& image_tokens, std::string& answer) {
        answer.clear();
        std::lock_guard<std::mutex> guard(m_impl->mutex);

        // ------------------------------------------------------------------
        // the checks that need NO model come FIRST.
        // ------------------------------------------------------------------
        //
        // they are the mistakes of the CONFIGURATION (a vision encoder that
        // does not belong to the text model, a prompt without the marker),
        // and the reason must name them even when the model is not loaded:
        // a message that says "the decoder is not loaded" for a hidden size
        // mismatch sends the operator to the wrong place.
        if (image_tokens.empty() || image_tokens.type() != CV_32F) {
            m_impl->last_error = "the image tokens are empty or not float";
            return false;
        }

        const int hidden = m_impl->options.hidden_size;
        const int64_t image_count = image_tokens.rows;
        if (hidden <= 0 || image_tokens.cols != hidden) {
            m_impl->last_error = vp_utils::string_format(
                "the vision encoder gives %d dim(s), the text model expects %d",
                image_tokens.cols, hidden);
            return false;
        }

        const std::string& prompt = m_impl->options.prompt;
        const size_t at = prompt.find(m_impl->options.image_marker);
        if (at == std::string::npos) {
            m_impl->last_error = "the prompt has no image marker";
            return false;
        }

        if (m_impl->context == nullptr || m_impl->vocab == nullptr) {
            m_impl->last_error = "the decoder is not loaded";
            return false;
        }

        // ------------------------------------------------------------------
        // 1. the prompt, split on the marker of the picture.
        // ------------------------------------------------------------------
        const std::string before = prompt.substr(0, at);
        const std::string after = prompt.substr(at + m_impl->options.image_marker.size());

        auto tokenize = [&](const std::string& text) {
            const int n = -llama_tokenize(m_impl->vocab, text.c_str(),
                                         static_cast<int32_t>(text.size()),
                                         nullptr, 0, true, true);
            std::vector<llama_token> tokens(static_cast<size_t>(n > 0 ? n : 0));
            if (n > 0) {
                llama_tokenize(m_impl->vocab, text.c_str(),
                               static_cast<int32_t>(text.size()),
                               tokens.data(), n, true, true);
            }
            return tokens;
        };
        const std::vector<llama_token> before_tokens = tokenize(before);
        const std::vector<llama_token> after_tokens = tokenize(after);

        const int64_t total = static_cast<int64_t>(before_tokens.size()) +
                              image_count +
                              static_cast<int64_t>(after_tokens.size());
        if (total >= m_impl->options.context_size) {
            m_impl->last_error = vp_utils::string_format(
                "the prompt is too long: %lld token(s) for a context of %d",
                (long long)total, m_impl->options.context_size);
            return false;
        }

        // ------------------------------------------------------------------
        // 2. the prefill, in SEGMENTS.
        // ------------------------------------------------------------------
        //
        // the image tokens have no ID: they are EMBEDDINGS, and a batch
        // holds ids OR embeddings, never both.  the three segments are
        // therefore decoded one after the other, with the positions
        // continuing: the kv cache carries the state, and the result is
        // the same as a single batch.
        //
        // the kv cache of the PREVIOUS run is dropped first: every run is a
        // new picture, and the tokens of the old one would be attended by
        // the new one.
        //
        // THE PREFIX IS KEPT when it is the same: the tokens before the
        // picture do not change between two runs of one deployment, and
        // re-decoding them is the wasted part of the prefill.  their kv is
        // valid, and only the positions from the picture on are removed.
        llama_memory_t memory = llama_get_memory(m_impl->context);
        const bool same_prefix = memory != nullptr &&
                                 m_impl->prefix_length > 0 &&
                                 m_impl->prefix_tokens == before_tokens;
        if (memory != nullptr) {
            if (same_prefix) {
                llama_memory_seq_rm(memory, 0, m_impl->prefix_length, -1);
            }
            else {
                llama_memory_clear(memory, true);
            }
        }
        llama_pos pos = same_prefix ? m_impl->prefix_length : 0;

        auto decode_tokens = [&](const std::vector<llama_token>& tokens, bool last) -> bool {
            if (tokens.empty()) {
                return true;
            }
            llama_batch batch = llama_batch_init(
                static_cast<int32_t>(tokens.size()), 0, 1);
            for (size_t i = 0; i < tokens.size(); i++) {
                batch.token[batch.n_tokens] = tokens[i];
                batch.pos[batch.n_tokens] = pos++;
                batch.n_seq_id[batch.n_tokens] = 1;
                batch.seq_id[batch.n_tokens][0] = 0;
                // only the last token of the last segment needs its
                // logits: the others are computed for nothing.
                batch.logits[batch.n_tokens] =
                    (last && i + 1 == tokens.size()) ? 1 : 0;
                batch.n_tokens++;
            }
            const bool ok = llama_decode(m_impl->context, batch) == 0;
            llama_batch_free(batch);
            return ok;
        };
        auto decode_embeddings = [&](const cv::Mat& tokens, bool last) -> bool {
            const int32_t n = static_cast<int32_t>(tokens.rows);
            llama_batch batch = llama_batch_init(n, hidden, 1);
            for (int32_t i = 0; i < n; i++) {
                batch.pos[batch.n_tokens] = pos++;
                batch.n_seq_id[batch.n_tokens] = 1;
                batch.seq_id[batch.n_tokens][0] = 0;
                batch.logits[batch.n_tokens] = (last && i + 1 == n) ? 1 : 0;
                batch.n_tokens++;
            }
            std::memcpy(batch.embd, tokens.ptr<float>(),
                        sizeof(float) * static_cast<size_t>(n) * hidden);
            const bool ok = llama_decode(m_impl->context, batch) == 0;
            llama_batch_free(batch);
            return ok;
        };

        // THE LAST SEGMENT THAT IS NOT EMPTY MUST CARRY THE LOGITS.
        //
        // the sampler reads the last logit of the context (-1), and a batch
        // that marks no logits leaves it NULL: llama_sampler_sample then
        // ABORTS on GGML_ASSERT(logits != nullptr).  the segment after the
        // picture is EMPTY when the prompt ends with the marker, and it is
        // the picture that is last then.
        const bool after_has_tokens = !after_tokens.empty();
        if (!((same_prefix || decode_tokens(before_tokens, false)) &&
              decode_embeddings(image_tokens, !after_has_tokens) &&
              decode_tokens(after_tokens, after_has_tokens))) {
            m_impl->last_error = "the prefill of the text model failed";
            return false;
        }
        m_impl->n_past = pos;
        // the prefix of THIS run is the one the next one may reuse.
        m_impl->prefix_tokens = before_tokens;
        m_impl->prefix_length = static_cast<llama_pos>(before_tokens.size());

        // ------------------------------------------------------------------
        // 3. the decode: one token at a time.
        // ------------------------------------------------------------------
        llama_sampler* sampler = llama_sampler_chain_init(
            llama_sampler_chain_default_params());
        llama_sampler_chain_add(sampler, llama_sampler_init_greedy());

        const int max_tokens = m_impl->options.max_new_tokens > 0
            ? m_impl->options.max_new_tokens : 64;
        for (int step = 0; step < max_tokens; step++) {
            const llama_token next = llama_sampler_sample(sampler, m_impl->context, -1);
            if (llama_vocab_is_eog(m_impl->vocab, next)) {
                break;
            }
            char piece[256];
            const int n = llama_token_to_piece(m_impl->vocab, next, piece,
                                              sizeof(piece), 0, true);
            if (n > 0) {
                answer.append(piece, static_cast<size_t>(n));
            }

            // the batch of ONE token, built EXPLICITLY: llama_batch_get_one()
            // returns a batch whose pos is a null pointer (the positions are
            // implicit), and the decoder of the board dereferences it.
            llama_batch batch = llama_batch_init(1, 0, 1);
            batch.token[0] = next;
            batch.pos[0] = m_impl->n_past++;
            batch.n_seq_id[0] = 1;
            batch.seq_id[0][0] = 0;
            batch.logits[0] = 1;
            batch.n_tokens = 1;
            const bool ok = llama_decode(m_impl->context, batch) == 0;
            llama_batch_free(batch);
            if (!ok) {
                m_impl->last_error = "the decode of the answer failed";
                llama_sampler_free(sampler);
                return false;
            }
        }
        llama_sampler_free(sampler);
        m_impl->runs.fetch_add(1);
        return !answer.empty();
    }
}
