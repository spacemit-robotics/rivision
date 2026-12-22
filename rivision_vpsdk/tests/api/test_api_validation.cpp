// ---------------------------------------------------------------------------
// test_api_validation.cpp -- the unit tests of the CONTRACT of the public
// api of the sdk.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// the public api of the sdk makes PROMISES to the application:
//
//   - a broken configuration is REFUSED at the build of the pipeline, and
//     not at the first frame (an application that discovers the mistake
//     in production has lost its camera),
//   - a pipeline that was stopped CANNOT be started again (a silent
//     pipeline is worse than a refused one),
//   - the error is a vpsdk::Error, and its message says what is wrong.
//
// the tests below assert these promises.  they use NO hardware and NO
// network: a pipeline that is only BUILT does not touch the board.
//
// the validation of the configuration is the SAME code that the
// application runs, and this file asserts it: the tests cannot be
// skipped, and they need no hardware and no network.
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include <cstdio>
#include <string>
#include <vector>

#include "vpsdk/vpsdk.h"

using vpsdk::CameraConfig;
using vpsdk::ModelConfig;
using vpsdk::Pipeline;
using vpsdk::PipelineConfig;

namespace {

// a configuration that is VALID: it is the base of the tests that check
// one broken thing at a time.
//
// the model PATH must name a file that EXISTS: the pipeline refuses a model
// file that is missing (the deployment would otherwise run a detector that
// detects nothing, silently).  the tests write an EMPTY file: the pipeline
// is only BUILT here, and the onnxruntime never reads it.
std::string a_model_file_that_exists() {
    static const std::string path = []() {
        const std::string dir = testing::TempDir();
        const std::string file = dir + "/vpsdk_test_model.onnx";
        std::FILE* out = std::fopen(file.c_str(), "wb");
        if (out != nullptr) {
            std::fputs("not a real model: the pipeline is only built", out);
            std::fclose(out);
        }
        return file;
    }();
    return path;
}

PipelineConfig valid_config() {
    PipelineConfig config;

    ModelConfig model;
    model.id = "detector";
    model.model_path = a_model_file_that_exists();
    model.labels_path = "models/model_zoo/vision/yolov8/coco.names";
    model.input_width = 640;
    model.input_height = 640;
    config.models.push_back(model);

    CameraConfig camera;
    camera.channel = 0;
    camera.url = "rtsp://127.0.0.1:8554/cam1";
    camera.model_id = "detector";
    config.cameras.push_back(camera);

    return config;
}

} // namespace

// ---------------------------------------------------------------------------
// the validation of the configuration.
// ---------------------------------------------------------------------------

TEST(ApiValidation, AValidConfigurationIsAccepted) {
    // the pipeline is only BUILT: nothing is started, and the board is
    // not touched.
    EXPECT_NO_THROW(Pipeline pipeline(valid_config()));
}

TEST(ApiValidation, ACameraThatWatchesAnUnknownModelIsRefused) {
    auto config = valid_config();
    config.cameras[0].model_id = "a model that does not exist";

    bool thrown = false;
    try {
        Pipeline pipeline(config);
    }
    catch (const vpsdk::Error& error) {
        thrown = true;
        // the message must say WHAT is wrong: a message that says only
        // "invalid configuration" is useless for the application.
        EXPECT_NE(std::string(error.what()).find("a model that does not exist"),
                  std::string::npos);
    }
    EXPECT_TRUE(thrown);
}

TEST(ApiValidation, AModelWithoutAPathIsRefused) {
    auto config = valid_config();
    config.models[0].model_path = "";

    EXPECT_THROW(Pipeline pipeline(config), vpsdk::Error);
}

TEST(ApiValidation, AModelWithoutAnIdIsRefused) {
    auto config = valid_config();
    config.models[0].id = "";

    EXPECT_THROW(Pipeline pipeline(config), vpsdk::Error);
}

TEST(ApiValidation, TwoModelsWithTheSameIdAreRefused) {
    auto config = valid_config();

    ModelConfig duplicate = config.models[0];
    config.models.push_back(duplicate);

    EXPECT_THROW(Pipeline pipeline(config), vpsdk::Error);
}

TEST(ApiValidation, TwoCamerasWithTheSameChannelAreRefused) {
    auto config = valid_config();

    CameraConfig duplicate = config.cameras[0];
    config.cameras.push_back(duplicate);

    EXPECT_THROW(Pipeline pipeline(config), vpsdk::Error);
}

TEST(ApiValidation, ACameraWithoutAModelIsRefused) {
    auto config = valid_config();
    config.cameras[0].model_id = "";

    EXPECT_THROW(Pipeline pipeline(config), vpsdk::Error);
}

TEST(ApiValidation, ACameraWithAModelThatDoesNotExistIsRefused) {
    auto config = valid_config();
    config.cameras[0].model_ids = {"a model that does not exist"};

    EXPECT_THROW(Pipeline pipeline(config), vpsdk::Error);
}

TEST(ApiValidation, AModelFileThatDoesNotExistIsRefused) {
    // the path is well formed, the id is right, and the file is not
    // there: it is the mistake of a deployment (a model that was not
    // copied, a relative path from the wrong directory).  The pipeline
    // must refuse it at the BUILD, and the message must name the file.
    auto config = valid_config();
    config.models[0].model_path = "/nonexistent/dir/yolov8n.q_b4.onnx";

    bool thrown = false;
    try {
        Pipeline pipeline(config);
    }
    catch (const vpsdk::Error& error) {
        thrown = true;
        EXPECT_NE(std::string(error.what()).find("yolov8n.q_b4.onnx"),
                  std::string::npos);
    }
    EXPECT_TRUE(thrown);
}

// ---------------------------------------------------------------------------
// the life cycle of the pipeline.
// ---------------------------------------------------------------------------

TEST(ApiLifecycle, ABuiltPipelineIsNotRunning) {
    Pipeline pipeline(valid_config());
    EXPECT_FALSE(pipeline.running());
}

TEST(ApiLifecycle, AStoppedPipelineCannotBeStartedAgain) {
    // THE PROMISE OF THE API: a pipeline that was stopped CANNOT be
    // started again, and the refusal is an EXCEPTION.
    //
    // it was measured on the board: without this check, the second start
    // returned normally, the pipeline reported that it was running, and it
    // published NOTHING at all, for ever.  a silent pipeline is worse
    // than a refused one.
    Pipeline pipeline(valid_config());

    pipeline.stop();
    EXPECT_FALSE(pipeline.running());

    EXPECT_THROW(pipeline.start(), vpsdk::Error);
    EXPECT_FALSE(pipeline.running());
}

TEST(ApiLifecycle, TheStopIsIdempotent) {
    Pipeline pipeline(valid_config());

    // the second stop is harmless: the pipeline is still not running.
    pipeline.stop();
    pipeline.stop();
    EXPECT_FALSE(pipeline.running());
}

// ---------------------------------------------------------------------------
// the status of the cameras.
// ---------------------------------------------------------------------------

TEST(ApiStatus, TheStatusOfAnUnknownChannelIsRefused) {
    Pipeline pipeline(valid_config());

    // the application must know that it asked for a channel that does
    // not exist: the exception says it, and it is not a silent zero.
    EXPECT_THROW(pipeline.camera_status(42), vpsdk::Error);
}

TEST(ApiStatus, TheStatusOfAKnownChannelIsReadable) {
    Pipeline pipeline(valid_config());

    const auto status = pipeline.camera_status(0);
    EXPECT_EQ(status.channel, 0);
    // a pipeline that was never started has published nothing.
    EXPECT_EQ(status.decoded_frames, 0u);
}

TEST(ApiStatus, TheStatusesOfTheCamerasAreReadable) {
    Pipeline pipeline(valid_config());

    const auto statuses = pipeline.camera_statuses();
    ASSERT_EQ(statuses.size(), 1u);
    EXPECT_EQ(statuses[0].channel, 0);
}

TEST(ApiStats, TheStatsOfAPipelineThatNeverRanAreReadable) {
    Pipeline pipeline(valid_config());

    const auto stats = pipeline.stats();
    // the counters start at zero: a garbage value here would poison
    // every dashboard that reads them.
    EXPECT_EQ(stats.camera_count, 1);
    EXPECT_EQ(stats.model_count, 1);
    EXPECT_EQ(stats.inferences, 0u);
    EXPECT_EQ(stats.tracked_objects, 0u);
}

// ---------------------------------------------------------------------------
// THE TAXONOMY OF THE ERRORS (the task 4.1).
// ---------------------------------------------------------------------------
//
// WHY THESE TESTS MATTER:
//
// the MESSAGE of an error is for the human, and the CODE is for the
// program.  an application that must decide what to do with a failure
// (retry, change the configuration, give up) has no other choice than to
// compare the text of the message, and that is fragile: the message is a
// text that a refactoring or a fix of the grammar breaks silently.
//
// the code IS the contract, and it is the one that the tests below
// assert.
// ---------------------------------------------------------------------------

TEST(ApiError, ABrokenConfigurationHasTheCodeInvalidConfiguration) {
    auto config = valid_config();
    config.models[0].model_path = "";

    try {
        Pipeline pipeline(config);
        FAIL() << "the broken configuration was accepted";
    }
    catch (const vpsdk::Error& error) {
        EXPECT_EQ(error.code(), vpsdk::ErrorCode::InvalidConfiguration);
        // the name is a contract too: it appears in the logs.
        EXPECT_STREQ(error.code_name(), "InvalidConfiguration");
    }
}

TEST(ApiError, AnUnknownChannelHasTheCodeInvalidArgument) {
    Pipeline pipeline(valid_config());

    try {
        pipeline.camera_status(42);
        FAIL() << "the unknown channel was accepted";
    }
    catch (const vpsdk::Error& error) {
        EXPECT_EQ(error.code(), vpsdk::ErrorCode::InvalidArgument);
    }
}

TEST(ApiError, AStoppedPipelineThatIsStartedAgainHasTheCodeInvalidState) {
    Pipeline pipeline(valid_config());
    pipeline.stop();

    try {
        pipeline.start();
        FAIL() << "the stopped pipeline was started again";
    }
    catch (const vpsdk::Error& error) {
        EXPECT_EQ(error.code(), vpsdk::ErrorCode::InvalidState);
    }
}

TEST(ApiError, EveryCodeHasAName) {
    // the name is used by the logs of the deployments: a code without a
    // name is a code that cannot be reported.
    EXPECT_STREQ(vpsdk::error_code_name(vpsdk::ErrorCode::Unknown),
                 "Unknown");
    EXPECT_STREQ(vpsdk::error_code_name(vpsdk::ErrorCode::InvalidConfiguration),
                 "InvalidConfiguration");
    EXPECT_STREQ(vpsdk::error_code_name(vpsdk::ErrorCode::HardwareUnavailable),
                 "HardwareUnavailable");
    EXPECT_STREQ(vpsdk::error_code_name(vpsdk::ErrorCode::ModelLoadFailed),
                 "ModelLoadFailed");
    EXPECT_STREQ(vpsdk::error_code_name(vpsdk::ErrorCode::InvalidState),
                 "InvalidState");
    EXPECT_STREQ(vpsdk::error_code_name(vpsdk::ErrorCode::InvalidArgument),
                 "InvalidArgument");
    EXPECT_STREQ(vpsdk::error_code_name(vpsdk::ErrorCode::ResourceExhausted),
                 "ResourceExhausted");
    EXPECT_STREQ(vpsdk::error_code_name(vpsdk::ErrorCode::Timeout), "Timeout");
    EXPECT_STREQ(vpsdk::error_code_name(vpsdk::ErrorCode::NotRunning),
                 "NotRunning");
}

TEST(ApiError, TheDefaultErrorHasTheCodeUnknown) {
    // an error that is built without a code is an UNCLASSIFIED error: the
    // application that does not know the taxonomy sees the same thing as
    // before.
    const vpsdk::Error error("something went wrong");
    EXPECT_EQ(error.code(), vpsdk::ErrorCode::Unknown);
    EXPECT_STREQ(error.code_name(), "Unknown");
    EXPECT_STREQ(error.what(), "something went wrong");
}

TEST(ApiError, TheErrorIsStillAnExceptionOfTheStandardLibrary) {
    // the taxonomy is ADDITIVE: an application that catches
    // std::runtime_error still works.
    try {
        throw vpsdk::Error("the message", vpsdk::ErrorCode::Timeout);
    }
    catch (const std::runtime_error& error) {
        EXPECT_STREQ(error.what(), "the message");
    }
}
