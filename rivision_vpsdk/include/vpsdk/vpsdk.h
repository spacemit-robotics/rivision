#pragma once

/*
* ############################################################################
* vpsdk.h
*
* the SINGLE header of the sdk.
*
* an application that includes this header has the whole public api of the
* sdk.  it does NOT see the internals of the engine: the node graph, the
* dma buffers, the sessions of the npu and the rtsp server stay inside the
* library.
*
* usage:
*
*     #include <vpsdk/vpsdk.h>
*
*     int main() {
*         vpsdk::PipelineConfig config;
*         config.cameras.push_back({0, "rtsp://...", "yolo", "/live0", 9000});
*         config.models.push_back({"yolo", "./yolov8n.onnx"});
*
*         vpsdk::Pipeline pipeline(config);
*         pipeline.start();
*         ...
*         pipeline.stop();
*     }
* ############################################################################
*/

#include "vpsdk/vpsdk_types.h"
#include "vpsdk/vpsdk_config.h"
#include "vpsdk/vpsdk_pipeline.h"
#include "vpsdk/vpsdk_embedding.h"
#include "vpsdk/vpsdk_version.h"
