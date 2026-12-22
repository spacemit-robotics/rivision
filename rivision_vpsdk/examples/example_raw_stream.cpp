/*
* ############################################################################
* example_raw_stream.cpp
*
* the RAW STREAM: the picture of the camera is published WITHOUT any
* drawing, and the detections are delivered to the application only.
*
* ############################################################################
* WHAT IT SHOWS:
*
* the drawing of the boxes is a CHOICE, and it is a choice of the
* deployment.  the osd node is a node of the frame path: it draws in the
* picture of the device, and the 2d engine of the board is used when the
* drawing is not in place.
*
* WHY A DEPLOYMENT MAY WANT THE RAW STREAM:
*
*   - the boxes are drawn by the APPLICATION itself, in its own window, on
*     its own widgets: the sdk then delivers the boxes and the application
*     does the drawing (this is the "the application owns the pixels"
*     integration),
*   - the stream is consumed by another system (a recorder, a vms, a
*     dashboard) that does its own annotation,
*   - the deployment measures the cost of the drawing: the same pipeline
*     with and without the osd gives the price of the drawing,
*   - the picture of the camera must be published BIT FOR BIT as it comes
*     from the decoder.
*
* HOW THE RAW STREAM IS ASKED FOR:
*
*     vpsdk::OsdConfig osd;
*     osd.enabled = false;       // <-- the osd node is NOT created at all
*
* the osd node is not created: the picture of the decoder goes straight to
* the encoder, and the encoder copies nothing (the picture stays in the
* memory of the device).
*
* THE DETECTIONS ARE STILL DELIVERED:
*
* the detections live in the SLOT of the model, and the watcher of the sdk
* reads the slots: they do not go through the osd.  the application
* therefore receives the boxes of the objects, and it is free to draw them
* wherever it wants.
*
* the osd of the configuration is NOT ignored: the model ids that the osd
* would draw are still validated (a model that does not exist is a
* mistake), and the boxes of the models that the camera does not watch are
* simply not drawn.
*
* usage:
*     ./bin/example_raw_stream --url rtsp://10.5.90.121:8554/cam11 \
*                               --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
*                               --labels ./models/model_zoo/vision/yolov8/coco.names \
*                               --seconds 30
* ############################################################################
*/

#include <atomic>
#include <chrono>
#include <cstring>
#include <optional>
#include <iostream>
#include <string>
#include <thread>

#include "vpsdk/vpsdk.h"

namespace {

    void print_usage() {
        std::cout << "usage: example_raw_stream [options]" << std::endl;
        std::cout << std::endl;
        std::cout << "  --url <url>       the rtsp url of the camera" << std::endl;
        std::cout << "  --model <path>    the onnx model of the detection" << std::endl;
        std::cout << "  --labels <path>   the labels of the classes" << std::endl;
        std::cout << "  --publish <path>  the path of the published stream (/live0)"
                  << std::endl;
        std::cout << "  --port <n>        the port of the rtsp server (9000)" << std::endl;
        std::cout << "  --seconds <n>     the duration of the run, 0 means forever"
                  << std::endl;
    }

    bool take_value(int argc, char** argv, int& i, std::string& value) {
        if (i + 1 >= argc) {
            return false;
        }
        value = argv[++i];
        return true;
    }

}

int main(int argc, char** argv) {
    std::string camera_url = "rtsp://10.5.90.121:8554/cam11";
    std::string model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    std::string publish_path = "/live0";
    int publish_port = 9000;
    int run_seconds = 0;

    for (int i = 1; i < argc; i++) {
        std::string value;
        if (std::strcmp(argv[i], "--url") == 0 && take_value(argc, argv, i, value)) {
            camera_url = value;
        }
        else if (std::strcmp(argv[i], "--model") == 0 && take_value(argc, argv, i, value)) {
            model_path = value;
        }
        else if (std::strcmp(argv[i], "--labels") == 0 && take_value(argc, argv, i, value)) {
            labels_path = value;
        }
        else if (std::strcmp(argv[i], "--publish") == 0 && take_value(argc, argv, i, value)) {
            publish_path = value;
        }
        else if (std::strcmp(argv[i], "--port") == 0 && take_value(argc, argv, i, value)) {
            publish_port = std::atoi(value.c_str());
        }
        else if (std::strcmp(argv[i], "--seconds") == 0 && take_value(argc, argv, i, value)) {
            run_seconds = std::atoi(value.c_str());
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

    std::cout << "=== the raw stream example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;

    // -------------------------------------------------------------------
    // 1. the configuration.
    // -------------------------------------------------------------------
    vpsdk::PipelineConfig config;

    vpsdk::CameraConfig camera;
    camera.channel = 0;
    camera.url = camera_url;
    camera.model_id = "yolo";
    camera.publish_path = publish_path;
    camera.publish_port = publish_port;
    config.cameras.push_back(camera);

    vpsdk::ModelConfig model;
    model.id = "yolo";
    model.model_path = model_path;
    model.labels_path = labels_path;
    model.input_width = 640;
    model.input_height = 640;
    model.batch_size = 0;
    model.execution_provider = "Spacemit";
    config.models.push_back(model);

    // -------------------------------------------------------------------
    // THE RAW STREAM: the osd node is NOT created.
    // -------------------------------------------------------------------
    //
    // the picture of the decoder goes straight to the encoder, and the
    // published stream is the picture of the camera, without any box.
    //
    // the detections are still delivered to the callback below: they live
    // in the slot of the model, and they do not go through the osd.
    config.osd.enabled = false;

    // -------------------------------------------------------------------
    // 2. the callback of the results: the application does the drawing.
    // -------------------------------------------------------------------
    std::atomic<uint64_t> total_detections {0};
    std::atomic<uint64_t> total_results {0};
    config.on_result = [&total_detections, &total_results](const vpsdk::FrameResult& result) {
        total_results.fetch_add(1);
        total_detections.fetch_add(result.detections.size());
        if (total_results.load() <= 5 || total_results.load() % 50 == 0) {
            std::cout << " [result] camera " << result.channel
                      << ", frame " << result.frame_index
                      << ", " << result.detections.size() << " object(s)"
                      << ", latency " << result.latency_us / 1000 << "ms";
            for (const auto& detection : result.detections) {
                std::cout << " [" << detection.label << " " << detection.score << "]";
            }
            std::cout << std::endl;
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

    std::cout << "the pipeline is running, the stream is published WITHOUT any drawing"
              << std::endl;

    // -------------------------------------------------------------------
    // 4. the life of the pipeline.
    // -------------------------------------------------------------------
    bool announced = false;
    const auto begin = std::chrono::steady_clock::now();
    uint64_t previous_results = 0;

    while (true) {
        std::this_thread::sleep_for(std::chrono::milliseconds(2000));

        const auto elapsed = std::chrono::duration_cast<std::chrono::seconds>(
            std::chrono::steady_clock::now() - begin).count();
        if (run_seconds > 0 && elapsed >= run_seconds) {
            break;
        }

        if (!announced) {
            const auto url = pipeline.stream_url(0);
            if (!url.empty()) {
                std::cout << "the stream is published at: " << url << std::endl;
                std::cout << "watch it with: ffplay -rtsp_transport tcp " << url << std::endl;
                std::cout << "(no box is drawn on it: the osd node is not created)"
                          << std::endl;
                announced = true;
            }
        }

        const auto status = pipeline.camera_status(0);
        const auto stats = pipeline.stats();
        const uint64_t results = total_results.load();
        std::cout << " [status] decoded " << status.decoded_frames
                  << " picture(s), " << status.decoder_errors << " decoder error(s)"
                  << ", " << status.reconnections << " reconnection(s)"
                  << " | detections " << total_detections.load()
                  << " | results/s " << ((results - previous_results) / 2)
                  << " | inference latency " << stats.detection_latency_ms << "ms"
                  << " | fill rate " << (stats.batch_fill_rate * 100.0) << "%"
                  << " | stream clients " << status.stream_clients
                  << std::endl;
        previous_results = results;
    }

    std::cout << std::endl;
    std::cout << pipeline.report() << std::endl;

    pipeline.stop();
    std::cout << "the pipeline is stopped" << std::endl;
    return 0;
}
