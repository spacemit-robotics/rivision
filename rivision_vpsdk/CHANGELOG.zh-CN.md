# VideoPipe SDK 变更日志

格式遵循 "Keep a Changelog"，版本号遵循
[语义化版本](https://semver.org/)。

SDK 的**兼容性承诺**：

- **源码**兼容性在大版本内受保证：公共 API 不丢失符号、不改变方法的签名、
  不改变配置字段的含义。
- **二进制**兼容性在大版本内受保证：命名空间 `vpsdk` 的符号在标签
  `VPSDK_1.0` 下导出（见 `cmake/vpsdk.map`），库的 ABI 就是该标签的 ABI。
- 所有**新增**的东西都是可加的：配置结构的新增字段都有一个保持既有应用
  行为的默认值，新增的方法不改变既有方法的行为。

## [未发布]

### 发布归档不含开发者上下文

`.gitattributes` 把 `AGENTS.md` 和 `.github/` 标记为
`export-ignore`：它们保留在仓库里，而 `git archive`（发布源码包的来源）
会跳过它们。客户拿到的是构建所需的内容（`cmake/`、`src/`、`include/`、
`models/`、`scripts/`、`vendor/`），而不是贡献者笔记或上游 CI 的
工作流（后者本就依赖板子的自托管 runner）。

### 文本资产和分类器进入仓库，FastVLM 有了下载源，模型目录与 zoo 同构

“一条命令跑起来”原本仍要下载那些根本不值得下载的文件。现在 `models/`
下随树带三个小文件：

- `embed/vocab.txt`（108 KB，21128 个词）：CLIP 分词器没有它就无法启动，
  而 model zoo **没有**单独发布它（只有两个塔），所以 `--group clip`
  原本会下载 720 MB 却留下一个跑不起来的 embedding 示例；
- `vision/resnet/imagenet_classes.txt`（10 KB）：分类器的 1000 个标签；
- `vision/yolov8/coco.names`（4 KB）本来就在树里。

`vision/resnet/classifier_ppresnet50.onnx`（98 MB）也保留在树里：它是唯一
没有可验证公开 URL 的权重（zoo 的 `resnet50.q.onnx` 是另一个模型——torch
导出、输入名不同、只有一个输出，而这个是 PaddlePaddle 导出、有两个输出）。
需要保持仓库轻量的场景可以删掉它，示例会提示缺少哪个文件。

**目录与 zoo 同构。** `models/model_zoo/` 对应
<https://archive.spacemit.com/spacemit-ai/model_zoo/>：`vision/yolov8/`、
`vision/resnet/`、`embed/`、`vlm/fastvlm/`。原来的 `zoo/` 变成
`model_zoo/vision/resnet/`，`clip/` 变成 `model_zoo/embed/`，`vlm/` 变成
`model_zoo/vlm/`，`coco.names` 移到它作为类名表所属的检测器旁边。清单用
`belongs_to` 记录标签文件属于哪个模型。示例默认值、文档和脚本同步更新。

FastVLM 现在可以下载：`vlm/fastvlm-mm-0.5b-q4_1.tar.gz`（766 MB，
md5 `19e745d9...`）只下载一次，解包到 `models/model_zoo/vlm/fastvlm/`
（`fastvlm_vision.f16.onnx`、`fastvlm-text-0.5B-Q4_1.gguf` 和
`config.json`）。`models.json`（版本 3）新增了 `archives` 段和
`location: repository` 标记，`scripts/fetch_models.sh` 负责解包归档、
逐个成员按清单校验，并把“仓库里本就该存在的文件缺失”报告为错误，
而不是部署缺口。

### 示例只保留产品示例，模型进入第三方说明

板端检查程序已从树中移除：`examples/` 现在只有 15 个 `example_*` 示例。
`check_*`、`verify_p*`、`probe_*`、`diag_*` 会用到引擎的内部类、依赖板上的
模型，而且从来就不安装：产品包不应该把它们当成 API 展示。
能脱离硬件断言的属性（配置校验、生命周期、embedding 辅助函数）
已由 `tests/api` 与 `tests/unit` 覆盖，并在发布时随测试套件一起运行。

`THIRD_PARTY_NOTICES.md` 现在把**模型**作为部署的一部分记录下来：
它们既不在库里，也不在安装树里；它们来自 SpacemiT 的模型仓
（<https://archive.spacemit.com/spacemit-ai/model_zoo/>），
每个模型仍受其上游训练的许可证约束。

### embedding 模块进入文档

SDK 的公开表面现在是 **7 个头文件**：`vpsdk_embedding.h` 加入了另外六个
（`vpsdk.h` 会包含它）。它是一个独立模块，服务于检索服务的两种 embedding
输入，而 `Pipeline` 的任何部分都不依赖它。本次补齐它的文档：
`docs/API.md` / `docs/API.zh-CN.md` 增加类型（`EmbeddingSource`、
`EmbeddingProvenance`、`EmbeddingRecord`）、`TextEmbedder` 以及三个自由函数
（`to_embedding_record`、`cosine_similarity`、`best_chunk_match`）的参考。

`THIRD_PARTY_NOTICES.md`（新增）记录了每个内置组件的来源与许可证，
包括两家厂商**尚未提供**许可证文本的组件（`spacemit-mpp`、`spine-tcm`）：
它如实标注为缺失，而不是替它们假设一个许可证。

### 平台现在只有 riscv64，并且构建强制执行

SDK 只有**一个**平台：**riscv64 的 Linux**（SpacemiT K3）。三个内置二进制
——ONNX Runtime、NPU 提供者、媒体 SDK ——**都是 riscv64 的**，而产品需要
它们全部。

在此之前，x86_64 上的构建是**可能的**（`-DVPSDK_WITH_MPP=OFF
-DVPSDK_WITH_ONNXRUNTIME=OFF`），而那是一个陷阱：它产出的是一个
**既不能解码码流、也不能跑模型**的库，可零告警门禁照样通过，纯逻辑测试
照样通过。一个"成功"却什么都不是的构建，比一个失败的构建更危险。

`CMakeLists.txt` 现在在**配置阶段**检查 `CMAKE_SYSTEM_PROCESSOR`，
不是 riscv64 就**中止**，并给出明确的信息：

```
the target of the sdk is riscv64 (the board of spacemit), and this build
targets x86_64.
```

**唯一的例外是静态分析。** riscv64 的工具链没有 sanitizer 运行时，
而 sanitizer 会占走板子的 DMA 内存。`-DVPSDK_ALLOW_NON_RISCV64=ON`
是为此保留的**显式开关**：它强制关掉媒体 SDK 和 ONNX Runtime，
所以它的产物**不可能被误认为产品**。默认关闭。

文档随之统一：`docs/INTEGRATION.md` §2.3 现在是**板端**构建，
x86 构建不再被当作部署步骤呈现。

### SDK 的输出现在有文档了

`docs/INTEGRATION.md` §2.5（新增）与 `docs/ARCHITECTURE.md` §8.1（新增）
回答了一个此前无处回答的问题：**SDK 到底给我什么？**

- **产物**：一个共享库（`libvpsdk.so.1.0.4`）、6 个公共头文件、4 个 CMake
  包文件——**1.9 MB**，11 个文件。引擎在 `.so` **内部**，不单独安装；
  示例、测试和内置库**都不安装**。
- **运行时的库**，以及每一个的来源。那张表的每一行都在板子上用
  `/proc/<pid>/maps` 核对过——包括最要紧的那一处：进程加载的是**内置的**
  `libspine_tcm.so.3.0.0`，不是系统的 `3.0.1`。
- **三条回调通道**（`on_result`、`on_trigger`、`on_demand_result`）、
  两条**拉取**通道（`camera_statuses()`、`stats()`/`report()`）
  和一条**数据**通道（`push_frame()`）。
- 以及一条值得明说的否定：**SDK 不向外推送任何东西**。没有消息代理，
  没有 socket 输出，没有日志推送。结果只留在你的进程里、你给的回调里。

### 对外输出的边界现在被写成一项决定

`docs/ARCHITECTURE.md` §6.2（新增）连同理由一起写明：SDK **不**、
也**不应该**提供任何"把结果送到外面去"的能力——
不内置消息代理，不内置 socket 输出，不内置日志推送，不内置任何序列化格式。

理由简述：

- **格式**是应用的决定（MQTT-JSON？Kafka-Avro？SIP 告警？一行日志？），
  而内置在 SDK 里的格式是**替应用**做的决定；
- **投递语义**（能不能丢？丢多少？能缓冲多久？）是**产品**决定，
  上游那个 broker 节点不得不把它写死（自带线程、自带队列、
  自带 200 帧的丢弃阈值）；
- 内置 broker 会把它的传递依赖拖进**每一个**只需要 RTSP 和 NPU 的部署
  ——这正是上游拖进来的东西：kafka、llm 运行时、paddle 运行时。

行业也是这么分的：**GStreamer** 把协议放在插件里，**ROS 2** 把数据契约
和传输分开，**DeepStream** 把元数据留在管线里、由 sink 决定输出，
**Ultralytics** 把 `results` 交给你、导出是你的事，
**FFmpeg** 把容器/传输做成**配置**（`-f`）而不是内置分支。

SDK **确实有**的那一个输出是 RTSP 推流——而它的载荷是**视频帧**，
不是结构化结果。媒体通道留在 SDK 里（它需要硬件编码器和 DMA），
消息通道留在应用里（它需要业务的协议）。

§6.2 同时记下了未来若要扩展**应该**是什么形状：一个**窄的**
`ResultSink` 接口（由应用实现，SDK 只调用），**不增加** SDK 的任何依赖；
以及引入它的**条件**：等到**第二个**集成者提出同样的需求时再引入——
提前发明的接口是猜出来的，需求出现两次时发明的接口才是**被需求打磨**出来的。

### `example_sinks`：多个输出，以及证明队列必要性的那次实测

新增示例 `examples/example_sinks.cpp`，面向"结果要同时送到多个系统"这个场景。

它既给出正确的形状，也给出错误的形状，并且**在板端实测**了两者的差别：

| 模式 | results/s | 检测框 | 丢失 |
|---|---|---|---|
| **经过有界队列** | **10**（满速） | 464 | 队列丢弃 53 条 |
| **inline**（网络在检测线程上） | **5**（**腰斩**） | 229 | 0 |

inline 模式把检测吞吐**砍掉了一半**：`on_result` 跑在检测线程上，
一次 200 ms 的网络往返就是 200 ms 的检测停顿。
所以**有界队列不是优化，是网络输出的前提**。

这个示例**零依赖**（SDK 没有 json 库、没有 kafka 客户端、没有 cereal）：
json 由一个小助手手写（字符串转义是正确的），
"kafka" sink 是一个代替 topic 的文件——
把 `KafkaSink::publish()` 的函数体换成真正的 producer，别的一行都不用改。

### 对照源码审核过的输出通道

"SDK 能不能同时给出 JSON + Kafka + Text"这个问题，是**读代码**回答的，
不是读文档回答的。查出并修正了**三个文档缺陷**：

1. **`models["yolo"].on_result` 根本编译不过。**
   `PipelineConfig::models` 是 `std::vector<ModelConfig>`，不是 map；
   而且 `on_result` 挂在 `PipelineConfig` 上，**不在** `ModelConfig` 上。
   `INTEGRATION.md` 有两处写成了错的形状。
2. **`ModelConfig::on_demand_result` 根本不存在。**
   那个回调叫 `PipelineConfig::on_demand_result`。
   **三条回调全都挂在流水线上**，而且一条流水线只有**一条**结果回调——
   不是每个模型一条。多模型靠结果里的 `model_id` 区分。
3. **线程契约是错的。**
   头文件和三个文档都写着"两个不同模型的回调来自两个不同的线程"。
   代码说的不是这样：`Pipeline::start()` 只创建**一个** watcher 线程
   （`vpsdk_pipeline.cpp:2670`），它遍历**所有**模型的 slot，
   所以所有结果——以及在它之前求值的触发器——都在**那一个线程**上到达。
   **唯一**在另一个线程上的回调是 `on_demand_result`，
   它跑在按需模型自己的 worker 上（`vp_on_demand_infer_node.cpp:237`）。

修正后的契约现在写在 `vpsdk_types.h`、`API.md`、`API.zh-CN.md`、
`INTEGRATION.md` 四处。

### 用上游代码本身校验的输出边界

`docs/ARCHITECTURE.md` §6.3（新增）回答了"选一个输出还是多个输出"这个问题——
依据是**上游代码的实证**，不是观点。

`VideoPipe.git` 的 `nodes/broker/` 有 **15** 个 broker 头文件，
它们是**三个正交轴**的产物：

- **序列化**：`msg` / `json` / `xml` / `cereal` / `embeddings`
- **传输**：UDP socket / kafka / console / file
- **载荷**：`NORMAL` / `FACE` / `TEXT` / `POSE`

5 × 4 = 20 种组合，实际写了 15 个类。**每接一个下游系统就多一个类**：
kafka -> `vp_json_kafka_broker_node`，UDP -> `vp_xml_socket_broker_node`，
车牌 -> `vp_plate_socket_broker_node`，表达式 -> `vp_expr_socket_broker_node`……

而上游**本来就有正确的抽象**，只是表达得笨拙：

```cpp
// 格式和传输是两个独立的虚函数
virtual void format_msg(const std::shared_ptr<vp_frame_meta>& meta, std::string& msg) = 0;
virtual void broke_msg(const std::string& msg) = 0;
```

SDK 把这个抽象提到了 **API 的表面**：应用拿到的是**已经格式化的结果**，
投到哪里、用什么格式，是**应用自己的那几行代码**。
于是 **15 个类 → 0 个类**（加上应用自己那几行）。

上游还证明了另一件事：**多输出本身不是难题**。
`vp_split_node` 让一个节点扇出到多个下游，
所以 json-console + xml-file + kafka 可以同时挂上。
**多输出是管线拓扑的问题，SDK 已经回答了**（§5.3 的多模型扇出、
`publish_paths` 的多路 RTSP）。

**所以：多个输出是可能的、也是支持的；不该发生的是 SDK 去"实现"它们。**
在 SDK 里挑一个 = 挑了上游那 15 个里的一个，然后开始第 16 个。

### 消息代理：完整清单

`docs/ARCHITECTURE.md` §6.1（新增）现在点名了上游 `video_pipe` 被 SDK
移除的**每一个** broker——7 个节点和 2 个基础设施
（`vp_msg_broker_node`、`vp_json_broker_node`、`vp_xml_broker_node`、
`vp_xml_socket_broker_node`、`vp_udp_broker_node` + `vp_udp_sender`、
`vp_embeddings_broker_node`、`vp_cereal_broker_node`、
`kafka_utils/KafkaProducer` + `vp_log_kafka_writer`，以及 cereal 的对象归档）。

这个移除是**逐个文件核对**过的，不是"grep 没搜到"：
`find src/core -ipath '*broker*'` → 0，`grep -ri kafka src/core` → 0，
`grep -ri cereal src/core` → 0；SDK 的日志器只有两个写手
（`vp_logger`、`vp_log_file_writer`），而不是上游的三个。

**有一样东西留下了，而且这个区别很重要**：上游的
`vp_meta_publisher` / `vp_meta_subscriber` 是**进程内**的发布订阅
（它们沿着节点图往下送帧）——它们**不是**消息代理：
不序列化、不出进程、不连任何外部系统。引擎的节点图就建立在它们上面。
一句话：**引擎内部有进程内的发布订阅，SDK 对外没有消息代理。**

### 删除

- `docs/面向多视频流多模型的性能最优的自适应算力调度管理系统.pptx` ——
  与规格书的对比是**关于一份文档的文档**；真正存活下来的需求在代码和
  `docs/` 里。

## [1.0.4] - 2026-12-07

SDK 的版本号重新跟上发布，而且**再也不会漂移**。

### 板端实测（2026-12-08）

整个发布在**真实板子**上重新验证（板子 `10.5.90.70`，SpacemiT K3，8 个
AI 核，CMA 512 MiB，ONNX Runtime 2.0.2 + spacemit EP 2.0.2，16 路 RTSP
摄像头在 `10.5.90.121:8554`）：

| 项目 | 结果 |
|---|---|
| 板端编译（`-Wall -Wextra`） | **0 warning, 0 error** |
| 板端单元测试（OpenCV **5.0.0**） | **9/9 通过** |
| 板端端到端回归（12 个示例） | **12/12 通过** |
| 第三方真实消费（`find_package` + 链接 + 运行） | **通过**，840 个检测带 id |
| 十二路（`cam7`…`cam18`，批 4） | 填充率 **99.8%**，**1** 个会话，CMA 稳态（446 MiB → 453 MiB） |
| **F-38**（误标的传输头） | **A/B 证明**：旧部署**解码 0 帧**（84 次重连），修好的**解码 263 帧**（1567 个检测），同一个故障服务器 |
| **F-34**（NPU 的内存管理器） | 运行中的进程加载的是**内置的** `libspine_tcm.so.3.0.0`，不是系统的 `3.0.1` |
| **F-32/F-33**（NPU 的拆除） | 3 轮拆除，exit 0，**无崩溃** |
| 安装包 | **1.6 MB**：头文件、库、cmake 辅助文件。**0** 个测试文件、**0** 个 google test 文件、**0** 个可执行文件 |
| 跟踪（`example_track_id`） | id **稳定**（97.8 % 的检测保持住自己的 id），同一摄像头的三路流**共享**它们（345 个共享 id） |
| **空闲的**按需模型**不占** NPU 核 | 检测器**容量** **10.33/s → 10.33/s**，**比值 1.00** |

**产品的平台是板子**（OpenCV **5.0.0**）；x86_64 主机（OpenCV 4.6.0）是 CI
快轨的**辅助**平台。**板端的 9/9 才是发布依据。**

### 修复

#### 张量的测试是一个与版本有关的陷阱

`test_blob_builder` 用 `Mat::size()` 读四维张量的形状。这个调用**不可移植**：

- OpenCV 4.x 里 `Mat::size()` 是 `MatSize`，它的 `operator()` 用
  **`CV_DbgAssert`** 断言 `dims() <= 2`——而 `CV_DbgAssert` 在**非 Debug
  构建里是空操作**，于是 x86_64 的 Release 构建读到的是一个**无意义的值**，
  测试**靠运气**通过；
- OpenCV 5.0（板子）里 `Mat::size()` 是 `MatShape`，它的 `operator()` 用
  **`CV_Assert`** 断言 `dims <= 2`——而 `CV_Assert` **永远生效**，于是抛异常。

同一行代码因此在一个平台上**静默地读错**、在另一个平台上**直接抛**。测试
现在比较它**真正想比较的**形状（OpenCV 5 用 `Mat::shape().vec()`，
OpenCV 4 用 `size[N]`），**板端 11/11、主机 11/11**。

**产品代码从未受影响**：它用 `size[N]` 下标读形状，两个版本都正确（已核查）。

#### 按需模型的示例没有证明"核被归还"

每个集成者对 episodic 模型都会问："VLM 预留了 4 个核，检测器是不是就只剩
4 个了？"答案是**不是**——预留是**优先级，不是锁**——但 SDK **没有任何东西
测量**它：`example_on_demand` 打印了门控的占空比就结束了。

示例现在**测量**它：检测器的**容量**在按需模型空闲时测一次，借用结束之后
再测一次。

统计量取几个窗口的**最大值**，这不是随意选的：**扣住核**会表现为一个
**上限**（吞吐被永久压低，压低的是**最大值**），而真实 RTSP 流的**抖动**
是**噪声**（它在借用之前和之后都随机出现，**不**压低最大值）。单个窗口
分不清这两者，结论会变成掷硬币。

板端实测（2026-12-08）：**10.33/s → 10.33/s**，比值 **1.00**。

#### 跟踪的示例在 stop 之后才读遥测

`example_track_id` 在 `Pipeline::stop()` **之后**读跟踪的遥测。而 stop
**会释放检测器**，跟踪的计数器就在它们里面：于是遥测**永远是 0**，看起来
像"跟踪什么也没做"。

它还用 `status.detections` 当分母，而那个数字统计的是**每一个被发布的
检测**——同一摄像头的多个流发布的是**同一张图**，于是三路流的检测被数了
三次，而跟踪器只见过一次。比值是 **3.69**（> 1，因此毫无意义）。

示例现在在 stop **之前**读遥测，稳定性的分母是**进入**跟踪器的检测数
（`matched + created`）。板端实测：**97.8 %** 的检测保持住自己的 id。

### 删除

#### `examples/diag_npu_teardown.cpp` 和 `examples/probe_element_type.cpp`

两个**针对 vendor 的诊断程序**，不是示例，而且回答的是集成者根本没有的
问题。

`diag_npu_teardown` 复现的是 **vendor 运行时**在拆掉 NPU session 时的崩溃。
那是一个真实缺陷，它**已经被修复**（F-32/F-33），而程序被留在了原地：它不在
任何回归里，也没有任何文档引用它。一个已修复缺陷的复现程序是个陷阱：它看起来
像一个测试，却因为与被测代码无关的原因而失败。

`probe_element_type` 只回答一个问题：*vendor 的提供者实现了 `GetElementType`
吗？* 这是关于 **vendor 库版本**的问题，而每个版本的
`libspacemit_ep.so` 的答案都不同。SDK 没有把它暴露成一个选择：io binding
是自动启用的，部署需要走经典路径时用环境变量 `VP_NO_IO_BINDING` 关掉它。
集成者拿到的是一个开关，不是一个探针。

#### 拷贝进来的引擎里的死代码

引擎的目录树被拷贝进 `src/core`，然后按功能裁掉了集成者用不到的节点
（消息代理、VLM、人脸图库、二次推理、占位节点）。裁剪是**按功能**做的，
于是**剩下的功能用不到的文件被留在了原地**：它们每次构建都被编译，
却从来不会被实例化。

本次审核的做法是解析 core 里每一个类的引用图：一个文件是死的，当且仅当
**除了它自己以外没有任何地方提到它**。它找出了两座孤岛，两座都被删除：

- yolov8 检测器的链（`vp_yolov8_detector_node` 及其两个派生类
  `vp_async_yolov8_detector_node` 和 `vp_throttled_yolov8_detector_node`），
  以及只有它用到的两个基类（`vp_primary_infer_node` 和 `vp_infer_node`）。
  SDK 的检测走的是 `vp_batch_infer_node`，它派生自 `vp_node`，并自带一套
  阶段计时。这条链是 `vp_infer_node` 的最后一个消费者，而
  `vp_infer_node` 的析构函数里带着一处模型注册表的修复，只有这条链受益。
- CPU 端的 osd（`vp_osd_node`）以及只有它用到的三个助手
  （`vp_mask_contour`、`vp_sub_target_gallery` 和 `vp_osd_gallery`）。
  SDK 的绘制走的是 `vp_hw_osd_device_node`，它派生自 `vp_target_osd_node`，
  并完整覆盖了绘制。
- 引擎的目的节点（`vp_app_des_node`）：SDK 通过检测槽和配置里的
  `on_result` 回调交付结果，从不使用那个节点。

**公共 ABI 不受影响**：`vpsdk` 命名空间的 72 个导出符号在删除前后
**完全一致**（被删除的类都是内部的，库的可见性是 hidden）。

#### 树里的临时产物

构建树、运行时日志以及被取代的模型都从工作副本里清除了。
树从 777 MB 降到 168 MB。

#### `docs/PPTX_COMPARISON.md`

与规格书（pptx）的逐条对照，是一份**关于项目**的文档，而不是关于 SDK
的文档。它回答的是"实现与给定的要求差多少"，而这个问题只在**项目验收
时问一次**。

对集成者来说它是噪音：一张与他的问题无关的差距表，夹在真正与他有关的
文档中间。它承载的**确实属于集成者**的两个事实——十二路与 CMA 约束——
在 `docs/INTEGRATION.md` §6.3 里。

**pptx 本身保留**在 `docs/`：它是 SDK 被构建出来的那个需求，也是有人问
"交付了吗"时的依据。

#### 板端实测、CI 的历史、以及缺陷的叙事

`docs/ARCHITECTURE.md` 承载了三段不属于**架构**文档的长内容：

- **逐个缺陷的叙事**（十一个缺陷 `F-31`…`F-38` 与级联/按需的三个）：每一个
  的根因都**逐行**写在**源码注释**里，而修复的历史是**变更记录**该干的事。
  有**部署后果**的两个缺陷（NPU 的内存管理器、误标的传输头）以表格保留，
  并写明集成者要检查什么。
- **CI 的设计**：推理过程在 `.github/workflows/ci.yml` 的注释里，而它的历史
  在这份变更记录里。
- **板端的实测结果**：它们是**测量值**，会过期。其中**属于部署约束**的
  （十二路的批、十二路与十二路推流的 CMA、六路损坏的 H.264）移到了
  `docs/INTEGRATION.md` §6.3，也就是集成者真正会读的地方；其余在
  `docs/RELEASE_READINESS.md` §1.8 和这份变更记录里。

`docs/ARCHITECTURE.md` 从 **798** 行变成 **318** 行，现在只承载**架构**与
**设计决策**。

### 新增

#### `examples/example_track_id.cpp`

物体的 id **很重要**，却**看不见**。

`Detection::track_id` 存在，`ModelConfig::enable_tracking` 存在，跟踪器
有单元测试，但**没有一个示例用到它们**：集成者必须去读配置的头文件才知道
怎么打开跟踪，而没有任何东西展示这个特性唯一值得付代价的性质——
**同一个摄像头的多个流共享它们的 id**。

而这正是最容易搞错的那条性质。如果跟踪器以**通道**为键，每个流会得到不同
的 id，一个被三个流看到的人会被**数三次**。SDK 的跟踪器以**源摄像头**为键，
扇出的分支把那个源摄像头打在每一帧上。这个示例发布同一摄像头的三个流，
并且**检查**它们的 id 有没有重叠；它还从 `CameraStatus` 的遥测里报告 id 的
**稳定性**（`track_matched / (track_matched + track_created)`）。

该示例已纳入板端回归。

#### `AGENTS.md`

给助手用的 SDK 上下文。公共 API 很小，但**约束**并不从头文件里就能看出来：
批是模型文件的属性、停掉的管线是死的、回调跑在管线的线程上、跟踪器以源摄像头
为键。只读头文件的助手会把这些全弄错。

只有一个文件，采用编码代理约定俗成的格式，也是树里唯一的贡献者上下文。

#### `scripts/mkbatch.py`

把模型转换成固定批是一次**部署动作**，SDK 的文档里一直这么写着，
但脚本只存在于上游引擎里：集成者被告知去运行一个 SDK 并不提供的工具。
现在脚本在 `scripts/` 下，架构文档里给出了命令。

#### `docs/CI_REVIEW.md`

CI 的设计本来是一篇独立文档，而它说的内容和 CI workflow 的头部、
以及架构文档的构建章节**是同一件事**。说同一件事的两个地方会漂移，
而它们已经漂移了（源文件数量的数字在三个地方都是错的）。

它的内容现在在 `.github/workflows/ci.yml` 里，紧挨着它所描述的构建。

#### `verify_p*` 示例

那六个 `verify_p*` 程序是断言**公共 API 契约**的可执行程序（构建期校验、
时间戳、生命周期、流水线隔离、读取线程、跟踪 ID）。它们既不是示例，
也不是单元测试：它们住在 `examples/` 里，却不在示例清单上；它们需要板子
和网络才能跑；它们从来不属于 CI 的快轨。

它们断言的契约是**公共 API** 的契约，而公共 API 正是集成者依赖的东西。
它们现在终于是它们一开始就该是的东西：**单元测试**，放在 `tests/api/`，
每次 push 都跑，不需要硬件，也不需要网络。

板子上原有的覆盖没有丢：需要板子的示例仍然在板子上跑。

### 修复

#### 误标的传输头让流死掉（F-38）

有些摄像头在 TCP 传输的 SETUP 之后这样回答：

```
Transport: RTP/AVP;unicast;interleaved=0-1
```

`RTP/AVP` 而不是 `RTP/AVP/TCP`，但 `interleaved=0-1` 明说了数据包是**交错**
在 RTSP 连接里的。这违反 RFC 2326，板子上的摄像头确实这样做。

客户端按**名字**分类传输：`RTP/AVP` 就是 UDP。于是它**按裸 RTP 读 TCP
socket**，而服务器发的是**交错帧**，reader 永远找不到帧，流就此死掉。

分类现在改用**参数**而不是名字：**带 `interleaved=` 的传输头就是 TCP
传输**，无论它被写成什么名字。真正的 UDP 传输头（没有 `interleaved=`）
仍然走 UDP 分支，行为不变。

四个单元测试覆盖它。

#### 文档里的源文件数量

`docs/RELEASE_READINESS.md`、`README.zh-CN.md`、CI workflow 的头部
和 CI 的设计说明（现在是 `.github/workflows/ci.yml`）都声称"x86 构建
编译 core 的 72 个源文件中的 64 个，板子编译需要硬件的那 8 个"。
真实数字在 core 有 72 个源文件时是 64 和 8；
现在 core 有 61 个源文件，对应的是 **52** 和 **9**（裁剪去掉 9 个，
两座孤岛又去掉 2 个）。

#### "与上游的差异是精确的"这个说法

`docs/ARCHITECTURE.md` 说拷贝与原始实现的比较"只报告那两个被刻意修改过的
文件"。它报告的是 **61** 个：拷贝里带着引擎缺陷的修复和 SDK 特有的适配，
这个说法**低估**了差异。它现在写成对差异的**枚举**——而正是这份枚举，
让引擎的缺陷得以被证明。

### 修复

#### SDK 的版本号没有跟上发布（P0）

版本号住在**三个**地方（版本头文件、cmake 的 `project()`、变更日志），
而且是**手工**维护的。它们**漂移**了：发布了四个 tag（v1.0.0 … v1.0.3），
而头文件和 cmake 仍然写着 1.0.0，变更日志里也没有其中三个版本的条目。

后果是真实且可见的：

- 第三方打印版本号时**无法区分各个构建**（每一个构建都写着 "1.0.0"），
  而这在现场的故障定位上是致命的；
- `find_package(vpsdk 1.0.3)` 会**失败**，因为包的版本来自 `project()`；
- 已发布版本的变更日志是缺的。

现在版本号是一致的，变更日志里每一个已发布的版本都有条目。

### 新增

#### 让漂移**无法被发布**的门禁

CI 的 `build` job 现在检查：cmake 的版本、版本头文件的字符串、版本头文件的
三个数字、变更日志的条目、以及 git 的 tag，**五处必须一致**。

tag 的检查只对**来自 tag 的构建**生效：分支的构建（pull request）没有 tag，
这不是错误。

门禁用**人为注入的漂移**做过测试：一个与字符串不符的 patch 号，
和一个与 cmake 不符的字符串。**两个都被抓到**。

这个缺陷的根因不是"有人忘了改版本号"，而是**版本号有三个手工维护的
事实来源**。门禁修的是**根因**，不是症状。

#### `docs/RELEASE_READINESS.md`

SDK 的发布就绪度审核，每一条判定都有证据：ABI、内存安全、线程安全、
质量门禁、可安装性（一个消费已安装包的第三方工程被真实地构建和运行）、
稳定性，以及规格书的十二路视频流。

## [1.0.3] - 2026-12-07

规格书的十二路视频流，在板子上实测完成。

### 新增

#### 十二路视频流的实测

规格书承诺"多路视频流（最大 = 12 路）"，而 SDK 的证据只到四路。
在板子上实测了十二路 RTSP 流（`cam7`…`cam18`），共享**一个**模型、
**一路**会话：

| 批 | 填充率 | 吞吐 | CMA | 挂载 |
|---|---|---|---|---|
| 1（填充） | 99.0%（假） | 38 img/s | 111 MiB，掉到 0 | 10/12 |
| **4** | **100.0%** | **80 img/s** | **171 MiB，平坦** | **12/12** |
| 8 | 99.1% | 82 img/s | 154 MiB | 12/12 |
| 12 | 98.4% | 60 img/s | **0 kB（耗尽）** | 10/12 |

**批 4 是最优点**。批 12 反而**最差**：它需要十二张图的输入缓冲，
而板子的 CMA 是那个约束。

#### `example_multi_camera` 的 `--publish` 开关

每路的推流现在放在开关后面，因为它让十二路测量的 DMA 压力翻倍。
回归里这个开关是**打开**的：推流是管线的真实路径。

### 修复

#### SDK 的版本号没有跟上发布

版本号住在三个地方（版本头文件、cmake 的 `project()`、变更日志），
而且是**手工**维护的。它们**漂移**了：发布了四个 tag，而头文件和 cmake
仍然写着 1.0.0，变更日志里也没有其中三个版本的条目。

后果是真实的：第三方无法区分各个构建，而 `find_package(vpsdk 1.0.3)`
会**失败**。

现在版本号在三处都是 1.0.3，并且 CI 的一道门禁让漂移**无法被发布**：
头文件、cmake、git tag 和变更日志必须一致。

## [1.0.2] - 2026-12-07

死代码清掉了，构建能离线工作了，规格书和实现做了逐条对照。

### 移除

#### kafka 生产者与 kafka 日志写入器

它们**从未被编译过**：宏 `VP_WITH_KAFKA` 在 cmake 里一次都没出现，
所以从引擎拷贝进来起，整条链就被排除在每一次构建之外。

架构文档早就声称"拷贝引擎时移除了消息代理层及其传递依赖"。
这句话对 llm 运行时和 paddle 运行时是真的，对 kafka 是**假的** ——
代码还在。现在真的删掉了，这句话才成立。

SDK 不需要消息代理：它用 RTSP 推流，用回调上报。

#### 内置内存管理器的无用包文件

库是用 `find_library` 找的，不是用 cmake 包；而那个头文件从未被 include：
SDK 是用 `dlopen` 加载内存管理器的。

#### `scripts/fetch_googletest.sh`

脚本从 github 克隆框架，而这**行不通**：在构建 SDK 的那台机器上，
github 连了 132 秒都没连上。一个需要联网才能拿到自己测试框架的构建，
会在网络断掉那天就坏掉，而板子上的 runner **根本没有网络**。

框架现在**内置**在树里，裁剪到 SDK 真正用到的部分（只有 gtest，
**没有** gmock —— SDK 不用 mock）。它从 2.5 MB / 157 个文件
变成 **1.1 MB / 44 个文件**。版本是钉死的（v1.15.2），
BSD-3 许可声明保留（再分发要求保留它）。

**SDK 的构建现在能离线工作**：CI 里没有任何一个步骤会去下载东西。

### 变更

#### CI 的设计现在是 `.github/workflows/ci.yml`

它本来是一个**已修复**缺陷的审核报告，而且描述的是**修复前**的 CI
（它说板端 job 从来没证明过任何东西 —— 那在当时是真的，今天是假的）。

现在它是设计说明：为什么是两轨、为什么它们不能合并（板子是实验室的
一台机器，而 sanitizer 在 riscv64 上不存在）、每道门禁做什么、

> **在 v1.0.4** 中，独立成篇的 `docs/CI_REVIEW.md` 被删除，其内容并入
> `.github/workflows/ci.yml`：CI 是构建的一个方面，而构建是架构的一个
> 章节。两个文件在两个地方说同一件事，而两个地方会漂移。
已知的取舍是什么。

### 新增

#### `docs/PPTX_COMPARISON.md`

与规格书（pptx 的自适应算力调度管理系统）的逐条对照。

规格书的四个问题全部解决，而实现在一处**比规格书更深**：规格书假设
"用满核 = 最优"，板子上的实测证明相反（5 张图的批在 8 核上 57 ms，
在 2 核上 33 ms —— 没被喂的核在空转），所以 `max_cores` 是**加速**
手段而不是限速手段。

## [1.0.1] - 2026-12-07

CI 的板端 job 一直在静默地什么都没证明。

### 修复

#### CI 的板端 job

板端的 job 只做了一次 checkout：

- vendor 的二进制（mpp、onnxruntime、内存管理器）和模型**不在仓库里**：
  它们是 riscv64 的部署产物；
- 于是 cmake 在配置阶段**必然失败**（媒体 SDK 是 `FATAL_ERROR`，不会降级）；
- 失败被 `continue-on-error: true` **静默吞掉**；
- **CI 显示绿色，而板端从来没证明过任何东西。**

现在这个 job 有显式的部署步骤（二进制取自板子，源码取自 PR），
并且**只编译一次**，用 `-Wall -Wextra` 加零告警门禁。构建输出用
`set -o pipefail` 捕获：以前编译两次，第二次带 `--clean-first -j1`，
而门禁只看第二次的输出。

job 允许失败（板子经常不在），但**"什么都没证明"必须是可见的**：
报告会明确写出来。

#### CI 的门禁

- 零告警门禁统计日志里的 `warning:`，而且**不只看退出码**
  （告警本身不会让构建失败）；
- 第二道门禁禁止**抑制**告警，而且它检查**源码**而不只是日志：
  一个本构建不编译的文件里的 `-Wno-xxx` 在日志里是看不见的，
  而它会静默地废掉第一道门禁；
- 单元测试**只跑一次**（以前跑两次，第二次带 `|| true`，永远不会失败）。

### 新增

#### 中文文档

`README.zh-CN.md`、`docs/API.zh-CN.md`、`CHANGELOG.zh-CN.md` 是英文版的
完整中文对应版本，并有双向链接。

## [1.0.0] - 2026-12-07

第一个可以投入生产部署的版本。

### 新增

#### 零告警构建

整个 SDK 在 `-Wall -Wextra` 下构建，在主机（x86_64）和目标板
（riscv64, SpacemiT K3）上都是**零告警**。门禁在
`.github/workflows/ci.yml` 里，而且它是门禁而不是报告：一条告警
就是构建失败。

构建中**没有**任何告警被抑制：`-w` 和 `-Wno-*` 在整个构建中都没有被使用。

#### 主机构建（S1）

板子的媒体 SDK 不再是构建 SDK 的必要条件：

- `VPSDK_WITH_MPP=OFF` 会在完全没有媒体 SDK 的情况下构建 SDK。
- `vp_software_src_node` 顶替硬件解码器：它在主机上解码 RTSP 流。
- `vp_software_des_node` 顶替硬件编码器。
- `vp_media_decoder` 在主机上把一个流解码成画面。

这个构建就是运行单元测试、sanitizer 和持续集成的那个——
在普通的 x86 机器上，不需要板子，也不需要摄像头。

#### 单元测试（S2）

7 个可执行文件里的 128 个测试，基于 GoogleTest，由 CTest 驱动：

| 测试套件 | 覆盖什么 |
|---|---|
| `unit.test_media_nal` | annex B 单元、拆分、关键帧、参数集、AVCC |
| `unit.test_rtsp_message` | URL、请求、响应、传输头、SDP |
| `unit.test_lean_tracker` | 物体 id、稳定性、过期、扇出 |
| `unit.test_blob_builder` | 与 `cv::dnn::blobFromImages` 的逐位一致性 |
| `unit.test_utils` | 字符串格式、填充、base64 |
| `unit.test_sync_primitives` | 有界队列、门、信号量 |
| `api.test_api_validation` | 公共 API 与应用之间的契约 |
| `api.abi_visibility` | 导出符号的治理 |

#### 持续集成（S3、S4、S5）

`.github/workflows/ci.yml` 有四个 job：

- `build`：主机构建，带**零告警门禁**。
- `unit`：CTest 注册表。
- `sanitizer`：地址 sanitizer 和未定义行为 sanitizer，带泄漏检测
  （`detect_leaks=1:abort_on_error=1`）。
- `board`：self-hosted runner，在物理板子上跑示例的完整回归
  （`scripts/run_examples_regression.sh`）。

#### 符号的治理（4.1）

- 库用 `-fvisibility=hidden` 构建。
- 公共 API 用 `VPSDK_API` 标注（`vpsdk/vpsdk_export.h`）。
- 版本脚本 `cmake/vpsdk.map` 只导出 `vpsdk` 命名空间，别的一概不导：
  它是兜底，也是关于库的 ABI 到底是什么的权威。

实测的效果：库之前导出 **1725** 个符号，之后是 **74** 个。
内部引擎的那 1675 个符号（节点图、DMA 缓冲、NPU 会话、RTSP 服务端）
不再属于 ABI，也不再和进程里其它库的符号相撞。

#### 错误的分类（4.1）

`vpsdk::Error` 除了消息之外还携带一个 `vpsdk::ErrorCode`：
消息是给人看的，代码是给程序用的。

```cpp
try {
    pipeline.start();
}
catch (const vpsdk::Error& error) {
    if (error.code() == vpsdk::ErrorCode::HardwareUnavailable) {
        // 板子忙：重试有意义
    }
    else if (error.code() == vpsdk::ErrorCode::InvalidConfiguration) {
        // 部署不对：重试没有意义
    }
}
```

错误码有：`Unknown`、`InvalidConfiguration`、`HardwareUnavailable`、
`ModelLoadFailed`、`InvalidState`、`InvalidArgument`、`ResourceExhausted`、
`Timeout` 和 `NotRunning`。

这个改动是**可加的**：捕获 `vpsdk::Error`（或 `std::runtime_error`）
并读取消息的应用，行为和以前完全一样。

#### 线程安全契约（4.1）

`vpsdk::Pipeline` 的每个方法都在它的文档里带着自己的契约：
读方法是线程安全的，`push_frame()` 和 `run_on_demand_model()`
是线程安全的且不阻塞，回调不能调用会拿管线锁的方法。

#### API 参考（4.4）

`docs/API.md` 持有公共 API 的参考：每个类、每个方法、错误码和线程安全。

### 修复

#### 推理的锁作用域（4.3）

`vp_onnx_backend.cpp` 在整个推理过程中持有**一把**互斥锁，
管线的拆卸必须等正在飞行的推理结束。

因此管线要花一次推理的时间才能停下来，而在 NPU 忙碌时停止的管线
看起来像是卡死了。

后端现在用**两把**锁：

- `m_run_mutex` 串行化 `session->Run()` 调用：ONNX Runtime 的会话
  不是线程安全的，同一会话上同时跑两次会破坏它的状态。
- `mutex` 保护上一次运行的状态（输入形状、数据副本、输出形状、
  最后一个错误），它在 `session->Run()` **之前**就被释放。

顺序永远是一样的（运行锁是外层的那把），所以死锁不可能发生。

#### RTSP URL 的凭据

`vp_rtsp_url::without_credentials()` 以前会保留 URL 的 `user:password@`
部分。URL 是 RTSP 请求（`OPTIONS`、`DESCRIBE`、`SETUP`、`PLAY`）的
请求行，而 RFC 2326 规定凭据由 `Authorization` 头携带，仅此而已。

后果是摄像头的密码被写进了服务端的日志里，而且摘要认证对不上。

#### SDP 的帧率

SDP 的 `a=framerate:` 属性既没有被解析也没有被生成。
猜不出流速率的客户端要付出一个启动缓冲延迟。

#### IO binding 的形状回读

IO binding 输出形状的回读会在 binding 的各个值上调用 `GetElementType()`，
而板子的 NPU 提供者**没有**实现它。那个异常被运行的处理器捕获，
于是整次推理被报告为失败：这些帧白白丢失了。

回读现在是**尽力而为**的：它的失败只报告一次，之后 binding 被禁用，
走经典路径：稍慢一点（多一次输出拷贝），但可以证明是正确的。

#### 流编解码器的检测

流的编解码器被转换成媒体 SDK 的编解码器，而结果从未与原始值比较：
一个硬件解码器不支持的编解码器被接受了，然后解码器在流的中间才失败。

现在这个检查在通道配置**之前**完成，错误信息会说明是哪个编解码器不支持。

#### RTSP 服务端缓冲区的溢出

`vp_rtsp_server.cpp` 中参数集的注入用了迭代器范围的 `std::vector::insert`，
GCC 13 在它上面报告了 `-Wstringop-overflow`。
现在尺寸预先算好，精确预留容量，拷贝是带精确字节偏移的 `memcpy`。

### 变更

- 构建不再要求 riscv64 工具链来跑测试：主机构建是一个受支持的配置（见上）。
- 库用 `-fvisibility=hidden` 构建：以前意外导出的内部符号，
  现在根本不会被导出。

### 迁移说明

#### 从 1.0 之前的构建迁移

**没有**需要做的迁移：1.0.0 的公共 API 就是 1.0 之前那些应用用的公共 API，
而新增的东西都是可加的。

两个行为变了，两个都是对静默失败的修复：

1. 模型无法加载的管线现在**拒绝启动**，并抛出一个代码为 `ModelLoadFailed`
   的 `vpsdk::Error`。以前它会启动，会发布一条流，但**一个**检测结果都
   发布不出来。
2. 在没有硬件设备的机器上发布流的管线现在**拒绝启动**，并抛出一个代码为
   `HardwareUnavailable` 的 `vpsdk::Error`。以前它会启动，什么也发布不出来。

因此，从文件构建配置的应用必须处理这两个异常。其它方法保持原有行为。

#### 新增的配置字段

配置结构的每个新增字段都有一个保持既有应用行为的默认值：

| 字段 | 默认值 | 作用 |
|---|---|---|
| `CameraConfig::model_ids` | 空 | 该摄像头看的其它模型 |
| `CameraConfig::publish_paths` | 空 | 该摄像头的附加流 |
| `ModelConfig::input_model` | 空 | 级联：吃掉另一个模型框的模型 |
| `ModelConfig::on_demand` | `false` | 情节型模型：只在应用要求时才运行 |
| `ModelConfig::enable_tracking` | `false` | 物体 id |
| `OsdConfig::show_track_id` | `true` | 框标签里的 id |

[1.0.0]: https://github.com/spacemit/video_pipe_sdk/releases/tag/v1.0.0
