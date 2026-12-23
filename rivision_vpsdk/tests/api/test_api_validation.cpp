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

#include <string>
#include <vector>

#include "vpsdk/vpsdk.h"

using vpsdk::CameraConfig;
using vpsdk::ModelConfig;
using vpsdk::Pipeline;
using vpsdk::PipelineConfig;

namespace {

// ---------------------------------------------------------------------------
// THE MODEL FILES OF THE TESTS.
// ---------------------------------------------------------------------------
//
// the tests run from the SOURCE root (see tests/api/CMakeLists.txt), and the
// paths are relative to it.
//
// WHY THEY ARE NAMED HERE AND NOT WRITTEN IN PLACE:
//
// `models/` mirrors the model zoo, and it was reorganised twice (the labels
// moved next to the model they belong to, and the trees were grouped under
// model_zoo/).  every test that spelled the path itself had to be found and
// fixed, and the ones that were missed FAILED ONLY ON A CLEAN BOARD -- the
// development board still had the old files in the old places, so the tests
// passed there and broke on a fresh one.
//
// one name per file, and the layout is changed in one place.
constexpr const char* kYolov8 = "models/model_zoo/vision/yolov8/yolov8n.q.onnx";
constexpr const char* kCocoLabels = "models/model_zoo/vision/yolov8/coco.names";

// a file that EXISTS and that is NOT a model: the tests use it to make a load
// fail at the session, and not at the check that the file is there.
constexpr const char* kNotAModel = kCocoLabels;

// a configuration that is VALID: it is the base of the tests that check
// one broken thing at a time.
PipelineConfig valid_config() {
    PipelineConfig config;

    ModelConfig model;
    model.id = "detector";
    model.model_path = kYolov8;
    model.labels_path = kCocoLabels;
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
// ---------------------------------------------------------------------------
// the OPTIONAL model: the policy of a model that cannot be loaded.
//
// the text decoder of a vlm is the one model that the sdk loads EAGERLY, and
// it is the one that fails for reasons that are not the configuration.  a vlm
// that only describes an alarm is an EXTRA: the pipeline must be able to run
// without it, and it must SAY so.
// ---------------------------------------------------------------------------
namespace {

// the configuration of a pipeline with an episodic vlm whose gguf is BROKEN.
//
// the model of the npu is the real yolov8n of the tests, and the text model is
// a file that exists and is not a gguf: llama.cpp refuses it, and the failure
// is the one a truncated download produces.
PipelineConfig config_with_a_broken_text_decoder() {
    PipelineConfig config = valid_config();

    ModelConfig vlm;
    vlm.id = "vlm";
    vlm.model_path = kYolov8;
    vlm.labels_path = kCocoLabels;
    vlm.input_width = 640;
    vlm.input_height = 640;
    vlm.batch_size = 1;
    vlm.on_demand = true;
    vlm.output_kind = vpsdk::OutputKind::Text;
    vlm.text_model_path = kNotAModel; // it exists, and it is not a gguf
    config.models.push_back(vlm);

    return config;
}

} // namespace

TEST(ApiOptionalModel, AFailFastModelThrowsAtTheBuildTime) {
    // the default: nothing changes for the application that does not know the
    // policy.  the error names the model and the file, and its code says that
    // the model is what failed (and not the configuration).
    auto config = config_with_a_broken_text_decoder();
    config.models[1].on_unavailable = vpsdk::OnUnavailable::FailFast;

    try {
        Pipeline pipeline(config);
        FAIL() << "the pipeline was built with a broken text decoder";
    }
    catch (const vpsdk::Error& error) {
        EXPECT_EQ(error.code(), vpsdk::ErrorCode::ModelLoadFailed);
        const std::string message = error.what();
        EXPECT_NE(message.find("vlm"), std::string::npos) << message;
    }
}

TEST(ApiOptionalModel, ASkippedModelIsLeftOutAndReported) {
    // the same broken file, and the application says that it may be left out:
    // the pipeline is built, and the model is named in skipped_models().
    auto config = config_with_a_broken_text_decoder();
    config.models[1].on_unavailable = vpsdk::OnUnavailable::Skip;

    Pipeline pipeline(config);
    const auto skipped = pipeline.skipped_models();
    ASSERT_EQ(skipped.size(), 1u);
    EXPECT_EQ(skipped[0].model_id, "vlm");
    EXPECT_EQ(skipped[0].code, vpsdk::ErrorCode::ModelLoadFailed);
    EXPECT_TRUE(skipped[0].text_decoder);
    EXPECT_FALSE(skipped[0].reason.empty());

    // the model is really gone: a run is REFUSED, and not silently queued on
    // a node that does not exist.
    EXPECT_FALSE(pipeline.run_on_demand_model("vlm"));
}

TEST(ApiOptionalModel, APipelineWithoutSkipsReportsNone) {
    Pipeline pipeline(valid_config());
    EXPECT_TRUE(pipeline.skipped_models().empty());
}

// ---------------------------------------------------------------------------
// the model that only fails when its SESSION is created.
//
// it is the defect that the pre-flight of start() exists for: the file is
// there, so the build accepts it, and the session of the npu is the thing
// that refuses it.  without the seal() at the start, the failure stayed
// invisible (the worker recorded it on its FIRST batch), and the pipeline ran
// with a camera that detected nothing, for ever.
// ---------------------------------------------------------------------------
TEST(ApiLifecycle, AModelThatOnlyFailsAtTheSessionRefusesTheStart) {
    auto config = valid_config();
    // it exists, and it is not an onnx: the build only checks that the file
    // is there, and the session is what parses it.
    config.models[0].model_path = kNotAModel;
    config.cameras[0].url = "";  // no decoder: the test needs no board

    Pipeline pipeline(config);
    // the build accepted it: the mistake is not in the configuration.
    EXPECT_THROW(pipeline.start(), vpsdk::Error);
    EXPECT_FALSE(pipeline.running());
}

TEST(ApiLifecycle, ABrokenModelCanBeSkippedAtTheStart) {
    auto config = valid_config();
    config.models[0].model_path = kNotAModel;
    config.models[0].on_unavailable = vpsdk::OnUnavailable::Skip;
    config.cameras[0].url = "";

    Pipeline pipeline(config);
    // it does not throw: the model is left out, and the pipeline runs.
    EXPECT_NO_THROW(pipeline.start());
    const auto skipped = pipeline.skipped_models();
    ASSERT_EQ(skipped.size(), 1u);
    EXPECT_EQ(skipped[0].model_id, "detector");
    EXPECT_EQ(skipped[0].code, vpsdk::ErrorCode::ModelLoadFailed);
    EXPECT_FALSE(skipped[0].text_decoder);
    pipeline.stop();
}

// ---------------------------------------------------------------------------
// the model that is NOT a detector.
//
// an episodic model (a vlm) has no detector of the frame path: it runs only
// when the application asks for it.  the check of start() walked the list of
// the DETECTORS, so a broken vlm was accepted at the start and failed on its
// first use, in the worker, with a warning in the log and nothing else -- the
// same silent failure the whole pre-flight exists to prevent.
//
// the check now reads the REGISTRY, which knows every model.
// ---------------------------------------------------------------------------
TEST(ApiLifecycle, AModelWithoutADetectorIsCheckedToo) {
    auto config = valid_config();
    // it is a SECOND model, episodic, and its file is not a model at all.
    ModelConfig vlm;
    vlm.id = "vlm";
    vlm.model_path = kNotAModel;
    vlm.input_width = 640;
    vlm.input_height = 640;
    vlm.on_demand = true;
    vlm.output_kind = vpsdk::OutputKind::Text;
    config.models.push_back(vlm);
    config.cameras[0].url = "";

    Pipeline pipeline(config);
    EXPECT_THROW(pipeline.start(), vpsdk::Error);
    EXPECT_FALSE(pipeline.running());
}
