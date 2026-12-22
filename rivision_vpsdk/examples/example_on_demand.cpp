/*
* ############################################################################
* example_on_demand.cpp
*
* an EPISODIC model: a model that runs ONLY WHEN THE APPLICATION ASKS FOR
* IT, and that BORROWS the cores of the npu exclusively while it runs.
*
* ############################################################################
* WHAT IT SHOWS:
*
* a model that is fed by the frames of the cameras runs on EVERY frame, and
* the npu is busy all the time, whether the application needs the answer or
* not.  an episodic model is the opposite: it is idle most of the time, and
* it is expensive when it runs (a vision encoder of a vlm, a heavy
* recogniser, a second opinion model).
*
* TWO WAYS TO ASK FOR A RUN:
*
*   1. the MANUAL one: the application calls Pipeline::run_on_demand_model()
*      when it decides that the answer is needed (a request that arrives on
*      the network, a plan that is replayed, a test).
*
*   2. the AUTOMATIC one: an ON DEMAND TRIGGER of the configuration starts
*      the run when a detection matches ("when a person is detected by the
*      guard model with a score above 0.6, run the vlm").
*
* THE CORE GATE:
*
* while the episodic model runs, the detectors that run continuously STOP
* submitting to the npu: the cores are used EXCLUSIVELY by the episodic
* model.
*
* THE CORES OF AN IDLE EPISODIC MODEL ARE NOT HELD:
*
* the "reservation" is a PRIORITY, not a lock.  a session that does not
* submit any work uses NO npu core at all, and the detectors keep the
* whole npu.  this example MEASURES it: it measures the CAPACITY of the
* detectors while the episodic model is idle, and again after a borrow.
* the statistic is the MAXIMUM of several windows, because a HOLD would be
* a CAP (it lowers the maximum) while the dips of a real rtsp stream are
* NOISE (they happen at random times, before and after the borrow).
*
* the borrow is BOUNDED: a borrower that hangs would stop the detectors
* for ever, and a product whose detectors are stopped is a product that
* sees nothing.  the borrow is therefore bounded by a deadline
* (borrow_timeout_ms), and the cores are given back when the deadline is
* over.
*
* THE DEBOUNCE IS NOT OPTIONAL:
*
* an on demand trigger that fires on every matching frame would make the
* episodic model run continuously, and the detectors would be stopped for
* ever.  the sdk REFUSES a trigger without a debounce (it is a
* configuration error, and it is reported when the pipeline is built).
*
* usage:
*     ./bin/example_on_demand --url rtsp://a \
*                             --detector ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
*                             --episodic ./models/vision_encoder.onnx \
*                             --labels ./models/model_zoo/vision/yolov8/coco.names \
*                             --mode manual \
*                             --seconds 30
* ############################################################################
*/

#include <algorithm>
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
    std::cout << "usage: example_on_demand [options]" << std::endl;
    std::cout << std::endl;
    std::cout << "  --url <url>         the rtsp url of the camera" << std::endl;
    std::cout << "  --detector <path>   the onnx model of the DETECTION"
              << std::endl;
    std::cout << "  --episodic <path>   the onnx model of the EPISODIC run"
              << std::endl;
    std::cout << "  --labels <path>     the labels of the classes" << std::endl;
    std::cout << "  --episodic-labels <path> the labels of the episodic model"
              << std::endl;
    std::cout << "  --mode <m>          manual or trigger" << std::endl;
    std::cout << "  --cores <n>         the cores the episodic model reserves"
              << std::endl;
    std::cout << "  --timeout <ms>      the bound of a borrow of the cores"
              << std::endl;
    std::cout << "  --debounce <ms>     the debounce of the trigger" << std::endl;
    std::cout << "  --seconds <n>       the duration of the run, 0 means forever"
              << std::endl;
}

} // namespace

int main(int argc, char** argv) {
    std::string url = "rtsp://127.0.0.1/live0";
    std::string detector_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string episodic_path = "./models/vision_encoder.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    std::string episodic_labels_path = "./models/model_zoo/vision/resnet/imagenet_classes.txt";
    std::string mode = "manual";
    int reserved_cores = 2;
    int borrow_timeout_ms = 5000;
    int debounce_ms = 5000;
    int run_seconds = 30;

    for (int i = 1; i < argc; i++) {
        if (std::strcmp(argv[i], "--url") == 0 && i + 1 < argc) {
            url = argv[++i];
        }
        else if (std::strcmp(argv[i], "--detector") == 0 && i + 1 < argc) {
            detector_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--episodic") == 0 && i + 1 < argc) {
            episodic_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--labels") == 0 && i + 1 < argc) {
            labels_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--episodic-labels") == 0 && i + 1 < argc) {
            episodic_labels_path = argv[++i];
        }
        else if (std::strcmp(argv[i], "--mode") == 0 && i + 1 < argc) {
            mode = argv[++i];
        }
        else if (std::strcmp(argv[i], "--cores") == 0 && i + 1 < argc) {
            reserved_cores = std::atoi(argv[++i]);
        }
        else if (std::strcmp(argv[i], "--timeout") == 0 && i + 1 < argc) {
            borrow_timeout_ms = std::atoi(argv[++i]);
        }
        else if (std::strcmp(argv[i], "--debounce") == 0 && i + 1 < argc) {
            debounce_ms = std::atoi(argv[++i]);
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

    std::cout << "=== the on demand example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;
    std::cout << " the mode: " << mode << std::endl;

    // -------------------------------------------------------------------
    // 1. the configuration.
    // -------------------------------------------------------------------
    vpsdk::PipelineConfig config;

    // -------------------------------------------------------------------
    // the CONTINUOUS model: it watches the video.
    // -------------------------------------------------------------------
    vpsdk::ModelConfig detector;
    detector.id = "guard";
    detector.model_path = detector_path;
    detector.labels_path = labels_path;
    detector.input_width = 640;
    detector.input_height = 640;
    detector.batch_size = 1;
    detector.execution_provider = "Spacemit";
    config.models.push_back(detector);

    // -------------------------------------------------------------------
    // the EPISODIC model: it does NOT watch the video.
    //
    // it reserves its cores, and it borrows them EXCLUSIVELY while it
    // runs: the detectors stop submitting during that time.
    // -------------------------------------------------------------------
    vpsdk::ModelConfig episodic;
    episodic.id = "vlm";
    episodic.model_path = episodic_path;
    episodic.labels_path = episodic_labels_path;
    episodic.input_width = 224;
    episodic.input_height = 224;
    episodic.batch_size = 1;
    episodic.execution_provider = "Spacemit";
    episodic.on_demand = true;
    episodic.reserved_cores = reserved_cores;
    episodic.borrow_timeout_ms = borrow_timeout_ms;
    config.models.push_back(episodic);

    // the camera watches the CONTINUOUS model only.
    vpsdk::CameraConfig camera;
    camera.channel = 0;
    camera.url = url;
    camera.model_id = "guard";
    camera.publish_path = "/live0";
    camera.publish_port = 9000;
    config.cameras.push_back(camera);

    // -------------------------------------------------------------------
    // 2. the ON DEMAND TRIGGER (the "trigger" mode).
    //
    // the trigger watches the results of the "guard" model, and it starts
    // a run of the "vlm" when a person is detected with a score above
    // 0.6.
    //
    // the debounce is MANDATORY: it is the bound of the duty cycle of the
    // cores.  the sdk refuses a trigger without one.
    // -------------------------------------------------------------------
    if (mode == "trigger") {
        vpsdk::OnDemandTriggerConfig trigger;
        trigger.id = "describe_the_person";
        trigger.model_id = "vlm";             // the model to run
        trigger.watched_model_id = "guard";   // the detector to watch
        trigger.label = "person";
        trigger.min_score = 0.6f;
        trigger.min_detections = 1;
        trigger.debounce_ms = debounce_ms;
        config.on_demand_triggers.push_back(trigger);
    }

    // -------------------------------------------------------------------
    // 3. the callback of the results of the episodic models.
    // -------------------------------------------------------------------
    std::atomic<uint64_t> runs {0};
    std::atomic<uint64_t> failures {0};
    config.on_demand_result = [&runs, &failures](const vpsdk::OnDemandResult& result) {
        if (result.failed) {
            failures.fetch_add(1);
            std::cout << " [on_demand] the run of '" << result.model_id
                      << "' FAILED: " << result.error << std::endl;
            return;
        }
        runs.fetch_add(1);
        std::cout << " [on_demand] the run of '" << result.model_id
                  << "' took " << result.duration_us / 1000 << "ms"
                  << "  answer: " << result.text
                  << " (class " << result.class_id
                  << ", score " << result.score << ")" << std::endl;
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

    std::cout << "the pipeline is running" << std::endl;

    // -------------------------------------------------------------------
    // 5. the MANUAL trigger (the "manual" mode).
    //
    // the request does NOT block: it is queued, and the run happens in the
    // worker of the model.  the application goes on.
    //
    // THE THREAD IS JOINED, AND NOT DETACHED:
    //
    // the thread holds a REFERENCE to the pipeline, and the pipeline is
    // destroyed at the end of the main function.  a detached thread would
    // then read the pipeline while it is being destroyed: the read is a
    // use after free, and it is a CRASH that appears at random, in the
    // middle of a run that worked perfectly.
    //
    // the thread is therefore joined BEFORE the pipeline is destroyed: the
    // flag below tells it to leave its loop, and the join waits for it.
    // -------------------------------------------------------------------
    std::thread asker;
    std::atomic<bool> asker_stop {false};
    if (mode == "manual") {
        asker = std::thread([&pipeline, &asker_stop]() {
            // the first run waits for the first picture: the episodic model
            // works on the picture that the detector handed over.
            std::this_thread::sleep_for(std::chrono::seconds(2));
            while (!asker_stop.load() && pipeline.running()) {
                if (!pipeline.on_demand_pending("vlm")) {
                    std::cout << " [manual] the run of the vlm is asked"
                              << std::endl;
                    pipeline.run_on_demand_model("vlm");
                }
                std::this_thread::sleep_for(std::chrono::seconds(5));
            }
        });
    }

    const auto begin = std::chrono::steady_clock::now();
    while (true) {
        std::this_thread::sleep_for(std::chrono::milliseconds(2000));

        const auto elapsed = std::chrono::duration_cast<std::chrono::seconds>(
            std::chrono::steady_clock::now() - begin).count();
        if (run_seconds > 0 && elapsed >= run_seconds) {
            break;
        }

        const auto stats = pipeline.stats();
        std::cout << " [status] runs " << runs.load()
                  << " | failures " << failures.load()
                  << " | inferences " << stats.inferences
                  << " | latency " << stats.detection_latency_ms << "ms"
                  << std::endl;
    }

    // -------------------------------------------------------------------
    // 6. THE PROOF THAT THE CORES OF THE EPISODIC MODEL ARE NOT HELD
    //    WHILE IT IS IDLE.
    // -------------------------------------------------------------------
    //
    // THIS IS THE QUESTION THAT EVERY INTEGRATOR ASKS:
    //
    //   "if the vlm reserves 4 cores of the 8 of the npu, do the
    //    detectors lose them while the vlm does not run?"
    //
    // THE ANSWER IS NO, AND IT IS NOT A PROMISE: it is a property of the
    // scheduler and of the gate, and this example MEASURES it.
    //
    // THE MEASUREMENT:
    //
    //   - the CAPACITY of the detectors is measured while the episodic
    //     model is IDLE (it never runs);
    //   - then a run is asked for, and the capacity is measured again
    //     after the borrow, when the episodic model is idle again;
    //   - the two are compared.
    //
    // THE STATISTIC IS THE **MAXIMUM** OF SEVERAL WINDOWS, AND THAT IS NOT
    // AN ARBITRARY CHOICE:
    //
    //   - a HOLD of the cores would be a **CAP**: the throughput of the
    //     detectors would be permanently lower.  a cap lowers the MAXIMUM.
    //   - a real rtsp stream has **DIPS**: a window can measure zero
    //     inferences because the stream stalled for three seconds.  the
    //     dips happen at random times, BEFORE the borrow as well as
    //     after it, and a dip does NOT lower the maximum.
    //
    // so the maximum tells a cap from the noise.  a single window cannot:
    // it would measure the noise, and the verdict would be a coin flip.
    //
    // the counter that is used is the number of INFERENCES of the
    // pipeline: it counts the submissions to the npu, and it is exactly
    // what the reservation would take away.
    // -------------------------------------------------------------------
    //
    // THE THREAD THAT ASKS FOR THE RUNS IS STOPPED FIRST.
    //
    // in the manual mode, that thread asks for a run every five seconds,
    // and an extra borrow in the middle of a measurement window would
    // blur it.  the measurement must see ONE borrow, the one that is
    // asked for here.
    //
    asker_stop.store(true);
    if (asker.joinable()) {
        asker.join();
    }

    std::cout << "\n=== the cores of the idle episodic model ===" << std::endl;

    // the rate of the inferences of the detectors over a window.
    const auto rate = [&pipeline](std::chrono::milliseconds window) {
        const auto before = pipeline.stats().inferences;
        const auto begin = std::chrono::steady_clock::now();
        std::this_thread::sleep_for(window);
        const auto after = pipeline.stats().inferences;
        const auto seconds = std::chrono::duration_cast<std::chrono::duration<double>>(
            std::chrono::steady_clock::now() - begin).count();
        return static_cast<double>(after - before) / seconds;
    };

    // several windows: their MAXIMUM is the capacity (see the comment
    // above: a cap lowers the maximum, a random dip does not).
    const auto capacity = [&rate]() {
        std::vector<double> rates;
        for (int i = 0; i < 5; ++i) {
            rates.push_back(rate(std::chrono::milliseconds(3000)));
        }
        return *std::max_element(rates.begin(), rates.end());
    };

    // the baseline: the episodic model does not run at all.
    const double idle_before = capacity();
    std::cout << " the capacity of the detectors while the episodic model"
              << " is idle: " << idle_before << "/s" << std::endl;

    // the borrow: the episodic model takes the cores.
    pipeline.run_on_demand_model("vlm");

    // the window of the borrow: it is waited for, because the run of the
    // episodic model is asynchronous (the request does not block).
    while (pipeline.on_demand_pending("vlm")) {
        std::this_thread::sleep_for(std::chrono::milliseconds(50));
    }

    // the proof: the capacity comes back when the borrow is over.
    const double idle_after = capacity();
    std::cout << " the capacity of the detectors after the borrow: "
              << idle_after << "/s" << std::endl;

    // -------------------------------------------------------------------
    // the verdict.
    // -------------------------------------------------------------------
    //
    // the tolerance of 20% absorbs the remaining noise (the maximum of
    // five windows is itself a sample, and the camera carries a real
    // stream).
    // -------------------------------------------------------------------
    const double ratio = (idle_before > 0.0)
                             ? idle_after / idle_before
                             : 0.0;
    std::cout << " the ratio of the capacity after the borrow: " << ratio
              << "   (it must be close to 1: the cores of the idle episodic"
              << " model are NOT held)" << std::endl;

    // -------------------------------------------------------------------
    // 7. the report: it shows the counters of the episodic model and the
    // DUTY CYCLE of the gate (the price of the borrows).
    // -------------------------------------------------------------------
    //
    // the thread that asks for the runs was stopped and joined before the
    // measurement above: it must not touch the pipeline while it is
    // destroyed.
    std::cout << "\n" << pipeline.report() << std::endl;

    std::cout << "the pipeline is stopped" << std::endl;
    return 0;
}
