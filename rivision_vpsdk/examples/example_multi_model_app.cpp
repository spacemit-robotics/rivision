/*
* ############################################################################
* example_multi_model_app.cpp
*
* THE TEMPLATE OF A MULTI MODEL APPLICATION.
*
* ############################################################################
* WHAT IT SHOWS:
*
* THIS IS THE EXAMPLE TO COPY WHEN AN APPLICATION NEEDS SEVERAL MODELS.
*
* it is not a feature demo: it is a TEMPLATE.  the comments are the
* documentation of the DECISIONS that an application has to make, and the
* code is the way to make them.
*
* THE FOUR DECISIONS OF A MULTI MODEL APPLICATION:
*
*   1. WHICH MODELS, AND ON WHICH CAMERAS.
*
*      the camera declares the models it watches.  a camera that watches
*      SEVERAL models is fed to SEVERAL detectors: the stream is decoded
*      ONCE, and the frames are fanned out.
*
*      the alternative (one pipeline per model) decodes the stream AGAIN
*      for every model: the cma of the board is the scarce resource (a
*      1080p pool is 8MB), and the second decoder of a stream that is
*      already taken fights with the first one.
*
*   2. WHICH MODEL GETS THE CORES.
*
*      the NPU has eight cores and the models compete for them:
*
*        - model_priority is the ORDER of the competition: the model with
*          the highest priority takes the first cores and keeps one of its
*          own when the npu is oversubscribed,
*
*        - max_cores is the CAP: a model that drives more cores than it
*          can feed is SLOWER (a batch of five on eight cores takes 57ms,
*          the same batch on two cores takes 33ms).
*
*   3. HOW THE RESULTS ARE ROUTED.
*
*      the results of the several models arrive at the SAME callback: they
*      are told apart by the model_id of the result.  the application
*      routes them to the consumers that care about them.
*
*   4. WHAT TRIGGERS WHAT.
*
*      the triggers turn the stream of results into EVENTS: an alarm, a
*      recording, a second stage.
*
* THE STRUCTURE OF THE EXAMPLE:
*
*   - two models: "detector" (the general one) and "guard" (the one that
*     watches the persons, and that has the priority),
*   - two cameras: the camera 0 watches BOTH models, the camera 1 watches
*     only the general one,
*   - the results are routed by the model id: the "detector" results go to
*     the counter, the "guard" results go to the alarm,
*   - a trigger on the "guard" results raises an event.
*
* ############################################################################
* THE RELATION WITH THE UPSTREAM VIDEOPIPE:
*
* the upstream VideoPipe (https://github.com/sherlockchou86/VideoPipe) has
* the same orchestration, but at the level of the NODES: the application
* builds the graph itself.  the three samples that show it are:
*
*   1-N-N_sample.cpp
*       one source, a vp_split_node, and TWO branches, each with its own
*       detector and its own encoder.  it is the FAN OUT of this example.
*
*   hetero_models_sample.cpp
*       the HETEROGENEOUS layout: the camera 0 watches the model A, the
*       camera 1 watches A and B, the camera 2 watches B and C.  it is the
*       "--layout" of this example.
*
*   media_rtsp_dual_multi_model_sample.cpp
*       two streams, several models on EACH channel, and a CANVAS branch
*       that carries the pictures without going through an inference: the
*       frame rate of the output is the one of the source, not the one of
*       the slowest model.
*
* THE THREE ORCHESTRATION PATTERNS, AND WHERE THEY ARE IN THE SDK:
*
*   1. THE FAN OUT (several models on ONE stream):
*
*        camera.model_ids = {"model_b", "model_c"};
*
*      the sdk creates a vp_split_node with the deep copy between the
*      source and the detectors: each detector owns its frame, and the
*      pixels are still shared.  without the deep copy, the two detectors
*      would write their targets in the SAME vector of the SAME frame, from
*      two threads: it is a data race.
*
*   2. THE HETEROGENEOUS LAYOUT (different models per camera):
*
*        the layout is DATA: it is a string, and it can come from a file
*        or from a message bus.  the code does not change when the
*        installation changes.
*
*   3. THE CANVAS BRANCH (the pictures without inference):
*
*        the sdk always creates one: the osd and the encoder are fed by
*        the source, and NOT by the detector.  the published stream keeps
*        the frame rate of the source, whatever the speed of the models.
*
* THE WHAT IS NOT IN THE SDK:
*
* the upstream has the vp_secondary_infer_node, that infers on the CROPPED
* image of the detections of a first model (the cascade: a detector, then
* a classifier of the cars, then a classifier of the colours).  it is NOT
* in the sdk: the sdk is the integration api of the THIRD PARTY
* applications, and a cascade needs the crops of the pictures.
*
* the workaround is the trigger: the trigger turns the results of the first
* model into an event, and the application runs the second stage itself.
* it is a trade: the second stage runs in the application, and not on the
* npu.  when the cascade becomes a requirement, the sdk must grow a
* secondary infer node.
*
* usage:
*     ./bin/example_multi_model_app --urls rtsp://a rtsp://b \
*                                    --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
*                                    --labels ./models/model_zoo/vision/yolov8/coco.names \
*                                    --seconds 30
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
        std::cout << "usage: example_multi_model_app [options]" << std::endl;
        std::cout << std::endl;
        std::cout << "  --urls <url> <url> ...  the rtsp urls of the cameras" << std::endl;
        std::cout << "  --model <path>     the onnx model of the detection" << std::endl;
        std::cout << "  --labels <path>    the labels of the classes" << std::endl;
        std::cout << "  --batch <n>        the batch of the model (0 means AUTO)"
                  << std::endl;
        std::cout << "  --seconds <n>      the duration of the run, 0 means forever"
                  << std::endl;
        std::cout << "  --layout a,b|c     the models of each camera, separated by"
                  << std::endl;
        std::cout << "                      commas, the cameras by a pipe"
                  << std::endl;
        std::cout << "                      (0 = detector, 1 = guard)" << std::endl;
        std::cout << "                      the default is '0,1|0'" << std::endl;
    }

    // ---------------------------------------------------------------------
    // the LAYOUT: the models of each camera.
    // ---------------------------------------------------------------------
    //
    // it is the HETEROGENEOUS case of a real installation: the algorithms
    // are NOT the same for every camera.
    //
    //     "0,1|1|0,1" means:
    //         camera 0 watches the models 0 and 1,
    //         camera 1 watches the model 1,
    //         camera 2 watches the models 0 and 1.
    //
    // it is the same idea as the "--layout" of the upstream VideoPipe
    // (hetero_models_sample): the layout is a DATA, not a code.
    // ---------------------------------------------------------------------
    std::vector<int> parse_layout_camera(const std::string& text) {
        std::vector<int> models;
        std::string current;
        for (const char c : text) {
            if (c == ',') {
                if (!current.empty()) {
                    models.push_back(std::atoi(current.c_str()));
                }
                current.clear();
            }
            else {
                current.push_back(c);
            }
        }
        if (!current.empty()) {
            models.push_back(std::atoi(current.c_str()));
        }
        return models;
    }

    std::vector<std::vector<int>> parse_layout(const std::string& text) {
        std::vector<std::vector<int>> layout;
        std::string current;
        for (const char c : text) {
            if (c == '|') {
                layout.push_back(parse_layout_camera(current));
                current.clear();
            }
            else {
                current.push_back(c);
            }
        }
        if (!current.empty()) {
            layout.push_back(parse_layout_camera(current));
        }
        return layout;
    }

    // ---------------------------------------------------------------------
    // the CONSUMERS of the results.
    // ---------------------------------------------------------------------
    //
    // a real application has a consumer per model: a counter, an alarm, a
    // recorder, a message bus.  the routing is the SAME for every model,
    // and it is driven by the model id of the result.
    //
    // THEY ARE ATOMIC BECAUSE THE MODELS RUN ON DIFFERENT THREADS:
    //
    // the callbacks of the cameras that share a model are called from the
    // same thread, but the callbacks of two DIFFERENT models are called
    // from two DIFFERENT threads.
    // ---------------------------------------------------------------------
    struct Consumers {
        // the results of each model, per camera.
        std::map<std::string, std::map<int, std::atomic<uint64_t>>> results_per_model;
        std::map<std::string, std::map<int, std::atomic<uint64_t>>> detections_per_model;

        // the total, per model.
        std::map<std::string, std::atomic<uint64_t>> results_per_model_total;

        // the events.
        std::atomic<uint64_t> events {0};

        void init(const std::vector<std::string>& models,
                  const std::vector<int>& channels) {
            for (const auto& model : models) {
                results_per_model_total[model].store(0);
                for (const int channel : channels) {
                    results_per_model[model][channel].store(0);
                    detections_per_model[model][channel].store(0);
                }
            }
        }
    };

}

int main(int argc, char** argv) {
    std::vector<std::string> urls;
    std::string model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    int batch_size = 4;
    int run_seconds = 30;
    std::string layout_text = "0,1|0";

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
        else if (std::strcmp(argv[i], "--layout") == 0 && i + 1 < argc) {
            layout_text = argv[++i];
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

    if (urls.empty()) {
        print_usage();
        return 2;
    }

    // ---------------------------------------------------------------------
    // the LAYOUT of the models.
    // ---------------------------------------------------------------------
    //
    // THE LAYOUT IS DATA, NOT CODE:
    //
    // the layout says which model watches which camera, and it is a STRING
    // that comes from the configuration of the application (a file, a
    // database, a message bus).  the code of the application does not
    // change when the installation changes: that is the whole point.
    //
    // it is the same idea as the "--layout" of the upstream VideoPipe
    // (hetero_models_sample).
    auto layout = parse_layout(layout_text);

    // the ids of the models, in the order of the layout.
    const std::vector<std::string> model_ids = {"detector", "guard"};

    std::cout << "=== the multi model application template of the vpsdk ==="
              << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;
    std::cout << " the cameras: " << urls.size() << std::endl;
    std::cout << " the models: " << model_ids.size()
              << " (" << model_ids[0] << ", " << model_ids[1] << ")" << std::endl;
    std::cout << " the layout: " << layout_text << std::endl;

    // =====================================================================
    // DECISION 1: the models, and their place in the competition for the
    // cores of the npu.
    // =====================================================================
    //
    // "detector" is the general model: it watches everybody.  it has the
    // LOWER priority, and it is limited to 3 cores.
    //
    // "guard" is the model that matters: it watches the persons, it has
    // the HIGHER priority, and it takes 5 cores.
    //
    // 3 + 5 = 8: the whole npu, and the cores are NOT given by chance.
    vpsdk::PipelineConfig config;

    {
        vpsdk::ModelConfig model;
        model.id = "detector";
        model.model_path = model_path;
        model.labels_path = labels_path;
        model.input_width = 640;
        model.input_height = 640;
        model.batch_size = batch_size;
        model.execution_provider = "Spacemit";
        // the order of the competition for the cores: the guard takes the
        // first ones.
        model.model_priority = 0;
        // the cap of the cores: the detector does not need more than 3.
        model.max_cores = 3;
        config.models.push_back(model);
    }

    {
        vpsdk::ModelConfig model;
        model.id = "guard";
        model.model_path = model_path;
        model.labels_path = labels_path;
        model.input_width = 640;
        model.input_height = 640;
        model.batch_size = batch_size;
        model.execution_provider = "Spacemit";
        // the guard is the model that must always answer.
        model.model_priority = 10;
        model.max_cores = 5;
        config.models.push_back(model);
    }

    // =====================================================================
    // DECISION 2: which model watches which camera.
    // =====================================================================
    //
    // THE FAN OUT:
    //
    // a camera that watches SEVERAL models declares them: the source of
    // the camera feeds the several detectors, and the stream is decoded
    // ONCE.
    //
    // the layout says which model watches which camera, and the code below
    // is the SAME for every layout: the installation changes, the code
    // does not.
    for (size_t i = 0; i < urls.size(); i++) {
        vpsdk::CameraConfig camera;
        camera.channel = static_cast<int>(i);
        camera.url = urls[i];

        // the models of this camera: from the layout, or the default one.
        std::vector<int> models;
        if (i < layout.size()) {
            models = layout[i];
        }
        else {
            // the default: the camera watches the general model only.
            models = {0};
        }

        if (!models.empty()) {
            // the FIRST model is the main one: it is the one whose results
            // the osd of the camera draws.
            camera.model_id = model_ids[models[0]];
            // the OTHER ones are the fan out.
            for (size_t m = 1; m < models.size(); m++) {
                camera.model_ids.push_back(model_ids[models[m]]);
            }
        }

        // the camera 0 is the critical one: it is served first in the
        // batch of EACH model it watches.
        camera.priority = (i == 0) ? 10 : 0;

        camera.publish_path = "/live" + std::to_string(i);
        camera.publish_port = 9000;
        config.cameras.push_back(camera);

        // the trace of the layout: it shows what the application decided.
        std::cout << " the camera " << i << " watches:";
        for (const auto& m : models) {
            std::cout << " " << model_ids[m];
        }
        std::cout << std::endl;
    }

    // =====================================================================
    // DECISION 3: the routing of the results.
    // =====================================================================
    //
    // the results of the two models arrive at the SAME callback, and they
    // are told apart by the model_id of the result.
    std::vector<int> channels;
    for (const auto& camera : config.cameras) {
        channels.push_back(camera.channel);
    }
    Consumers consumers;
    consumers.init(model_ids, channels);

    config.on_result = [&consumers](const vpsdk::FrameResult& result) {
        // THE ROUTING: the model id tells the consumers apart.
        auto results = consumers.results_per_model.find(result.model_id);
        if (results != consumers.results_per_model.end()) {
            auto per_camera = results->second.find(result.channel);
            if (per_camera != results->second.end()) {
                per_camera->second.fetch_add(1);
            }
        }

        auto detections = consumers.detections_per_model.find(result.model_id);
        if (detections != consumers.detections_per_model.end()) {
            auto per_camera = detections->second.find(result.channel);
            if (per_camera != detections->second.end()) {
                per_camera->second.fetch_add(result.detections.size());
            }
        }

        auto total = consumers.results_per_model_total.find(result.model_id);
        if (total != consumers.results_per_model_total.end()) {
            total->second.fetch_add(1);
        }
    };

    // =====================================================================
    // DECISION 4: the triggers.
    // =====================================================================
    //
    // the trigger turns the stream of results into an EVENT.
    //
    // THE TRIGGER IS PER PIPELINE AND NOT PER MODEL:
    //
    // the condition is evaluated on EVERY result, and the model id of the
    // result is what tells the events of the several models apart.
    //
    // THE MODEL FILTER (model_ids) IS WHAT MAKES IT WORK:
    //
    // the results of the several models arrive at the same place, and a
    // trigger that does not filter on the model would fire on the results
    // of ALL of them.  a trigger that waits for a person detected by the
    // "guard" model must NOT fire on the results of the "detector" model,
    // even when that model detects persons too.
    {
        vpsdk::TriggerConfig trigger;
        trigger.id = "guard-alarm";
        trigger.channels = {0};
        trigger.model_ids = {"guard"};
        trigger.label = "person";
        trigger.min_score = 0.5f;
        trigger.debounce_ms = 3000;
        config.triggers.push_back(trigger);
    }

    // ---------------------------------------------------------------------
    // THE SECOND STAGE: the trigger is the event that STARTS a task.
    // ---------------------------------------------------------------------
    //
    // the trigger does not only raise an alarm: it starts the work that the
    // alarm implies.  here the task is a snapshot of the camera, and it is
    // the pattern of every application of the sdk:
    //
    //     the trigger  ->  the task  ->  the result of the task
    //
    // the task runs in the thread of the detection, so it must be QUICK:
    // a task that takes a second slows the detection of its model down.
    //
    // a task that is heavy (a http call, an inference of another model) must
    // be pushed to a queue and handled by a thread of the application.
    // ---------------------------------------------------------------------
    std::mutex print_mutex;
    config.on_trigger = [&consumers, &print_mutex](const vpsdk::TriggerEvent& event) {
        consumers.events.fetch_add(1);

        // THE ALARM: this is what the application does with an event.
        std::lock_guard<std::mutex> guard(print_mutex);
        std::cout << " [ALARM] '" << event.trigger_id << "' fired on the camera "
                  << event.channel << " (model '" << event.result.model_id
                  << "', " << event.result.detections.size() << " detection(s))"
                  << std::endl;

        // THE TASK: the event is the trigger of the work.
        //
        // the detections of the event are the INPUT of the task: the
        // application knows WHAT it must do, and WHERE.
        //
        //     for (const auto& detection : event.result.detections) {
        //         crop_and_save(detection.box, event.channel);
        //     }
    };

    // =====================================================================
    // the pipeline.
    // =====================================================================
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

    std::cout << "the pipeline is running with " << config.models.size()
              << " model(s) and " << config.cameras.size() << " camera(s)"
              << std::endl;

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
                  << " | latency " << stats.detection_latency_ms << "ms"
                  << " | events " << consumers.events.load() << std::endl;
    }

    // =====================================================================
    // the report: it shows the allocation of the cores, and it is the way
    // to CHECK that the limits are honoured.
    // =====================================================================
    std::cout << "\n" << pipeline.report() << std::endl;

    std::cout << "the results, per model and per camera:" << std::endl;
    for (const auto& model : consumers.results_per_model) {
        std::cout << "  the model '" << model.first << "':" << std::endl;
        for (const auto& channel : model.second) {
            std::cout << "    camera " << channel.first << ": "
                      << channel.second.load() << " result(s), "
                      << consumers.detections_per_model[model.first][channel.first].load()
                      << " detection(s)" << std::endl;
        }
    }
    std::cout << "  the events: " << consumers.events.load() << std::endl;

    std::cout << "the pipeline is stopped" << std::endl;
    return 0;
}
