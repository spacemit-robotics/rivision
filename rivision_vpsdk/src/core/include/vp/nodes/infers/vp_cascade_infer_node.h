#pragma once

#include <atomic>
#include <condition_variable>
#include <deque>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include <opencv2/core.hpp>

#include "vp/nodes/vp_detection_slot.h"
#include "vp/nodes/vp_model_registry.h"
#include "vp/nodes/vp_infer_constants.h"
#include "vp/nodes/vp_core_gate.h"
#include "vp/nodes/vp_detection_consumer.h"
#include "vp/objects/vp_frame_target.h"
#include "vp/utils/vp_blob_builder.h"

/*
* ############################################################################
* vp_cascade_infer_node.h
*
* a SECONDARY model: a model that eats the BOXES of another model.
*
* ############################################################################
* WHAT IT IS:
*
* the cascade is the two stage inference:
*
*     stage 1: a DETECTOR runs on the whole frame and finds the objects
*     stage 2: a CLASSIFIER runs on the CROP of every object and refines it
*
* the classical example is a vehicle detector followed by a vehicle colour
* classifier, or a person detector followed by a "wears a hat" attribute
* model.
*
* WHY IT EXISTS (the benefit is the COMPUTATION):
*
* the second stage only sees the objects that the first stage found, and it
* NEVER sees the background.  the work it does is proportional to the
* number of the objects, and NOT to the number of the pixels of the scene.
*
* a classifier that would have to scan the whole picture does not have to.
*
* IT IS THE SAME THING AS vp_secondary_infer_node OF video_pipe:
*
*     video_pipe : a node of the FRAME path, the targets are in the meta
*     video_pipe_sdk : a SUBSCRIBER of the results of the detector
*
* WHY THE SDK IS NOT A NODE OF THE FRAME PATH:
*
* the primary detector of this framework is ASYNCHRONOUS: it publishes its
* results in a slot (vp_detection_slot), and the frame of the pipeline goes
* on without waiting for the npu.  a node of the frame path that did the
* crops would have to wait for the detection of the frame it is cropping,
* and the video would then run at the rate of the SLOWEST stage.
*
* this node is therefore a SUBSCRIBER of the results of the primary
* detector, and not of the frames:
*
*     primary detector --(result + working picture)--> this node
*
* THE PICTURE OF THE CROPS:
*
* the crops are taken from the picture that the primary detector worked on
* (the picture at the resolution of the network of the primary detector).
* it is the picture that the primary detector has ALREADY copied to the
* host, and it is handed over with the results: the cascade does not copy
* the picture of the camera a second time.
*
* the boxes of the primary detector are in the coordinate space of the
* CAMERA (they are scaled back to it before they are published), and the
* picture of the crops is in the coordinate space of the NETWORK: the boxes
* are scaled once more, and the crop is taken.
*
* THE RESULT:
*
* the cascade does NOT publish boxes of its own: it ENRICHES the boxes of
* the primary detector with the SECONDARY labels (the class id, the score
* and the name of the verdict of the second stage).
*
* the enriched boxes are published in the slot of the cascade, and the osd
* draws THAT slot (and not the slot of the primary detector): the picture
* shows the verdicts of the second stage.
*
* ############################################################################
*/
namespace vp_nodes {

    // the options of the cascade.
    struct vp_cascade_infer_options {
        // the id of the model: it is the KEY of the registry, and the
        // session of the npu is shared with the other nodes that watch the
        // same model.
        std::string model_id;

        // the path of the onnx model.
        std::string model_path;

        // the configuration and the labels of the model.
        std::string model_config_path;
        std::string labels_path;

        // the size of the input of the network.
        int input_width = 224;
        int input_height = 224;

        // the number of the cameras that feed the PRIMARY model of the
        // cascade.
        //
        // it is only a WEIGHT: the registry uses it to give the model its
        // share of the npu.
        int camera_count = 1;

        // ----------------------------------------------------------------
        // the CLASSES that the second stage is applied to.
        // ----------------------------------------------------------------
        //
        // an EMPTY list means "EVERY class": the second stage runs on
        // every box that the first stage found.
        //
        // a non empty list means "ONLY those classes": the second stage is
        // then run on the vehicles and NOT on the people, and it does not
        // waste its time on the objects it cannot classify.
        //
        // the ids are the ids of the CLASSES of the FIRST stage, in the
        // coordinate space of the PUBLISHED boxes (the class id offset of
        // the primary detector is already applied to them).
        std::vector<int> applies_to_class_ids;

        // the PADDING of the crop, in pixels.
        //
        // the crop of a box is padded by that many pixels on each side
        // before it is fed to the second stage: the object is often bigger
        // than the box that the detector found, and a tight crop cuts its
        // borders.
        int crop_padding = 10;

        // the MINIMUM SIZE of a box that the second stage is applied to.
        //
        // a box that is smaller than these thresholds is NOT cropped and
        // NOT fed to the second stage: the crop of a tiny box is a few
        // pixels, and the inference of the second stage on it is a pure
        // waste of the npu (and it is often wrong: the object is too small
        // to be classified).
        //
        // 0 means "NO LIMIT".
        int min_box_width = 0;
        int min_box_height = 0;

        // true (the default) means "the output of the model is a set of
        // logits: the softmax is applied before the best class is chosen".
        //
        // false means "the output is already a set of probabilities".
        bool softmax = true;

        // the preprocessing.
        float scale = 1 / 255.0f;
        cv::Scalar mean = vp_normalization::no_mean();
        cv::Scalar std = vp_normalization::no_std();
        bool swap_rb = true;

        // the backend and its configuration.
        vp_infer_backend_type backend_type = vp_infer_backend_type::ONNXRUNTIME;
        vp_infer_backend_config backend_config;

        // the priority and the limit of the cores of the npu.
        int model_priority = 0;
        int max_cores = 0;

        // the GATE of the cores: it is the SHARED gate of the pipeline.
        //
        // the cascade obeys it like the detectors do: when an episodic
        // model borrows the cores of the npu, the cascade stops submitting
        // too, and the two never fight for the same cores.
        vp_core_gate_ptr gate;

        // the MAXIMUM number of the runs that wait in the queue.
        //
        // 0 means "the default of the sdk" (8).
        int pending_capacity = 0;
    };

    class vp_cascade_infer_node: public vp_detection_consumer {
    public:
        vp_cascade_infer_node(const std::string& node_name,
                              const vp_cascade_infer_options& options,
                              std::shared_ptr<vp_detection_slot> output_slot);
        ~vp_cascade_infer_node() override;

        // ----------------------------------------------------------------
        // the CALLBACK of the detector.
        // ----------------------------------------------------------------
        //
        // it is called by the primary detector, from ITS decode thread:
        // the call must be QUICK, and it only puts the work in the queue of
        // this node.
        //
        // the picture is the picture that the primary detector worked on
        // (the host copy at the resolution of its network): the crops are
        // taken in it, and the cascade does not copy the picture of the
        // camera a second time.
        //
        // the offer is REFUSED when the queue is full: the cascade is a
        // SECONDARY stage, and it must never slow the primary detector
        // down.  a refused offer is a lost run, and it is counted.
        void on_detection(const vp_detection_slot::vp_detection_result& result,
                          const cv::Mat& picture) override;

        // the same thing, with the answer: it is the form that the
        // pipeline uses when it wires the cascade by itself.
        bool offer(const vp_detection_slot::vp_detection_result& result,
                   const cv::Mat& picture);

        // ----------------------------------------------------------------
        // the CONSUMERS of the ENRICHED results.
        // ----------------------------------------------------------------
        //
        // a cascade that is ITSELF the primary of another cascade consumes
        // the ENRICHED results: the boxes it receives already carry the
        // verdicts of its own second stage, and it appends its own.
        //
        // the consumers are called from the worker of this node, and the
        // call must be quick.
        void add_consumer(std::shared_ptr<vp_detection_consumer> consumer) {
            if (consumer == nullptr) {
                return;
            }
            std::lock_guard<std::mutex> guard(m_consumers_mutex);
            m_consumers.push_back(std::move(consumer));
        }

        // the number of the consumers of the enriched results.
        size_t consumer_count() const {
            std::lock_guard<std::mutex> guard(m_consumers_mutex);
            return m_consumers.size();
        }

        // ----------------------------------------------------------------
        // the runtime state.
        // ----------------------------------------------------------------

        // the number of the runs that were really executed.
        int64_t run_count() const {
            return m_runs.load();
        }

        // the number of the boxes that were classified.
        int64_t classified_count() const {
            return m_classified.load();
        }

        // the number of the offers that were REFUSED (the queue was full).
        int64_t refused_count() const {
            return m_refused.load();
        }

        // the number of the runs that FAILED.
        int64_t failed_count() const {
            return m_failed.load();
        }

        // the number of the runs that were SKIPPED because there was no box
        // to classify.
        int64_t empty_count() const {
            return m_empty.load();
        }

        // the slot the enriched results are published in.
        std::shared_ptr<vp_detection_slot> slot() const {
            return m_slot;
        }

        // the report of the node: it is the answer to "why is my cascade
        // not doing anything?".
        std::string report() const;

        // stop the worker of the node and wait for it.
        void stop();

    private:
        // the work that waits in the queue.
        struct vp_pending_run {
            vp_detection_slot::vp_detection_result result;
            cv::Mat picture;
        };

        // the worker: it takes the runs, it crops, it classifies and it
        // publishes the enriched boxes.
        void worker_loop();

        // run the classification of ONE result.
        void run_one(vp_pending_run& run);

        // the crop of a box, in the picture of the network of the primary
        // detector.
        //
        // it returns an empty matrix when the box must not be classified
        // (a class that is not watched, a box that is too small, a box
        // that is outside of the picture).
        cv::Mat crop_of(const vp_objects::vp_frame_target& target,
                        const cv::Mat& picture,
                        int camera_width) const;

        // true when the second stage must be applied to that box.
        bool need_apply(const vp_objects::vp_frame_target& target) const;

        // ----------------------------------------------------------------
        // the REAL geometry of the model.
        // ----------------------------------------------------------------
        //
        // it is the size of the input of the MODEL FILE, and not the one
        // that the application declared.
        //
        // WHY IT MATTERS:
        //
        // the provider of the npu ENFORCES the shape that the model
        // declares.  a crop that is resized to a size that the model does
        // not declare makes the provider fail, and the failure is FATAL
        // (the vendor runtime throws it from the threads of the provider,
        // and the process is terminated).
        //
        // the geometry is therefore read from the model itself, and the
        // crops are resized to it.
        int real_input_width() const;
        int real_input_height() const;

        // publish the enriched boxes in the slot of the cascade.
        void publish_enriched(const vp_pending_run& run,
                              const std::vector<std::shared_ptr<vp_objects::vp_frame_target>>& enriched);

        vp_cascade_infer_options m_options;

        // the slot the enriched results are published in.
        std::shared_ptr<vp_detection_slot> m_slot;

        // the handle of the model: it holds the session of the npu.
        vp_model_handle_ptr m_handle;

        // the labels of the classes of the second stage.
        std::vector<std::string> m_labels;

        // the builder of the tensor of the model.
        vp_utils::vp_blob_builder m_blob_builder;

        // the queue of the runs that wait.
        std::deque<vp_pending_run> m_pending;
        mutable std::mutex m_pending_mutex;
        std::condition_variable m_pending_cv;

        // the CONSUMERS of the enriched results.
        mutable std::mutex m_consumers_mutex;
        std::vector<std::shared_ptr<vp_detection_consumer>> m_consumers;

        // the worker of the node.
        std::thread m_worker;
        std::atomic<bool> m_stop {false};

        // the counters.
        std::atomic<int64_t> m_runs {0};
        std::atomic<int64_t> m_classified {0};
        std::atomic<int64_t> m_refused {0};
        std::atomic<int64_t> m_failed {0};
        std::atomic<int64_t> m_empty {0};

        // the number of the times the node waited for the gate.
        std::atomic<int64_t> m_gate_waits {0};
    };
}
