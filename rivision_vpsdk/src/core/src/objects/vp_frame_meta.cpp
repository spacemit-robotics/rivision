#include <iterator>

#include "vp/objects/vp_frame_meta.h"

namespace vp_objects {

    vp_frame_meta::vp_frame_meta(cv::Mat frame, int frame_index, int channel_index, int original_width, int original_height, int fps):
        vp_meta(vp_meta_type::FRAME, channel_index),
        frame_index(frame_index),
        fps(fps),
        original_width(original_width),
        original_height(original_height),
        frame(frame) {
            assert(!frame.empty());
    }

    // the meta of a frame that lives in the memory of an accelerator.
    //
    // the frame member is left empty: the picture has not been copied to
    // the host. the geometry is taken from the hardware frame, so that the
    // meta describes the picture correctly even though the pixels are not
    // there yet.
    vp_frame_meta::vp_frame_meta(vp_hw_frame_ptr hw_frame, int frame_index, int channel_index, int original_width, int original_height, int fps):
        vp_meta(vp_meta_type::FRAME, channel_index),
        frame_index(frame_index),
        fps(fps),
        original_width(original_width > 0 ? original_width : (hw_frame ? hw_frame->width : 0)),
        original_height(original_height > 0 ? original_height : (hw_frame ? hw_frame->height : 0)),
        hw_frame(hw_frame) {
        assert(hw_frame != nullptr);
    }
    
    // copy constructor of vp_frame_meta would NOT be called at most time.
    // only when it flow through vp_split_node with vp_split_node::split_with_deep_copy==true.
    // in fact, all kinds of meta would NOT be copyed in its lifecycle, we just pass them by poniter most time.
    vp_frame_meta::        vp_frame_meta(const vp_frame_meta& meta): 
        vp_meta(meta),
        frame_index(meta.frame_index),
        branch_id(meta.branch_id),
        source_channel_index(meta.source_channel_index),
        fps(meta.fps),
        pts_us(meta.pts_us),
        original_width(meta.original_width),
        original_height(meta.original_height),
        description(meta.description) {
            // deep copy frame data
            this->frame = meta.frame.clone();
            this->infer_frame = meta.infer_frame.clone();
            this->osd_frame = meta.osd_frame.clone();
            this->mask = meta.mask.clone();

            // the hardware frame is NOT deep copied: the buffer lives in the
            // memory of a device and the framework cannot clone it.
            //
            // the shared_ptr shares the ownership instead: the buffer is
            // given back to the device when the LAST reference to it
            // disappears, whoever holds it. the branches of a split that
            // share the frame meta therefore share the buffer, which is
            // what they must do: they read the same picture.
            //
            // a node that MODIFIES the pixels of a hardware frame must
            // allocate its own buffer, it must never write in the buffer it
            // received.
            this->hw_frame = meta.hw_frame;
            this->hw_osd_frame = meta.hw_osd_frame;

            // deep copy targets
            for(auto& i: meta.targets) {
                this->targets.push_back(i->clone());
            }
            // deep copy pose targets
            for(auto& i: meta.pose_targets) {
                this->pose_targets.push_back(i->clone());
            }
            // deep copy face targets
            for(auto& i: meta.face_targets) {
                this->face_targets.push_back(i->clone());
            }
            // deep copy text targets
            for(auto& i: meta.text_targets) {
                this->text_targets.push_back(i->clone());
            }
            // deep copy ba results
            for(auto& i: meta.ba_results) {
                this->ba_results.push_back(i->clone());
            }
    }
    
    vp_frame_meta::~vp_frame_meta() {

    }

    // materialize the picture of the meta on the host, when it is not there
    // yet.
    //
    // the rules:
    //
    //   - the frame member is already filled: nothing to do. this is the
    //     case of every pipeline that runs on the host, the cost is a
    //     branch.
    //   - there is no hardware frame: the meta does not hold a picture at
    //     all. it is an error, it returns false.
    //   - the hardware frame cannot be read by the host (a compressed
    //     frame of a device): the device must decode it first. it returns
    //     false.
    //   - the producer of the hardware frame did not provide the
    //     conversion callback: the framework cannot guess the layout of the
    //     memory of the device. it returns false.
    //
    // the conversion callback is the ONLY way the picture comes back: it
    // belongs to the producer of the frame, it is the one that knows how
    // the buffer is laid out and how it is mapped.
    bool vp_frame_meta::ensure_cpu_frame() {
        // the common case: the picture is already there.
        if (!frame.empty()) {
            return true;
        }
        // no picture at all.
        if (hw_frame == nullptr) {
            return false;
        }
        // the pixels of a compressed frame of a device are not addressable
        // by the host.
        if (!vp_hw_pixel_format_is_host_readable(hw_frame->pixel_format)) {
            return false;
        }
        // the producer did not provide the way to read the buffer.
        if (!hw_frame->to_cpu) {
            return false;
        }
        // the conversion failed.
        if (!hw_frame->to_cpu(frame)) {
            frame.release();
            return false;
        }
        return !frame.empty();
    }

    std::shared_ptr<vp_meta> vp_frame_meta::clone() {
        // just call copy constructor and return new pointer
        return std::make_shared<vp_frame_meta>(*this);
    }

    std::vector<std::shared_ptr<vp_frame_target>> vp_frame_meta::get_targets_by_ids(const std::vector<int>& ids) {
        std::vector<std::shared_ptr<vp_objects::vp_frame_target>> results;
        for(auto& t: targets) {
            if (std::find(ids.begin(), ids.end(), t->track_id) != ids.end()) {
                results.push_back(t);
            }
        }
        return results;
    }
}