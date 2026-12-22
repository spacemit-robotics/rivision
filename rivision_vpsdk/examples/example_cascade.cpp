/*
* ############################################################################
* example_cascade.cpp
*
* a CASCADE: a SECONDARY model that eats the BOXES of a PRIMARY model.
*
* ############################################################################
* WHAT IT SHOWS:
*
* the classic two stage inference:
*
*     stage 1: a DETECTOR runs on the whole frame and finds the objects
*     stage 2: a CLASSIFIER runs on the CROP of every object and refines it
*
* the classical example is a vehicle detector followed by a vehicle colour
* classifier, or a person detector followed by a "wears a hat" attribute
* model.
*
* WHY IT IS USEFUL (the benefit is the COMPUTATION):
*
* the second stage only sees the objects that the first stage found, and it
* NEVER sees the background.  the work it does is proportional to the
* number of the objects, and NOT to the number of the pixels of the scene.
* a classifier that would have to scan the whole picture does not have to.
*
* THE CONFIGURATION:
*
*     vpsdk::ModelConfig detector;
*     detector.id = "detector";
*     detector.model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
*
*     vpsdk::ModelConfig colour;
*     colour.id = "colour";
*     colour.model_path = "./models/model_zoo/vision/resnet/classifier_ppresnet50.onnx";
*     colour.input_model = "detector";        // <-- THE CASCADE
*     colour.applies_to_class_ids = {2};       // the vehicles only
*     colour.crop_padding = 10;
*
* the field "input_model" is the WHOLE of the cascade: it says that the
* model "colour" eats the boxes of the model "detector".
*
* A NOTE ON THE MODELS OF THIS REPOSITORY:
*
* this repository has NO dedicated "vehicle colour" model: the only
* classifier it holds is the ImageNet one (classifier_ppresnet50.onnx,
* 224x224, 1000 classes).  the example therefore runs a CASCADE whose
* SECOND STAGE IS AN IMAGENET CLASSIFIER, and the verdicts it produces are
* therefore NOT car colours: they are ImageNet classes, and they are
* meaningless for a vehicle.
*
* it does not matter for the demonstration: what is exercised here is the
* MECHANISM of the cascade (the boxes are cropped, the second stage runs on
* the crops, the secondary labels come back to the application and the osd
* draws them), not the accuracy of a classifier.
*
* a real deployment replaces the second stage with a model that answers the
* question it asks ("the colour of the vehicle", "does the person wear a
* hat", "the licence plate of the truck"), and NOTHING else in the
* configuration changes: only the model_path, the input size and the
* labels.
*
* the input size of the second stage is NOT taken from the configuration:
* the node reads the REAL shape of the MODEL FILE (the handle of the
* session), and the value that the application declares is only a fallback.
* a mismatch used to kill the process with a std::terminate from inside
* the provider of the npu.
*
* THE RESULT:
*
* the secondary labels are APPENDED to the detections of the primary
* model.  they are the "secondary_class_ids", the "secondary_scores" and
* the "secondary_labels" of a vpsdk::Detection.  the osd draws them next
* to the label of the primary model.
*
* IT DOES NOT SLOW THE VIDEO DOWN:
*
* the cascade is a CONSUMER of the results of the detector, and not a node
* of the frame path: the frame of the camera never waits for the second
* stage.  the price is a LATENCY: the verdicts of the second stage arrive
* one stage later than the boxes of the first one.
*
* usage:
*     ./bin/example_cascade --url rtsp://a \
*                          --detector ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
*                          --classifier ./models/vehicle_colour.onnx \
*                          --labels ./models/model_zoo/vision/yolov8/coco.names \
*                          --seconds 30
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

void print_usage() {
    std::cout << "usage: example_cascade [options]" << std::endl;
    std::cout << std::endl;
    std::cout << "  --url <url>         the rtsp url of the camera" << std::endl;
    std::cout << "  --detector <path>   the onnx model of the DETECTION"
              << std::endl;
    std::cout << "  --classifier <path> the onnx model of the CLASSIFICATION"
              << std::endl;
    std::cout << "  --classifier-labels <path> the labels of the classifier"
              << std::endl;
    std::cout << "  --labels <path>     the labels of the classes" << std::endl;
    std::cout << "  --class-ids <ids>   the classes the second stage watches"
              << std::endl;
    std::cout << "  --seconds <n>       the duration of the run, 0 means forever"
              << std::endl;
}

} // namespace

int main(int argc, char** argv) {
    std::string url = "rtsp://127.0.0.1/live0";
    std::string detector_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string classifier_path = "./models/model_zoo/vision/resnet/classifier_ppresnet50.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    std::string classifier_labels_path = "./models/model_zoo/vision/resnet/imagenet_classes.txt";
    // the classes the SECOND stage watches.
    //
    // the default is the class 2 of the coco (the vehicles): it is the
    // point of the "applies_to_class_ids" option, and it is what the
    // header of this file describes.  an empty list means "EVERY class",
    // and the second stage then runs on every object that the first stage
    // found.
    std::string class_ids = "2";
    int run_seconds = 30;

    for (int i = 1; i < argc; i++) {
        if (std::strcmp(argv[i], "--url") == 0 && i + 1 < argc) {
            url = argv[++i];
        }
        else if (std::strcmp(argv[i], "--detector") == 0 && i + 1 < argc) {
            detector_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--classifier") == 0 && i + 1 < argc) {
            classifier_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--classifier-labels") == 0 && i + 1 < argc) {
            classifier_labels_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--labels") == 0 && i + 1 < argc) {
            labels_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--class-ids") == 0 && i + 1 < argc) {
            class_ids = argv[++i];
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

    std::cout << "=== the cascade example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;

    // -------------------------------------------------------------------
    // 1. the configuration.
    // -------------------------------------------------------------------
    vpsdk::PipelineConfig config;

    // -------------------------------------------------------------------
    // the PRIMARY model: it watches the video and it finds the objects.
    // -------------------------------------------------------------------
    vpsdk::ModelConfig detector;
    detector.id = "detector";
    detector.model_path = detector_path;
    detector.labels_path = labels_path;
    detector.input_width = 640;
    detector.input_height = 640;
    detector.batch_size = 1;
    detector.execution_provider = "Spacemit";
    config.models.push_back(detector);

    // -------------------------------------------------------------------
    // the SECONDARY model: it eats the boxes of the primary one.
    // -------------------------------------------------------------------
    vpsdk::ModelConfig classifier;
    classifier.id = "colour";
    classifier.model_path = classifier_path;
    classifier.labels_path = classifier_labels_path;
    classifier.input_width = 224;
    classifier.input_height = 224;
    classifier.batch_size = 1;
    classifier.execution_provider = "Spacemit";
    // -------------------------------------------------------------------
    // THE CASCADE: the model eats the boxes of the other one.
    // -------------------------------------------------------------------
    classifier.input_model = "detector";
    // the objects that are TOO SMALL are not classified: the crop of a
    // tiny box is a few pixels, and the inference on it is a pure waste of
    // the npu.
    classifier.min_box_width = 32;
    classifier.min_box_height = 32;
    // the padding of the crop: the object is often bigger than the box.
    classifier.crop_padding = 10;

    // the classes the second stage watches: an EMPTY list means "every
    // class".  here, only the vehicles (the class 2 of the coco).
    {
        std::string token;
        for (size_t p = 0; p <= class_ids.size(); p++) {
            if (p == class_ids.size() || class_ids[p] == ',') {
                if (!token.empty()) {
                    classifier.applies_to_class_ids.push_back(std::atoi(token.c_str()));
                    token.clear();
                }
            }
            else {
                token += class_ids[p];
            }
        }
    }
    config.models.push_back(classifier);

    // -------------------------------------------------------------------
    // the camera: it watches the PRIMARY model only.  a camera never
    // watches a cascade: the cascade is not fed by the video.
    // -------------------------------------------------------------------
    vpsdk::CameraConfig camera;
    camera.channel = 0;
    camera.url = url;
    camera.model_id = "detector";
    camera.publish_path = "/live0";
    camera.publish_port = 9000;
    config.cameras.push_back(camera);

    // -------------------------------------------------------------------
    // 2. the callback: the secondary labels are APPENDED to the detections
    // of the primary model.
    // -------------------------------------------------------------------
    std::atomic<uint64_t> total_results {0};
    std::atomic<uint64_t> enriched_results {0};
    std::atomic<uint64_t> total_boxes {0};
    std::atomic<uint64_t> classified_boxes {0};

    config.on_result = [&total_results, &enriched_results,
                         &total_boxes, &classified_boxes](
            const vpsdk::FrameResult& result) {
        total_results.fetch_add(1);
        for (const auto& detection : result.detections) {
            total_boxes.fetch_add(1);
            if (!detection.secondary_labels.empty()) {
                classified_boxes.fetch_add(1);
            }
        }
        // a result that carries a secondary label is the RE-PUBLICATION of
        // a frame: the cascade enriched it after the primary stage.
        bool enriched = false;
        for (const auto& detection : result.detections) {
            if (!detection.secondary_labels.empty()) {
                enriched = true;
                break;
            }
        }
        if (enriched) {
            enriched_results.fetch_add(1);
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
                  << " | enriched " << enriched_results.load()
                  << " | boxes " << total_boxes.load()
                  << " | classified " << classified_boxes.load()
                  << " | latency " << stats.detection_latency_ms << "ms"
                  << std::endl;
    }

    // -------------------------------------------------------------------
    // 4. the report: it shows the counters of the cascade (the number of
    // the runs, the number of the boxes that were classified, the number
    // of the offers that were refused because the queue was full).
    // -------------------------------------------------------------------
    std::cout << "\n" << pipeline.report() << std::endl;

    std::cout << "the pipeline is stopped" << std::endl;
    return 0;
}
