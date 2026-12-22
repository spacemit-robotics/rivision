/*
* ############################################################################
* example_trigger.cpp
*
* REACTING to the EVENTS instead of to the STREAM.
*
* ############################################################################
* WHAT IT SHOWS:
*
* the callback of the results (on_result) delivers EVERY result, and the
* application must then decide what matters to it.  a trigger moves that
* decision INTO the sdk: the application declares WHAT it waits for ("a
* person on the camera 2, with a score above 0.6"), and the sdk delivers
* only the results that match.
*
* IT IS THE RIGHT TOOL FOR:
*
*   - an alarm: "a person enters the zone of the camera 3",
*   - a recording: "a car passes, save the 10 seconds around it",
*   - a second stage: "when a truck is detected, run the plate model",
*   - a rate limit of the ALERTS: "at most one alarm per camera per
*     minute".
*
* THE FOUR KNOBS OF A TRIGGER:
*
*   1. channels
*
*      the cameras it watches.  an EMPTY list means "every camera": it is
*      the "watch every channel" mode.
*
*   2. label
*
*      the class it waits for ("person").  it is empty when the trigger does
*      not care about the class.
*
*   3. min_score and min_detections
*
*      the quality of the event.  min_detections > 1 means the event is a
*      GROUP: three people in the same frame.
*
*   4. debounce_ms
*
*      the minimum number of milliseconds between two firings of the SAME
*      trigger.
*
*      WHY IT EXISTS: a condition that stays true (a person that stands in
*      front of the camera) would fire on every frame.  the debounce is what
*      makes the trigger an EVENT and not a state.
*
* THE EXAMPLE:
*
* it runs four cameras that share one model, and it declares FOUR triggers:
*
*   - "intrusion": a person on the camera 0, with a score above 0.5, and at
*     most one alarm every two seconds,
*   - "any-person": a person on ANY camera, at most one alarm every second
*     (it is the trigger that shows the "watch every channel" mode),
*   - "group": two detections or more in the same result, whatever they
*     are,
*   - "anything": a detection of any class at all, on the camera 3.
*
* the report of the pipeline shows the number of the firings of each
* trigger, and it is the way to check that the debounce works.
*
* usage:
*     ./bin/example_trigger --urls rtsp://a rtsp://b rtsp://c rtsp://d \
*                           --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
*                           --labels ./models/model_zoo/vision/yolov8/coco.names \
*                           --seconds 30
* ############################################################################
*/

#include <atomic>
#include <chrono>
#include <cstring>
#include <optional>
#include <iostream>
#include <map>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include "vpsdk/vpsdk.h"

namespace {

    void print_usage() {
        std::cout << "usage: example_trigger [options]" << std::endl;
        std::cout << std::endl;
        std::cout << "  --urls <url> <url> ...  the rtsp urls of the cameras" << std::endl;
        std::cout << "  --model <path>     the onnx model of the detection" << std::endl;
        std::cout << "  --labels <path>    the labels of the classes" << std::endl;
        std::cout << "  --batch <n>        the batch of the model (0 means AUTO)"
                  << std::endl;
        std::cout << "  --seconds <n>      the duration of the run, 0 means forever"
                  << std::endl;
    }

}

int main(int argc, char** argv) {
    std::vector<std::string> urls;
    std::string model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    int batch_size = 4;
    int run_seconds = 30;

    for (int i = 1; i < argc; i++) {
        if (std::strcmp(argv[i], "--urls") == 0) {
            while (i + 1 < argc && std::strncmp(argv[i + 1], "--", 2) != 0) {
                urls.push_back(argv[++i]);
            }
        }
        else if (std::strcmp(argv[i], "--model") == 0 && i + 1 < argc) {
            model_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--labels") == 0 && i + 1 < argc) {
            labels_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--batch") == 0 && i + 1 < argc) {
            batch_size = std::atoi(argv[++i]);
        }
        else if (std::strcmp(argv[i], "--seconds") == 0 && i + 1 < argc) {
            run_seconds = std::atoi(argv[++i]);
        }
        else if (std::strcmp(argv[i], "--help") == 0 || std::strcmp(argv[i], "-h") == 0) {
            print_usage();
            return 0;
        }
        else {
            print_usage();
            return 2;
        }
    }

    if (urls.size() < 1) {
        print_usage();
        return 2;
    }

    std::cout << "=== the trigger example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;
    std::cout << " the cameras: " << urls.size() << std::endl;

    // -------------------------------------------------------------------
    // 1. the configuration.
    // -------------------------------------------------------------------
    vpsdk::PipelineConfig config;

    vpsdk::ModelConfig model;
    model.id = "yolo";
    model.model_path = model_path;
    model.labels_path = labels_path;
    model.input_width = 640;
    model.input_height = 640;
    model.batch_size = batch_size;
    model.execution_provider = "Spacemit";
    config.models.push_back(model);

    for (size_t i = 0; i < urls.size(); i++) {
        vpsdk::CameraConfig camera;
        camera.channel = static_cast<int>(i);
        camera.url = urls[i];
        camera.model_id = "yolo";
        camera.publish_path = "/live" + std::to_string(i);
        camera.publish_port = 9000;
        config.cameras.push_back(camera);
    }

    // -------------------------------------------------------------------
    // 2. the TRIGGERS.
    // -------------------------------------------------------------------
    //
    // "intrusion": a person on the camera 0, with a score above 0.5.  the
    // debounce is two seconds: a person that stands in front of the camera
    // fires the trigger ONCE, and not once per frame.
    {
        vpsdk::TriggerConfig trigger;
        trigger.id = "intrusion";
        trigger.channels = {0};
        trigger.label = "person";
        trigger.min_score = 0.5f;
        trigger.min_detections = 1;
        trigger.debounce_ms = 2000;
        config.triggers.push_back(trigger);
    }

    // "any-person": a person on ANY camera.  the channels are empty: it is
    // the "watch every channel" mode.
    {
        vpsdk::TriggerConfig trigger;
        trigger.id = "any-person";
        trigger.label = "person";
        trigger.min_score = 0.4f;
        trigger.debounce_ms = 1000;
        config.triggers.push_back(trigger);
    }

    // "group": two detections or more in the SAME result, whatever they
    // are.  it is the event that is a GROUP and not an object.
    {
        vpsdk::TriggerConfig trigger;
        trigger.id = "group";
        trigger.min_detections = 2;
        trigger.debounce_ms = 1500;
        config.triggers.push_back(trigger);
    }

    // "anything": a detection of any class on the last camera.  it has no
    // label and no score: it fires on the first detection.
    if (urls.size() >= 4) {
        vpsdk::TriggerConfig trigger;
        trigger.id = "anything";
        trigger.channels = {3};
        trigger.debounce_ms = 3000;
        config.triggers.push_back(trigger);
    }

    // -------------------------------------------------------------------
    // 3. the callback of the events.
    // -------------------------------------------------------------------
    //
    // it is called from the thread of the detection: it must be quick.
    //
    // the counters are atomic: the triggers of two different models are
    // called from two different threads.
    std::map<std::string, std::atomic<uint64_t>> fires_per_trigger;
    std::mutex print_mutex;

    for (const auto& trigger : config.triggers) {
        fires_per_trigger[trigger.id].store(0);
    }

    config.on_trigger = [&](const vpsdk::TriggerEvent& event) {
        auto found = fires_per_trigger.find(event.trigger_id);
        if (found != fires_per_trigger.end()) {
            found->second.fetch_add(1);
        }

        // the ALARM: this is what a real deployment does (it sends a
        // message, it saves a picture, it starts a recording).
        std::lock_guard<std::mutex> guard(print_mutex);
        std::cout << " [ALARM] the trigger '" << event.trigger_id
                  << "' fired on the camera " << event.channel
                  << " with " << event.result.detections.size()
                  << " detection(s)" << std::endl;
    };

    // -------------------------------------------------------------------
    // 4. the pipeline.
    // -------------------------------------------------------------------
    // the pipeline is HELD in an optional and built inside the try: the
    // constructor validates the configuration, and a bad one (a model file
    // that is not there, a camera that watches an unknown model) throws
    // vpsdk::Error.  left outside, the exception would end the process
    // with terminate() and no message for the user.  the reference below
    // keeps the rest of the example unchanged.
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

    std::cout << "the pipeline is running with " << config.triggers.size()
              << " trigger(s)" << std::endl;

    // -------------------------------------------------------------------
    // 5. the life of the pipeline.
    // -------------------------------------------------------------------
    const auto begin = std::chrono::steady_clock::now();

    while (true) {
        std::this_thread::sleep_for(std::chrono::milliseconds(2000));

        const auto elapsed = std::chrono::duration_cast<std::chrono::seconds>(
            std::chrono::steady_clock::now() - begin).count();
        if (run_seconds > 0 && elapsed >= run_seconds) {
            break;
        }

        const auto stats = pipeline.stats();
        std::cout << " [status] inferences " << stats.inferences
                  << " | dropped " << stats.dropped
                  << " | fill rate " << stats.batch_fill_rate * 100.0 << "%"
                  << " | latency " << stats.detection_latency_ms << "ms" << std::endl;
    }

    // -------------------------------------------------------------------
    // 6. the report: the number of the firings of each trigger.
    // -------------------------------------------------------------------
    std::cout << "\n" << pipeline.report() << std::endl;

    std::cout << "the firings of the triggers:" << std::endl;
    for (const auto& status : pipeline.trigger_statuses()) {
        auto found = fires_per_trigger.find(status.id);
        const uint64_t seen = (found != fires_per_trigger.end()) ? found->second.load() : 0;
        std::cout << "  " << status.id << ": " << status.fires
                  << " firing(s) in the sdk, " << seen << " seen by the application"
                  << std::endl;
    }

    std::cout << "the pipeline is stopped" << std::endl;
    return 0;
}
