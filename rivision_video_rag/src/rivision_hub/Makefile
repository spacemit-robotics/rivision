# ============================================================
# rivision_hub 顶层构建系统
#
# 构建目标：
#   hub_app — Go 管理面 (hub_app/bin/hub_app)
#   hub_ai  — C++ 推理面 (hub_ai/build/hub_ai)
#
# 产物目录 (方案A: 每个子模块独立管理自己的 bin/)
#   hub_app/bin/       — Go 产物
#   hub_ai/build/     — C++ 产物
# ============================================================

.PHONY: all build run test vet tidy fmt clean help
.PHONY: hub_app hub_ai

# Go
GO         := $(shell [ -x /usr/local/go/bin/go ] && echo /usr/local/go/bin/go \
                || command -v go 2>/dev/null || echo go)

# CGO: 默认 0 (纯静态), 设为 1 启用 sqlite 原生支持
CGO_ENABLED ?= 1

# 产物目录
BIN_DIR    := hub_app/bin
BIN_NAME   := hub_app

# hub_app 模块 (Go 管理面)
HUB_APP_DIR := hub_app
HUB_APP_BIN := $(BIN_DIR)/$(BIN_NAME)

# hub_ai 模块 (C++ 推理面)
HUB_AI_DIR := hub_ai
HUB_AI_BUILD := $(HUB_AI_DIR)/build
HUB_AI_BIN   := $(HUB_AI_BUILD)/hub_ai

export GOPROXY   := https://goproxy.cn,https://proxy.golang.org,direct
export GONOSUMDB := *

LDFLAGS := -ldflags "-s -w \
	-X github.com/rivision/rivision_hub/hub_app/pkg/buildinfo.Version=$(VERSION) \
	-X github.com/rivision/rivision_hub/hub_app/pkg/buildinfo.GitCommit=$(GIT_COMMIT) \
	-X github.com/rivision/rivision_hub/hub_app/pkg/buildinfo.BuildTime=$(TIMESTAMP) \
	-X github.com/rivision/rivision_hub/hub_app/pkg/buildinfo.BuildFlags=-s-w"

# 颜色
GREEN  := $(shell tput setaf 2 2>/dev/null || echo "")
NC     := $(shell tput sgr0 2>/dev/null || echo "")

help:
	@echo ""
	@echo "  rivision_hub 构建系统"
	@echo ""
	@echo "  ── 构建 ──────────────────────────────────────────"
	@echo "    all              构建所有 (hub_ai + hub_app)"
	@echo "    hub_ai          构建 C++ 推理面"
	@echo "    hub_app         构建 Go 管理面"
	@echo "    run             编译 + 运行 (仅 hub_app)"
	@echo ""
	@echo "  ── 开发 ─────────────────────────────────────────"
	@echo "    test             go test -race"
	@echo "    vet              go vet"
	@echo "    tidy             go mod tidy"
	@echo "    fmt              go fmt"
	@echo ""
	@echo "  ── 清理 ─────────────────────────────────────────"
	@echo "    clean            清理所有构建产物"
	@echo ""
	@echo "  ── 产物目录 ─────────────────────────────────────"
	@echo "    hub_app/bin/     — Go 产物"
	@echo "    hub_ai/build/    — C++ 产物"
	@echo ""

all: hub_app hub_ai

# ── hub_app ────────────────────────────────────────────────
hub_app:
	@mkdir -p $(HUB_APP_DIR)/bin
	@cd $(HUB_APP_DIR) && CGO_ENABLED=$(CGO_ENABLED) $(GO) build -tags sqlite_fts5 $(LDFLAGS) -o bin/$(BIN_NAME) ./cmd/hub
	@printf '$(GREEN)✅$(NC) 编译完成: $(HUB_APP_DIR)/bin/$(BIN_NAME)\n'

run: hub_app
	@$(HUB_APP_DIR)/bin/$(BIN_NAME) -config $(HUB_APP_DIR)/config/hub_app.toml

# ── hub_ai ─────────────────────────────────────────────────
hub_ai:
	@mkdir -p $(HUB_AI_BUILD)
	@cd $(HUB_AI_BUILD) && cmake .. && $(MAKE)
	@printf '$(GREEN)✅$(NC) 编译完成: $(HUB_AI_BIN)\n'

# ── 测试 ────────────────────────────────────────────────────
test:
	@cd $(HUB_APP_DIR) && $(GO) test -v -race ./...

vet:
	@cd $(HUB_APP_DIR) && $(GO) vet ./...

tidy:
	@cd $(HUB_APP_DIR) && $(GO) mod tidy

fmt:
	@cd $(HUB_APP_DIR) && $(GO) fmt ./...

# ── 清理 ────────────────────────────────────────────────────
clean:
	@rm -rf $(BIN_DIR)
	@rm -rf $(HUB_AI_BUILD)
	@printf '$(GREEN)✅$(NC) 清理完成\n'

build: hub_app
