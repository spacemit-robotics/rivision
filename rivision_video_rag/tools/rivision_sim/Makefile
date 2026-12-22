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
		cd thirdparty/simple-rtsp-server && git apply --check ../patches/simple-rtsp-server.patch 2>/dev/null && \
			git apply ../patches/simple-rtsp-server.patch || \
			echo "      [!] Patch already applied or conflicts (skip)"; \
		cd ..; \
	fi
	cd thirdparty/simple-rtsp-server && rm -rf build && mkdir -p build && cd build && \
		cmake .. -DCMAKE_BUILD_TYPE=Release -DRTSP_FILE_SERVER=ON -DDEVICE_LIVE=ON && \
		make -j$$(nproc) && \
		cp rtsp_server_file ../../../$(BIN_DIR)/rtsp-server && \
		cp librtsp_server.so ../../../$(BIN_DIR)/
	@echo "      ✅ rtsp-server"

# === 清理 ===

clean:
	@echo "Cleaning rivision_sim..."
	rm -rf $(BIN_DIR)
	rm -rf thirdparty/simple-rtsp-server/build
	@echo "✅ 清理完成"

# === 帮助 ===

# GB28181 平台: 由 Hub 内置的 SIP 服务承担 (hub_app 的 pkg/gbs),
# 不再有独立的 OWL / ZLMediaKit 进程要构建.
# 保留这个目标名是为了让已有的脚本调用不至于直接失败, 但它只做检查.
.PHONY: owl
owl:
	@echo "=== GB28181 平台 ==="
	@echo "  OWL / ZLMediaKit 已随旧架构移除, GB28181 SIP 服务现在是 Hub 的一部分:"
	@echo "    src/rivision_hub/hub_app/pkg/gbs  (监听 hub_app.toml 的 [owl.gb28181] port)"
	@echo "  启动 Hub 后直接运行: ./run.sh gb28181"

help:
	@echo "============================================================"
	@echo "  rivision_sim 构建系统"
	@echo "============================================================"
	@echo ""
	@echo "构建:"
	@echo "  make              构建所有模拟器 (不含 OWL)"
	@echo "  make owl          说明 GB28181 平台 (现由 Hub 内置)"
	@echo "  make gb28181-sim  仅构建 GB28181 模拟器"
	@echo "  make onvif-sim    仅构建 ONVIF 模拟器"
	@echo "  make rtsp-server  仅构建 RTSP 服务器"
	@echo "  make clean        清理构建产物"
	@echo ""
	@echo "运行 (三选一):"
	@echo "  ./run.sh gb28181  GB28181 测试 (Hub 内置 SIP + sim)"
	@echo "  ./run.sh onvif    ONVIF 测试 (含 RTSP)"
	@echo "  ./run.sh rtsp     RTSP 文件服务"
	@echo ""
	@echo "配置:"
	@echo "  LOCAL_IP=x.x.x.x ./run.sh gb28181  指定本机 IP"
	@echo "  ./run.sh                           查看帮助"
	@echo ""
