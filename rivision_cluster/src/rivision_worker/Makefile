# ============================================================
# rivision_worker 顶层构建系统
#
# 构建目标:
#   worker_app — Go 管理面 (worker_app/bin/worker_app)
#   go2rtc     — prebuilt RISC-V64 二进制 (third_party/go2rtc/bin/go2rtc)
#   qdrant     — prebuilt RISC-V64 二进制 (third_party/qdrant/bin/qdrant)
#
# 用法:  cd src/rivision_worker && make <target>
#        make help              # 查看全部目标
# ============================================================

.PHONY: all build run test vet tidy fmt clean help
.PHONY: worker_app go2rtc qdrant

# 默认目标 = all (让 `make` 真正执行构建, 不是输出 help)
.DEFAULT_GOAL := all

# Go 环境探测
GO         := $(shell [ -x /usr/local/go/bin/go ] && echo /usr/local/go/bin/go \
                || command -v go 2>/dev/null || echo go)

# CGO: 1 (启用 sqlite_fts5 原生支持)
CGO_ENABLED ?= 1

# 目标平台检查 (与 build/Makefile 同等约束)
GOARCH      ?= $(shell $(GO) env GOARCH 2>/dev/null || echo amd64)
TARGET_ARCH ?= riscv64
ifeq ($(CROSS_COMPILE),)
    ifneq ($(GOARCH),$(TARGET_ARCH))
        ifeq ($(shell uname -m),x86_64)
            MAKECMDGOALS ?=
            ifneq ($(filter help clean fmt vet tidy test run,$(MAKECMDGOALS)),$(MAKECMDGOALS))
                $(error ❌ 目标架构必须为 $(TARGET_ARCH). \
                当前 GOARCH=$(GOARCH), 主机 uname -m=x86_64, 不匹配. \
                请在 node3 上跑, 或显式声明 CROSS_COMPILE=1)
            endif
        endif
    endif
endif

# 路径
CURDIR        := $(shell pwd)
WORKER_APP_DIR := $(CURDIR)/worker_app
WORKER_APP_BIN := $(WORKER_APP_DIR)/bin/worker_app
WORKER_APP_CONFIG := $(CURDIR)/config/worker.yaml

# prebuilt 二进制 (RISC-V64)
TP_DIR        := $(CURDIR)/third_party
GO2RTC_BIN    := $(TP_DIR)/go2rtc/bin/go2rtc
QDRANT_BIN    := $(TP_DIR)/qdrant/bin/qdrant

# Go 模块代理 (中国境内)
export GOPROXY   := https://goproxy.cn,https://proxy.golang.org,direct
export GONOSUMDB := *

# 链接器参数 (含版本注入)
VERSION       ?= $(shell cat ../VERSION 2>/dev/null \
                  || git describe --tags --always 2>/dev/null \
                  || echo "0.1.0")
TIMESTAMP     := $(shell date +%Y%m%d-%H%M%S)
GIT_COMMIT    := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -ldflags "-s -w \
	-X github.com/rivision/rivision_worker/worker_app/pkg/buildinfo.Version=$(VERSION) \
	-X github.com/rivision/rivision_worker/worker_app/pkg/buildinfo.GitCommit=$(GIT_COMMIT) \
	-X github.com/rivision/rivision_worker/worker_app/pkg/buildinfo.BuildTime=$(TIMESTAMP) \
	-X github.com/rivision/rivision_worker/worker_app/pkg/buildinfo.BuildFlags=-s-w"

# 颜色
GREEN  := $(shell tput setaf 2 2>/dev/null || echo "")
NC     := $(shell tput sgr0 2>/dev/null || echo "")

# ============================================================
# 帮助
# ============================================================
help:
	@echo ""
	@echo "  rivision_worker 构建系统"
	@echo ""
	@echo "  ── 构建 ──────────────────────────────────────────"
	@echo "    all              构建所有 (worker_app + go2rtc + qdrant 校验)"
	@echo "    worker_app       构建 Go 管理面 (worker_app/bin/worker_app)"
	@echo "    go2rtc           校验 go2rtc prebuilt 二进制"
	@echo "    qdrant           校验 qdrant prebuilt 二进制"
	@echo "    run              编译 + 本地运行 (仅 worker_app)"
	@echo ""
	@echo "  ── 开发 ──────────────────────────────────────────"
	@echo "    test             go test -race"
	@echo "    vet              go vet"
	@echo "    tidy             go mod tidy"
	@echo "    fmt              go fmt"
	@echo ""
	@echo "  ── 清理 ──────────────────────────────────────────"
	@echo "    clean            清理所有构建产物"
	@echo ""
	@echo "  ── 产物目录 ─────────────────────────────────────"
	@echo "    worker_app/bin/   — Go 产物 (worker_app)"
	@echo "    third_party/      — prebuilt 二进制 (go2rtc + qdrant)"
	@echo ""
	@echo "  ── 变量 ──────────────────────────────────────────"
	@echo "    VERSION=v1.2.3   指定版本 (默认读 ../VERSION)"
	@echo "    GOARCH=riscv64   目标架构 (riscv64/arm64/amd64)"
	@echo "    CGO_ENABLED=0    关闭 CGO (默认 1, 启用 sqlite_fts5)"
	@echo ""
	@echo "  示例:"
	@echo "    make                          # 构建 worker_app"
	@echo "    make worker_app GOARCH=riscv64"
	@echo "    make run                      # 编译 + 本地运行"

# ============================================================
# 默认目标
# ============================================================
all: worker_app go2rtc qdrant

# ============================================================
# worker_app (Go 管理面)
# ============================================================
worker_app: $(WORKER_APP_BIN)

$(WORKER_APP_BIN):
	@printf '$(GREEN)🔨 编译 worker_app (Go, CGO=1, -tags sqlite_fts5)$(NC)\n'
	@mkdir -p $(WORKER_APP_DIR)/bin
	@cd $(WORKER_APP_DIR) && \
		CGO_ENABLED=$(CGO_ENABLED) \
		GOOS=$(shell $(GO) env GOOS 2>/dev/null || echo linux) \
		GOARCH=$(shell $(GO) env GOARCH 2>/dev/null || echo amd64) \
		$(GO) build -tags sqlite_fts5 $(LDFLAGS) -o $@ ./cmd
	@printf '$(GREEN)✅ worker_app 编译完成: $(WORKER_APP_BIN)$(NC)\n'
	@if [ -f "$@" ]; then printf '$(GREEN)   大小: %s$(NC)\n' "$$(du -sh $@ | cut -f1)"; fi

# ============================================================
# go2rtc (prebuilt RISC-V64, 不重新编译)
# ============================================================
go2rtc:
	@if [ -x "$(GO2RTC_BIN)" ]; then \
		printf '$(GREEN)✅ go2rtc 已就绪: $(GO2RTC_BIN)$(NC)\n'; \
		printf '$(GREEN)   大小: %s$(NC)\n' "$$(du -sh $(GO2RTC_BIN) | cut -f1)"; \
	else \
		printf '$(GREEN)⚠️  go2rtc 未找到: $(GO2RTC_BIN)$(NC)\n'; \
		echo "    提示: 从内部源获取 prebuilt 二进制并放入 third_party/go2rtc/bin/"; \
		exit 1; \
	fi

# ============================================================
# qdrant (prebuilt RISC-V64, 不重新编译)
# ============================================================
qdrant:
	@if [ -x "$(QDRANT_BIN)" ]; then \
		printf '$(GREEN)✅ qdrant 已就绪: $(QDRANT_BIN)$(NC)\n'; \
		printf '$(GREEN)   大小: %s$(NC)\n' "$$(du -sh $(QDRANT_BIN) | cut -f1)"; \
	else \
		printf '$(GREEN)⚠️  qdrant 未找到: $(QDRANT_BIN)$(NC)\n'; \
		echo "    提示: 从内部源获取 prebuilt 二进制并放入 third_party/qdrant/bin/"; \
		exit 1; \
	fi

# ============================================================
# 本地运行 (编译后启动 worker_app)
# 默认从源码根目录运行, 让 worker.yaml 默认查找 ./config/worker.yaml 命中
# ============================================================
run: worker_app
	@if [ ! -f "$(WORKER_APP_CONFIG)" ]; then \
		echo "⚠️  配置文件不存在: $(WORKER_APP_CONFIG)"; \
		echo "   将以 DefaultConfig() + env 覆盖 启动"; \
	fi
	@cd $(CURDIR) && $(WORKER_APP_BIN)

# ============================================================
# 开发期工具
# ============================================================
test:
	@cd $(WORKER_APP_DIR) && $(GO) test -v -race ./...

vet:
	@cd $(WORKER_APP_DIR) && $(GO) vet ./...

tidy:
	@cd $(WORKER_APP_DIR) && $(GO) mod tidy

fmt:
	@cd $(WORKER_APP_DIR) && $(GO) fmt ./...

# ============================================================
# 清理
# ============================================================
clean:
	@printf '$(GREEN)🧹 清理 worker 构建产物...$(NC)\n'
	@if [ -d "$(WORKER_APP_DIR)/bin" ]; then \
		find "$(WORKER_APP_DIR)/bin" -maxdepth 1 -mindepth 1 ! -name '.*' -exec rm -rf {} + 2>/dev/null || true; \
		rmdir "$(WORKER_APP_DIR)/bin" 2>/dev/null || true; \
	elif [ -f "$(WORKER_APP_BIN)" ]; then \
		rm -f "$(WORKER_APP_BIN)"; \
	fi
	@printf '$(GREEN)✅ 清理完成$(NC)\n'

build: worker_app
