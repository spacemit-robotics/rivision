#!/bin/bash
# ============================================================
# pack-hub.sh — 打包 Hub 分发包 (riscv64 / x86_64 通用)
#
# 由 Makefile 调用，参数：
#   $1  = PKG_DIR          分发包目标目录
#   $2  = HUB_BIN          hub_app 二进制路径
#   $3  = HUB_AI_BIN       hub_ai 二进制路径
#   $4  = HUB_AI_CONFIG    hub_ai 配置路径 (顶层单源: config/hub_ai.yaml)
#   $5  = HUB_DIR          hub 源码根目录 (含 config/: rivision-hub.conf, prompts/, hub_app.toml)
#   $6  = HUB_AI_DIR       hub_ai 源码根目录
#   $7  = HUB_LLAMA_DIR    llama.cpp 根目录 (含 bin/llama-server, lib/)
#   $8  = HUB_ORT_DIR      onnxruntime 根目录 (含 lib/) — x86 留空
#   $9  = TPL_DIR          templates 目录
#  $10  = DIST_DIR         build_v3/dist 目录
#  $11  = HUB_MODELS_DIR   hub 模型源目录
#  $12  = HUB_BIN_NAME     分发包目录名 (如 rivision-hub)
#  $13  = VERSION          版本号
#  $14  = GIT_COMMIT       git commit short hash
#  $15  = TIMESTAMP        构建时间戳
#  $16  = BUILD_USER       构建用户
#  $17  = BUILD_HOST       构建主机
#  $18  = GOOS             操作系统
#  $19  = GOARCH           架构
#  $20  = sync-models.sh   脚本路径
#  $21  = HUB_APP_DIR      hub_app 源码目录 (含 config/hub_app.toml)
#  $22  = HUB_LLAMA_BIN    llama-server 二进制完整路径 (x86 在 build/bin/, riscv64 在 bin/)
# ============================================================
set -euo pipefail

PKG_DIR="$1"
HUB_BIN="$2"
HUB_AI_BIN="$3"
HUB_AI_CONFIG="$4"
HUB_DIR="$5"
HUB_AI_DIR="$6"
HUB_LLAMA_DIR="$7"
HUB_ORT_DIR="$8"
TPL_DIR="$9"
DIST_DIR="${10}"
HUB_MODELS_DIR="${11}"
HUB_BIN_NAME="${12}"
VERSION="${13}"
GIT_COMMIT="${14}"
TIMESTAMP="${15}"
BUILD_USER="${16}"
BUILD_HOST="${17}"
GOOS="${18}"
GOARCH="${19}"
SYNC_MODELS="${20}"
HUB_APP_DIR="${21}"
HUB_LLAMA_BIN="${22:-}"   # 新增: x86 路径在 build/bin/, 默认尝试常见位置

echo "  📦 分发包: $PKG_DIR"
mkdir -p "$PKG_DIR"/{bin,config,logs,data,services,lib,models,.rivision}

# 1. hub_app 主程序
cp "$HUB_BIN" "$PKG_DIR/bin/" && chmod +x "$PKG_DIR/bin/$(basename "$HUB_BIN")"
echo "  ✅ 复制 hub_app"

# 2. llama-server (LLM 推理后端)
#    路径探测: 优先用显式传入的 $22, 否则尝试常见位置
LLAMA_SERVER=""
for candidate in "$HUB_LLAMA_BIN" \
                  "$HUB_LLAMA_DIR/bin/llama-server" \
                  "$HUB_LLAMA_DIR/build/bin/llama-server"; do
    if [ -n "$candidate" ] && [ -x "$candidate" ]; then
        LLAMA_SERVER="$candidate"
        break
    fi
done
if [ -n "$LLAMA_SERVER" ]; then
    cp "$LLAMA_SERVER" "$PKG_DIR/bin/" && chmod +x "$PKG_DIR/bin/llama-server"
    echo "  🧠 复制 llama-server"
else
    echo "  ⚠️  未找到 llama-server, 跳过 (尝试过: $HUB_LLAMA_BIN, $HUB_LLAMA_DIR/bin/, $HUB_LLAMA_DIR/build/bin/)"
fi

# 3. hub_ai (C++ 推理面)
if [ -f "$HUB_AI_BIN" ]; then
    cp "$HUB_AI_BIN" "$PKG_DIR/bin/hub_ai" && chmod +x "$PKG_DIR/bin/hub_ai"
    echo "  🧠 复制 hub_ai"
else
    echo "  ⚠️  hub_ai 未编译 ($HUB_AI_BIN), 跳过"
fi

# 4. hub_ai 配置 (统一放到 config/ 下，与 hub_app.toml 同一目录)
# ★ 2026-11-02: 源从模块内 (hub_ai/config/) 迁到顶层单源 (config/hub_ai.yaml),
#   与 hub_app.toml / prompts / rivision-hub.conf 同级.
if [ -f "$HUB_AI_CONFIG" ]; then
    cp "$HUB_AI_CONFIG" "$PKG_DIR/config/"
    echo "  🧠 复制 hub_ai 配置 (来自 config/hub_ai.yaml, 顶层单源)"
fi

# 5. hub_app 主配置 + nginx 配置
# ★ 2026-11-02: 配置源从模块内 (hub_app/config/) 迁到**顶层单源** (config/),
#   与 Worker 侧 (config/worker_app.yaml, 顶层单源) 对齐.
#   理由:
#     - 运行时唯一配置根是 $INSTALL_DIR/config/ (systemd --config 指向此处);
#       模块内位置在安装后不存在, 历史上因此出过 "配置放错位置 → chat 失效" 事故
#       (见 hub_app/internal/conf/config.go 的 2026-10-22 P0 FIX 注释).
#     - 源码树顶层 config/ 同时承载 prompts/ 与 rivision-hub.conf,
#       语义统一为 "安装后 $INSTALL_DIR/config/ 的母本".
#   包内结构不变: 仍是 $PKG_DIR/config/hub_app.toml.
#
# ★ x86 源码树暂时没有顶层 config/hub_app.toml (仍在 hub_app/config/ 下),
#   因此按"顶层单源 → 模块内"的顺序回退, 而不是静默跳过 (跳过 = 装了不生效).
HUB_APP_TOML=""
for candidate in "$HUB_DIR/config/hub_app.toml" "$HUB_APP_DIR/config/hub_app.toml"; do
    if [ -f "$candidate" ]; then
        HUB_APP_TOML="$candidate"
        break
    fi
done
if [ -n "$HUB_APP_TOML" ]; then
    cp "$HUB_APP_TOML" "$PKG_DIR/config/"
    echo "  🌐 复制 hub_app 配置 (来自 ${HUB_APP_TOML#$HUB_DIR/})"
else
    echo "  ⚠️  未找到 hub_app.toml (尝试过: $HUB_DIR/config/, $HUB_APP_DIR/config/)" >&2
fi

# 5b. 提示词配置 (config/prompts/)
if [ -d "$HUB_DIR/config/prompts" ]; then
    mkdir -p "$PKG_DIR/config/prompts"
    cp "$HUB_DIR/config/prompts"/*.json "$PKG_DIR/config/prompts/" 2>/dev/null || true
    echo "  🌐 复制提示词配置 (config/prompts/)"
fi
# 5c. nginx 站点配置
#
# ★ 文件名必须是 rivision-hub.conf: install-hub.sh 只认这一个名字
#   (/etc/nginx/sites-available/rivision-hub.conf).
#   x86 源码树里曾叫 rivision_hub.conf (下划线), 打包时被静默跳过,
#   结果是装了 Web UI 却没有站点配置, 80 端口不提供页面与 API 反代.
NGINX_SITE_CONF="$HUB_DIR/config/rivision-hub.conf"
if [ ! -f "$NGINX_SITE_CONF" ]; then
    echo "  ⚠️  未找到 nginx 站点配置: $NGINX_SITE_CONF (安装后需手动配置)" >&2
else
    cp "$NGINX_SITE_CONF" "$PKG_DIR/config/"
    echo "  🌐 复制 nginx 配置 (config/rivision-hub.conf)"
fi

# 6. hub_ai 三方库 (ort + mpp)
for sub in spacemit-ort spacemit-mpp; do
    if [ -d "$HUB_AI_DIR/third_party/$sub/lib" ]; then
        echo "  📚 复制 hub_ai $sub 库..."
        cp -n "$HUB_AI_DIR/third_party/$sub"/lib/*.so* "$PKG_DIR/lib/" 2>/dev/null || true
    fi
done

# 7. service 文件 + 安装脚本
# 重要: install-hub.sh 不使用 dist/services/*.service (改为脚本动态生成, 见 install-hub.sh line 413)
# 因此 pack-hub.sh 也无需复制 service 文件到分发包
# 但为兼容性考虑 (用户可能用 dist/services/ 手工 install), 仍复制
for svc in hub-app hub-ai; do
    if [ -f "$TPL_DIR/rivision-$svc.service" ]; then
        cp "$TPL_DIR/rivision-$svc.service" "$PKG_DIR/services/"
        echo "  📋 复制 rivision-$svc.service"
    fi
done

# 7b. 磁盘保护配置 (bug #disk-full-crash-loop, 2026-11-04)
#
#     与 Worker 侧同源: 70 节点 /var/log 占 53G 把 117G 分区写满,
#     Worker 崩溃循环 11 小时. 这四个文件由 install-hub.sh 安装到系统目录:
#       rsyslog-50-default.conf          → /etc/rsyslog.d/50-default.conf
#       logrotate-rsyslog                → /etc/logrotate.d/rsyslog
#       logrotate-rivision-hub           → /etc/logrotate.d/rivision-hub
#       journald-rivision-ratelimit.conf  → /etc/systemd/journald.conf.d/10-rivision-ratelimit.conf
#
#     ★ journald 那份是**兜底**: rsyslog 的 stop 规则只拦落盘路径,
#       journald 是独立读 /dev/kmsg 的 ⇒ 不受 rsyslog 规则影响.
#       实测 187 节点 journald 已达 1.9G 且 SystemMaxUse 未设置 ⇒ 无上限.
for guard in rsyslog-50-default.conf logrotate-rsyslog logrotate-rivision-hub journald-rivision-ratelimit.conf; do
    src="$TPL_DIR/$guard"
    dst="$PKG_DIR/services/$guard"
    if [ -f "$src" ]; then
        cp "$src" "$dst"
        echo "  ✅ 复制磁盘保护配置: services/$guard"
    else
        echo "  ⚠️  磁盘保护配置不存在: $src"
    fi
done
cp "$TPL_DIR/install-hub.sh" "$PKG_DIR/install.sh" && chmod +x "$PKG_DIR/install.sh"
cp "$TPL_DIR/uninstall-hub.sh" "$PKG_DIR/uninstall.sh" 2>/dev/null && chmod +x "$PKG_DIR/uninstall.sh"
cp "$TPL_DIR/README-hub.md" "$PKG_DIR/README.md" 2>/dev/null && echo "  📋 复制 README"

# 8. llama.cpp + ort 共享库 (.so)
#
# ★ x86_64: llama.cpp 的默认 CMake 配置输出**共享库** (libggml*.so,
#   libllama.so, ...), 而 llama-server 在运行期从 lib/ 解析它们
#   (systemd: LD_LIBRARY_PATH=$INSTALL_DIR/lib). 旧实现只复制可执行文件,
#   在干净主机上 llama-server 直接起不来.
#
#   因此这里遍历整个 llama.cpp / onnxruntime 目录树收集 .so*:
#     - 用 -a 保留 soname 符号链 (libggml.so -> libggml.so.0 -> libggml.so.0.0.0),
#       否则 DT_NEEDED 里的 soname 找不到;
#     - 不用 cp -n: 同名库来自不同构建子目录时内容一致, 覆盖无害,
#       而 -n 会在第一次复制出错后静默保留残缺文件.
if [ -d "$HUB_LLAMA_DIR" ] || [ -d "$HUB_ORT_DIR" ]; then
    echo "  📚 收集 llama.cpp / ort 共享库..."
    while IFS= read -r so; do
        cp -a "$so" "$PKG_DIR/lib/"
    done < <(find "$HUB_LLAMA_DIR" "$HUB_ORT_DIR" -name '*.so*' \( -type f -o -type l \) 2>/dev/null)
fi

# 8b. 依赖自检 (仅 amd64, 构建机架构)
#
#   目标: "包内可执行文件在没有原构建树的主机上也能启动".
#   - 缺失的库若在构建树里存在 ⇒ 是打包遗漏, 直接失败;
#   - 缺失的库若构建树里也没有 ⇒ 属于目标机系统库, 仅告警.
if [ "$GOARCH" = "amd64" ] && command -v ldd >/dev/null 2>&1 && command -v file >/dev/null 2>&1; then
    for exe in "$PKG_DIR/bin/"*; do
        [ -f "$exe" ] || continue
        file "$exe" | grep -q 'ELF.*x86-64' || continue
        mapfile -t missing < <(LD_LIBRARY_PATH="$PKG_DIR/lib" ldd "$exe" 2>/dev/null \
            | awk '/not found/ {print $1}' | sort -u)
        [ "${#missing[@]}" -eq 0 ] && continue
        for lib in "${missing[@]}"; do
            if find "$HUB_LLAMA_DIR" "$HUB_ORT_DIR" -name "$lib" -print -quit 2>/dev/null | grep -q .; then
                echo "  ❌ 打包遗漏: $(basename "$exe") 需要 $lib (构建树中存在, 但未复制到 lib/)"
                exit 1
            fi
        done
        echo "  ⚠️  $(basename "$exe") 缺少系统库: ${missing[*]} (不在构建树中, 需由目标机提供)"
    done
fi

# 9. 模型同步
if [ -d "$HUB_MODELS_DIR" ]; then
    "$SYNC_MODELS" "$HUB_MODELS_DIR" "$PKG_DIR/models" "LLM模型"
fi

# 10. manifest.json
printf '{"name":"%s","version":"%s","git":"%s","time":"%s","user":"%s","host":"%s","platform":"%s/%s"}' \
    "$HUB_BIN_NAME" "$VERSION" "$GIT_COMMIT" "$TIMESTAMP" "$BUILD_USER" "$BUILD_HOST" "$GOOS" "$GOARCH" \
    > "$PKG_DIR/.rivision/manifest.json"

# 11. SHA256SUMS
(cd "$PKG_DIR" && find . -not -path './.rivision/*' -not -path './models/*' -type f -print0 2>/dev/null \
    | xargs -0 sha256sum > .rivision/SHA256SUMS 2>/dev/null || true)

echo "  ✅ Hub 分发包完成: $PKG_DIR"
