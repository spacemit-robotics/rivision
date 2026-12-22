#pragma once

#include <memory>
#include <mutex>
#include <vector>

#include "vp/nodes/media/vp_hw_device.h"

/*
* ############################################################################
* vp_hw_software_device.h
*
* the software implementation of the vp_hw_device port.
*
* why:
*
* it makes the hardware nodes TESTABLE on a machine that has no
* accelerator.
*
* the software device does exactly what the hardware one does, with the
* memory of the host:
*
*   - the buffers are allocated on the heap, and they are described with
*     the same structure (the dma descriptors are the -1 of the heap, the
*     strides are the same, the formats are the same).
*   - the blending is done by the cpu, with the very same algorithm the
*     2d engine of the device uses: the rgba overlay is blended on the
*     nv12 background, with the alpha of the overlay.
*
* the nodes that use it are the SAME nodes: they do not know whether the
* device behind the port is a piece of silicon or the heap of the host.
* that is the whole point of the port.
*
* it is also the FALLBACK of the hardware nodes: when the device is not
* available (the machine has no dma heap, the sdk is not compiled in), the
* pipeline still works, it is just slower.
* ############################################################################
*/
namespace vp_nodes {

    class vp_hw_software_device : public vp_hw_device {
    public:
        vp_hw_software_device();
        ~vp_hw_software_device() override;

        std::string name() const override { return "software"; }
        bool ready() const override { return true; }

        vp_objects::vp_hw_frame_ptr acquire_buffer(int width, int height,
                                                   vp_objects::vp_hw_pixel_format format) override;

        vp_objects::vp_hw_frame_ptr blend(const vp_objects::vp_hw_frame& background,
                                           const cv::Mat& rgba_overlay) override;

        vp_objects::vp_hw_frame_ptr draw_boxes(const vp_objects::vp_hw_frame& background,
                                                const std::vector<vp_hw_box>& boxes) override;

        // draw the boxes without the rgba overlay.
        //
        // the software device has no dma memory to save: the overlay of the
        // software device is a matrix of the host. the method exists so that
        // the nodes behave the same on a board and on a developer machine.
        vp_objects::vp_hw_frame_ptr draw_boxes_without_overlay(
            const vp_objects::vp_hw_frame& background,
            const std::vector<vp_hw_box>& boxes) override;

        // draw the boxes in place, without a copy: the lease of the pixels
        // of the frame makes it safe.
        bool draw_boxes_zero_copy(vp_objects::vp_hw_frame& picture,
                                  const std::vector<vp_hw_box>& boxes,
                                  bool wait_for_readers) override;

        // draw the boxes AND the labels, without a copy, under ONE lease.
        bool draw_boxes_and_labels_zero_copy(vp_objects::vp_hw_frame& picture,
                                             const std::vector<vp_hw_box>& boxes,
                                             const std::vector<vp_hw_label>& labels,
                                             bool wait_for_readers) override;

        // draw the labels (the text) in the picture of the device.
        bool draw_labels(vp_objects::vp_hw_frame& picture,
                         const std::vector<vp_hw_label>& labels) override;

    private:
        // the memory of one buffer.
        //
        // it is shared with the frame that describes it: the memory of a
        // buffer of the device stays alive as long as the frame does.
        struct vp_software_buffer {
            std::shared_ptr<std::vector<uint8_t>> storage;
            vp_hw_buffer description;
        };

        // the pools of the buffers, one per geometry and format.
        //
        // the device of the hardware reuses its buffers: the pool of the
        // software device does the same, so that the allocation of the
        // memory does not happen at every frame.
        std::mutex m_mutex;
        std::vector<std::shared_ptr<vp_software_buffer>> m_buffers;
    };
}
