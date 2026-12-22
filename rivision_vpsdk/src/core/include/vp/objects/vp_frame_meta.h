#pragma once

#include <vector>
#include <opencv2/core/core.hpp>

#include "vp/objects/vp_meta.h"
#include "vp/objects/vp_frame_target.h"
#include "vp/objects/vp_frame_pose_target.h"
#include "vp/objects/vp_frame_face_target.h"
#include "vp/objects/vp_frame_text_target.h"
#include "vp/objects/ba/vp_ba_result.h"
#include "vp/objects/vp_hw_frame.h"
/*
* ##########################################
* how does frame meta work?
* ##########################################
* frame meta, holding all data(targets/elements/...) of current frame in the video scene. frame meta are independent and don't know about each other, neither its previous frames nor next frames.
* the data in frame meta is just telling us what **current frame** is so we can not get something like 'state-switch' from a single frame meta. 
* if you need know when the 'state-switch' happen, for example, you want to notify to cloud via restful api if state changed(ignore if it's keeping), 
* you need cache previous frame meta(maybe partial data) in your custom node first and then compare with each other to figure out if it has changed.
* 
* frame meta works like our eyes, by taking a glance at the frame in video we can see what the picture is and how many targets are there.
* but if you want to  know something like state-switch, for example, a person was walking and then stop or it stop for a while and then start to walk, you have to see(cache) more frames.
* 
* see more implementation of 'vp_track_node' and 'vp_msg_broker_node' which saved history frame meta data and then work based on them.
* 1. vp_track_node          : save previous locations of targets and then do tracking based on them, we need see more frames to track targets in video.
* 2. vp_msg_broker_node     : save previous ba_flags and then do notifying based on them, we need see more frames to check if state-switch has happened.
* ##########################################
*/ 
namespace vp_objects {
    // frame meta, which contains frame-related data. it is kind of important meta in pipeline.
    class vp_frame_meta: public vp_meta {
    private:
        /* data */
    public:
        vp_frame_meta(cv::Mat frame, int frame_index = -1, int channel_index = -1, int original_width = 0, int original_height = 0, int fps = 0);
        ~vp_frame_meta();

        // build a meta that carries a frame living in the memory of an
        // accelerator.
        //
        // the frame member is left empty on purpose: the picture has not
        // been copied to the host yet. the nodes that need it call
        // ensure_cpu_frame().
        vp_frame_meta(vp_hw_frame_ptr hw_frame, int frame_index = -1, int channel_index = -1, int original_width = 0, int original_height = 0, int fps = 0);

        // define copy constructor since we need deep copy operation.
        vp_frame_meta(const vp_frame_meta& meta);

        // frame the meta belongs to, filled by src nodes.
        int frame_index;

        // the id of the branch the meta belongs to, filled by the split node
        // when it copies the meta for its subscribers. it is -1 when the meta
        // did not go through a split node.
        // it is needed to tell apart the results of the parallel branches of
        // a split node: the branches do not deliver the same frame indexes
        // (they drop different frames when they are slower than the source),
        // so the frame index alone cannot be used to match them.
        int branch_id = -1;

        // ------------------------------------------------------------------
        // the SOURCE camera of the frame.
        // ------------------------------------------------------------------
        //
        // it is the identity of the PHYSICAL camera the picture comes from,
        // and it is NOT the identity of the stream: a branch (the fan-out)
        // OVERWRITES the channel with the index of the published stream
        // (0..11) and keeps the source camera here.
        //
        // WHY IT IS NEEDED:
        //
        // the tracker of the detections is keyed by the SOURCE camera: the
        // three streams of a camera are the SAME picture, and they must
        // SHARE the ids of their tracker, or a count of the objects counts
        // a person three times (once per stream).
        //
        // it is -1 when the meta did not go through a branch: the frame comes
        // straight from a camera, and the channel IS the source.
        int source_channel_index = -1;

        // fps for current video.
        int fps;

        // the TIMESTAMP of the frame, in microseconds.
        //
        // it is the timestamp of the PICTURE, and it is carried by the meta
        // so that every node downstream can age a result: the detectors
        // stamp their results with it, the osd knows how old the boxes it
        // draws are, and the application knows the age of the result it
        // receives (Detection::pts_us).
        //
        // it is 0 when the picture has no timestamp: the frames the
        // application pushes may carry one (ImageView::pts_us), and the
        // frames that come from the decoder carry the timestamp of the
        // stream (vp_hw_frame::pts_us).
        //
        // WHY IT IS A MEMBER AND NOT ONLY A FIELD OF THE HARDWARE FRAME:
        //
        // the hardware frame is empty on the pipelines that run on the
        // host (the application pushes the pictures), and the timestamp
        // would then be lost.
        uint64_t pts_us = 0;

        // the TIMESTAMP of the picture, with the hardware frame as the
        // fallback.
        //
        // it is the accessor the nodes must use: the meta carries its own
        // timestamp, and the hardware frame carries the one of the stream.
        uint64_t frame_pts_us() const {
            if (pts_us != 0) {
                return pts_us;
            }
            return hw_frame ? hw_frame->pts_us : 0;
        }

        // orignal frame width, fiiled by src nodes.
        int original_width;
        // original frame height, filled by src nodes.
        int original_height;

        // image data the meta holds, filled by src nodes.
        // deep copy needed here for this member.
        cv::Mat frame;

        // the picture the INFERENCE works on, when it is not the picture of
        // the meta itself.
        //
        // it is used by the nodes that read the picture of a device at the
        // resolution of their network input: the picture of the device is
        // scaled WHILE it is converted, and the result is put HERE, not in
        // the frame member.
        //
        // why not in the frame member:
        //
        //   - the frame member is the picture of the PIPELINE. the osd nodes
        //     draw their overlays on it, at the geometry of the stream. a
        //     picture that was resized for an inference would be drawn with
        //     the boxes of a full hd picture, on a 640x640 canvas: the
        //     result is garbage.
        //   - the frame member is empty when the picture lives in the
        //     memory of a device. the other nodes of the pipeline read the
        //     device frame directly, they never look at the frame member.
        //
        // it is empty when the inference works on the picture of the meta.
        cv::Mat infer_frame;

        // the picture the inference works on: the infer_frame member when it
        // is there, the frame member otherwise.
        cv::Mat inference_picture() const {
            return infer_frame.empty() ? frame : infer_frame;
        }

        // the SAME picture, when it lives in the memory of an accelerator.
        //
        // why:
        //
        // a pipeline that runs on a hardware engine does NOT move the
        // pictures through the heap of the host: the decoder writes them in
        // the memory of the device, the engine reads them there, and the
        // encoder reads them there too. the cv::Mat of the meta cannot carry
        // that: it owns a buffer of the host heap, it knows nothing about the
        // dma buffers nor about the pixel formats of the devices.
        //
        // this member carries the description of the device frame (see
        // vp_hw_frame). when it is set, the frame member may be EMPTY: the
        // picture has not been copied to the host yet.
        //
        // the nodes that need the pixels on the host call
        // ensure_cpu_frame(): it materializes the frame member ON DEMAND,
        // and only when it is really needed. a pipeline that stays on the
        // device never pays the price of the copy.
        //
        // it is a shared_ptr: the buffer belongs to the device, it is given
        // back to the device when the LAST reference to it disappears (see
        // vp_hw_frame::buffer_owner).
        vp_objects::vp_hw_frame_ptr hw_frame;

        // the SAME picture, with the overlays blended in by the device.
        //
        // it is the hardware counterpart of the osd_frame member: the osd
        // node, when it runs on the device, does not draw on the cpu, it
        // asks the 2d engine of the device to blend the overlays in the
        // memory of the device, and it puts the RESULT here.
        //
        // it is null when there is no hardware osd: the picture of the
        // device is then the one of the hw_frame member.
        vp_objects::vp_hw_frame_ptr hw_osd_frame;

        // materialize the picture of the meta on the host, when it is not
        // there yet.
        //
        // it returns true when the frame member holds the picture of the
        // meta after the call.
        //
        // it is a no-op (and returns true) when the frame member is already
        // filled: the common case, the pipelines that run on the host.
        //
        // it returns false when the picture cannot be brought back to the
        // host: the meta has no hw_frame, or the hw_frame cannot be read by
        // the host (a compressed frame of a device, for instance), or the
        // producer of the frame did not provide the conversion callback.
        bool ensure_cpu_frame();

        // true when the meta holds a frame that lives in the memory of an
        // accelerator.
        bool has_hw_frame() const { return hw_frame != nullptr; }

        // the geometry of the picture of the meta.
        //
        // they are the geometry of the frame member when the picture is on
        // the host, and the geometry of the ORIGINAL picture (the one of the
        // device) when it is not.
        //
        // they are needed by the nodes that work on a picture that is NOT
        // the one of the meta: the detectors that read the picture of the
        // device at the resolution of their network input decode their
        // boxes in the coordinate space of the network, and they have to
        // scale them back to the geometry of the original picture.
        //
        // the original geometry is the one of the stream: it does not change
        // when the picture is resized for the inference.
        int picture_width() const {
            return frame.empty() ? original_width : frame.cols;
        }
        int picture_height() const {
            return frame.empty() ? original_height : frame.rows;
        }

        // osd image data the meta holds, filled by osd node if exists.
        // deep copy needed here for this member.
        cv::Mat osd_frame;

        // mask for the WHOLE frame, filled by Semantic Segmentation nodes if exists.
        // deep copy needed here for this member.
        cv::Mat mask;

        // text description for frame (output from LLM)
        std::string description;

        // targets created/appended by primary infer nodes, and then updated by secondary infer nodes if exist.
        // it is shared_ptr<...> type just to keep same as elements.
        // deep copy needed here for this member.
        std::vector<std::shared_ptr<vp_objects::vp_frame_target>> targets;

        // pose targets created/appened by primary infer nodes.
        std::vector<std::shared_ptr<vp_objects::vp_frame_pose_target>> pose_targets;

        // face targets created/appened by primary infer nodes.
        std::vector<std::shared_ptr<vp_objects::vp_frame_face_target>> face_targets;

        // text targets created/appened by primary infer nodes.
        std::vector<std::shared_ptr<vp_objects::vp_frame_text_target>> text_targets;

        // ba results created/appened by ba nodes.
        std::vector<std::shared_ptr<vp_objects::vp_ba_result>> ba_results;
        
        // get target ptrs by target ids in current frame, ONLY supports vp_frame_target
        std::vector<std::shared_ptr<vp_frame_target>> get_targets_by_ids(const std::vector<int>& ids);

        // copy myself
        virtual std::shared_ptr<vp_meta> clone() override;
    };

}