# RiVision

**RiVision** 是一款基于 **RISC-V 边缘节点**的分布式智能视频内容分析系统，支持海量摄像头接入、实时目标检测、VLM 图像理解、混合搜索（全文 + 向量）和告警推理，全部在 SpacemiT K3（RISC-V）硬件上本地执行，显著降低 GPU 云服务成本与网络延迟。

---

## 核心特性

| 特性 | 说明 |
|------|------|
| **分布式边缘推理** | YOLO 目标检测、VLM 图像理解运行在 SpacemiT K3 NPU，无需上云 |
| **多协议视频接入** | GB28181（国标）、RTSP、ONVIF 设备自动发现 |
| **AI 标注直播流** | vision-taskd → RTSP 输出 → go2rtc 中继 → WebRTC / HLS / MSE 多协议播放 |
| **混合搜索** | FTS5 全文 + Qdrant 向量搜索，通过 RRF（Reciprocal Rank Fusion）融合多路结果 |
| **LLM 增强搜索** | Intent 解析、查询清理、结果摘要全部由本地 llama.cpp 模型驱动 |
| **联邦搜索** | Hub 聚合多个 Worker 的搜索结果，统一排序返回 |
| **实时告警引擎** | 规则引擎 + VLM 二次分析，支持多租户告警历史 |
| **节点编排** | Hub 管理 Worker 注册、心跳、状态上报、故障转移 |
| **多平台支持** | SpacemiT K3（RISC-V）为一级平台；x86_64 为hub的多平台方案 |
| **Vue 3 Web UI** | 摄像头管理、实时预览、智能搜索、告警面板全栈覆盖 |

---

## 系统架构

```
┌─────────────────────────────────────────────────────────────┐
│                    rivision_app_web (Vue 3 SPA)             │
│                   https://hub.local (Web UI)                │
└────────────────────────┬────────────────────────────────────┘
                         │ HTTP / WebSocket
┌────────────────────────▼────────────────────────────────────┐
│                         rivision_hub (Go)                   │
│  ┌──────────────┐  ┌─────────────┐  ┌──────────────────┐  │
│  │  hub_app     │  │  hub_ai (C++)│  │   hub_app.toml   │  │
│  │  HTTP/REST   │  │ llama-server │  │   hub_ai.yaml    │  │
│  │  Worker 管控  │  │  NPU LLM     │  │  config/prompts/ │  │
│  │  搜索聚合     │  │  VLM / Embed │  │                  │  │
│  └──────┬───────┘  └──────┬──────┘  └──────────────────┘  │
└─────────┼──────────────────┼────────────────────────────────┘
          │ HTTP REST         │ subprocess (llama-server)
          │ (Worker 管控)      │
          │                    │
┌─────────▼──────────────────▼────────────────────────────────┐
│              rivision_worker (Go, per camera cluster)         │
│  ┌────────────┐  ┌──────────┐  ┌──────────┐  ┌──────────┐ │
│  │ worker_app │  │ go2rtc   │  │  qdrant  │  │vision-   │ │
│  │ 流管理/告警 │  │ 媒体中继  │  │ 向量数据库│  │taskd     │ │
│  │ FTS5存储   │  │ WS/MSE   │  │          │  │(外部 DEB)│ │
│  └─────┬──────┘  └────┬─────┘  └────┬─────┘  └────┬─────┘ │
│        │               │              │              │       │
│        ▼               ▼              ▼              ▼       │
│  ┌────────────┐  ┌────────────┐  ┌────────────┐  ┌─────┐ │
│  │ SQLite FTS5│  │ RTSP/HLS/  │  │  Vector DB │  │ NPU  │ │
│  │ 检测事件持久│  │ WebRTC     │  │ 语义检索   │  │YOLO  │ │
│  └────────────┘  └────────────┘  └────────────┘  └─────┘ │
└──────────────────────────────────────────────────────────────┘
```

### Hub（rivision_hub / rivision_hub_x86）

| 组件 | 语言 | 说明 |
|------|------|------|
| `hub_app` | Go | HTTP/REST API、Worker 注册管理、联邦搜索聚合、告警持久化、LLM 代理 |
| `hub_ai` | C++ | llama-server 进程管理器，初始化 SpacemiT NPU CoreAllocator，启动并监控 llama-server 子进程，TCM 自动清理 |

### Worker（rivision_worker）

| 组件 | 说明 |
|------|------|
| `worker_app` | 视频源管理（GB28181 / RTSP / ONVIF）、告警引擎、SQLite FTS5 持久化、Qdrant 向量管理、WebSocket 连接 vision-taskd |
| `go2rtc` | 预编译媒体中继，支持 WebRTC / MSE / HLS / RTSP 等多协议拉流转发 |
| `qdrant` | 预编译向量数据库，提供语义检索能力 |
| `vision-taskd` | 外部 DEB 包，负责 K3 NPU 上的 YOLO 推理和 CV 任务调度 |

---

## 目录结构

```
rivision/
├── build/                    # 构建系统
│   ├── Makefile              # 主构建脚本（hub / worker / hub_x64 等目标）
│   └── templates/             # 部署包模板
│       ├── pack-hub.sh       # 打包 Hub 分发包
│       ├── pack-worker.sh     # 打包 Worker v3 分发包
│       ├── install-*.sh       # 安装脚本（支持增量校验和）
│       ├── uninstall-*.sh     # 卸载脚本
│       ├── sync-models.sh     # 模型文件同步脚本
│       ├── qdrant.yaml        # Qdrant 服务配置
│       └── *.service          # systemd 服务单元（hub-app / hub-ai / worker-app / qdrant）
│
├── scripts/                  # 开发辅助脚本
│   ├── setup-deps.sh         # 下载模型权重和测试视频
│   ├── setup-env.sh          # 开发环境变量初始化
│   └── pack_project.sh       # 项目打包脚本
│
├── src/
│   ├── rivision_hub/          # RISC-V Hub（SpacemiT K3，一级平台）
│   │   ├── hub_app/           # Go 管理平面（API / 存储 / 搜索 / LLM 代理）
│   │   ├── hub_ai/           # C++ llama-server 监督进程（SpacemiT NPU）
│   │   ├── config/           # hub_app.toml、hub_ai.yaml、prompts/
│   │   ├── models/           # LLM 模型文件（由 setup-deps.sh 下载）
│   │   ├── data/             # SQLite 数据库
│   │   └── Makefile
│   │
│   ├── rivision_hub_x86/     # x86_64 Hub（标准 llama.cpp，无 NPU）
│   │   ├── hub_app/          # 同上，Go 管理平面
│   │   ├── hub_ai/           # C++ llama-server（标准 llama.cpp）
│   │   ├── config/
│   │   ├── models/
│   │   └── Makefile
│   │
│   ├── rivision_worker/       # RISC-V Edge Worker（SpacemiT K3）
│   │   ├── worker_app/       # Go 边端应用（流管理 / 告警 / 搜索 / SQLite / Qdrant）
│   │   ├── config/           # worker_app.yaml
│   │   ├── third_party/
│   │   │   ├── go2rtc/      # 预编译 go2rtc（riscv64）
│   │   │   └── qdrant/       # qdrant（riscv64，由 setup-deps.sh 下载）
│   │   └── Makefile
│   │
│   └── rivision_app_web/     # Vue 3 SPA Web 管理界面
│       ├── src/              # Vue 组件、路由、状态管理
│       ├── public/           # 静态资源
│       ├── vite.config.ts
│       └── package.json
│
├── VERSION                   # 版本号
├── LICENSE                   # Apache License 2.0
├── NOTICE                    # 第三方版权声明
├── README.md                 # 本文件（中文）
└── README_en.md              # English version
```

---

## 快速开始

### 前置依赖

- **K3 开发/部署机**：SpacemiT AI SDK（llama.cpp / ONNX Runtime）、Go 1.25+（全仓统一）、CMake 3.16+、GCC 10+
- **x86_64 开发机**：Go 1.25+（全仓统一）、CMake 3.16+、GCC 10+
- **Hub 前端构建**：Node.js 22+ 与 npm（`make hub` 会调用 `npm install` / `npx vite build`；Vite 5 要求 Node ≥ 18）
- **通用**：Git、curl、systemd

### 1. 克隆仓库

```bash
git clone https://github.com/<org>/rivision.git
cd rivision
```

> 本仓库不再使用 git submodule：`tools/rivision_sim/` 下的第三方源码都直接入库，
> 无需 `git submodule update`。

### 2. 下载模型权重（K3 部署机）

```bash
# 仅 K3 执行: 下载 LLM、测试视频与二进制依赖 (go2rtc / qdrant)
#
# ★ --binaries 不能省略: build/Makefile 的 worker 目标要求 qdrant 已就位,
#   否则 make worker 会直接退出. qdrant 官方没有 riscv64 包, 若归档服务器
#   不可用, 请按 docs/qdrant-riscv64/BUILD_RISCV64.md 自行编译并放到
#   src/rivision_worker/third_party/qdrant/bin/qdrant.
./scripts/setup-deps.sh --models --videos --binaries

# 或 dry-run 预览下载内容
./scripts/setup-deps.sh --models --videos --binaries --dry-run
```

### 3. 构建 Hub（K3）

```bash
cd build
make hub                  # 编译 hub_app + hub_ai + web 并打包
```

### 4. 构建 Worker（K3）

```bash
cd build
make worker              # 编译 worker_app + 验证 go2rtc / qdrant 预编译包
```

### 5. 构建 x86_64 Hub（x86_64 主机）

x86 Hub 需要 `llama-server` 的 x86_64 二进制，它由 `src/rivision_hub_x86/hub_ai/third_party/llama.cpp` 编译而来，而该源码树不入库。首次构建前需要准备：

```bash
# 首次: 获取并编译 llama.cpp (仅需一次, 之后 make hub_x64 会复用)
# ★ 全部使用仓库根目录下的相对路径: 不要先 cd 进去, 否则下面 cd build 会进入 llama.cpp 的 build/.
mkdir -p src/rivision_hub_x86/hub_ai/third_party
git clone https://github.com/ggml-org/llama.cpp \
    src/rivision_hub_x86/hub_ai/third_party/llama.cpp
cmake -S src/rivision_hub_x86/hub_ai/third_party/llama.cpp \
      -B src/rivision_hub_x86/hub_ai/third_party/llama.cpp/build \
      -DCMAKE_BUILD_TYPE=Release -DLLAMA_BUILD_TESTS=OFF
cmake --build src/rivision_hub_x86/hub_ai/third_party/llama.cpp/build \
      -j$(nproc) --target llama-server
```

> 也可直接运行 `cd build && make llama-server-x64`：若源码树已存在，它会自动编译；缺失时打印同样的步骤。

```bash
cd build                 # 仓库根目录下的 build/
make hub_x64             # 仅 x86_64 可执行，构建 x86 Hub
```

> **注意**：非 x86_64 主机只能构建 riscv64 目标；x86_64 主机只能构建 x86_64 目标（`make` 会检查 `GOARCH` 并在跨架构时拒绝）。

### 6. 安装

**Hub：**

```bash
# K3 目标机，IP 为 192.168.1.100
# 分发包是目录 dist/rivision-hub/（不是压缩包）
ssh root@192.168.1.100 "mkdir -p /opt/rivision"
scp -r dist/rivision-hub root@192.168.1.100:/opt/rivision/
ssh root@192.168.1.100
cd /opt/rivision/rivision-hub
sudo ./install.sh                     # 包内入口脚本名为 install.sh
```

**Worker：**

```bash
# 需预先安装 vision-taskd（K3 平台 DEB 包）
apt install ./vision-taskd*.deb
# 分发包是目录 dist/rivision-worker/
ssh root@192.168.1.101 "mkdir -p /opt/rivision"
scp -r dist/rivision-worker root@192.168.1.101:/opt/rivision/
ssh root@192.168.1.101
cd /opt/rivision/rivision-worker
sudo ./install.sh                     # 包内入口脚本名为 install.sh
```

---

## 核心模块详解

### 搜索流水线

```
用户查询（自然语言）
    │
    ▼
Intent 解析（hub_ai LLM）→ 提取：时间范围 / 摄像头 ID / 目标类型 / 颜色 / 车型 / 位置
    │
    ├──► Worker 1: FTS5 全文搜索 ──► RRF 排名
    ├──► Worker 1: Qdrant 向量搜索 ──► RRF 排名
    ├──► Worker 2: FTS5 全文搜索 ──► RRF 排名
    └──► Worker 2: Qdrant 向量搜索 ──► RRF 排名
    │
    ▼
RRF Fusion（k=60）合并多路结果
    │
    ▼
结果摘要（hub_ai LLM）
    │
    ▼
返回给 Web UI（高亮轨迹 / 缩略图 / 摘要）
```

### 告警流水线

```
视频流 ──► vision-taskd（YOLO 推理）──► 告警规则匹配（worker_app/alert）
                                              │
                                    ┌──────────┴──────────┐
                                    ▼                     ▼
                              本地告警存储              上报 Hub
                              (SQLite FTS5)            (hub_app)
                                                               │
                                                               ▼
                                                         Web UI 告警面板
```

---

## 开发指南

### 目录约定

- `src/rivision_hub/` 和 `src/rivision_hub_x86/` 基本结构相同，K3 使用 SpacemiT fork 的 llama.cpp，x86 使用标准 llama.cpp。
- `third_party/` 下除 `mpp/`、`oatpp/`、`oatpp-websocket/` 外均被 `.gitignore` 排除，由 `setup-deps.sh` 管理。
  - `qdrant/bin/` 需执行 `./scripts/setup-deps.sh --binaries` 获取（约 121 MB，超过 GitHub 单文件限制），编译说明见 `docs/qdrant-riscv64/`。
  - `go2rtc/bin/` 已随仓库提供。

### 运行测试

```bash
# Hub 搜索单元测试
cd src/rivision_hub/hub_app
go test ./internal/search/...

# Worker 搜索单元测试
cd src/rivision_worker/worker_app
go test ./internal/search/...
```

---

## 版本历史

| 版本 | 说明 |
|------|------|
| 0.1.x | 当前活跃开发版本。架构：Hub + Worker 分离，vision-taskd 外部化，go2rtc 中继，Hub x86_64 支持 |

---

## 第三方依赖

| 组件 | 许可证 | 说明 |
|------|--------|------|
| llama.cpp | MIT | LLM / VLM 推理引擎 |
| ONNX Runtime | MIT | SpacemiT NPU 运行时 |
| Vue 3 | MIT | Web UI 框架 |
| Qdrant | Apache-2.0 | 向量数据库 |
| go2rtc | MIT | 媒体中继服务 |

完整版权声明见 `NOTICE`。

---

## 许可证

Apache License 2.0，详见 `LICENSE`。
