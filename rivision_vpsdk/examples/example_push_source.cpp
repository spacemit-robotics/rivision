/*
* ############################################################################
* example_push_source.cpp
*
* the integration where the application HAS ITS OWN SOURCE of pictures.
*
* ############################################################################
* WHAT IT SHOWS:
*
* some applications do not read a rtsp stream: they read a camera driver, a
* file, a network socket, or they generate the pictures themselves (a test
* harness, a simulator, a replay).
*
* the sdk supports that: a camera whose url is EMPTY is a PUSH camera, and
* the application feeds it with push_frame().
*
* the picture that is pushed is a VIEW (a pointer and a geometry): the sdk
* does NOT copy it in push_frame(), it copies it ONCE when the frame enters
* the pipeline (the copy is the one the inference needs, at the resolution
* of the network).
*
* push_frame() NEVER blocks: the picture goes into a bounded queue, and the
* oldest pictures are dropped when the pipeline is slower than the caller.
* a live pipeline wants the freshest pictures, not the oldest ones.
*
* this example generates SYNTHETIC pictures (a moving square) so that it
* runs on ANY machine, with no camera and no network: it is the example
* that proves that the sdk does not need the hardware to be integrated.
*
* usage:
*     ./bin/example_push_source --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx --seconds 20
* ############################################################################
*/

#include <atomic>
#include <chrono>
#include <cstring>
#include <optional>
#include <iostream>
#include <string>
#include <thread>
#include <vector>

#include "vpsdk/vpsdk.h"

namespace {

    // the size of the synthetic pictures.
    constexpr int k_width = 1280;
    constexpr int k_height = 720;

    void print_usage() {
        std::cout << "usage: example_push_source [options]" << std::endl;
        std::cout << std::endl;
        std::cout << "  --model <path>   the onnx model of the detection" << std::endl;
        std::cout << "  --labels <path>  the labels of the classes" << std::endl;
        std::cout << "  --fps <n>        the rate of the synthetic pictures (30)"
                  << std::endl;
        std::cout << "  --seconds <n>    the duration of the run, 0 means forever"
                  << std::endl;
    }

    // the synthetic picture: a moving bright square on a dark background.
    //
    // it is written in a buffer that the application OWNS: the buffer stays
    // alive until push_frame() returns, and the sdk makes its own copy
    // after that.
    std::vector<uint8_t> make_picture(int frame_index, uint8_t* buffer) {
        const int square_size = 160;
        const int travel = k_width - square_size;
        const int x = (frame_index * 7) % (travel > 0 ? travel : 1);
        const int y = (k_height - square_size) / 2;

        for (int row = 0; row < k_height; row++) {
            uint8_t* line = buffer + static_cast<size_t>(row) * k_width * 3;
            for (int col = 0; col < k_width; col++) {
                const bool inside = (col >= x && col < x + square_size &&
                                     row >= y && row < y + square_size);
                line[col * 3 + 0] = inside ? 40 : 90;   // B
                line[col * 3 + 1] = inside ? 200 : 60;  // G
                line[col * 3 + 2] = inside ? 60 : 120;  // R
            }
        }
        return std::vector<uint8_t>();
    }

}

int main(int argc, char** argv) {
    std::string model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    int fps = 30;
    int run_seconds = 0;

    for (int i = 1; i < argc; i++) {
        if (std::strcmp(argv[i], "--model") == 0 && i + 1 < argc) {
            model_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--labels") == 0 && i + 1 < argc) {
            labels_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--fps") == 0 && i + 1 < argc) {
            fps = std::atoi(argv[++i]);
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
            return 1;
        }
    }

    std::cout << "=== the push source example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;

    // -------------------------------------------------------------------
    // 1. the configuration: the camera has NO url.
    // -------------------------------------------------------------------
    //
    // an empty url is what tells the sdk that the application pushes the
    // pictures of this camera.
    vpsdk::PipelineConfig config;

    vpsdk::CameraConfig camera;
    camera.channel = 0;
    camera.url = "";             // <-- the camera is pushed by the application
    camera.model_id = "yolo";
    camera.publish_path = "/live0";
    camera.publish_port = 9000;
    config.cameras.push_back(camera);

    vpsdk::ModelConfig model;
    model.id = "yolo";
    model.model_path = model_path;
    model.labels_path = labels_path;
    model.input_width = 640;
    model.input_height = 640;
    model.batch_size = 1;
    // on a machine that has no npu, the cpu provider is the fallback.
    model.execution_provider = "Spacemit";
    config.models.push_back(model);

    config.osd.draw_mode = vpsdk::OsdConfig::DrawMode::InPlace;
    config.log_level = "debug";

    std::atomic<uint64_t> total_results {0};
    std::atomic<uint64_t> total_detections {0};
    config.on_result = [&total_results, &total_detections](const vpsdk::FrameResult& result) {
        total_results.fetch_add(1);
        total_detections.fetch_add(result.detections.size());
    };

    // -------------------------------------------------------------------
    // 2. the pipeline.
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

    std::cout << "the pipeline is running, the pictures are pushed by the application"
              << std::endl;

    // -------------------------------------------------------------------
    // 3. the push loop.
    // -------------------------------------------------------------------
    std::vector<uint8_t> buffer(static_cast<size_t>(k_width) * k_height * 3);
    int frame_index = 0;
    uint64_t pushed = 0;
    uint64_t refused = 0;

    const auto begin = std::chrono::steady_clock::now();
    const auto period = std::chrono::microseconds(1000000 / (fps > 0 ? fps : 30));

    while (true) {
        const auto elapsed = std::chrono::duration_cast<std::chrono::seconds>(
            std::chrono::steady_clock::now() - begin).count();
        if (run_seconds > 0 && elapsed >= run_seconds) {
            break;
        }

        make_picture(frame_index++, buffer.data());

        vpsdk::ImageView view;
        view.data = buffer.data();
        view.width = k_width;
        view.height = k_height;
        view.stride = k_width * 3;
        view.pts_us = std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now().time_since_epoch()).count();

        if (pipeline.push_frame(0, view)) {
            pushed++;
        }
        else {
            refused++;
        }

        std::this_thread::sleep_for(period);
    }

    const auto stats = pipeline.stats();
    std::cout << " [status] pushed " << pushed << " picture(s), refused " << refused
              << " | results " << total_results.load()
              << " | detections " << total_detections.load()
              << " | inferences " << stats.inferences
              << " | latency " << stats.detection_latency_ms << "ms" << std::endl;

    std::cout << std::endl;
    std::cout << pipeline.report() << std::endl;

    pipeline.stop();
    std::cout << "the pipeline is stopped" << std::endl;
    return 0;
}
