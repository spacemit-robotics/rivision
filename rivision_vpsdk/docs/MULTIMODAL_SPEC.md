# VPSDK 修改规格说明

状态：**已在板端实现并验证**（SpaceMIT K3, riscv64）。
读者：`video_pipe_sdk` 的开发者。

下面每一处修改，都由**客观代码中观测到的缺口**来证明，而不是偏好。对每一项，本文说明：

1. 缺口是什么，它在代码的哪里，
2. 修改后的 api 是什么样，
3. 如何验证，
4. 代价是什么。

验证在板子上执行（x86 主机无法编译本 SDK）：

```
cmake --build build -j8        # 0 error, 0 warning
ctest                          # 12/12 tests passed
./build/bin/example_multimodal # 28 checks, 0 failure
```

---

## 1. `std` 归一化：`cv::Scalar(1)` 的除零

### 缺口

`vp_blob_builder` 对每个通道都执行 `(pixel - mean) / std`。`std` 是 `cv::Scalar`，而用**一个**数字构造的 `cv::Scalar` 是 `(v, 0, 0, 0)`：

```cpp
// 应用写的是：
normalization.std = cv::Scalar(1);   // 它以为这是"不做 std"
// sdk 读到的是：
//   channel 0 -> 1.0
//   channel 1 -> 0.0   <-- 绿通道
//   channel 2 -> 0.0   <-- 红通道
```

绿、红两个通道被除以 0：张量变成 `inf`。模型随后输出垃圾，而 api 里没有任何东西说明原因。

反方向同样是坏的：真实的 std 向量（CLIP 视觉塔用的是 `(0.2686, 0.2613, 0.2758)`）根本无法表达，因为配置里没有 std。

### 修改

- `vp_blob_builder.h`：`has_std()` 与 `effective_std(channel)`。
  std 值 `<= 0` 被视为 **1.0**（不做除法），快速路径与 OpenCV 回退路径一致。
- `vpsdk::Normalization` 是给出 mean 与 std 的公开方式（`scale`、`mean[3]`、`std[3]`），由 `ModelConfig::input_normalization` 承载。它是普通 float 数组：**公开头文件里不引入 OpenCV**。

### 验证

`unit.test_blob_builder`，其中包含
`BlobBuilder.TheStandardDeviationIsAppliedOnlyWhenItIsReal`：`(1, 0, 0)` 的 std 与不做 std 得到完全相同的张量，而真实 std 会执行除法。

---

## 2. 输出：向量不是类别

### 缺口

`OnDemandResult` 只有**一种**答案形状：`class_id` 与 `score`，由 argmax 解码。那是分类器的答案。三个不是分类器的模型，被用同样的方式解码：

| 模型 | 真实答案 | sdk 上报的 |
| --- | --- | --- |
| CLIP 视觉塔 | 512 个 float | `class_id = 442`, `score = 0.0039` |
| CLIP 文本塔 | 512 个 float | `class_id = 118`, `score = 0.0021` |
| VLM | 一段文本 | 一个类别与一个分数 |

这不是**错误**的答案，而是**静默无用**的答案：模型跑了，花掉 767 ms，应用最终存下的是一个 512 维向量里最大数的下标。

### 修改

```cpp
enum class OutputKind { Classifier, Embedding, Text };

struct Tensor {
    std::string name;
    std::vector<int64_t> shape;
    std::vector<float> values;
};

struct OnDemandResult {
    // ...
    OutputKind kind = OutputKind::Classifier;
    std::vector<Tensor> outputs;   // 模型的每一个输出
    bool normalized = false;      // sdk 是否做了 L2 归一化
    std::string text;             // Text 类型
    int class_id = -1;            // 仅 Classifier 类型
    float score = 0.0f;           // 仅 Classifier 类型
};

ModelConfig::output_kind        // 模型输出什么
ModelConfig::normalize_output   // 对向量做 L2 归一化
```

`decode_answer` 现在**按类型分派**：`Embedding` 填充 `outputs` 并让 `class_id` 保持 -1，`Text` 填充 `text`，只有 `Classifier` 才跑 argmax。

### 验证

`example_multimodal`，在板子上，使用真实模型：

```
[ OK ] the answer is an embedding
[ OK ] the vector has 512 numbers
[ OK ] the vector is normalised
[ OK ] the answer is not a class (no class_id)
[ OK ] other ids give another vector
```

最后一项最关键：两个不同输入给出两个不同向量，说明向量是**真实**的，而非冻结的缓冲。

---

## 3. 输入的预处理

### 缺口

输入的归一化是硬编码的（`1/255`、无 mean、无 std、交换红蓝）。CLIP 需要它自己的 `(p - mean) / std`，而没有任何方式可以要求。

### 修改

```cpp
ModelConfig::input_normalization   // vpsdk::Normalization
ModelConfig::input_swap_rb         // 通道顺序
```

它们被接到 `vp_on_demand_infer_node`（该次运行的 blob builder）。

### 审核中修正的一处回归

`vpsdk_config.h` 的注释声称"默认值就是历史值"，但代码并非如此：
`Normalization::scale` 的默认值是 `1.0`，而节点的历史默认是 `1/255`。无条件覆盖会让所有**未设置**该字段的既有部署把输入放大 255 倍，这是静默的行为变更。默认值已改为 `{1/255, {0,0,0}, {1,1,1}}`，使注释与代码一致。

---

## 4. 多输入运行：文本塔要吃两个张量

### 缺口

`Pipeline::run_on_demand_model(model_id)` 只跑**一张图片**。CLIP 的文本塔声明两个输入：

```
input_ids      int64 [batch, 52]
attention_mask int64 [batch, 52]
```

一张图片无法表达两个 int64 张量。`vp_infer_backend::forward` 只接受一个 blob，因此那个模型永远无法被喂入。

### 修改

```cpp
struct TensorInput {
    enum class ElementType { Float32, Int64, Int32 };
    std::string name;
    std::vector<int64_t> shape;
    std::vector<float> values;
    ElementType type = ElementType::Float32;
    bool valid() const;
};

bool Pipeline::run_on_demand_model(const std::string& model_id,
                                   const std::vector<TensorInput>& inputs);
```

- `vp_infer_backend`：`named_input` 结构与第二个 `forward` 重载。
- `vp_onnx_backend`：该重载**按名字绑定每一个**输入，转换 `float` 与 `int64_t` 张量，并运行 session。
- 输入在**入队之前**校验：非法张量是应用的错误，立刻以 `vpsdk::Error` / `ErrorCode::InvalidArgument` 上报。

### 验证

在板子上，使用 `cn_clip_text_dynamic_v2.onnx`：

```
[ OK ] the text run is accepted
[ OK ] the text vector has 512 numbers
[ OK ] the same ids give the same vector
[ OK ] other ids give another vector
[ OK ] an input whose values do not match the shape is refused
```

### 验证过程中发现的缺陷

带**显式输入**的运行完全不读相机的图片，但 `vp_on_demand_infer_node::request()` 在没有图片时拒绝了它。文本塔因此在从未收到过帧的流水线上永远跑不了。现在只有在**没有显式输入**时才检查图片。

---

## 5. VLM 的文本：一个接缝，而不是解码器

### 缺口

SDK 里没有 token 解码器：VLM 的文本是由 `llama.cpp` 对 ids 的循环产生的，而那个循环与张量推理是两件事。把整个 `llama.cpp` 嵌进 SDK，等于在一个职责是流水线的库里塞入第二个运行时。

### 修改

```cpp
using TextGenerator =
    std::function<std::string(const std::vector<int64_t>& prompt_ids,
                              const std::vector<int64_t>& output_ids)>;

ModelConfig::text_generator
ModelConfig::prompt_ids
```

应用拥有解码器（它本来就链接了 `llama.cpp`），当 `output_kind == Text` 时 SDK 调用它。SDK 因而保持对该依赖的零耦合。

> **审核后修正**：最初的版本还声明了 `ModelConfig::text_max_tokens`，但它从未被读取——生成器的签名里没有它的位置，SDK 也无法强制。一个在公开 API 里永远不起作用的字段，只会让使用者以为它有效。已删除。

---

## 6. 证据：告警的精确图片

### 缺口

`TriggerEvent` 携带了框和几何信息，**没有像素**。要把一条告警展示给人看的应用，只能重新读相机，而那拿到的是**现在**的图片：物体已经移动，或者已经离开。

### 修改

```cpp
struct ImageBuffer {
    std::vector<uint8_t> data;
    int width, height, stride;
    uint64_t pts_us;
    int frame_index;
    bool approximate;   // true 表示它不是精确帧
    bool empty() const;
};

TriggerConfig::capture_picture;   // 需显式开启
TriggerEvent::picture;            // 请求时填充
```

图片的三个来源，按优先级：

1. **设备帧**（`vp_hw_frame`），按相机的完整分辨率转换，
2. **源分辨率的主机图片**（push 源、文件：它们没有设备帧），
3. **网络图片**（640x640），标记 `approximate = true`。

### 内存论证（为什么不放进历史）

`vp_detection_slot` 每通道保留 **64** 条结果的环形缓冲。一个设备帧持有一个解码器的 dma 缓冲，而一张 640x640 的 bgr 图片是 1.2 MB：每通道 64 份就是 78 MB，每通道 64 个 dma 缓冲则超过整块板子的 CMA。

因此证据是每通道**一帧**，在发布时从结果中移出，并在下一次发布时被替换：

```cpp
vp_evidence_frame& evidence = m_evidence_by_channel[channel];
evidence.hw_frame = std::move(result.hw_frame);
evidence.source_picture = std::move(result.source_picture);
evidence.infer_picture = std::move(result.infer_picture);
// ... 而结果本身被存储时已不含它们
```

### 验证

在板子上，用一张真实的 548x342 图片和真实的 yolov8n：

```
[ OK ] the trigger fired
the diagnosis: 1 result(s), 2 detection(s), 1 event(s)
[ OK ] the event carries the picture
[ OK ] the picture has a geometry
[ OK ] the picture holds real pixels
the picture: 548x342, 562248 bytes, approximate=0
```

`approximate = 0` 是真正重要的断言：图片是精确帧，是源分辨率，而不是网络的 640x640。

### 审核后补齐：证据必须属于事件的那一帧

证据是**该通道最后一次**检测，而事件不一定是最后一次：watcher 可能滞后（一批结果里只投递最新的一条），级联更是在**下一阶段**才发布。把别的帧的图片配给事件，比没有图片更糟：框和像素对不上，应用会存下「正确的元数据 + 错误的证据」。

现在 `capture_evidence` 会比较帧序号，不一致时**不给图片**（事件仍保留框与几何信息）。

---

## 7. 示例与它的回归价值

`examples/example_multimodal.cpp` **不是**演示，它是单元测试做不到的那种回归（单元测试不能用硬件）。它在真实 NPU 上跑板子的真实模型，并断言：

- 向量被当作向量解码（512 个数、已归一化、**没有**类别），
- 两个 int64 张量可以喂入文本塔，
- 相同 ids 得到相同向量，不同 ids 得到不同向量，
- 非法张量被拒绝，
- 触发的证据是精确帧。

```
the summary: 28 checks, 0 failure
```

---

## 8. 审核后的修正

规格书写完之后的独立审核，在代码里找到了四处问题，并已修复、已在板端复测：

| 问题 | 性质 | 修正 |
|---|---|---|
| `input_normalization` 默认 `scale = 1.0`，而节点历史默认 `1/255` | **行为回归**：未设置的既有部署输入被放大 255 倍 | 默认值改为 `{1/255, {0,0,0}, {1,1,1}}` |
| 多输入路径在输出类型不支持时返回**成功**并给出全零张量 | **错误答案**：零向量/class 0 是「看起来合法」的答案 | 返回失败并设置错误 |
| 证据取自「最后一次检测」，可能与事件帧不一致 | **证据错误** | 比较帧序号，不一致则不给图片 |
| `TensorInput::ElementType::Int32` 已声明，实际按 int64 绑定 | 名义支持的选项 | 删除该枚举值 |

另外删除了从未被读取的 `ModelConfig::text_max_tokens`。

---

## 公开接口汇总

| 文件 | 新增 |
| --- | --- |
| `vpsdk_types.h` | `OutputKind`、`Tensor`、`Normalization`、`TextGenerator`、`ImageBuffer`、`OnDemandResult::{kind,outputs,normalized,text}`、`TriggerConfig::capture_picture`、`TriggerEvent::picture` |
| `vpsdk_config.h` | `ModelConfig::{input_normalization,input_swap_rb,output_kind,normalize_output,text_generator,prompt_ids}` |
| `vpsdk_pipeline.h` | `TensorInput`、`Pipeline::run_on_demand_model(id, inputs)` |

`api.abi_visibility` 通过：每个新符号都经版本脚本导出，没有内部符号泄漏。

## 未做、以及原因

1. **VLM 的解码器**属于应用（见第 5 节）。
2. **文本塔的分词器**不在 SDK 里：应用给出 ids。一个 `cn_clip` 分词器是两万条的表，它属于知道该模型的应用。
3. **文本塔的 batch** 由模型文件钉死（npu 的 provider 拒绝动态 batch），因此一次运行只处理一个序列。
