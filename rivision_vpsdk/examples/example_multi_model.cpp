/*
* ############################################################################
* example_multi_model.cpp
*
* SEVERAL models that COMPETE for the cores of the npu.
*
* ############################################################################
* WHAT IT SHOWS:
*
* the multi camera example shows several cameras that SHARE one model.  this
* one shows the other half of the story: several MODELS, each one with its
* own session on the npu.
*
* WHEN IS IT NEEDED:
*
* a deployment has several models when the cameras do not all watch the same
* thing: a gate that watches people and a yard that watches trucks.  two
* models means two sessions, and two sessions COMPETE for the eight cores of
* the npu.
*
* THE THREE KNOBS OF THE COMPETITION:
*
*   1. model_priority
*
*      it is the order in which the models take the cores.  the model with
*      the HIGHEST priority takes the FIRST cores, and it keeps a core of its
*      own when the npu is oversubscribed.  it is the right knob for a
*      model that must always answer (a gate), against a model that is
*      allowed to be late (a yard).
*
*   2. max_cores
*
*      it is the MAXIMUM number of cores that the model may use.  0 means
*      "no limit".
*
*      WHY IT EXISTS (and this is the counter intuitive part):
*
*      the npu of the k3 is a set of spines that the provider synchronises.
*      a session that drives MORE cores than its model can feed is SLOWER,
*      not faster, and the extra cores SPIN while they wait.  it was
*      measured on the board:
*
*          a batch of five pictures on eight cores : 57ms,  87 fps
*          the same batch on two cores             : 33ms, 146 fps
*
*      so a model that is given too many cores is SLOWER.  max_cores caps
*      the cores of the model, and the cores that are left are given to the
*      other models: it is the way to make a model faster when the npu is
*      oversubscribed.
*
*   3. the WEIGHT of the model
*
*      it is the number of the cameras that watch the model, and it is the
*      way the scheduler shares the cores by default.  the application does
*      not write it: it is derived from the configuration.
*
* THE EXAMPLE:
*
* it runs two models at the same time:
*
*   - the model "gate", which watches the first half of the cameras, with
*     the HIGHEST priority and a limit of 6 cores,
*   - the model "yard", which watches the second half, with a lower
*     priority and a limit of 2 cores.
*
* the report of the pipeline shows the allocation of the cores, and it is
* the way to CHECK that the limits are honoured.
*
* usage:
*     ./bin/example_multi_model --urls rtsp://a rtsp://b rtsp://c rtsp://d \
*                                --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
*                                --labels ./models/model_zoo/vision/yolov8/coco.names \
*                                --seconds 30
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
        std::cout << "usage: example_multi_model [options]" << std::endl;
        std::cout << std::endl;
        std::cout << "  --urls <url> <url> ...  the rtsp urls of the cameras" << std::endl;
        std::cout << "  --model <path>     the onnx model of the detection" << std::endl;
        std::cout << "  --labels <path>    the labels of the classes" << std::endl;
        std::cout << "  --batch <n>        the batch of the model (0 means AUTO)"
                  << std::endl;
        std::cout << "  --gate-cores <n>   the maximum cores of the first model"
                  << std::endl;
        std::cout << "  --yard-cores <n>   the maximum cores of the second model"
                  << std::endl;
        std::cout << "  --seconds <n>      the duration of the run, 0 means forever"
                  << std::endl;
    }

}

int main(int argc, char** argv) {
    std::vector<std::string> urls;
    std::string model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    int batch_size = 2;
    int gate_cores = 6;
    int yard_cores = 2;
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
        else if (std::strcmp(argv[i], "--gate-cores") == 0 && i + 1 < argc) {
            gate_cores = std::atoi(argv[++i]);
        }
        else if (std::strcmp(argv[i], "--yard-cores") == 0 && i + 1 < argc) {
            yard_cores = std::atoi(argv[++i]);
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

    // two models need at least two cameras: one for each of them.
    if (urls.size() < 2) {
        print_usage();
        return 2;
    }

    std::cout << "=== the multi model example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;
    std::cout << " the cameras: " << urls.size() << std::endl;
    std::cout << " the models: 2 (gate: " << gate_cores << " cores, yard: "
              << yard_cores << " cores)" << std::endl;

    // -------------------------------------------------------------------
    // 1. the configuration.
    // -------------------------------------------------------------------
    vpsdk::PipelineConfig config;

    // -------------------------------------------------------------------
    // the model "gate": it watches the first half of the cameras.
    //
    // it has the HIGHEST priority (it must always answer), and it is
    // limited to 6 cores.
    // -------------------------------------------------------------------
    vpsdk::ModelConfig gate;
    gate.id = "gate";
    gate.model_path = model_path;
    gate.labels_path = labels_path;
    gate.input_width = 640;
    gate.input_height = 640;
    gate.batch_size = batch_size;
    gate.execution_provider = "Spacemit";
    // the priority of the models: the gate takes the first cores.
    gate.model_priority = 10;
    // the limit of the cores: the model that drives too many cores is
    // SLOWER, not faster.
    gate.max_cores = gate_cores;
    config.models.push_back(gate);

    // -------------------------------------------------------------------
    // the model "yard": it watches the second half of the cameras.
    //
    // it has a lower priority, and it is limited to 2 cores: the cores that
    // are left are given to the gate.
    // -------------------------------------------------------------------
    vpsdk::ModelConfig yard;
    yard.id = "yard";
    yard.model_path = model_path;
    yard.labels_path = labels_path;
    yard.input_width = 640;
    yard.input_height = 640;
    yard.batch_size = batch_size;
    yard.execution_provider = "Spacemit";
    yard.model_priority = 0;
    yard.max_cores = yard_cores;
    config.models.push_back(yard);

    // -------------------------------------------------------------------
    // the cameras: the first half watches the gate, the second half the
    // yard.
    // -------------------------------------------------------------------
    const size_t half = urls.size() / 2;
    for (size_t i = 0; i < urls.size(); i++) {
        vpsdk::CameraConfig camera;
        camera.channel = static_cast<int>(i);
        camera.url = urls[i];
        camera.model_id = (i < half) ? "gate" : "yard";
        camera.publish_path = "/live" + std::to_string(i);
        camera.publish_port = 9000;
        config.cameras.push_back(camera);
    }

    // -------------------------------------------------------------------
    // 2. the callback: the results of the two models arrive from TWO
    // different threads, so the counters are atomic.
    // -------------------------------------------------------------------
    std::map<int, std::atomic<uint64_t>> detections_per_camera;
    for (size_t i = 0; i < urls.size(); i++) {
        detections_per_camera[static_cast<int>(i)].store(0);
    }
    std::atomic<uint64_t> total_results {0};

    config.on_result = [&detections_per_camera, &total_results](const vpsdk::FrameResult& result) {
        total_results.fetch_add(1);
        auto found = detections_per_camera.find(result.channel);
        if (found != detections_per_camera.end()) {
            found->second.fetch_add(result.detections.size());
        }
    };

    // -------------------------------------------------------------------
    // 3. the pipeline.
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

    std::cout << "the pipeline is running" << std::endl;

    // -------------------------------------------------------------------
    // 4. the life of the pipeline.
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
        std::cout << " [status] results " << total_results.load()
                  << " | inferences " << stats.inferences
                  << " | dropped " << stats.dropped
                  << " | fill rate " << stats.batch_fill_rate * 100.0 << "%"
                  << " | latency " << stats.detection_latency_ms << "ms"
                  << " | " << stats.model_count << " session(s) for "
                  << stats.camera_count << " camera(s)" << std::endl;
    }

    // -------------------------------------------------------------------
    // 5. the report: it shows the allocation of the cores, and it is the
    // way to CHECK that the limits are honoured.
    // -------------------------------------------------------------------
    std::cout << "\n" << pipeline.report() << std::endl;

    std::cout << "the detections per camera:" << std::endl;
    for (const auto& entry : detections_per_camera) {
        std::cout << "  camera " << entry.first << ": "
                  << entry.second.load() << " detection(s)" << std::endl;
    }

    std::cout << "the pipeline is stopped" << std::endl;
    return 0;
}
