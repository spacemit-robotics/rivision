#!/bin/bash
# ============================================================
# pack-worker.sh — 打包 Worker v3 分发包
#
# 由 Makefile 调用，参数：
#   $1 = PKG_DIR          分发包目标目录
#   $2 = APP_BIN          worker_app 二进制路径
#   $3 = GO2RTC_BIN       go2rtc 二进制路径 (prebuilt)
#   $4 = QDRANT_BIN       qdrant 二进制路径 (prebuilt)
#   $5 = WORKER_DIR       worker 源码根目录
#   $6 = WORKER_APP_DIR   worker_app 源码目录 (含 config/)
#   $7 = TPL_DIR          templates 目录
#   $8 = MODELS_DIR       worker 模型源目录
#   $9 = WORKER_PKG_NAME  分发包目录名 (如 rivision-worker)
#  $10 = VERSION          版本号
#  $11 = GIT_COMMIT       git commit short hash
#  $12 = TIMESTAMP        构建时间戳
#  $13 = BUILD_USER       构建用户
#  $14 = BUILD_HOST       构建主机
#  $15 = GOOS             操作系统
#  $16 = GOARCH           架构
#
# v3 与 v2 的关键差异:
#   - 不再打包 worker_ai / worker_ai_vlm: 这两个 C++ 组件被 vision-taskd DEB 替代
#   - vision-taskd 不打包, 由 install-worker.sh 通过 apt install 安装
#   - go2rtc 不再编译, 直接使用 third_party/ 中的 RISC-V64 prebuilt 二进制
#   - 新增 qdrant: 向量数据库 (prebuilt)
#   - 简化为单一 service: rivision-worker-app (worker_app 内部集成 visiontask + go2rtc + qdrant)
# ============================================================
set -euo pipefail

PKG_DIR="$1"
APP_BIN="$2"
GO2RTC_BIN="$3"
QDRANT_BIN="$4"
WORKER_DIR="$5"
WORKER_APP_DIR="$6"
TPL_DIR="$7"
MODELS_DIR="$8"
WORKER_PKG_NAME="${9}"
VERSION="${10}"
GIT_COMMIT="${11}"
TIMESTAMP="${12}"
BUILD_USER="${13}"
BUILD_HOST="${14}"
GOOS="${15}"
GOARCH="${16}"

echo "  📦 分发包: $PKG_DIR"
mkdir -p "$PKG_DIR"/{bin,lib,config,logs,data,.rivision}

# 1. 二进制: worker_app (Go)
if [ ! -f "$APP_BIN" ]; then
    echo "  ❌ worker_app 二进制不存在: $APP_BIN"
    exit 1
fi
cp "$APP_BIN" "$PKG_DIR/bin/worker_app" && chmod +x "$PKG_DIR/bin/worker_app"
echo "  ✅ 复制 worker_app"

# 2. go2rtc (prebuilt RISC-V64)
if [ -f "$GO2RTC_BIN" ]; then
    cp "$GO2RTC_BIN" "$PKG_DIR/bin/go2rtc" && chmod +x "$PKG_DIR/bin/go2rtc"
    echo "  ✅ 复制 go2rtc"
else
    echo "  ⚠️  go2rtc 未找到 ($GO2RTC_BIN)"
fi

# 3. qdrant (prebuilt RISC-V64)
if [ -f "$QDRANT_BIN" ]; then
    cp "$QDRANT_BIN" "$PKG_DIR/bin/qdrant" && chmod +x "$PKG_DIR/bin/qdrant"
    echo "  ✅ 复制 qdrant"
else
    echo "  ⚠️  qdrant 未找到 ($QDRANT_BIN)"
fi

# 4. 共享库 (worker_app 运行时依赖)
#    v3 worker_app 是纯 Go, 但 sqlite_fts5 tag 启用了 CGO (mattn/go-sqlite3)
#    qdrant 和 go2rtc 是静态编译的 (CGO_ENABLED=0), 一般不需要额外的 .so
if [ -d "$WORKER_DIR/third_party" ]; then
    find "$WORKER_DIR/third_party" -maxdepth 3 -name 'lib*.so*' \
        -exec cp -n {} "$PKG_DIR/lib/" \; 2>/dev/null || true
fi
echo "  ✅ 复制共享库 (如存在)"

# 5. 配置文件
#
#    v3: 唯一配置文件 worker_app.yaml (Go yaml 标签与字段名严格对齐 pkg/config/config.go)
#      - 源: src/rivision_worker_v3/config/worker_app.yaml (顶层单源)
#      - 部署: $INSTALL_DIR/config/worker_app.yaml
#      - service: rivision-worker-app.service 的 --config 指向此处
#      - cmd/worker/main.go 的 loadConfig() 默认查找 ../config/worker.yaml,
#        但 service 显式 --config $INSTALL_DIR/config/worker_app.yaml, 实际加载此文件
#        2026-08-18 修复: pack-worker.sh 与 install-worker.sh 统一改用 worker_app.yaml
WORKER_ROOT_CONFIG="$WORKER_DIR/config/worker_app.yaml"

if [ -f "$WORKER_ROOT_CONFIG" ]; then
    cp "$WORKER_ROOT_CONFIG" "$PKG_DIR/config/worker_app.yaml"
    echo "  ✅ 复制 worker_app.yaml (来自: config/worker_app.yaml, 顶层单源)"
else
    echo "  ⚠️  worker_app.yaml 源文件不存在: $WORKER_ROOT_CONFIG"
    echo "      worker 启动后会 fallback 到 DefaultConfig() + env 覆盖 (请配置 WORKER_NODE_ID 等环境变量)"
    # 生成最小 worker_app.yaml (保证 install-worker.sh 的 [ -f ... ] 检查通过)
    # 示例仅作参考, 实际部署必须修改 hub_address / node_id 等
    cat > "$PKG_DIR/config/worker_app.yaml" << 'WORKER_EOF'
# rivision-worker v3 最小配置 (源文件缺失时由 pack-worker.sh 生成)
# 字段名严格对齐 pkg/config/config.go 的 yaml tag
# 推荐: 通过 service Environment / WORKER_* 环境变量覆盖关键字段
server:
  port: 9181
  mode: release
  timeout: 30
  cors_origins: ["*"]

worker:
  node_id: ""                                     # 留空, 由 install-worker.sh 注入 worker-$(hostname -s)
  name: "rivision-worker"                          # 同上
  hub_address: "http://127.0.0.1:9280"             # !! 必须改为实际 hub 地址
  hub_base_path: "/api/v1"
  heartbeat_interval: 30
  heartbeat_timeout: 90

log:
  level: info
  format: json
  dir: ./logs

metrics:
  enabled: true
  port: 9091
  path: /metrics

database:
  path: ./data/worker.db

vector:                                            # qdrant (v3 新增)
  addr: "http://127.0.0.1:6333"
  collection: "rivision"

visiontask:                                        # vision-taskd (外部 DEB)
  enabled: true
  url: "ws://127.0.0.1:9088"                       # 必须先 apt install vision-taskd
  controller_id: ""                                # 留空, 由 env 注入
  lease_ttl_ms: 30000
  compute_pool_size: 4
  connect_timeout_ms: 10000
  request_timeout_ms: 30000
  max_tasks: 12

relay:                                             # go2rtc (worker_app 内嵌管理 via GortsplibRelay)
  enabled: true
  binary_path: ./bin/go2rtc
  config_path: ""                                  # GortsplibRelay 动态生成配置，不需要 config_path
  url: "http://127.0.0.1:1984"
  api_port: 1984
  rtsp_port: 8556                                  # go2rtc 监听此端口，vision-taskd 向此端口推流
WORKER_EOF
    echo "  ⚠️  生成 worker_app.yaml 占位 (源文件缺失, 部署前必须修改 hub_address)"
fi

# 5a. qdrant 配置文件
#     rivision-worker-qdrant.service 的 --config-path 指向此处
#     源: build_v3/templates/qdrant.yaml (与 src/rivision_worker_v3/config/qdrant.yaml 同步维护)
QDRANT_CONFIG_SRC="$TPL_DIR/qdrant.yaml"
if [ -f "$QDRANT_CONFIG_SRC" ]; then
    cp "$QDRANT_CONFIG_SRC" "$PKG_DIR/config/qdrant.yaml"
    echo "  ✅ 复制 qdrant.yaml (来自: $QDRANT_CONFIG_SRC)"
else
    echo "  ⚠️  qdrant.yaml 模板不存在: $QDRANT_CONFIG_SRC"
    echo "      qdrant 启动时 --config-path 指向此文件, 缺失将导致 qdrant 使用内置默认配置"
fi

# go2rtc 配置: v3 不再使用 go2rtc.yaml，GortsplibRelay 动态生成配置
# src: 无 (GortsplibRelay 根据 worker_app.yaml relay.* 动态生成)

# 6. systemd service 文件 (v3: 两个独立 service)
#    1. rivision-worker-qdrant.service - Qdrant 向量数据库
#    2. rivision-worker-app.service     - worker_app 主进程 (内嵌 go2rtc)
# 注意: 放在 services/ 子目录 (install-worker.sh 从 $CURRENT_DIR/services/ 读取)
# go2rtc 不再需要 systemd service (由 worker_app 内嵌管理)
mkdir -p "$PKG_DIR/services"
for svc in qdrant app; do
    src="$TPL_DIR/rivision-worker-${svc}.service"
    dst="$PKG_DIR/services/rivision-worker-${svc}.service"
    if [ -f "$src" ]; then
        cp "$src" "$dst"
        echo "  ✅ 复制服务文件: services/rivision-worker-${svc}.service"
    else
        echo "  ⚠️  服务文件不存在: $src"
    fi
done

# 6b. 磁盘保护配置 (bug #disk-full-crash-loop, 2026-11-04)
#
#     事故: /var/log 占 53G (MPP v2d 调试刷屏 2.85GB/天 + rsyslog 双写
#           + logrotate "weekly/rotate 4"), / 分区写满 ⇒ Worker 崩溃循环 11 小时.
#     这四个文件由 install-worker.sh 安装到系统目录:
#       rsyslog-50-default.conf          → /etc/rsyslog.d/50-default.conf
#       logrotate-rsyslog                → /etc/logrotate.d/rsyslog
#       logrotate-rivision-worker         → /etc/logrotate.d/rivision-worker
#       journald-rivision-ratelimit.conf  → /etc/systemd/journald.conf.d/10-rivision-ratelimit.conf
#
#     ★ journald 那份是**兜底**: rsyslog 的 stop 规则只拦落盘路径,
#       journald 是独立读 /dev/kmsg 的 ⇒ 不受 rsyslog 规则影响.
for guard in rsyslog-50-default.conf logrotate-rsyslog logrotate-rivision-worker journald-rivision-ratelimit.conf; do
    src="$TPL_DIR/$guard"
    dst="$PKG_DIR/services/$guard"
    if [ -f "$src" ]; then
        cp "$src" "$dst"
        echo "  ✅ 复制磁盘保护配置: services/$guard"
    else
        echo "  ⚠️  磁盘保护配置不存在: $src"
    fi
done

# 7. vision-taskd 安装提示
#    v3: vision-taskd 是外部 DEB 包, 安装脚本会调用 apt install
cat > "$PKG_DIR/VISION_TASK_README.md" << 'VT_EOF'
# vision-taskd 安装说明

v3 worker 通过 WebSocket 与 vision-taskd 通信, 提供 YOLO/CLIP/VLM/LLM 推理能力。

## 安装

```bash
sudo dpkg -i vision-taskd_0.1.0-1_riscv64.deb
sudo apt-get install -f   # 自动解决依赖
```

## 验证

```bash
systemctl status vision-taskd
# 应监听 :9088 端口
ss -lntp | grep 9088
```

## WebSocket 端点

- `/vision-task/v1/control`  - 任务 CRUD (创建/启动/停止/删除/查询)
- `/vision-task/v1/events`   - 事件订阅 (告警/检测/状态)
- `/vision-task/v1/compute`  - 即时推理 (CLIP/VLM/LLM)

worker_app 通过 `visiontask.url` 配置连接到 vision-taskd。
VT_EOF
echo "  ✅ 复制 vision-taskd 安装说明"

# 8. 安装脚本与文档
# install.sh: 安装时使用，执行后安装脚本会判断是否删除
# uninstall.sh: 保留在安装目录，便于运维卸载
cp "$TPL_DIR/install-worker.sh" "$PKG_DIR/install.sh" && chmod +x "$PKG_DIR/install.sh"
cp "$TPL_DIR/uninstall-worker.sh" "$PKG_DIR/uninstall.sh" && chmod +x "$PKG_DIR/uninstall.sh"
echo "  ✅ 复制安装脚本与文档"

# 9. 模型同步 (基于大小/文件数对比, 增量复制)
if [ -d "$MODELS_DIR" ]; then
    mkdir -p "$PKG_DIR/models"
    for src_model in "$MODELS_DIR"/*; do
        [ -d "$src_model" ] || continue
        name=$(basename "$src_model")
        tgt="$PKG_DIR/models/$name"
        if [ -d "$tgt" ]; then
            # 比较: 总字节 + 文件数
            src_meta=$(cd "$src_model" && find . -type f -exec stat -c '%s' {} + 2>/dev/null | awk 'BEGIN{s=0;c=0}{s+=$1;c++}END{print s"|"c}')
            tgt_meta=$(cd "$tgt"      && find . -type f -exec stat -c '%s' {} + 2>/dev/null | awk 'BEGIN{s=0;c=0}{s+=$1;c++}END{print s"|"c}')
            if [ "$src_meta" = "$tgt_meta" ]; then
                echo "  🔄 模型已是最新: $name"
                continue
            fi
            rm -rf "$tgt"
        fi
        cp -r "$src_model" "$PKG_DIR/models/" 2>/dev/null || true
        echo "  ✅ 同步模型: $name"
    done
    echo "  ✅ 模型同步完成"
fi

# 10. manifest.json
printf '{"name":"%s","version":"%s","git":"%s","time":"%s","user":"%s","host":"%s","platform":"%s/%s","install_dir":"/opt/rivision/rivision-worker","vision_taskd":"external-deb"}' \
    "$WORKER_PKG_NAME" "$VERSION" "$GIT_COMMIT" "$TIMESTAMP" "$BUILD_USER" "$BUILD_HOST" "$GOOS" "$GOARCH" \
    > "$PKG_DIR/.rivision/manifest.json"

# 11. SHA256SUMS
(cd "$PKG_DIR" && find . -not -path './.rivision/*' -not -path './models/*' -type f -print0 2>/dev/null \
    | xargs -0 sha256sum > .rivision/SHA256SUMS 2>/dev/null || true)

echo "  ✅ Worker 分发包完成: $PKG_DIR"
