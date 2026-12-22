#pragma once

#include <string>

#include "vp/objects/vp_hw_frame.h"

/*
* ############################################################################
* vp_hw_encoder_layout.h
*
* the LAYOUT CONTRACT of a hardware encoder that reads dma buffers.
*
* why a contract and not a check buried in a node:
*
* a hardware encoder does NOT copy the picture: it reads the dma buffer of
* the picture through its file descriptor, with the geometry it was
* configured with. if the layout of the buffer does not match the one the
* encoder expects, the encoder does NOT refuse the picture: it reads the
* wrong pixels and produces a stream that is silently corrupted.
*
* the check therefore has to happen BEFORE the picture is handed to the
* encoder, and it has to be the SAME check everywhere:
*
*   - the decoder of the board produces the pictures (it knows its own
*     layout),
*   - the 2d engine of the board produces the blended pictures (it knows
*     the layout of the pools it allocates),
*   - the encoder of the board consumes them (it knows the layout it was
*     configured with).
*
* the three of them are three different pieces of software, and they must
* agree. this header is the single place where the agreement is written
* down, so that the check cannot drift between the producer and the
* consumer.
*
* it is VENDOR NEUTRAL: it only manipulates the description of the frame
* (the format, the file descriptors, the virtual addresses and the strides).
* it does not know the sdk of any board.
* ############################################################################
*/
namespace vp_media {

    // the requirements of a hardware encoder that reads nv12 dma buffers.
    //
    // the alignment is the alignment of the LINES of the buffers: it is the
    // one the encoder was configured with (the u32Align of its channel).
    struct vp_hw_encoder_layout {
        // the alignment of the lines of the buffers, in bytes.
        //
        // 16 is the alignment the media sdk of the boards uses by default.
        int align = 16;
    };

    // why a frame does not satisfy the contract.
    enum class vp_hw_layout_status {
        // the frame satisfies the contract.
        ok = 0,
        // the format of the picture is not the one the encoder takes.
        wrong_format,
        // the picture does not live in a dma buffer.
        no_dma_buffer,
        // the planes of the picture are not described.
        unknown_planes,
        // the planes of the picture are in different dma buffers.
        split_buffers,
        // the chroma plane does not follow the luma one.
        wrong_chroma_offset,
        // the stride of the lines is not the one the encoder expects.
        wrong_stride,
    };

    // the result of the check.
    struct vp_hw_layout_check {
        // the status of the check.
        vp_hw_layout_status status = vp_hw_layout_status::ok;
        // a description of the problem, for the logs.
        std::string reason;

        // true when the frame satisfies the contract.
        bool ok() const { return status == vp_hw_layout_status::ok; }

        // a short description of the status.
        const char* message() const;
    };

    // check that a frame satisfies the layout contract of a hardware
    // encoder.
    //
    // the constraints are:
    //
    //   - the picture is nv12: it is the only format the encoder takes,
    //   - the picture lives in ONE dma buffer: the chroma plane follows the
    //     luma one in the same buffer (the encoder imports the buffer as a
    //     whole),
    //   - the chroma plane starts exactly at the end of the luma plane,
    //   - the stride of the lines is the width of the picture rounded up to
    //     the alignment of the channel.
    //
    // it returns a check whose status is ok when the frame can be handed to
    // the encoder as it is.
    vp_hw_layout_check check_nv12_encoder_layout(const vp_objects::vp_hw_frame& frame,
                                                 const vp_hw_encoder_layout& layout);
}
