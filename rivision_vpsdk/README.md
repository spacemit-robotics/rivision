# The VideoPipe SDK

A small, stable C++ SDK for the multi-camera NPU detection pipelines of the
SpacemiT K3.

It is a thin layer on top of the `video_pipe` engine: the integrator declares
their cameras and their model, and receives the detections.  Nothing else.

**中文文档**：本 README 的中文版是
[`README.zh-CN.md`](README.zh-CN.md)，API 参考的中文版是
[`docs/API.zh-CN.md`](docs/API.zh-CN.md)，变更日志的中文版是
[`CHANGELOG.zh-CN.md`](CHANGELOG.zh-CN.md)。
[`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) 和
[`docs/INTEGRATION.md`](docs/INTEGRATION.md) 本来就是中文的。

```cpp
#include "vpsdk/vpsdk.h"

vpsdk::ModelConfig model;
model.id = "yolo";
model.model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
model.labels_path = "./models/model_zoo/vision/yolov8/coco.names";
model.batch_size = 4;

vpsdk::CameraConfig camera;
camera.channel = 0;
camera.url = "rtsp://10.5.90.121:8554/cam2";
camera.model_id = "yolo";

vpsdk::PipelineConfig config;
config.models.push_back(model);
config.cameras.push_back(camera);
config.on_result = [](const vpsdk::FrameResult& result) {
    for (const auto& detection : result.detections) {
        // detection.box, detection.class_id, detection.score, detection.label
    }
};

vpsdk::Pipeline pipeline(config);
pipeline.start();
...
pipeline.stop();
```

## The documentation

| document | what it holds |
|---|---|
| [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) | the layering, the design decisions, the batching and the fan-out |
| [`docs/INTEGRATION.md`](docs/INTEGRATION.md) | the deployment on the board, the configuration, the traps and the deployment constraints |
| [`docs/API.md`](docs/API.md) | the reference of the public API: every class, every method, the error codes, the thread safety |
| [`docs/LAYOUT.md`](docs/LAYOUT.md) | the source tree and the install tree: every file of the product, and what is not in it |
| [`docs/MULTIMODAL_SPEC.md`](docs/MULTIMODAL_SPEC.md) | the embedding and multimodal contract |
| [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md) | the provenance and the licence of every vendored component |
| [`CHANGELOG.md`](CHANGELOG.md) | the changes, with the migration notes |
| [`LICENSE`](LICENSE) | the terms of the licence |

### The Chinese versions

| document | the Chinese version |
|---|---|
| `README.md` | [`README.zh-CN.md`](README.zh-CN.md) |
| `docs/API.md` | [`docs/API.zh-CN.md`](docs/API.zh-CN.md) |
| `CHANGELOG.md` | [`CHANGELOG.zh-CN.md`](CHANGELOG.zh-CN.md) |
| `docs/ARCHITECTURE.md` | already in Chinese |
| `docs/INTEGRATION.md` | already in Chinese |
| `docs/RELEASE_READINESS.md` | already in Chinese |

## The build

The SDK is built **on the board**, with the vendored SDK of SpacemiT:

```bash
cd ~/video_pipe_sdk
source scripts/vpsdk_env.sh
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release
cmake --build build -j4
```

The media SDK comes from `vendor/`, and **never** from the system.  See
[`docs/INTEGRATION.md`](docs/INTEGRATION.md) §2 for the checks that prove it.

The media SDK is **mandatory for the product**: it is the hardware decoder
(`vp_mpp_vdec_node`) and the hardware encoder (`vp_mpp_venc_node`) of the
board, and the product build needs the dma heap of the kernel and the zero
copy path.  CMake checks the architecture of the vendored binaries at the
configure time and stops with an explicit message on another machine.

**The SDK builds for riscv64 only.**  The board is the build machine: the
three vendored binaries (the ONNX Runtime, the NPU provider and the media
SDK) are riscv64, and the product needs all three.  A build for another
architecture is **stopped at the configure time** with an explicit message.

**The one exception is the static analysis.**  The riscv64 toolchain has no
sanitizer runtime, and the sanitizers take the board's DMA memory away from
the media SDK.  `-DVPSDK_ALLOW_NON_RISCV64=ON` is therefore the **opt-in**
that lets the *pure logic* part of the SDK be linted and sanitized on a
development machine.  It forces the media SDK and the ONNX Runtime off, so
the artefact it produces **cannot decode a stream and cannot run a model**:
it is a lint, never a product.

| option | default | what it turns off |
|---|---|---|
| `VPSDK_WITH_MPP` | `ON` | the media SDK of the board (the hardware decoder and encoder) |
| `VPSDK_WITH_ONNXRUNTIME` | `ON` | the ONNX Runtime (the inference backend) |
| `VPSDK_ORT_WITH_SPACEMIT` | `ON` | the NPU provider (`libspacemit_ep.so`) |
| `VPSDK_WITH_FFMPEG` | `OFF` | the software encoder of the fallback |
| `VPSDK_BUILD_EXAMPLES` | `ON` | the examples |
| `VPSDK_BUILD_TESTS` | `OFF` | the unit tests and the CTest registry |
| `VPSDK_WITH_SANITIZERS` | `OFF` | the address and undefined behaviour sanitizers |
| `VPSDK_ALLOW_NON_RISCV64` | `OFF` | **allows** a build for another architecture (the static analysis only) |

## The tests and the continuous integration

```bash
    80|# ON THE BOARD: the product build, with the tests
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release -DVPSDK_BUILD_TESTS=ON
cmake --build build -j$(nproc)
cd build && ctest --output-on-failure

# on a development machine: the static analysis (the pure logic only)
cmake -S . -B build_asan -DVPSDK_ALLOW_NON_RISCV64=ON -DVPSDK_BUILD_TESTS=ON \
      -DVPSDK_WITH_SANITIZERS=ON
cmake --build build_asan -j$(nproc) && (cd build_asan && ctest --output-on-failure)
```

The build is **zero warning** under `-Wall -Wextra`: the gate is in
[`.github/workflows/ci.yml`](.github/workflows/ci.yml), and it is a gate,
not a report: a warning is a failure of the build.

## The examples

```bash
./build/bin/example_multi_camera \
    --urls rtsp://10.5.90.121:8554/cam2 rtsp://10.5.90.121:8554/cam3 \
           rtsp://10.5.90.121:8554/cam4 rtsp://10.5.90.121:8554/cam5 \
    --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
    --labels ./models/model_zoo/vision/yolov8/coco.names \
    --batch 4 --seconds 30
```

| example | what it shows |
|---|---|
| `example_single_camera` | one camera, one model, one published stream |
| `example_multi_camera` | several cameras that share one model, with the statistics |
| `example_push_source` | the pictures come from the application |
| `example_multi_model` | several models that compete for the NPU cores: `max_cores` and `model_priority` |
| **`example_multi_model_app`** | **the template of a multi model application**: one stream that feeds several models, the heterogeneous layout, the routing of the results, the trigger that filters on the model |
| `example_camera_priority` | the cameras do not have the same importance: `CameraConfig::priority` |
| `example_trigger` | reacting to the events instead of to the stream: the alarms, the debounce |
| `example_orchestration` | several pipelines that work together: the life cycle, the shared state |

### The multi model template

Start from `example_multi_model_app` when the application needs more than one
model. The layout is **data**, not code: it says which model watches which
camera, and it can come from a file or from a message bus.

```bash
./build/bin/example_multi_model_app \
    --urls rtsp://10.5.90.121:8554/cam2 rtsp://10.5.90.121:8554/cam3 \
    --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx --labels ./models/model_zoo/vision/yolov8/coco.names \
    --batch 4 --layout "0,1|1" --seconds 30
```

The layout `0,1|1` means: the camera 0 watches the model 0 and the model 1,
the camera 1 watches the model 1 only. The stream of the camera 0 is decoded
**once**, and its frames are fanned out to the two detectors.

## The measured results

On a SpacemiT K3 (8 AI cores), four RTSP cameras sharing one quantized
YOLOv8:

| metric | value |
|---|---|
| the fill rate of the batches | 70 % – 91 % |
| the throughput | ~75 images/s |
| the latency of the inference | 14 ms |
| the crashes of the teardown | **0 in 20 runs** |
