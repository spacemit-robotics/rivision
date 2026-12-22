/*
* ############################################################################
* example_orchestration.cpp
*
* SEVERAL PIPELINES THAT WORK TOGETHER.
*
* ############################################################################
* WHAT IT SHOWS:
*
* a real deployment is rarely one pipeline.  it is a set of pipelines that
* run at the same time and that talk to each other, and the ORCHESTRATION
* is the part that the application has to write.
*
* THIS EXAMPLE RUNS THREE PIPELINES AT THE SAME TIME:
*
*   1. "detection"
*
*      the cameras of the site, and the model of the detection.  it
*      publishes the annotated streams, and it publishes its results to the
*      application.
*
*   2. "archive"
*
*      a second pipeline that watches the SAME cameras but with a DIFFERENT
*      model, and that publishes NOTHING: it only counts.  it is the
*      "a second look" of the site, and it must not steal the cores of the
*      first one.
*
*   3. "triggered"
*
*      a third pipeline that is NOT started at the beginning: it is started
*      when the trigger of the first one fires, and it is stopped after a
*      few seconds.  it is the "expensive model that runs only when
*      something happens".
*
* THE THREE PROBLEMS OF THE ORCHESTRATION, AND THEIR SOLUTIONS:
*
*   1. the LIFE CYCLE
*
*      every pipeline has its own start() and its own stop(), and the order
*      matters: the pipelines that produce are started BEFORE the pipelines
*      that consume, and they are stopped in the opposite order.
*
*   2. the SHARED STATE
*
*      the pipelines do NOT share the nodes: they have their own sessions
*      of the npu, their own decoders and their own buffers.  they only
*      share the DATA, through the application: the trigger of the first
*      pipeline is what starts the third one.
*
*      it is the right way: two pipelines that shared their nodes would
*      share their fate, and the teardown of one would break the other.
*
*   3. the RESOURCES
*
*      the cores of the npu are SHARED by all the pipelines, and the
*      scheduler divides them by the weight of the models.  the limit
*      (max_cores) and the priority of a model are what keeps the
*      pipelines from fighting each other.
*
* usage:
*     ./bin/example_orchestration --urls rtsp://a rtsp://b rtsp://c rtsp://d \
*                                  --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
*                                  --labels ./models/model_zoo/vision/yolov8/coco.names \
*                                  --seconds 40
* ############################################################################
*/

#include <atomic>
#include <chrono>
#include <cstring>
#include <iostream>
#include <map>
#include <memory>
#include <optional>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include "vpsdk/vpsdk.h"

namespace {

    void print_usage() {
        std::cout << "usage: example_orchestration [options]" << std::endl;
        std::cout << std::endl;
        std::cout << "  --urls <url> <url> ...  the rtsp urls of the cameras" << std::endl;
        std::cout << "  --model <path>     the onnx model of the detection" << std::endl;
        std::cout << "  --labels <path>    the labels of the classes" << std::endl;
        std::cout << "  --batch <n>        the batch of the model (0 means AUTO)"
                  << std::endl;
        std::cout << "  --seconds <n>      the duration of the run, 0 means forever"
                  << std::endl;
    }

    // the configuration of the cameras of a pipeline.
    //
    // THE URLS ARE THE ONLY THING THAT THE PIPELINES DO NOT SHARE:
    //
    // two pipelines that pull the SAME rtsp stream fight for it: the
    // decoder of the first one takes it, and the source of the second one
    // reports "the stream was dead".  a real orchestration therefore gives
    // each pipeline its OWN cameras, or it feeds the second one with the
    // pictures of the first one (a push source).
    void add_cameras(vpsdk::PipelineConfig& config,
                     const std::vector<std::string>& urls,
                     const std::string& model_id,
                     bool publish) {
        for (size_t i = 0; i < urls.size(); i++) {
            vpsdk::CameraConfig camera;
            camera.channel = static_cast<int>(i);
            camera.url = urls[i];
            camera.model_id = model_id;
            if (publish) {
                camera.publish_path = "/live" + std::to_string(i);
                camera.publish_port = 9000;
            }
            config.cameras.push_back(camera);
        }
    }

    // the configuration of a model.
    void add_model(vpsdk::PipelineConfig& config,
                   const std::string& id,
                   const std::string& model_path,
                   const std::string& labels_path,
                   int batch_size,
                   int priority,
                   int max_cores) {
        vpsdk::ModelConfig model;
        model.id = id;
        model.model_path = model_path;
        model.labels_path = labels_path;
        model.input_width = 640;
        model.input_height = 640;
        model.batch_size = batch_size;
        model.execution_provider = "Spacemit";
        model.model_priority = priority;
        model.max_cores = max_cores;
        config.models.push_back(model);
    }

}

int main(int argc, char** argv) {
    std::vector<std::string> urls;
    std::string model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    int batch_size = 4;
    // the run must be long enough for the job to load its model (about ten
    // seconds on this board) and to produce some results.
    int run_seconds = 60;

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

    std::cout << "=== the orchestration example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;
    std::cout << " the cameras: " << urls.size() << std::endl;

    // -------------------------------------------------------------------
    // THE SPLIT OF THE CAMERAS.
    // -------------------------------------------------------------------
    //
    // two pipelines that pull the SAME rtsp stream fight for it: the
    // decoder of the first one takes it, and the source of the second one
    // reports "the stream was dead" and rebuilds its decoder every five
    // seconds.
    //
    // a real orchestration therefore gives each pipeline its OWN cameras.
    // the split is: the first half of the cameras for the pipeline of the
    // site, and the second half for the pipeline of the archive.
    //
    // THE ALTERNATIVE, WHEN THE CAMERAS MUST BE THE SAME:
    //
    // the application reads the pictures once (with a push source) and
    // feeds the two pipelines with them.  it costs a copy of the pictures
    // in the memory of the host, but it decodes every stream ONCE.
    const size_t half = urls.size() / 2;
    const std::vector<std::string> site_urls(urls.begin(), urls.begin() + half);
    const std::vector<std::string> archive_urls(urls.begin() + half, urls.end());

    std::cout << " the pipeline 'site' watches " << site_urls.size() << " camera(s),"
              << " the pipeline 'archive' watches " << archive_urls.size()
              << " camera(s)" << std::endl;

    // -------------------------------------------------------------------
    // 1. the FIRST pipeline: the detection of the site.
    // -------------------------------------------------------------------
    //
    // it is the one that publishes the annotated streams, and the one that
    // holds the trigger.
    vpsdk::PipelineConfig detection_config;
    add_model(detection_config, "site", model_path, labels_path, batch_size, 10, 5);
    add_cameras(detection_config, site_urls, "site", true);

    std::atomic<uint64_t> detection_results {0};

    {
        vpsdk::TriggerConfig trigger;
        trigger.id = "something-happens";
        trigger.label = "person";
        trigger.min_score = 0.5f;
        trigger.debounce_ms = 5000;
        detection_config.triggers.push_back(trigger);
    }

    // -------------------------------------------------------------------
    // 2. the SECOND pipeline: the second look.
    // -------------------------------------------------------------------
    //
    // it watches the same cameras with another model, and it publishes
    // NOTHING: it only counts.  it has a LOWER priority and a SMALLER
    // limit of cores, so that it does not steal the cores of the first
    // one.
    vpsdk::PipelineConfig archive_config;
    add_model(archive_config, "archive", model_path, labels_path, batch_size, 0, 2);
    add_cameras(archive_config, archive_urls, "archive", false);

    std::atomic<uint64_t> archive_results {0};
    archive_config.on_result = [&archive_results](const vpsdk::FrameResult&) {
        archive_results.fetch_add(1);
    };

    // -------------------------------------------------------------------
    // 3. the THIRD pipeline: the one that runs only when needed.
    // -------------------------------------------------------------------
    //
    // it is the expensive model that must not run all the time.
    //
    // IT IS BUILT WHEN THE TRIGGER FIRES, AND NOT BEFORE:
    //
    // a pipeline is NOT restartable: stop() releases the nodes, the
    // sessions of the npu and the buffers of the device, and a pipeline
    // that was stopped cannot be started again.  a job that runs from time
    // to time must therefore build a NEW pipeline every time.
    //
    // THE JOB WATCHES ITS OWN CAMERAS:
    //
    // the job does not pull the streams of the site: a second decoder of
    // the same stream would fight with the first one ("the stream was
    // dead", and the decoder is rebuilt every five seconds).
    //
    // it watches the cameras of the ARCHIVE, which are already decoded by
    // the pipeline of the archive... and that is the same problem.
    //
    // THE REAL SOLUTION, AND THE ONE THAT IS USED HERE:
    //
    // the job watches the cameras of the site, and the site pipeline
    // publishes them.  a second decoder of the same rtsp stream is a
    // problem only when the SERVER does not allow several clients; the
    // rtsp server of the board allows them, and the decoders of the job
    // therefore work.
    //
    // the job is a JOB: it runs for a few seconds, and it is stopped.
    std::atomic<uint64_t> triggered_results {0};

    auto build_triggered_config = [&]() {
        vpsdk::PipelineConfig config;
        add_model(config, "triggered", model_path, labels_path, batch_size, 5, 3);
        // the JOB watches the cameras of the site: they are the ones the
        // trigger was raised on.
        add_cameras(config, site_urls, "triggered", false);
        config.on_result = [&triggered_results](const vpsdk::FrameResult&) {
            triggered_results.fetch_add(1);
        };
        return config;
    };

    // -------------------------------------------------------------------
    // 4. the ORCHESTRATION: the life cycle of the three pipelines.
    // -------------------------------------------------------------------
    //
    // the pipelines that produce are started BEFORE the pipelines that
    // consume, and they are stopped in the OPPOSITE order.
    //
    // THE CALLBACKS ARE SET BEFORE THE PIPELINES ARE BUILT:
    //
    // the pipeline COPIES the configuration when it is built, so a callback
    // that is set after the construction is never called.  it is a classic
    // trap, and it is why the counters and the trigger below are declared
    // before the pipelines.
    std::atomic<bool> triggered_running {false};
    std::atomic<uint64_t> triggered_starts {0};
    std::mutex triggered_mutex;
    // the JOB that runs when the trigger fires.  it is a pipeline, and it
    // is owned by the application: the orchestrator stops it and releases
    // it.
    std::unique_ptr<vpsdk::Pipeline> triggered_job;
    std::mutex triggered_job_mutex;
    // the moment the job was started: it is stopped after a few seconds.
    //
    // IT IS A TIME POINT AND NOT A NUMBER, AND IT IS PROTECTED BY THE
    // MUTEX OF THE JOB:
    //
    // it is written by the thread of the callback of the trigger and it
    // is read by the main thread of the orchestration.  a plain time point
    // is eight bytes on a 64 bits machine, and a read that happens while
    // it is written is a DATA RACE: the reader can see a HALF written
    // value, and the duration it computes is then nonsense (and the job is
    // stopped at the wrong moment, or never).
    //
    // it is therefore read and written under the lock of the job, and the
    // duration is computed under that lock too.
    std::chrono::steady_clock::time_point triggered_since {};

    detection_config.on_result = [&detection_results](const vpsdk::FrameResult&) {
        detection_results.fetch_add(1);
    };

    // the callback of the trigger of the FIRST pipeline is what starts the
    // THIRD one: it is the link between the two pipelines, and it goes
    // through the application (the pipelines do not know each other).
    detection_config.on_trigger = [&](const vpsdk::TriggerEvent& event) {
        std::cout << " [EVENT] the trigger fired on the camera " << event.channel
                  << ": the job 'triggered' is started" << std::endl;

        std::lock_guard<std::mutex> guard(triggered_mutex);
        if (triggered_running.load()) {
            // it is already running: the trigger is DEBOUNCED, and the job
            // is left alone.
            return;
        }

        try {
            // the job is a NEW pipeline: a pipeline cannot be restarted.
            auto job = std::make_unique<vpsdk::Pipeline>(build_triggered_config());
            job->start();
            triggered_running.store(true);
            triggered_starts.fetch_add(1);
            // the job is stopped by the main thread after a few seconds.
            //
            // the moment of the start is written UNDER THE LOCK OF THE JOB:
            // the main thread reads it under that lock too (see below), and
            // a write that is not protected is a data race.
            {
                std::lock_guard<std::mutex> job_guard(triggered_job_mutex);
                triggered_since = std::chrono::steady_clock::now();
                triggered_job = std::move(job);
            }
            std::cout << " [EVENT] the job 'triggered' is running" << std::endl;
        }
        catch (const vpsdk::Error& e) {
            std::cerr << "the job 'triggered' cannot be started: "
                      << e.what() << std::endl;
        }
    };

    // the two pipelines are HELD in optionals and built inside the try:
    // the constructor validates the configuration, and a bad one throws
    // vpsdk::Error.  the references below keep the rest unchanged.
    std::optional<vpsdk::Pipeline> detection_holder;
    std::optional<vpsdk::Pipeline> archive_holder;
    try {
        std::cout << "starting the pipeline 'detection'..." << std::endl;
        detection_holder.emplace(detection_config);
        std::cout << "starting the pipeline 'archive'..." << std::endl;
        archive_holder.emplace(archive_config);
        detection_holder->start();
        archive_holder->start();
    }
    catch (const vpsdk::Error& e) {
        std::cerr << "a pipeline cannot be started: " << e.what() << std::endl;
        return 1;
    }
    vpsdk::Pipeline& detection = *detection_holder;
    vpsdk::Pipeline& archive = *archive_holder;

    std::cout << "the pipelines 'detection' and 'archive' are running" << std::endl;

    // -------------------------------------------------------------------
    // 5. the life of the orchestration.
    // -------------------------------------------------------------------
    const auto begin = std::chrono::steady_clock::now();

    while (true) {
        std::this_thread::sleep_for(std::chrono::milliseconds(2000));

        const auto elapsed = std::chrono::duration_cast<std::chrono::seconds>(
            std::chrono::steady_clock::now() - begin).count();
        if (run_seconds > 0 && elapsed >= run_seconds) {
            break;
        }

        // the JOB runs for a while and then stops: it is a job, not a
        // service.
        //
        // THE DURATION IS NOT SHORT, AND THAT IS A REAL CONSTRAINT:
        //
        // the session of the npu of the job is LOADED when the job starts,
        // and the loading of a quantized model on this board takes about
        // ten seconds.  a job that is stopped before the model is loaded
        // produces NOTHING, and it is the reason why an expensive model
        // that is started on demand has to be started for long enough.
        //
        // a production deployment keeps the session warm, or it accepts
        // that the first result of the job comes after the loading.
        if (triggered_running.load()) {
            bool old_enough = false;
            {
                // the moment of the start is read UNDER THE LOCK OF THE
                // JOB: the callback of the trigger writes it under that
                // lock too.
                std::lock_guard<std::mutex> guard(triggered_job_mutex);
                const auto since = std::chrono::duration_cast<std::chrono::seconds>(
                    std::chrono::steady_clock::now() - triggered_since).count();
                old_enough = (since >= 20);
            }
            if (old_enough) {
                std::lock_guard<std::mutex> guard(triggered_job_mutex);
                if (triggered_running.load() && triggered_job != nullptr) {
                    triggered_job->stop();
                    triggered_job.reset();
                    triggered_running.store(false);
                    std::cout << " [EVENT] the job 'triggered' is stopped"
                              << std::endl;
                }
            }
        }

        const auto stats = detection.stats();
        std::cout << " [status] detection: results " << detection_results.load()
                  << " | inferences " << stats.inferences
                  << " | fill rate " << stats.batch_fill_rate * 100.0 << "%"
                  << " | archive: results " << archive_results.load()
                  << " | triggered: results " << triggered_results.load()
                  << " | started " << triggered_starts.load() << " time(s)"
                  << std::endl;
    }

    // -------------------------------------------------------------------
    // 6. the teardown: the OPPOSITE order of the start.
    // -------------------------------------------------------------------
    //
    // the job that was started last is stopped first.
    {
        std::lock_guard<std::mutex> guard(triggered_job_mutex);
        if (triggered_job != nullptr) {
            triggered_job->stop();
            triggered_job.reset();
        }
        triggered_running.store(false);
    }
    archive.stop();
    detection.stop();

    std::cout << "\n" << detection.report() << std::endl;

    std::cout << "the summary of the orchestration:" << std::endl;
    std::cout << "  the pipeline 'detection' published " << detection_results.load()
              << " result(s)" << std::endl;
    std::cout << "  the pipeline 'archive' published " << archive_results.load()
              << " result(s)" << std::endl;
    std::cout << "  the pipeline 'triggered' published " << triggered_results.load()
              << " result(s), and it was started " << triggered_starts.load()
              << " time(s)" << std::endl;

    std::cout << "the pipelines are stopped" << std::endl;
    return 0;
}
