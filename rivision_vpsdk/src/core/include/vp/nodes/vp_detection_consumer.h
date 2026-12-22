#pragma once

#include <opencv2/core.hpp>

#include "vp/nodes/vp_detection_slot.h"

/*
* ############################################################################
* vp_detection_consumer.h
*
* the INTERFACE of the things that consume the results of a detector.
*
* ############################################################################
* WHY:
*
* a detector publishes its results in a vp_detection_slot, and several
* things consume them:
*
*   - the osd node, which DRAWS them,
*   - the watcher of the sdk, which DELIVERS them to the application,
*   - the cascade node, which CROPPS the boxes and runs a second model on
*     the crops.
*
* the last one needs something the first two do not need: the PICTURE that
* the detector worked on.  a consumer that only wants the boxes does not
* need it, and a consumer that wants the pixels (a vlm that describes the
* scene, a cascade that crops the boxes) cannot get them from the slot:
* the slot holds a WEAK reference to the meta of the frame, and the meta
* may be gone by the time the consumer runs.
*
* the interface below is the CONTRACT of the detector towards its
* consumers: it hands over the result AND the working picture, in ONE
* call, and the picture is the host copy that the detector has ALREADY
* made for its own inference (there is no second copy of the camera
* picture).
*
* WHY IT IS NOT A NODE:
*
* a node of the frame path would force the video to wait for the
* consumer: the frame would go through the cascade, and the rate of the
* video would be the rate of the SLOWEST stage.  the consumers of the
* detections are therefore NOT in the frame path: the detector PUSHES the
* results to them, and it goes on.
*
* ############################################################################
*/
namespace vp_nodes {

    // the interface of a consumer of the results of a detector.
    class vp_detection_consumer {
    public:
        virtual ~vp_detection_consumer() = default;

        // ----------------------------------------------------------------
        // the RESULT of a detection, and the PICTURE it was made on.
        // ----------------------------------------------------------------
        //
        // the picture is the host copy at the resolution of the NETWORK of
        // the detector (the picture the inference really worked on).  it
        // is empty when the detector could not read the picture.
        //
        // the call MUST be QUICK: it is called from the decode thread of
        // the detector, and the detector is the most expensive stage of
        // the pipeline.  a consumer that has work to do puts it in a
        // queue and returns.
        virtual void on_detection(const vp_detection_slot::vp_detection_result& result,
                                  const cv::Mat& picture) = 0;
    };
}
