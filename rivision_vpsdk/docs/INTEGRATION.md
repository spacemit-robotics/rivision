# VideoPipe SDK 集成指南

本指南面向集成者——即把 SDK 嵌入自己应用的人。它覆盖板端部署、配置、结果获取，以及各种陷阱。

## 1. 你需要准备什么

| 项目 | 说明 |
|---|---|
| 板子 | SpacemiT K3（RISC-V 64），Bianbu OS |
| SDK | `video_pipe_sdk/`，连同它的 `vendor/` 目录树 |
| 模型 | 一个量化的 ONNX 模型（厂商的 YOLOv8 是参考） |
| 标签文件 | 每行一个名称，顺序与模型的类别顺序一致 |
| OpenCV | 板子上的那一个，位于 `/opt/opencv-spacemit/lib`（**5.0.0**） |

> **板子是唯一的平台。** SDK 只在 **riscv64 的 Linux**（SpacemiT K3 + Bianbu OS）
> 上编译和运行，板子上的 OpenCV 是 **5.0.0**。
> 板端的验证结果**就是**发布依据——没有第二套结果可以代替它。

`vendor/` 目录树必须与 SDK 待在一起。它包含 ONNX Runtime、NPU 提供者、媒体 SDK 以及 NPU 的内存管理器，而**板子上这几个组件各自的版本都不同**。使用系统那套的部署能够跑起来，但行为会不一样。

## 2. 在板端部署

```bash
# 拷贝 SDK
scp -r video_pipe_sdk bianbu@10.5.90.70:~/

# 在板子上
ssh bianbu@10.5.90.70
cd ~/video_pipe_sdk
source scripts/vpsdk_env.sh
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release
cmake --build build -j4
```

`vpsdk_env.sh` 做两件事：

* 把内置目录放在 `LD_LIBRARY_PATH` 的**最前面**；
* 把媒体 SDK 的插件安装到 `$HOME/.mpp/plugins`（每次调用都会刷新，这是刻意为之：过期的解码器插件是画面损坏的根源，而这类问题极难诊断）。

> **产品构建在板端（或 riscv64 工具链）上进行。**
> SDK 的视频路径两端都依赖板子的硬件：源是硬件解码器（`vp_mpp_vdec_node`），
> 汇是硬件编码器（`vp_mpp_venc_node`），零拷贝路径依赖内核的 dma heap。
>

### 2.1 验证部署

这是最重要的一项检查，值得放进你的 CI：

```bash
$ ldd build/libs/libvpsdk.so.1.0.4 | grep -E "onnxruntime|mpp"
    libonnxruntime.so.1 => /home/bianbu/video_pipe_sdk/vendor/spacemit-ort/lib/libonnxruntime.so.1
    libmpp.so.1         => /home/bianbu/video_pipe_sdk/vendor/spacemit-mpp/lib/libmpp.so.1

$ readelf -d build/libs/libvpsdk.so.1.0.4 | grep -i runpath
    0x000000000000001d (RUNPATH)  Library runpath: [/home/bianbu/video_pipe_sdk/vendor/spine-tcm/lib:/home/bianbu/video_pipe_sdk/vendor/spacemit-mpp/lib:/home/bianbu/video_pipe_sdk/vendor/spacemit-ort/lib:/opt/opencv-spacemit/lib:]
```

除 OpenCV 外，每一条路径都必须在 `vendor/` 之下。内存管理器（`spine-tcm`）必须**排在最前**：NPU 提供者用 `dlopen` 加裸名字加载它，它才是决定 NPU 路径行为的那个。

### 2.2 更好的检查

对裸名字的 `dlopen` 而言，`RUNPATH` 并不够：加载器还会使用 `LD_LIBRARY_PATH`。唯一有结论力的检查是直接看进程本身：

```bash
$ env -u LD_LIBRARY_PATH ./build/bin/example_multi_camera ... &
$ for p in $(pgrep -f example_multi_camera); do
      grep '\.so' /proc/$p/maps | awk '{print $6}' | sort -u | grep -E "tcm|spacemit|onnx|mpp"
  done
/home/bianbu/video_pipe_sdk/vendor/spacemit-mpp/lib/libmpp.so.1.0.0
/home/bianbu/video_pipe_sdk/vendor/spacemit-ort/lib/libonnxruntime.so.1.24.2+spacemit.a1
/home/bianbu/video_pipe_sdk/vendor/spacemit-ort/lib/libspacemit_ep.so.2.0.2
/home/bianbu/video_pipe_sdk/vendor/spine-tcm/lib/libspine_tcm.so.3.0.0     <-- 内置的那个
```

如果最后一行显示的是 `/usr/lib/libspine_tcm.so.3.0.1`，那么部署是**错的**，即使其他一切都看起来正常。

### 2.3 板端构建与测试

**SDK 只在 riscv64 的 Linux 上编译**，板子（SpacemiT K3）就是构建机。
没有"主机快速构建"这条路：内置的 ONNX Runtime、媒体 SDK 和 NPU 内存管理器
**都是 riscv64 的二进制**，在 x86 上链接会得到 `file in wrong format`。

```bash
# 板端构建，带单元测试
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release \
      -DVPSDK_BUILD_EXAMPLES=ON -DVPSDK_BUILD_TESTS=ON
cmake --build build -j$(nproc)
cd build && ctest --output-on-failure
```

单元测试覆盖的是**纯逻辑**模块（NAL 单元、RTSP 报文、tracker、blob 构建器、
工具、同步原语）以及**公共 API 契约**——它们在板子上跑，不需要相机。

构建在 `-Wall -Wextra` 下是**零告警**的：不使用 `-w`，也不使用任何 `-Wno-*`。
CI（`.github/workflows/ci.yml`）把它作为**门禁**：出现一条告警就是构建失败。

> **关于静态分析（ASan / UBSan）。** riscv64 的工具链**没有** sanitizer 的
> 运行时，而且 sanitizer 会占走板子的 DMA 内存（CMA），把解码器挤坏——
> 那是一种极难诊断的故障。因此静态分析**不在板子上跑**。
> 它是研发期的工具，跑在开发机上、对着**同一份源码**，属于开发流程，
> **不属于集成流程**，所以本文档不把它列为部署步骤。

### 2.4 安装成第三方可用的软件包

SDK 可以被 `install` 成一个标准的位置（库、头文件、CMake 包）：

```bash
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release -DCMAKE_INSTALL_PREFIX=/opt/vpsdk
cmake --build build -j8
sudo cmake --install build
```

装完之后的内容：

```
/opt/vpsdk/lib/libvpsdk.so.1.0.4
/opt/vpsdk/include/vpsdk/vpsdk.h            <- 聚合头（第三方只需要这一个）
/opt/vpsdk/include/vpsdk/{vpsdk_types,vpsdk_config,vpsdk_pipeline,vpsdk_version,vpsdk_export}.h
/opt/vpsdk/include/vpsdk/internal/vp_version.h   <- 引擎的版本宏（内部细节）
/opt/vpsdk/lib/cmake/vpsdk/vpsdk-config.cmake
```

**第三方只需要写两行**：

```cmake
find_package(vpsdk REQUIRED)
target_link_libraries(my_app PRIVATE vpsdk::vpsdk)
```

```cpp
#include "vpsdk/vpsdk.h"
```

`vpsdk-config.cmake` 会自动带上 **OpenCV、媒体 SDK、ONNXRuntime** 的依赖，
第三方不需要再自己 `find_package(OpenCV)` 或手工写 `-lmpp`。
`RUNPATH` 里已经包含了 `vendor/` 的三个目录和 OpenCV 的目录，
因此**装好的应用不需要 `LD_LIBRARY_PATH`**（实测：`env -u LD_LIBRARY_PATH` 直接运行）。

> **一个必须知道的次序。** 内存管理器（`libspine_tcm.so`）是被**裸名字**
> `dlopen` 的，而裸名字的 `dlopen` 的搜索次序是
> `LD_LIBRARY_PATH` → 调用者的 `RUNPATH` → 系统目录：
> **RUNPATH 排在 `LD_LIBRARY_PATH` 之后**。
> 因此如果部署环境把 `LD_LIBRARY_PATH` 指向了系统的 `/usr/lib`，
> 系统的那份 `libspine_tcm.so.3.0.1` 会先被选中——
> 这正是缺陷 F-34。SDK 的做法是：在加载 NPU 提供者**之前**，
> 用 `RTLD_GLOBAL | RTLD_NODELETE` 先把内置的那份装载进来；
> 提供者随后的 `dlopen` 会拿到**同一个已经加载的实例**，
> 于是两个库永远是同一个版本。`LD_LIBRARY_PATH` 里有没有系统的 TCM，
> 都不影响实际被使用的是内置的那一份。
>
> 结论仍然是"不需要 `LD_LIBRARY_PATH`"，但**前提是不要主动把系统的
> `/usr/lib` 放在 `LD_LIBRARY_PATH` 的前面**。
> 要确认实际装载了哪一份，用 §2.2 的 `/proc/<pid>/maps` 检查。

> 公共头文件只有 `vpsdk/` 下的 7 个头文件。引擎（`vp/…`）**不安装**，
> 第三方永远看不到内部类型，也不可能依赖到内部实现。
> （唯一的例外是 `vpsdk/internal/vp_version.h`：它是引擎的版本宏，
> 由引擎的静态库在编译期需要，第三方不需要包含它。）
>
### 2.5 SDK 的输出是什么

安装出来的东西很小——**1.9 MB**，11 个文件：

| 输出 | 内容 |
|---|---|
| `lib/libvpsdk.so.1.0.4` | **一个**共享库。引擎（`video_pipe` 的全部拷贝）在它**内部**，不单独安装，第三方看不到也不必链接。 |
| `include/vpsdk/*.h`（6 个） | 公共头文件。第三方只需要 `vpsdk/vpsdk.h` 一个 include。 |
| `include/vpsdk/internal/vp_version.h` | 引擎的版本宏（内部细节）。 |
| `lib/cmake/vpsdk/*`（4 个） | `find_package(vpsdk)` 用的 CMake 包。 |

**没有**可执行文件（示例和测试**不安装**），**没有** googletest，
**没有**引擎的头文件，**没有**任何依赖的拷贝——
`vendor/` 里的库由 `RUNPATH` 在**运行时**找到，不随包安装。

运行时真正会被加载的东西（`/proc/<pid>/maps` 里能看见）：

| 库 | 来自 |
|---|---|
| `libvpsdk.so.1` | 上面安装的那一个 |
| `libonnxruntime.so.1` | `vendor/spacemit-ort/lib`（`RUNPATH`） |
| `libspacemit_ep.so.2` | `vendor/spacemit-ort/lib`（**绝对路径** `dlopen`） |
| `libspine_tcm.so.3` | `vendor/spine-tcm/lib`（`RUNPATH`） |
| `libmpp.so.1` | `vendor/spacemit-mpp/lib`（`RUNPATH`） |
| OpenCV 5.0.0 | 板子的 `/opt/opencv-spacemit/lib`（`RUNPATH`） |

---

#### 2.5.1 应用从 SDK 得到什么

**一条媒体通道 + 三条回调 + 三条拉取通道。**

| 通道 | 类型 | 挂在哪 | 什么时候 |
|---|---|---|---|
| **视频帧** | RTSP 推流 | `CameraConfig::publish_path(s)` | 摄像头有画面就有 |
| 检测结果 | `ResultCallback` | `PipelineConfig::on_result` | 每一个结果 |
| 触发事件 | `TriggerCallback` | `PipelineConfig::on_trigger` | 条件命中且过了去抖 |
| 按需模型结果 | `OnDemandCallback` | `PipelineConfig::on_demand_result` | 一次按需运行结束 |
| 健康快照 | `Pipeline::camera_statuses()` | 拉取 | 你要的时候 |
| 统计 | `Pipeline::stats()` / `report()` | 拉取 | 你要的时候 |
| 数据 | `Pipeline::push_frame()` | 推入 | 你有画面要喂进来 |

> **三条回调都挂在 `PipelineConfig` 上**，不是挂在 `ModelConfig` 上。
> 一条流水线只有**一条**结果回调——不是每个模型一条。
> 多模型靠结果里的 `model_id` 区分（见 `example_multi_model_app.cpp`）。

**SDK 不向外推送任何东西。** 没有消息代理，没有 socket 输出，没有日志推送。
结果只在你的进程里，通过你给的回调。

#### 2.5.2 「多个输出」怎么做

**一句话：写多个 sink，在一个回调里分发。**

SDK 只有**一条**结果回调，它不是 `vector`——注册第二个会**覆盖**第一个。

```cpp
vpsdk::PipelineConfig config;

config.on_result = [&mqtt_sink, &db_sink](const vpsdk::FrameResult& r) {
    mqtt_sink.on_result(r);   // 你的 sink
    db_sink.on_result(r);     // 你的 sink
};
```

| 想做的事 | 怎么做 |
|---|---|
| 结果给多个下游 | 在同一个回调里调多个 sink |
| 画面给多个消费者 | `CameraConfig::publish_paths`（多路 RTSP，**共享 track id**） |
| 画面 + 结果都要 | RTSP（帧，SDK）+ 回调（结构化数据，应用）——**本来就是两条通道** |

**三条规矩**（SDK 不替你兜底）：

| 规矩 | 为什么 |
|---|---|
| 回调里**不要阻塞** | 回调跑在**检测线程**上；阻塞它就是阻塞整条流水线 |
| 回调里**不要做重活** | 序列化 + 网络往返可能比推理还慢 |
| 回调**必须线程安全** | `on_result` / `on_trigger` 来自**同一个**线程；`on_demand_result` 来自**另一个** |

#### 2.5.3 网络输出必须走队列（这是实测，不是理论）

`on_result` 跑在**检测线程**上。一次 200 ms 的网络往返 = 200 ms 的检测停顿。

`examples/example_sinks.cpp` 用同一份代码、同一个 200 ms 延迟，两种模式：

| 模式 | results/s | 检测框 | 丢失 |
|---|---|---|---|
| **经过有界队列**（正确） | **10**（满速） | 464 | 53 条被队列丢弃 |
| **直接在回调里发**（错误） | **5**（**腰斩**） | 229 | 0 |

```bash
# A: 经过队列 —— 满速
./build/bin/example_sinks --kafka-delay 200  --queue-size 5 ...
# B: 直接发送 —— 吞吐腰斩
./build/bin/example_sinks --kafka-delay -200 ...
```

> **队列不是优化，是网络输出的前提。**
> 但队列满了**丢最新的还是丢最旧的，是产品决定**——
> 取证一秒都不能丢，大屏丢一半没关系。**SDK 不替你定这个语义。**

#### 2.5.4 按语义分流，而不是按格式分流

「JSON + Kafka + Text 三个 sink 各吃一份全量数据」**不是最优**：

- **每帧一条**：实测 `results/s 10`，十二路就是 **120 条/秒**——这不是消息流，是日志转储。
- **三个 sink 抢同一份数据**：每个消费者都付一次序列化。
- **语义混用**：JSON 是**状态快照**，Kafka 是**事件**，Text 是**诊断**。

更好的做法：

```
                        ┌─ on_result  → 全量检测 → 只给真正需要它的那个 sink
                        │
   检测 ──→ on_trigger ─┼─ on_trigger → 事件     → kafka / 告警（本来就该是事件）
                        │
                        └─ 周期快照   → 状态     → json 文件（每秒一次，不是每帧）
```

- **事件走 `on_trigger`**：SDK 已经把筛选做进了引擎
  （`label` / `min_score` / `min_detections` / `debounce_ms`）。
  "人出现在 3 号摄像头、置信度 0.6 以上、每 2 秒最多一次"
  **本来就该是一条消息**，而不是 30 条/秒的框。
- **状态走周期快照**：每秒取一次写 JSON。报表关心"这一秒看到了什么"。
- **全量只给一个 sink**：需要下游算法要全量，就只给那一个。

**关于"文本"**：检测结果本身**没有**文本字段，但有两个现成的载体——
`Detection::label`（类名的字符串）和 `OnDemandResult::text`（按需模型/VLM 的回答）。
拼一句话是应用的事。

**关于依赖**：SDK 里**没有** JSON 库（`vendor/` 只有 googletest / mpp / ort / tcm），
**没有** kafka 客户端（没有 `librdkafka`），
**没有** cereal。板子上也没有 `libnlohmann`。
→ **这些都要应用自己带**（`nlohmann/json` 是 header-only，最省事）。

想让消息更小？**短字段名**（`c`/`m`/`d`）能省 ~50%，**零依赖**。
protobuf 能省 ~70%，但要应用侧引入依赖。

#### 2.5.5 SDK 为什么不做这些

**输出格式是应用的决定**（给 MQTT 的 JSON、给 Kafka 的 Avro、给 SIP 的告警）；
**投递方式决定阻塞语义**（丢不丢、丢多少是产品决定）；
**内置 broker 会拖进依赖**（`librdkafka`、cereal）；
**回调已经足够**（三条回调覆盖任何投递方式）。

**媒体通道留在 SDK 里，消息通道留在应用里**——
视频帧需要硬件编码器、DMA 和 CMA 准入控制，这是**硬件**的事；
结构化结果没有这种依赖，它需要的是**业务的协议**。

**上游 `VideoPipe.git` 的 `nodes/broker/` 是这个论断的实证**：
**15 个类**，因为它是「5 种序列化格式 × 4 种传输方式」的组合——
每接一个下游系统就多一个类、一次编译、一次 ABI 承诺。
上游其实已经把「格式」（`format_msg()`）和「传输」（`broke_msg()`）
**拆成两个虚函数**了，只是藏在一堆继承里。
SDK 把这个抽象提到 API 的表面：**15 个类 → 0 个类**（加上应用自己那几行）。

> **想抄一份**：`examples/example_sinks.cpp`——
> 三个 sink + 有界队列 + 可复现的对照实验，**零依赖**。
> 完整的取舍分析见 `docs/ARCHITECTURE.md` §6.2–§6.4。

> 其中 `vpsdk/vpsdk.h` 是**聚合头**，直接包含 types / config / pipeline / version，
> 再经 `vpsdk_types.h` 传递地包含 `vpsdk_export.h`；
> 第三方只需要 `#include "vpsdk/vpsdk.h"` 一个 include。

## 3. 配置


配置是一组朴素的结构体：`vpsdk::PipelineConfig` 持有一个 `vpsdk::CameraConfig` 向量、一个 `vpsdk::ModelConfig` 向量，以及一个 `vpsdk::OsdConfig`。

```cpp
#include "vpsdk/vpsdk.h"

vpsdk::PipelineConfig config;

// 模型。id 是共享的 KEY：声明相同 id 的摄像头共享同一个 NPU 会话。
vpsdk::ModelConfig model;
model.id = "yolo";
model.model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
model.labels_path = "./models/model_zoo/vision/yolov8/coco.names";
model.batch_size = 4;                 // 0 表示自动（见下文）
config.models.push_back(model);

// 摄像头。channel 是摄像头的 id：应用在结果中拿到的就是它。
vpsdk::CameraConfig camera;
camera.channel = 0;
camera.url = "rtsp://10.5.90.121:8554/cam2";
camera.model_id = "yolo";
camera.priority = 0;
config.cameras.push_back(camera);

// 结果。
config.on_result = [](const vpsdk::FrameResult& result) {
    for (const auto& detection : result.detections) {
        // detection.box.x, .y, .width, .height
        // detection.class_id, .score, .label, .track_id
    }
};

vpsdk::Pipeline pipeline(config);
pipeline.start();
```

### 3.1 模型 id 是共享的键

这是整个配置中最重要的一只旋钮。

声明**相同** `model_id` 的两个摄像头共享**同一个** NPU 会话、同一组 TCM 内存块，以及同一个调用线程。这些摄像头的帧随后被合并进该会话的**批轴**上。

声明**不同**模型 id 的两个摄像头则得到两个会话和两次提交。

**每个模型一个会话，而不是每个摄像头一个会话，能把宿主 CPU 的占用除以摄像头数量。**

### 3.2 批大小

`ModelConfig::batch_size` 是 NPU 在一次提交中收到的图片数量。在这块板子上，提交的成本由固定开销主导，所以四张图的批与一张图的批成本大致相同。

两条规则：

* **它必须是模型文件所声明的批大小。** NPU 的提供者不支持动态批维度：会话的批在第一次运行时被固定。厂商的文件按 `yolov8n.q_b4.onnx`（批 4）、`yolov8n.q_b4_b8.onnx`（批 8）、`yolov8n.q_b4_b12.onnx`（批 12）这样命名——名字里的 `_b<B>` 就是它声明的批。
* **`0` 表示自动**，这是正确的默认值：运行时从目录中挑选覆盖监视该模型的摄像头数量的最小批模型。批的填充是 NPU 计算的纯粹浪费。

### 3.3 优先级——当摄像头的重要性不同时

```cpp
camera.priority = 10;   // 关键摄像头
```

该优先级是合并构建未满的批时各摄像头的服务顺序：关键摄像头先被服务，而**相同**优先级的摄像头之间保持轮转的公平性。

它还有第二个作用：优先级大于 0 的摄像头可以**绕过**准入控制的队列。当合并队列被那些不重要的摄像头填满时，关键摄像头否则会被拒绝，它的帧率就会退化成合并的帧率，而不是它被承诺的帧率。

> 注意：`CameraConfig::priority` 是摄像头**在其模型内部**的优先级；`ModelConfig::model_priority` 是模型**之间**的优先级。两者是正交的。

### 3.4 NPU 核心的限制

```cpp
model.max_cores = 4;    // 0 表示不限制
```

`max_cores` 是该模型可以使用的 NPU 核心数**上限**，由调度器施加，应用永远不写核心掩码。

**它存在的原因（这一点是反直觉的）：**

K3 的 NPU 是一组需要提供者同步的 spine。驱动**多于**模型所能喂饱的核心数的会话不会更快，反而更慢，而且多出来的核心在空转等待。板子上的实测：

| 配置 | 单次延迟 | 吞吐 |
|---|---|---|
| 5 张图 / 8 核 | 57 ms | 87 fps |
| 5 张图 / 2 核 | 33 ms | **146 fps** |

因此，当 NPU 被超额订阅时，`max_cores` 是让一个模型**更快**的手段：它限制了本模型的核数，**剩余的核**被分配给其他模型。

`ModelConfig::model_priority` 是另一回事：它是各**模型**竞争 NPU 核心的顺序。优先级更高的模型先取核心，并且当 NPU 超额订阅时，它能保住属于自己的一个核心。

### 3.4.1 按需模型预留的核心

```cpp
vlm.on_demand = true;      // <-- 按需（episodic）模型
vlm.reserved_cores = 4;    // <-- 它借用的核心数
```

**"预留"是优先级，不是锁。** 这是最容易误解的一点：

- 一个**空闲**的按需模型**一个核心都不用**——不提交任何工作的会话不碰 NPU；
- 检测器的可用核心数**不**被按需模型的预留量减少：调度器把按需模型**排除
  在按权重的分配之外**，而分配的基数是**整块 NPU**；
- 按需模型运行时，它**独占**那段时间（连续跑的检测器停止向 NPU 提交），
  跑完立刻归还。

**板端实测**（`example_on_demand`，2026-12-08）：检测器的**容量**在按需模型
空闲时是 **10.33 次/秒**，在它借用核心之后回到 **10.33 次/秒**，**比值 1.00**。
`example_on_demand` 把这个测量做进了流程（"the ratio of the capacity after the
borrow"），所以每次板端回归都会检查它。

> **测量用的是几个窗口的最大值**：**扣住核**是一个**上限**（压低最大值），
> 而真实码流的抖动是**噪声**（随机出现，不压低最大值）。单个窗口会测到
> 噪声，结论就成了掷硬币。

> **要监控的是占空比（duty cycle）**，不是"核有没有被占"。门控报告里的
> `duty cycle` 是门关掉的时间占比，它是**独占的代价**：门关着的那段时间里，
> 检测器在等。这个数字是选 `reserved_cores` 与 `borrow_timeout_ms` 的依据。

### 3.4.2 VLM 的容量与多路摄像头的覆盖（实测）

**结论先说：在 K3 上，0.5B FastVLM 的容量约为每分钟 20 次推理，这是硬上限，
任何配置都不能提高它。**

测量条件：12 路 RTSP（cam5–cam16）、60 秒、`reserved_cores=4`、
整体占空比在饱和时恒为 98% 左右。

| max_tokens | text_threads | 运行数/60s | 平均延迟 | 检测 fps |
|---|---|---|---|---|
| 16 | 2 | 18 | 3727 ms | 29.2 |
| 16 | 6 | **21** | **3184 ms** | **39.8** |
| 24 | 4 | 19 | 3484 ms | 36.4 |
| 32 | 6 | 19 | 3510 ms | 37.5 |
| 48 | 4 | 13 | 3843 ms | 39.2 |

由此得到的结论：

- **`text_threads=6` 明显更好**：视觉编码器在 NPU 上跑的同时，文本解码是纯
  CPU，多线程直接缩短了独占窗口。代价是单次检测延迟从 29 ms 升到 49 ms，
  但总吞吐更高。
- **`max_tokens` 越小，容量越大**：16 明显优于 48。
- **`reserved_cores` 从 4 降到 2 没有收益**（占空比同为 73.5%）：瓶颈在 CPU
  的文本解码，不在 NPU 借用的核数。

**多路覆盖的真相**：即使容量够，仍会有摄像头在一轮内一次都没跑。
报告里表现为 `fires=0 refused=84` 这样的行：**它是被选中了，但队列满而被拒**，
不是"没被选中"。情节型模型的队列上限是 4 个请求。

**配额（`max_runs_per_window`）不能解决这个问题**：它决定"下一个服务谁"，
不决定"能服务多少"。要覆盖全部摄像头，唯一有效的手段是把需求降到容量之内，
例如 12 路时 `debounce_ms=30000`（每路每 30 秒一次，共 18 次/分钟）。

### 3.5 限流

`ModelConfig::infer_interval_ms` 是两次检测之间的最小间隔。

| 取值 | 含义 |
|---|---|
| `0`（默认） | **自适应**：决策来自模型队列的压力，而不是来自挂钟。被推入的帧就是 NPU 尚未看过的帧。它自动跟随 NPU，绝不让 NPU 空转。 |
| `< 0` | **不限制**：每一帧都推入，队列满时丢弃最旧的帧。 |
| `> 0` | 固定周期：一个人为的上限，每次部署都要重新调参。 |

`ModelConfig::per_channel_infer_interval_ms` 对位于该映射表中的摄像头覆盖它。实际部署中常常有一个**要紧**的摄像头（例如某个场地的闸口）和一批只偶尔看一眼的摄像头。

> **这个覆盖只在固定周期模式下生效**（即 `infer_interval_ms > 0`）。
> 在**自适应模式**（默认的 `0`）下它**完全无效**——自适应门跟随的是 NPU 的压力，
> 再加一层每摄像头的挂钟上限就等于第二个任意的天花板。
> 要给某一路摄像头单独限流，必须先把 `infer_interval_ms` 设成 `> 0`。

### 3.6 触发器——对事件而非对数据流作出反应

回调 `on_result` 会送达**每一个**结果，然后由应用自己判断什么才是重要的。触发器把这个判断搬进 SDK：应用声明自己**等待什么**，SDK 只送达匹配的结果。

```cpp
vpsdk::TriggerConfig trigger;
trigger.id = "intrusion";
trigger.channels = {0};          // 空列表表示"所有摄像头"
trigger.label = "person";        // 为空表示不关心类别
trigger.min_score = 0.5f;
trigger.min_detections = 1;      // > 1 表示事件是一个"群体"
trigger.debounce_ms = 2000;      // 同一次触发之间的最小间隔
config.triggers.push_back(trigger);

config.on_trigger = [](const vpsdk::TriggerEvent& event) {
    // 在检测线程上被调用：必须快速返回。
    std::cout << "the trigger " << event.trigger_id
              << " fired on the camera " << event.channel << std::endl;
};
```

**去抖（debounce）是关键。** 一个持续成立的条件（一个人站在镜头前）会在每一帧都触发。去抖是同一次触发两次触发之间的最小毫秒数，它使触发器成为一个**事件**而不是一种**状态**。

触发器适合这些场景：

- **告警**："摄像头 3 的区域里出现了人"；
- **录像**："有车经过，保存前后 10 秒"；
- **第二阶段**："检测到卡车时，运行车牌模型"；
- **告警限流**："每个摄像头每分钟最多一次告警"。

`Pipeline::trigger_statuses()` 给出每个触发器的触发次数，`Pipeline::report()` 也会把它打印出来。

### 3.7 多模型——一路视频流上的多个算法

一个真实的部署很少是"一路流 + 一个模型"。摄像头 0 要找人，摄像头 1 要找车，而闸口那个摄像头**两样都要看**。

#### 3.7.1 一路流喂多个模型（扇出）

```cpp
vpsdk::CameraConfig camera;
camera.channel = 0;
camera.url = "rtsp://...";
camera.model_id  = "detector";        // 主模型
camera.model_ids = {"guard"};         // 另一个模型：扇出
```

`model_id` 是**主**模型，`model_ids` 是**附加**的模型。主模型的结果会被 OSD 画到发布的画面上；附加模型的结果通过回调送达。

**这为什么重要？**

不用扇出的话，多模型就得开**多条流水线**，每条各解一遍码同一路流。板子的 CMA 是稀缺资源（一个 1080p 的池是 8 MB），而且第二个解码器会和第一个抢同一条流——实测会看到"the stream was dead"，然后每五秒重建一次解码器。

用扇出，**流只解一次**。

> **实现细节（重要）**：SDK 在源和检测器之间插入一个带**深拷贝**的 `vp_split_node`。引擎默认的分发是把**同一个** meta 指针推给所有订阅者，两个检测器线程会并发写同一个 `targets` 向量——那是数据竞争，向量扩容时会崩溃。深拷贝让每个分支拥有自己的**帧结构和像素**——每个分支各持一份全分辨率的 `cv::Mat`。只有设备的 DMA 缓冲（`hw_frame`）是共享的，因为它克隆不了。**代价**：内存按分支数倍增，一台 1080p 的画面是 8 MB，两个模型就是两份。

#### 3.7.2 触发器按模型过滤

```cpp
trigger.model_ids = {"guard"};    // 空列表表示"所有模型"
```

多个模型的结果送到**同一个**回调。`FrameResult::model_id` 是区分它们的依据，触发器也用同一个字段过滤。

**没有这个过滤，触发器是错的**：一个等待"guard 检出的人"的触发器，会同样在"detector 也检出了人"的结果上触发。

#### 3.7.3 异构布局——每个摄像头看不同的模型

布局是**数据**，不是代码：

```text
"0,1|1|0,1"   →   摄像头 0 看模型 0 和 1
                  摄像头 1 看模型 1
                  摄像头 2 看模型 0 和 1
```

布局可以从配置文件、数据库或消息总线来。**安装变了，代码不用变**——这是整个 SDK 面向第三方开发者的核心价值。

#### 3.7.4 三个决策，一段代码

一个多模型应用需要决定三件事，SDK 各给一个旋钮：

| 决策 | 旋钮 | 说明 |
|---|---|---|
| **谁看谁** | `CameraConfig::model_ids` + 布局 | 扇出与异构 |
| **谁拿核** | `ModelConfig::model_priority` + `max_cores` | 核心竞争的顺序与上限 |
| **结果去哪** | `FrameResult::model_id` + `TriggerConfig::model_ids` | 路由与事件 |

完整可抄的模板见 `examples/example_multi_model_app.cpp`，它同时演示了扇出、异构布局、按模型路由和按模型过滤的触发器。

```bash
./build/bin/example_multi_model_app \
    --urls rtsp://cam/1 rtsp://cam/2 \
    --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx --labels ./models/model_zoo/vision/yolov8/coco.names \
    --layout "0,1|1" --seconds 30
```

#### 3.7.5 级联（第二个模型吃第一个模型的框）

**级联已经实现了。** 一个 `ModelConfig` 的 `input_model` 非空，它就是**二级模型**：它不吃视频流，它吃**一级模型的检测框**。

```cpp
// 一级：检测器，全程跑
vpsdk::ModelConfig detector;
detector.id = "detector";
detector.model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
detector.labels_path = "./models/model_zoo/vision/yolov8/coco.names";
detector.input_width = 640;
detector.input_height = 640;
config.models.push_back(detector);

// 二级：分类器，只在一级框出来的图上跑
vpsdk::ModelConfig classifier;
classifier.id = "colour";
classifier.model_path = "./models/model_zoo/vision/resnet/classifier_ppresnet50.onnx";
classifier.labels_path = "./models/model_zoo/vision/resnet/imagenet_classes.txt";
classifier.input_width = 224;
classifier.input_height = 224;

// ↓ 这一行就是级联的全部
classifier.input_model = "detector";

// 只对大目标分类：小框的裁剪图只有几个像素，推理纯属浪费 NPU
classifier.min_box_width = 32;
classifier.min_box_height = 32;
classifier.crop_padding = 10;          // 目标常常比框大
classifier.applies_to_class_ids = {2};  // 只看车（coco 的 class 2）
config.models.push_back(classifier);
```

**摄像头只挂一级模型。** 级联不是视频流的一部分，它由一级模型的检测器喂：

```cpp
camera.model_id = "detector";   // 不是 "colour"
```

**副标签会回到应用手里**，挂在 `Detection` 的三个新字段上：

```cpp
config.on_result = [](const vpsdk::FrameResult& result) {
    for (const auto& d : result.detections) {
        if (!d.secondary_labels.empty()) {
            // d.label         是一级模型的标签（"car"）
            // d.secondary_labels[0] 是二级的标签（"limousine"）
        }
    }
};
```

**级联有两个必须知道的行为：**

| 行为 | 说明 |
|---|---|
| **结果会发布两次** | 先是只有框的那次（一级），再是带副标签的那次（二级）。`frame_index` 相同，应用靠它识别这是同一帧的更新。 |
| **视频流不等级联** | 一级检测完立刻发布，二级在后台跑。代价是**延迟**：二级结论比框晚一个阶段。 |

> 级联不会拖慢视频。二级是检测器的**消费者**，不是帧路径上的节点。

> **尺寸必须用模型自己的。** 二级模型的输入尺寸会被 provider 强制执行——喂错尺寸会让 NPU runtime 直接抛异常，而那个异常**捕获不到**（vendor 在自己的线程里抛），进程会被 `std::terminate` 掉。SDK 已经改成从模型文件读真实尺寸，你配置里的 `input_width/height` 只是兜底。

> 一级模型必须是**一级**模型（`input_model` 为空）。级联套级联不被支持，构建时会直接报错。

**摄像头不能挂级联，也不能挂按需模型。** 这两条是**构建期**的硬错误（`vpsdk::Error`）：

```cpp
camera.model_id = "colour";   // ✗ 构建时报错：
                              //   the camera 0 watches the model 'colour', which is a CASCADE ...
camera.model_id = "vlm";      // ✗ 构建时报错：EPISODIC
camera.model_id = "detector"; // ✓ 正确
```

**为什么要在构建期拦住？** 因为这两种错误在运行期是**静默**的：级联不吃视频流，
按需模型不订阅视频流，所以摄像头挂上它们之后**什么都收不到**——框永远不出现，
而部署方在画面上找不到任何线索。构建期报错让它变成一条明确的诊断信息。

同样在构建期被拒绝的还有：

| 错误配置 | 报错原因 |
|---|---|
| 摄像头挂了级联/按需模型 | 摄像头只能看**一级**模型 |
| 级联的一级模型没有摄像头看 | 级联永远不会被触发 |
| 级联的一级模型是按需模型 | 按需模型不产生框，级联无从吃起 |
| 按需模型没有任何来源 | 它会拒绝每一次请求，且不给出原因 |

完整例子：`examples/example_cascade.cpp`。

#### 3.7.6 按需模型（只在需要时跑，并独占 NPU 核）

**按需模型已经实现了。** 它**不订阅视频流**，只在应用主动要求、或触发器命中时才跑一次；跑的时候**独占借用 NPU 核**，检测器暂停提交。

```cpp
vpsdk::ModelConfig episodic;
episodic.id = "vlm";
episodic.model_path = "./models/model_zoo/vision/resnet/classifier_ppresnet50.onnx";
episodic.labels_path = "./models/model_zoo/vision/resnet/imagenet_classes.txt";
episodic.input_width = 224;
episodic.input_height = 224;
episodic.on_demand = true;          // ← 这一行就是按需
episodic.reserved_cores = 2;        // 预留 2 个核（是优先级，不是锁）
episodic.borrow_timeout_ms = 5000;  // 借用的上限：挂死的借用者不能永远停掉检测器
config.models.push_back(episodic);
```

**两种触发方式：**

```cpp
// 1. 手动：应用自己决定
pipeline.run_on_demand_model("vlm");     // 不阻塞，入队
pipeline.on_demand_pending("vlm");       // 问它在不在忙

// 2. 触发器：命中检测结果时自动启动
vpsdk::OnDemandTriggerConfig trigger;
trigger.id = "describe_the_person";
trigger.model_id = "vlm";            // 要跑的模型
trigger.watched_model_id = "guard";  // 观察哪个模型
trigger.label = "person";
trigger.min_score = 0.6f;
trigger.min_detections = 1;
trigger.debounce_ms = 5000;          // ← 必填，见下
config.on_demand_triggers.push_back(trigger);
```

**结果通过 `on_demand_result` 回调回来：**

```cpp
config.on_demand_result = [](const vpsdk::OnDemandResult& r) {
    // r.model_id / r.channel / r.frame_index / r.class_id / r.score / r.text
    // r.failed / r.error / r.duration_us
};
```

**去抖（debounce）是强制的。** 没有去抖的触发器会在每个命中的帧上启动一次运行，按需模型就变成了常驻模型，检测器会被永远停掉。SDK 在构建管线时就拒绝这种配置。

**借核是有界的，而且有账可查：**

```
 the episodic model 'vlm': 4 run(s), 0 refused request(s), 0 failure(s), 3674613 us of borrowed cores
 the core gate: open, 1 submission(s) in flight, closed 4 time(s)
   the duty cycle: 10.0% closed (3004 ms closed, 27004 ms open), 4 borrow(s), 0 refused submission(s), 635 accepted
```

`duty cycle` 就是独占的代价：10% 的时间检测器在等。**这个数字是选参数的依据**——如果它太高，说明按需模型太贵，或者触发器太频繁。

**级联与按需互斥。** 一个模型不能既是级联又是按需：级联被框喂，按需被应用喂。构建时直接报错。

完整例子：`examples/example_on_demand.cpp`。

### 3.8 叠加层

```cpp
config.osd.draw_mode = vpsdk::OsdConfig::DrawMode::InPlace;
```

| 模式 | 作用 | 在 K3 上的代价 |
|---|---|---|
| `Overlay` | 框画在一张 rgba 叠加图上，由设备混合进画面 | 30 MB 内存流量，每 1080p 帧约 53 ms，每通道 48 MB DMA |
| `Device2d` | 框由设备的 2D 引擎绘制 | 每帧 207 ms——**不适合实时流水线** |
| `InPlace` | 框**就地**绘制，直接画在设备的画面上 | 几微秒，叠加层无 DMA |
| `ZeroCopy` | 框画在**解码器自身**的画面上，连拷贝都不做 | 完全不拷贝 |

`InPlace` 是**默认值**，也是实时流水线的正确选择。`ZeroCopy` 最快，但要求检测是异步的。

`config.osd.enabled = false` 会彻底移除 OSD 节点：解码器的画面直接进编码器。这是用来判断问题出在绘制环节还是流水线其余部分的开关。

**原始流（无 OSD）示例：** `examples/example_raw_stream.cpp`。当应用要自己画框
（在自己的窗口里画）、或者下游系统自己标注、或者要测量绘制本身的代价时，
把 OSD 关掉：

```bash
./build/bin/example_raw_stream \
    --url rtsp://10.5.90.121:8554/cam2 \
    --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx --labels ./models/model_zoo/vision/yolov8/coco.names --seconds 30
```

**检测结果依然会送达应用**——检测框住在模型的 slot 里，不经过 OSD。
关掉 OSD 只影响**画**，不影响**检测**。

### 3.9 日志与厂商追踪（部署运维）

#### 3.9.1 SDK 自己的日志

```cpp
config.log_level = "info";        // error / warn / info / debug / trace
config.log_to_console = true;      // 是否打到控制台
config.log_file = "/var/log/app.log";  // 空字符串：不写单文件
```

| 环境变量 | 作用 | 优先级 |
|---|---|---|
| `VPSDK_LOG_LEVEL` | 覆盖 `config.log_level` | **高于配置** |
| `VPSDK_LOG_FILE` | 覆盖 `config.log_file` | **高于配置** |
| `VPSDK_MPP_LOG_LEVEL` | 厂商媒体 SDK 的追踪级别 | **高于配置** |

环境变量优先于配置，是为了让**运维**在不改代码、不重新编译的前提下调整日志——
部署现场需要厂商追踪的时候，永远是生产现场。

#### 3.9.2 厂商追踪会淹没控制台：这是一个必须知道的事实

spacemit 媒体 SDK 会自己打印追踪行（`[MPP-DEBUG]`、`[MPP-INFO]`、`[MPP-ERROR]`），
**而且无视 SDK 的日志级别**。实测：4 路摄像头 25 fps 时每秒数百行，
把框架自己的日志完全淹没，`report()` 的输出无法阅读，部署方自己的错误也看不见。

**SDK 做了两件事：**

1. **设置厂商日志级别。** `mpp_set_log_level()` 由 `libmpp` 导出，
   对 `libmpp` 自身的追踪有效（级别 1 FATAL … 6 TRACE）。

2. **把厂商追踪重定向到日志文件。** 这一步是必需的，因为：

   > **厂商的限制：** 编解码插件（`~/.mpp/plugins/*.so`）**静态链接了各自的一份
   > 日志器**，它们不导出 `mpp_set_log_level`，它们那份级别变量和 `libmpp`
   > 的是**两个不同的变量**。因此插件的追踪**无法用级别静音**——
   > 而插件的追踪恰恰是绝大多数行。

   实测：把 `libmpp` 的级别设为 1（FATAL），插件的 `[MPP-DEBUG]` 行**一行不少**。
   这是厂商 SDK 的限制，不是 SDK 的缺陷。

   因此 SDK 用 `dup2()` 把**标准输出**重定向到日志文件。
   框架自己的日志走的是 `init()` 时保存的**原始 stdout 副本**，
   所以控制台依然能看到 `[Info ] ...` 这些真正需要看的行。

**实测效果**（单摄像头，6 秒）：

| | 控制台 | 日志文件 |
|---|---|---|
| 修复前 | 228 行（含 103 行厂商追踪） | — |
| 修复后 | **61 行，厂商追踪 0 行** | 219 行（102 行厂商追踪 + 38 行框架日志） |

> **注意：厂商追踪写在 stdout 上，不是 stderr。** 这是实测结论，
> 也因此是重定向 stdout 而不是 stderr 的原因。

> **注意：stdio 缓冲。** 厂商追踪用 `printf()` 写 stdout，
> 而 stdout 在非终端下是**缓冲**的。`dup2()` 只改变描述符指向，不动已填充的缓冲区。
> 因此重定向前后必须 **`fflush(stdout)`**：否则一半的行留在缓冲区里，
> 它们的去向由**时机**决定而不是由意图决定（实测：一半在控制台，一半在文件）。

> `stderr` **完全不受影响**。应用自己写到 stderr 的内容照常输出。

#### 3.9.3 排障时怎么用

```bash
# 平时：控制台干净，只看框架日志
./build/bin/example_multi_camera --urls ... --model ...

# 出问题时：把所有东西收进一个文件，厂商追踪也在里面
VPSDK_LOG_FILE=/tmp/vpsdk.log ./build/bin/example_multi_camera --urls ...
grep MPP- /tmp/vpsdk.log        # 厂商追踪
grep -E "Info |Warn |Error " /tmp/vpsdk.log   # 框架日志
```

**厂商追踪的控制台抑制是尽力而为的**（因为插件的日志器无法控制），
**但只要指定了 `VPSDK_LOG_FILE`，控制台就是干净的**——
这是可靠的那条路。

### 3.10 发布的视频流

```cpp
camera.publish_path = "/live0";    // 为空：该摄像头不发布任何内容
camera.publish_port = 9000;        // 0 表示 SDK 的默认值（9000）
camera.bitrate_kbps = 4096;
camera.gop_size = 25;
```

多个摄像头可以在**同一个**端口上发布：此时它们共享同一个服务器。`Pipeline::stream_url(channel)` 返回该 URL，但**仅当**视频流真正挂载时才有效：一个什么都不提供的 URL 比没有 URL 更糟。

### 3.11 应用推入的图片

`url` 为**空**的摄像头就是推流源：由应用来喂。

```cpp
vpsdk::Pipeline pipeline(config);
pipeline.start();

vpsdk::ImageView view;
view.data = pixels;          // BGR24 缓冲区（每像素 3 字节，顺序是 B、G、R）
view.width = 1280;
view.height = 720;
view.stride = 1280 * 3;      // 一行的字节数；0 表示 width * 3（行是紧凑的）
view.pts_us = now_us;        // 0 表示"由 SDK 自己打时间戳"
pipeline.push_frame(0, view);
```

> **像素格式只有 BGR24。** `ImageView` 没有 `format` 字段：SDK 只接受 BGR24
> （opencv 的通道顺序），每像素 3 字节。NV12/YUV 的输入需要应用自己转换——
> 这是一次**必须**发生的拷贝（解码器输出的 NV12 已经在设备内存里，
> 应用自己推流时拿到的通常已经是 RGB/BGR）。
>
> `stride` 是**字节数**不是像素数：`width * 3` 是紧凑的行，一行 1280 像素
> 就是 3840 字节。

队列是有界的：当流水线比调用者慢时，**最旧**的图片会被丢弃，因为实时流水线想要的是最新的图片。

**时间戳会一路走到结果里。** `ImageView::pts_us` 随帧进入流水线，
检测结果以它为时间戳（`FrameResult::pts_us`），应用因此能算出结果的年龄：

```cpp
view.pts_us = /* 采集时刻的微秒 */;
pipeline.push_frame(0, view);
// ...
config.on_result = [](const vpsdk::FrameResult& result) {
    int64_t age_us = /* 现在的时刻 */ - static_cast<int64_t>(result.pts_us);
    // age_us 就是这个结果对应画面的年龄
};
```

`pts_us` 为 0 时，SDK 用自己的 steady clock 打时间戳（行为与之前一致）。

### 3.12 跟踪与物体 id

需要"人""车"这种**物体**而不是"框"的时候，打开跟踪：

```cpp
vpsdk::ModelConfig model;
model.enable_tracking = true;      // 物体的 id 被计算并发布
```

`Detection::track_id` 就是那个 id，未开启时为 `-1`。

**同一摄像头的多个流共享 id。** 这是部署时最容易搞错的一点：跟踪器以
**源摄像头**为键，不是以通道为键。所以同一个摄像头扇出到三个流时，三个流
里的同一个人有**同一个 id**，计数不会翻三倍。

因此附加流要用 `publish_paths` 声明：

```cpp
vpsdk::CameraConfig camera;
camera.channel = 0;
camera.url = "rtsp://10.5.90.121:8554/cam11";
camera.model_id = "detector";
camera.publish_path  = "/live0";
camera.publish_paths = {"/live1", "/live2"};   // 同一摄像头的另外两个流
```

如果改用三个独立的摄像头声明同一条流，会有两个后果：流被解码三次（多占
CMA），而且**三套 id 互不相同**（人被数三次）。

**遥测在 `CameraStatus` 里**：

| 字段 | 含义 |
|---|---|
| `tracked_objects` | 曾经给出过的 id 的数量（会增长） |
| `track_matched` | 保持住了 id 的检测数 |
| `track_created` | 新建了 id 的检测数 |
| `track_refused` | 关联被拒绝、只好新建 id 的检测数 |

`track_matched / (track_matched + track_created)` 是 id 的**稳定性**：接近 1 说明稳定，很小说明
id 在抖动（此时"数物体"是没有意义的）。分母**不是** `detections`：那个计数器按流重复
计数同一张图。

完整的可运行演示见 `examples/example_track_id.cpp`。

## 4. 结果

`vpsdk::FrameResult` 携带：

| 字段 | 含义 |
|---|---|
| `channel` | 结果所属的摄像头 |
| `model_id` | 产生这个结果的模型。多模型时**必须**用它区分来源 |
| `frame_index` | 该摄像头的帧序号 |
| `width`、`height` | 摄像头画面的几何尺寸 |
| `pts_us` | 帧的时间戳，单位微秒（与 `uptime_ms()` 同一时钟） |
| `latency_us` | 从帧被派发到其结果被发布之间的时间 |
| `detections` | 检测框 |
| `reused` | 为 true 表示这些框属于**更早**的一帧 |

`Box` 的坐标位于**摄像头画面**的坐标空间，而非网络输入的几何尺寸：应用可以直接把它画在收到的帧上，无需任何缩放。

**`reused` 很重要。** 异步检测把视频的速率与检测的速率解耦了：画在某一帧上的框，可能来自前一帧。在帧上画框的应用必须尊重 `reused`。

回调在**检测线程**（SDK 唯一的 watcher 线程）上被调用。它必须**快速**返回，并且必须**线程安全**。

**线程模型的准确事实**（已在 `src/sdk/vpsdk_pipeline.cpp` 核实）：

| 回调 | 线程 | 说明 |
|---|---|---|
| `on_result` | **唯一的 watcher 线程** | `Pipeline::start()` 只创建**一个** watcher 线程，它遍历**所有**模型的 slot，所以**所有模型的结果都在同一个线程上**回调 |
| `on_trigger` | **同一个 watcher 线程** | 在 `on_result` 之前被求值（`publish_result` 里的顺序） |
| `on_demand_result` | **按需模型自己的 worker 线程** | `vp_on_demand_infer_node::worker_loop()`，每个按需模型一个 |

所以：**结果和触发回调之间不需要额外的同步**（同一个线程）；
但**按需回调和结果回调之间需要**（两个不同的线程）——
如果你的 sink 会被这两者同时写，必须自己加锁。

### 4.1 统计与报告

```cpp
const auto stats = pipeline.stats();
// stats.inferences        提交给 NPU 的次数
// stats.dropped           被准入控制丢弃的帧数
// stats.batch_fill_rate   真实帧数与槽位数的比值
// stats.fps               整条流水线的帧率
// stats.camera_count、stats.model_count

const auto status = pipeline.camera_status(0);
// status.decoded_frames、status.decoder_errors、status.reconnections、
// status.dropped_frames、status.detections、status.fps、status.latency_ms、
// status.stream_clients、status.stream_mounted

const std::string text = pipeline.report();
```

`report()` 是对运维人员那个问题的回答：*"现在在跑什么，跑多快？"* 它就是示例打印出来的那段文本。

`batch_fill_rate` 低于约 60% 意味着摄像头产生的图片不足以填满这个批：要么批太大，要么摄像头太慢。

## 5. 生命周期

```cpp
vpsdk::Pipeline pipeline(config);
pipeline.start();
// ... 干活 ...
pipeline.stop();
```

`start()` 在流水线无法启动时（硬件解码器不可用、模型无法加载等）抛出 `vpsdk::Error`。

`stop()` **必须**被调用，且必须**只调用一次**。它是幂等的，流水线的析构函数也会调用它。拆除顺序是 NPU 厂商运行时所要求的那个：

1. 数据源被断开：帧不再流动；
2. 检测器的 worker 被停止：不再有推理在运行；
3. 节点被销毁：NPU 会话被释放。

跳过 `stop()`（或者在结果回调里调用它）会让 NPU 会话继续存活，进程可能在退出时死掉。

## 6. 陷阱

### 6.1 系统的库

板子自带自己的 ONNX Runtime、NPU 提供者、媒体 SDK 以及 NPU 内存管理器的版本。挑中系统那套的部署能够运行，但会以很难诊断的方式出问题（NPU 核函数崩溃、画面损坏、吞吐从一天到另一个天发生变化）。

检查方法见 §2.1 和 §2.2。

### 6.2 板子的 CMA

CMA 是共享资源。1920×1080 的四个摄像头需要它，而当 CMA 碎片化时，板子会拒绝一个 8 MB 的池：

```
[mpp] the pool of 1920x1080 (rgba, 8294400 bytes) is REFUSED: the CMA of the
       board is under pressure and this pool needs a contiguous block that
       cannot be found in a fragmented CMA
```

遇到这种情况时，降低编码的分辨率，或者摄像头的数量。

### 6.3 十二路视频流：批的选择与 CMA 的硬约束

规格书承诺**"多路视频流（最大 = 12 路）"**。这一节是它的**部署约束**。

**环境**：板子 `10.5.90.70`（SpacemiT K3，8 个 AI 核），十二路 RTSP 流
`cam7`…`cam18`（`rtsp://10.5.90.121:8554/camN`，1920x1080），共享**一个**模型
（`yolov8n.q_b4.onnx`），**一路会话**。

**批的选择是决定性的。** NPU 提供者不支持动态批：批是**模型文件**的属性。
未转换的模型声明批 4，节点在十二路时需要**批 12**，因此必须用
`mkbatch.py` 转换出 `_b12` 的文件：

```bash
# the conversion is a DEPLOYMENT step: it is done once, on the model.
python3 scripts/mkbatch.py models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
                          models/model_zoo/vision/yolov8/yolov8n.q_b4_b12.onnx 12
```

实测四种配置：

| 批 | 路数 | 会话 | 填充率 | 每秒推理 | AI 核 | **CMA 剩余** | 挂载 |
|---|---|---|---|---|---|---|---|
| 1（填充） | 12 | 1 | 99.0% | 38 img/s | 7.07/8 | 111 MiB（**振荡** 12→113→0） | **10/12** |
| **4** | 12 | 1 | **100.0%** | **80 img/s** | 7.05/8 | **171 MiB（完全平）** | **12/12** |
| 8 | 12 | 1 | 99.1% | 82 img/s | 7.15/8 | 154 MiB | 12/12 |
| 12 | 12 | 1 | 98.4% | 60 img/s | 6.43/8 | **0 kB（耗尽）** | **10/12** |

**读法**：

1. **批 4 是最优点**。填充率 **100%**，吞吐 **80 img/s**（是批 1 的 2.1 倍），
   CMA 稳定在 171 MiB，十二路全部挂载。**部署十二路时用批 4。**
2. **批 12 反而更差**：CMA 归零，两路摄像头（cam11、cam15）根本挂不上
   （`decoded 0, stream not mounted`）。批 12 需要 12 张图的输入缓冲，
   而 CMA 是这十二路的瓶颈 —— 批越大，缓冲越厚。
3. **批 1 的"99% 填充率"是假的**：批是 1，填充率必然是 99%（补齐用的）。
   真正的指标是吞吐：38 img/s，只有批 4 的一半。
4. **AI 核只用到 7.05/8（88%）**：十二路 × 30 fps = 360 fps 的输入，
   而 NPU 在这个模型上能吞 ~80 img/s。**NPU 不是瓶颈，批的调度才是。**

**十二路 + 十二路推流是临界配置。** CMA 是硬约束（512 MiB 的池，十二路
1080p30 的解码缓冲 + 推理的 TCM 池）：

| 配置 | CMA 起始 | CMA 稳态 | 结论 |
|---|---|---|---|
| 只解码 + 推理 | 443 MiB | **171 MiB** | 平坦，180 s 无振荡 ✅ |
| 解码 + 推理 + **RTSP 推流** | 443 MiB | **111 MiB，且振荡到 0** | 十二路推流会吃掉 CMA ⚠️ |

推流（十二个编码器 + 十二个解码器）让 CMA 从 171 MiB 掉到 111 MiB，
并在 70–100 s 之间**跌到 0**（解码器重建失败）。**十二路 + 十二路推流
在 512 MiB 的 CMA 上是临界配置**，而**十二路只推理是稳的**。

**"死流"不是 SDK 的缺陷。** 两次运行各有一路摄像头反复报
`the source has published nothing`（先 cam14，后 cam18），
但**每次都是不同的那一路**，且单独跑那一路时它完全正常（117 帧/20 s）。
用 ffmpeg 逐路检查发现：**十二路里有六路的 H.264 本身有参考帧错误**
（`Missing reference picture`、`co located POCs unavailable`）：

| cam7 | cam8 | cam9 | cam10 | cam11 | cam12 |
|---|---|---|---|---|---|
| 0 | 0 | **5** | 0 | **6** | 0 |

| cam13 | cam14 | cam15 | cam16 | cam17 | cam18 |
|---|---|---|---|---|---|
| **10** | **7** | **9** | **2** | **3** | 0 |

**结论**：路数够（十二路全部有码流），但**码流质量不够** —— 六路有丢包
导致的参考帧断裂。SDK 的行为是正确的：检测到流断了就**重建解码通道**
并继续，而不是崩溃或静默出黑帧。**部署方应先修码流。**

### 6.4 参考实现里的四个摄像头

参考测试环境使用 `10.5.90.121:8554` 上的四个 RTSP 摄像头，名为 `cam2`、`cam3`、`cam4` 和 `cam5`。它们**分辨率各不相同**：`cam2` 是 580×326，`cam3` 和 `cam4` 是 1920×1080，`cam5` 是 1280×720。引擎会把每一张图片缩放到模型的输入尺寸，所以混用没有问题，但当某个摄像头偏慢时值得知道这一点。

### 6.5 摄像头误标了传输头

有些摄像头在 TCP 传输的 SETUP 之后这样回答：

```
Transport: RTP/AVP;unicast;interleaved=0-1
```

`RTP/AVP` 而不是 `RTP/AVP/TCP`。这违反 RFC 2326，而板子上的摄像头确实这样做。

SDK 会认出它：**带 `interleaved=` 的传输头就是 TCP 传输**，无论它被写成什么名字。这条修复在 v1.0.4 之前**不存在**，那时这类摄像头的流会直接死掉（客户端按裸 RTP 读，而服务器发的是交错帧）。

> **2026-12-08 已在板子上用 A/B 对比证明**：同一个"误标代理"（转发真实
> 摄像头的视频，但把传输头写错），旧的 SDK **解码 0 帧、84 次重连**，
> 修好的 SDK **解码 263 帧、1567 个检测**。
>
> 实验室的 16 路摄像头**全部**正确地回答 `RTP/AVP/TCP`，所以这条路径在
> 常规部署里不会被触发。

如果你接的是自己的摄像头而流不通，看一眼它的 SETUP 回答里 `Transport` 那一行：它应当是 `RTP/AVP/TCP;unicast;interleaved=0-1`。

### 6.6 最初的几秒

第四个解码器需要几秒钟才能送出第一张图片。因此十秒的测试对四个摄像头来说太短：第四个会报告 `decoded 0`。**四个摄像头的测试至少要用十五秒。**

### 6.7 调试器

板子上的 `gdb` 可以用，core dump 在工作目录里。它们是诊断厂商运行时内部崩溃的唯一手段：

```bash
$ gdb ./build/bin/example_multi_camera core.1259787
(gdb) bt
```

## 7. 示例

前三个示例是喂给 SDK 的三种方式，后八个示例是部署真正会用到的 SDK 特性。

| 示例 | 展示的内容 |
|---|---|
| `example_single_camera` | 最简单的情况：一个摄像头，一个模型 |
| `example_multi_camera` | 多个摄像头共享一个模型，附统计信息 |
| `example_push_source` | 图片来自应用自身 |
| `example_multi_model` | 多个模型竞争 NPU 核心：`max_cores` 核限制与 `model_priority` 模型优先级 |
| **`example_multi_model_app`** | **多模型应用的模板**：一路流扇出到多个模型、异构布局、按模型路由结果、按模型过滤触发器 |
| `example_camera_priority` | 摄像头的重要性不同：`CameraConfig::priority` |
| `example_trigger` | 对事件而非对数据流作出反应：告警、去抖、事件条件 |
| `example_orchestration` | 多条流水线协同：生命周期、共享状态、资源分配 |
| **`example_cascade`** | **级联**：二级模型吃一级模型的框，副标签回到应用手里 |
| **`example_on_demand`** | **按需模型**：只在需要时跑，独占借用 NPU 核；并**实测**空闲时它的核被归还给检测器（吞吐比值 1.00） |
| `example_raw_stream` | **原始流**：发布的画面不带任何绘制，检测结果照常送达 |
| **`example_track_id`** | **物体 id**：`enable_tracking`、id 的稳定性、同一摄像头的多个流**共享** id |
| **`example_sinks`** | **多个输出**：json 文件 + text 日志 + kafka topic；**有界队列**把网络挡在检测线程之外；`--kafka-delay` 可复现"网络拖慢检测"的对照实验（实测 10/s → 5/s） |

**想做多模型的应用，就从 `example_multi_model_app` 开始抄。** 它的文件头注释解释了每一个决策的理由，以及它与上游 VideoPipe 三个多模型样例（`1-N-N_sample`、`hetero_models_sample`、`media_rtsp_dual_multi_model_sample`）的对应关系。

**想把结果送到外面去，就从 `example_sinks` 开始抄。** 它演示了"多个输出"的正确形状：
**一个回调**分发给**多个 sink**，网络 sink 走**有界队列**，
并且它的文件头说明了**为什么不能直接在回调里发网络**（有实测数据）。

```bash
./build/bin/example_multi_camera \
    --urls rtsp://10.5.90.121:8554/cam2 rtsp://10.5.90.121:8554/cam3 \
           rtsp://10.5.90.121:8554/cam4 rtsp://10.5.90.121:8554/cam5 \
    --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx \
    --labels ./models/model_zoo/vision/yolov8/coco.names \
    --batch 4 --seconds 30
```

有用的输出是最后一行 `[status]`：

```
 [status] results 676 | inferences 915 | dropped 37 | fill rate 86.194% |
          latency 16.599ms | 1 session(s) for 4 camera(s)
```

多模型模板的用法——`--layout` 是**布局数据**，不是代码：

```bash
./build/bin/example_multi_model_app \
    --urls rtsp://10.5.90.121:8554/cam2 rtsp://10.5.90.121:8554/cam3 \
    --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx --labels ./models/model_zoo/vision/yolov8/coco.names \
    --batch 4 --layout "0,1|1" --seconds 30
```

它会打印出每个布局的解析结果，以及每个模型、每个摄像头的结果与检测计数：

```
 the layout: 0,1|1
 the camera 0 watches: detector guard
 the camera 1 watches: guard
```

### 7.1 回归测试

板子上有一个跑完全部示例的脚本，它检查每个示例的退出码（拆除阶段的崩溃会以非零退出码暴露出来）：

```bash
./scripts/run_examples_regression.sh 25
```

当前状态：**12 项全部通过，0 个失败。**

| 检查项 | 它验证什么 |
|---|---|
| `example_single_camera` … `example_track_id` | 12 个示例的退出码：拆流阶段的崩溃（vendor NPU 的 sigsegv、自连接的死锁）会暴露成非零退出码 |
| `example_raw_stream` | 发布的画面不带绘制，且检测结果照常送达 |

> **关于契约测试。** SDK 的公共 API 契约（构建期校验、生命周期、错误码）
> 由 `tests/api/` 下的单元测试断言，它们在 CI 的**快轨**上每次 push 都跑，
> 不需要硬件，也不需要网络。**板端回归只跑需要板子的示例** —— 板子稀缺，
> 它的时间应该花在真硬件上。

### 7.2 编排示例的两个约束

`example_orchestration` 演示了多条流水线协同工作，其中有两个约束值得提前知道：

* **流水线不可重启。** `stop()` 会释放节点、NPU 会话和设备缓冲区，被停止的流水线无法再次启动。一个按需运行的作业必须**每次都新建一条流水线**。
* **NPU 会话的加载需要约十秒。** 因此按需启动的作业必须运行足够久，否则它在模型加载完成之前就停止了，什么也产出不了。

此外，两条流水线拉**同一路** RTSP 流会互相争抢（先启动的解码器占住它，另一条会报"the stream was dead"并每五秒重建解码器）。实际部署中应当给每条流水线自己的摄像头，或者由应用解码一次、以推流源的方式分发给多条流水线。
