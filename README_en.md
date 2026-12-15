# RiVision

**RiVision** is a distributed video AI system built on **RISC-V edge nodes**, supporting massive camera ingestion, real-time object detection, VLM image understanding, hybrid search (full-text + vector), and alert reasoning—all executing locally on SpacemiT K3 (RISC-V) hardware, dramatically reducing GPU cloud costs and network latency.

---

## Key Features

| Feature | Description |
|---------|-------------|
| **Distributed Edge Inference** | YOLO detection and VLM image understanding run on SpacemiT K3 NPU, no cloud required |
| **Multi-Protocol Video Ingestion** | GB28181 (national standard), RTSP, ONVIF device auto-discovery |
| **AI-Annotated Live Streaming** | vision-taskd → RTSP output → go2rtc relay → WebRTC / HLS / MSE playback |
| **Hybrid Search** | FTS5 full-text + Qdrant vector search combined via RRF (Reciprocal Rank Fusion) |
| **LLM-Enhanced Search** | Intent parsing, query cleaning, result summarization driven by local llama.cpp |
| **Federated Search** | Hub aggregates and re-ranks results from multiple Workers via RRF |
| **Real-time Alert Engine** | Rule-based alerting with VLM secondary analysis, multi-tenant alert history |
| **Node Orchestration** | Hub manages Worker registration, heartbeat, status reporting, and failover |
| **Multi-Platform Support** | SpacemiT K3 (RISC-V) as primary; x86_64 as multi-platform for hub |
| **Vue 3 Web UI** | Camera management, live preview, intelligent search, alert panel — full-stack |

---

## System Architecture

```
┌──────────────────────────────────────────────────────────────┐
│                   rivision_app_web (Vue 3 SPA)                │
│                  https://hub.local (Web UI)                  │
└─────────────────────────┬────────────────────────────────────┘
                          │ HTTP / WebSocket
┌─────────────────────────▼────────────────────────────────────┐
│                         rivision_hub (Go)                     │
│  ┌──────────────┐  ┌─────────────┐  ┌──────────────────────┐  │
│  │  hub_app     │  │  hub_ai (C++)│  │   hub_app.toml      │  │
│  │  HTTP/REST   │  │ llama-server │  │   hub_ai.yaml       │  │
│  │  Worker mgmt │  │  NPU LLM    │  │  config/prompts/    │  │
│  │  Search agg.  │  │  VLM/Embed │  │                      │  │
│  └──────┬───────┘  └──────┬──────┘  └──────────────────────┘  │
└──────────┼─────────────────┼─────────────────────────────────┘
          │ HTTP REST        │ subprocess (llama-server)
          │ (Worker mgmt)    │
          │                  │
┌─────────▼─────────────────▼──────────────────────────────────┐
│            rivision_worker (Go, per camera cluster)            │
│  ┌───────────┐  ┌──────────┐  ┌──────────┐  ┌─────────────┐ │
│  │ worker_app│  │  go2rtc  │  │  qdrant  │  │vision-taskd │ │
│  │ Stream /  │  │ Media    │  │ Vector   │  │ (external   │ │
│  │ Alert     │  │ Relay    │  │ DB       │  │  DEB)       │ │
│  │ FTS5      │  │ WS/MSE  │  │          │  │             │ │
│  └─────┬─────┘  └────┬─────┘  └────┬─────┘  └──────┬──────┘ │
│        │              │             │               │         │
│        ▼              ▼             ▼               ▼         │
│  ┌───────────┐  ┌────────────┐  ┌──────────┐  ┌────────┐   │
│  │ SQLite FTS5│  │ RTSP/HLS/ │  │ Vector DB│  │  NPU   │   │
│  │ Det. persist│  │ WebRTC   │  │ Semantic │  │  YOLO  │   │
│  └───────────┘  └────────────┘  └──────────┘  └────────┘   │
└───────────────────────────────────────────────────────────────┘
```

### Hub（rivision_hub / rivision_hub_x86）

| Component | Language | Description |
|-----------|----------|-------------|
| `hub_app` | Go | HTTP/REST API, Worker registry, federated search aggregation, alert persistence, LLM proxy |
| `hub_ai` | C++ | llama-server supervisor; initializes SpacemiT NPU CoreAllocator, spawns and monitors llama-server child process, TCM auto-clear |

### Worker（rivision_worker）

| Component | Description |
|-----------|-------------|
| `worker_app` | Video source management (GB28181 / RTSP / ONVIF), alert engine, SQLite FTS5 persistence, Qdrant vector management, WebSocket to vision-taskd |
| `go2rtc` | Prebuilt media relay, supports WebRTC / MSE / HLS / RTSP multi-protocol pull and forward |
| `qdrant` | Prebuilt vector database for semantic retrieval |
| `vision-taskd` | External DEB package responsible for YOLO inference and CV task scheduling on K3 NPU |

---

## Directory Structure

```
rivision/
├── build/                    # 构建系统
│   ├── Makefile              # 主构建脚本（hub / worker / hub_x64 等目标）
│   └── templates/             # 部署包模板
│       ├── pack-hub.sh       # Package Hub distribution
│       ├── pack-worker.sh     # Package Worker v3 distribution
│       ├── install-*.sh       # 安装脚本（支持增量校验和）
│       ├── uninstall-*.sh     # 卸载脚本
│       ├── sync-models.sh     # 模型文件同步脚本
│       ├── qdrant.yaml        # Qdrant service configuration
│       └── *.service          # systemd units (hub-app / hub-ai / worker-app / qdrant)
│
├── scripts/                  # Development helper scripts
│   ├── setup-deps.sh          # Download model weights and test videos
│   ├── setup-env.sh           # Development environment initialization
│   └── pack_project.sh        # Project packaging script
│
├── src/
│   ├── rivision_hub/          # RISC-V Hub (SpacemiT K3, primary platform)
│   │   ├── hub_app/           # Go management plane (API / storage / search / LLM proxy)
│   │   ├── hub_ai/           # C++ llama-server supervisor (SpacemiT NPU)
│   │   ├── config/           # hub_app.toml, hub_ai.yaml, prompts/
│   │   ├── models/           # LLM model files (downloaded by setup-deps.sh)
│   │   ├── data/             # SQLite database
│   │   └── Makefile
│   │
│   ├── rivision_hub_x86/     # x86_64 Hub (standard llama.cpp, no NPU)
│   │   ├── hub_app/          # Same Go management plane
│   │   ├── hub_ai/           # C++ llama-server (standard llama.cpp)
│   │   ├── config/
│   │   ├── models/
│   │   └── Makefile
│   │
│   ├── rivision_worker/       # RISC-V Edge Worker (SpacemiT K3)
│   │   ├── worker_app/       # Go edge application (stream / alert / search / SQLite / Qdrant)
│   │   ├── config/           # worker_app.yaml
│   │   ├── third_party/
│   │   │   ├── go2rtc/      # Prebuilt go2rtc (riscv64)
│   │   │   └── qdrant/       # qdrant (riscv64, fetched by setup-deps.sh)
│   │   └── Makefile
│   │
│   └── rivision_app_web/     # Vue 3 SPA web management interface
│       ├── src/              # Vue components, router, state management
│       ├── public/           # Static assets
│       ├── vite.config.ts
│       └── package.json
│    
├── VERSION                   # Version number
├── LICENSE                   # Apache License 2.0
├── NOTICE                    # Third-party copyright notices
├── README.md                 # This file (Chinese)
└── README_en.md              # English version
```

---

## Quick Start

### Prerequisites

- **K3 dev/deploy machine**: SpacemiT AI SDK (llama.cpp / ONNX Runtime), Go 1.25+ (unified across the repo), CMake 3.16+, GCC 10+
- **x86_64 dev machine**: Go 1.25+ (unified across the repo), CMake 3.16+, GCC 10+
- **Hub web build**: Node.js 22+ and npm (`make hub` runs `npm install` / `npx vite build`; Vite 5 requires Node ≥ 18)
- **General**: Git, curl, systemd

### 1. Clone the repository

```bash
git clone https://github.com/<org>/rivision.git
cd rivision
```

> This repository no longer uses git submodules: the third-party sources under
> `tools/rivision_sim/` are vendored directly, so no `git submodule update` is needed.

### 2. Download model weights (K3 deploy machine)

```bash
# Run on K3 only: downloads LLM models, test videos and binary deps (go2rtc / qdrant)
#
# --binaries is required: the worker target in build/Makefile needs qdrant present,
# otherwise it exits immediately. qdrant has no riscv64 release, so if the archive
# server is unavailable, build it per docs/qdrant-riscv64/BUILD_RISCV64.md and place
# it at src/rivision_worker/third_party/qdrant/bin/qdrant.
./scripts/setup-deps.sh --models --videos --binaries

# Dry-run to preview downloads
./scripts/setup-deps.sh --models --videos --binaries --dry-run
```

### 3. Build Hub (K3)

```bash
cd build
make hub                  # Compile hub_app + hub_ai + web and package
```

### 4. Build Worker (K3)

```bash
cd build
make worker              # Compile worker_app + verify go2rtc / qdrant prebuilt binaries
```

### 5. Build x86_64 Hub (x86_64 host)

The x86 Hub needs an x86_64 `llama-server` binary, built from `src/rivision_hub_x86/hub_ai/third_party/llama.cpp`, which is not checked in. Prepare it once before the first build:

```bash
# First time only: fetch and build llama.cpp (make hub_x64 reuses it afterwards)
# All paths are relative to the repo root: do not cd into llama.cpp first,
# otherwise the "cd build" below would enter llama.cpp's build directory.
mkdir -p src/rivision_hub_x86/hub_ai/third_party
git clone https://github.com/ggml-org/llama.cpp \
    src/rivision_hub_x86/hub_ai/third_party/llama.cpp
cmake -S src/rivision_hub_x86/hub_ai/third_party/llama.cpp \
      -B src/rivision_hub_x86/hub_ai/third_party/llama.cpp/build \
      -DCMAKE_BUILD_TYPE=Release -DLLAMA_BUILD_TESTS=OFF
cmake --build src/rivision_hub_x86/hub_ai/third_party/llama.cpp/build \
      -j$(nproc) --target llama-server
```

> Alternatively run `cd build && make llama-server-x64`: it compiles automatically when the source tree exists, and prints the same steps when it is missing.

```bash
cd build                 # the repo's build/ directory
make hub_x64             # Only executable on x86_64; builds x86 Hub
```

### 6. Install

**Hub:**

```bash
# K3 target, IP 192.168.1.100
# the package is the directory dist/rivision-hub/ (not a tarball)
ssh root@192.168.1.100 "mkdir -p /opt/rivision"
scp -r dist/rivision-hub root@192.168.1.100:/opt/rivision/
ssh root@192.168.1.100
cd /opt/rivision/rivision-hub
sudo ./install.sh                   # the entry script inside the package is install.sh
```

**Worker:**

```bash
# vision-taskd must be installed first (K3 platform DEB package)
apt install ./vision-taskd*.deb
# the package is the directory dist/rivision-worker/
ssh root@192.168.1.101 "mkdir -p /opt/rivision"
scp -r dist/rivision-worker root@192.168.1.101:/opt/rivision/
ssh root@192.168.1.101
cd /opt/rivision/rivision-worker
sudo ./install.sh                   # the entry script inside the package is install.sh
```

---

## Core Module Details

### Search Pipeline

```
User query (natural language)
    │
    ▼
Intent parsing (hub_ai LLM) → Extract: time range / camera ID / object type / color / vehicle type / location
    │
    ├──► Worker 1: FTS5 full-text search ──► RRF ranking
    ├──► Worker 1: Qdrant vector search ──► RRF ranking
    ├──► Worker 2: FTS5 full-text search ──► RRF ranking
    └──► Worker 2: Qdrant vector search ──► RRF ranking
    │
    ▼
RRF Fusion (k=60) merges ranked results from all Workers
    │
    ▼
Result summarization (hub_ai LLM)
    │
    ▼
Return to Web UI (highlighted trajectories / thumbnails / summary)
```

### Alert Pipeline

```
Video stream ──► vision-taskd (YOLO inference) ──► Alert rule matching (worker_app/alert)
                                              │
                                    ┌──────────┴──────────┐
                                    ▼                     ▼
                              Local alert storage      Report to Hub
                              (SQLite FTS5)           (hub_app)
                                                              │
                                                              ▼
                                                         Web UI alert panel
```

---

## Development Guide

### Directory Conventions

- `src/rivision_hub/` and `src/rivision_hub_x86/` share the same structure; K3 uses the SpacemiT fork of llama.cpp while x86 uses standard llama.cpp.
- `third_party/` is excluded by `.gitignore` except for `mpp/`, `oatpp/`, and `oatpp-websocket/`, which are managed by `setup-deps.sh`. `qdrant/bin/` is fetched via `./scripts/setup-deps.sh --binaries` (~121 MB, above GitHub file limit); see `docs/qdrant-riscv64/` for building it.

### Running Tests

```bash
# Hub search unit tests
cd src/rivision_hub/hub_app
go test ./internal/search/...

# Worker search unit tests
cd src/rivision_worker/worker_app
go test ./internal/search/...
```

---

## Version History

| Version | Description |
|---------|-------------|
| 0.1.x | Current active development. v3 architecture: Hub + Worker separation, vision-taskd externalized, go2rtc relay, Hub x86_64 support |

---

## Third-Party Dependencies

| Component | License | Description |
|-----------|---------|-------------|
| llama.cpp | MIT | LLM / VLM inference engine |
| ONNX Runtime | MIT | SpacemiT NPU runtime |
| Vue 3 | MIT | Web UI framework |
| Qdrant | Apache-2.0 | Vector database |
| go2rtc | MIT | Media relay service |

See `NOTICE` for the full copyright notice.

---

## License

Apache License 2.0. See `LICENSE`.
