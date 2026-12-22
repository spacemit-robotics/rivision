# VideoPipe SDK

面向 SpacemiT K3 多摄像头 NPU 检测管线的小而稳定的 C++ SDK。

它是 `video_pipe` 引擎之上的一层薄封装：集成者声明自己的摄像头和模型，
然后接收检测结果。仅此而已。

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

## 文档

> **English version**：本 README 的英文版是
> [`README.md`](README.md)，API 参考的英文版是
> [`docs/API.md`](docs/API.md)，变更日志的英文版是
> [`CHANGELOG.md`](CHANGELOG.md)。

| 文档 | 内容 |
|---|---|
| [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) | 分层结构、设计决策、批处理与扇出的原理 |
| [`docs/INTEGRATION.md`](docs/INTEGRATION.md) | 板端部署、配置、各类陷阱与部署约束（**已有中文版**） |
| [`docs/API.md`](docs/API.md) | 公共 API 参考：每个类、每个方法、错误码、线程安全约定 |
| [`docs/LAYOUT.md`](docs/LAYOUT.md) | 源码树与安装树：产品的每个文件，以及哪些不在里面 |
| [`docs/MULTIMODAL_SPEC.md`](docs/MULTIMODAL_SPEC.md) | embedding 与多模态的契约 |
| [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md) | 每个内置组件的来源与许可证 |
| [`CHANGELOG.md`](CHANGELOG.md) | 变更记录与迁移说明 |
| [`LICENSE`](LICENSE) | 许可证条款 |

### 英文版

| 文档 | 英文版 |
|---|---|
| `README.zh-CN.md` | [`README.md`](README.md) |
| `docs/API.zh-CN.md` | [`docs/API.md`](docs/API.md) |
| `CHANGELOG.zh-CN.md` | [`CHANGELOG.md`](CHANGELOG.md) |
| `docs/ARCHITECTURE.md` | 本来就是中文的 |
| `docs/INTEGRATION.md` | 本来就是中文的 |
| `docs/RELEASE_READINESS.md` | 本来就是中文的 |

## 构建

SDK 在**板端**构建，使用内置的 SpacemiT SDK：

```bash
cd ~/video_pipe_sdk
source scripts/vpsdk_env.sh
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release
cmake --build build -j4
```

媒体 SDK 来自 `vendor/`，**绝不**来自系统。验证方法见
[`docs/INTEGRATION.md`](docs/INTEGRATION.md) §2。

媒体 SDK 对**产品构建是强制依赖**：它是板子的硬件解码器
（`vp_mpp_vdec_node`）和硬件编码器（`vp_mpp_venc_node`），
产品构建需要内核的 dma heap 和零拷贝路径。CMake 在**配置阶段**检查
内置二进制的架构，在其他机器上会带着明确信息停下。

**主机构建是一等公民。** `-DVPSDK_WITH_MPP=OFF` 会在完全没有媒体 SDK 的
情况下构建 SDK：软件源节点（`vp_software_src_node`）和软件汇节点
（`vp_software_des_node`）顶替硬件节点。这个构建就是运行单元测试、
sanitizer 和持续集成的那一个——在普通的 x86 机器上，不需要板子，也不需要摄像头。

| 选项 | 默认值 | 关掉它意味着 |
|---|---|---|
| `VPSDK_WITH_MPP` | `ON` | 关掉板子的媒体 SDK（硬件解码器和编码器） |
| `VPSDK_WITH_ONNXRUNTIME` | `ON` | 关掉 ONNX Runtime（推理后端） |
| `VPSDK_ORT_WITH_SPACEMIT` | `ON` | 关掉 NPU 提供者（`libspacemit_ep.so`） |
| `VPSDK_WITH_FFMPEG` | `OFF` | 关掉后备方案里的软件编码器 |
| `VPSDK_BUILD_EXAMPLES` | `ON` | 关掉示例程序 |
| `VPSDK_BUILD_TESTS` | `OFF` | 关掉单元测试和 CTest 注册 |
| `VPSDK_WITH_SANITIZERS` | `OFF` | 关掉地址 sanitizer 和未定义行为 sanitizer |

## 测试与持续集成

```bash
# 主机构建，带测试
cmake -S . -B build -DVPSDK_WITH_MPP=OFF -DVPSDK_BUILD_TESTS=ON
cmake --build build -j$(nproc)
cd build && ctest --output-on-failure

# sanitizer（地址 + 未定义行为）
cmake -S . -B build_asan -DVPSDK_WITH_MPP=OFF -DVPSDK_BUILD_TESTS=ON \
      -DVPSDK_WITH_SANITIZERS=ON
cmake --build build_asan -j$(nproc) && (cd build_asan && ctest --output-on-failure)
```

构建在 `-Wall -Wextra` 下是**零告警**的：门禁在
[`.github/workflows/ci.yml`](.github/workflows/ci.yml) 里，而且它是**门禁**而非
报告——一条告警就是构建失败。

持续集成分**两轨**（详见 `.github/workflows/ci.yml`）：

| 轨道 | 跑在哪里 | 证明什么 |
|---|---|---|
| `build` / `unit` / `sanitizer` | x86，每次 push | 52 个源文件的零告警构建、140 个单测、ASan+UBSan（**sanitizer 唯一可行的位置**） |
| `board` | riscv64 板子，self-hosted runner | 真硬件、真摄像头、真 NPU 上的 12 个示例回归 |

x86 那一轨**不是**"随便找个机器编译一下"：它编译的是 61 个 core 源文件中的
52 个，包括 RTSP 客户端/服务端、NAL 单元解析、上传节点、推理节点、
调度器和日志——**这些和板子上跑的是同一份源码**。板子那一轨覆盖剩下的
9 个（需要媒体 SDK 和 ONNX Runtime 的那些），它们**只能**在板子上编译。

## 示例

```bash
./build/bin/example_multi_camera \
    --urls rtsp://10.5.90.121:8554/cam2 rtsp://10.5.90.121:8554/cam3 \
           rtsp://10.5.90.121:8554/cam4 rtsp://10.5.90.121:8554/cam5 \
    --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
    --labels ./models/model_zoo/vision/yolov8/coco.names \
    --batch 4 --seconds 30
```

| 示例 | 演示什么 |
|---|---|
| `example_single_camera` | 一个摄像头、一个模型、一路发布流 |
| `example_multi_camera` | 多个摄像头共享一个模型，带统计信息 |
| `example_push_source` | 图片由应用侧推入 |
| `example_multi_model` | 多个模型竞争 NPU 核心：`max_cores` 和 `model_priority` |
| **`example_multi_model_app`** | **多模型应用的模板**：一路流喂给多个模型、异构布局、结果路由、按模型过滤的触发器 |
| `example_camera_priority` | 摄像头的重要性不同：`CameraConfig::priority` |
| `example_trigger` | 响应事件而不是响应流：告警、去抖 |
| `example_orchestration` | 多个管线协同：生命周期、共享状态 |

### 多模型模板

当应用需要多于一个模型时，从 `example_multi_model_app` 起步。
布局是**数据**，不是代码：它说明哪个模型看哪个摄像头，可以来自文件，
也可以来自消息总线。

```bash
./build/bin/example_multi_model_app \
    --urls rtsp://10.5.90.121:8554/cam2 rtsp://10.5.90.121:8554/cam3 \
    --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx --labels ./models/model_zoo/vision/yolov8/coco.names \
    --batch 4 --layout "0,1|1" --seconds 30
```

布局 `0,1|1` 的意思是：摄像头 0 看模型 0 和模型 1，摄像头 1 只看模型 1。
摄像头 0 的流只被**解码一次**，它的帧被分发给两个检测器。

## 实测结果

在 SpacemiT K3（8 个 AI 核）上，四路 RTSP 摄像头共享一个量化 YOLOv8：

| 指标 | 数值 |
|---|---|
| 批次的填充率 | 70 % – 91 % |
| 吞吐 | ~75 images/s |
| 推理延迟 | 14 ms |
| 拆卸阶段的崩溃 | **20 次运行 0 次** |
