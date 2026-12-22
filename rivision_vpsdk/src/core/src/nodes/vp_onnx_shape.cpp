#include "vp/nodes/vp_onnx_shape.h"

#include <cstdint>
#include <cstring>
#include <fstream>
#include <map>
#include <string>
#include <vector>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

namespace vp_nodes {

    namespace {
        // -------------------------------------------------------------------
        // a minimal reader/writer of the protobuf wire format.
        //
        // only the parts that are needed to reach the shape of the inputs and
        // of the outputs of the graph are implemented. the onnx model is a
        // protobuf, and the fields that have to be changed are:
        //
        //   ModelProto.graph          = 7   (a message)
        //   GraphProto.input          = 11  (a repeated message)
        //   GraphProto.output         = 12  (a repeated message)
        //   ValueInfoProto.type       = 2   (a message)
        //   TypeProto.tensor_type     = 1   (a message)
        //   TypeProto.Tensor.shape    = 2   (a message)
        //   TensorShapeProto.dim      = 1   (a repeated message)
        //   Dimension.dim_value       = 1   (a varint)
        //   Dimension.dim_param       = 2   (a string)
        //
        // a dimension that holds a fixed value is turned into a symbolic one:
        // the fixed value is removed and a symbolic name is written instead.
        // -------------------------------------------------------------------

        // the wire types of the protobuf.
        enum vp_wire_type {
            VP_WIRE_VARINT = 0,
            VP_WIRE_64BIT = 1,
            VP_WIRE_LENGTH = 2,
            VP_WIRE_32BIT = 5,
        };

        // a reader of the protobuf wire format.
        class vp_pb_reader {
        public:
            vp_pb_reader(const uint8_t* data, size_t size):
                data_(data), size_(size), pos_(0) {
            }

            bool at_end() const {
                return pos_ >= size_;
            }

            // read the tag of the next field.
            // the field number is in "field", the wire type in "wire".
            bool read_tag(uint32_t& field, uint32_t& wire) {
                uint64_t tag = 0;
                if (!read_varint(tag)) {
                    return false;
                }
                field = static_cast<uint32_t>(tag >> 3);
                wire = static_cast<uint32_t>(tag & 0x7);
                return true;
            }

            // read a varint.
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

            // skip the content of the current field, the wire type is known.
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

            void seek(size_t pos) {
                pos_ = pos;
            }

        private:
            const uint8_t* data_;
            size_t size_;
            size_t pos_;
        };

        // a writer of the protobuf wire format.
        class vp_pb_writer {
        public:
            void write_varint(uint64_t value) {
                do {
                    uint8_t byte = static_cast<uint8_t>(value & 0x7F);
                    value >>= 7;
                    if (value != 0) {
                        byte |= 0x80;
                    }
                    bytes_.push_back(byte);
                } while (value != 0);
            }

            void write_tag(uint32_t field, uint32_t wire) {
                write_varint((static_cast<uint64_t>(field) << 3) | wire);
            }

            void write_bytes(const uint8_t* data, size_t size) {
                bytes_.insert(bytes_.end(), data, data + size);
            }

            const std::vector<uint8_t>& bytes() const {
                return bytes_;
            }

        private:
            std::vector<uint8_t> bytes_;
        };

        // the fields of the onnx messages that are walked through.
        struct vp_onnx_fields {
            static const uint32_t model_graph = 7;
            static const uint32_t graph_input = 11;
            static const uint32_t graph_output = 12;
            static const uint32_t value_info_type = 2;
            static const uint32_t type_tensor_type = 1;
            static const uint32_t tensor_shape = 2;
            static const uint32_t shape_dim = 1;
            static const uint32_t dim_value = 1;
            static const uint32_t dim_param = 2;
        };

        // the length of the encoded tag of a field.
        static size_t tag_length(uint32_t field, uint32_t wire) {
            uint64_t tag = (static_cast<uint64_t>(field) << 3) | wire;
            size_t length = 1;
            while (tag >= 0x80) {
                tag >>= 7;
                length++;
            }
            return length;
        }

        // rewrite the dimensions of a shape.
        //
        // the shape is the content of the TensorShapeProto message. every
        // dimension is rewritten: the fixed value is replaced by a symbolic
        // name, so that the engine accepts any resolution.
        //
        // THE BATCH IS NOT RELAXED:
        //
        // the provider of the npu of the spacemit boards does NOT support a
        // dynamic batch dimension: the batch of the session is PINNED by
        // its first run, and a session whose model declares a batch of B
        // REFUSES a blob whose batch is not B. relaxing the batch would
        // therefore destroy the very property that the batched models rely
        // on, and the framework would not be able to know the batch of the
        // model anymore (the runtime of the vendor erases the shapes).
        //
        // the first dimension of an input is therefore kept as it is, and
        // only the spatial ones (the height and the width) are relaxed.
        //
        // returns true when the shape was changed.
        bool vp_relax_shape(const uint8_t* data, size_t size, std::vector<uint8_t>& out) {
            vp_pb_reader reader(data, size);
            vp_pb_writer writer;
            bool changed = false;
            // the index of the dimension that is read: the batch is the
            // first one.
            int dim_index = 0;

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
                    vp_pb_writer dim_writer;
                    bool dim_changed = false;
                    // the batch (the first dimension) is NOT relaxed.
                    const bool is_batch = (dim_index == 0);

                    while (!dim_reader.at_end()) {
                        uint32_t dim_field = 0;
                        uint32_t dim_wire = 0;
                        if (!dim_reader.read_tag(dim_field, dim_wire)) {
                            return false;
                        }
                        if (dim_field == vp_onnx_fields::dim_value && dim_wire == VP_WIRE_VARINT) {
                            // the fixed value is dropped, it is replaced by a
                            // symbolic dimension below.
                            uint64_t value = 0;
                            if (!dim_reader.read_varint(value)) {
                                return false;
                            }
                            if (is_batch) {
                                // the batch is kept as it is: the provider of
                                // the npu pins it, and the framework needs to
                                // know it.
                                dim_writer.write_tag(dim_field, dim_wire);
                                dim_writer.write_varint(value);
                                continue;
                            }
                            dim_changed = true;
                            continue;
                        }
                        if (dim_field == vp_onnx_fields::dim_param && dim_wire == VP_WIRE_LENGTH) {
                            uint64_t length2 = 0;
                            if (!dim_reader.read_varint(length2)) {
                                return false;
                            }
                            const uint8_t* param_data = dim_reader.current();
                            if (!dim_reader.advance(static_cast<size_t>(length2))) {
                                return false;
                            }
                            // the dimension is already symbolic, it is kept
                            // as it is.
                            dim_writer.write_tag(dim_field, dim_wire);
                            dim_writer.write_varint(length2);
                            dim_writer.write_bytes(param_data, static_cast<size_t>(length2));
                            continue;
                        }
                        // the other fields are copied as they are.
                        const size_t tag_start = dim_reader.position() - (tag_length(dim_field, dim_wire));
                        const size_t content_start = dim_reader.position();
                        if (!dim_reader.skip(dim_wire)) {
                            return false;
                        }
                        dim_writer.write_bytes(dim_data + tag_start, dim_reader.position() - tag_start);
                        (void)content_start;
                    }

                    if (dim_changed) {
                        // a symbolic name is written instead of the fixed
                        // value.
                        const std::string name = "dyn";
                        dim_writer.write_tag(vp_onnx_fields::dim_param, VP_WIRE_LENGTH);
                        dim_writer.write_varint(name.size());
                        dim_writer.write_bytes(reinterpret_cast<const uint8_t*>(name.data()), name.size());
                    }

                    writer.write_tag(field, wire);
                    writer.write_varint(dim_writer.bytes().size());
                    writer.write_bytes(dim_writer.bytes().data(), dim_writer.bytes().size());
                    changed = changed || dim_changed;
                    // the next dimension is the second one: the spatial
                    // dimensions are the ones that are relaxed.
                    dim_index++;
                    continue;
                }

                // the other fields are copied as they are.
                const size_t start = reader.position();
                // rewind to the beginning of the tag.
                const size_t tag_start = start - tag_length(field, wire);
                if (!reader.skip(wire)) {
                    return false;
                }
                writer.write_bytes(data + tag_start, reader.position() - tag_start);
            }

            out = writer.bytes();
            return changed;
        }

        // rewrite the type of a value info (an input or an output of the
        // graph).
        bool vp_relax_value_info(const uint8_t* data, size_t size, std::vector<uint8_t>& out) {
            vp_pb_reader reader(data, size);
            vp_pb_writer writer;
            bool changed = false;

            while (!reader.at_end()) {
                uint32_t field = 0;
                uint32_t wire = 0;
                if (!reader.read_tag(field, wire)) {
                    return false;
                }

                if (field == vp_onnx_fields::value_info_type && wire == VP_WIRE_LENGTH) {
                    uint64_t length = 0;
                    if (!reader.read_varint(length)) {
                        return false;
                    }
                    const uint8_t* type_data = reader.current();
                    if (!reader.advance(static_cast<size_t>(length))) {
                        return false;
                    }

                    // the type message.
                    vp_pb_reader type_reader(type_data, static_cast<size_t>(length));
                    vp_pb_writer type_writer;
                    bool type_changed = false;

                    while (!type_reader.at_end()) {
                        uint32_t t_field = 0;
                        uint32_t t_wire = 0;
                        if (!type_reader.read_tag(t_field, t_wire)) {
                            return false;
                        }
                        if (t_field == vp_onnx_fields::type_tensor_type && t_wire == VP_WIRE_LENGTH) {
                            uint64_t t_length = 0;
                            if (!type_reader.read_varint(t_length)) {
                                return false;
                            }
                            const uint8_t* tt_data = type_reader.current();
                            if (!type_reader.advance(static_cast<size_t>(t_length))) {
                                return false;
                            }

                            // the tensor type message.
                            vp_pb_reader tt_reader(tt_data, static_cast<size_t>(t_length));
                            vp_pb_writer tt_writer;
                            bool tt_changed = false;

                            while (!tt_reader.at_end()) {
                                uint32_t tt_field = 0;
                                uint32_t tt_wire = 0;
                                if (!tt_reader.read_tag(tt_field, tt_wire)) {
                                    return false;
                                }
                                if (tt_field == vp_onnx_fields::tensor_shape && tt_wire == VP_WIRE_LENGTH) {
                                    uint64_t s_length = 0;
                                    if (!tt_reader.read_varint(s_length)) {
                                        return false;
                                    }
                                    const uint8_t* s_data = tt_reader.current();
                                    if (!tt_reader.advance(static_cast<size_t>(s_length))) {
                                        return false;
                                    }

                                    std::vector<uint8_t> new_shape;
                                    const bool shape_changed = vp_relax_shape(s_data, static_cast<size_t>(s_length),
                                                                          new_shape);
                                    tt_writer.write_tag(tt_field, tt_wire);
                                    tt_writer.write_varint(new_shape.size());
                                    tt_writer.write_bytes(new_shape.data(), new_shape.size());
                                    tt_changed = tt_changed || shape_changed;
                                    continue;
                                }
                                const size_t tt_start = tt_reader.position() - tag_length(tt_field, tt_wire);
                                if (!tt_reader.skip(tt_wire)) {
                                    return false;
                                }
                                tt_writer.write_bytes(tt_data + tt_start, tt_reader.position() - tt_start);
                            }

                            type_writer.write_tag(t_field, t_wire);
                            type_writer.write_varint(tt_writer.bytes().size());
                            type_writer.write_bytes(tt_writer.bytes().data(), tt_writer.bytes().size());
                            type_changed = type_changed || tt_changed;
                            continue;
                        }
                        const size_t t_start = type_reader.position() - tag_length(t_field, t_wire);
                        if (!type_reader.skip(t_wire)) {
                            return false;
                        }
                        type_writer.write_bytes(type_data + t_start, type_reader.position() - t_start);
                    }

                    writer.write_tag(field, wire);
                    writer.write_varint(type_writer.bytes().size());
                    writer.write_bytes(type_writer.bytes().data(), type_writer.bytes().size());
                    changed = changed || type_changed;
                    continue;
                }

                const size_t start = reader.position() - tag_length(field, wire);
                if (!reader.skip(wire)) {
                    return false;
                }
                writer.write_bytes(data + start, reader.position() - start);
            }

            out = writer.bytes();
            return changed;
        }

        // rewrite the graph of the model: the shape of the inputs and of the
        // outputs is relaxed.
        bool vp_relax_graph(const uint8_t* data, size_t size, std::vector<uint8_t>& out) {
            vp_pb_reader reader(data, size);
            vp_pb_writer writer;
            bool changed = false;

            while (!reader.at_end()) {
                uint32_t field = 0;
                uint32_t wire = 0;
                if (!reader.read_tag(field, wire)) {
                    return false;
                }

                if ((field == vp_onnx_fields::graph_input || field == vp_onnx_fields::graph_output) &&
                    wire == VP_WIRE_LENGTH) {
                    uint64_t length = 0;
                    if (!reader.read_varint(length)) {
                        return false;
                    }
                    const uint8_t* vi_data = reader.current();
                    if (!reader.advance(static_cast<size_t>(length))) {
                        return false;
                    }

                    std::vector<uint8_t> new_vi;
                    const bool vi_changed = vp_relax_value_info(vi_data, static_cast<size_t>(length), new_vi);

                    writer.write_tag(field, wire);
                    writer.write_varint(new_vi.size());
                    writer.write_bytes(new_vi.data(), new_vi.size());
                    changed = changed || vi_changed;
                    continue;
                }

                const size_t start = reader.position() - tag_length(field, wire);
                if (!reader.skip(wire)) {
                    return false;
                }
                writer.write_bytes(data + start, reader.position() - start);
            }

            out = writer.bytes();
            return changed;
        }

        // rewrite the model: the shape of the graph is relaxed.
        bool vp_relax_model(const std::vector<uint8_t>& in, std::vector<uint8_t>& out) {
            vp_pb_reader reader(in.data(), in.size());
            vp_pb_writer writer;
            bool changed = false;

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

                    std::vector<uint8_t> new_graph;
                    const bool g_changed = vp_relax_graph(g_data, static_cast<size_t>(length), new_graph);

                    writer.write_tag(field, wire);
                    writer.write_varint(new_graph.size());
                    writer.write_bytes(new_graph.data(), new_graph.size());
                    changed = changed || g_changed;
                    continue;
                }

                const size_t start = reader.position() - tag_length(field, wire);
                if (!reader.skip(wire)) {
                    return false;
                }
                writer.write_bytes(in.data() + start, reader.position() - start);
            }

            out = writer.bytes();
            return changed;
        }

        // the path of the relaxed model, next to the original one.
        std::string vp_relaxed_model_path(const std::string& model_path) {
            // the version of the relaxation is part of the name of the file:
            // the models that were relaxed by an older version of the code
            // are STALE (they have a dynamic batch, which the provider of the
            // npu pins anyway), they must not be reused.
            static const char* version = "_dynamic_v2";
            const size_t dot = model_path.find_last_of('.');
            const size_t slash = model_path.find_last_of('/');
            if (dot == std::string::npos || (slash != std::string::npos && dot < slash)) {
                return model_path + version + ".onnx";
            }
            return model_path.substr(0, dot) + version + model_path.substr(dot);
        }
    }

    std::string vp_relax_onnx_input_shape(const std::string& model_path) {
        // the relaxed model is written next to the original one, it is reused
        // when it is already there.
        const std::string relaxed_path = vp_relaxed_model_path(model_path);

        {
            std::ifstream probe(relaxed_path, std::ios::binary);
            if (probe.good()) {
                return relaxed_path;
            }
        }

        std::ifstream stream(model_path, std::ios::binary);
        if (!stream.good()) {
            VP_WARN(vp_utils::string_format("[onnxruntime] cannot read the model '%s'", model_path.c_str()));
            return model_path;
        }
        std::vector<uint8_t> content((std::istreambuf_iterator<char>(stream)),
                                     std::istreambuf_iterator<char>());
        if (content.empty()) {
            return model_path;
        }

        std::vector<uint8_t> relaxed;
        bool changed = false;
        try {
            changed = vp_relax_model(content, relaxed);
        }
        catch (const std::exception& e) {
            VP_WARN(vp_utils::string_format("[onnxruntime] cannot relax the shape of the model '%s': %s",
                                            model_path.c_str(), e.what()));
            return model_path;
        }

        if (!changed) {
            // the model already has a dynamic shape, it is loaded as it is.
            return model_path;
        }

        std::ofstream out(relaxed_path, std::ios::binary);
        if (!out.good()) {
            VP_WARN(vp_utils::string_format("[onnxruntime] cannot write the relaxed model '%s'",
                                            relaxed_path.c_str()));
            return model_path;
        }
        out.write(reinterpret_cast<const char*>(relaxed.data()), relaxed.size());
        out.close();

        VP_INFO(vp_utils::string_format("[onnxruntime] the static input shape of '%s' was relaxed, "
                                        "the relaxed model is '%s'",
                                        model_path.c_str(), relaxed_path.c_str()));
        return relaxed_path;
    }
}
