/*
* ############################################################################
* example_multi_camera.cpp
*
* SEVERAL cameras that SHARE the same model.
*
* ############################################################################
* WHAT IT SHOWS:
*
* this is the case that makes the npu fast, and it is the case that a
* third party integration gets RIGHT for free.
*
* the naive way of running several cameras is ONE SESSION PER CAMERA:
*
*     camera 0 -> session 0 -> 1 caller thread
*     camera 1 -> session 1 -> 1 caller thread
*     ...
*
* it works, but it is the WORST possible use of the npu:
*
*   - every session loads its own copy of the kernels in the npu,
*   - every session takes its own blocks of tcm (the pool of the board has
*     only eight of them),
*   - and, above all, EVERY CALLER THREAD SPINS while the npu computes.
*
* the measurements on the board (k3):
*
*     10 sessions of one model, 10 callers : 96.1 img/s, AI 91%, HOST 5.82 cores
*      1 session of one model, batch 5     : 103.3 img/s, AI 98%, HOST 1.00 core
*
* the throughput is the SAME and the host cpu is divided by five.
*
* the sdk does the RIGHT THING when the cameras declare the SAME model id:
* they share ONE session, the frames are merged into the batch axis of that
* session, and the results are routed back to the camera they belong to.
*
* the application writes NO core mask: the runtime allocates the cores of
* the npu by the WEIGHT of the models (the number of the cameras that watch
* them).
*
* usage:
*     ./bin/example_multi_camera --urls rtsp://a rtsp://b rtsp://c \
*                                 --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
*                                 --labels ./models/model_zoo/vision/yolov8/coco.names \
*                                 --batch 4 --seconds 30
*
* the flag --publish turns on the RELAY of every camera as an rtsp
* stream.  it is OFF by default, because the relay takes a dma buffer
* per camera on the npu, and the CMA of the board is the scarce
* resource: twelve cameras that are RELAYED do not fit in the CMA of
* a 512 MiB board (measured on 2026-12-07: the CMA falls to zero and
* two cameras cannot mount).  twelve cameras that are only DECODED are
* stable (171 MiB of CMA left, flat for 180 s).
* ############################################################################
*/

#include <atomic>
#include <chrono>
#include <cstring>
#include <cstdlib>
#include <optional>
#include <iostream>
#include <string>
#include <thread>
#include <vector>

#include "vpsdk/vpsdk.h"

namespace {

    void print_usage() {
        std::cout << "usage: example_multi_camera [options]" << std::endl;
        std::cout << std::endl;
        std::cout << "  --urls <url> <url> ...  the rtsp urls of the cameras" << std::endl;
        std::cout << "  --model <path>     the onnx model of the detection" << std::endl;
        std::cout << "  --labels <path>    the labels of the classes" << std::endl;
        std::cout << "  --batch <n>        the batch of the model (0 means AUTO)"
                  << std::endl;
        std::cout << "  --scale <pct>      scale the decoded picture (100 = the source,"
                  << std::endl;
        std::cout << "                     50 = half, auto = chosen from the capacity of"
                  << std::endl;
        std::cout << "                     the vpu).  the vpu shares its throughput between"
                  << std::endl;
        std::cout << "                     the decode and the encode, so a smaller picture"
                  << std::endl;
        std::cout << "                     is the first knob of a twelve camera deployment"
                  << std::endl;
        std::cout << "  --publish          publish every camera as an rtsp stream"
                  << std::endl;
        std::cout << "  --no-osd           do not draw the boxes on the published picture"
                  << std::endl;
        std::cout << "  --seconds <n>      the duration of the run, 0 means forever"
                  << std::endl;
        std::cout << "  --adaptive         the decoder chooses the rate of every camera from the"
                  << std::endl;
        std::cout << "  --adaptive-detection-only"
                  << std::endl;
        std::cout << "                     the adaptive rate drives only the DETECTION: the"
                  << std::endl;
        std::cout << "                     published video keeps the rate of the camera"
                  << std::endl;
        std::cout << "                     pressure of the vpu (a closed loop), instead of a fixed one"
                  << std::endl;
    }

}

int main(int argc, char** argv) {
    std::vector<std::string> urls;
    std::string model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    int batch_size = 0;
    // the scale of the decoded picture, in percent (0 = the source).
    //
    // THE DEFAULT IS "AUTO" WHEN SEVERAL CAMERAS ARE GIVEN, and it is the
    // MEASURED choice of this board: twelve 1080p cameras decode at about
    // 10 fps each at the full resolution, and at about 23 fps at the 60%
    // that the auto scale picks for them (the detector itself eats
    // 640x640, so the surplus of pixels costs the vpu and buys the
    // detector nothing).  a single camera keeps the full resolution: the
    // vpu is not shared there, and the picture is what the user asked for.
    //
    // the value is per camera, and an explicit --scale always wins.
    int output_scale = 0;
    bool output_scale_explicit = false;
    bool publish = false;
    // the adaptive rate is ON by default in the sdk (see
    // vp_mpp_vdec_node_config): the flags here OVERRIDE it explicitly,
    // with their opposite as well (--no-adaptive, --adaptive-video).
    int adaptive = -1;
    // the adaptive rate drives ONLY the detection, and the video keeps the
    // rate of the camera (see --adaptive-detection-only).
    int detection_only = -1;
    bool osd_enabled = true;
    // the mode of the drawing (see --osd-mode).
    std::string osd_mode;
    int run_seconds = 0;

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
        else if (std::strcmp(argv[i], "--publish") == 0) {
            publish = true;
        }
        else if (std::strcmp(argv[i], "--batch") == 0 && i + 1 < argc) {
            batch_size = std::atoi(argv[++i]);
        }
        else if (std::strcmp(argv[i], "--scale") == 0 && i + 1 < argc) {
            const char* const value = argv[++i];
            // "auto" asks the pipeline to choose (see
            // CameraConfig::output_scale_percent).
            output_scale = (std::strcmp(value, "auto") == 0) ? -1 : std::atoi(value);
            output_scale_explicit = true;
        }
        else if (std::strcmp(argv[i], "--seconds") == 0 && i + 1 < argc) {
            run_seconds = std::atoi(argv[++i]);
        }
        else if (std::strcmp(argv[i], "--adaptive") == 0) {
            adaptive = 1;
        }
        else if (std::strcmp(argv[i], "--no-adaptive") == 0) {
            adaptive = 0;
        }
        else if (std::strcmp(argv[i], "--adaptive-detection-only") == 0) {
            detection_only = 1;
        }
        else if (std::strcmp(argv[i], "--adaptive-video") == 0) {
            detection_only = 0;
        }
        else if (std::strcmp(argv[i], "--no-osd") == 0) {
            // the drawing of the boxes is turned off: the picture of the
            // decoder goes straight to the encoder.
            //
            // it is the lever of the DIAGNOSIS: it tells whether a stream
            // that does not play is the fault of the drawing or of the
            // encoders, and it is also what a deployment that only wants
            // the video uses.
            osd_enabled = false;
        }
        else if (std::strcmp(argv[i], "--osd-mode") == 0 && i + 1 < argc) {
            // the mode of the drawing (see vpsdk::DrawMode): it exists for
            // the MEASUREMENT of the cost of each generation.
            osd_mode = argv[++i];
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

    if (urls.empty()) {
        print_usage();
        return 1;
    }

    std::cout << "=== the multi camera example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;
    std::cout << " the cameras: " << urls.size() << std::endl;

    // -------------------------------------------------------------------
    // 1. the configuration.
    // -------------------------------------------------------------------
    //
    // THE KEY LINE: every camera declares the SAME model id ("yolo").
    //
    // it is the whole difference between N sessions and ONE: the runtime
    // shares the session, and the frames of the cameras are merged into the
    // batch axis of that session.
    vpsdk::PipelineConfig config;

    vpsdk::ModelConfig model;
    model.id = "yolo";
    model.model_path = model_path;
    model.labels_path = labels_path;
    model.input_width = 640;
    model.input_height = 640;
    model.batch_size = batch_size;
    model.execution_provider = "Spacemit";
    // the ids of the objects: the tracker runs before the results are
    // published, so that Detection::track_id is filled and the osd can draw
    // it ("#42 person 0.87").
    //
    // it is OFF by default in the sdk (the tracking costs cpu time per
    // frame), and the product NEEDS it: without it every label is the bare
    // class name, and the same person is a new object at every frame.
    model.enable_tracking = true;
    config.models.push_back(model);

    for (size_t i = 0; i < urls.size(); i++) {
        vpsdk::CameraConfig camera;
        camera.channel = static_cast<int>(i);
        camera.url = urls[i];
        camera.model_id = "yolo";
        // the publish is OPTIONAL: the flag --publish turns it on.  it
        // matters for the measurement: the encoder of the npu takes a
        // CMA block per camera, and the CMA of the board is the scarce
        // resource (512 MiB, and the decoders of the twelve streams take
        // most of it).  without the publish, the measurement is of the
        // PIPELINE alone; with it, it is of the pipeline AND of the
        // relay of the twelve streams.
        if (publish) {
            camera.publish_path = "/live" + std::to_string(i);
            camera.publish_port = 9000;
        }
        // the ADAPTIVE rate: the decoder converges on the highest rate that
        // the vpu sustains, instead of a number the application guesses.
        // -1 means "keep the default of the sdk".
        if (adaptive >= 0) {
            camera.adaptive_rate = adaptive != 0;
        }
        if (detection_only >= 0) {
            camera.adaptive_rate_detection_only = detection_only != 0;
        }
        // the automatic scale is the DEFAULT of a multi camera run (see the
        // note of output_scale): the vpu is shared, and the full resolution
        // costs three times the rate and buys the detector nothing.
        if (output_scale_explicit) {
            camera.output_scale_percent = output_scale;
        }
        else {
            camera.output_scale_percent = (urls.size() > 1) ? -1 : 0;
        }
        config.cameras.push_back(camera);
    }

    // the drawing of the boxes: it is turned off by --no-osd.
    config.osd.enabled = osd_enabled;

    // -------------------------------------------------------------------
    // the DEVICE paths of the drawing: they are the ones that keep the
    // picture on the board, and they are OFF in the deployment until now.
    //
    // they are exposed with the environment (the same shape as the other
    // knobs of the measurement) so that the two paths can be compared on
    // the board with ONE build:
    //
    //     VP_OSD_DEVICE_LABELS=0|1   the labels drawn by the device
    //     VP_OSD_V2D_MASK=0|1        the boxes drawn as an A8 mask
    // -------------------------------------------------------------------
    {
        const char* const labels = std::getenv("VP_OSD_DEVICE_LABELS");
        if (labels != nullptr && labels[0] != '\0') {
            config.osd.device_labels = std::atoi(labels) != 0;
        }
        const char* const mask = std::getenv("VP_OSD_V2D_MASK");
        if (mask != nullptr && mask[0] != '\0') {
            config.osd.v2d_mask_boxes = std::atoi(mask) != 0;
        }
        // the drawing ONCE per camera: the branches of the several streams
        // of a camera reuse the picture that its osd already drew.
        const char* const once = std::getenv("VP_OSD_DRAW_ONCE");
        if (once != nullptr && once[0] != '\0') {
            config.osd.draw_once_per_camera = std::atoi(once) != 0;
        }
        std::cout << "the osd: device labels " << (config.osd.device_labels ? "ON" : "OFF")
                  << ", v2d mask " << (config.osd.v2d_mask_boxes ? "ON" : "OFF")
                  << ", draw once per camera "
                  << (config.osd.draw_once_per_camera ? "ON" : "OFF")
                  << std::endl;
    }

    // the mode of the drawing: --osd-mode <overlay|device2d|zerocopy|inplace>.
    //
    // it exists for the MEASUREMENT: the modes differ in how the picture
    // of the decoder is written, and the cost of a mode is the cost of the
    // lease of the pixels (see vp_hw_osd_options).
    if (!osd_mode.empty()) {
        if (osd_mode == "overlay") {
            config.osd.draw_mode = vpsdk::OsdConfig::DrawMode::Overlay;
        }
        else if (osd_mode == "device2d") {
            config.osd.draw_mode = vpsdk::OsdConfig::DrawMode::Device2d;
        }
        else if (osd_mode == "zerocopy") {
            config.osd.draw_mode = vpsdk::OsdConfig::DrawMode::ZeroCopy;
        }
        else if (osd_mode == "inplace") {
            config.osd.draw_mode = vpsdk::OsdConfig::DrawMode::InPlace;
        }
        else {
            std::cerr << "unknown osd mode: " << osd_mode << std::endl;
            return 2;
        }
    }

    // -------------------------------------------------------------------
    // 2. the callback: it counts the detections PER CAMERA.
    // -------------------------------------------------------------------
    //
    // the callback of the results is called from the thread of the
    // detection: it must be quick.  the counters are ATOMIC for that
    // reason.
    std::atomic<uint64_t> total_results {0};

    config.on_result = [&total_results](const vpsdk::FrameResult& result) {
        total_results.fetch_add(1);
        (void)result;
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
                  << " | fill rate " << (stats.batch_fill_rate * 100.0) << "%"
                  << " | latency " << stats.detection_latency_ms << "ms"
                  << " | cycle " << static_cast<int>(stats.cycle_us) << "us"
                  << " (merge " << static_cast<int>(stats.merge_us)
                  << " blob " << static_cast<int>(stats.blob_us)
                  << " infer " << static_cast<int>(stats.infer_us)
                  << "/peak " << static_cast<int>(stats.peak_infer_us)
                  << " decode " << static_cast<int>(stats.decode_us) << ")"
                  << " | " << stats.model_count << " session(s) for "
                  << stats.camera_count << " camera(s)" << std::endl;

        for (const auto& status : pipeline.camera_statuses()) {
            // TWO DIFFERENT NUMBERS, AND THEY USED TO BE CONFUSED:
            //
            //   fps      is what the stream REALLY carries: it is measured
            //            on the encoder, so it is what a client receives.
            //   target   is what the adaptive loop ASKS for.  it is 0 when
            //            the loop is off, and it is an upper bound, not a
            //            promise: the source, the socket or the encoder may
            //            cap the stream far below it.
            //
            // the printed "rate" was the target, which read as if the
            // video ran at it -- and it printed 0 fps whenever the loop
            // was disabled, while the stream was perfectly fine.
            std::cout << "   camera " << status.channel
                      << ": decoded " << status.decoded_frames
                      << ", errors " << status.decoder_errors
                      << ", detections " << status.detections
                      << ", stream " << (status.stream_mounted ? "mounted" : "not mounted")
                      << ", clients " << status.stream_clients
                      << ", fps " << status.fps;
            if (status.adaptive_fps > 0.0) {
                std::cout << " (adaptive target " << status.adaptive_fps
                          << ", down " << status.adaptive_lowers
                          << ", up " << status.adaptive_raises << ")";
            }
            std::cout << std::endl;
        }
    }

    std::cout << std::endl;
    std::cout << pipeline.report() << std::endl;

    pipeline.stop();
    std::cout << "the pipeline is stopped" << std::endl;
    return 0;
}
