# ============================================================
# RiVision Sim - 视频流模拟器
# 生成 RTSP/GB28181/ONVIF 测试视频流
# ============================================================

VERSION ?= 1.0.0

# 输出目录
BIN_DIR := bin
MP4_DIR := mp4path

# Go 构建参数
GO_LDFLAGS := -ldflags "-s -w -X main.version=$(VERSION)"
GO_BUILD_FLAGS := -buildvcs=false -trimpath

.PHONY: all clean help
.PHONY: gb28181-sim onvif-sim rtsp-server
.PHONY: package

# === 默认目标 ===
all: gb28181-sim onvif-sim rtsp-server
	@echo ""
	@echo "✅ rivision_sim 构建完成"
	@echo "   输出: $(BIN_DIR)/"
	@ls -lh $(BIN_DIR)/

# === 单组件构建 ===

gb28181-sim:
	@echo "[1/3] Building gb28181-sim..."
	@mkdir -p $(BIN_DIR)
	cd gb28181-sim && go build $(GO_BUILD_FLAGS) $(GO_LDFLAGS) -o ../$(BIN_DIR)/gb28181-sim .
	@echo "      ✅ gb28181-sim"

onvif-sim:
	@echo "[2/3] Building onvif-sim..."
	@mkdir -p $(BIN_DIR)
	cd onvif-sim && go build $(GO_BUILD_FLAGS) $(GO_LDFLAGS) -o ../$(BIN_DIR)/onvif-sim .
	@echo "      ✅ onvif-sim"

# simple-rtsp-server: C 项目
# -DRTSP_FILE_SERVER=ON: 文件回放功能
# -DDEVICE_LIVE=ON: 设备直播功能
rtsp-server:
	@echo "[3/3] Building simple-rtsp-server..."
	@mkdir -p $(BIN_DIR)
	# 应用 RiVision 自定义补丁（含 OPTIONS * 修复、auth 兼容性修复、memcpy 安全加固）
	@if [ -f ../patches/simple-rtsp-server.patch ]; then \
		echo "      [~] Applying patches/simple-rtsp-server.patch..."; \
		cd third_party/simple-rtsp-server && git apply --check ../patches/simple-rtsp-server.patch 2>/dev/null && \
			git apply ../patches/simple-rtsp-server.patch || \
			echo "      [!] Patch already applied or conflicts (skip)"; \
		cd ..; \
	fi
	cd third_party/simple-rtsp-server && rm -rf build && mkdir -p build && cd build && \
		cmake .. -DCMAKE_BUILD_TYPE=Release -DRTSP_FILE_SERVER=ON -DDEVICE_LIVE=ON && \
		make -j$$(nproc) && \
		cp rtsp_server_file ../../../$(BIN_DIR)/rtsp-server && \
		cp librtsp_server.so ../../../$(BIN_DIR)/
	@echo "      ✅ rtsp-server"

# === 清理 ===

clean:
	@echo "Cleaning rivision_sim..."
	rm -rf $(BIN_DIR)
	rm -rf third_party/simple-rtsp-server/build
	@echo "✅ 清理完成"

# === 帮助 ===

# OWL 源码路径 (相对路径，基于 rivision 仓库结构)
OWL_SRC := $(dir $(abspath $(lastword $(MAKEFILE_LIST))))../../src/rivision_owl

# 构建并复制 OWL
.PHONY: owl
owl:
	@echo "=== 构建 OWL ==="
	@if [ ! -d "$(OWL_SRC)" ]; then \
		echo "ERROR: OWL 源码不存在: $(OWL_SRC)"; \
		exit 1; \
	fi
	@cd $(OWL_SRC) && $(MAKE) owl
	@echo "=== 复制 OWL 到 bin/ ==="
	@mkdir -p bin config/owl
	@cp $(OWL_SRC)/dist/bin/owl bin/
	@cp $(OWL_SRC)/dist/bin/ZLMediaKit bin/
	@cp $(OWL_SRC)/dist/config/owl.toml.template config/owl/config.toml
	@echo "✅ OWL 已复制"
	@ls -lh bin/owl bin/ZLMediaKit

help:
	@echo "============================================================"
	@echo "  rivision_sim 构建系统"
	@echo "============================================================"
	@echo ""
	@echo "构建:"
	@echo "  make              构建所有模拟器 (不含 OWL)"
	@echo "  make owl          构建 OWL + ZLMediaKit"
	@echo "  make gb28181-sim  仅构建 GB28181 模拟器"
	@echo "  make onvif-sim    仅构建 ONVIF 模拟器"
	@echo "  make rtsp-server  仅构建 RTSP 服务器"
	@echo "  make clean        清理构建产物"
	@echo ""
	@echo "运行 (三选一):"
	@echo "  ./run.sh gb28181  GB28181 测试 (ZLM + OWL + sim)"
	@echo "  ./run.sh onvif    ONVIF 测试 (含 RTSP)"
	@echo "  ./run.sh rtsp     RTSP 文件服务"
	@echo ""
	@echo "配置:"
	@echo "  LOCAL_IP=x.x.x.x ./run.sh gb28181  指定本机 IP"
	@echo "  ./run.sh                           查看帮助"
	@echo ""
