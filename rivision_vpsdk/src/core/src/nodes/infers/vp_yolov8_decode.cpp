#include "vp/nodes/infers/vp_yolov8_decode.h"

#include <opencv2/dnn.hpp>

#include <algorithm>
#include <map>

namespace vp_nodes {

    // find the index of an output by its name.
    // returns -1 when the output is not there.
    static int vp_find_output_index(const std::vector<std::string>& names, const std::string& name) {
        for (size_t i = 0; i < names.size(); i++) {
            if (names[i] == name) {
                return static_cast<int>(i);
            }
        }
        return -1;
    }

    // the non maximum suppression of the boxes of ONE picture.
    //
    // it is shared by the single image decoding and the batch decoding so
    // that the two paths cannot drift apart (they did: the two call sites
    // used to duplicate the cv::dnn::NMSBoxes call).
    //
    // class_ids are the class of every box, BEFORE the class_id_offset is
    // applied: the offset only renames the classes for the consumer, it must
    // not split or merge the suppression groups.
    static std::vector<int> vp_nms(const std::vector<cv::Rect>& boxes,
                                  const std::vector<float>& confidences,
                                  const std::vector<int>& class_ids,
                                  const vp_yolov8_decode_params& params) {
        std::vector<int> indices;

        if (!params.nms_per_class) {
            // the historical path: one suppression over every class.
            cv::dnn::NMSBoxes(boxes, confidences, params.confidence_threshold,
                              params.nms_threshold, indices);
        }
        else {
            // one suppression PER CLASS. the boxes of a class are gathered,
            // suppressed among themselves, and their indices are mapped back
            // to the position they had in the whole list.
            std::map<int, std::vector<int>> by_class;
            for (size_t i = 0; i < class_ids.size(); i++) {
                by_class[class_ids[i]].push_back(static_cast<int>(i));
            }
            for (const auto& entry : by_class) {
                const std::vector<int>& members = entry.second;
                std::vector<cv::Rect> class_boxes;
                std::vector<float> class_scores;
                class_boxes.reserve(members.size());
                class_scores.reserve(members.size());
                for (const int member : members) {
                    class_boxes.push_back(boxes[member]);
                    class_scores.push_back(confidences[member]);
                }
                std::vector<int> class_indices;
                cv::dnn::NMSBoxes(class_boxes, class_scores, params.confidence_threshold,
                                  params.nms_threshold, class_indices);
                for (const int class_index : class_indices) {
                    indices.push_back(members[class_index]);
                }
            }
        }

        // the cap is applied AFTER the suppression: the boxes that survived
        // the nms are the ones worth keeping, the cap only keeps the best of
        // them.
        if (params.max_det > 0 && indices.size() > static_cast<size_t>(params.max_det)) {
            std::stable_sort(indices.begin(), indices.end(),
                             [&confidences](int a, int b) {
                                 return confidences[a] > confidences[b];
                             });
            indices.resize(static_cast<size_t>(params.max_det));
        }
        return indices;
    }

    bool vp_yolov8_decode(const std::vector<cv::Mat>& raw_outputs,
                          const std::vector<std::string>& output_names,
                          const std::string& output_name,
                          int picture_width,
                          int picture_height,
                          const vp_yolov8_decode_params& params,
                          std::vector<vp_yolov8_detection>& detections) {
        detections.clear();

        if (raw_outputs.empty()) {
            return false;
        }

        // the output is looked up BY NAME: the engines do not order their
        // outputs the same way (the cv::dnn backend sorts them
        // alphabetically, the onnxruntime backend keeps the order of the
        // model), an access by index would decode the wrong tensor.
        int index = vp_find_output_index(output_names, output_name);
        if (index < 0) {
            // the name of the output of a model depends on the exporter that
            // built it ("output", "output0", "fc1", ...). the position of
            // the output in the declaration order of the model is used as a
            // fallback: it is the behaviour the nodes had before the
            // backends were introduced.
            if (!raw_outputs.empty()) {
                index = 0;
            }
            else {
                return false;
            }
        }
        if (index < 0 || static_cast<size_t>(index) >= raw_outputs.size()) {
            return false;
        }

        const cv::Mat& output = raw_outputs[index];
        if (output.dims != 3) {
            return false;
        }

        const int batch = output.size[0];
        const int channels = output.size[1];
        const int anchors = output.size[2];
        const int num_classes = channels - 4;
        if (num_classes <= 0 || anchors <= 0) {
            return false;
        }

        // the geometry of the picture. the boxes are in the coordinate space
        // of the network input, they are scaled back to the picture.
        const float scale_x = static_cast<float>(picture_width) / params.input_width;
        const float scale_y = static_cast<float>(picture_height) / params.input_height;

        for (int k = 0; k < batch; k++) {
            const float* data = output.ptr<float>(k);

            std::vector<int> class_ids;
            std::vector<float> confidences;
            std::vector<cv::Rect> boxes;

            for (int i = 0; i < anchors; i++) {
                // the 4 first rows hold the box of the anchor, the other ones
                // hold the score of every class.
                const float* row = data + i;

                const float center_x = row[0 * anchors];
                const float center_y = row[1 * anchors];
                const float width = row[2 * anchors];
                const float height = row[3 * anchors];

                // the best class of the anchor.
                float best_score = -1.0f;
                int best_class = -1;
                for (int c = 0; c < num_classes; c++) {
                    const float score = row[(4 + c) * anchors];
                    if (score > best_score) {
                        best_score = score;
                        best_class = c;
                    }
                }

                if (best_class < 0 || best_score < params.confidence_threshold) {
                    continue;
                }

                // a yolov8 model does not carry an objectness score, the
                // score of the class is the score of the object.
                const float confidence = best_score;

                // the box is converted into the coordinate space of the
                // picture: the network input is a resized copy of the
                // picture.
                const int left = static_cast<int>((center_x - width / 2.0f) * scale_x);
                const int top = static_cast<int>((center_y - height / 2.0f) * scale_y);
                const int box_width = static_cast<int>(width * scale_x);
                const int box_height = static_cast<int>(height * scale_y);

                if (box_width <= 0 || box_height <= 0) {
                    continue;
                }

                class_ids.push_back(best_class);
                confidences.push_back(confidence);
                boxes.push_back(cv::Rect(left, top, box_width, box_height));
            }

            // the non maximum suppression removes the duplicated boxes.
            const std::vector<int> indices =
                vp_nms(boxes, confidences, class_ids, params);

            for (const int& index : indices) {
                const cv::Rect& box = boxes[index];
                const float confidence = confidences[index];
                int class_id = class_ids[index];

                // the box is clipped to the picture.
                const cv::Rect clipped = box & cv::Rect(0, 0, picture_width, picture_height);
                if (clipped.width <= 0 || clipped.height <= 0) {
                    continue;
                }

                // the offset is applied so that several detectors may live in
                // the same pipeline without conflicting.
                class_id += params.class_id_offset;

                vp_yolov8_detection detection;
                detection.x = clipped.x;
                detection.y = clipped.y;
                detection.width = clipped.width;
                detection.height = clipped.height;
                detection.class_id = class_id;
                detection.score = confidence;
                detection.label = (class_id >= 0 && params.labels.size() > static_cast<size_t>(class_id))
                    ? params.labels[class_id] : "";

                detections.push_back(detection);
            }
        }

        return true;
    }

    // -------------------------------------------------------------------
    // the decoding of a whole batch.
    // -------------------------------------------------------------------
    //
    // the boxes are NOT scaled here: every picture of a batch may have a
    // different geometry (the cameras do not have the same resolution), so
    // the boxes are kept in the coordinate space of the network and the
    // caller scales them to the picture of their camera.
    bool vp_yolov8_decode_batch(const std::vector<cv::Mat>& raw_outputs,
                                const std::vector<std::string>& output_names,
                                const std::string& output_name,
                                [[maybe_unused]] int input_width,
                                [[maybe_unused]] int input_height,
                                const vp_yolov8_decode_params& params,
                                std::vector<std::vector<vp_yolov8_detection>>& per_image) {
        per_image.clear();

        if (raw_outputs.empty()) {
            return false;
        }

        int index = vp_find_output_index(output_names, output_name);
        if (index < 0) {
            index = 0;
        }
        if (index >= static_cast<int>(raw_outputs.size())) {
            return false;
        }

        const cv::Mat& output = raw_outputs[index];
        if (output.dims != 3) {
            return false;
        }

        const int batch = output.size[0];
        const int channels = output.size[1];
        const int anchors = output.size[2];
        const int num_classes = channels - 4;
        if (num_classes <= 0 || anchors <= 0) {
            return false;
        }

        per_image.resize(batch);

        for (int k = 0; k < batch; k++) {
            const float* data = output.ptr<float>(k);

            std::vector<int> class_ids;
            std::vector<float> confidences;
            std::vector<cv::Rect> boxes;

            for (int i = 0; i < anchors; i++) {
                const float* row = data + i;

                const float center_x = row[0 * anchors];
                const float center_y = row[1 * anchors];
                const float width = row[2 * anchors];
                const float height = row[3 * anchors];

                float best_score = -1.0f;
                int best_class = -1;
                for (int c = 0; c < num_classes; c++) {
                    const float score = row[(4 + c) * anchors];
                    if (score > best_score) {
                        best_score = score;
                        best_class = c;
                    }
                }

                if (best_class < 0 || best_score < params.confidence_threshold) {
                    continue;
                }

                const int box_width = static_cast<int>(width);
                const int box_height = static_cast<int>(height);
                if (box_width <= 0 || box_height <= 0) {
                    continue;
                }

                class_ids.push_back(best_class);
                confidences.push_back(best_score);
                boxes.push_back(cv::Rect(
                    static_cast<int>(center_x - width / 2.0f),
                    static_cast<int>(center_y - height / 2.0f),
                    box_width, box_height));
            }

            const std::vector<int> indices =
                vp_nms(boxes, confidences, class_ids, params);

            auto& out = per_image[k];
            out.reserve(indices.size());
            for (const int& index_i : indices) {
                const cv::Rect& box = boxes[index_i];
                int class_id = class_ids[index_i];
                class_id += params.class_id_offset;

                vp_yolov8_detection detection;
                detection.x = box.x;
                detection.y = box.y;
                detection.width = box.width;
                detection.height = box.height;
                detection.class_id = class_id;
                detection.score = confidences[index_i];
                detection.label = (class_id >= 0 && params.labels.size() > static_cast<size_t>(class_id))
                    ? params.labels[class_id] : "";
                out.push_back(detection);
            }
        }

        return true;
    }
}
