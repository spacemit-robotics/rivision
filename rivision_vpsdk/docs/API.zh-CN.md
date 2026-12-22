# VideoPipe SDK 公共 API 参考

公共 API 是**一个头文件**：

```cpp
#include <vpsdk/vpsdk.h>
```

它会拉进另外五个（`vpsdk_types.h`、`vpsdk_config.h`、`vpsdk_pipeline.h`、
`vpsdk_embedding.h` 和 `vpsdk_version.h`），仅此而已
（`vpsdk_export.h` 是间接引入的：它定义了 `VPSDK_API` 宏）。
应用**永远看不到引擎的内部**：没有节点图、没有 DMA 缓冲、没有 NPU 会话、
没有 RTSP 服务端。

- [版本](#版本)
- [类型](#类型)
- [embedding](#embedding)
- [配置](#配置)
- [管线](#管线)
- [错误](#错误)
- [线程安全](#线程安全)
- [ABI](#abi)

---

## 版本

两个自由函数报告 SDK 的版本：

```cpp
const char* vpsdk::version();       // "1.0.4"
int         vpsdk::version_number(); // 10004
```

`version_number()` 把版本的三个数字编码在一起
（`major * 10000 + minor * 100 + patch`），
因此部署时可以用一次普通的整数比较来比较版本。

---

## 类型

所有类型都在命名空间 `vpsdk` 里，而且它们都是**纯数据**：没有 `cv::Mat`，
没有指向引擎内部的指针。一个收到检测结果的应用可以把它序列化、放进队列、
发给另一个进程或者存下来，而不需要知道产生它的框架是什么。

### `Box`

一个框的几何，坐标系是**摄像头的画面**（流的原始几何，不是网络输入的几何）。
应用可以直接把它画在收到的帧上，不需要任何缩放。

| 字段 | 类型 | 含义 |
|---|---|---|
| `x`, `y` | `int` | 左上角 |
| `width`, `height` | `int` | 尺寸 |
| `right()`, `bottom()` | `int` | 另外两个角 |
| `area()` | `long` | 面积，单位是像素 |

### `Detection`

一个检测结果。

| 字段 | 类型 | 含义 |
|---|---|---|
| `box` | `Box` | 几何 |
| `class_id` | `int` | 类别 id（标签 id），没有时为 `-1` |
| `score` | `float` | 置信度，范围 `[0, 1]` |
| `label` | `std::string` | 类别名，模型没有标签文件时为空 |
| `track_id` | `int` | 轨迹 id，模型没有跟踪器时为 `-1`（见下） |
| `stale` | `bool` | true 表示该检测属于**更早的**一帧 |
| `secondary_class_ids` | `std::vector<int>` | 次级标签的类别 |
| `secondary_scores` | `std::vector<float>` | 次级标签的分数 |
| `secondary_labels` | `std::vector<std::string>` | 次级标签的名称 |

三个次级向量是**平行的**：第 `i` 个标签对应第 `i` 个类别 id 和第 `i` 个分数。
当检测来自一个后面没有级联模型的模型时，它们为空。

`stale` 之所以重要，是因为检测是**异步**的：一个结果里的框可能来自上一帧。
统计每帧物体数量的应用绝不能把同一个物体数两次。

### 跟踪：`track_id`

跟踪给画面里的每一个物体一个**稳定的 id**。它是**按模型选择性开启**的：

```cpp
vpsdk::ModelConfig model;
model.enable_tracking = true;      // 计算并发布 id
```

关闭时，`Detection::track_id` 为 `-1`。

对应用来说有三条性质重要：

| 性质 | 含义 |
|---|---|
| **稳定** | 同一个物体在帧与帧之间保持它的 id |
| **同一摄像头的多个流共享** | 同一个摄像头的多个流显示**相同的 id** |
| **以源摄像头为键** | 两个**不同**的摄像头绝不会给出相同的 id |

第二条是微妙的一条。如果跟踪器以**通道**为键，同一个摄像头的每个流会得到
不同的 id，一个被三个流看到的人会被**数三次**。SDK 的跟踪器以**源摄像头**
为键，所以计数是**物体**的计数。

这正是同一摄像头的附加流要用 `CameraConfig::publish_paths` 声明、而不用多个
摄像头的原因：多个摄像头会把流解码多次，**而且**给出不同的 id。

> `OsdConfig::show_track_id` **不是**开启跟踪的开关。它只控制 id 是否被
> **画**在画面上。只要 `enable_tracking` 为 true，id 就会被计算和发布，
> 无论是否被画出。

跟踪的遥测在 `CameraStatus` 里：`tracked_objects`（曾经给出过的 id 的数量）、
`track_matched`（保持住了 id 的检测数）、`track_created` 和 `track_refused`。
比值 `track_matched / (track_matched + track_created)` 是 id 的**稳定性**：接近 1 说明稳定，
很小时说明 id 在抖动。分母**不是** `detections`：那个计数器统计的是**每一个被发布的
检测**，而同一摄像头的多个流发布的是**同一张图**，于是它按流重复计数。

`examples/example_track_id.cpp` 是这三条性质的可运行演示。

### `FrameResult`

一次检测的结果，送到管线的回调里。

| 字段 | 类型 | 含义 |
|---|---|---|
| `channel` | `int` | 摄像头在配置中的下标 |
| `model_id` | `std::string` | 产生该结果的模型 id |
| `frame_index` | `int` | 检测所依据的帧的下标 |
| `width`, `height` | `int` | 摄像头画面的几何 |
| `pts_us` | `uint64_t` | 帧的时间戳，单位微秒 |
| `latency_us` | `int64_t` | 从分发帧到发布其结果之间的时间 |
| `detections` | `std::vector<Detection>` | 检测结果 |
| `reused` | `bool` | true 表示该结果携带的是另一帧的检测 |

当一个摄像头**同时**看多个模型时，`model_id` 就是区分结果的依据：
两个模型的结果会送到同一个回调里。

`pts_us` 与 `Pipeline::uptime_ms()` 是同一个时钟。

### `TriggerConfig`

作用在检测结果上的一个**条件**：应用声明它在等什么，SDK 只投递匹配的结果。

| 字段 | 类型 | 默认值 | 含义 |
|---|---|---|---|
| `id` | `std::string` | | 订阅的键 |
| `channels` | `std::vector<int>` | 空 | 摄像头，空表示所有摄像头 |
| `model_ids` | `std::vector<std::string>` | 空 | 模型，空表示所有模型 |
| `label` | `std::string` | 空 | 类别，空表示所有类别 |
| `min_score` | `float` | | 最低分数，范围 `[0, 1]` |
| `min_detections` | `int` | | 一个结果里最少要有多少个检测，至少为 1 |
| `debounce_ms` | `int` | `1000` | 两次触发之间的最小间隔；`0` 表示不去抖 |

**去抖**是让触发器成为**事件**而不是**状态**的东西：一个持续为真的条件
会在每一帧都触发。

### `OnDemandTriggerConfig`

一个**启动运行**的情节型（episodic）模型的触发器。
它不是"带标志位的 `TriggerConfig`"，因为两者做的是不同的事：
`TriggerConfig` 给应用投递一个事件（应用必须快速返回），
而 `OnDemandTriggerConfig` 启动一次独占 NPU 核心的运行，
并且在它持续期间**停掉检测器**。

| 字段 | 类型 | 默认值 | 含义 |
|---|---|---|---|
| `id` | `std::string` | | 订阅的键 |
| `model_id` | `std::string` | | 该触发器启动的情节型模型 |
| `watched_model_id` | `std::string` | 空 | 它所监视的模型，空表示所有模型 |
| `channels` | `std::vector<int>` | 空 | 摄像头，空表示所有摄像头 |
| `label` | `std::string` | 空 | 类别，空表示所有类别 |
| `min_score` | `float` | | 最低分数 |
| `min_detections` | `int` | | 最少检测数 |
| `debounce_ms` | `int` | `5000` | 同一**摄像头**两次运行之间的最小间隔，**必须为正** |
| `global_debounce_ms` | `int` | `0` | 整个触发器（任意摄像头）两次运行之间的最小间隔；`0` 表示与 `debounce_ms` 相同。它是**总占用率**的上限 |
| `max_runs_per_window` | `int` | `0` | 每个窗口内最多运行次数，并优先服务本窗口内尚未运行过的摄像头；`0` 表示不限 |
| `priority` | `int` | `0` | 优先级，数值大者先被评估（同值时按配置顺序） |

按需触发器的去抖不是可选项：没有去抖的触发器会在每个匹配的帧上触发，
情节型模型于是会持续运行，检测器被永远停掉，产品什么都看不到。

**去抖是按摄像头的**：一路摄像头的触发不会锁住其余摄像头。
`global_debounce_ms` 则是对总量的上限，两者缺一不可。

**`max_runs_per_window` 不保证覆盖**：它决定"下一个服务谁"，不决定"能服务多少"。
在 12 路、每分钟约 20 次容量的实测下，仍会有摄像头在一轮内一次都未运行
（报告中表现为 `fires=0` 且 `refused` 很高）。

### 工作负载模板：`WorkloadProfile` 与 `apply_profile`

模板把"意图"翻译成参数，用户不必理解 `text_threads` 或 `debounce` 的含义。
**模板只是起点**：它写入字段，之后显式设置的值优先。

| 模板 | 适用场景 | 去抖 | 配额 | 优先级 | tokens | 线程 |
|---|---|---|---|---|---|---|
| `Patrol` | 每路都要巡检 | 按路数放大 | 有 | 0 | 最短 | 6 |
| `Alert` | 事件告警 | 短 | 无 | 10 | 较长 | 6 |
| `Balanced` | 默认 | 折中 | 有 | 0 | 折中 | 6 |

数值来自 SpacemiT K3 上的实测：0.5B FastVLM、12 路 RTSP 时
每分钟约可服务 20 次推理，单次约 3.2 秒（16 tokens、6 线程）。
**模板不能提高容量**，它只能把容量花得更合理。

### 推荐配置表（实测）

| 摄像头数 | 目标 | `max_tokens` | `text_threads` | `debounce_ms` |
|---|---|---|---|---|
| 4 | 全覆盖 | 48 | 6 | 15000 |
| 8 | 全覆盖 | 24 | 6 | 30000 |
| 12 | 常规巡检 | 16 | 6 | 60000 |
| 12 | 事件优先 | 16 | 6 | 15000 |

超过 12 路时，每分钟 20 次的上限意味着无法保证每路每轮都被覆盖，
应改用事件触发（更严格的 `min_score` 或特定 `label`）而不是加路数。

### `TriggerEvent`

触发器的事件：它携带匹配上的那个结果，这样应用不必自己留着它。

| 字段 | 类型 | 含义 |
|---|---|---|
| `trigger_id` | `std::string` | 触发的触发器 |
| `channel` | `int` | 事件发生的摄像头 |
| `result` | `FrameResult` | 匹配上的结果 |

### `OnDemandResult`

一次情节型模型运行的结果。它由结果回调和按需结果回调投递，
通过它的 model id 与检测结果区分。

| 字段 | 类型 | 含义 |
|---|---|---|
| `model_id` | `std::string` | 运行的情节型模型 |
| `channel` | `int` | 摄像头 |
| `frame_index` | `int` | 帧 |
| `pts_us` | `uint64_t` | 帧的时间戳 |
| `duration_us` | `int64_t` | 运行所花的时间，**包含**借用核心的时间 |
| `text` | `std::string` | 模型的回答（场景描述、识别结论） |
| `class_id` | `int` | 回答的类别，没有时为 `-1` |
| `score` | `float` | 回答的分数 |
| `failed` | `bool` | true 表示运行被拒绝 |
| `error` | `std::string` | 拒绝的原因 |

### `CameraStatus`

一个摄像头健康状况的快照。它是一个**运动中系统的快照**：
连续两次调用可能返回两个不同的值。

快照有一个标识字段，计数器分成四组。

**摄像头的标识：**

| 字段 | 含义 |
|---|---|
| `channel` | 摄像头的 id。它是**唯一**能分辨一个状态属于哪一路摄像头的字段：`camera_statuses()` 返回的是一个向量，这个字段就是它的键。 |

**流本身：**

| 字段 | 含义 |
|---|---|
| `decoded_frames` | 解码器发布的画面数 |
| `decoder_errors` | 解码器的错误数 |
| `reconnections` | 管线重连摄像头的次数 |
| `dropped_frames` | 被背压丢弃的画面数 |
| `fps`, `latency_ms` | 已发布流的帧率和延迟 |
| `stream_clients`, `stream_mounted` | 已发布流的客户端数和挂载状态 |

**引用链的健康状况**（从最便宜的失败到最贵的失败）：

| 字段 | 含义 |
|---|---|
| `broken_reference_drops` | 因为缺失 RTP 包而被丢弃的访问单元 |
| `decoder_key_frame_resyncs` | 廉价的重新同步（解码器等待下一个关键帧） |
| `decoder_rebuilds` | 解码器通道的重建（CMA 压力过大） |

**源与消费者之间的耦合：**

| 字段 | 含义 |
|---|---|
| `rtsp_queue_depth` | 访问单元队列的深度 |
| `rtsp_queue_drops` | 因为队列满而被丢弃的访问单元 |

**跟踪**（该摄像头所看模型的跟踪器计数器）：

| 字段 | 含义 |
|---|---|
| `detections` | 已发布的检测数 |
| `tracked_objects` | 曾经出现过的不同物体数 |
| `track_matched` | **保持住**了 id 的检测数 |
| `track_created` | **开启**了新物体的检测数 |
| `track_refused` | 被拒绝的关联（IoU 太低） |
| `track_expired` | 被删除的跟踪器（太旧） |
| `track_recovered` | 丢失后又回来的 id（抖动） |
| `track_duplicated` | 在存活跟踪器旁边新生出的跟踪器（分裂） |
| `track_duplicate_frames` | 携带了跟踪器已看过的画面的调用 |
| `track_stage2` | 被跟踪器第二阶段修复的匹配 |

`track_matched / (track_matched + track_created)` 这个比值是关联的健康度：id 稳定时它接近 1，
id 频繁变化时它就很小。分母是**进入跟踪器的检测数**，不是 `detections`
（后者按流重复计数每一个已发布的检测）。

### `PipelineStats`

整条管线健康状况的快照。

| 字段 | 类型 | 含义 |
|---|---|---|
| `camera_count` | `int` | 管线中摄像头的数量 |
| `model_count` | `int` | 管线中模型的数量（也就是 NPU 会话的数量） |
| `inferences` | `uint64_t` | 提交给 NPU 的推理次数 |
| `dropped` | `uint64_t` | 因为 NPU 跟不上而被丢弃的帧数 |
| `batch_fill_rate` | `double` | 实际帧数与批次槽位之比，范围 `[0, 1]` |
| `fps` | `double` | 整条管线的帧率 |
| `detection_latency_ms` | `double` | 最近结果的平均延迟 |
| `tracked_objects` | `uint64_t` | 所有摄像头上出现过的不同物体数 |
| `track_matched` | `uint64_t` | 保持住 id 的检测数 |
| `track_created` | `uint64_t` | 开启新物体的检测数 |
| `track_refused` | `uint64_t` | 被拒绝的关联（IoU 太低） |
| `track_expired` | `uint64_t` | 被删除的跟踪器（太旧） |
| `track_recovered` | `uint64_t` | 丢失后又回来的 id（抖动） |
| `track_duplicated` | `uint64_t` | 在存活跟踪器旁边新生出的跟踪器（分裂） |
| `track_duplicate_frames` | `uint64_t` | 携带了跟踪器已看过的画面的调用 |
| `track_stage2` | `uint64_t` | 被跟踪器第二阶段修复的匹配 |

`batch_fill_rate` 这个数字体现的是批次填充带来的浪费：
一个空了一半的批次，就有一半的 NPU 计算被扔掉。

跟踪的计数器在模型之间是**可加的**：每个检测器有自己的跟踪器池，
是**模型**的 id 把两个总体区分开（`FrameResult::model_id`）。

### `TriggerStatus`

一个触发器的快照。

| 字段 | 类型 | 含义 |
|---|---|---|
| `id` | `std::string` | 触发器的 id |
| `fires` | `uint64_t` | 触发次数 |
| `last_channel` | `int` | 最后一次触发所在的摄像头，从未触发时为 `-1` |
| `last_fire_us` | `uint64_t` | 最后一次触发的时间戳，单位微秒 |

**触发过**的触发器**不计入**管线的结果计数器：结果计数器统计每一个结果，
而触发器是架在它们之上的一个过滤器。

---

## embedding

`vpsdk_embedding.h` 是一个**独立**模块，服务于检索服务的两种 embedding
输入：`clip_text`（来自 API 的文本，或 VLM 产出的文本）与 `clip_image`
（来自 API 的图片，或触发器抓拍的快照）。核心 `Pipeline` 刻意**不**持有
CLIP/BERT 分词器：词表属于模型包。已经有分词器的应用可以完全忽略这个模块。

它**不假装**一次网络运行是同步的：`Pipeline::run_on_demand_model` 是异步的，
所以模块只负责构造带名字的 `TensorInput`，由应用去提交；结果在
`OnDemandCallback` 里被转成 `EmbeddingRecord`。

### `EmbeddingSource`

向量是谁产生的，随向量一起记录，便于在向量库命中时过滤：

| 取值 | 含义 |
|---|---|
| `ApiText` | 通过 API 提交的文本 |
| `VlmText` | VLM 模型产出的文本 |
| `ApiImage` | 通过 API 提交的图片 |
| `TriggerSnapshot` | 触发器触发时抓拍的图片 |

`const char* embedding_source_name(EmbeddingSource)` 永不为空。

### `EmbeddingProvenance`

| 字段 | 含义 |
|---|---|
| `int channel_index` | 摄像头编号，向量不来自摄像头时为 `-1` |
| `int frame_index` | 模型所跑的帧号，未知时为 `-1` |
| `uint64_t pts_us` | 该帧的时间戳，单位微秒 |
| `std::string event_id` | 触发事件的 id，没有时为空 |

### `EmbeddingRecord`

一条可以同时写进 FTS5 **和**向量库的 embedding。

| 字段 | 含义 |
|---|---|
| `std::string model_id` | 产出该向量的按需模型 |
| `EmbeddingSource source` | 文本还是图片，以及来源 |
| `std::string text` | 被嵌入的文本，图片时为空 |
| `int chunk_index` | 长文本的第几个 token 分块，否则为 `0` |
| `std::vector<float> vector` | 向量，通常是 512 维且已 L2 归一化 |
| `bool normalized` | 为真表示已 L2 归一化：两个向量的点积即余弦 |
| `bool ok` | 为真表示运行成功**且**向量可用 |
| `std::string error` | 失败原因，成功时为空 |
| `EmbeddingProvenance provenance` | 该向量所属的帧 / 事件 |

`bool healthy() const` 在向量无 NaN/Inf、非全零、且模长在 `1e-3` 误差内为 1
时返回真。`ok` 说的是"运行结束了"，`healthy` 说的是"这个向量能被检索"：
入库前两个都要检查。

### `TextEmbedder`

把文本变成 CLIP/BERT 文本塔的 tensor 的辅助类。它不可拷贝，
实现放在 `unique_ptr` 里。

```cpp
struct TextEmbedder::Options {
    std::string model_dir;               // 存放 vocab.txt 的目录
    std::string vocab_file = "vocab.txt"; // 非绝对路径时相对于 model_dir
    int context_length = 52;             // 文本塔的窗口
    std::string ids_name = "input_ids";
    std::string mask_name = "attention_mask";
};
```

| 方法 | 含义 |
|---|---|
| `bool load(std::string& error)` | 载入词表；调用一次，成功后再调用是幂等的 |
| `size_t token_count(text)` | **原始** token 数（含 `[CLS]`/`[SEP]`），不含 padding、不做截断 |
| `bool truncated(text)` | `token_count(text)` 超过 `context_length` 时为真 |
| `size_t chunk_count(text)` | 装下整段文本所需的分块数：每块最多 `context_length - 2` 个正文 token |
| `bool chunk_tensors(text, i, tensors, error)` | 第 `i` 块（从 0 开始）的具名 tensor，已 padding、已带 mask |
| `bool text_tensors(text, tensors, error)` | 第一块：文本不超窗时最方便 |

分词器按 **UTF-8 码点**切分，绝不按字节切：一个汉字是三字节，
旧的字节循环会把首字节当成标点、把汉字劈成两半。空白分隔单词，
标点和每个 CJK 字符各自成词，ASCII 字母转小写。随后每个词在词表上
按码点做贪心最长匹配（带 WordPiece 的 `##` 续接片段）；
匹配不到的词退回 `[UNK]`，而不是被丢掉。

### 自由函数

```cpp
EmbeddingRecord to_embedding_record(const OnDemandResult& result,
                                    EmbeddingSource source = EmbeddingSource::ApiText,
                                    const std::string& text = "",
                                    int chunk_index = 0,
                                    const EmbeddingProvenance& override = EmbeddingProvenance());

double cosine_similarity(const std::vector<float>& a, const std::vector<float>& b);

double best_chunk_match(const std::vector<EmbeddingRecord>& chunks,
                        const std::vector<float>& query);
```

- `to_embedding_record` 设计为在 `OnDemandCallback` 里调用：它不跑模型、
  不阻塞。`OnDemandResult` 的 channel / frame / pts 会被复制进 provenance，
  `override` 中被设置的值（`>= 0`、`!= 0`、非空）会覆盖它们。
  如果 SDK 没有归一化向量，这个函数会做，因此 `ok == true` 的记录模长都是 1。
- `cosine_similarity` 在任一向量为空、非有限或退化时返回 `0`；
  两个向量不必预先归一化。
- `best_chunk_match` 取查询与文档所有分块余弦的**最大值**：
  文档只要*某一部分*匹配就算匹配。实测它优于对无关分块取平均。
  非 `ok` / `healthy` 的记录会被忽略。

---

## 配置

所有配置都是**数据**：它可以从文件读来，由应用填写，然后被拷贝进管线。
每个结构都是扁平的，没有指向内部的指针。

### `Backend`

| 值 | 含义 |
|---|---|
| `Backend::OnnxRuntime` | ONNX Runtime，使用所请求的执行提供者（默认） |
| `Backend::OpenCvDnn` | OpenCV 的引擎，历史上的后备方案 |

### `ModelConfig`

**一个**模型的推理配置。

| 字段 | 默认值 | 含义 |
|---|---|---|
| `id` | — | **共享的键**：声明了相同 id 的两个摄像头共享同一个 NPU 会话。它必须唯一。 |
| `model_path` | — | ONNX 模型的路径 |
| `labels_path` | 空 | 标签文件路径，每行一个类别（可选） |
| `model_config_path` | 空 | 模型配置文件的路径（可选） |
| `input_width`, `input_height` | `640` | 网络输入的尺寸 |
| `batch_size` | `0` | `0` 表示**自动**：运行时挑选能覆盖所有摄像头的最小批处理模型。否则必须是模型文件所声明的批大小。 |
| `backend` | `OnnxRuntime` | 推理后端 |
| `execution_provider` | `"Spacemit"` | ONNX Runtime 的提供者（`"Spacemit"` 用 NPU，`"CPU"` 用处理器） |
| `infer_interval_ms` | `0` | `0` 是**自适应**（由队列压力决定），负值表示**不限制**，正值表示固定周期 |
| `per_channel_infer_interval_ms` | 空 | 按摄像头的间隔覆盖 |
| `score_threshold` | `0.25` | 置信度阈值，范围 `[0, 1]` |
| `nms_threshold` | `0.45` | NMS 阈值，范围 `[0, 1]` |
| `intra_op_threads` | `0` | 会话的线程数；`0` 是 ONNX Runtime 的默认。多个模型同时运行时必须设置。 |
| `provider_options` | 空 | 执行提供者的选项 |
| `model_priority` | `0` | 模型竞争 NPU 时的顺序 |
| `max_cores` | `0` | 最多使用多少个 NPU 核心；`0` 表示不限。**驱动超过它能喂饱的核心数的模型会更慢，而不是更快。** |
| `enable_tracking` | `false` | 物体 id（选择性开启的功能） |
| `fill_trajectories` | `false` | 物体轨迹。除非部署确实要画它们，否则必须保持关闭：它们会把 OSD 逼到主机的慢路径上。 |
| `input_model` | 空 | **级联**：该模型吃掉哪个模型的框。空表示它是主模型。 |
| `applies_to_class_ids` | 空 | 次级模型应用的类别。空表示所有类别。 |
| `crop_padding` | `10` | 裁剪的填充，单位像素 |
| `min_box_width`, `min_box_height` | `0` | 太小的框不会被裁剪，也不会送进次级模型 |
| `on_demand` | `false` | **情节型**模型：只在应用要求时才运行 |
| `reserved_cores` | `0` | 情节型模型借用的 NPU 核心数；`0` 是默认值（2） |
| `borrow_timeout_ms` | `0` | 借用的最长时间；`0` 是默认值（5000 毫秒） |
| `softmax` | `true` | 次级模型的输出是一组 logits |

### `CameraConfig`

**一个**摄像头的配置。

| 字段 | 默认值 | 含义 |
|---|---|---|
| `channel` | `0` | 摄像头 id：它是帧和结果的通道。必须唯一。 |
| `url` | 空 | 流的 URL。空表示画面由应用推入。 |
| `model_id` | — | 该摄像头看的模型。多个摄像头可以看同一个模型。 |
| `model_ids` | 空 | 该摄像头看的**其它**模型。空表示只有 `model_id`。 |
| `publish_path` | 空 | 发布流的路径。空表示该摄像头不发布任何流。 |
| `publish_paths` | 空 | 该摄像头的**附加**流。同一摄像头的多个流**共享它们的轨迹 id**。 |
| `publish_port` | `0` | RTSP 服务端的端口；`0` 是默认值（9000） |
| `bitrate_kbps` | `4096` | 发布流的目标码率 |
| `gop_size` | `25` | 两个关键帧之间的帧数 |
| `priority` | `0` | 摄像头在其模型内部的优先级 |

发布的画面**永远**是源的大小：解码器和编码器之间的缩放必须在主机上做，
而 SDK 的管线里没有设备的缩放器。

### `OsdConfig`

绘制的配置。

| 字段 | 默认值 | 含义 |
|---|---|---|
| `enabled` | `true` | 关闭时 OSD 节点根本不会被创建 |
| `draw_models` | 空 | 要画框的模型。空表示只画主模型。 |
| `show_bbox` | `true` | 画框 |
| `show_label` | `true` | 画标签 |
| `show_track_id` | `true` | 在标签前画轨迹 id |
| `show_fps` | `true` | 画状态行 |
| `show_tracks` | `false` | 画轨迹（主机的**慢路径**） |
| `show_sub_targets` | `false` | 画子目标（主机的**慢路径**） |
| `bbox_thickness` | `2` | 边框粗细，单位像素 |
| `label_font_size` | `20` | 文字尺寸，单位像素 |
| `font_path` | 空 | 标签字体；空表示用 OpenCV 的 Hershey 字体（没有中文） |
| `draw_mode` | `InPlace` | 画框的方式（见下表） |
| `fallback_to_cpu` | `true` | 设备无法绘制时回退到 CPU 绘制 |
| `wait_for_zero_copy` | `true` | 在写入边框之前等待画面的读者 |

四个 `DrawMode` 值是绘制方式的几代，它们**并不等价**：
它们在内存流量和延迟上都有差别。

| 模式 | 框画在哪里 | 代价 |
|---|---|---|
| `Overlay` | 设备混合的一个 RGBA 叠加层 | 30 MB 流量，在 K3 的 1080p 画面上每帧约 53 ms |
| `Device2d` | 由设备的 2D 引擎绘制 | K3 上每帧 207 ms：**不能**用于实时管线 |
| `InPlace` | **原地**，直接在设备的画面里 | 几微秒，不用 DMA 内存，完全不用 2D 引擎。**默认值。** |
| `ZeroCopy` | 在**解码器自己的**画面里，连拷贝都不做 | 最快的路径，需要检测是异步的 |

### `PipelineConfig`

整条管线的配置。

| 字段 | 默认值 | 含义 |
|---|---|---|
| `cameras` | — | 管线中的摄像头 |
| `models` | — | 管线中的模型 |
| `osd` | 默认值 | 检测结果的绘制 |
| `on_result` | 空 | 结果回调（可选） |
| `triggers` | 空 | 管线中的触发器 |
| `on_trigger` | 空 | 触发器事件的回调（可选） |
| `on_demand_triggers` | 空 | 管线中的按需触发器 |
| `on_demand_result` | 空 | 情节型模型结果的回调（可选） |
| `log_to_console` | `true` | 框架的日志输出到控制台 |
| `log_file` | 空 | 框架的日志写入该文件。它同时接收媒体 SDK 的跟踪输出。 |
| `log_level` | `"info"` | `"error"`、`"warn"`、`"info"`、`"debug"` 或 `"trace"` |
| `check_pipeline` | `true` | 启动前校验管线的结构 |
| `random_seed` | `0` | 引擎随机数生成器的种子 |

环境变量 `VPSDK_LOG_LEVEL` 和 `VPSDK_LOG_FILE` 会覆盖日志的那两个字段：
运维人员必须能在不重新构建应用的前提下改它们。

---

## 管线

```cpp
class Pipeline {
public:
    explicit Pipeline(const PipelineConfig& config);
    ~Pipeline();

    Pipeline(const Pipeline&) = delete;
    Pipeline& operator=(const Pipeline&) = delete;

    void start();
    void stop();
    bool running() const;

    bool push_frame(int channel, const ImageView& image);
    std::string stream_url(int channel) const;

    bool run_on_demand_model(const std::string& model_id);
    bool on_demand_pending(const std::string& model_id) const;

    CameraStatus camera_status(int channel) const;
    std::vector<CameraStatus> camera_statuses() const;
    PipelineStats stats() const;
    std::vector<TriggerStatus> trigger_statuses() const;

    std::string report() const;
    int64_t uptime_ms() const;
};
```

### `Pipeline(const PipelineConfig&)`

从配置构建一条管线。它**不会**启动任何东西：管线被构建出来，
它的结构被检查，然后由应用在准备好的时候启动它。

配置有问题时，它抛出代码为 `InvalidConfiguration` 的 `vpsdk::Error`：

- 没有摄像头或者没有模型的管线，
- 没有 id 或者没有 `model_path` 的模型，
- id 相同的两个模型，
- 看未知模型的摄像头，或者完全不看任何模型的摄像头，
- 看**级联**模型的摄像头（它必须看自己的主模型），
- 看**情节型**模型的摄像头，
- 级联的级联，
- 没有挂到任何人身上的情节型模型，
- 同时既是情节型又是级联的模型，
- channel 相同的两个摄像头，
- OSD 画了一个该摄像头并不看的模型，
- 没有 id、id 重复、检测数少于一个，或者看了未知摄像头或未知模型的触发器，
- 没有去抖，或者要求了一个不是情节型的模型的按需触发器。

### `start()`

启动管线。它是**幂等**的：启动一条已经在运行的管线什么也不做。

它抛出 `vpsdk::Error`：

| 代码 | 何时 |
|---|---|
| `InvalidState` | 管线已经被**停止**过：它不能再被启动（见下） |
| `HardwareUnavailable` | 摄像头要发布流，而这台机器上没有板子的硬件设备 |
| `HardwareUnavailable` | 管线需要板子的硬件解码器，而它不可用 |
| `ModelLoadFailed` | 模型无法加载：管线**没有**被启动 |

被停止过的管线**不能**再启动：停止释放了解码器、编码器、NPU 会话
和设备的缓冲，它们已经没有了。应用必须构建一条**新的**管线。

这一点是在板子上实测的：没有这个检查时，第二次 `start()` 正常返回，
管线报告自己在运行，而它**什么都发布不出来**，永远如此。
一条静默的管线比一条被拒绝的管线更糟。

### `stop()`

停止管线。它是**幂等**的，析构函数也会调用它。它会等待线程退出：
流被关闭，DMA 缓冲被归还给设备。

它是**终态**的：被停止的管线不能再启动。

### `running()`

管线在运行时为 true。它是管线的状态而不只是一个标志：
一条构建了但从未启动的管线，和一条被停止的管线，都**不在**运行。

### `push_frame(int channel, const ImageView& image)`

把一幅画面推入管线。它是那些自带画面来源的应用（相机驱动、文件、
网络套接字、测试工装）的入口。

它只对 `url` 为**空**的摄像头有效：带 URL 的摄像头由管线的解码器供给，
往里推画面会和解码器打架。

当画面被拒绝时它返回 `false`（该摄像头不是推流摄像头、画面为空、
管线没有运行）。

它**不阻塞**：画面被放进管线的队列，调用者继续往下走。
队列是有界的：当管线比调用者慢时，**最旧**的画面被丢弃，
而一个实时的管线想要的是最新的画面。

### `ImageView`

一幅画面的**视图**：SDK **不会**拷贝它（拷贝只在帧进入管线时做一次）。

| 字段 | 含义 |
|---|---|
| `data` | 画面的第一个字节。它必须活到 `push_frame()` 返回为止。 |
| `width`, `height` | 几何，单位像素 |
| `stride` | 一行的字节数；`0` 表示 `width * 3` |
| `pts_us` | 画面的时间戳；`0` 表示由 SDK 自己打戳 |
| `effective_stride()` | 解析后的一行字节数 |
| `valid()` | 视图持有可用画面时为 true |

像素是 **BGR24**，每像素 3 字节。

### `stream_url(int channel)`

一个摄像头的流 URL。摄像头不发布任何流、或者它的流还没有挂载时为空。

只有当流**真的**挂载了才返回 URL：一个什么都服务不了的 URL
比没有 URL 更糟。

### `run_on_demand_model(const std::string& model_id)`

要求一个情节型模型运行。它启动一次 `on_demand` 为 `true` 的模型的运行。
模型在运行期间**独占** NPU 的核心，持续运行的检测器在这段时间**停止**提交。

它**不阻塞**：请求被排队，运行发生在模型的 worker 里。
结果通过结果回调（或按需结果回调）投递。

请求被拒绝时它返回 `false`（模型未知、不是情节型、已经有一次运行在等待，……）。

### `on_demand_pending(const std::string& model_id)`

一个情节型模型正在等待运行时为 true。它就是"管线忙吗"的答案：
一个推送请求流的应用用它来避免堆积请求。

### `camera_status(int channel)` 和 `camera_statuses()`

摄像头健康状况的快照。channel 未知时，`camera_status()` 抛出代码为
`InvalidArgument` 的 `vpsdk::Error`。

### `stats()`

管线健康状况的快照。

### `trigger_statuses()`

每个触发器触发次数的快照。

### `report()`

一段人类可读的文本：NPU 核心的分配、存活的会话、检测的计数器、
跟踪的健康状况。它是运维人员那个问题的答案："现在在跑什么，跑多快？"。

### `uptime_ms()`

帧 PTS 的时钟，单位毫秒。应用可以拿它和某个结果的 PTS 比较，
从而知道那个结果有多旧。

### 回调

```cpp
using ResultCallback   = std::function<void(const FrameResult&)>;
using TriggerCallback  = std::function<void(const TriggerEvent&)>;
using OnDemandCallback = std::function<void(const OnDemandResult&)>;
```

它们从管线的线程里被调用。它们必须**快速返回**，不能阻塞，
而且必须**线程安全**。

准确的线程模型：

| 回调 | 线程 |
|---|---|
| `ResultCallback`（`on_result`） | 管线的**唯一** watcher 线程——**所有模型**的结果都在这里投递 |
| `TriggerCallback`（`on_trigger`） | **同一个** watcher 线程（触发器在 `on_result` 之前求值） |
| `OnDemandCallback`（`on_demand_result`） | 按需模型自己的 worker 线程——**另一个线程** |

所以结果回调和触发回调之间**不会**互相竞争，
但按需结果和检测结果**会**竞争：
如果应用让它们共用一个 sink，必须自己加锁。

---

## 错误

公共 API 的每一次失败都用**一个**异常报告：`vpsdk::Error`，
它派生自 `std::runtime_error`。

SDK 从不抛引擎自己的异常：内部用它们自己的继承体系，
应用不必去知道它。

### 错误码

**消息**是给人看的，**代码**是给程序用的。

```cpp
try {
    pipeline.start();
}
catch (const vpsdk::Error& error) {
    switch (error.code()) {
        case vpsdk::ErrorCode::HardwareUnavailable:
            // 板子忙：重试有意义
            break;
        case vpsdk::ErrorCode::InvalidConfiguration:
            // 部署不对：重试没有意义
            break;
        default:
            break;
    }
    VP_LOG("%s", error.code_name());
}
```

| 代码 | 数值 | 含义 | 重试有用吗？ |
|---|---|---|---|
| `Unknown` | 0 | 失败没有被分类（默认值） | 看情况 |
| `InvalidConfiguration` | 1 | 配置坏了；它是在管线**构建**时发现的 | **没有**：应用必须去修配置 |
| `HardwareUnavailable` | 2 | 硬件（解码器、编码器、设备）不可用 | **有**：这关乎机器，不关乎程序 |
| `ModelLoadFailed` | 3 | 模型加载不了（路径不对、文件不是 ONNX、缺 NPU 提供者） | 同一个模型没用，但**换一个**模型有用 |
| `InvalidState` | 4 | 管线对某个操作处于错误状态（被停止过、从未启动） | 没有 |
| `InvalidArgument` | 5 | 方法的参数不对（通道不存在、模型 id 未知、画面为空） | 没有 |
| `ResourceExhausted` | 6 | 资源耗尽（板子的 CMA 满了、设备的池耗尽了） | **有**，延迟之后 |
| `Timeout` | 7 | 一个操作花的时间超过了允许的时间 | **有** |
| `NotRunning` | 8 | 管线没有运行，而该操作需要它运行 | **有** |

错误码有一个**默认值**（`Unknown`），而且是**可加的**：
不使用错误码的应用，行为和以前完全一样。

`error.code_name()` 返回代码的**名字**（`"InvalidState"`）。
名字是一个契约（它出现在部署的日志里），数值不是（它是可以变更的实现细节）。

没有异常在手的时候，同一组名字可以通过自由函数
`vpsdk::error_code_name(vpsdk::ErrorCode)` 拿到：

```cpp
VP_LOG("%s", vpsdk::error_code_name(vpsdk::ErrorCode::InvalidState));
```

---

## 线程安全

| 方法 | 线程安全 | 会阻塞 | 备注 |
|---|---|---|---|
| 构造函数 | **否** | — | 管线必须在被共享之前构建好 |
| 析构函数 | **否** | 会 | 它等待线程退出；不能从回调里调用 |
| `start()` | 相对于 `stop()` | — | 不能与其它方法并发调用 |
| `stop()` | 相对于 `start()` | 会 | 它等待线程退出 |
| `running()` | **是** | 否 | |
| `push_frame()` | **是** | 否 | 它不阻塞 |
| `stream_url()` | **是** | 否 | |
| `run_on_demand_model()` | **是** | 否 | 它不阻塞 |
| `on_demand_pending()` | **是** | 否 | |
| `camera_status()` | **是** | 否 | |
| `camera_statuses()` | **是** | 否 | |
| `stats()` | **是** | 否 | 计数器是近似的 |
| `trigger_statuses()` | **是** | 否 | |
| `report()` | **是** | 否 | |
| `uptime_ms()` | **是** | 否 | |

回调**不能**调用会拿管线锁的方法（`stats()`、`camera_status()`、`report()`……）：
这样的回调可能和发布结果的那个线程死锁。

---

## ABI

库用 `-fvisibility=hidden` 构建，公共 API 用 `VPSDK_API` 标注
（`vpsdk/vpsdk_export.h`）。

**版本脚本**（`cmake/vpsdk.map`）是兜底，也是权威：
它在 `VPSDK_1.0` 这个标签下导出 `vpsdk` 命名空间，**别的一概不导**。
引擎内部的每一个符号（节点图、DMA 缓冲、NPU 会话、RTSP 服务端）
在库外都不可见。

实测的效果：治理之前库导出 **1725** 个符号，治理之后是 **72** 个。
内部引擎那 1675 个符号是一个真实的隐患：嵌入 SDK 的框架导出的
正是同样的符号，当两个库被加载到同一个进程里时，加载器会把 SDK 的
内部调用解析到*另一个*库的符号上。

（这 72 个是动态符号表里的 `T` 和 `W` 符号。其中 35 个是公共 API 本身，
另外 37 个是 `std::` 模板的实例化和 `Pipeline::Impl` 的内部符号——
版本脚本的模式把它们顺带放行了。）

库的 ABI 就是 `VPSDK_1.0` 这个标签的 ABI，在大版本 1 之内保持不变。

回归测试 `api.abi_visibility` 读取库的动态符号表，
如果有引擎的符号泄漏出去、或者公共 API 的 const 方法缺失，它就会失败
（const 方法带着 `K` 限定符做名字修饰，一个过于狭窄的版本脚本
会把它们悄悄丢掉）。
