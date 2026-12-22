/*
* ############################################################################
* example_camera_priority.cpp
*
* CAMERAS THAT DO NOT HAVE THE SAME IMPORTANCE.
*
* ############################################################################
* WHAT IT SHOWS:
*
* the merge of the batch serves the cameras in a ROUND ROBIN, so that no
* camera is ever starved.  that is the right default, but it makes the
* CRITICAL camera wait exactly like the others: the frame of the critical
* camera is in the batch of the SAME cycle as the frame of the camera that
* does not matter.
*
* the priority breaks that symmetry WITHOUT breaking the fairness:
*
*   - the priority order is used to FILL the slots that are left when the
*     batch is not full,
*   - and the rotation of the fairness is kept for the cameras of the SAME
*     priority.
*
* THE TWO PRIORITIES ARE NOT THE SAME THING:
*
*   - CameraConfig::priority is the priority of a camera INSIDE its model.
*     it decides which camera is served first when the batch is not full.
*
*   - ModelConfig::model_priority is the priority of a model AMONG the
*     models.  it decides which model takes the first cores of the npu.
*
* they are ORTHOGONAL: this example uses BOTH of them.
*
* WHEN IT MATTERS:
*
* a real site has one camera that matters (the gate) and a bunch of cameras
* that are only watched from time to time.  the priority of the gate makes
* it the first one that is served when the batch is not full, and the
* limit of the inference of the other cameras keeps the npu free for it.
*
* THE EXAMPLE:
*
* it runs four cameras that share one model, and it gives them DIFFERENT
* priorities:
*
*   - the camera 0 is the critical one (priority 10),
*   - the camera 1 is the secondary one (priority 5),
*   - the cameras 2 and 3 are the ordinary ones (priority 0).
*
* THE PRIORITY HAS TWO EFFECTS:
*
*   1. it breaks the symmetry of the merge when the batch is not full: the
*      critical camera is served first, and the fairness of the rotation is
*      kept for the cameras of the SAME priority.
*
*   2. it lets the critical camera BYPASS the queue of the admission
*      control when the npu is under pressure.  the queue of the merge is
*      full most of the time, and the camera that does not matter fills it:
*      without the bypass, the critical camera would be refused and its rate
*      would be the rate of the merge instead of the rate it was promised.
*
* the report of the pipeline marks the cameras that have a priority with
* "(PRIORITY)", and it shows the number of the inferences of each camera:
* the critical one must be served MORE than the ordinary ones.
*
* usage:
*     ./bin/example_camera_priority --urls rtsp://a rtsp://b rtsp://c rtsp://d \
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
        std::cout << "usage: example_camera_priority [options]" << std::endl;
        std::cout << std::endl;
        std::cout << "  --urls <url> <url> ...  the rtsp urls of the cameras" << std::endl;
        std::cout << "  --model <path>     the onnx model of the detection" << std::endl;
        std::cout << "  --labels <path>    the labels of the classes" << std::endl;
        std::cout << "  --batch <n>        the batch of the model (0 means AUTO)"
                  << std::endl;
        std::cout << "  --seconds <n>      the duration of the run, 0 means forever"
                  << std::endl;
    }

    // the priority of each camera of the example.
    //
    // the camera 0 is the critical one (the gate), the camera 1 is the
    // secondary one, and the cameras 2 and 3 are ordinary.
    int priority_of(int channel) {
        switch (channel) {
        case 0: return 10;   // the critical camera
        case 1: return 5;    // the secondary camera
        default: return 0;   // the ordinary cameras
        }
    }

}

int main(int argc, char** argv) {
    std::vector<std::string> urls;
    std::string model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    // the batch of the model must be the batch that the MODEL FILE declares:
    // the npu provider does not support a dynamic batch dimension.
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

    if (urls.size() < 2) {
        print_usage();
        return 2;
    }

    std::cout << "=== the camera priority example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;
    std::cout << " the cameras: " << urls.size() << std::endl;
    std::cout << " the batch of the model: " << batch_size << std::endl;
    std::cout << " (the priority of a camera decides which camera is served"
                 " first when the batch is not full, and it also lets the"
                 " critical camera BYPASS the queue of the admission control"
                 " when the npu is under pressure)" << std::endl;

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

    // -------------------------------------------------------------------
    // the cameras: they share the model, and they have DIFFERENT
    // priorities.
    // -------------------------------------------------------------------
    for (size_t i = 0; i < urls.size(); i++) {
        vpsdk::CameraConfig camera;
        camera.channel = static_cast<int>(i);
        camera.url = urls[i];
        camera.model_id = "yolo";
        // THE LINE OF THE EXAMPLE: the priority of the camera inside its
        // model.
        camera.priority = priority_of(static_cast<int>(i));
        camera.publish_path = "/live" + std::to_string(i);
        camera.publish_port = 9000;
        config.cameras.push_back(camera);
    }

    // -------------------------------------------------------------------
    // 2. the callback.
    // -------------------------------------------------------------------
    std::map<int, std::atomic<uint64_t>> detections_per_camera;
    std::map<int, std::atomic<uint64_t>> results_per_camera;
    for (size_t i = 0; i < urls.size(); i++) {
        detections_per_camera[static_cast<int>(i)].store(0);
        results_per_camera[static_cast<int>(i)].store(0);
    }
    std::atomic<uint64_t> total_results {0};

    config.on_result = [&](const vpsdk::FrameResult& result) {
        total_results.fetch_add(1);
        auto det = detections_per_camera.find(result.channel);
        if (det != detections_per_camera.end()) {
            det->second.fetch_add(result.detections.size());
        }
        auto res = results_per_camera.find(result.channel);
        if (res != results_per_camera.end()) {
            res->second.fetch_add(1);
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
                  << " | latency " << stats.detection_latency_ms << "ms" << std::endl;
    }

    // -------------------------------------------------------------------
    // 5. the result: the critical camera must be served MORE than the
    // ordinary ones, because the batch is not full.
    // -------------------------------------------------------------------
    std::cout << "\n" << pipeline.report() << std::endl;

    std::cout << "the service of each camera (the priority is in brackets):"
              << std::endl;
    for (size_t i = 0; i < urls.size(); i++) {
        const int channel = static_cast<int>(i);
        std::cout << "  camera " << channel << " [priority " << priority_of(channel)
                  << "]: " << results_per_camera[channel].load() << " result(s), "
                  << detections_per_camera[channel].load() << " detection(s)"
                  << std::endl;
    }

    std::cout << "the pipeline is stopped" << std::endl;
    return 0;
}
