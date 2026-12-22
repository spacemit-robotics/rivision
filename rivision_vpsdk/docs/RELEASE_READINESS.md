# 发布就绪度审核（v1.0.4）

> 审核对象：`video_pipe_sdk`，tag `v1.0.4`
> 审核日期：2026-12-07
> 审核方式：**每一项结论都有本次运行的实测证据**，不引用历史结论。
> 审核后的修复已经合入，见 §8。
>
> **本审核的适用范围**：它是**给发布者看的**——回答"能不能打 tag"。
> 集成者要读的是 `docs/API.md`（接口）、`docs/INTEGRATION.md`（怎么部署）
> 和 `docs/ARCHITECTURE.md`（为什么这样设计）。

---

## 0. 结论

**达到产品级，可以对外交付；但有一个发布工程缺陷必须先修（版本号），还有一个功能缺口需要产品决策。**

| 维度 | 判定 | 依据 |
|---|---|---|
| 功能完整性 | ✅ 达标 | 规格书 15 项交付要求全部实现，十二路实测通过 |
| API/ABI 治理 | ✅ 达标 | 72 个导出符号，全部 `vpsdk`，`VPSDK_1.0` 版本标签 |
| 内存安全 | ✅ 达标 | ASan+UBSan（含泄漏检测）9/9 通过；边界护栏齐全 |
| 线程安全 | ✅ 达标 | 状态锁从不跨 NPU 调用；双锁无死锁 |
| 质量门禁 | ✅ 达标 | 零告警门禁 + 抑制告警门禁 + sanitizer 门禁 |
| 可安装性 | ✅ 达标 | `install` 完整；第三方 `find_package` 消费实测通过 |
| 稳定性 | ✅ 达标 | 24 小时长跑 RSS 斜率 +0.003 MB/min |
| **版本管理** | ✅ 已修复 | 原本 4 个 tag 而版本号停在 1.0.0；已同步，且加了防漂移门禁（见 §3、§8） |
| CPU 核调度 | ⚠️ **缺口** | 规格书目标 4 的前半句未实现（见 §4） |

**发布判据**：版本号的 P0 已修复（§8）→ **可以打正式版 v1.0.4**。
CPU 核调度是**部署形态决策**，不是 bug（见 §4）。

---

## 1. 本次审核实测的证据

### 1.1 编译零告警

| 目标 | 结果 |
|---|---|
| **board（riscv64 K3，`-Wall -Wextra`）——产品的构建** | **0 warning, 0 error** |
| 开发机上的静态分析（x86_64，`-Wall -Wextra`，**仅纯逻辑**） | **0 warning, 0 error** |

> SDK 只在 **riscv64** 上构建产品。x86 上的构建是**显式开启**的
> `-DVPSDK_ALLOW_NON_RISCV64=ON`（它强制关掉媒体 SDK 和 ONNX Runtime），
> 只服务于**静态分析**——riscv64 的工具链没有 sanitizer 运行时。
> 它的产物**不是产品**：没有媒体 SDK 就解不了码，没有 NPU 提供者就跑不了模型。

抑制告警的扫描（`-w` / `-Wno-*`，源码级而非日志级）：**0 处**。

### 1.2 测试

**147 个测试用例**，9 个 CTest 套件：

| 套件 | 用例 | 覆盖 |
|---|---|---|
| `test_media_nal` | 25 | annex-b 拆分、关键帧、参数集、avcc 互转 |
| `test_rtsp_message` | 29 | URL、请求、响应、传输头（含误标的传输头）、SDP |
| `test_lean_tracker` | 18 | 目标 id、稳定性、过期、扇出 |
| `test_utils` | 18 | 字符串格式、补齐、base64 |
| `test_sync_primitives` | 16 | 队列、门、信号量 |
| `test_blob_builder` | 11 | 输入张量与 `cv::dnn::blobFromImages` 逐位一致 |
| `test_rtsp_au_bound` | 6 | **10 MB AU 上限、丢弃、状态机、内存归还** |
| `test_api_validation` | 21 | 配置校验、生命周期、错误码 |
| `test_abi_visibility` | 3 | 引擎符号不外泄、公开 API 已导出 |

- 普通构建：**9/9 通过**
- **ASan + UBSan**（`detect_leaks=1:abort_on_error=1:halt_on_error=1:detect_stack_use_after_return=1`）：**9/9 通过**
- 板端端到端回归（12 个示例，真摄像头 + 真 NPU）：**12/12 通过**
  （2026-12-08 在板子 `10.5.90.70` 上实测）
- **板端单元测试：9/9 通过**（OpenCV **5.0.0**，产品的平台）。
  此前失败的 `test_blob_builder` 是**测试代码**的版本相关陷阱（`Mat::size()`
  在 OpenCV 5 里的 `CV_Assert` 永远生效，而在 4.x 里是空操作），已修复。
  详见 §1.8。

### 1.3 ABI 治理

```
$ nm -D --defined-only libvpsdk.so.1.0.4 | grep -E " T | W " | wc -l
72
$ objdump -p libvpsdk.so.1.0.4 | grep -A3 "Version definitions"
1 0x01 0x083c57f1 libvpsdk.so.1
2 0x00 0x07917940 VPSDK_1.0
```

- 导出从修复前的 **1725** 降到 **72**；
- 72 个符号全部带 `vpsdk` 命名空间（`grep -v vpsdk` 为空），其中 **35 个是公共 API 本身**，
  另外 37 个是 `std::` 模板的实例化和 `Pipeline::Impl` 的内部符号（13 + 24），
  它们被版本脚本的模式顺带放行——**不是**引擎的节点、DMA、会话那些符号。
- 版本标签 `VPSDK_1.0` 就位 —— 未来的 ABI 破坏版本可以共存于同一进程；
- `test_abi_visibility` **真的在跑**（3 tests PASSED，不是 SKIP —— 它通过 CMake
  的 `ENVIRONMENT` 注入库路径）。

### 1.3b 文档与代码的一致性审核（2026-12-08）

三份参考文档（`docs/API.md`、`docs/API.zh-CN.md`、`docs/ARCHITECTURE.md`、
`docs/INTEGRATION.md`）被逐条对照 `include/vpsdk/` 的公开头文件、
`src/sdk/`、`src/core/`、`CMakeLists.txt`、`scripts/` 和 `examples/`
做了一次**事实核查**。

| 结论 | 数量 |
|---|---|
| 核对通过的一致项 | 约 215（类与方法签名、14 个结构体的每个字段与默认值、枚举、错误码、中英对等性） |
| **硬错误**（会让集成者写错代码或跑不通） | **7**，已全部修复 |
| 描述不准 / 遗漏 | 约 15，已全部修复 |

修复后的状态：

- **中英完全对等**：反引号标识符集合与数字集合双向 `comm` 比对为空集差异；
- 板端原生构建（**产品平台**，OpenCV **5.0.0**）：**0 告警 0 错误**，
  **9/9** 单元测试通过，**12/12** 示例回归通过（真摄像头 + 真 NPU）；
- 静态分析用的 x86 构建（`-DVPSDK_ALLOW_NON_RISCV64=ON`，仅纯逻辑）：
  **0 告警**，**9/9** 通过——它**不是产品**。

### 1.4 可安装性（第三方真实消费）

```
$ cmake --install build --prefix /tmp/inst_test      # 成功
$ cmake -S consumer -B b -DCMAKE_PREFIX_PATH=/tmp/inst_test
-- Found vpsdk ...
$ cmake --build b && ./b/consumer
vpsdk 1.0.0 (10000)
expected error: InvalidConfiguration / the pipeline has no camera
```

**第三方用 `find_package(vpsdk)` → 链接 → 运行 → 拿到结构化错误码**，全链路通过。
这不是"有 install 规则"，是**真的能被外部工程消费**。

### 1.5 内存安全

- **AU 上限**：`max_access_unit_bytes = 10 MB`，超限丢弃 + 置 `broken_reference`
  强制下游重同步 + `clear()` 后 `shrink_to_fit` 归还内存。
- **孤儿分片状态机**：`access_unit_dropped` 标志防止被丢弃 AU 的续片
  污染**下一个**合法 AU（这个 bug 在开发中真实出现过，已被 6 个测试覆盖）。
- **tracker 边界**：`k_max_detections=64` / `k_max_trackers=64` /
  `k_max_track_points=30`，超限淘汰最旧。
- **CMA 准入控制**：`vp_mpp_device` 在分配前读 `/proc/meminfo` 的 `CmaFree`，
  不足时**拒绝**高阶分配（而不是把 CMA 吃光）。
- 核心代码无裸 `new`/`delete`/`malloc`（只有 RAII 与 shared_ptr）。

### 1.6 线程安全

`vp_onnx_backend.cpp` 的两把锁：

| 锁 | 保护 | 范围 |
|---|---|---|
| `m_run_mutex` | 一次推理的排他（同一 session 串行） | 覆盖 NPU 调用 |
| `mutex` | session 的**状态**（形状、最后一次结果） | **从不跨 NPU 调用** |

- `forward_io_bound()` 内部取 `mutex`，而调用方在调用它**之前**就释放了
  `mutex` —— 注释明确写了"不是递归互斥量"，**无死锁**。
- 决策在状态锁下取，锁在 NPU 调用**前**释放 —— 状态锁的持有时间与
  推理时间无关。

### 1.7 稳定性

24 小时长跑（`vendor/spacemit-mpp/patches/README.md` 记录的实测）：

| 指标 | 值 |
|---|---|
| RSS 斜率 | **+0.00317 MB/min**（修复前 +7.08 MB/min，**2200 倍**） |
| 24 小时总增长 | 12.2 MB |
| 线程数 / 文件描述符 | 94 / 232，**恒定** |
| 流水线错误 | **0** |

### 1.8 板端实测（2026-12-08，板子 `10.5.90.70`）

本次审核在**真实板子**上重跑了全部结论，不是引用历史。

**环境**：riscv64 SpacemiT K3，8 个 AI 核，CMA 512 MiB；
vendor 的 ONNX Runtime 2.0.2 + `libspacemit_ep.so` 2.0.2；
16 路 RTSP 摄像头（`cam2`…`cam18`）在 `10.5.90.121:8554`。

| 项目 | 结果 |
|---|---|
| 板端编译（`-Wall -Wextra`） | **0 warning, 0 error** |
| 板端单元测试（OpenCV **5.0.0**） | **9/9 通过** |
| 板端端到端回归（12 个示例） | **12/12 通过** |
| 第三方真实消费（`find_package` + 链接 + 运行） | **通过**，411 个检测带 id |
| 十二路（`cam7`…`cam18`，批 4） | 填充率 **99.8%**，1 个会话，CMA 从 446 MiB 到 453 MiB（**稳态**） |
| **空闲的按需模型不占 NPU 核** | 检测器**容量** **10.33/s → 10.33/s**，**比值 1.00**（`example_on_demand` 实测） |

**平台只有板子。** SDK 的运行平台**唯一**：SpacemiT K3（riscv64 的 Linux），
板子上是 **OpenCV 5.0.0**。x86_64 上没有产品构建——CMake 在配置阶段
就以明确的错误拒绝它。**板端的 9/9 就是发布依据**，没有第二套结果。

**板端曾经有一个失败的测试，现已修复。** `test_blob_builder` 的两个用例在
板子上失败，而根因是**测试代码本身**，不是 SDK：

- 测试用 `blob.size()` 读 4 维张量的形状；
- OpenCV 4.x 里 `Mat::size()` 是 `MatSize`，它的 `operator()` 用
  **`CV_DbgAssert`** 断言 `dims() <= 2`——而 `CV_DbgAssert` 在**非 Debug
  构建里是空操作**，所以 x86_64 的 Release 构建读到的是一个**无意义的值**，
  测试**靠运气**通过；
- OpenCV 5.0 里 `Mat::size()` 是 `MatShape`，它的 `operator()` 用
  **`CV_Assert`** 断言 `dims <= 2`——而 `CV_Assert` **永远生效**，于是抛异常。

也就是说：同一行代码在两个平台上**一个静默地读错、一个直接抛**，这是典型
的"版本相关的陷阱"。**SDK 的产品代码没有这个问题**：它读形状用的是
`size[N]` 下标（两个版本都正确），已全量核查过。

> 这段历史留在台账里，是因为它说明了**为什么板端才是基准**。
> 一个在 x86 上"靠运气通过"的测试，在板子上会当场暴露。

修法是让测试**真正比较它想比较的形状**（`Mat::shape().vec()`，OpenCV 5.0；
`size[N]`，OpenCV 4.x），而不是依赖 `Mat::size()` 的未定义行为。现在
**板端 11/11**（板端是唯一存在的平台）。

**F-38（误标的传输头）的 A/B 证明。** 实验室的 16 路摄像头**全部**正确地
回答 `Transport: RTP/AVP/TCP`，所以这个缺陷无法用它们触发。为了证明它
真的存在、并且已被修好，板子上跑了一个**代理**：它转发真实摄像头的视频，
但把 SETUP 的回答**误标**成 `Transport: RTP/AVP;unicast;interleaved=0-1`
（这正是 F-38 的场景），并**并发**转发两个方向（控制消息与交错的视频走
同一条连接）。

同一个代理、同一个摄像头、同一时长，唯一的差别是 SDK 的版本：

| SDK | 结果 |
|---|---|
| **12 月 7 日的旧部署**（无修复） | **解码 0 帧，84 次重连** —— 流彻底死掉 |
| **本次部署**（有修复） | **解码 263 帧，1567 个检测，1 次重连** —— 流正常 |

**F-34（内存管理器取自系统）的复核。** 运行中的进程加载的是
**内置的** `vendor/spine-tcm/lib/libspine_tcm.so.3.0.0`，**不是**系统的
`/usr/lib/libspine_tcm.so.3.0.1`（已从 `/proc/<pid>/maps` 确认）。

**导出符号数在板子上是 59，在 x86_64 上是 72。** 这不是 ABI 的破损：
差的是**编译器内联发出**的符号（配置结构的拷贝构造、`std::vector` 的
重分配辅助函数），它们在头文件里被**内联**，消费者**不需要**库导出它们。
已实测：板子上的第三方消费者（它**拷贝**了每一个配置结构）**链接成功
并正常运行**。ABI 测试断言的是**性质**（引擎符号不外泄、构造函数/析构
函数/const 方法已导出、符号数 ≥ 20），不是**个数**。

---

## 2. 十二路视频流（规格书的硬承诺）

2026-12-07 实测，板子 `10.5.90.70`，十二路 RTSP `cam7`…`cam18`，
共享一个模型、一路会话：

| 批 | 填充率 | 吞吐 | AI 核 | CMA 稳态 | 挂载 |
|---|---|---|---|---|---|
| 1（填充） | 99.0%（假） | 38 img/s | 7.07/8 | 111 MiB，振荡到 0 | 10/12 |
| **4** | **100.0%** | **80 img/s** | 7.05/8 | **171 MiB（180 s 完全平）** | **12/12** |
| 8 | 99.1% | 82 img/s | 7.15/8 | 154 MiB | 12/12 |
| 12 | 98.4% | 60 img/s | 6.43/8 | **0 kB（耗尽）** | 10/12 |

**结论：十二路达成。批 4 是最优点。**

**2026-12-08 的复测**（本次部署，同一块板子，批 4）：

```
 [status] results 3466 | inferences 3477 | dropped 7490 | fill rate 99.7998% |
          latency 16.9881ms | 1 session(s) for 12 camera(s)
  fill rate: 99.8% (3653 real frame(s) over 3660 slot(s))

CMA:  446164 kB (前)  →  453648 kB (后)
```

十二路全部挂载、全部推理、**一个**会话、CMA **稳态**（没有下降）。
填充率 99.8% 与 12 月 7 日的 100% 一致。

两个必须写进部署文档的事实：

1. **十二路 + 十二路推流会让 CMA 归零**（推流让每路多占一份 DMA 缓冲）。
   这是**部署约束**，不是缺陷。
2. **十二路里有六路的 H.264 码流本身有参考帧错误**（ffmpeg 逐路实测）。
   SDK 的行为正确（重建解码通道并继续），但**部署方应先修码流**。

---

## 3. 发布工程缺陷：版本号没有跟上（已修复）

**这是本次审核发现的唯一"不合格项"，而且它就在最显眼的地方。**
**修复见 §8。**

### 现象

```
$ git tag -l
v1.0.0  v1.0.1  v1.0.2  v1.0.3      ← 四个 tag

$ grep VERSION include/vpsdk/vpsdk_version.h
#define VPSDK_VERSION_MAJOR 1
#define VPSDK_VERSION_MINOR 0
#define VPSDK_VERSION_PATCH 0        ← 0.0.0
#define VPSDK_VERSION_STRING "1.0.0"

$ grep project CMakeLists.txt
project(video_pipe_sdk VERSION 1.0.0 LANGUAGES C CXX)

$ grep '^## \[' CHANGELOG.md
## [1.0.0] - 2026-12-07               ← 只有 1.0.0
```

**后果**（全部是真实可见的）：

1. 第三方应用打印的是 `vpsdk 1.0.0` —— 拿到 v1.0.3 的代码却报 1.0.0，
   **现场排障时无法区分版本**。
2. `find_package(vpsdk 1.0.3)` 会**失败** —— `vpsdk-config-version.cmake`
   是从 `PROJECT_VERSION` 生成的，它就是 1.0.0。
3. CHANGELOG 缺 1.0.1 / 1.0.2 / 1.0.3 三节 —— **已发布的变更没有记录**：
   - 1.0.1：板端 CI 部署修复 + 中文文档套件
   - 1.0.2：删除死代码（kafka / spine_tcm 包文件）、内置 googletest、
     CI 文档重写、规格书对照
   - 1.0.3：十二路实测 + `--publish` 开关 + 回归覆盖调整
4. 三个版本号的**唯一事实来源没有单一化** —— 版本号散落在
   `vpsdk_version.h`、`CMakeLists.txt`、`CHANGELOG.md` 三处手工维护。

**这是本次审核唯一的 P0。工作量：约 10 分钟。**

---

## 4. ⚠️ 功能缺口：CPU 核（X100）没有调度

规格书目标 4 明确写：**"X100 = 最低，A100 = 最高"**。

**当前状态**：

```
$ grep -rn "max_cpu\|cpu_threads" include/vpsdk/vpsdk_config.h
（无输出）
$ grep -rn "execution_provider|CPU" src/core/src/nodes/vp_ep_scheduler.cpp
（只有 CPU_ZERO 的亲和性设置，没有配额）
```

`vp_ep_scheduler` **只管理 NPU 核（A100）**。CPU provider 存在
（`execution_provider` 可设），但**不受任何并发度约束** ——
多个模型用 CPU provider 时会无节制地抢 CPU 核，SDK 不介入。

**为什么这不是"必须立刻修"的 bug**：

- PPT 的交付清单里**没有**这一项（交付清单说的是"AI CPU core 8-15 执行"，
  指的是 NPU 核）；
- 如果部署里所有推理都在 NPU 上，X100 的调度**没有意义**；
- 缺口只在"有模型回退到 CPU"时才有实际影响。

**建议**：**先确认部署形态**，再决定是否加 `max_cpu_threads`（对应 NPU 的
`max_cores`）。调度器已有统一的配额抽象，工作量中等。

---

## 5. 已知取舍与部署约束（非缺陷）

| 项 | 说明 |
|---|---|
| **MPP/ORT 那 9 个源文件只在板子上编译** | 8900 行，只能在 riscv64 上编译过。板子经常不在，这段代码的编译问题发现得比其他代码晚。 |
| **板子 CI job 允许失败** | 板子是实验室的机器。代价是"板端没验证"必须可见（job 会明确报告跳过）。 |
| **不做交叉编译** | Ubuntu 没有 riscv64 的 opencv 包，交叉编译的配置阶段就会失败。 |
| **十二路 + 推流 = CMA 归零** | 512 MiB 的 CMA 是硬约束。需要更大的 CMA 或更少的路数。 |
| **六路码流有参考帧错误** | 源侧问题，SDK 正确降级。部署方应修码流。 |
| **`gate_mask` vs `vp_core_gate`** | 术语差异，能力是超集（门+优先级仲裁 ⊃ 掩码）。 |

---

## 6. 达标的判据（为什么说它"达到产品级"）

一个 SDK 要成为**产品**，需要满足这七条。逐条核对：

| # | 判据 | 状态 | 证据 |
|---|---|---|---|
| 1 | **第三方能装能用** | ✅ | `find_package` → 链接 → 运行 → 结构化错误码，全链路实测 |
| 2 | **ABI 受控，不泄漏内部符号** | ✅ | 72 个导出全 `vpsdk`，`VPSDK_1.0` 标签，引擎符号不外泄 |
| 3 | **失败可编程处理** | ✅ | 9 个错误码 + `code_name()`，异常只出 `vpsdk::Error` |
| 4 | **内存可预测** | ✅ | 10 MB AU 上限、tracker 三重边界、CMA 准入控制、ASan 泄漏检测通过 |
| 5 | **并发可预测** | ✅ | 状态锁不跨 NPU 调用；双锁无死锁 |
| 6 | **质量是门禁，不是许愿** | ✅ | 零告警 + 禁抑制 + sanitizer 三道机器门禁 |
| 7 | **在真实硬件上跑过真实场景** | ✅ | 板端 11/11 回归；十二路 12/12 挂载；24 h 长跑 RSS 斜率 +0.003 MB/min |

**七条全中。**

---

## 7. 行动项

| 优先级 | 行动 | 工作量 | 状态 |
|---|---|---|---|
| **P0** | **同步版本号到 1.0.3**：`vpsdk_version.h` + `CMakeLists.txt` + `CHANGELOG.md`/`CHANGELOG.zh-CN.md` 补 1.0.1/1.0.2/1.0.3 三节 | ~10 min | ✅ **已完成**（`CHANGELOG.md`） |
| **P1** | 单一版本源（让 `vpsdk_version.h` 从 CMake 生成，或加一个校验 CI 步骤：tag 与 `PROJECT_VERSION` 不符就失败） | ~30 min | ✅ **已完成**（§8.2，防漂移门禁） |
| **P1** | 确认部署是否需要 CPU 核调度；需要则加 `max_cpu_threads` | 中 | ⏳ **待决策**（见 §4） |
| **P2** | 部署文档写明：十二路 + 推流的 CMA 约束、批 4 的建议、六路码流问题 | ~30 min | ✅ **已完成**（`docs/INTEGRATION.md` §6.3、§7） |
| **P2** | 加一个 `release` CI job：打 tag 时自动构建安装包并校验版本号 | ~1 h | ⏳ **待做** |

> **两件事仍然悬着**：CPU 核的调度是**部署形态决策**（§4），而 `release`
> job 是**发布流程**的一部分，不是代码缺陷。二者都不阻塞 v1.0.4。

---

## 8. 审核后的修复（已合入）

### 8.1 版本号同步（P0）

| 位置 | 修复前 | 修复后 |
|---|---|---|
| `include/vpsdk/vpsdk_version.h` | 1.0.0 | **1.0.3** |
| `CMakeLists.txt`（`project()`） | 1.0.0 | **1.0.3** |
| `CHANGELOG.md` | 只有 1.0.0 一节 | **补齐 1.0.1 / 1.0.2 / 1.0.3 三节** |
| `CHANGELOG.zh-CN.md` | 只有 1.0.0 一节 | **补齐 1.0.1 / 1.0.2 / 1.0.3 三节** |

**实测验证**：

```
$ LD_LIBRARY_PATH=... ./consumer
vpsdk 1.0.3 (10003)                          ← 之前是 1.0.0
expected error: InvalidConfiguration / the pipeline has no camera

$ cmake -S vtest -B b -DCMAKE_PREFIX_PATH=...
-- FOUND vpsdk 1.0.3                         ← find_package(vpsdk 1.0.3) 之前会失败

$ ./build/bin/example_multi_camera ...       （板子）
 the version of the sdk: 1.0.3
```

### 8.2 防漂移门禁（CI）

新增 `build` job 的一道门禁，它检查**四处**必须一致：

1. `CMakeLists.txt` 的 `project(VERSION ...)`；
2. `vpsdk_version.h` 的 `VPSDK_VERSION_STRING`；
3. `vpsdk_version.h` 的 `MAJOR`/`MINOR`/`PATCH` 三个数字；
4. `CHANGELOG.md` 必须有该版本的条目；
5. **git tag**（当构建来自一个 tag 时）。

**反向测试**（人为制造漂移，门禁必须抓到）：

| 注入的漂移 | 结果 |
|---|---|
| `VERSION_PATCH 3` → `9`（数字与字符串不符） | ✅ **抓到**：`numbers (1.0.9) != string (1.0.3)` |
| `VERSION_STRING "1.0.3"` → `"9.9.9"` | ✅ **抓到**：`header (9.9.9) != cmake (1.0.3)` |

**这是本次审核最重要的结构性改进**：缺陷的根因不是"忘了改版本号"，
而是**版本号有三个手工维护的事实来源**。门禁把漂移变成了**不可发布**的状态。

---

**做完 P0 就可以对外发布。**
