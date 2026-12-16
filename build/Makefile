# ============================================================
# rivision Build System
#
# 用法:  cd build && make <target>
#        make help    # 查看全部目标
# ============================================================

.DEFAULT_GOAL := help

# ============================================================
# 0. 元信息 (用 := 即时求值; ?= 允许外部覆盖)
# ============================================================
VERSION    ?= $(shell cat ../VERSION 2>/dev/null \
                || git describe --tags --always 2>/dev/null \
                || echo "1.0.0")
TIMESTAMP  := $(shell date +%Y%m%d-%H%M%S)
GIT_COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
GIT_BRANCH := $(shell git rev-parse --abbrev-ref HEAD 2>/dev/null || echo "unknown")
BUILD_USER := $(shell whoami)
BUILD_HOST := $(shell hostname -s 2>/dev/null || echo "unknown")

# ============================================================
# 0.5 修复源文件的未来 mtime (时钟漂移修复)
# ------------------------------------------------------------
# 背景: 用户通过 rsync / scp / 其它同步工具把源码从时钟超前的环境
#       (如 node3, 时钟比本机快数年) 拉到本地时, 部分文件的 mtime 被
#       保留为源端的"当前时间", 比本机时间超前 → 触发
#       "Warning: File 'xxx' has modification time N s in the future"
#       并可能导致 cmake 增量依赖判断异常。
#
# 策略: 每次 make 启动时, 扫描 src_dir 下所有文件, 凡 mtime 超过本机
#       当前时间的, 强制 touch 到本机当前时间。仅一次, 不递归触发。
# ============================================================
FIX_MTIME_DONE := $(CURDIR)/.fix-mtime.stamp
# 仅匹配常见源文件类型, 避免误 touch 二进制/产物.
#
# ★ 必须用延迟展开 (=) 而不是立即展开 (:=):
#   SRC_DIR / WORKER_THIRD_PARTY 等目录变量在本段之后才定义,
#   立即展开会把它们变成空串 ⇒ 只扫描了 build 目录, 却仍报告"正常".
FIX_MTIME_FIND = find $(SRC_DIR) $(CURDIR) $(WORKER_THIRD_PARTY) $(HUB_THIRD_PARTY) \
        \( -name '*.c' -o -name '*.cpp' -o -name '*.h' -o -name '*.go' \
           -o -name '*.yaml' -o -name '*.toml' -o -name '*.sh' \
           -o -name '*.txt' -o -name '*.json' -o -name 'Makefile' \
           -o -name 'CMakeLists.txt' \) \
        -type f -newermt "@$$NOW_EPOCH" 2>/dev/null

# ============================================================
# 1. 通用工具链
# ============================================================
# 自动探测 Go 路径: 优先 PATH 中的 go, 回退到常见安装位置
# 用户可通过命令行覆盖:  make worker GO=/custom/path/go
GO          := $(shell command -v go 2>/dev/null || which go 2>/dev/null || echo /usr/local/go/bin/go)
GO_DIR      := $(shell dirname $(GO) 2>/dev/null)
# ★ 全仓统一的 Go 版本: 所有 go.mod 均声明 go 1.25.0.
#
#   背景: 各模块曾分散声明 1.21 / 1.23 / 1.24 / 1.25, 在禁用工具链自动下载
#   (GOTOOLCHAIN=local) 或离线环境下, 版本检查会按目标不同而放行或拒绝,
#   行为难以预期. 现在统一为 1.25, 检查与 go.mod 保持一致.
GO_MIN_VER  ?= 1.25
GO_REQ_VER  := $(GO_MIN_VER)

export PATH := $(GO_DIR):$(PATH)
export GOPROXY   := https://goproxy.cn,https://proxy.golang.org,direct
export GONOSUMDB := *
export GOFLAGS   := -mod=mod

GOOS        ?= $(shell $(GO) env GOOS 2>/dev/null || echo linux)
GOARCH      ?= $(shell $(GO) env GOARCH 2>/dev/null || echo amd64)
GOARM       ?= $(shell $(GO) env GOARM 2>/dev/null || echo 7)
CGO_ENABLED ?= 1
CMAKE_BUILD_TYPE ?= Release

TARGET_ARCH ?= riscv64
# x86_64 友好的目标列表 (允许在 x86_64 主机上运行)
X86_ALLOWED_TARGETS := help clean clean-all clean-hub clean-worker clean-hub_x64 clean-hub_x86 fix-mtime
X86_ALLOWED_TARGETS += hub_x64 hub_x64_app hub_x64_ai dist-hub_x64 llama-server-x64
ifeq ($(CROSS_COMPILE),)
    ifneq ($(GOARCH),$(TARGET_ARCH))
        ifeq ($(shell uname -m),x86_64)
            # 仅在用户尝试编译时拒绝, 维护类目标和 hub_x64 系列目标放行
            MAKECMDGOALS ?=
            X86_ALLOWED := $(filter $(MAKECMDGOALS),$(X86_ALLOWED_TARGETS))
            ifneq ($(X86_ALLOWED),$(MAKECMDGOALS))
                ifneq ($(MAKECMDGOALS),)
                    $(error ❌ 目标架构必须为 $(TARGET_ARCH) (部署平台 SpacemiT K3 Chip). \
                    当前 GOARCH=$(GOARCH), 主机 uname -m=x86_64, 不匹配. \
                    请在 node3 上跑: ssh bianbu@node3 'cd ~/rivision/build && make $(MAKECMDGOALS)'. \
                    或显式声明 CROSS_COMPILE=1 (仅用于本机验证语法/格式, 产物不可部署). \
                    提示: hub_x64* 系列目标允许在 x86_64 主机上运行)
                endif
            endif
        endif
    endif
endif

# 链接器参数 (Go) — hub 和 worker 用同一份元信息即可
LDFLAGS_GO := -ldflags "-s -w \
	-X github.com/rivision/rivision_hub/hub_app/pkg/buildinfo.Version=$(VERSION) \
	-X github.com/rivision/rivision_hub/hub_app/pkg/buildinfo.GitCommit=$(GIT_COMMIT) \
	-X github.com/rivision/rivision_hub/hub_app/pkg/buildinfo.BuildTime=$(TIMESTAMP) \
	-X github.com/rivision/rivision_hub/hub_app/pkg/buildinfo.BuildFlags=-s-w"

# ★ Go 二进制只依赖源文件, 不依赖 VERSION.
#
#	后果: 已有产物时仅修改 ../VERSION (或传 VERSION=x.y.z) 不会触发重新链接,
#	但分发包按新版本命名 ⇒ 包名与 /health 报告的版本不一致.
#
#	修法: 把链接元信息写进 stamp 文件, 让二进制依赖它.
#	内容不变则不更新 stamp ⇒ 不会每次都重新链接.
#
#	注意: 不包含 TIMESTAMP —— 它每次 make 都不同, 会导致每次都重新链接.
#	BuildTime 反映的是二进制实际链接的时刻, 这本来就是它应有的语义.
GO_BUILD_META      := $(CURDIR)/.go-build-meta
GO_BUILD_META_VALS := $(VERSION)|$(GIT_COMMIT)

LDFLAGS_WORKER := -ldflags "-s -w \
	-X github.com/rivision/rivision_worker/worker_app/pkg/buildinfo.Version=$(VERSION) \
	-X github.com/rivision/rivision_worker/worker_app/pkg/buildinfo.GitCommit=$(GIT_COMMIT) \
	-X github.com/rivision/rivision_worker/worker_app/pkg/buildinfo.BuildTime=$(TIMESTAMP) \
	-X github.com/rivision/rivision_worker/worker_app/pkg/buildinfo.BuildFlags=-s-w"

# ============================================================
# 2. 根目录
# ============================================================
CURDIR   := $(shell pwd)
SRC_DIR  := $(CURDIR)/../src
TPL_DIR  := $(CURDIR)/templates
DIST_DIR := $(CURDIR)/dist

# ============================================================
# 3. Hub 路径 (所有 HUB_* 变量, 互不与 Worker 混用)
# ============================================================
HUB_DIR         := $(SRC_DIR)/rivision_hub
HUB_APP_DIR     := $(HUB_DIR)/hub_app
HUB_AI_DIR      := $(HUB_DIR)/hub_ai
HUB_MODELS_DIR  := $(HUB_DIR)/models
HUB_WEB_DIR     := $(SRC_DIR)/rivision_app_videochat

# Hub 三方依赖
HUB_LLAMA_DIR   := $(HUB_AI_DIR)/third_party/spacemit-llama.cpp
HUB_ORT_DIR     := $(HUB_AI_DIR)/third_party/spacemit-ort

# Hub 二进制产物路径
HUB_APP_BIN     := $(HUB_APP_DIR)/bin/hub_app
HUB_AI_BIN      := $(HUB_AI_DIR)/build/hub_ai
HUB_AI_BUILD    := $(HUB_AI_DIR)/build
HUB_AI_CONFIG   := $(HUB_DIR)/config/hub_ai.yaml

# Hub 分发包目录
HUB_PKG_NAME    := rivision-hub
HUB_PKG_DIR     := $(DIST_DIR)/$(HUB_PKG_NAME)

# ============================================================
# 3.5 Hub x86 (x64) 路径 — 基于 src/rivision_hub_x86
# ============================================================
HUB_X86_DIR         := $(SRC_DIR)/rivision_hub_x86
HUB_X86_APP_DIR     := $(HUB_X86_DIR)/hub_app
HUB_X86_AI_DIR      := $(HUB_X86_DIR)/hub_ai
HUB_X86_MODELS_DIR  := $(HUB_X86_DIR)/models

# x86 专用三方依赖: llama.cpp (已编译的 x64 版本)
HUB_X86_LLAMA_DIR   := $(HUB_X86_AI_DIR)/third_party/llama.cpp
HUB_X86_LLAMA_BUILD := $(HUB_X86_LLAMA_DIR)/build
HUB_X86_LLAMA_BIN   := $(HUB_X86_LLAMA_BUILD)/bin/llama-server

# x86 hub_ai 二进制产物路径
HUB_X86_APP_BIN     := $(HUB_X86_APP_DIR)/bin/hub_app
HUB_X86_AI_BIN      := $(HUB_X86_AI_DIR)/build/hub_ai
HUB_X86_AI_BUILD    := $(HUB_X86_AI_DIR)/build
HUB_X86_AI_CONFIG   := $(HUB_X86_AI_DIR)/config/hub_ai.yaml

# x86 分发包目录
HUB_X86_PKG_NAME    := rivision-hub-x86
HUB_X86_PKG_DIR     := $(DIST_DIR)/$(HUB_X86_PKG_NAME)

# ============================================================
# 4. Worker 路径 (所有 WORKER_* 变量)
# ============================================================
WORKER_DIR         := $(SRC_DIR)/rivision_worker
WORKER_APP_DIR     := $(WORKER_DIR)/worker_app
WORKER_MODELS_DIR  := $(WORKER_DIR)/models
WORKER_THIRD_PARTY := $(WORKER_DIR)/third_party

# Worker 三方依赖 (v2 简化为: go2rtc + qdrant 两个 prebuilt 二进制)
#   vision-taskd 不打包 — 通过 apt 从外部 DEB 安装
WORKER_GO2RTC_DIR  := $(WORKER_THIRD_PARTY)/go2rtc
WORKER_QDRANT_DIR  := $(WORKER_THIRD_PARTY)/qdrant

# Worker 二进制产物路径
# 命名说明: 二进制统一叫 worker_app (与 hub_app 对称, 与 v2 保持一致)
#   - src 入口目录是 cmd/main (Go 标准多入口布局)
#   - 但对外产物/部署/service/文档统一用 worker_app
WORKER_APP_BIN     := $(WORKER_APP_DIR)/bin/worker_app

# go2rtc + qdrant 路径 (v2 直接使用预编译的 RISC-V64 二进制)
WORKER_GO2RTC_BIN  := $(WORKER_GO2RTC_DIR)/bin/go2rtc
WORKER_QDRANT_BIN  := $(WORKER_QDRANT_DIR)/bin/qdrant

# Worker 分发包目录
WORKER_PKG_NAME    := rivision-worker
WORKER_PKG_DIR     := $(DIST_DIR)/$(WORKER_PKG_NAME)

# ============================================================
# 5. 增量扫描 — Make 级别追踪源文件变化
# ============================================================
HUB_APP_GO_FILES := $(shell [ -d $(HUB_APP_DIR) ] && cd $(HUB_APP_DIR) && \
    find . -type f \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' -o -name '*.toml' \) \
    2>/dev/null | sed 's|^\./|$(HUB_APP_DIR)/|' | tr '\n' ' ')

HUB_AI_SRC_FILES := $(shell [ -d $(HUB_AI_DIR) ] && \
    find $(HUB_AI_DIR) -type f \( -name '*.cpp' -o -name '*.c' -o -name '*.h' -o -name 'CMakeLists.txt' \) \
    2>/dev/null | tr '\n' ' ')

# x86 Hub 源文件扫描
HUB_X86_APP_GO_FILES := $(shell [ -d $(HUB_X86_APP_DIR) ] && cd $(HUB_X86_APP_DIR) && \
    find . -type f \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' -o -name '*.toml' \) \
    2>/dev/null | sed 's|^\./|$(HUB_X86_APP_DIR)/|' | tr '\n' ' ')

HUB_X86_AI_SRC_FILES := $(shell [ -d $(HUB_X86_AI_DIR) ] && \
    find $(HUB_X86_AI_DIR) -type f \( -name '*.cpp' -o -name '*.c' -o -name '*.h' -o -name 'CMakeLists.txt' \) \
    2>/dev/null | tr '\n' ' ')

WORKER_APP_GO_FILES := $(shell [ -d $(WORKER_APP_DIR) ] && cd $(WORKER_APP_DIR) && \
    find . -type f \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' -o -name '*.yaml' \) \
    2>/dev/null | sed 's|^\./|$(WORKER_APP_DIR)/|' | tr '\n' ' ')

# Web 前端源文件 (用于 web-copy 增量判断)
WEB_TS_FILES := $(shell [ -d $(HUB_WEB_DIR) ] && \
    find $(HUB_WEB_DIR) -type f \( -name '*.tsx' -o -name '*.ts' -o -name '*.jsx' -o -name '*.js' -o -name '*.css' \) \
    2>/dev/null | tr '\n' ' ')

# ============================================================
# 6. 颜色
# ============================================================
GREEN   := $(shell tput setaf 2 2>/dev/null || echo "")
YELLOW  := $(shell tput setaf 3 2>/dev/null || echo "")
RED     := $(shell tput setaf 1 2>/dev/null || echo "")
BLUE    := $(shell tput setaf 4 2>/dev/null || echo "")
MAGENTA := $(shell tput setaf 5 2>/dev/null || echo "")
CYAN    := $(shell tput setaf 6 2>/dev/null || echo "")
NC      := $(shell tput sgr0 2>/dev/null || echo "")

# ============================================================
# 6.5 Banner 模板 — 每个编译阶段顶部/底部显示一行框
# 设计: 固定 63 字符宽 (标准 80 列终端友好), 纯字符无 shell 调用
# 颜色按阶段区分:
#   - Hub 阶段     → CYAN
#   - Worker 阶段  → MAGENTA (蓝绿色)
#   - 成功收尾     → GREEN
#   - 失败         → RED
#   - 警告/跳过    → YELLOW
# ============================================================
BANNER_W      := 63
BANNER_LINE   := ───────────────────────────────────────────────────────────
BANNER_TOP    := ┌$(BANNER_LINE)┐
BANNER_BOT    := └$(BANNER_LINE)┘
BANNER_PIPE   := │

# banner-print: 输出一行 banner
#   $1 = 颜色代码 (空字符串表示不染色)
#   $2 = 行内容 (已包含图标/角色)
# 用法: $(call banner-print,$(CYAN),🔨 Hub     :: hub_app    (Go))
define banner-print
$(if $1,$(1))│  $(2)$(NC)
endef

# ============================================================
# 7. .PHONY 声明
# ============================================================
.PHONY: help check-env fix-mtime
.PHONY: hub hub_app hub_ai web web-copy web-copy-x86 dist-hub dist-hub_x64 clean-hub download-hub-assets
#
#  make hub_app    仅编译 hub_app (Go)
.PHONY: worker worker_app worker_ai worker_ai_vlm go2rtc dist-worker clean-worker
#
#  make hub_x64   仅编译 hub_x64 (x86_64)
.PHONY: hub_x64 hub_x64_app hub_x64_ai dist-hub_x64 clean-hub_x64
.PHONY: clean clean-all

# ============================================================
# help
# ============================================================
help:
	@printf '$(BLUE)╔════════════════════════════════════════════════════════════════╗\n'
	@printf '║  rivision 构建系统 (Hub + Worker)                         ║\n'
	@printf '╚════════════════════════════════════════════════════════════════╝$(NC)\n'
	@echo "  版本: $(VERSION)  平台: $(GOOS)/$(GOARCH)  时间: $(TIMESTAMP)"
	@echo ""
	@echo "  ── Hub ─────────────────────────────────────────────"
	@echo "    make hub         编译 + 打包 (hub_app + hub_ai)"
	@echo "    make hub_app     仅编译 hub_app (Go)"
	@echo "    make hub_ai      仅编译 hub_ai (C++)"
	@echo "    make web         安装 web 依赖 (npm install)"
	@echo ""
	@echo "  ── Hub x86_64 (x64) ───────────────────────────────────────"
	@echo "    make hub_x64        编译 + 打包 (hub_app + hub_ai + llama-server)"
	@echo "    make hub_x64_app    仅编译 hub_x64 hub_app (Go)"
	@echo "    make hub_x64_ai     仅编译 hub_x64 hub_ai (C++)"
	@echo "    make dist-hub_x64   编译 + 打包 x86 分发包"
	@echo ""
	@echo "  ── Worker v3 ───────────────────────────────────────────"
	@echo "    make worker      编译 + 打包 (worker_app + go2rtc + qdrant)"
	@echo "    make worker_app  仅编译 worker_app (Go)"
	@echo "    make go2rtc      验证 go2rtc 二进制 (RISC-V64 prebuilt)"
	@echo "    make qdrant      验证 qdrant 二进制"
	@echo ""
	@echo "  ── 清理 ────────────────────────────────────────────────"
	@echo "    make clean       清理编译产物 (hub + worker)"
	@echo "    make clean-all   清理一切 (bin + dist)"
	@echo "    make clean-hub_x64  清理 x86 产物"
	@echo ""
	@echo "  ── 维护 ────────────────────────────────────────────────"
	@echo "    make fix-mtime   修复源文件未来 mtime (时钟漂移同步修复)"
	@echo ""
	@echo "  ── 变量 ────────────────────────────────────────────────"
	@echo "    VERSION=v1.2.3   指定版本"
	@echo "    GOARCH=riscv64   目标架构 (riscv64/arm64/amd64)"
	@echo ""

# ============================================================
# 环境检查
# ============================================================
check-env: $(FIX_MTIME_DONE)
	@printf '$(BLUE)🔍 检查构建环境...$(NC)\n'
	@echo "  $(CYAN)→$(NC) GO=$(GO)"
	@GO_VER=$$($(GO) version 2>&1 | grep -oE 'go[0-9]+\.[0-9]+' | sed 's/^go//' | head -1); \
	if [ -z "$$GO_VER" ]; then \
		echo "  $(RED)❌$(NC) Go 未找到 (探测路径: $(GO))"; \
		echo "  $(YELLOW)💡$(NC) 请检查: which go | ls /usr/local/go/bin/go /usr/bin/go"; \
		echo "  $(YELLOW)💡$(NC) 或覆盖: make worker GO=/your/go/bin/go"; \
		exit 1; \
	elif [ $$(echo "$$GO_VER" | awk -F. '{printf "%d%03d", $$1, $$2}') -lt \
	       $$(echo "$(GO_REQ_VER)" | awk -F. '{printf "%d%03d", $$1, $$2}') ]; then \
		echo "  $(RED)❌$(NC) Go $$GO_VER 低于要求 $(GO_REQ_VER)"; \
		echo "  $(YELLOW)💡$(NC) 该版本的来源是构建目标对应的 go.mod 声明"; \
		echo "  $(YELLOW)💡$(NC) 请升级 Go, 或设置 GOTOOLCHAIN=auto 允许自动下载工具链"; \
		exit 1; \
	else \
		echo "  $(GREEN)✅$(NC) Go $$GO_VER (要求 ≥ $(strip $(GO_REQ_VER)))"; \
	fi
	@if command -v cmake >/dev/null 2>&1; then \
		echo "  $(GREEN)✅$(NC) CMake $$(cmake --version | head -1)"; \
	else \
		echo "  $(YELLOW)⚠️$(NC) cmake 未安装 (hub_ai 编译需要)"; \
	fi
	@echo ""

# 修复 mtime (一次性): 仅在 stamp 文件不存在时执行, 完成后 touch stamp
#
# ★ stamp 只在扫描/修复都成功后写入:
#   否则一次失败 (如目录暂不可读) 会被永久"记住", 后续 make 全部跳过修复,
#   未来 mtime 的告警又会回来.
$(FIX_MTIME_DONE):
	@printf '$(BLUE)🕐 修复源文件未来 mtime...$(NC)\n'
	@NOW_EPOCH=$$(date +%s); \
	FILES=$$($(FIX_MTIME_FIND)); \
	CNT=$$(printf '%s\n' "$$FILES" | grep -c . || true); \
	if [ "$$CNT" -gt 0 ]; then \
		printf '%s\n' "$$FILES" | while IFS= read -r f; do [ -n "$$f" ] && touch "$$f" || exit 1; done || exit 1; \
		echo "  $(YELLOW)⚠️$(NC) 已修正 $$CNT 个文件的 mtime (源端时钟漂移)"; \
	else \
		echo "  $(GREEN)✅$(NC) 源文件 mtime 正常"; \
	fi
	@touch "$@"

# ============================================================
# Hub 资产自动下载 (llama.cpp + LLM 模型)
# ============================================================
# 模型文件名 (可通过环境变量 MODEL_FILE 覆盖)
# 当前使用 Qwen3-0.6B-Q4_K_M.gguf (推荐) 或 Qwen3-0.6B-Q4_0.gguf (更小)
MODEL_FILE       ?= Qwen3-0.6B-Q4_K_M.gguf
MODEL_BASE_URL   = https://archive.spacemit.com/spacemit-ai/model_zoo/llm
LLAMA_REPO       = spacemit-com/llama.cpp
LLAMA_BASE_URL   = https://github.com/$(LLAMA_REPO)/releases/download
LLAMA_DEST_DIR   = $(HUB_AI_DIR)/third_party/spacemit-llama.cpp
MODEL_DEST_DIR   = $(HUB_MODELS_DIR)/llm
MODEL_DEST_FILE  = $(MODEL_DEST_DIR)/$(MODEL_FILE)

# 获取最新 llama.cpp 版本
LLAMA_VERSION    = $(shell curl -sL "https://api.github.com/repos/$(LLAMA_REPO)/releases/latest" 2>/dev/null | grep '"tag_name":' | sed -E 's/.*"([^"]+)".*/\1/' | tr -d 'v' || echo "0.2.0")

# 确定 llama.cpp 包名 (riscv64 通用版，不含 ohos)
# 格式: spacemit-llama.cpp.{arch}.{version}.tar.gz
LLAMA_ARCH_PKG   = riscv64
LLAMA_PKG_NAME   = spacemit-llama.cpp.$(LLAMA_ARCH_PKG).$(LLAMA_VERSION).tar.gz
LLAMA_DOWNLOAD_URL = $(LLAMA_BASE_URL)/v$(LLAMA_VERSION)/$(LLAMA_PKG_NAME)

download-hub-assets:
	@printf '$(YELLOW)🌐 检查 Hub 资产...$(NC)\n'
	@# 1) spacemit-llama.cpp (仅 riscv64)
	@if [ ! -d "$(LLAMA_DEST_DIR)/bin" ] || [ ! -d "$(LLAMA_DEST_DIR)/lib" ]; then \
		printf '  $(CYAN)→$(NC) 下载 spacemit-llama.cpp v$(LLAMA_VERSION) ($(LLAMA_ARCH_PKG))...\n'; \
		mkdir -p "$(LLAMA_DEST_DIR)"; \
		curl -fSL --progress-bar \
			"$(LLAMA_DOWNLOAD_URL)" \
			-o /tmp/$(LLAMA_PKG_NAME) \
		&& tar -xzf /tmp/$(LLAMA_PKG_NAME) -C "$(LLAMA_DEST_DIR)" --strip-components=1 \
		&& rm -f /tmp/$(LLAMA_PKG_NAME) \
		&& printf '  $(GREEN)✅$(NC) spacemit-llama.cpp 安装完成\n'; \
	else \
		printf '  $(GREEN)✅$(NC) spacemit-llama.cpp 已存在\n'; \
	fi
	@# 2) LLM 模型
	@if [ ! -f "$(MODEL_DEST_FILE)" ]; then \
		printf '  $(CYAN)→$(NC) 下载 LLM 模型 $(MODEL_FILE)...\n'; \
		mkdir -p "$(MODEL_DEST_DIR)"; \
		curl -fSL --progress-bar \
			"$(MODEL_BASE_URL)/$(MODEL_FILE)" \
			-o "$(MODEL_DEST_FILE)" \
		&& printf '  $(GREEN)✅$(NC) LLM 模型下载完成 ($(MODEL_FILE))\n'; \
	else \
		printf '  $(GREEN)✅$(NC) LLM 模型已存在 ($(MODEL_FILE))\n'; \
	fi
	@printf '\n'

# ============================================================
# Hub 编译
# ============================================================
hub_app: $(HUB_APP_BIN)
	@printf '$(GREEN)│  ✅ Hub     :: hub_app    完成$(NC)\n'
	@printf '$(GREEN)│     路径: $(HUB_APP_BIN)$(NC)\n'
	@if [ -f "$(HUB_APP_BIN)" ]; then printf '$(GREEN)│     大小: %s$(NC)\n' "$$(du -sh $(HUB_APP_BIN) | cut -f1)"; fi
	@echo "$(GREEN)└$(BANNER_LINE)┘$(NC)"

# Go 二进制的链接元信息 stamp: 仅在 VERSION / GIT_COMMIT 变化时更新 mtime.
#
# ★ 为什么用 shell 比较而不是直接写文件:
#   无条件的 `$(file >...)` 每次都会更新 mtime ⇒ 每次都重新链接.
$(GO_BUILD_META): FORCE
	@printf '%s\n' '$(GO_BUILD_META_VALS)' | cmp -s - $@ || \
		printf '%s\n' '$(GO_BUILD_META_VALS)' > $@

.PHONY: FORCE
FORCE:

$(HUB_APP_BIN): $(HUB_APP_GO_FILES) $(GO_BUILD_META)
	@echo "$(CYAN)$(BANNER_TOP)$(NC)"
	@echo "$(call banner-print,$(CYAN),🔨 Hub     :: hub_app    (Go))"
	@mkdir -p $(HUB_APP_DIR)/bin
	@cd $(HUB_APP_DIR) && \
		CGO_ENABLED=$(CGO_ENABLED) \
		GOARCH=$(GOARCH) GOOS=$(GOOS) \
		$(GO) build -v -tags 'sqlite_fts5' $(LDFLAGS_GO) -o $@ ./cmd/hub

hub_ai: $(HUB_AI_BIN)
	@printf '$(GREEN)│  ✅ Hub     :: hub_ai     完成$(NC)\n'
	@printf '$(GREEN)│     路径: $(HUB_AI_BIN)$(NC)\n'
	@if [ -f "$(HUB_AI_BIN)" ]; then printf '$(GREEN)│     大小: %s$(NC)\n' "$$(du -sh $(HUB_AI_BIN) | cut -f1)"; fi
	@echo "$(GREEN)└$(BANNER_LINE)┘$(NC)"

# cmake-stamp: 仅在 CMakeLists.txt mtime 更新时重新 configure
# 关键修复: 绝不在错误目录 touch .o 文件 — 之前会污染源时间戳
$(HUB_AI_BIN): $(HUB_AI_BUILD)/.cmake-stamp
	@echo "$(CYAN)$(BANNER_TOP)$(NC)"
	@echo "$(call banner-print,$(CYAN),🔨 Hub     :: hub_ai     (C++))"
	@cd $(HUB_AI_BUILD) && $(MAKE) -j$$(nproc)

$(HUB_AI_BUILD)/.cmake-stamp: $(HUB_AI_DIR)/CMakeLists.txt $(HUB_AI_CONFIG) $(HUB_AI_SRC_FILES) | $(HUB_AI_BUILD)
	@echo "$(call banner-print,$(YELLOW),⚙️        :: cmake configure)"
	@cd $(HUB_AI_BUILD) && rm -f CMakeCache.txt CMakeFiles/hub_ai.dir/flags.make 2>/dev/null || true
	cd $(HUB_AI_BUILD) && cmake .. \
		-DCMAKE_BUILD_TYPE=$(CMAKE_BUILD_TYPE) \
		-DCMAKE_EXPORT_COMPILE_COMMANDS=ON
	@touch "$@"

$(HUB_AI_BUILD):
	@mkdir -p $@

# ============================================================
# Web (Hub 专用)
# ============================================================
web:
	@if [ ! -d "$(HUB_WEB_DIR)" ]; then \
		echo "$(RED)❌ Web UI 目录不存在: $(HUB_WEB_DIR)$(NC)"; exit 1; \
	fi
	@echo "📦 安装 Web UI 依赖..."
	@cd $(HUB_WEB_DIR) && npm install --no-audit --no-fund
	@printf '$(GREEN)✅ 依赖安装完成$(NC)\n'

WEB_OUT_DIR := $(DIST_DIR)/$(HUB_PKG_NAME)/web
WEB_X86_OUT_DIR := $(DIST_DIR)/web-x86
WEB_STAMP   := $(CURDIR)/.web.stamp

# web-copy 默认拷贝到 RISC-V64 包目录 (向后兼容 make hub)
#
# ★ P2: 构建/复制失败必须中止打包.
#
#   修复前: `npx vite build 2>&1 | tail -5 || {...}`, 管道的退出状态是 tail 的,
#   Vite 失败也会被当成成功, 随后仍会复制上一次的 dist (甚至 cp 失败也被
#   后面的成功提示掩盖), 最终发出含旧页面或缺页面的包.
WEB_BUILD_LOG := $(CURDIR)/.web-build.log

# build_web 宏: 在 $(1) 目录构建, 日志写入 $(WEB_BUILD_LOG), 失败即 exit 1.
define build_web
	cd $(1) && npx vite build > $(WEB_BUILD_LOG) 2>&1 || { \
		echo "  $(RED)❌ Web 构建失败 ($(1))$(NC)"; \
		tail -20 $(WEB_BUILD_LOG); \
		exit 1; \
	}; \
	tail -5 $(WEB_BUILD_LOG); \
	if [ ! -d "$(1)/dist" ] || [ -z "$$(ls -A $(1)/dist 2>/dev/null)" ]; then \
		echo "  $(RED)❌ Web 构建产物为空: $(1)/dist$(NC)"; \
		exit 1; \
	fi
endef

web-copy: $(WEB_TS_FILES)
	@printf '$(BLUE)📦 构建 + 拷贝 web (增量)$(NC)\n'
	@if [ ! -d "$(HUB_WEB_DIR)" ]; then \
		echo "  $(YELLOW)⚠️  跳过 (Web 目录不存在)$(NC)"; \
	else \
		if [ ! -d "$(HUB_WEB_DIR)/node_modules" ]; then \
			echo "  $(YELLOW)⚠️  node_modules 不存在，先安装依赖...$(NC)"; \
			cd $(HUB_WEB_DIR) && npm install --no-audit --no-fund --ignore-scripts; \
		fi; \
		$(call build_web,$(HUB_WEB_DIR)); \
		mkdir -p $(WEB_OUT_DIR); \
		rm -rf $(WEB_OUT_DIR)/* 2>/dev/null || true; \
		cp -r $(HUB_WEB_DIR)/dist/* $(WEB_OUT_DIR)/ || { \
			echo "  $(RED)❌ Web 拷贝失败: $(HUB_WEB_DIR)/dist -> $(WEB_OUT_DIR)$(NC)"; exit 1; \
		}; \
		echo "  $(GREEN)✅ Web 拷贝完成:$(NC) $(WEB_OUT_DIR)"; \
	fi
	@touch $(WEB_STAMP)

# web-copy-x86: x86 专用, 拷贝到 x86 分发包目录
#
# ★ x86 分发包使用 rivision_app_web (管理端), 而不是 rivision_app_videochat.
#
#   原因: rivision_hub_x86 是较早的 Hub 实现, 只提供旧版
#     POST /api/v1/agent/chat, /api/v1/agent/stream,
#   没有 VideoChat 依赖的 POST /api/v1/chat, /api/v1/chat/cancel,
#   GET /api/v1/sessions, GET /api/v1/agents 等接口.
#   打包 VideoChat 会导致登录后发起对话、读取会话、加载 Agent 列表全部 404.
#   rivision_app_web 的路径集合与 x86 后端一致, 因此这里单独构建它.
#
#   (另一种修复方向是给 x86 Hub 补齐整套 chat/session/agent API,
#    但 x86 后端没有 chat engine / session manager / agent registry,
#    移植代价远大于选择匹配的前端.)
WEB_X86_SRC_DIR := $(SRC_DIR)/rivision_app_web
web-copy-x86:
	@printf '$(BLUE)📦 构建 web (x86 分发包) → $(HUB_X86_PKG_NAME) 使用 $(WEB_X86_SRC_DIR)$(NC)\n'
	@if [ ! -d "$(WEB_X86_SRC_DIR)" ]; then \
		echo "$(RED)❌ Web 目录不存在: $(WEB_X86_SRC_DIR)$(NC)"; exit 1; \
	fi; \
	if [ ! -d "$(WEB_X86_SRC_DIR)/node_modules" ]; then \
		echo "  $(YELLOW)⚠️  node_modules 不存在，先安装依赖...$(NC)"; \
		cd $(WEB_X86_SRC_DIR) && npm install --no-audit --no-fund --ignore-scripts; \
	fi; \
	$(call build_web,$(WEB_X86_SRC_DIR)); \
	mkdir -p $(WEB_X86_OUT_DIR); \
	rm -rf $(WEB_X86_OUT_DIR)/* 2>/dev/null || true; \
	cp -r $(WEB_X86_SRC_DIR)/dist/* $(WEB_X86_OUT_DIR)/ || { \
		echo "  $(RED)❌ Web 拷贝失败: $(WEB_X86_SRC_DIR)/dist -> $(WEB_X86_OUT_DIR)$(NC)"; exit 1; \
	}; \
	echo "  $(GREEN)✅ Web 拷贝完成:$(NC) $(WEB_X86_OUT_DIR) ($$(du -sh $(WEB_X86_OUT_DIR) | cut -f1), $$(find $(WEB_X86_OUT_DIR) -type f | wc -l) 个文件)"

# ============================================================
# Hub 打包 (顶级 + 独立)
# ============================================================
hub: dist-hub ## 编译 + 打包 hub 分发包

dist-hub: check-env download-hub-assets hub_app hub_ai web-copy
	@printf '$(BLUE)'
	@echo "  ╔═══════════════════════════════════════════════════════════════╗"
	@echo "  ║  📦 打包 hub 分发包                                     ║"
	@echo "  ╚═══════════════════════════════════════════════════════════════╝"
	@printf '$(NC)\n'
	@bash $(TPL_DIR)/pack-hub.sh \
		"$(HUB_PKG_DIR)" \
		"$(HUB_APP_BIN)" \
		"$(HUB_AI_BIN)" \
		"$(HUB_AI_CONFIG)" \
		"$(HUB_DIR)" \
		"$(HUB_AI_DIR)" \
		"$(HUB_LLAMA_DIR)" \
		"$(HUB_ORT_DIR)" \
		"$(TPL_DIR)" \
		"$(DIST_DIR)" \
		"$(HUB_MODELS_DIR)" \
		"$(HUB_PKG_NAME)" \
		"$(VERSION)" \
		"$(GIT_COMMIT)" \
		"$(TIMESTAMP)" \
		"$(BUILD_USER)" \
		"$(BUILD_HOST)" \
		"$(GOOS)" \
		"$(GOARCH)" \
		"$(TPL_DIR)/sync-models.sh" \
		"$(HUB_APP_DIR)"
	@printf '$(GREEN)✅ Hub 构建完成: $(HUB_PKG_DIR)/$(NC)\n'

# ============================================================
# Worker 编译
# ============================================================
worker_app: $(WORKER_APP_BIN)
	@printf '$(GREEN)│  ✅ Worker  :: worker_app 完成$(NC)\n'
	@printf '$(GREEN)│     路径: $(WORKER_APP_BIN)$(NC)\n'
	@if [ -f "$(WORKER_APP_BIN)" ]; then printf '$(GREEN)│     大小: %s$(NC)\n' "$$(du -sh $(WORKER_APP_BIN) | cut -f1)"; fi
	@echo "$(GREEN)└$(BANNER_LINE)┘$(NC)"

$(WORKER_APP_BIN): $(WORKER_APP_GO_FILES) $(GO_BUILD_META)
	@echo "$(MAGENTA)$(BANNER_TOP)$(NC)"
	@echo "$(call banner-print,$(MAGENTA),🔨 Worker  :: worker_app (Go))"
	@mkdir -p $(WORKER_APP_DIR)/bin
	@cd $(WORKER_APP_DIR) && \
		CGO_ENABLED=$(CGO_ENABLED) \
		GOARCH=$(GOARCH) GOOS=$(GOOS) \
		$(GO) build -tags 'sqlite_fts5' $(LDFLAGS_WORKER) -o $@ ./cmd

# go2rtc: 直接使用 prebuilt RISC-V64 二进制 (不再用 go build 编译)
go2rtc: $(WORKER_GO2RTC_BIN)
	@printf '$(GREEN)│  ✅ Worker  :: go2rtc     完成 (prebuilt)$(NC)\n'
	@printf '$(GREEN)│     路径: $(WORKER_GO2RTC_BIN)$(NC)\n'
	@if [ -f "$(WORKER_GO2RTC_BIN)" ]; then printf '$(GREEN)│     大小: %s$(NC)\n' "$$(du -sh $(WORKER_GO2RTC_BIN) | cut -f1)"; fi
	@echo "$(GREEN)└$(BANNER_LINE)┘$(NC)"

# 验证 prebuilt go2rtc 二进制
$(WORKER_GO2RTC_BIN):
	@echo "$(MAGENTA)$(BANNER_TOP)$(NC)"
	@echo "$(call banner-print,$(MAGENTA),🔍 Worker  :: go2rtc     (prebuilt verify))"
	@if [ ! -f "$(WORKER_GO2RTC_BIN)" ]; then \
		echo "  $(RED)❌ go2rtc prebuilt 二进制不存在: $(WORKER_GO2RTC_BIN)$(NC)"; \
		echo "  请将 RISC-V64 编译的 go2rtc 放入 third_party/go2rtc/bin/"; \
		exit 1; \
	fi
	@chmod +x $(WORKER_GO2RTC_BIN)
	@if file $(WORKER_GO2RTC_BIN) | grep -q "ELF"; then \
		echo "  $(GREEN)✅$(NC) go2rtc ELF 可执行文件就绪"; \
	else \
		echo "  $(YELLOW)⚠️$(NC) go2rtc 不是 ELF 格式, 请确认是 RISC-V64/Linux 二进制"; \
	fi

# qdrant: 向量数据库, 直接使用 prebuilt 二进制
qdrant: $(WORKER_QDRANT_BIN)
	@printf '$(GREEN)│  ✅ Worker  :: qdrant     完成 (prebuilt)$(NC)\n'
	@printf '$(GREEN)│     路径: $(WORKER_QDRANT_BIN)$(NC)\n'
	@if [ -f "$(WORKER_QDRANT_BIN)" ]; then printf '$(GREEN)│     大小: %s$(NC)\n' "$$(du -sh $(WORKER_QDRANT_BIN) | cut -f1)"; fi
	@echo "$(GREEN)└$(BANNER_LINE)┘$(NC)"

# 验证 prebuilt qdrant 二进制
$(WORKER_QDRANT_BIN):
	@echo "$(MAGENTA)$(BANNER_TOP)$(NC)"
	@echo "$(call banner-print,$(MAGENTA),🔍 Worker  :: qdrant     (prebuilt verify))"
	@if [ ! -f "$(WORKER_QDRANT_BIN)" ]; then \
		echo "  $(RED)❌ qdrant prebuilt 二进制不存在: $(WORKER_QDRANT_BIN)$(NC)"; \
		echo "  qdrant 官方未提供 riscv64 预编译包, 需在 RISC-V64 Linux 上自行编译"; \
		echo "  编译说明: docs/qdrant-riscv64/BUILD_RISCV64.md"; \
		echo "  或从归档服务器获取: ./scripts/setup-deps.sh --binaries"; \
		exit 1; \
	fi
	@chmod +x $(WORKER_QDRANT_BIN)
	@if file $(WORKER_QDRANT_BIN) | grep -q "ELF"; then \
		echo "  $(GREEN)✅$(NC) qdrant ELF 可执行文件就绪"; \
	else \
		echo "  $(YELLOW)⚠️$(NC) qdrant 不是 ELF 格式, 请确认是 RISC-V64/Linux 二进制"; \
	fi

# ============================================================
# Worker 打包 (顶级 + 独立)
#
# 别名关系 (2026-08-18 加注释):
#   make worker     = make dist-worker   (用户友好别名)
#   make dist-worker                      (规范名, 给自动化用)
# 两者执行等价, 都会调用 templates/pack-worker.sh
#
# 设计 (与 hub dist-hub 对齐, 2026-08-18 修复):
#   - 不使用 stamp 机制 (hub 段也是直接 bash, 不引入 stamp)
#   - 不在 Makefile 层做 WORKER_PKG_DIR 前置: pack-worker.sh 内部
#     已 mkdir -p (与 hub/pack-hub.sh 一致)
#   - worker 与 dist-worker 都收敛到同一条 bash 命令
#     用户每次都拿到全新分发包 (避免 stale .stamp)
# ============================================================
worker dist-worker: check-env worker_app go2rtc qdrant ## 编译 + 打包 worker 分发包
	@printf '$(BLUE)'
	@echo "  ╔═══════════════════════════════════════════════════════════════╗"
	@echo "  ║  📦 打包 worker 分发包                                   ║"
	@echo "  ╚═══════════════════════════════════════════════════════════════╝"
	@printf '$(NC)\n'
	@rm -rf $(WORKER_PKG_DIR)
	@mkdir -p $(WORKER_PKG_DIR)
	@bash $(TPL_DIR)/pack-worker.sh \
		"$(WORKER_PKG_DIR)" \
		"$(WORKER_APP_BIN)" \
		"$(WORKER_GO2RTC_BIN)" \
		"$(WORKER_QDRANT_BIN)" \
		"$(WORKER_DIR)" \
		"$(WORKER_APP_DIR)" \
		"$(TPL_DIR)" \
		"$(WORKER_MODELS_DIR)" \
		"$(WORKER_PKG_NAME)" \
		"$(VERSION)" \
		"$(GIT_COMMIT)" \
		"$(TIMESTAMP)" \
		"$(BUILD_USER)" \
		"$(BUILD_HOST)" \
		"$(GOOS)" \
		"$(GOARCH)"
	@printf '$(GREEN)✅ Worker 分发包完成: $(WORKER_PKG_DIR)/$(NC)\n'

# ============================================================
# Hub x86_64 (x64) 编译
#
# 说明:
#   - 基于 src/rivision_hub_x86
#   - hub_ai 需要 x64 版本的 llama-server
#   - llama-server 使用 third_party/llama.cpp/build/bin/llama-server (已编译)
#   - hub_ai 配置已禁用 SpacemiT 特定功能 (TCM, NPU 核心亲和性)
# ============================================================

# x64 配置: 强制 GOARCH=amd64
# 注意: hub_x64 目标允许 amd64 编译 (不同于 riscv64 部署目标的限制)
HUB_X64_GOARCH := amd64
HUB_X64_GOOS   := linux

hub_x64_app: $(HUB_X86_APP_BIN)
	@printf '$(GREEN)│  ✅ Hub x64 :: hub_app     完成$(NC)\n'
	@printf '$(GREEN)│     路径: $(HUB_X86_APP_BIN)$(NC)\n'
	@if [ -f "$(HUB_X86_APP_BIN)" ]; then printf '$(GREEN)│     大小: %s$(NC)\n' "$$(du -sh $(HUB_X86_APP_BIN) | cut -f1)"; fi
	@echo "$(GREEN)└$(BANNER_LINE)┘$(NC)"

$(HUB_X86_APP_BIN): $(HUB_X86_APP_GO_FILES) $(GO_BUILD_META)
	@echo "$(CYAN)$(BANNER_TOP)$(NC)"
	@echo "$(call banner-print,$(CYAN),🔨 Hub x64 :: hub_app     (Go amd64))"
	@mkdir -p $(HUB_X86_APP_DIR)/bin
	@cd $(HUB_X86_APP_DIR) && \
		CGO_ENABLED=$(CGO_ENABLED) \
		GOARCH=$(HUB_X64_GOARCH) GOOS=$(HUB_X64_GOOS) \
		$(GO) build -v -tags 'sqlite_fts5' $(LDFLAGS_GO) -o $@ ./cmd/hub

hub_x64_ai: $(HUB_X86_AI_BIN)
	@printf '$(GREEN)│  ✅ Hub x64 :: hub_ai      完成$(NC)\n'
	@printf '$(GREEN)│     路径: $(HUB_X86_AI_BIN)$(NC)\n'
	@if [ -f "$(HUB_X86_AI_BIN)" ]; then printf '$(GREEN)│     大小: %s$(NC)\n' "$$(du -sh $(HUB_X86_AI_BIN) | cut -f1)"; fi
	@echo "$(GREEN)└$(BANNER_LINE)┘$(NC)"

$(HUB_X86_AI_BIN): $(HUB_X86_AI_BUILD)/.cmake-stamp
	@echo "$(CYAN)$(BANNER_TOP)$(NC)"
	@echo "$(call banner-print,$(CYAN),🔨 Hub x64 :: hub_ai      (C++ x86_64))"
	@cd $(HUB_X86_AI_BUILD) && $(MAKE) -j$$(nproc)

$(HUB_X86_AI_BUILD)/.cmake-stamp: $(HUB_X86_AI_DIR)/CMakeLists.txt $(HUB_X86_AI_CONFIG) $(HUB_X86_AI_SRC_FILES) | $(HUB_X86_AI_BUILD)
	@echo "$(call banner-print,$(YELLOW),⚙️        :: cmake configure (x86_64))"
	@cd $(HUB_X86_AI_BUILD) && rm -f CMakeCache.txt CMakeFiles/hub_ai.dir/flags.make 2>/dev/null || true
	cd $(HUB_X86_AI_BUILD) && cmake .. \
		-DCMAKE_BUILD_TYPE=$(CMAKE_BUILD_TYPE) \
		-DCMAKE_EXPORT_COMPILE_COMMANDS=ON
	@touch "$@"

$(HUB_X86_AI_BUILD):
	@mkdir -p $@

# 验证 llama-server x64 二进制
llama-server-x64: $(HUB_X86_LLAMA_BIN)
	@printf '$(GREEN)│  ✅ Hub x64 :: llama-server (prebuilt x86_64)$(NC)\n'
	@printf '$(GREEN)│     路径: $(HUB_X86_LLAMA_BIN)$(NC)\n'
	@if [ -f "$(HUB_X86_LLAMA_BIN)" ]; then printf '$(GREEN)│     大小: %s$(NC)\n' "$$(du -sh $(HUB_X86_LLAMA_BIN) | cut -f1)"; fi
	@echo "$(GREEN)└$(BANNER_LINE)┘$(NC)"

# llama-server x64 二进制
#
# ★ P1: 全新检出时该文件不存在 (third_party/llama.cpp 不入库), 而 hub_x64
#   依赖它. 修复前只报 "请先编译 llama.cpp", 没有说明从哪来、放哪里.
#
#   现在:
#     1. 源码树存在 ⇒ 直接用 cmake 编译 (增量, 已编译过则秒过);
#     2. 源码树不存在 ⇒ 打印可直接照做的获取步骤后失败.
$(HUB_X86_LLAMA_BIN):
	@echo "$(MAGENTA)$(BANNER_TOP)$(NC)"
	@echo "$(call banner-print,$(MAGENTA),🔍 Hub x64 :: llama-server (x86_64))"
	@if [ ! -f "$(HUB_X86_LLAMA_BIN)" ] && [ -f "$(HUB_X86_LLAMA_DIR)/CMakeLists.txt" ]; then \
		echo "  $(CYAN)→$(NC) 从源码构建 llama-server: $(HUB_X86_LLAMA_DIR)"; \
		mkdir -p $(HUB_X86_LLAMA_BUILD); \
		cd $(HUB_X86_LLAMA_BUILD) && cmake .. -DCMAKE_BUILD_TYPE=$(CMAKE_BUILD_TYPE) -DLLAMA_BUILD_TESTS=OFF \
			|| { echo "  $(RED)❌ llama.cpp cmake 配置失败$(NC)"; exit 1; }; \
		cd $(HUB_X86_LLAMA_BUILD) && $(MAKE) -j$$(nproc) llama-server \
			|| { echo "  $(RED)❌ llama-server 编译失败$(NC)"; exit 1; }; \
	fi
	@if [ ! -f "$(HUB_X86_LLAMA_BIN)" ]; then \
		echo "  $(RED)❌ llama-server x86_64 二进制不存在: $(HUB_X86_LLAMA_BIN)$(NC)"; \
		echo "  请获取 llama.cpp 源码并放到该目录, 然后重跑 make hub_x64:"; \
		echo "    git clone https://github.com/ggml-org/llama.cpp $(HUB_X86_LLAMA_DIR)"; \
		echo "    cd $(HUB_X86_LLAMA_DIR) && cmake -B build -DCMAKE_BUILD_TYPE=$(CMAKE_BUILD_TYPE) -DLLAMA_BUILD_TESTS=OFF"; \
		echo "    cmake --build build -j\$$(nproc) --target llama-server"; \
		exit 1; \
	fi
	@ARCH=$$(file $(HUB_X86_LLAMA_BIN) | grep -oE 'x86-64|x86_64|amd64' || echo "unknown"); \
	echo "  $(GREEN)✅$(NC) llama-server 架构: $$ARCH"; \
	if file $(HUB_X86_LLAMA_BIN) | grep -q "ELF.*x86-64"; then \
		echo "  $(GREEN)✅$(NC) llama-server 是 x86_64 ELF 格式"; \
	else \
		echo "  $(YELLOW)⚠️$(NC) llama-server 不是 x86_64 格式"; \
	fi

# ============================================================
# Hub x86_64 打包
# ============================================================
hub_x64: check-env hub_x64_app hub_x64_ai llama-server-x64 web-copy-x86 dist-hub_x64
	@printf '$(GREEN)✅ Hub x86_64 构建完成: $(HUB_X86_PKG_DIR)/$(NC)\n'

dist-hub_x64: check-env hub_x64_app hub_x64_ai llama-server-x64 web-copy-x86
	@printf '$(BLUE)'
	@echo "  ╔═══════════════════════════════════════════════════════════════╗"
	@echo "  ║  📦 打包 hub x86_64 分发包                              ║"
	@echo "  ╚═══════════════════════════════════════════════════════════════╝"
	@printf '$(NC)\n'
	@rm -rf $(HUB_X86_PKG_DIR)

	# pack-hub.sh 已支持 x86 (路径探测 + 架构无关的步骤都用 [ -d ] 守卫)
	# HUB_LLAMA_BIN (参数 $22) 显式传入 build/bin/llama-server
	@bash $(TPL_DIR)/pack-hub.sh \
		"$(HUB_X86_PKG_DIR)" \
		"$(HUB_X86_APP_BIN)" \
		"$(HUB_X86_AI_BIN)" \
		"$(HUB_X86_AI_CONFIG)" \
		"$(HUB_X86_DIR)" \
		"$(HUB_X86_AI_DIR)" \
		"$(HUB_X86_LLAMA_DIR)" \
		"" \
		"$(TPL_DIR)" \
		"$(DIST_DIR)" \
		"$(HUB_X86_MODELS_DIR)" \
		"$(HUB_X86_PKG_NAME)" \
		"$(VERSION)" \
		"$(GIT_COMMIT)" \
		"$(TIMESTAMP)" \
		"$(BUILD_USER)" \
		"$(BUILD_HOST)" \
		"linux" \
		"amd64" \
		"$(TPL_DIR)/sync-models.sh" \
		"$(HUB_X86_APP_DIR)" \
		"$(HUB_X86_LLAMA_BIN)"

	# web-copy-x86 已在 WEB_X86_OUT_DIR 准备好, 这里只复制到最终目录
	@printf '$(BLUE)📦 拷贝 web → $(HUB_X86_PKG_NAME) (复用已构建 dist)$(NC)\n'
	@if [ ! -d "$(WEB_X86_OUT_DIR)" ] || [ -z "$$(ls -A $(WEB_X86_OUT_DIR) 2>/dev/null)" ]; then \
		echo "  $(YELLOW)⚠️  $(WEB_X86_OUT_DIR) 为空, 先 make web-copy 构建 web$(NC)"; \
	else \
		mkdir -p $(HUB_X86_PKG_DIR)/web; \
		rm -rf $(HUB_X86_PKG_DIR)/web/* 2>/dev/null || true; \
		cp -r $(WEB_X86_OUT_DIR)/* $(HUB_X86_PKG_DIR)/web/; \
		echo "  $(GREEN)✅ Web 拷贝完成:$(NC) $(HUB_X86_PKG_DIR)/web ($$(du -sh $(WEB_X86_OUT_DIR) | cut -f1), $$(find $(WEB_X86_OUT_DIR) -type f | wc -l) 个文件)"; \
	fi

	# x86 特定: 拷贝 spdlog (RISC-V64 不需要)
	@echo "  📦 [x86 特定] 拷贝 spdlog 第三方库..."
	@if [ -d "$(HUB_X86_AI_DIR)/third_party/spdlog" ]; then \
		mkdir -p $(HUB_X86_PKG_DIR)/third_party; \
		cp -r $(HUB_X86_AI_DIR)/third_party/spdlog $(HUB_X86_PKG_DIR)/third_party/ 2>/dev/null || true; \
	fi

	@echo ""
	@printf '$(GREEN)╔═══════════════════════════════════════════════════════════════╗\n'
	@printf '║  ✅ Hub x86_64 分发包完成                                         ║\n'
	@printf '╚═══════════════════════════════════════════════════════════════╝$(NC)\n'
	@echo ""
	@echo "  分发包: $(HUB_X86_PKG_DIR)"
	@echo "  启动方式:"
	@echo "    cd $(HUB_X86_PKG_DIR) && sudo ./install.sh"

# ============================================================
# 清理
# ============================================================
clean: clean-hub clean-worker

clean-hub:
	@printf '$(BLUE)🧹 清理 hub 产物...$(NC)\n'
	@rm -rf $(HUB_APP_DIR)/bin
	@rm -rf $(HUB_AI_BUILD)
	@rm -rf $(HUB_PKG_DIR)
	@printf '$(GREEN)✅ hub 清理完成$(NC)\n'

clean-hub_x86:
clean-hub_x64:
	@printf '$(BLUE)🧹 清理 hub x86_64 产物...$(NC)\n'
	@rm -rf $(HUB_X86_APP_DIR)/bin
	@rm -rf $(HUB_X86_AI_BUILD)
	@rm -rf $(HUB_X86_PKG_DIR)
	@printf '$(GREEN)✅ hub x86_64 清理完成$(NC)\n'

clean-worker:
	@printf '$(BLUE)🧹 清理 worker 产物...$(NC)\n'
	@rm -rf $(WORKER_APP_DIR)/bin
	@rm -rf $(WORKER_PKG_DIR)
	@printf '$(GREEN)✅ worker 清理完成$(NC)\n'

clean-all:
	@printf '$(BLUE)🧹 清理 build 全部产物...$(NC)\n'
	@rm -rf $(HUB_APP_DIR)/bin
	@rm -rf $(HUB_AI_BUILD)
	@rm -rf $(HUB_X86_APP_DIR)/bin
	@rm -rf $(HUB_X86_AI_BUILD)
	@rm -rf $(WORKER_APP_DIR)/bin
	@rm -rf $(DIST_DIR)
	@rm -f $(FIX_MTIME_DONE)
	@printf '$(GREEN)✅ build 全部清理完成$(NC)\n'

# ============================================================
# 维护: 修复未来 mtime (手动触发)
# ============================================================
fix-mtime: $(FIX_MTIME_DONE)
	@printf '$(GREEN)✅ mtime 修复完成$(NC)\n'
