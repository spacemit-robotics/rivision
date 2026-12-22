#pragma once

#include <memory>
#include <string>

#include "vp/nodes/media/vp_hw_device.h"

/*
* ############################################################################
* vp_hw_device_factory.h
*
* the factory that gives the device the pipeline must use.
*
* why a factory:
*
* a pipeline that runs on an accelerator must be written ONCE: the same
* code must work on a board that has the hardware and on a developer
* machine that has none. the only difference is the device behind the port:
*
*     auto device = vp_nodes::vp_make_hw_device();
*     osd->set_device(device);
*
* the factory picks the implementation that is REALLY usable on this
* machine, in this order:
*
*   1. the hardware device (the mpp one), when the sdk of the board is
*      compiled in AND the board is really there (the dma heap of the
*      kernel, the pools of the video buffer module, the 2d engine),
*   2. the software device, otherwise.
*
* the software device emulates the hardware one with the memory of the host:
* the whole logic of the pipeline (the flow of the frames, the ownership of
* the buffers, the blending, the fallback) is therefore verified on a
* machine that has no accelerator at all.
*
* it NEVER returns null: a pipeline that asks for a device always gets one,
* the worst case being the software one. a pipeline that must NOT fall back
* can check the name of the device (see hw_device_name) or the ready flag.
* ############################################################################
*/
namespace vp_nodes {

    // the implementation of the device that the factory picks.
    enum class vp_hw_device_kind {
        // the hardware device of the board.
        hardware = 0,
        // the software device: the buffers are the heap of the host.
        software = 1,
    };

    // make the device the pipeline must use.
    //
    // it never returns null: the software device is the fallback.
    std::shared_ptr<vp_hw_device> vp_make_hw_device();

    // make the device the pipeline must use, with a PREFERENCE.
    //
    // when prefer_hardware is true and the hardware device is not usable,
    // the software device is returned anyway: the caller can check the
    // result with hw_device_is_hardware to know what it got.
    //
    // when prefer_hardware is false, the software device is returned
    // directly: the pipeline does not even try the hardware.
    std::shared_ptr<vp_hw_device> vp_make_hw_device(bool prefer_hardware);

    // the kind of the device.
    vp_hw_device_kind hw_device_kind_of(const std::shared_ptr<vp_hw_device>& device);

    // true when the device is the hardware one.
    bool hw_device_is_hardware(const std::shared_ptr<vp_hw_device>& device);
}
