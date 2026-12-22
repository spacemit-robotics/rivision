#pragma once

#include <memory>
#include <string>

#include <opencv2/core.hpp>

#include "vp/nodes/vp_node.h"
#include "vp/nodes/media/vp_hw_device.h"
#include "vp/objects/vp_hw_frame.h"

/*
* ############################################################################
* vp_hw_upload_node.h
*
* the node that UPLOADS the pictures of the host in the memory of a device.
*
* ############################################################################
* WHY IT EXISTS:
*
* the applications that push their own pictures (a camera driver, a file, a
* test harness) produce pictures in the memory of the host.  the hardware
* encoder of the board cannot take them: it reads the dma buffers of the
* decoder through their file descriptor, and a buffer of the heap of the
* host has no file descriptor.
*
* without this node, such a pipeline has TWO options, and both are bad:
*
*   1. it does not publish anything (the results are delivered by the
*      callback only), and the application loses the stream,
*   2. it falls back on the software encoder (the FFmpeg one), and the cpu
*      burns its cycles on the encoding of every picture.
*
* this node sits BETWEEN the source and the osd:
*
*     app_src --> upload --> osd --> destination
*
* it allocates a dma buffer of the device, it converts the picture of the
* host into the nv12 format of the device, and it writes the pixels where
* they lie (the dma heap of the kernel is mmap'ed PROT_READ|PROT_WRITE, so
* the cpu writes the picture of the device without any copy of the device to
* the host).
*
* the cost is the conversion of the picture (bgr to nv12), and it is the
* cost of the pipeline that has no hardware decoder: it is UNBOUNDED by the
* hardware, and the pipeline that pushes the pictures of a software source
* is slower than the one that decodes them with the hardware.
*
* WHEN IT IS NOT NEEDED:
*
* a pipeline whose cameras are fed by the hardware decoder (a rtsp camera)
* does NOT use this node: the decoder already produces the pictures in the
* memory of the device.  the sdk only creates it for the cameras that are
* pushed by the application.
* ############################################################################
*/
namespace vp_nodes {

    // the node that uploads the pictures of the host in the memory of a
    // device.
    class vp_hw_upload_node : public vp_node {
    public:
        // the device that allocates the buffers.
        //
        // it must be a device that is READY (the hardware one on a board,
        // the software one elsewhere).
        vp_hw_upload_node(std::string node_name,
                          int channel_index,
                          std::shared_ptr<vp_hw_device> device);

        ~vp_hw_upload_node() override;

        // the number of the pictures that were uploaded.
        uint64_t uploaded() const;

        // the number of the pictures that could NOT be uploaded.
        uint64_t refused() const;

        // the time of the last upload, in microseconds.
        uint64_t last_upload_us() const;

        std::string report() const;

    protected:
        void handle_run() override;
        std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(
            std::shared_ptr<vp_objects::vp_frame_meta> meta) override;
        std::shared_ptr<vp_objects::vp_meta> handle_control_meta(
            std::shared_ptr<vp_objects::vp_control_meta> meta) override;

    private:
        // the device that allocates the buffers.
        std::shared_ptr<vp_hw_device> m_device;

        // the channel of the node.
        int m_channel_index;

        // the number of the uploaded pictures.
        std::atomic<uint64_t> m_uploaded {0};

        // the number of the refused pictures.
        std::atomic<uint64_t> m_refused {0};

        // the time of the last upload, in microseconds.
        std::atomic<uint64_t> m_last_upload_us {0};

        // the total time of the uploads, in microseconds.
        std::atomic<uint64_t> m_total_upload_us {0};

        // the lock of the statistics.
        mutable std::mutex m_stat_mutex;
    };

} // namespace vp_nodes
