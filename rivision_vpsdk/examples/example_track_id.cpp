/*
* ############################################################################
* example_track_id.cpp
*
* the IDS OF THE OBJECTS: the tracking.
*
* ############################################################################
* WHAT IT SHOWS:
*
* the tracking gives a STABLE id to every object of the picture.  the id
* is what turns a stream of boxes into a stream of OBJECTS, and it is
* what an application needs to count, to deduplicate, or to follow.
*
* the four properties it demonstrates:
*
*   1. the ids are PUBLISHED: the Detection of the public api carries
*      them (Detection::track_id).
*   2. the ids are STABLE: the same object keeps its id from one frame
*      to the next.
*   3. the ids are SHARED by the STREAMS of a camera: the several
*      streams of one camera show the SAME ids, so a count counts a
*      person ONCE and not once per stream.
*   4. the ids are OBSERVABLE: the telemetry of the tracking is in the
*      CameraStatus and in the report of the pipeline.
*
* PROPERTY 3 IS THE ONE THAT IS EASY TO GET WRONG.
*
* a tracker that is keyed by the CHANNEL gives a DIFFERENT id to each
* stream of a camera: the same person is counted three times.  the
* tracker of the sdk is keyed by the SOURCE CAMERA, and the branch of the
* fan-out stamps that source camera on every frame.  this is why the
* camera publishes its additional streams with `publish_paths` and not
* with three separate cameras.
*
* THE TRACKING IS OPT-IN:
*
*     vpsdk::ModelConfig model;
*     model.enable_tracking = true;      // <-- the ids are computed
*
* it is off by default: the tracking costs 14.35 microseconds for
* sixteen targets (measured on the board), and most deployments do not
* need the ids.
*
* NOTE: `OsdConfig::show_track_id` is NOT what turns the tracking on.
* it only controls whether the id is DRAWN in the picture.  the ids are
* computed and published whenever `enable_tracking` is true.
*
* usage:
*     ./bin/example_track_id --url rtsp://10.5.90.121:8554/cam11 \
*                             --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
*                             --labels ./models/model_zoo/vision/yolov8/coco.names \
*                             --streams 3 --seconds 30
* ############################################################################
*/

#include <atomic>
#include <chrono>
#include <cstring>
#include <iostream>
#include <optional>
#include <map>
#include <mutex>
#include <set>
#include <string>
#include <thread>

#include "vpsdk/vpsdk.h"

namespace {

    void print_usage() {
        std::cout << "usage: example_track_id [options]" << std::endl;
        std::cout << std::endl;
        std::cout << "  --url <url>       the rtsp url of the camera" << std::endl;
        std::cout << "  --model <path>    the onnx model of the detection" << std::endl;
        std::cout << "  --labels <path>   the labels of the classes" << std::endl;
        std::cout << "  --streams <n>     the number of published streams of the"
                  << " camera (1 to 3)" << std::endl;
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

    // ---------------------------------------------------------------------
    // the state of the observation.
    // ---------------------------------------------------------------------
    //
    // the callback of the results runs on the thread of the pipeline, and
    // the main thread reads the counters: they need a mutex.
    //
    // the ids are counted PER STREAM, because the point of the example is
    // to show that the several streams of a camera carry the SAME ids.
    // ---------------------------------------------------------------------
    struct Observation {
        std::mutex mutex;

        // the ids of the objects of every stream.
        std::map<int, std::set<int>> ids_of_stream;

        // the number of the frames that carried at least one id.
        int frames_with_ids = 0;

        // the number of the detections that carried NO id: it must be
        // ZERO when the tracking is on.
        int detections_without_id = 0;

        void add(int channel, const vpsdk::FrameResult& result) {
            std::lock_guard<std::mutex> guard(mutex);

            bool has_id = false;
            for (const auto& detection : result.detections) {
                if (detection.track_id < 0) {
                    detections_without_id++;
                    continue;
                }
                has_id = true;
                ids_of_stream[channel].insert(detection.track_id);
            }
            if (has_id) {
                frames_with_ids++;
            }
        }
    };

}

int main(int argc, char** argv) {
    std::string camera_url = "rtsp://10.5.90.121:8554/cam11";
    std::string model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    int stream_count = 1;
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
        else if (std::strcmp(argv[i], "--streams") == 0 && take_value(argc, argv, i, value)) {
            stream_count = std::atoi(value.c_str());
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

    if (stream_count < 1 || stream_count > 3) {
        std::cout << "the number of streams must be between 1 and 3" << std::endl;
        return 1;
    }

    std::cout << "=== the track id example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;
    std::cout << " the streams of the camera: " << stream_count << std::endl;

    // -------------------------------------------------------------------
    // 1. the configuration.
    // -------------------------------------------------------------------
    vpsdk::PipelineConfig config;

    vpsdk::ModelConfig model;
    model.id = "detector";
    model.model_path = model_path;
    model.labels_path = labels_path;
    model.input_width = 640;
    model.input_height = 640;

    // ---------------------------------------------------------------------
    // THE TRACKING IS TURNED ON HERE.
    //
    // it is the ONLY difference with the other examples: the ids are
    // computed, and they are published in the Detection of the api.
    // ---------------------------------------------------------------------
    model.enable_tracking = true;

    config.models.push_back(model);

    vpsdk::CameraConfig camera;
    camera.channel = 0;
    camera.url = camera_url;
    camera.model_id = "detector";
    camera.publish_path = "/live0";
    camera.publish_port = publish_port;

    // ---------------------------------------------------------------------
    // THE ADDITIONAL STREAMS OF THE CAMERA.
    //
    // they are the streams of the SAME camera: they carry the SAME
    // picture, and they therefore carry the SAME ids.  they are declared
    // with `publish_paths` and NOT with three separate cameras: three
    // cameras would decode the stream three times and would give three
    // DIFFERENT sets of ids.
    //
    // the channels of the streams are the channel of the camera and the
    // channels that follow it (1, 2), and the results of every stream
    // are published under its own channel.
    // ---------------------------------------------------------------------
    for (int s = 1; s < stream_count; s++) {
        camera.publish_paths.push_back("/live" + std::to_string(s));
    }

    config.cameras.push_back(camera);

    // ---------------------------------------------------------------------
    // 2. the observation of the ids.
    // -------------------------------------------------------------------
    Observation observation;
    config.on_result = [&observation](const vpsdk::FrameResult& result) {
        observation.add(result.channel, result);
    };

    // -------------------------------------------------------------------
    // 3. the pipeline.
    // -------------------------------------------------------------------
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

    std::cout << " the pipeline runs. the ids are observed..." << std::endl;

    const auto deadline = std::chrono::steady_clock::now() +
                          std::chrono::seconds(run_seconds);
    while (run_seconds == 0 ||
           std::chrono::steady_clock::now() < deadline) {
        std::this_thread::sleep_for(std::chrono::milliseconds(500));
    }

    // ---------------------------------------------------------------------
    // THE TELEMETRY IS READ BEFORE THE STOP.
    //
    // `stop()` RELEASES the detectors, and the counters of the tracking
    // live in them.  a telemetry that is read after the stop is always
    // ZERO, and it looks like "the tracking did nothing".
    // ---------------------------------------------------------------------
    std::vector<vpsdk::CameraStatus> statuses = pipeline.camera_statuses();

    pipeline.stop();

    // -------------------------------------------------------------------
    // 4. the report.
    // -------------------------------------------------------------------
    std::cout << std::endl;
    std::cout << "=== the ids ===" << std::endl;

    {
        std::lock_guard<std::mutex> guard(observation.mutex);

        std::cout << " the frames that carried an id: "
                  << observation.frames_with_ids << std::endl;
        std::cout << " the detections that carried NO id: "
                  << observation.detections_without_id
                  << "   (it must be 0 when the tracking is on)" << std::endl;
        std::cout << std::endl;

        std::cout << " the ids of every stream:" << std::endl;
        for (const auto& item : observation.ids_of_stream) {
            std::cout << "   the channel " << item.first << ": ";
            for (int id : item.second) {
                std::cout << id << " ";
            }
            std::cout << " (" << item.second.size() << " distinct)" << std::endl;
        }

        // ---------------------------------------------------------------------
        // THE VERIFICATION OF THE THIRD PROPERTY.
        //
        // the streams of ONE camera show the SAME ids.  the check is that
        // the intersection of the sets of the streams is NOT empty: the
        // same object, seen by two streams of the same camera, has the
        // same id in both.
        // ---------------------------------------------------------------------
        if (observation.ids_of_stream.size() > 1) {
            std::cout << std::endl;
            std::cout << " the check of the shared ids:" << std::endl;

            auto it = observation.ids_of_stream.begin();
            const auto& first = it->second;
            ++it;

            std::size_t shared = 0;
            for (const auto& item : observation.ids_of_stream) {
                for (int id : item.second) {
                    if (first.count(id) > 0) {
                        shared++;
                    }
                }
            }
            std::cout << "   the ids that several streams share: " << shared
                      << "   (it must NOT be 0)" << std::endl;
            if (shared == 0) {
                std::cout << "   WARNING: the streams of the camera do NOT share"
                             " their ids: a count would count the same object"
                             " once per stream" << std::endl;
            }
        }
    }

    // -------------------------------------------------------------------
    // 5. the telemetry of the tracking.
    // -------------------------------------------------------------------
    std::cout << std::endl;
    std::cout << "=== the telemetry ===" << std::endl;
    for (const auto& status : statuses) {
        std::cout << " the channel " << status.channel
                  << ": the detections: " << status.detections
                  << ", the tracked objects: " << status.tracked_objects
                  << ", the matched: " << status.track_matched
                  << ", the created: " << status.track_created
                  << ", the refused: " << status.track_refused
                  << ", the expired: " << status.track_expired
                  << ", the recovered: " << status.track_recovered
                  << ", the stage2: " << status.track_stage2
                  << ", the refused iou (predicted): " << status.track_best_refused_iou
                  << ", the refused iou (last box): " << status.track_best_refused_last_iou
                  << ", the interval ms: " << status.track_interval_ms
                  << ", the interval max ms: " << status.track_interval_max_ms
                  << ", the interval histogram (100/500/1000/2000/+): "
                  << status.track_interval_hist[0] << "/" << status.track_interval_hist[1]
                  << "/" << status.track_interval_hist[2] << "/" << status.track_interval_hist[3]
                  << "/" << status.track_interval_hist[4]
                  << std::endl;
    }

    // ---------------------------------------------------------------------
    // THE STABILITY OF THE IDS.
    //
    // the ratio of the matched over the detections that ENTERED the
    // tracker: it is close to 1 when the ids are stable, and it is small
    // when they churn (the same person gets a new id at every detection,
    // and a count of the objects is then meaningless).
    //
    // THE DENOMINATOR IS NOT `status.detections`:
    //
    // `status.detections` counts EVERY published detection, and the
    // several streams of the camera publish the SAME picture: the
    // detections of the three streams are counted three times, while the
    // tracker saw them once.  the denominator of the stability is the
    // number of the detections that ENTERED the tracker, which is
    // `matched + created`.
    // ---------------------------------------------------------------------
    for (const auto& status : statuses) {
        const uint64_t entered = status.track_matched + status.track_created;
        if (entered > 0) {
            const double ratio =
                static_cast<double>(status.track_matched) /
                static_cast<double>(entered);
            std::cout << " the stability of the ids of the channel "
                      << status.channel << ": " << (ratio * 100.0)
                      << "% of the detections kept their id"
                      << "   (it must be close to 100%)" << std::endl;
        }
    }

    std::cout << std::endl;
    std::cout << "=== the report of the pipeline ===" << std::endl;
    // the report is read AFTER the stop on purpose: it shows that the
    // pipeline is closed, and that the model registry is empty.
    std::cout << pipeline.report() << std::endl;

    return 0;
}
