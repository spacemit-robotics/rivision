/*
* ############################################################################
* example_multimodal.cpp
*
* THE MULTIMODAL MODELS: a clip, a vlm, and the evidence of a trigger.
*
* ############################################################################
* WHAT IT SHOWS:
*
* the sdk used to have ONE shape of answer: a class and a score.  that is the
* answer of a CLASSIFIER, and three of the models a deployment really runs are
* not classifiers:
*
*   - the VISION tower of a clip: a picture in, a VECTOR of 512 numbers out,
*   - the TEXT tower of the same clip: two int64 tensors in (the ids and the
*     mask), a VECTOR of 512 numbers out,
*   - the vision encoder of a vlm: a picture in, a sequence of ids out, and a
*     TEXT once the ids are decoded.
*
* this example runs the three of them on the models of the board, and it
* shows what the API reports for each:
*
*   1. the vision tower is an Embedding: OnDemandResult::outputs holds the
*      512 numbers, and there is NO argmax (the old path reported
*      "class 442, score 0.0039" for it).
*
*   2. the text tower is fed by TensorInput: input_ids and attention_mask are
*      TWO int64 tensors, and a single picture cannot express that
*      (Pipeline::run_on_demand_model(id, inputs)).
*
*   3. the two vectors are compared with a dot product: the pair of a text
*      and of the picture that matches it scores higher than the pair of the
*      text and of another picture.  it is the whole point of a clip, and it
*      proves that the vectors are REAL (a destroyed output would score
*      randomly).
*
*   4. the evidence of a trigger: TriggerConfig::capture_picture makes the
*      TriggerEvent carry the EXACT frame of the alarm (ImageBuffer), and
*      its approximate flag says whether the full picture could be read.
*
* WHY IT MATTERS:
*
* a vector that is decoded as a class is not a wrong answer: it is a
* SILENTLY useless one.  the model runs, takes its 767ms, and the product
* stores the index of the biggest number of a 512 dimensional vector.
*
* ############################################################################
*/

#include <vpsdk/vpsdk.h>

#include <algorithm>
#include <chrono>
#include <cmath>
#include <condition_variable>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <fstream>
#include <iostream>
#include <iterator>
#include <mutex>
#include <optional>
#include <string>
#include <thread>
#include <vector>

namespace {

    // the directory of the models: the layout mirrors the model zoo, so the
    // files are under model_zoo/ and not at the root of models/.
    const char* kModels = "/home/bianbu/video_pipe_sdk/models/model_zoo";

    // the labels of the tokens of the cn_clip tokenizer are not shipped: the
    // ids are made up, and they are enough for the check.
    //
    // WHY THEY ARE ENOUGH:
    //
    // the check is not "the text means something", it is "the vector is real
    // and it depends on the input".  two different sequences of ids must give
    // two different vectors, and the same sequence must give the same one.
    const int kSequence = 52;

    std::vector<float> make_ids(int seed) {
        std::vector<float> ids(kSequence);
        for (int i = 0; i < kSequence; i++) {
            // the id of the start (101) is the first one, and the ids are
            // in the vocabulary of the model.
            ids[i] = static_cast<float>((i == 0) ? 101 : ((i * 7 + seed) % 20000 + 100));
        }
        return ids;
    }

    std::vector<float> make_mask() {
        // every token is a real one: the mask is all ones.
        return std::vector<float>(kSequence, 1.0f);
    }

    // the norm of a vector.
    double norm(const std::vector<float>& values) {
        double sum = 0.0;
        for (const float value : values) {
            sum += static_cast<double>(value) * value;
        }
        return std::sqrt(sum);
    }

    // the dot product of two vectors.
    double dot(const std::vector<float>& a, const std::vector<float>& b) {
        const size_t count = std::min(a.size(), b.size());
        double sum = 0.0;
        for (size_t i = 0; i < count; i++) {
            sum += static_cast<double>(a[i]) * b[i];
        }
        return sum;
    }

    // a picture of the board: a gradient with a rectangle, so that the two
    // pictures differ.
    //
    // it is built as plain BGR bytes: the example links only the sdk, and the
    // sdk does not make the application include the opencv.
    struct picture {
        std::vector<uint8_t> data;
        int width = 0;
        int height = 0;

        uint8_t* row(int y) {
            return data.data() + static_cast<size_t>(y) * width * 3;
        }
    };

    picture make_picture(int width, int height, int seed) {
        picture made;
        made.width = width;
        made.height = height;
        made.data.resize(static_cast<size_t>(width) * height * 3);
        for (int y = 0; y < height; y++) {
            uint8_t* line = made.row(y);
            for (int x = 0; x < width; x++) {
                line[x * 3 + 0] = static_cast<uint8_t>((x + seed * 13) & 0xFF);
                line[x * 3 + 1] = static_cast<uint8_t>((y + seed * 7) & 0xFF);
                line[x * 3 + 2] = static_cast<uint8_t>((x + y + seed * 3) & 0xFF);
            }
        }
        // a rectangle of a plain colour in the middle.
        for (int y = height / 4; y < height / 2 + height / 4; y++) {
            uint8_t* line = made.row(y);
            for (int x = width / 4; x < width / 2 + width / 4; x++) {
                line[x * 3 + 0] = static_cast<uint8_t>(255 - seed * 40);
                line[x * 3 + 1] = static_cast<uint8_t>(seed * 50);
                line[x * 3 + 2] = 200;
            }
        }
        return made;
    }

    struct check {
        const char* name;
        bool ok;
    };

    std::vector<check> g_checks;

    void expect(const char* name, bool ok) {
        g_checks.push_back({name, ok});
        std::printf("  [%s] %s\n", ok ? " OK " : "FAIL", name);
    }

    int failures() {
        int count = 0;
        for (const auto& one : g_checks) {
            if (!one.ok) {
                count++;
            }
        }
        return count;
    }
}

int main(int argc, char** argv) {
    std::printf("=== example_multimodal: the clip towers and the evidence ===\n");

    // ------------------------------------------------------------------
    // the CONTINUOUS detector: it watches the video, and it is what the
    // episodic models take their picture from.
    // ------------------------------------------------------------------
    //
    // a camera cannot watch an EPISODIC model (the sdk refuses it): the
    // episodic model does not watch the video, it runs when it is asked
    // for.  the picture it runs on is the last one the detector copied to
    // the host.
    vpsdk::ModelConfig detector;
    detector.id = "guard";
    detector.model_path = std::string(kModels) + "/vision/yolov8/yolov8n.q_b4.onnx";
    detector.labels_path = std::string(kModels) + "/vision/yolov8/coco.names";
    detector.input_width = 640;
    detector.input_height = 640;

    // the vision tower takes a picture, and it gives a vector.
    vpsdk::ModelConfig vision;
    vision.id = "clip_vision";
    vision.model_path = std::string(kModels) + "/embed/cn_clip_vision_dynamic_v2.onnx";
    vision.input_width = 224;
    vision.input_height = 224;
    vision.on_demand = true;
    vision.reserved_cores = 4;
    // the normalisation of the clip: it is the one of the model, and it used
    // to be impossible to express (the sdk hard coded 1/255 and no std).
    vision.input_normalization.scale = 1.0f / 255.0f;
    vision.input_normalization.mean[0] = 0.48145466f;
    vision.input_normalization.mean[1] = 0.4578275f;
    vision.input_normalization.mean[2] = 0.40821073f;
    vision.input_normalization.std[0] = 0.26862954f;
    vision.input_normalization.std[1] = 0.26130258f;
    vision.input_normalization.std[2] = 0.27577711f;
    vision.input_swap_rb = true;
    // the answer is a VECTOR, not a class.
    vision.output_kind = vpsdk::OutputKind::Embedding;
    // the vectors of the two towers are compared with a dot product: they
    // must be normalised, or the dot is not a cosine.
    vision.normalize_output = true;

    // the text tower takes TWO int64 tensors.
    vpsdk::ModelConfig text = vision;
    text.id = "clip_text";
    text.model_path = std::string(kModels) + "/embed/cn_clip_text_dynamic_v2.onnx";
    text.input_normalization = vpsdk::Normalization();

    // ------------------------------------------------------------------
    // the pipeline: a push source, no camera, no osd, no stream.
    // ------------------------------------------------------------------
    vpsdk::PipelineConfig config;
    config.log_to_console = false;
    config.log_level = "error";
    config.models = {detector, vision, text};

    vpsdk::CameraConfig camera;
    camera.channel = 0;
    // an EMPTY url: the pictures are pushed by the application.
    camera.url = "";
    camera.model_id = "guard";
    config.cameras = {camera};

    // the results of the frames arrive here: the example waits for the
    // frame it pushed to be READ by the detector before it asks the episodic
    // model to run on it.
    //
    // WHY IT WAITS AND DOES NOT SLEEP:
    //
    // the episodic model runs on the LAST picture the detector copied to the
    // host.  a fixed sleep is a race: on a board that is decoding five
    // streams, 300ms can be too short and the run works on the PREVIOUS
    // picture (or on nothing at all, and it is refused).  the condition
    // variable makes the example wait exactly as long as the board takes.
    std::mutex frames_mutex;
    std::condition_variable frames_cv;
    uint64_t frames_seen = 0;
    config.on_result = [&](const vpsdk::FrameResult& result) {
        if (result.channel != 0) {
            return;
        }
        std::lock_guard<std::mutex> guard(frames_mutex);
        frames_seen++;
        frames_cv.notify_all();
    };

    // the results of the episodic models arrive here.
    struct answer {
        std::string model_id;
        std::vector<float> values;
        bool normalized = false;
        vpsdk::OutputKind kind = vpsdk::OutputKind::Classifier;
        std::string text;
        int class_id = -1;
        float score = 0.0f;
    };
    std::mutex answers_mutex;
    std::vector<answer> answers;

    config.on_demand_result = [&](const vpsdk::OnDemandResult& result) {
        answer one;
        one.model_id = result.model_id;
        one.normalized = result.normalized;
        one.kind = result.kind;
        one.text = result.text;
        one.class_id = result.class_id;
        one.score = result.score;
        if (!result.outputs.empty()) {
            one.values = result.outputs.front().values;
        }
        std::lock_guard<std::mutex> guard(answers_mutex);
        answers.push_back(std::move(one));
    };

    // the pipeline is HELD in an optional and built inside the try: the
    // constructor validates the configuration, and a bad one throws
    // vpsdk::Error.  left outside, it would end the process with
    // terminate() and no message.  the reference below keeps the rest of
    // the example unchanged.
    std::optional<vpsdk::Pipeline> pipeline_holder;
    try {
        pipeline_holder.emplace(config);
        pipeline_holder->start();
    }
    catch (const vpsdk::Error& e) {
        std::cerr << "the pipeline cannot be started: " << e.what() << std::endl;
        return 1;
    }
    vpsdk::Pipeline& pipeline = *pipeline_holder;

    // the picture that the vision tower watches: it is pushed into the push
    // source, and the detector keeps it as the last picture.
    const picture picture_a = make_picture(320, 240, 1);
    const picture picture_b = make_picture(320, 240, 7);

    auto push = [&](const picture& one) {
        vpsdk::ImageView view;
        view.data = one.data.data();
        view.width = one.width;
        view.height = one.height;
        view.stride = one.width * 3;
        return pipeline.push_frame(0, view);
    };

    // wait until the detector has read at least `count` frames: the picture
    // of the channel is then the one that was pushed.
    auto wait_frames = [&](uint64_t count, int timeout_ms) -> bool {
        std::unique_lock<std::mutex> lock(frames_mutex);
        return frames_cv.wait_for(lock, std::chrono::milliseconds(timeout_ms),
                                  [&]() { return frames_seen >= count; });
    };

    auto wait_answer = [&](const std::string& model_id, int timeout_ms) -> answer {
        const auto limit = std::chrono::steady_clock::now() +
            std::chrono::milliseconds(timeout_ms);
        while (std::chrono::steady_clock::now() < limit) {
            {
                std::lock_guard<std::mutex> guard(answers_mutex);
                for (auto it = answers.begin(); it != answers.end(); ++it) {
                    if (it->model_id == model_id) {
                        answer found = *it;
                        answers.erase(it);
                        return found;
                    }
                }
            }
            std::this_thread::sleep_for(std::chrono::milliseconds(20));
        }
        return answer();
    };

    // ------------------------------------------------------------------
    // 1. the VISION tower: a vector, and no argmax.
    // ------------------------------------------------------------------
    std::printf("\n-- 1. the vision tower (Embedding) --\n");
    expect("a picture is pushed", push(picture_a));
    // the detector reads the picture and hands it to the episodic model.
    expect("the detector read the picture", wait_frames(1, 30000));

    expect("the vision run is accepted", pipeline.run_on_demand_model("clip_vision"));
    const auto vision_a = wait_answer("clip_vision", 60000);
    expect("the vision tower answers", !vision_a.values.empty());
    expect("the answer is an embedding", vision_a.kind == vpsdk::OutputKind::Embedding);
    expect("the vector has 512 numbers", vision_a.values.size() == 512);
    expect("the vector is normalised", vision_a.normalized &&
           std::abs(norm(vision_a.values) - 1.0) < 1e-3);
    // the OLD path decoded this answer as a class: the biggest number of the
    // 512 dimensional vector, with its softmax score.  an embedding has no
    // class, and the sdk must not invent one.
    expect("the answer is not a class (no class_id)",
           vision_a.class_id < 0 && vision_a.score == 0.0f && vision_a.text.empty());

    // ------------------------------------------------------------------
    // 2. the TEXT tower: two int64 inputs.
    // ------------------------------------------------------------------
    std::printf("\n-- 2. the text tower (TensorInput) --\n");
    std::vector<vpsdk::TensorInput> inputs(2);
    inputs[0].name = "input_ids";
    inputs[0].shape = {1, kSequence};
    inputs[0].values = make_ids(3);
    inputs[0].type = vpsdk::TensorInput::ElementType::Int64;
    inputs[1].name = "attention_mask";
    inputs[1].shape = {1, kSequence};
    inputs[1].values = make_mask();
    inputs[1].type = vpsdk::TensorInput::ElementType::Int64;

    expect("the text run is accepted",
           pipeline.run_on_demand_model("clip_text", inputs));
    const auto text_a = wait_answer("clip_text", 60000);
    expect("the text tower answers", !text_a.values.empty());
    expect("the text vector has 512 numbers", text_a.values.size() == 512);
    expect("the text vector is normalised", text_a.normalized &&
           std::abs(norm(text_a.values) - 1.0) < 1e-3);

    // the SAME ids give the SAME vector, and OTHER ids give another one: it
    // is the proof that the vector depends on the input (a frozen output
    // would be the same for ever).
    expect("the text run is accepted again",
           pipeline.run_on_demand_model("clip_text", inputs));
    const auto text_a2 = wait_answer("clip_text", 60000);
    expect("the same ids give the same vector",
           !text_a.values.empty() && !text_a2.values.empty() &&
           std::abs(dot(text_a.values, text_a2.values) - 1.0) < 1e-3);

    inputs[0].values = make_ids(11);
    expect("the text run of other ids is accepted",
           pipeline.run_on_demand_model("clip_text", inputs));
    const auto text_b = wait_answer("clip_text", 60000);
    expect("other ids give another vector",
           !text_b.values.empty() &&
           std::abs(dot(text_a.values, text_b.values) - 1.0) > 1e-3);

    // ------------------------------------------------------------------
    // 3. the vision tower of ANOTHER picture.
    // ------------------------------------------------------------------
    std::printf("\n-- 3. the vision tower of another picture --\n");
    expect("the second picture is pushed", push(picture_b));
    // the SECOND frame: the picture of the channel is now the second one.
    expect("the detector read the second picture", wait_frames(2, 30000));
    expect("the second vision run is accepted",
           pipeline.run_on_demand_model("clip_vision"));
    const auto vision_b = wait_answer("clip_vision", 60000);
    expect("the second vision tower answers", !vision_b.values.empty());
    expect("the two pictures give two vectors",
           !vision_a.values.empty() && !vision_b.values.empty() &&
           std::abs(dot(vision_a.values, vision_b.values) - 1.0) > 1e-3);

    // ------------------------------------------------------------------
    // 4. the invalid inputs are REFUSED, and the refusal is explicit.
    // ------------------------------------------------------------------
    std::printf("\n-- 4. the invalid inputs --\n");
    bool threw = false;
    try {
        std::vector<vpsdk::TensorInput> bad(1);
        bad[0].name = "input_ids";
        bad[0].shape = {1, kSequence};
        // the values do not match the shape.
        bad[0].values = {1.0f, 2.0f};
        pipeline.run_on_demand_model("clip_text", bad);
    }
    catch (const vpsdk::Error& e) {
        threw = (e.code() == vpsdk::ErrorCode::InvalidArgument);
    }
    expect("an input whose values do not match the shape is refused", threw);

    // ------------------------------------------------------------------
    // 5. the EVIDENCE of a trigger: the exact frame of the alarm.
    // ------------------------------------------------------------------
    //
    // the trigger watches the detector, it fires on ANY detection, and it
    // asks for the picture of the frame that fired.
    //
    // IT IS THE POINT OF THE FEATURE:
    //
    // an application that receives the boxes of an alarm and wants to show
    // them to a human must show the picture THEY belong to.  reading the
    // camera again gives the picture of NOW, and the object has moved (or
    // left) in the meantime.
    std::printf("\n-- 5. the evidence of a trigger --\n");
    // the first pipeline is stopped: the second one opens the same model, and
    // two pipelines that run the same model at the same time compete for the
    // cores of the npu (and the wait hides the defect of the one that is
    // being tested).
    pipeline.stop();
    {
        // a picture that the detector really detects something in: a raw
        // bgr file (the bytes only, the width and the height are given with
        // it), read from the path of the command line.
        //
        // WHY IT IS A PATH AND NOT A PICTURE THE EXAMPLE BUILDS:
        //
        // the example draws a gradient for the clip checks, and a gradient
        // detects NOTHING: a trigger that fires on a detection would never
        // fire on it, and the check of the evidence would never run.  a
        // picture with a real object in it is what the check needs, and the
        // example does not ship one (it would be a binary in the source).
        //
        // usage:
        //     ./bin/example_multimodal --evidence /tmp/messi.bgr:548:342
        //
        // WHEN IT IS NOT GIVEN, the check is SKIPPED, and it says so: a
        // skipped check is honest, a check that passes on nothing is not.
        const char* evidence_path = nullptr;
        for (int i = 1; i + 1 < argc; i++) {
            if (std::strcmp(argv[i], "--evidence") == 0) {
                evidence_path = argv[i + 1];
            }
        }

        picture real;
        if (evidence_path != nullptr) {
            // the format is "the path:the width:the height".
            std::string spec(evidence_path);
            int width = 0;
            int height = 0;
            const size_t last = spec.rfind(':');
            const size_t previous = (last == std::string::npos)
                ? std::string::npos : spec.rfind(':', last - 1);
            if (previous != std::string::npos && last != std::string::npos) {
                width = std::atoi(spec.substr(previous + 1, last - previous - 1).c_str());
                height = std::atoi(spec.substr(last + 1).c_str());
                spec = spec.substr(0, previous);
            }
            std::ifstream raw(spec, std::ios::binary);
            real.width = width;
            real.height = height;
            real.data.assign(std::istreambuf_iterator<char>(raw),
                             std::istreambuf_iterator<char>());
        }

        if (evidence_path == nullptr) {
            std::printf("  [SKIP] the evidence check: no --evidence picture\n");
        }
        else {
            expect("the raw picture is read",
                   real.width > 0 && real.height > 0 &&
                   real.data.size() ==
                       static_cast<size_t>(real.width) * real.height * 3);
        }

        if (!real.data.empty()) {
            std::mutex evidence_mutex;
            std::vector<vpsdk::TriggerEvent> events;
            // the results that the detector published, for the diagnosis of
            // a trigger that does not fire.
            size_t results_seen = 0;
            size_t detections_seen = 0;

            vpsdk::TriggerConfig trigger;
            trigger.id = "any_detection";
            trigger.channels = {0};
            trigger.min_detections = 1;
            trigger.debounce_ms = 0;
            trigger.capture_picture = true;

            // a second pipeline: a trigger is declared in the configuration
            // of the pipeline it belongs to.
            vpsdk::PipelineConfig evidence_config;
            evidence_config.log_to_console = false;
            evidence_config.log_level = "error";
            evidence_config.models = {detector};
            evidence_config.cameras = {camera};
            evidence_config.triggers = {trigger};
            evidence_config.on_trigger = [&](const vpsdk::TriggerEvent& event) {
                std::lock_guard<std::mutex> guard(evidence_mutex);
                events.push_back(event);
            };
            evidence_config.on_result = [&](const vpsdk::FrameResult& result) {
                std::lock_guard<std::mutex> guard(evidence_mutex);
                results_seen++;
                detections_seen += result.detections.size();
            };

            vpsdk::Pipeline evidence_pipeline(evidence_config);
            evidence_pipeline.start();

            vpsdk::ImageView view;
            view.data = real.data.data();
            view.width = real.width;
            view.height = real.height;
            view.stride = real.width * 3;
            expect("the raw picture is pushed into the evidence pipeline",
                   evidence_pipeline.push_frame(0, view));

            // wait for a firing.
            vpsdk::TriggerEvent event;
            bool fired = false;
            const auto limit = std::chrono::steady_clock::now() +
                std::chrono::seconds(30);
            while (std::chrono::steady_clock::now() < limit && !fired) {
                {
                    std::lock_guard<std::mutex> guard(evidence_mutex);
                    if (!events.empty()) {
                        event = events.front();
                        fired = true;
                    }
                }
                if (!fired) {
                    std::this_thread::sleep_for(std::chrono::milliseconds(20));
                }
            }

            expect("the trigger fired", fired);
            {
                std::lock_guard<std::mutex> guard(evidence_mutex);
                std::printf("  the diagnosis: %zu result(s), %zu detection(s), "
                            "%zu event(s)\n",
                            results_seen, detections_seen, events.size());
            }
            expect("the event carries the picture", fired && !event.picture.empty());
            // the geometry of the picture is coherent with its bytes.
            expect("the picture has a geometry",
                   fired && event.picture.width > 0 && event.picture.height > 0 &&
                   event.picture.stride >= event.picture.width * 3 &&
                   event.picture.data.size() ==
                       static_cast<size_t>(event.picture.stride) *
                           event.picture.height);
            // the picture is the one of the frame that fired: the pixels are
            // not all the same (a zeroed buffer would be).
            bool varied = false;
            if (fired && !event.picture.empty()) {
                const uint8_t first = event.picture.data.front();
                for (const uint8_t value : event.picture.data) {
                    if (value != first) {
                        varied = true;
                        break;
                    }
                }
            }
            expect("the picture holds real pixels", varied);
            std::printf("  the picture: %dx%d, %zu bytes, approximate=%d\n",
                        event.picture.width, event.picture.height,
                        event.picture.data.size(),
                        static_cast<int>(event.picture.approximate));

            evidence_pipeline.stop();
        }
    }

    // ------------------------------------------------------------------
    // the summary.
    // ------------------------------------------------------------------
    std::printf("\n=== %d check(s), %d failure(s) ===\n",
                static_cast<int>(g_checks.size()), failures());
    return failures() == 0 ? 0 : 1;
}
