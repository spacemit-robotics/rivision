#include "vp/nodes/vp_onnx_batch.h"

#include <cstdint>
#include <cstring>
#include <dirent.h>
#include <algorithm>
#include <fstream>
#include <string>
#include <utility>
#include <vector>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

namespace vp_nodes {

    namespace {
        // -------------------------------------------------------------------
        // the reading of the shape of the input of an onnx model.
        //
        // it is done on the RAW protobuf of the file: the onnxruntime is not
        // needed, and it MUST NOT be used, because the provider of the npu
        // erases the shapes of the session (reading them back crashes the
        // process).
        //
        // the walk of the protobuf is the same as the one of vp_onnx_shape.cpp:
        // only the fields that lead to the shape of the first input of the
        // graph are followed.
        //
        //     ModelProto.graph          = 7   (a message)
        //     GraphProto.input          = 11  (a repeated message)
        //     ValueInfoProto.type       = 2   (a message)
        //     TypeProto.tensor_type     = 1   (a message)
        //     TypeProto.Tensor.shape    = 2   (a message)
        //     TensorShapeProto.dim      = 1   (a repeated message)
        //     Dimension.dim_value       = 1   (a varint)
        //     Dimension.dim_param       = 2   (a string)
        // -------------------------------------------------------------------

        enum vp_wire_type {
            VP_WIRE_VARINT = 0,
            VP_WIRE_64BIT = 1,
            VP_WIRE_LENGTH = 2,
            VP_WIRE_32BIT = 5,
        };

        class vp_pb_reader {
        public:
            vp_pb_reader(const uint8_t* data, size_t size):
                data_(data), size_(size), pos_(0) {
            }

            bool at_end() const {
                return pos_ >= size_;
            }

            bool read_tag(uint32_t& field, uint32_t& wire) {
                uint64_t tag = 0;
                if (!read_varint(tag)) {
                    return false;
                }
                field = static_cast<uint32_t>(tag >> 3);
                wire = static_cast<uint32_t>(tag & 0x7);
                return true;
            }

            bool read_varint(uint64_t& value) {
                value = 0;
                int shift = 0;
                while (pos_ < size_) {
                    const uint8_t byte = data_[pos_++];
                    value |= static_cast<uint64_t>(byte & 0x7F) << shift;
                    if ((byte & 0x80) == 0) {
                        return true;
                    }
                    shift += 7;
                    if (shift > 63) {
                        return false;
                    }
                }
                return false;
            }

            bool skip(uint32_t wire) {
                switch (wire) {
                    case VP_WIRE_VARINT: {
                        uint64_t dummy = 0;
                        return read_varint(dummy);
                    }
                    case VP_WIRE_64BIT:
                        return advance(8);
                    case VP_WIRE_LENGTH: {
                        uint64_t length = 0;
                        if (!read_varint(length)) {
                            return false;
                        }
                        return advance(static_cast<size_t>(length));
                    }
                    case VP_WIRE_32BIT:
                        return advance(4);
                    default:
                        return false;
                }
            }

            bool advance(size_t count) {
                if (pos_ + count > size_) {
                    return false;
                }
                pos_ += count;
                return true;
            }

            const uint8_t* current() const {
                return data_ + pos_;
            }

            size_t position() const {
                return pos_;
            }

        private:
            const uint8_t* data_;
            size_t size_;
            size_t pos_;
        };

        struct vp_onnx_fields {
            static const uint32_t model_graph = 7;
            static const uint32_t graph_input = 11;
            static const uint32_t value_info_type = 2;
            static const uint32_t type_tensor_type = 1;
            static const uint32_t tensor_shape = 2;
            static const uint32_t shape_dim = 1;
            static const uint32_t dim_value = 1;
            static const uint32_t dim_param = 2;
        };

        // read the dimensions of a shape.
        bool vp_read_shape(const uint8_t* data, size_t size,
                           std::vector<int64_t>& dims,
                           bool& has_symbolic) {
            vp_pb_reader reader(data, size);
            dims.clear();
            has_symbolic = false;

            while (!reader.at_end()) {
                uint32_t field = 0;
                uint32_t wire = 0;
                if (!reader.read_tag(field, wire)) {
                    return false;
                }
                if (field == vp_onnx_fields::shape_dim && wire == VP_WIRE_LENGTH) {
                    uint64_t length = 0;
                    if (!reader.read_varint(length)) {
                        return false;
                    }
                    const uint8_t* dim_data = reader.current();
                    if (!reader.advance(static_cast<size_t>(length))) {
                        return false;
                    }
                    // the dimension itself.
                    vp_pb_reader dim_reader(dim_data, static_cast<size_t>(length));
                    int64_t value = 0;
                    bool symbolic = false;
                    while (!dim_reader.at_end()) {
                        uint32_t dim_field = 0;
                        uint32_t dim_wire = 0;
                        if (!dim_reader.read_tag(dim_field, dim_wire)) {
                            return false;
                        }
                        if (dim_field == vp_onnx_fields::dim_value &&
                            dim_wire == VP_WIRE_VARINT) {
                            uint64_t v = 0;
                            if (!dim_reader.read_varint(v)) {
                                return false;
                            }
                            value = static_cast<int64_t>(v);
                            continue;
                        }
                        if (dim_field == vp_onnx_fields::dim_param &&
                            dim_wire == VP_WIRE_LENGTH) {
                            uint64_t len2 = 0;
                            if (!dim_reader.read_varint(len2)) {
                                return false;
                            }
                            if (!dim_reader.advance(static_cast<size_t>(len2))) {
                                return false;
                            }
                            symbolic = true;
                            continue;
                        }
                        if (!dim_reader.skip(dim_wire)) {
                            return false;
                        }
                    }
                    if (symbolic) {
                        has_symbolic = true;
                        dims.push_back(-1);
                    }
                    else {
                        dims.push_back(value);
                    }
                    continue;
                }
                if (!reader.skip(wire)) {
                    return false;
                }
            }
            return true;
        }

        // read the shape of the first input of the graph.
        bool vp_read_first_input_shape(const uint8_t* data, size_t size,
                                       std::vector<int64_t>& dims,
                                       bool& has_symbolic) {
            vp_pb_reader reader(data, size);
            dims.clear();
            has_symbolic = false;

            while (!reader.at_end()) {
                uint32_t field = 0;
                uint32_t wire = 0;
                if (!reader.read_tag(field, wire)) {
                    return false;
                }
                if (field == vp_onnx_fields::graph_input && wire == VP_WIRE_LENGTH) {
                    uint64_t length = 0;
                    if (!reader.read_varint(length)) {
                        return false;
                    }
                    const uint8_t* vi_data = reader.current();
                    if (!reader.advance(static_cast<size_t>(length))) {
                        return false;
                    }

                    // the value info.
                    vp_pb_reader vi_reader(vi_data, static_cast<size_t>(length));
                    while (!vi_reader.at_end()) {
                        uint32_t vi_field = 0;
                        uint32_t vi_wire = 0;
                        if (!vi_reader.read_tag(vi_field, vi_wire)) {
                            return false;
                        }
                        if (vi_field == vp_onnx_fields::value_info_type &&
                            vi_wire == VP_WIRE_LENGTH) {
                            uint64_t type_length = 0;
                            if (!vi_reader.read_varint(type_length)) {
                                return false;
                            }
                            const uint8_t* type_data = vi_reader.current();
                            if (!vi_reader.advance(static_cast<size_t>(type_length))) {
                                return false;
                            }

                            // the type.
                            vp_pb_reader type_reader(type_data, static_cast<size_t>(type_length));
                            while (!type_reader.at_end()) {
                                uint32_t t_field = 0;
                                uint32_t t_wire = 0;
                                if (!type_reader.read_tag(t_field, t_wire)) {
                                    return false;
                                }
                                if (t_field == vp_onnx_fields::type_tensor_type &&
                                    t_wire == VP_WIRE_LENGTH) {
                                    uint64_t tt_length = 0;
                                    if (!type_reader.read_varint(tt_length)) {
                                        return false;
                                    }
                                    const uint8_t* tt_data = type_reader.current();
                                    if (!type_reader.advance(static_cast<size_t>(tt_length))) {
                                        return false;
                                    }

                                    // the tensor type.
                                    vp_pb_reader tt_reader(tt_data, static_cast<size_t>(tt_length));
                                    while (!tt_reader.at_end()) {
                                        uint32_t tt_field = 0;
                                        uint32_t tt_wire = 0;
                                        if (!tt_reader.read_tag(tt_field, tt_wire)) {
                                            return false;
                                        }
                                        if (tt_field == vp_onnx_fields::tensor_shape &&
                                            tt_wire == VP_WIRE_LENGTH) {
                                            uint64_t s_length = 0;
                                            if (!tt_reader.read_varint(s_length)) {
                                                return false;
                                            }
                                            const uint8_t* s_data = tt_reader.current();
                                            if (!tt_reader.advance(static_cast<size_t>(s_length))) {
                                                return false;
                                            }
                                            return vp_read_shape(s_data, static_cast<size_t>(s_length),
                                                                 dims, has_symbolic);
                                        }
                                        if (!tt_reader.skip(tt_wire)) {
                                            return false;
                                        }
                                    }
                                }
                                if (!type_reader.skip(t_wire)) {
                                    return false;
                                }
                            }
                        }
                        if (!vi_reader.skip(vi_wire)) {
                            return false;
                        }
                    }
                    // the first input was found.
                    return true;
                }
                if (!reader.skip(wire)) {
                    return false;
                }
            }
            return false;
        }

        // read the shape of the first input of the model.
        bool vp_read_model_input_shape(const std::vector<uint8_t>& content,
                                       std::vector<int64_t>& dims,
                                       bool& has_symbolic) {
            vp_pb_reader reader(content.data(), content.size());
            while (!reader.at_end()) {
                uint32_t field = 0;
                uint32_t wire = 0;
                if (!reader.read_tag(field, wire)) {
                    return false;
                }
                if (field == vp_onnx_fields::model_graph && wire == VP_WIRE_LENGTH) {
                    uint64_t length = 0;
                    if (!reader.read_varint(length)) {
                        return false;
                    }
                    const uint8_t* g_data = reader.current();
                    if (!reader.advance(static_cast<size_t>(length))) {
                        return false;
                    }
                    return vp_read_first_input_shape(g_data, static_cast<size_t>(length),
                                                     dims, has_symbolic);
                }
                if (!reader.skip(wire)) {
                    return false;
                }
            }
            return false;
        }
    }

    std::string vp_batched_model_path(const std::string& model_path, int batch_size) {
        if (batch_size <= 1) {
            return model_path;
        }
        const size_t dot = model_path.find_last_of('.');
        const size_t slash = model_path.find_last_of('/');
        if (dot == std::string::npos || (slash != std::string::npos && dot < slash)) {
            return model_path + "_b" + std::to_string(batch_size) + ".onnx";
        }
        return model_path.substr(0, dot) + "_b" + std::to_string(batch_size) +
               model_path.substr(dot);
    }

    int vp_onnx_declared_batch(const std::string& model_path) {
        std::ifstream stream(model_path, std::ios::binary);
        if (!stream.good()) {
            return 0;
        }
        std::vector<uint8_t> content((std::istreambuf_iterator<char>(stream)),
                                     std::istreambuf_iterator<char>());
        if (content.empty()) {
            return 0;
        }

        std::vector<int64_t> dims;
        bool has_symbolic = false;
        if (!vp_read_model_input_shape(content, dims, has_symbolic)) {
            return 0;
        }
        if (dims.empty() || has_symbolic) {
            // a SYMBOLIC batch is not a batch: the provider of the npu pins
            // the batch of the FIRST run, and the runtime cannot use it.
            return 0;
        }
        const int64_t batch = dims[0];
        if (batch <= 0) {
            return 0;
        }
        return static_cast<int>(batch);
    }

    bool vp_onnx_declares_batch(const std::string& model_path, int batch_size) {
        return vp_onnx_declared_batch(model_path) == batch_size;
    }

    // -------------------------------------------------------------------
    // the auto selection of the batch (P1.7).
    // -------------------------------------------------------------------
    const int vp_auto_batch_candidates[] = {1, 2, 4, 8};
    const int vp_auto_batch_candidate_count =
        static_cast<int>(sizeof(vp_auto_batch_candidates) / sizeof(int));

    // -------------------------------------------------------------------
    // the DISCOVERY of the batched models of a directory.
    // -------------------------------------------------------------------
    //
    // WHY IT EXISTS:
    //
    // the deployment converts a model to the batchs it needs (see the
    // scripts/mkbatch.py: it takes the batch as an argument, it is NOT
    // limited to the powers of two). a runtime that selects the batch from
    // a HARDCODED list is therefore GUESSING about what the deployment did,
    // and a wrong guess is expensive:
    //
    //     the pipeline loads the batch of 8 while the batch of 5 is on the
    //     disk, and it pays (8 - 5) / 8 = 37% of padding for nothing.
    //
    // that is not a theoretical risk: the repository ships a
    // "yolov8n.q_b5.onnx" (a batch of 5) and the scripts/bench_batch_ab.sh
    // runs FIVE cameras: with the list {1, 2, 4, 8} the runtime would have
    // picked the batch of 8.
    //
    // THE RULE:
    //
    // the DISCOVERY is the truth: every file of the directory of the model
    // whose name is the name of the model with the "_b<B>" suffix is a
    // candidate, and the batch B is the one that the file DECLARES (it is
    // read from the protobuf: the suffix is only a hint, the declaration is
    // the truth).
    //
    // the list of the powers of two is only the FALLBACK, used when the
    // directory cannot be read (a model that is given by an absolute path
    // on another mount, a permission problem): the behaviour then is the
    // historical one.
    // -------------------------------------------------------------------

    // the directory of a path ("." when the path has no directory).
    std::string vp_dirname_of(const std::string& path) {
        const size_t slash = path.find_last_of('/');
        if (slash == std::string::npos) {
            return ".";
        }
        if (slash == 0) {
            return "/";
        }
        return path.substr(0, slash);
    }

    // the name of a file ("." when the path ends with a slash).
    std::string vp_basename_of(const std::string& path) {
        const size_t slash = path.find_last_of('/');
        if (slash == std::string::npos) {
            return path;
        }
        return path.substr(slash + 1);
    }

    // the stem of a file: the name without the extension.
    std::string vp_stem_of(const std::string& path) {
        const size_t dot = path.find_last_of('.');
        const size_t slash = path.find_last_of('/');
        if (dot == std::string::npos ||
            (slash != std::string::npos && dot < slash)) {
            return path;
        }
        return path.substr(0, dot);
    }

    // the extension of a file ("" when it has none).
    std::string vp_extension_of(const std::string& path) {
        const size_t dot = path.find_last_of('.');
        const size_t slash = path.find_last_of('/');
        if (dot == std::string::npos ||
            (slash != std::string::npos && dot < slash)) {
            return "";
        }
        return path.substr(dot);
    }

    // the batch encoded in the "_b<B>" suffix of a file name (0 when the
    // name does not carry one).
    //
    // it parses the number, so that a batch of 5 or of 12 is recognised as
    // well as a power of two.
    int vp_batch_of_suffix(const std::string& stem) {
        // the stem must END with "_b<B>": it needs at least three
        // characters ("_b5").
        if (stem.size() < 3) {
            return 0;
        }
        // the digits are at the end of the name.
        size_t first_digit = stem.size();
        while (first_digit > 0) {
            const char c = stem[first_digit - 1];
            if (c < '0' || c > '9') {
                break;
            }
            first_digit--;
        }
        if (first_digit == stem.size()) {
            // no digit at the end: the name does not carry a batch.
            return 0;
        }
        // the "_b" must be right before the digits: the name ends with
        // "..._b<B>", so the 'b' is the character just before the digits
        // and the '_' is the one before the 'b'.
        if (first_digit < 2) {
            return 0;
        }
        if (stem[first_digit - 1] != 'b' || stem[first_digit - 2] != '_') {
            return 0;
        }
        // the value: it must be a sane batch.
        int64_t value = 0;
        for (size_t i = first_digit; i < stem.size(); i++) {
            value = value * 10 + (stem[i] - '0');
            if (value > 1024) {
                // a batch of more than 1024 is not a batch: it is a file
                // whose name happens to end like that.
                return 0;
            }
        }
        if (value <= 0) {
            return 0;
        }
        return static_cast<int>(value);
    }

    // the batched models of the directory of a model.
    //
    // it returns the pairs (batch, path) of the files whose name is the
    // name of the model with the "_b<B>" suffix, sorted by the batch.
    //
    // it is EMPTY when the directory cannot be read: the caller then falls
    // back on the hardcoded list.
    std::vector<std::pair<int, std::string>> vp_discover_batched_models(
        const std::string& model_path) {
        std::vector<std::pair<int, std::string>> found;

        const std::string dir = vp_dirname_of(model_path);
        const std::string base_name = vp_basename_of(model_path);
        const std::string ext = vp_extension_of(base_name);

        // the STEM of the FAMILY of the model: it is the stem of the file,
        // without the "_b<B>" suffix when the file already carries one.
        //
        // it is what makes the discovery work from ANY file of the family:
        // a caller that gives "yolov8n.q_b2.onnx" must still find
        // "yolov8n.q_b5.onnx".
        std::string stem = vp_stem_of(base_name);
        const int own_batch = vp_batch_of_suffix(stem);
        if (own_batch > 0) {
            stem = stem.substr(0, stem.size() - std::to_string(own_batch).size() - 2);
        }
        if (stem.empty()) {
            return found;
        }

        DIR* handle = opendir(dir.c_str());
        if (handle == nullptr) {
            return found;
        }

        // the prefix of the batched files: the stem of the model and the
        // "_b" of the suffix.
        const std::string prefix = stem + "_b";

        while (struct dirent* entry = readdir(handle)) {
            const std::string name = entry->d_name;
            if (name.size() <= prefix.size()) {
                continue;
            }
            if (name.compare(0, prefix.size(), prefix) != 0) {
                continue;
            }
            // the extension must be the one of the model: a "_b5.txt" is
            // not a model.
            if (!ext.empty() && vp_extension_of(name) != ext) {
                continue;
            }
            // the suffix must encode a batch.
            const int batch = vp_batch_of_suffix(vp_stem_of(name));
            if (batch <= 0) {
                continue;
            }
            found.emplace_back(batch, dir + "/" + name);
        }
        closedir(handle);

        // the smallest batch first: the caller takes the first one that
        // covers the cameras.
        std::sort(found.begin(), found.end(),
                  [](const std::pair<int, std::string>& a,
                     const std::pair<int, std::string>& b) {
                      if (a.first != b.first) {
                          return a.first < b.first;
                      }
                      return a.second < b.second;
                  });
        return found;
    }

    vp_auto_batch vp_select_auto_batch(const std::string& model_path,
                                        int camera_count) {
        vp_auto_batch result;
        if (model_path.empty() || camera_count <= 0) {
            return result;
        }

        // ----------------------------------------------------------------
        // the ORDER of the candidates.
        // ----------------------------------------------------------------
        //
        // the smallest batch that covers the cameras is the best one: the
        // padding is the waste, and it grows with the batch.
        //
        //     B = min { k : k >= N_cameras }
        //
        // the candidates that are SMALLER than the number of the cameras
        // are skipped: a batch that is smaller than the number of the
        // cameras would make the frames queue (the latency would grow) and
        // it would not be a real gain.
        // ----------------------------------------------------------------

        // ----------------------------------------------------------------
        // the CANDIDATES.
        // ----------------------------------------------------------------
        //
        // they are the files that REALLY exist:
        //
        //   - the model itself, with the batch it DECLARES (it is the
        //     usual case: the deployment prepared the models),
        //   - the batched files of the family that are on the disk.
        //
        // the DISCOVERY is the truth about what the deployment prepared: it
        // does not assume that the batchs are the powers of two.
        std::vector<std::pair<int, std::string>> candidates;

        const int declared = vp_onnx_declared_batch(model_path);
        if (declared > 0) {
            candidates.emplace_back(declared, model_path);
        }

        for (const auto& item : vp_discover_batched_models(model_path)) {
            // the DECLARATION of the file is the truth: the suffix is only
            // a hint, and a file whose name and content disagree must not
            // be used.
            const int real = vp_onnx_declared_batch(item.second);
            if (real <= 0) {
                continue;
            }
            candidates.emplace_back(real, item.second);
        }

        // the smallest batch that covers the cameras wins. when two files
        // declare the same batch, the model itself wins: it is the one the
        // application asked for.
        std::sort(candidates.begin(), candidates.end(),
                  [&model_path](const std::pair<int, std::string>& a,
                                const std::pair<int, std::string>& b) {
                      if (a.first != b.first) {
                          return a.first < b.first;
                      }
                      const bool a_is_model = (a.second == model_path);
                      const bool b_is_model = (b.second == model_path);
                      if (a_is_model != b_is_model) {
                          return a_is_model;
                      }
                      return a.second < b.second;
                  });

        for (const auto& item : candidates) {
            if (item.first < camera_count) {
                continue;
            }
            result.batch = item.first;
            result.path = item.second;
            return result;
        }

        // ----------------------------------------------------------------
        // the FALLBACK: the hardcoded list of the powers of two.
        // ----------------------------------------------------------------
        //
        // it is used when the directory could not be read (the model is on
        // another mount, a permission problem): the behaviour is then the
        // historical one.
        for (int i = 0; i < vp_auto_batch_candidate_count; i++) {
            const int batch = vp_auto_batch_candidates[i];
            if (batch < camera_count) {
                continue;
            }

            if (vp_onnx_declares_batch(model_path, batch)) {
                result.batch = batch;
                result.path = model_path;
                return result;
            }

            // the file with the "_b<B>" suffix is the one of the
            // conversion (see the scripts/mkbatch.py).
            const std::string suffixed = vp_batched_model_path(model_path, batch);
            if (suffixed != model_path &&
                vp_onnx_declares_batch(suffixed, batch)) {
                result.batch = batch;
                result.path = suffixed;
                return result;
            }
        }

        // nothing was found: the caller keeps its own batch, and the node
        // pads the batch (the historical behaviour, which always works).
        return result;
    }

    // ----------------------------------------------------------------
    // the RESOLUTION of the batch of a model.
    // ----------------------------------------------------------------
    vp_batch_resolution vp_resolve_batch(const std::string& model_path,
                                         int wanted_batch) {
        vp_batch_resolution result;
        result.wanted_batch = wanted_batch;

        if (wanted_batch <= 0) {
            // the caller does not care: the batch of the file is taken.
            result.declared_batch = vp_onnx_declared_batch(model_path);
            result.path = model_path;
            result.exact = true;
            return result;
        }

        // ----------------------------------------------------------------
        // the CASE 1: the file of the caller declares the wanted batch.
        // ----------------------------------------------------------------
        //
        // it is the usual case, and it is the only one that needs no
        // search: the deployment prepared the right file.
        if (vp_onnx_declares_batch(model_path, wanted_batch)) {
            result.declared_batch = wanted_batch;
            result.path = model_path;
            result.exact = true;
            return result;
        }

        // ----------------------------------------------------------------
        // the CASE 2: the family of the file holds the file that declares
        // the wanted batch.
        // ----------------------------------------------------------------
        //
        // the deployment prepared several batches of the same model (the
        // scripts/mkbatch.py converts a model to any batch), and the
        // caller was given one of them. the file that declares the wanted
        // batch is then found in the directory of the family.
        const auto candidates = vp_discover_batched_models(model_path);
        for (const auto& item : candidates) {
            if (item.first != wanted_batch) {
                continue;
            }
            // the suffix is only a HINT: the declaration of the file is
            // the truth. the file is accepted only when it really declares
            // the wanted batch.
            if (!vp_onnx_declares_batch(item.second, wanted_batch)) {
                continue;
            }
            result.declared_batch = wanted_batch;
            result.path = item.second;
            result.exact = true;
            return result;
        }

        // ----------------------------------------------------------------
        // the CASE 3: the wanted batch is ONE, and the family holds the
        // file that declares it.
        // ----------------------------------------------------------------
        //
        // a batch of ONE does not need the "_b1" suffix (the convention of
        // the folder of the models keeps the original name for it), but the
        // deployment may have produced it anyway. the search of the family
        // covers it: the discovery accepts the files whose declaration is
        // ONE, whatever their name is.
        if (wanted_batch == 1) {
            for (const auto& item : candidates) {
                if (vp_onnx_declares_batch(item.second, 1)) {
                    result.declared_batch = 1;
                    result.path = item.second;
                    result.exact = true;
                    return result;
                }
            }
        }

        // ----------------------------------------------------------------
        // the FAILURE.
        // ----------------------------------------------------------------
        //
        // no file of the family declares the wanted batch. the batch of
        // the file that the caller gave is reported, so that the caller
        // can say what the deployment should have prepared.
        result.declared_batch = vp_onnx_declared_batch(model_path);
        result.path = model_path;
        result.exact = false;
        return result;
    }
}
