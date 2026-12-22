/*
* ############################################################################
* example_sinks.cpp
*
* SEVERAL OUTPUTS OF THE SAME RESULTS: json, kafka and text.
*
* ############################################################################
* WHAT IT SHOWS:
*
* this is the example to copy when an application must deliver the results of
* the detections to SEVERAL systems at the same time.  the classic case is
* a deployment that wants the boxes in a json file (for a report), in a
* kafka topic (for the rest of the platform) and in a log (for the operator).
*
* THE ONE THING TO UNDERSTAND:
*
* the sdk gives the application ONE result callback (PipelineConfig::
* on_result).  it is not a vector: registering a second one REPLACES the
* first.  so "several outputs" is NOT "several callbacks": it is ONE
* callback that dispatches to several sinks.
*
* WHY IT MATTERS:
*
*   - a sink that is slow (a network round trip to kafka) SLOWS THE
*     DETECTION DOWN, because the callback runs on the thread of the
*     detection.  the pipeline is throttled by the slowest sink.
*   - so a SERIAL sink (write the file, append the log) is fine on the
*     callback thread, and a NETWORK sink (kafka, mqtt, http) is NOT: it
*     belongs on a thread of its own.
*
* THIS EXAMPLE SHOWS BOTH:
*
*   - the "serial" sinks (the json file and the text log) are written
*     directly on the callback thread: they are fast, and they are the
*     right place for a local file,
*   - the "network" sink (the kafka topic) is fed through a BOUNDED QUEUE
*     that a thread of the application drains: the network never blocks
*     the detection.
*
* THE BOUNDED QUEUE AND ITS POLICY:
*
* the queue holds a fixed number of messages.  when it is full, the
* OLDEST message is dropped.  that policy is a PRODUCT decision, not a
* technical one:
*
*   - a report that may lose the oldest lines: drop the oldest.
*   - an evidence trail that may lose NOTHING: the queue must not be
*     bounded that way (or the application must persist elsewhere).
*
* the sdk does not decide this: it does not even have a queue in its public
* api.  the upstream VideoPipe had one (vp_msg_broker_node, with a warn at
* 50 and a drop beyond 200), but that threshold was the upstream's, not the
* deployment's.
*
* THE SERIALIZATION:
*
* this example writes the json BY HAND, with a small helper, and NOT with
* a json library.  the reason is a constraint of the sdk: it has NO
* dependency (no json, no kafka, no mqtt, no cereal).  an application that
* wants nlohmann/json or a real kafka client links it ITSELF; the sdk
* stays dependency free.
*
* the json written here is the SUBSET that a deployment usually needs, and
* the helper escapes the strings properly (a label with a quote or a
* backslash must not break the document).
*
* usage:
*     ./bin/example_sinks --url rtsp://10.5.90.121:8554/cam11 \
*                         --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
*                         --labels ./models/model_zoo/vision/yolov8/coco.names \
*                         --json-out ./out/detections.jsonl \
*                         --kafka-topic detections \
*                         --seconds 30
*
* the kafka sink of this example is a FILE that stands for the topic: it
* shows the SHAPE of the producer (a bounded queue, a thread, a flush),
* without adding a dependency to the sdk.  replace the body of
* kafka_sink::publish() with a real librdkafka producer and nothing else
* changes.
* ############################################################################
*/

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstdio>
#include <cstring>
#include <deque>
#include <fstream>
#include <iostream>
#include <optional>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include "vpsdk/vpsdk.h"

namespace {

    void print_usage() {
        std::cout << "usage: example_sinks [options]" << std::endl;
        std::cout << std::endl;
        std::cout << "  --url <url>        the rtsp url of the camera" << std::endl;
        std::cout << "  --model <path>     the onnx model of the detection" << std::endl;
        std::cout << "  --labels <path>    the labels of the classes" << std::endl;
        std::cout << "  --json-out <path>  the jsonl file of the results" << std::endl;
        std::cout << "  --text-out <path>  the text log of the results" << std::endl;
        std::cout << "  --kafka-topic <s>  the topic of the kafka sink" << std::endl;
        std::cout << "  --kafka-out <path> the file that stands for the topic"
                  << std::endl;
        std::cout << "  --queue-size <n>   the size of the bounded queue (100)"
                  << std::endl;
        std::cout << "  --kafka-delay <n>  the artificial delay of the kafka sink in ms"
                  << " (a NEGATIVE value publishes inline, on the detection thread)"
                  << std::endl;
        std::cout << "  --seconds <n>      the duration of the run, 0 means forever"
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
    // the JSON ESCAPING.
    // ---------------------------------------------------------------------
    //
    // a label comes from a file that the deployment controls, but a name
    // with a quote or a newline in it must not break the document.  the
    // escaping is the one of the JSON specification: the control
    // characters are written as \uXXXX.
    // ---------------------------------------------------------------------
    std::string json_escape(const std::string& in) {
        std::string out;
        out.reserve(in.size() + 8);
        for (const char c : in) {
            switch (c) {
                case '"':  out += "\\\""; break;
                case '\\': out += "\\\\"; break;
                case '\b': out += "\\b";  break;
                case '\f': out += "\\f";  break;
                case '\n': out += "\\n";  break;
                case '\r': out += "\\r";  break;
                case '\t': out += "\\t";  break;
                default:
                    if (static_cast<unsigned char>(c) < 0x20) {
                        char buffer[8];
                        std::snprintf(buffer, sizeof(buffer), "\\u%04x",
                                      static_cast<unsigned char>(c));
                        out += buffer;
                    }
                    else {
                        out += c;
                    }
                    break;
            }
        }
        return out;
    }

    // ---------------------------------------------------------------------
    // the SERIALIZATION of a result.
    // ---------------------------------------------------------------------
    //
    // it is the shape that a deployment usually wants: the identity of the
    // camera, the identity of the model, the time, and the objects.
    //
    // it is ONE line (jsonl): a file of json lines is both a json
    // document per line and a stream that a consumer can follow.
    // ---------------------------------------------------------------------
    std::string to_json(const vpsdk::FrameResult& result) {
        std::string out;
        out.reserve(256 + result.detections.size() * 96);
        out += "{\"channel\":";
        out += std::to_string(result.channel);
        out += ",\"model_id\":\"";
        out += json_escape(result.model_id);
        out += "\",\"frame_index\":";
        out += std::to_string(result.frame_index);
        out += ",\"pts_us\":";
        out += std::to_string(result.pts_us);
        out += ",\"latency_us\":";
        out += std::to_string(result.latency_us);
        out += ",\"reused\":";
        out += result.reused ? "true" : "false";
        out += ",\"detections\":[";
        for (size_t i = 0; i < result.detections.size(); i++) {
            const auto& d = result.detections[i];
            if (i > 0) {
                out += ",";
            }
            out += "{\"label\":\"";
            out += json_escape(d.label);
            out += "\",\"class_id\":";
            out += std::to_string(d.class_id);
            out += ",\"score\":";
            out += std::to_string(d.score);
            out += ",\"track_id\":";
            out += std::to_string(d.track_id);
            out += ",\"stale\":";
            out += d.stale ? "true" : "false";
            out += ",\"box\":[";
            out += std::to_string(d.box.x);
            out += ",";
            out += std::to_string(d.box.y);
            out += ",";
            out += std::to_string(d.box.width);
            out += ",";
            out += std::to_string(d.box.height);
            out += "]}";
        }
        out += "]}";
        return out;
    }

    // ---------------------------------------------------------------------
    // the SERIAL sinks: they are fast, they run on the callback thread.
    // ---------------------------------------------------------------------
    //
    // a file on a local disk is fast enough to be written inline.  if it
    // were not (a network share, a slow sd card), it would belong to the
    // queue like the kafka sink.
    // ---------------------------------------------------------------------
    struct JsonFileSink {
        std::ofstream out;
        std::mutex mutex;

        bool open(const std::string& path) {
            out.open(path, std::ios::app);
            return out.is_open();
        }

        void write(const vpsdk::FrameResult& result) {
            std::lock_guard<std::mutex> guard(mutex);
            out << to_json(result) << "\n";
        }

        void flush() {
            std::lock_guard<std::mutex> guard(mutex);
            out.flush();
        }
    };

    struct TextSink {
        std::ofstream out;
        std::mutex mutex;

        bool open(const std::string& path) {
            out.open(path, std::ios::app);
            return out.is_open();
        }

        void write(const vpsdk::FrameResult& result) {
            std::lock_guard<std::mutex> guard(mutex);
            out << "t=" << result.pts_us
                << " ch=" << result.channel
                << " model=" << result.model_id
                << " frame=" << result.frame_index
                << " n=" << result.detections.size();
            for (const auto& d : result.detections) {
                out << " [" << d.label << " " << d.score;
                if (d.track_id >= 0) {
                    out << " id=" << d.track_id;
                }
                out << "]";
            }
            out << "\n";
        }

        void flush() {
            std::lock_guard<std::mutex> guard(mutex);
            out.flush();
        }
    };

    // ---------------------------------------------------------------------
    // the NETWORK sink: it is fed through a BOUNDED QUEUE.
    // ---------------------------------------------------------------------
    //
    // the queue is the boundary between the thread of the detection (fast,
    // must not block) and the thread of the network (slow, may block).
    //
    // WHEN THE QUEUE IS FULL, THE OLDEST MESSAGE IS DROPPED.  the count of
    // the drops is reported at the end of the run: a deployment that cannot
    // afford to lose anything must watch it.
    //
    // THE INLINE MODE (--kafka-inline) IS THE COUNTER EXAMPLE: it publishes
    // on the thread of the detection, and it shows what the queue buys.
    // ---------------------------------------------------------------------
    class BoundedQueue {
    public:
        explicit BoundedQueue(size_t capacity) : m_capacity(capacity) {}

        void push(std::string message) {
            {
                std::lock_guard<std::mutex> guard(m_mutex);
                if (m_queue.size() >= m_capacity) {
                    m_queue.pop_front();
                    m_dropped.fetch_add(1);
                }
                m_queue.push_back(std::move(message));
            }
            m_ready.notify_one();
        }

        bool pop(std::string& out) {
            std::unique_lock<std::mutex> lock(m_mutex);
            m_ready.wait(lock, [this]() {
                return !m_queue.empty() || m_closed.load();
            });
            if (m_queue.empty()) {
                return false;
            }
            out = std::move(m_queue.front());
            m_queue.pop_front();
            return true;
        }

        void close() {
            m_closed.store(true);
            m_ready.notify_all();
        }

        uint64_t dropped() const { return m_dropped.load(); }
        size_t capacity() const { return m_capacity; }

    private:
        size_t m_capacity;
        std::deque<std::string> m_queue;
        std::mutex m_mutex;
        std::condition_variable m_ready;
        std::atomic<bool> m_closed {false};
        std::atomic<uint64_t> m_dropped {0};
    };

    // the kafka sink: a FILE that stands for the topic.
    //
    // the body of publish() is the ONLY thing an application changes to
    // talk to a real broker: the queue, the thread and the flush stay the
    // same.
    struct KafkaSink {
        std::ofstream out;
        std::mutex mutex;
        std::string topic;
        // the artificial delay of the network, in milliseconds.  it is
        // here to make the drop policy of the queue VISIBLE: with a delay
        // of zero the file sink drains the queue as fast as it is fed,
        // and nothing is ever dropped.
        int delay_ms = 0;

        bool open(const std::string& path, const std::string& topic_name) {
            topic = topic_name;
            out.open(path, std::ios::app);
            return out.is_open();
        }

        void publish(const std::string& body) {
            if (delay_ms > 0) {
                std::this_thread::sleep_for(std::chrono::milliseconds(delay_ms));
            }
            std::lock_guard<std::mutex> guard(mutex);
            out << "[" << topic << "] " << body << "\n";
        }

        void flush() {
            std::lock_guard<std::mutex> guard(mutex);
            out.flush();
        }
    };

}

int main(int argc, char** argv) {
    std::string camera_url = "rtsp://10.5.90.121:8554/cam11";
    std::string model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    std::string labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    std::string json_out_path = "./out/detections.jsonl";
    std::string text_out_path = "./out/detections.log";
    std::string kafka_topic = "detections";
    std::string kafka_out_path = "./out/kafka_topic.log";
    size_t queue_capacity = 100;
    int kafka_delay_ms = 0;
    int run_seconds = 30;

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
        else if (std::strcmp(argv[i], "--json-out") == 0 && take_value(argc, argv, i, value)) {
            json_out_path = value;
        }
        else if (std::strcmp(argv[i], "--text-out") == 0 && take_value(argc, argv, i, value)) {
            text_out_path = value;
        }
        else if (std::strcmp(argv[i], "--kafka-topic") == 0 && take_value(argc, argv, i, value)) {
            kafka_topic = value;
        }
        else if (std::strcmp(argv[i], "--kafka-out") == 0 && take_value(argc, argv, i, value)) {
            kafka_out_path = value;
        }
        else if (std::strcmp(argv[i], "--queue-size") == 0 && take_value(argc, argv, i, value)) {
            queue_capacity = static_cast<size_t>(std::atoi(value.c_str()));
        }
        else if (std::strcmp(argv[i], "--kafka-delay") == 0 && take_value(argc, argv, i, value)) {
            kafka_delay_ms = std::atoi(value.c_str());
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

    std::cout << "=== the several outputs example of the vpsdk ===" << std::endl;
    std::cout << " the version of the sdk: " << vpsdk::version() << std::endl;
    std::cout << " the sinks:" << std::endl;
    std::cout << "   json  -> " << json_out_path << " (on the callback thread)" << std::endl;
    std::cout << "   text  -> " << text_out_path << " (on the callback thread)" << std::endl;
    std::cout << "   kafka -> " << kafka_out_path << " [topic " << kafka_topic << "]"
              << " (through a bounded queue of " << queue_capacity << ")";
    if (kafka_delay_ms > 0) {
        std::cout << " with a delay of " << kafka_delay_ms << "ms";
    }
    std::cout << std::endl;

    // -------------------------------------------------------------------
    // 1. the configuration.
    // -------------------------------------------------------------------
    vpsdk::PipelineConfig config;

    vpsdk::CameraConfig camera;
    camera.channel = 0;
    camera.url = camera_url;
    camera.model_id = "yolo";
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
    // 2. the sinks.
    // -------------------------------------------------------------------
    //
    // THE INLINE MODE: a negative delay means "publish on the thread of
    // the detection".  it is the counter example that proves the point of
    // the queue: the latency of the detection follows the latency of the
    // network.
    const bool kafka_inline = kafka_delay_ms < 0;
    if (kafka_inline) {
        kafka_delay_ms = -kafka_delay_ms;
    }

    JsonFileSink json_sink;
    TextSink text_sink;
    KafkaSink kafka_sink;

    const bool json_ok = json_sink.open(json_out_path);
    const bool text_ok = text_sink.open(text_out_path);
    const bool kafka_ok = kafka_sink.open(kafka_out_path, kafka_topic);
    kafka_sink.delay_ms = kafka_delay_ms;

    if (!json_ok || !text_ok || !kafka_ok) {
        std::cerr << "a sink could not be opened: check the paths" << std::endl;
        return 1;
    }

    // the bounded queue between the detection and the network.
    BoundedQueue queue(queue_capacity);

    // the thread that drains the queue: it is the ONLY thing that touches
    // the network sink, and it is the reason why the network never slows
    // the detection down.
    std::atomic<uint64_t> kafka_published {0};
    std::thread sender([&] {
        std::string message;
        while (queue.pop(message)) {
            kafka_sink.publish(message);
            kafka_published.fetch_add(1);
        }
    });

    // -------------------------------------------------------------------
    // 3. THE ONE CALLBACK, THE THREE SINKS.
    // -------------------------------------------------------------------
    //
    // this is the whole point of the example: there is ONE callback, and
    // it dispatches to the three sinks.
    //
    //   - the two file sinks are written HERE, on the thread of the
    //     detection: they are fast, and a local file does not block.
    //   - the kafka sink only gets a COPY of the message: the copy is
    //     cheap, and the queue never blocks the detection.
    //
    // a real application that wants a DIFFERENT payload for a DIFFERENT
    // sink (a reduced json for the kafka topic, for instance) builds it
    // here, and it costs nothing: the result is already in memory.
    // -------------------------------------------------------------------
    std::atomic<uint64_t> total_results {0};
    std::atomic<uint64_t> total_detections {0};

    config.on_result = [&](const vpsdk::FrameResult& result) {
        total_results.fetch_add(1);
        total_detections.fetch_add(result.detections.size());

        // the serial sinks: inline.
        json_sink.write(result);
        text_sink.write(result);

        // the network sink: through the bounded queue.
        //
        // in the INLINE mode there is no queue: the publish happens right
        // here, on the thread of the detection, and the delay of the
        // network becomes the delay of the detection.  that is what the
        // queue is there to prevent.
        if (kafka_inline) {
            kafka_sink.publish(to_json(result));
            kafka_published.fetch_add(1);
        }
        else {
            queue.push(to_json(result));
        }

        if (total_results.load() <= 3 || total_results.load() % 50 == 0) {
            std::cout << " [result] camera " << result.channel
                      << ", frame " << result.frame_index
                      << ", " << result.detections.size() << " object(s)"
                      << ", latency " << result.latency_us / 1000 << "ms"
                      << ", queued " << queue.dropped() << " drop(s)"
                      << std::endl;
        }
    };

    // -------------------------------------------------------------------
    // 4. the pipeline.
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
        queue.close();
        if (sender.joinable()) {
            sender.join();
        }
        return 1;
    }
    vpsdk::Pipeline& pipeline = *pipeline_holder;

    std::cout << "the pipeline is running, the results go to the three sinks"
              << std::endl;

    // -------------------------------------------------------------------
    // 5. the life of the pipeline.
    // -------------------------------------------------------------------
    const auto begin = std::chrono::steady_clock::now();
    uint64_t previous_results = 0;

    while (true) {
        std::this_thread::sleep_for(std::chrono::milliseconds(2000));

        const auto elapsed = std::chrono::duration_cast<std::chrono::seconds>(
            std::chrono::steady_clock::now() - begin).count();
        if (run_seconds > 0 && elapsed >= run_seconds) {
            break;
        }

        const auto stats = pipeline.stats();
        const uint64_t results = total_results.load();
        std::cout << " [status] results/s " << ((results - previous_results) / 2)
                  << " | detections " << total_detections.load()
                  << " | kafka published " << kafka_published.load();
        if (!kafka_inline) {
            std::cout << " | dropped by the queue " << queue.dropped();
        }
        std::cout << " | latency " << stats.detection_latency_ms << "ms"
                  << std::endl;
        previous_results = results;
    }

    // -------------------------------------------------------------------
    // 6. the shutdown: the queue is closed and the thread is drained.
    // -------------------------------------------------------------------
    //
    // the messages that are still in the queue are published before the
    // run ends: the queue is closed (the thread wakes up and empties it),
    // and the join waits for the last message to be written.
    // -------------------------------------------------------------------
    pipeline.stop();
    queue.close();
    if (sender.joinable()) {
        sender.join();
    }

    json_sink.flush();
    text_sink.flush();
    kafka_sink.flush();

    std::cout << "the pipeline is stopped" << std::endl;
    std::cout << " [summary] results " << total_results.load()
              << " | detections " << total_detections.load()
              << " | kafka published " << kafka_published.load();
    if (kafka_inline) {
        std::cout << " | INLINE (the network was on the detection thread)" << std::endl;
    }
    else {
        std::cout << " | dropped by the queue " << queue.dropped()
                  << " (capacity " << queue.capacity() << ")" << std::endl;
    }
    std::cout << " the json, the text and the kafka file are in the files above"
              << std::endl;

    return 0;
}
