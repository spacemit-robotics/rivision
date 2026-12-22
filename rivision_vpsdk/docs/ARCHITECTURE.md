# VideoPipe SDK 架构说明

## 1. 这个 SDK 是什么

`video_pipe_sdk` 是构建在 `video_pipe` 引擎之上的一层轻量、稳定的 C++ 接口。它存在的理由只有一个：**第三方集成者必须能在完全不了解引擎内部实现的前提下，运行一条多摄像头、NPU 检测流水线。**

引擎（`video_pipe`）是一个图框架：它构建由节点（数据源、检测器、叠加层、编码器）组成的流水线，把它们调度到 SpacemiT K3 的八个 AI 核上，并掌管硬件路径的每一个细节。它同时也是庞大的——大约 60 个节点、一个模型注册表、一个核调度器、一层消息代理、一个 VLM 门控，等等。

对集成者而言，这些全是噪声。他们真正需要的只有六件事：

1. 声明自己的摄像头的方式；
2. 声明自己的模型和期望批大小的方式；
3. 接收每一帧检测结果的方式；
4. 如果需要，发布带标注视频流的方式；
5. 让**第二个模型吃第一个模型的框**（级联）的方式；
6. 让一个**只在需要时才跑**、且**独占 NPU 核**的模型跑起来的方式（按需模型）。

这就是本 SDK 的全部对外表面。它是 3503 行的公开头文件（7 个头文件）加三个实现文件（4920 行）。

## 2. 分层结构

```
+-------------------------------------------------------+
|    应用（集成者）                                       |
+-------------------------------------------------------+
                            |  vpsdk.h（34 行）
+-------------------------------------------------------+
|  SDK：src/sdk/vpsdk_pipeline.cpp（3560 行）            |
|  - 把配置翻译成引擎节点                                 |
|  - 管理流水线的生命周期                                 |
|  - 把引擎结果翻译成应用结果                             |
+-------------------------------------------------------+
                            |  vp/nodes/...（引擎）
+-------------------------------------------------------+
|  video_pipe 的引擎（未改动）                            |
+-------------------------------------------------------+
                            |  dlopen / link
+-------------------------------------------------------+
|  spacemit 的内置 SDK                                    |
|  vendor/spacemit-ort  （onnxruntime + NPU 执行提供者）  |
|  vendor/spacemit-mpp  （媒体 SDK）                      |
|  vendor/spine-tcm     （NPU 内存管理器）                |
+-------------------------------------------------------+
```

**引擎的差异是精确可枚举的。** SDK 的 `src/core` 目录树是 `video_pipe` 的 `src` 与 `include` 目录树的副本，去掉了集成者用不到的节点，并修掉了在板子上发现的那些引擎缺陷（见 §5.6）。这份拷贝是一个刻意的决定（见 §7），也正因为如此，那些缺陷才属于**上游缺陷**而非本 SDK 的缺陷。

级联与按需模型是 SDK **新增的能力**，它们的正确性由板子上的实测确认（见 §5.4 与 §5.5）。

## 3. 对外接口

集成者能看到的一切都在 `include/vpsdk/` 中：

| 头文件 | 内容 |
|---|---|
| `vpsdk.h` | 总入口头文件，包含另外四个 |
| `vpsdk_config.h` | 配置：摄像头、模型、输出 |
| `vpsdk_pipeline.h` | 流水线：启动、停止、推帧、回调 |
| `vpsdk_types.h` | 结果：检测框、图像、统计量 |
| `vpsdk_version.h` | SDK 版本及其所用引擎的版本 |
| `vpsdk_export.h` | 导出宏 `VPSDK_API`（被其它三个头文件包含） |

用法刻意地简短。一个完整的应用就是这样：

```cpp
#include "vpsdk/vpsdk.h"

int main() {
    // 模型：id 是共享的键。
    vpsdk::ModelConfig model;
    model.id = "yolo";
    model.model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    model.labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    model.batch_size = 4;

    // 摄像头：它们监视同一个模型，因此共享该会话，
    // 它们的帧被合并进同一个批。
    vpsdk::CameraConfig camera0;
    camera0.channel = 0;
    camera0.url = "rtsp://10.5.90.121:8554/cam2";
    camera0.model_id = "yolo";

    vpsdk::CameraConfig camera1 = camera0;
    camera1.channel = 1;
    camera1.url = "rtsp://10.5.90.121:8554/cam3";

    vpsdk::PipelineConfig config;
    config.models.push_back(model);
    config.cameras.push_back(camera0);
    config.cameras.push_back(camera1);
    config.on_result = [](const vpsdk::FrameResult& result) {
        for (const auto& detection : result.detections) {
            // detection.box.x, .y, .width, .height
            // detection.class_id, .score, .label
        }
    };

    vpsdk::Pipeline pipeline(config);
    pipeline.start();
    std::this_thread::sleep_for(std::chrono::seconds(30));
    pipeline.stop();
    return 0;
}
```

## 4. 喂给流水线的三种方式

SDK 支持三类数据源，覆盖了所有现实的集成场景：

| 数据源 | 对应的类 | 用途 |
|---|---|---|
| RTSP 摄像头 | `vpsdk::CameraConfig`，`url` 非空 | 常规情况：网络上的摄像头 |
| 应用推入的图片 | `vpsdk::CameraConfig`，`url` **为空** | 来自文件、传感器或另一条流水线的帧 |
| 板子上已解码的流 | `vpsdk::CameraConfig`，url 指向本地地址 | 已由其他进程解码的摄像头 |

三者构建在同样的引擎节点之上，并且可以自由混用：四个摄像头加一个推流源可以共享同一个模型和同一个批。

## 5. 批处理——这正是本 SDK 的核心价值

引擎在这块板子上最有价值的一件事，是**把多个摄像头的帧合并成一个批**。K3 的 NPU 有八个 AI 核，且每次提交有一个很高的固定开销；四张图的批与一张图的批成本几乎相同，却能产出四份结果。

板子上的实测结果（四个 RTSP 摄像头，`yolov8n.q_b4.onnx`）：

| 指标 | 数值 |
|---|---|
| 批的填充率 | **70% – 91%** |
| 吞吐量 | **约 75 张/秒**（在 8 个 AI 核上） |
| 丢帧 | 比"每摄像头单独推理"**少 14.9 倍** |

SDK 用一个数字暴露这个能力：`ModelConfig::batch_size = 4`。合并、填充和统计都由引擎完成。

统计量通过 `vpsdk::Pipeline::stats()` 提供给集成者：推理次数、丢帧数、填充率、延迟、核心负载。

## 5.1 竞争同一块 NPU 的三个旋钮

当流水线不止一个模型、或者不止一条流水线时，NPU 的八个核就成了需要**分配**的稀缺资源。SDK 暴露三个正交的旋钮：

| 旋钮 | 作用域 | 作用 |
|---|---|---|
| `ModelConfig::max_cores` | 一个模型 | 该模型可用的核数**上限**。剩余的核分给其他模型。 |
| `ModelConfig::model_priority` | 模型之间 | 模型竞争核的**顺序**。优先级高的先取核，并在超额订阅时保住自己的核。 |
| `CameraConfig::priority` | 一个模型内部 | 摄像头在合并中的**服务顺序**。批未满时关键摄像头先被服务，且它可以绕过准入控制的队列。 |

**`max_cores` 是反直觉的那一个。** K3 的 NPU 是一组需要提供者同步的 spine，驱动**多于**模型所能喂饱的核心数的会话不会更快，反而更慢——多出来的核在空转等待。比如：5 张图的批在 8 核上耗时 57 ms（87 fps），在 2 核上耗时 33 ms（**146 fps**）。因此 `max_cores` 不是限速，而是**加速**手段。

调度器施加这些限制，应用永远不写核心掩码。

### 还有一个旋钮：检测的节流

上面三个旋钮分配的是**核**。还有一个正交的旋钮决定**送多少帧去检测**：
`ModelConfig::infer_interval_ms`。

| 取值 | 含义 |
|---|---|
| `0`（默认） | **自适应**：送多少帧由模型队列的压力决定，自动跟随 NPU，绝不让 NPU 空转。 |
| `< 0` | **不限制**：每一帧都送，队列满时丢最旧的。 |
| `> 0` | **固定周期**：一个人为的上限。 |

`ModelConfig::per_channel_infer_interval_ms` 可以给单路摄像头覆盖这个周期，
但**只在固定周期模式下生效**（自适应模式下再加一层挂钟上限就等于第二个任意天花板）。

> **不要用触发器来做节流。** 触发器（§5.2）**不阻止推理**——它只过滤**回调**。
> 想让 NPU 少干活的旋钮是 `infer_interval_ms`，不是触发器。

## 5.2 触发器：对事件而非对数据流作出反应

`on_result` 回调送达**每一个**结果，由应用判断什么才重要。触发器把这个判断搬进 SDK：应用声明自己等待什么，SDK 只送达匹配的结果。

它是一个**条件**（摄像头、类别、分数、匹配数量）加上一个**去抖**（同一次触发两次触发之间的最小间隔）。去抖是关键：一个持续成立的条件（一个人站在镜头前）会在每一帧都触发，去抖使触发器成为一个**事件**而不是一种**状态**。

## 5.3 多模型的扇出：一路流，多个模型

`CameraConfig::model_ids` 让一个摄像头同时被多个模型监视。这是 SDK 相对上游 VideoPipe 最重要的集成层简化。

**上游的做法**：应用自己用 `vp_split_node` 建图，自己保证分支的安全。样例是 `samples/1-N-N_sample.cpp`（一路输入，分成两个分支，各带自己的检测器和编码器）。

**SDK 的做法**：应用只声明"这个摄像头看哪些模型"，扇出、深拷贝、结果路由都由 SDK 完成。

两者背后是同一个引擎事实：

```
                    +-- split (deep copy) --+--> detector A --> slot A --> 结果 (model_id=A)
   source (解码一次) +
                    +-- split (deep copy) --+--> detector B --> slot B --> 结果 (model_id=B)
```

### 为什么必须有深拷贝

引擎默认的分发（`vp_meta_publisher::push_meta`）把**同一个** meta 指针推给所有订阅者：

```cpp
for (auto i = this->subscribers.begin(); i != this->subscribers.end(); i++) {
    (*i)->meta_flow(meta);   // 同一个指针！
}
```

两个检测器线程于是并发写同一个 `frame_meta->targets` 向量（`vp_batch_infer_node.cpp:1701`）。这是**数据竞争**，向量扩容时会直接崩溃。

`vp_split_node` 的 `split_with_deep_copy` 解决它：`meta->clone()` 是一次**深拷贝**——
帧结构（`targets` 列表、索引等）**和像素都复制**：

```cpp
// vp_frame_meta.cpp
this->frame      = meta.frame.clone();       // 像素：深拷贝
this->infer_frame = meta.infer_frame.clone(); // 像素：深拷贝
this->osd_frame   = meta.osd_frame.clone();   // 像素：深拷贝
this->mask        = meta.mask.clone();        // 像素：深拷贝
```

> **代价必须算清楚：内存按分支数倍增。** 每个扇出的分支都持有**自己的一份**
> 全分辨率 `cv::Mat`。一台 1080p 的画面是 8 MB，两个模型就是两份。
> 唯一**不**被复制的是 `hw_frame` / `hw_osd_frame`：它们是设备的 DMA 缓冲，
> 克隆不了，所以是**共享**的——这正是 NPU 侧不额外占内存的原因。
>
> 因此"多模型扇出会多花几倍内存"是**设计上的事实**，不是意外。
> 高分辨率 × 多模型的部署，必须先算这一笔账。

板子上的实测对比（camera 0 同时喂两个模型）：

| 扇出方式 | dropped | 稳定性 |
|---|---|---|
| 直接挂源（共享 meta） | 22 – 26 | 竞态，随时可能崩 |
| split + deep copy | **0** | 稳定 |

### 结果的路由

多个模型的结果送到**同一个** `on_result` 回调。`FrameResult::model_id` 是区分它们的依据。

这带来一个必须配套的东西：**触发器也要按模型过滤**（`TriggerConfig::model_ids`）。否则一个等待"guard 检出的人"的触发器，会同样在"detector 也检出了人"的结果上触发。

### 5.4 级联：二级模型吃一级模型的框

`ModelConfig::input_model` 非空 ⇒ 这个模型是**二级模型**。它不订阅视频流，它订阅**一级模型的检测结果**。

**上游的做法**：`vp_secondary_infer_node` 是帧路径上的**节点**——它在帧的流转中插进去，裁剪、缩放、推理、再往下游送。代价是**视频流要等它**。

**SDK 的做法**：级联是检测器的**消费者**（`vp_detection_consumer`），不是帧路径上的节点。

```
 detector ──publish──▶ slot ──▶ on_result（只有框）
    │
    └──on_detection(result, picture)──▶ cascade（自己的线程、自己的队列）
                                              │
                                              ├─ crop 每个框（在一级的工作图上）
                                              ├─ resize 到二级模型的真实输入尺寸
                                              ├─ batch 推理（batch 由模型文件钉死）
                                              └─ 把副标签写回克隆的框 → 自己的 slot
                                                          │
                                                          └──▶ on_result（框 + 副标签）
```

**为什么是消费者而不是节点**：帧路径上的节点让**视频流**等待二级推理。二级可能比一级慢（它跑的是更大的图），那么整条流水线的帧率就被二级拖住。做成消费者后，一级检测完**立刻**发布，二级在后台跑，代价从"掉帧"变成"结论晚到"。

**克隆而不是改写**：一级检测的 `vp_frame_target` 与 OSD 共享，OSD 正在读它。二级就地改写就是数据竞争。所以二级**克隆每一个框**（包括它不打算分类的那些——否则那些框会从画面里消失，运维看到的是"检测器丢目标"），把副标签写在克隆上。

**尺寸与 batch 必须用模型自己的**：NPU provider **强制**模型文件声明的输入形状与 batch。喂错尺寸，vendor runtime 在**自己的线程里**抛 `std::runtime_error`，这个异常捕获不到，进程被 `std::terminate`。SDK 因此从 `vp_model_handle::input_shape()` 读真实几何（形状在 session 创建时被缓存，因为 provider 会抹掉张量的形状元数据，之后读不回来）。

### 5.5 按需模型与核门控

`ModelConfig::on_demand` ⇒ 这个模型是**episodic（按需）**的：它不订阅视频流，只在应用要求或触发器命中时跑一次。

**上游的做法**：VideoPipe 没有这个概念。VLM 在 VideoPipe 里就是一个普通模型，吃着 NPU 常驻。

**SDK 的做法**：

```
 detector ──on_detection──▶ on_demand node（只缓存"最后一张图"，不自动跑）
                                    ▲
                                    │ request()（应用手动 / 触发器）
                                    ▼
                              借用 NPU 核（独占）
                                    │
                              推理 ──▶ on_demand_result 回调
                                    │
                              归还 NPU 核
```

**门控（`vp_core_gate`）**：借用期间，**连续跑的检测器停止向 NPU 提交**。独占性由两件事保证：

1. **优先级仲裁**（`wait_for_admission`）：借用者要拿到核，必须先通过仲裁；低优先级的借用者不会抢走高优先级持有者的核。
2. **等待在途**（`wait_idle`）：provider **不允许取消**在途的工作项，所以借用者必须等它那一侧的提交跑完，核才真的是它的。

借用是**有界**的（`borrow_timeout_ms`）：一个挂死的借用者不能永远停掉检测器——一个看不见画面的产品比一个慢的产品更糟。

**账要算清楚**：门控报告 `duty cycle`（门关掉的时间占比）。它是选参数的依据，不是装饰。

**"最后一张图"从哪来**：按需模型**不读摄像头**。检测器推理时本来就把工作图拷到了主机（`ref.infer_picture`），顺手交给按需模型缓存。触发器命中时，按需模型就用这张图——**不重新解码，不多一次拷贝**。

**空闲的按需模型不占核。** 这是每个集成者都会问的问题——"VLM 预留了 4 个核，
检测器是不是就只剩 4 个了？"**不是。**"预留"是**优先级，不是锁**：

- 调度器把 `on_demand` 的模型**排除在按权重的分配之外**，而分配的基数是
  **整块 NPU**（`total_cores = npu_cores`）。检测器的可用核数**不**被
  按需模型的预留量减少；
- 按需模型的核掩码是检测器掩码的**子集**，两者重叠：门关着的时候按需模型独占，
  门开着的时候检测器立刻拿回全部；
- 不提交任何工作的会话**一个核都不用**，它的核对其它模型是空闲的。

> `ModelConfig::reserved_cores` 不填时的**默认值是 2**：按需模型借 2 个核。
> 它是它**真正跑起来时**独占的核数，不是它常驻占着的核数——
> 空闲期间它一个核都不用（见上面第三条）。要借更多就显式填。

**板端实测**（`example_on_demand`，2026-12-08）：检测器的**容量**在按需模型
空闲时是 **10.33 次/秒**，在它借用核之后回到 **10.33 次/秒**，**比值 1.00**。
示例本身把这个测量做进流程里（"the ratio of the capacity after the
borrow"），所以这个性质是被**每次回归**检查的，而不是一句承诺。

> **统计量是几个窗口的**最大值**，这不是随意选的：**扣住核**会表现为一个
> **上限**（吞吐被永久压低，压低的是**最大值**），而真实 RTSP 流的**抖动**
> 是**噪声**（它在借用之前和之后都随机出现，**不**压低最大值）。单个窗口
> 分不清这两者，结论会变成掷硬币。

## 6. 边界：这个 SDK 不是什么

| 它**不是** | 原因 |
|---|---|
| 一个建图框架 | 应用不接触节点图。图是 SDK 的实现细节，接口是"声明摄像头、模型、OSD"。 |
| 一个二次推理（级联）的实现 | 上游的 `vp_secondary_infer_node` 保留在引擎里但**没有**被 SDK 暴露；SDK 的级联是另一种形态（§5.4）——**消费者**而不是帧路径节点。 |
| 一个 VLM 运行时 | SDK 不提供 VLM 的推理引擎。`on_demand` 模型是一个**普通的模型**，只是被调度成"只在需要时跑"。 |
| 一个消息代理 | 上游**整个** broker 家族都被移除了（§7）。结果通过回调送达，SDK 不向外推送任何东西。 |
| 一个跨平台 SDK | 它的运行平台**只有** SpacemiT K3（RISC-V 64 的 Linux）。x86 上编译不了内置的依赖。 |

### 6.1 被移除的消息代理：完整清单

上游 `VideoPipe.git` 的 `nodes/broker/` 有 **15 个头文件**，
SDK 里**一个都没有**——这是逐个文件核对过的，不是"大致删了"：

| 上游的 | 作用 | SDK 里 |
|---|---|---|
| `vp_msg_broker_node` | **基类**：把 `vp_frame_meta` 序列化成结构化数据，异步推到外部 | **无** |
| `vp_json_broker_node` / `vp_json_console_broker_node` / `vp_json_kafka_broker_node` | JSON（基础 / 控制台 / kafka） | **无** |
| `vp_xml_broker_node` / `vp_xml_file_broker_node` / `vp_xml_socket_broker_node` | XML（基础 / 文件 / socket） | **无** |
| `vp_udp_broker_node` + `vp_udp_sender` | **传输基类**：UDP socket | **无** |
| `vp_ba_socket_broker_node` / `vp_expr_socket_broker_node` / `vp_plate_socket_broker_node` | 行为 / 表达式 / 车牌的 socket 输出 | **无** |
| `vp_embeddings_broker_node` / `vp_embeddings_socket_broker_node` | 向量（人脸特征） | **无** |
| `vp_cereal_broker_node` | cereal 二进制格式 | **无** |
| `kafka_utils/KafkaProducer` + `vp_log_kafka_writer` | kafka 生产者（broker 层和日志层各一份） | **无** |
| `cereal_archive/vp_objects_cereal_archive` | cereal 的对象归档 | **无** |

> **15 这个数量本身就是论证**：每接一个下游系统就多一个类。§6.3 展开了。

核对的**事实**（不是"搜索没找到"，而是逐个文件确认）：

- `src/core/` 下 `find -ipath '*broker*'` → **0 命中**；
- `src/core/` 下 `grep -ri kafka` → **0 命中**；
- `src/core/` 下 `grep -ri cereal` → **0 命中**；
- SDK 的日志器只有 `vp_logger` 和 `vp_log_file_writer` 两个写手，
  上游的第三个 `vp_log_kafka_writer` 不在。

> **但有一件东西留下了，而且它是必需的。** 上游的
> `vp_meta_publisher` / `vp_meta_subscriber` 是**进程内**的发布订阅
> （`meta_flow()` 把帧往下游送），**不是**消息代理——
> 它不序列化、不出进程、不连任何外部系统。
> 引擎的节点图就建立在它上面，SDK 完整保留了它。
> §5.3 讲的多模型扇出的竞态，正是发生在这条**进程内**的链路上。
>
> 区别一句话说清：**引擎内部有进程内的发布订阅，SDK 对外没有消息代理。**

### 6.2 对外输出：SDK 不做，也不该做

**结论：SDK 只提供回调，不提供任何"把结果送到外面去"的能力——
不内置消息代理，不内置 socket 输出，不内置日志推送，不内置任何序列化格式。**

这不是省事，是一个**有依据的取舍**。

#### 6.2.1 四个理由

1. **输出格式是应用的决定，不是 SDK 的决定。**
   同一个检测结果，可能是给 MQTT 的 JSON、给 Kafka 的 Avro、给 SIP 的告警、
   给内部平台的 gRPC、或者只是一行日志。
   SDK 一旦内置一种格式，就是**替应用做了决定**，
   而应用想换格式时只能绕过 SDK（那就是"用 SDK 又不用 SDK"）。
   **结果的数据模型是 SDK 的责任，结果的投递方式是应用的责任。**

2. **投递方式决定阻塞语义，而 SDK 无法替应用决定它。**
   上游的 `vp_msg_broker_node` 之所以是**异步**的
   （它自带一个 `broking_th` 线程和一个带阈值的缓存队列，
   缓存超过 200 帧就**直接丢弃**），正是为了**不阻塞**帧路径。
   但"丢不丢、丢多少、缓多久"是**产品决定**：
   一个取证系统也许一秒都不能丢，一个大屏显示也许丢一半没关系。
   SDK 内置一个 broker，就必须替应用定下这个语义——
   而这个语义错了，症状是"偶发丢数据"，极难诊断。

3. **内置 broker 会把一个库的体积和依赖拖进来。**
   kafka（`librdkafka`）、cereal、序列化框架都是**传递依赖**。
   一个只需要 RTSP + NPU 的部署，不该被迫带上消息中间件的库。
   上游正是这么拖进来的：SDK 移掉 broker 层时，同时移掉了
   kafka、llm 运行时、paddle 运行时这一串传递依赖（§7）。

4. **回调已经足够，而且它更安全。** 三条回调
   （`on_result` / `on_trigger` / `on_demand_result`）覆盖了
   **任何**投递方式：应用在自己的线程里把结果转成任何格式、
   投到任何地方。SDK **不阻塞**（回调必须快速返回）、
   **不持有**应用的连接、**不认识**应用的协议。

**一条已经存在的输出通道，恰好说明边界画在哪里。**
SDK **有**一个对外输出：RTSP 推流（`publish_path`）。
但它的**载荷是视频帧，不是结构化结果**——
它是**媒体通道**，不是**消息通道**。
媒体通道必须留在 SDK 里（它需要硬件编码器、DMA、CMA），
消息通道必须留在应用里（它需要业务的协议）。
**这两者的分界线就是：谁来付硬件的钱，谁来付协议的钱。**

#### 6.2.2 "由应用自己写一个 sink"不是缺陷

一个担心是：让每个集成者都重写一遍 MQTT/kafka 的客户端代码，
是不是把工作推给了用户？实测下来不是：

- 成熟客户端（paho、cppkafka、nlohmann）在各自领域是**几十行**的事；
- 而 SDK 内置一份，就等于**维护一份**，并且强制所有用户
  （包括只想写日志的）承担它的版本、依赖和升级。

**行业的惯例也是这样分的。**

| 产品 | 做法 | 与 SDK 的关系 |
|---|---|---|
| **GStreamer** | 插件式 sink（`appsink`/`fdsink`/`rtspsink` 各自独立包） | 核心不含协议；协议在插件里 |
| **ROS 2** | 节点 + topic；序列化由**接口定义**决定，传输实现可替换 | 定义数据契约，不绑传输 |
| **NVIDIA DeepStream** | 元数据在**管线内**流转；输出由 sink 配置（文件/云） | 元数据与投递分离 |
| **Ultralytics YOLO** | 库只给 `results`；导出到 CSV/JSON/DB 由调用方 | 结果是数据，投递是调用方的事 |
| **FFmpeg** | `-f` 选**封装/传输**格式（`rtsp`/`hls`/`udp`/`file`） | 格式是配置，不是内置分支 |

共同点是：**库定义数据契约，传输是可替换的插件或调用方的选择。**
把 kafka 写进库里的，是**平台**（适合 kafka 的产品）；
把 kafka 写进**每一个**视频推理 SDK 里，只会让 99% 用不上的人多背一份依赖。

#### 6.2.3 如果以后真的要加，怎么加才不会破坏今天的边界

不要加一个 `broker` 选项——那会让 SDK 长出一个"消息层"，
而它一旦存在，就会被要求支持 kafka、MQTT、AMQP、HTTP……
（这是**范围蔓延**的标准开端）。正确的形状是一个**窄接口**：

```cpp
// 一个"结果投递器"的接口。SDK 不实现它，SDK 只调用它。
class ResultSink {
public:
    virtual ~ResultSink() = default;
    // SDK 在 DETECTION 线程上调用它，因此它必须快速返回、不得阻塞。
    virtual void on_result(const vpsdk::FrameResult&) = 0;
};
```

加了它之后：
- 应用可以自己实现一个 kafka sink、一个 MQTT sink、一个写盘 sink；
- SDK **仍然**不认识任何协议、仍然不持有任何连接；
- 缓冲、丢弃策略、批量大小全部在**应用的 sink 里**，在 SDK 之外；
- SDK 保持零新增依赖。

> 代价要说清楚：这样**每个**集成者还是自己写 sink，
> SDK 只省掉了"接一次回调"。**要不要加，取决于集成者数量**
> ——三个集成者不值得，三十个集成者就值得。**现在不做**，
> 等到第二个集成者提出同样的需求时再引入这个接口，
> 那时候接口的形状会是被需求**打磨**出来的，而不是被猜出来的。

### 6.3 上游的实证：多输出是**组合爆炸**，不是需求

上一节讲的是"该不该做"。这一节讲"**如果做了会长成什么样**"——
这不是推演，是**上游代码本身的实测统计**。

上游 `VideoPipe.git`（`nodes/broker/`）的 broker 家族有 **15 个头文件**，
它们是**三个正交轴**的组合：

| 轴 | 取值 |
|---|---|
| **序列化格式** | `msg` / `json` / `xml` / `cereal` / `embeddings` |
| **传输方式** | UDP socket / kafka / console / file |
| **载荷类型** | `NORMAL` / `FACE` / `TEXT` / `POSE` |

**这个清单本身就是论证。** 5 种格式 × 4 种传输 = 20 种组合，
实际写了 15 个类——**每一个新需求都催生一个新类**：
要发到 kafka，加一个 `vp_json_kafka_broker_node`；
要发 UDP，加一个 `vp_xml_socket_broker_node`；
要发车牌，加一个 `vp_plate_socket_broker_node`；
要发表达式，加一个 `vp_expr_socket_broker_node`……
**每加一个下游系统，SDK 就多一个类、一次编译、一次 ABI 承诺。**

而上游自己的代码给出了**正确的解法**，只是它用继承表达得笨拙：

```cpp
// vp_msg_broker_node.h：格式和传输是两个纯虚函数
virtual void format_msg(const std::shared_ptr<vp_frame_meta>& meta, std::string& msg) = 0;
virtual void broke_msg(const std::string& msg) = 0;

// vp_udp_broker_node.h：传输用【组合】持有，格式用【继承】选择
class vp_udp_broker_node : public vp_msg_broker_node {
    void broke_msg(const std::string& msg) override { m_udp_sender.send(msg); }  // ← 传输在这里被固定
};
```

**上游其实已经把"格式"和"传输"拆开了**——
`format_msg()` 是格式，`broke_msg()` 是传输。
但它把这个正确的抽象**藏在一堆类层次里**，于是每个新组合都要一个新类。

> **SDK 的做法是把这个抽象提到 API 的表面上**：
> 应用拿到的是**已经格式化的结果**（`FrameResult`），
> 要投到哪、用什么格式，是**应用自己的那几行代码**。
> 于是"5 种格式 × 4 种传输 = 20 个类"变成
> "**0 个类**，加上应用自己那几行"。

**而且上游证明了"多输出"本身并不是难题——难的是"多实现的输出"。**
上游的 `vp_split_node` 让一个节点扇出到多个下游，
所以**同时**挂 json-console + xml-file + kafka 是支持的
（`samples/message_broker_sample.cpp`）。
**多输出是管线拓扑的问题，SDK 已经解决了**（§5.3 的多模型扇出、
`publish_paths` 的多路推流）。

**所以答案是：**

| 问题 | 答案 |
|---|---|
| **能多个输出吗？** | **能**，而且 SDK 已经支持：多个 sink + `publish_paths` 多路 RTSP + 扇出到多个模型 |
| **该在 SDK 里内置多个输出吗？** | **不该**。因为内置的不是"多个输出"，是"**多个实现的输出**"——那是 15 个类的组合爆炸（上游的实证） |
| **该选哪一个？** | **一个都不选**。SDK 提供**一个**接口（三条回调），实现由应用给，可以有**任意多个** |

**一句话**：**要"多个输出"就去写多个 sink；不要在 SDK 里挑一个。**
挑一个 = 选了上游那 15 个类里的一个，然后开始第 16 个。

### 6.4 多输出不是免费的：一次实测证明了队列是**前提**

上一节说"多个输出是拓扑问题，SDK 已经回答了"。这一节补上另一半：
**多个输出的代价不在拓扑，在投递。**

上游那个 broker 节点（`vp_msg_broker_node`）的**真正价值**不是"能发消息"，
而是**它不是同步的**：它有自己的线程和一个带阈值的丢弃队列。
那正是"不拖慢检测"的实现方式——而它**不在** SDK 里（SDK 不带任何 broker）。

**这个代价是可以测量的。** `examples/example_sinks.cpp` 用同一份代码、
同一个 200 ms 的模拟网络延迟，两种模式：

| 模式 | results/s | 检测框 | 丢失 |
|---|---|---|---|
| **经过有界队列**（正确） | **10**（满速） | 464 | 53 条被队列丢弃 |
| **直接在回调里发**（错误） | **5**（**腰斩**） | 229 | 0 |

**直接发送把检测吞吐砍掉一半。** 机理很简单：
`on_result` 跑在**检测线程**上（§6.2），
一次 200 ms 的网络往返 = 200 ms 的检测停顿。

所以结论要分成两句，缺一不可：

| | |
|---|---|
| **多个输出不是 SDK 该内置的** | 因为那是 15 个类的组合爆炸 |
| **多个输出的正确实现是有界队列 + 独立线程** | 而**这个也不是 SDK 该内置的**——丢弃策略是**产品决定**（取证一秒都不能丢，大屏丢一半没关系） |

> **SDK 的边界在两处**：**给结果**（它给）；
> **给传输**（它不给，因为传输的实现会变成第 16 个 broker 类）。
> 而"投递"这件事的成本（延迟、丢弃）是**应用自己承担的责任**——
> 上游用继承笨拙地表达了它，SDK 用**文档 + 一个示例**表达它。

## 7. 为什么拷贝引擎而不是链接它


引擎被拷贝进 `src/core` 有三个原因：

1. **接口面。** 集成者不需要消息代理层、VLM、人脸图库、二次推理、占位节点，也不需要多模型融合。移除它们同时移除了它们的传递依赖（kafka、llm 运行时、paddle 运行时）及其接口面。

   > **关于二次推理（级联）。** 上游的 `vp_secondary_infer_node` 在第一个模型的检测框裁剪出的小图上跑第二个模型。SDK 保留了引擎的 `vp_split_node`（扇出必需），但没有保留 secondary infer：级联需要把图片裁剪暴露给应用，而 SDK 的目标是**集成 API** 而不是**建图 API**。SDK 里的替代方案是触发器（见 5.3 节）。
2. **稳定性。** 第三方集成不应因引擎重构而破裂。一份核心冻结的拷贝给集成者一个稳定的 ABI，而引擎可以继续演进。
3. **可诊断性。** 拷贝与原始实现的比较是精确的：对两棵目录树执行 `diff -r`，它精确地列出**每一个内容被改过的文件**（当前是 61 个：33 个 `.cpp` 和 28 个 `.h`）。正是这个可枚举的差异集，让在板子上发现的那些缺陷可以被证明是上游缺陷而非回归——**对被修改的那些文件**，缺陷的修复只出现在差异集里，上游没有。

> **`diff -r` 的边界。** 差异集里**只有**"上游有、SDK 改了"的文件。
> SDK 另外有 **11 个上游没有的新文件**——级联（`vp_cascade_infer_node`）、
> 按需（`vp_on_demand_infer_node`）、软件源与软件解码器、upload 节点、
> 检测器消费者基类——它们是**新增能力**，天然不在 `diff -r` 的输出里。
> 所以"缺陷的修复只出现在差异集里"这条推理，**只对被修改的 61 个文件成立**；
> 新增文件里的缺陷属于 SDK 自己，不属于上游。

## 8. 构建

SDK 在**板子上**构建，使用 spacemit 的内置 SDK。规则如下：

* **平台只有一个**：riscv64 的 Linux（SpacemiT K3）。CMake 在**配置阶段**
  就检查 `CMAKE_SYSTEM_PROCESSOR`，不是 riscv64 就**中止**并说明该怎么做。
  三个内置二进制（ONNX Runtime、NPU 提供者、媒体 SDK）**都是 riscv64 的**，
  别的架构上链接不了；而把它们关掉又会让产物**既不能解码也不能推理**——
  那是一个"构建成功"的空壳，比构建失败更危险。
  唯一的例外是**静态分析**：riscv64 的工具链没有 sanitizer 运行时，
  所以 `-DVPSDK_ALLOW_NON_RISCV64=ON` 显式开启一个**只编译纯逻辑**的
  x86 构建（它强制关掉媒体 SDK 和 ONNX Runtime），产物**永远不是产品**；
* ONNX Runtime、NPU 提供者、媒体 SDK 和 NPU 内存管理器都来自 `vendor/`，**绝不**来自系统；
* 二进制文件的 `RUNPATH` 包含 `vendor/` 下的目录，且内置目录排在**最前**；
* NPU 提供者通过 `dlopen` 以**绝对路径**加载（`VP_SPACEMIT_EP_LIBRARY_PATH`），使加载器无法挑到另一个版本；
* 当内置的 ONNX Runtime 在 RISC-V 目标上无法链接时，构建**中止**并报致命错误，而不是回退到系统的那个。

> **一个例外，必须知道：NPU 提供者缺失时构建不会中止。**
> 如果 spacemit 提供者的头文件或库不齐，CMake 只打印一条 **WARNING**
> （"the models will run on the cpu provider"）然后**继续构建**。
> 后果是：漏拷 `libspacemit_ep.so` 的部署会得到一个**构建成功、但跑在 CPU 上**
> 的产物——NPU 吞吐掉一个数量级，而**没有任何报错**。
> 部署后第一件事是确认实际走的是 NPU：
> `grep -i spacemit /proc/<pid>/maps`，或者看日志里有没有
> "the provider of the npu" 被加载的那一行。

环境由 `scripts/vpsdk_env.sh` 准备，它把内置目录放在 `LD_LIBRARY_PATH` 最前，并把媒体 SDK 的插件安装到 `$HOME/.mpp/plugins`。它对库本身**已不再是必需的**（`RUNPATH` 就够了）；对插件而言仍然有用。

### 8.1 SDK 的输出

产品构建出来的东西很小：**一个共享库**、**7 个公共头文件**、**4 个 CMake 包文件**。
引擎（`video_pipe` 的全部拷贝）在 `libvpsdk.so` **内部**，不单独安装；
示例和测试**不安装**；`vendor/` 里的库由 `RUNPATH` 在**运行时**找到，
不随包拷贝。

**应用从 SDK 得到的东西只有三条回调通道**：

| 通道 | 何时 |
|---|---|
| `on_result` | 每一个检测结果 |
| `on_trigger` | 触发器命中且过了去抖 |
| `on_demand_result` | 一次按需运行结束 |

加上两条**拉取**通道（`camera_statuses()`、`stats()`/`report()`）
和一条**数据**通道（`push_frame()`）。
**SDK 不向外推送任何东西**：没有消息代理，没有 socket 输出，没有日志推送。

> 详细的清单和运行时的库来源见 `docs/INTEGRATION.md` §2.5。
> 那一节的每一行都用 `/proc/<pid>/maps` 在板子上核对过——
> 包括那个最容易出错的地方：进程加载的是**内置的**
> `libspine_tcm.so.3.0.0`，不是系统的 `3.0.1`。

## 9. 实测结果

板端的实测数据**不在这里**：

- **部署约束**（十二路的批与 CMA、十二路推流的 CMA、六路损坏的 H.264）→
  `docs/INTEGRATION.md` §6.3，那是部署者真正要读的地方；
- **缺陷的根因与修复** → `CHANGELOG.md` 的各版本；
- **本次发布的验证结论** → `docs/RELEASE_READINESS.md` §1.8。

## 10. 目录结构

```
video_pipe_sdk/
├── CMakeLists.txt          构建、内置依赖、RUNPATH
├── include/vpsdk/          公开头文件（7 个，合计 3503 行）
├── src/
│   ├── sdk/                SDK 本体（3 个文件，4920 行）
│   └── core/               video_pipe 引擎的副本
├── examples/               十二个示例（三种喂入方式 + 五个特性 + 原始流 + 物体 id）
├── scripts/
│   ├── vpsdk_env.sh        板子上的环境脚本
│   ├── run_examples_regression.sh  示例的回归测试
│   └── mkbatch.py          生成指定批大小的模型（见 INTEGRATION §6.3）
├── models/                 清单 + 文本资产 + 分类器（权重由脚本下载）
│   ├── README.md / models.json   清单：分组、来源 URL、大小、md5
│   └── model_zoo/          与 SpacemiT model zoo 同构的目录
│       ├── vision/yolov8/  yolov8n.q.onnx、coco.names（YOLOv8n 的 80 个类）
│       ├── vision/resnet/  classifier_ppresnet50.onnx（98 MB，无公开 URL）、
│       │                   imagenet_classes.txt（1000 个标签）
│       ├── embed/          cn_clip_*.onnx、vocab.txt（21128 个词）
│       └── vlm/fastvlm/    fastvlm_vision.f16.onnx、fastvlm-text-0.5B-Q4_1.gguf
├── tests/                  单元测试与 API 契约测试
└── vendor/                 spacemit 的 SDK（ort、mpp、tcm）+ googletest
```

> **`models/model_zoo/` 与归档同构。** 路径与
> <https://archive.spacemit.com/spacemit-ai/model_zoo/> 一一对应（检测器
> 在 `vision/yolov8/`、分类器在 `vision/resnet/`、CLIP 在 `embed/`、VLM 在
> `vlm/`），标签文件也放在它所属的模型旁边。

> **权重不随树带来，文本资产和分类器随树带来。** 标签和 CLIP 词表只有
> 几 KB，却是示例启动的前提（词表在 model zoo 里根本没有单独发布）；
> 分类器没有可验证的公开 URL。其余的权重（约 1.8 GB）用
> `./scripts/fetch_models.sh --all` 从 SpacemiT model zoo 下载，并按清单
> 校验大小与 md5。

**关于 vendor 里的 googletest**：测试框架是**内置**在树里的（裁剪到只剩
gtest，去掉了 gmock 和示例），**不是**用脚本去下载的。理由：板子上的
runner 没有网络，而且构建必须能**离线**工作 —— 一个需要连 github 的
构建，会在 github 连不上那天就坏掉。框架的版本是钉死的（v1.15.2），
它的 BSD-3 许可声明保留在 `vendor/googletest/LICENSE`。
