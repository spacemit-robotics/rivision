// ---------------------------------------------------------------------
// the checks of the formats of the sdk.
//
// the text decoder of a vlm is checked here only for what is PURE LOGIC:
// the paths and the shapes that it REFUSES before it touches llama.cpp.
//
// the decode itself needs the gguf of the text model and the hundreds of
// megabytes it maps: it is not a unit test, and it is run by hand on the
// board (see the log of the integration).
// ---------------------------------------------------------------------
#include <gtest/gtest.h>

#include <opencv2/core.hpp>

#include "vp/nodes/infers/vp_text_decoder.h"

namespace {

    vp_nodes::vp_text_decoder_options make_options() {
        vp_nodes::vp_text_decoder_options options;
        options.model_path = "/nonexistent/the-text-model.gguf";
        options.hidden_size = 896;
        return options;
    }
}

// an EMPTY path is refused with a reason, and not with a crash of llama.
TEST(text_decoder, an_empty_path_is_refused) {
    vp_nodes::vp_text_decoder_options options = make_options();
    options.model_path.clear();
    vp_nodes::vp_text_decoder decoder(options);
    EXPECT_FALSE(decoder.load());
    EXPECT_FALSE(decoder.last_error().empty());
    EXPECT_FALSE(decoder.ready());
}

// a path that does not exist is refused with a reason.
TEST(text_decoder, a_missing_model_is_refused) {
    vp_nodes::vp_text_decoder decoder(make_options());
    EXPECT_FALSE(decoder.load());
    EXPECT_FALSE(decoder.ready());
    EXPECT_FALSE(decoder.last_error().empty());
    // the reason names the file: the operator must know WHICH model failed.
    EXPECT_NE(decoder.last_error().find("the-text-model.gguf"),
              std::string::npos);
}

// the decode of an empty picture is refused: it is not a crash.
TEST(text_decoder, an_empty_picture_is_refused) {
    vp_nodes::vp_text_decoder decoder(make_options());
    cv::Mat empty;
    std::string answer;
    EXPECT_FALSE(decoder.decode(empty, answer));
    EXPECT_TRUE(answer.empty());
    EXPECT_FALSE(decoder.last_error().empty());
}

// the width of the tokens must be the hidden size of the text model: a
// mismatch is the symptom of a vision encoder that does not belong to the
// text model, and it must be SAID (and not run into the depths of ggml).
TEST(text_decoder, a_wrong_hidden_size_is_refused) {
    vp_nodes::vp_text_decoder_options options = make_options();
    options.hidden_size = 896;
    vp_nodes::vp_text_decoder decoder(options);

    // [8, 1024]: 1024 is not 896.
    cv::Mat tokens(8, 1024, CV_32F, cv::Scalar(0.0f));
    std::string answer;
    EXPECT_FALSE(decoder.decode(tokens, answer));
    const std::string reason = decoder.last_error();
    EXPECT_NE(reason.find("1024"), std::string::npos) << reason;
    EXPECT_NE(reason.find("896"), std::string::npos) << reason;
}

// the prompt MUST hold the marker of the picture: without it there is no
// place to fuse the image tokens, and the decode must say so.
//
// the model is not loaded here, so the check of the prompt is reached only
// after the check of the load: the test documents the contract (the
// marker is required) and it is the reason a prompt without <image> is a
// configuration error.
TEST(text_decoder, the_default_prompt_holds_the_image_marker) {
    const vp_nodes::vp_text_decoder_options options = make_options();
    EXPECT_NE(options.prompt.find(options.image_marker), std::string::npos);
}
