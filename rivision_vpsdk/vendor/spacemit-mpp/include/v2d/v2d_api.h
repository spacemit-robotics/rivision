/*
 * SPDX-License-Identifier: Apache-2.0
 * Copyright (C) 2026 Spacemit Co., Ltd.
 */

#ifndef V2D_API_H
#define V2D_API_H

#include "vb_type.h"
#include "v2d_type.h"

#ifdef __cplusplus
extern "C" {
#endif

S32 V2D_BeginJob(V2DHandle *pHandle);
S32 V2D_EndJob(V2DHandle handle);
S32 V2D_CancelJob(V2DHandle handle);

/*
 * V2D_ResetDevice: 强制重新初始化 V2D 设备 fd。
 *
 * 背景: V2D 每帧都 open/close /dev/v2d_dev，内核 AFBC DMA mapping
 * 在高频分配/释放下累积损坏，导致 V2D write() 短写 (-61)。
 *
 * 此函数关闭当前 fd 并重新 open()，清除内核 driver 的累积状态。
 *
 * 内置保护:
 * 1. 互斥锁：防止并发调用
 * 2. 冷却期：2 秒内只能 reset 一次，避免 rapid-reset 雪崩
 *    当设备处于内核锁死时，rapid reset 会导致每帧 open 都失败 (-60)
 * 3. 失败保护：open 失败时 g_v2d_fd_valid=FALSE，下次 BeginJob 重新尝试
 */
S32 V2D_ResetDevice(void);

/*
 * v2d_reset_persistent_fd: 通知 v2d 模块持久化 fd 已失效，下次 BeginJob 重新打开。
 * 由 yolo_draw.c 的断路器在 force_retry 时调用（不同于 V2D_ResetDevice）。
 */
void v2d_reset_persistent_fd(void);

S32 V2D_AddFillTask(V2DHandle handle, VideoFrameInfo *pstDstFrame, V2DArea *pstDstRect, V2DFillColor *pstFillColor);

/*
 * V2D_AddFillTaskAligned: the same solid fill, with the rectangle snapped to
 * the alignment of the engine of the chip.
 *
 * THE FAULT IT WORKS AROUND (measured on the spacemit k3):
 *
 *   a solid fill succeeds ONLY when the origin of its rectangle is a multiple
 *   of 16 pixels in BOTH directions.  When it is not, the engine raises an
 *   error interrupt ("v2d_irq_handler irq 29 irq_status 0x0,irqerr 0x200"),
 *   the driver resets the device ("v2d golbal reset done!"), and a retry of
 *   the failed task kills the kthread of the device with an oops of the
 *   kernel ("epc: dma_fence_wait_timeout+0x34").
 *
 *   the luma plane of an NV12 picture holds one byte per pixel, so an
 *   horizontal offset of x pixels is an offset of x BYTES in the dma memory,
 *   and the engine reads the picture 16 bytes at a time: the lines of the
 *   picture must start on a 16 byte boundary.
 *
 * WHAT IT DOES:
 *
 *   the rectangle is enlarged to the smallest rectangle, aligned on 16
 *   pixels, that CONTAINS it, and it is clipped to the picture.  The border
 *   is therefore drawn a few pixels wider than what was asked for (at most 15
 *   pixels on the right and on the bottom).  The task always works.
 *
 *   for a border that must be EXACT, use the two-layer blend (V2D_DrawMask),
 *   which has no such constraint.
 */
S32 V2D_AddFillTaskAligned(
    V2DHandle handle, VideoFrameInfo *pstDstFrame, V2DArea *pstDstRect, V2DFillColor *pstFillColor);

/*
 * V2D_AddFillTasks: several solid fills in ONE job.
 *
 * the borders of N boxes are N*4 fills.  With V2D_AddFillTask the caller
 * pays one call per fill, and the job is submitted in one batch (see
 * V2D_EndJob and MPP_V2D_BATCH), so the cost of the call itself is small,
 * but the engine still spends one round trip per fill.
 *
 * this function builds the N fills in one call: the rectangles are snapped
 * to the alignment of the engine, and the task is built once.
 */
S32 V2D_AddFillTasks(
    V2DHandle handle, VideoFrameInfo *pstDstFrame, const V2DArea *pstRects, const V2DFillColor *pstColors,
    U32 u32Count);

/*
 * V2D_AddBoxBordersTask: the borders of SEVERAL boxes in ONE task.
 *
 * THE PROBLEM IT SOLVES:
 *
 *   the borders of N boxes are 4N solid fills, and each of them is a task of
 *   the job and a round trip to the engine.  On the k3 the solid fill has a
 *   second problem: the engine only accepts a rectangle whose origin is a
 *   multiple of 16 pixels (see V2D_AddFillTaskAligned), so a border at an
 *   arbitrary place CANNOT be drawn with a fill at all.
 *
 * THE SOLUTION:
 *
 *   the borders are drawn on the CPU into an A8 mask (one byte per pixel: 0
 *   = the background shows through, 255 = the colour of the foreground), and
 *   ONE blend of the background with a constant foreground, with the mask as
 *   the alpha, draws ALL the borders at once.
 *
 * MEASURED ON THE BOARD (k3, 1920x1080, nv12):
 *
 *   - the cost of the task is CONSTANT: ~700us for 1 box, ~700us for 20
 *     boxes (the engine reads the whole mask whatever the number of boxes);
 *   - the engine raises NO error interrupt;
 *   - the mask decides what is painted: the border is painted, the middle of
 *     the box is not, and the rest of the picture is untouched.
 *
 * THE ARGUMENTS:
 *
 *   pstBackgroundFrame : the picture of the device (nv12);
 *   pstForegroundFrame : a picture of the size of the destination, filled
 *                         with the colour of the border (rgba);
 *   pstMaskFrame       : the mask (A8), a DMA buffer that the engine reads;
 *   pstDstFrame        : the result.
 */
S32 V2D_AddBoxBordersTask(
    V2DHandle handle,
    const VideoFrameInfo *pstBackgroundFrame,
    const VideoFrameInfo *pstForegroundFrame,
    const VideoFrameInfo *pstMaskFrame,
    VideoFrameInfo *pstDstFrame);

S32 V2D_AddBitblitTask(
    V2DHandle handle,
    const VideoFrameInfo *pstSrcFrame,
    V2DArea *pstSrcRect,
    VideoFrameInfo *pstDstFrame,
    V2DArea *pstDstRect,
    V2DCscMode eCscMode);

S32 V2D_AddBlendTask(
    V2DHandle handle,
    const VideoFrameInfo *pstBackgroundFrame,
    V2DArea *pstBackgroundRect,
    const VideoFrameInfo *pstForegroundFrame,
    V2DArea *pstForegroundRect,
    const VideoFrameInfo *pstMaskFrame,
    V2DArea *pstMaskRect,
    VideoFrameInfo *pstDstFrame,
    V2DArea *pstDstRect,
    V2DBlendConf *pstBlendConf,
    V2DRotateAngle eForeRotate,
    V2DRotateAngle eBackRotate,
    V2DCscMode eForeCscMode,
    V2DCscMode eBackCscMode,
    V2DPalette *pstPalette,
    V2DDither eDither);

S32 V2D_DrawLine(V2DHandle handle, VideoFrameInfo *pstDstFrame, V2DLine *pstLine);

S32 V2D_DrawRect(
    V2DHandle handle, VideoFrameInfo *pstDstFrame, V2DArea *pstRect, V2DFillColor *pstColor, U32 u32LineWidth);

S32 V2D_DrawCircle(V2DHandle handle, VideoFrameInfo *pstDstFrame, V2DCircle *pstCircle);

S32 V2D_DrawMask(
    V2DHandle handle,
    const VideoFrameInfo *pstBackgroundFrame,
    const VideoFrameInfo *pstForegroundFrame,
    const VideoFrameInfo *pstMaskFrame,
    VideoFrameInfo *pstDstFrame);

S32 V2D_Adv2Layers(
    V2DHandle handle,
    const VideoFrameInfo *pstBackgroundFrame,
    const VideoFrameInfo *pstForegroundFrame,
    VideoFrameInfo *pstOutputFrame);

S32 V2D_ConvertFrame(V2DHandle handle, const VideoFrameInfo *pstSrcFrame, VideoFrameInfo *pstDstFrame);

S32 V2D_RotateFrame(
    V2DHandle handle, const VideoFrameInfo *pstSrcFrame, VideoFrameInfo *pstDstFrame, V2DRotateAngle eRotate);

S32 V2D_ResizeFrame(V2DHandle handle, const VideoFrameInfo *pstSrcFrame, VideoFrameInfo *pstDstFrame);

S32 V2D_BorderFill(
    V2DHandle handle,
    const VideoFrameInfo *pstSrcFrame,
    VideoFrameInfo *pstDstFrame,
    U32 u32Top,
    U32 u32Bottom,
    U32 u32Left,
    U32 u32Right,
    const V2DFillColor *pstBorderColor);

#ifdef __cplusplus
}
#endif

#endif
