#!/bin/bash
# scripts/setup-deps.sh — 从 archive.spacemit.com 下载模型和视频文件
#
# 用法:
#   ./scripts/setup-deps.sh           # 下载全部
#   ./scripts/setup-deps.sh --models  # 仅模型
#   ./scripts/setup-deps.sh --videos  # 仅视频
#   ./scripts/setup-deps.sh --dry-run # 预览（不实际下载）
#   ./scripts/setup-deps.sh --help    # 帮助
#
# 前提: K3 上已安装 SpaceMIT AI SDK（ORT + llama.cpp 系统自带）
set -e

# === 配置 ===
BASE_URL="https://archive.spacemit.com/spacemit-ai/model_zoo"
# 预编译二进制归档目录 (qdrant / go2rtc 等)
BINARIES_URL="https://archive.spacemit.com/spacemit-ai/rivision/binaries"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"

# curl 公共参数: -k 跳过自签名证书验证, -L 跟随重定向, -f 失败时返回错误码
CURL_OPTS="-kLf --connect-timeout 15 --retry 3 --retry-delay 5"

# 默认全部下载
DO_MODELS=true
DO_VIDEOS=true
DO_BINARIES=true
DRY_RUN=false

# 选择器可叠加: 只要显式给出过 --models/--videos/--binaries, 就只下载这几类.
# 修复前每个选择器都会把其它类别置 false (后写的覆盖先写的),
# 于是 `--models --videos` 实际只下载视频, 与 README 描述不符.
SELECTED=false
for arg in "$@"; do
    case "$arg" in
        --models|--videos|--binaries)
            if [ "$SELECTED" = false ]; then
                DO_MODELS=false; DO_VIDEOS=false; DO_BINARIES=false
                SELECTED=true
            fi
            case "$arg" in
                --models)   DO_MODELS=true ;;
                --videos)   DO_VIDEOS=true ;;
                --binaries) DO_BINARIES=true ;;
            esac
            ;;
        --dry-run) DRY_RUN=true ;;
        --help|-h)
            echo "用法: $0 [--models] [--videos] [--binaries] [--dry-run]"
            echo ""
            echo "选项 (可叠加, 省略则全部下载):"
            echo "  --models   下载模型文件"
            echo "  --videos   下载视频文件"
            echo "  --binaries 下载二进制依赖 (go2rtc / qdrant)"
            echo "  --dry-run  预览下载列表（不实际下载）"
            echo ""
            echo "下载源: $BASE_URL"
            exit 0
            ;;
    esac
done

log()  { echo -e "\033[32m[setup]\033[0m $1"; }
warn() { echo -e "\033[33m[warn]\033[0m $1"; }
err()  { echo -e "\033[31m[error]\033[0m $1"; }

# 下载单个文件: download_file <url> <dest>
download_file() {
    local url="$1" dest="$2"
    local filename
    filename=$(basename "$dest")

    if [ -f "$dest" ]; then
        # 已存在则跳过（断点续传场景可改为 -C -）
        log "  [skip] $filename (已存在)"
        return 0
    fi

    if [ "$DRY_RUN" = true ]; then
        log "  [dry-run] $url -> $dest"
        return 0
    fi

    mkdir -p "$(dirname "$dest")"
    log "  [download] $filename ..."
    if curl $CURL_OPTS --progress-bar -o "$dest" "$url"; then
        log "  [ok] $filename ($(du -h "$dest" | cut -f1))"
    else
        err "  [fail] $filename"
        rm -f "$dest"
        return 1
    fi
}

# === 连通性检查 ===
log "检查下载源: $BASE_URL"
if ! curl $CURL_OPTS -s -o /dev/null "$BASE_URL/"; then
    err "下载源不可达: $BASE_URL"
    err "请检查网络连接"
    exit 1
fi
log "下载源可达"
echo ""

# ============================================================
# 模型文件
# ============================================================
if [ "$DO_MODELS" = true ]; then
    log "=== 下载模型文件 ==="

    # --- rivision_hub: LLM 推理模型 (hub_ai → llama-server) ---
    # hub_ai.yaml 的 model.model_path 指向 $HUB_DIR/models/llm/.
    # 架构重整后, 仓库内只剩这一个推理模型依赖 (ONNX 视觉模型已随
    # rivision_node / rivision_cli / rivision_embed 一并移除).
    log "[rivision_hub] LLM 推理模型"
    download_file "$BASE_URL/llm/Qwen3-0.6B-Q4_K_M.gguf" \
        "$ROOT/src/rivision_hub/models/llm/Qwen3-0.6B-Q4_K_M.gguf"

    echo ""
fi

# ============================================================
# 视频文件
# ============================================================
if [ "$DO_VIDEOS" = true ]; then
    log "=== 下载视频文件 ==="

    # ★ 视频统一放到 tools/rivision_sim/mp4path/:
    #   run.sh 与 config/gb28181.yaml 都在该目录下读取 cam1.mp4 / cam2.mp4.
    #   修复前下载到已删除的 src/rivision_owl/mp4path, 全新检出后即使下载成功,
    #   默认模拟流也找不到文件.
    log "[rivision_sim] 测试视频"
    for f in cam1.mp4 cam2.mp4; do
        download_file "$BASE_URL/assets/video/rivision/rivision_owl/$f" \
            "$ROOT/tools/rivision_sim/mp4path/$f"
    done

    echo ""
fi

# ============================================================
# 二进制依赖 (qdrant / go2rtc)
# ============================================================
# qdrant 官方不提供 riscv64 预编译包，需在 RISC-V64 Linux 上独立编译
# （见 docs/qdrant-riscv64/）。编译产物约 121 MB，超过 GitHub 单文件
# 100 MB 限制，因此不入 git，由本脚本从归档服务器下载并校验。
if [ "$DO_BINARIES" = true ]; then
    log "=== 下载二进制依赖 ==="

    # download_verified <url> <dest> <sha256>
    #
    # ★ 先处理 dry-run, 再做任何文件变更:
    #   README 推荐用 --binaries --dry-run 预览, 而用户也可能把自行编译的
    #   qdrant 放在同一路径. 旧实现先 rm -f 掉"校验不符"的旧文件, 再进入
    #   dry-run 分支 ⇒ 预览结束后二进制就没了, make worker 无法继续.
    #
    # ★ 实际更新时先下载到临时文件, 校验通过后再原子替换:
    #   下载/校验失败都不会破坏原有可用文件.
    download_verified() {
        local url="$1" dest="$2" want="$3"
        local got tmp

        if [ -f "$dest" ]; then
            got=$(sha256sum "$dest" | awk '{print $1}')
            if [ "$got" = "$want" ]; then
                log "  [skip] $(basename "$dest") (已存在且校验通过)"
                return 0
            fi
            if [ "$DRY_RUN" = true ]; then
                log "  [dry-run] $(basename "$dest") 校验不符, 将重新下载 (预览模式不修改文件)"
                log "  [dry-run] $url -> $dest"
                return 0
            fi
            warn "  [stale] $(basename "$dest") 校验不符，重新下载"
        elif [ "$DRY_RUN" = true ]; then
            log "  [dry-run] $url -> $dest"
            return 0
        fi

        mkdir -p "$(dirname "$dest")"
        tmp="${dest}.tmp.$$"
        rm -f "$tmp"   # 清理上次中断留下的同名临时文件 (download_file 会跳过已存在文件)

        if ! download_file "$url" "$tmp"; then
            rm -f "$tmp"
            return 1
        fi

        got=$(sha256sum "$tmp" | awk '{print $1}')
        if [ "$got" != "$want" ]; then
            err "  [checksum] $(basename "$dest") 校验失败"
            err "    期望: $want"
            err "    实际: $got"
            rm -f "$tmp"
            return 1
        fi

        # 校验通过才替换原件 (原子 rename, 同一文件系统).
        mv -f "$tmp" "$dest"
        log "  [ok] $(basename "$dest") sha256 校验通过"
    }

    download_verified \
        "$BINARIES_URL/qdrant-riscv64" \
        "$ROOT/src/rivision_worker/third_party/qdrant/bin/qdrant" \
        "256b60c119890d41965b52c7b1b7c54f029cb0dbcb700047184755870fa1db2f"

    echo ""
fi

log "完成！"
echo ""
log "下一步:"
log "  1. 确认 K3 已安装 SpaceMIT AI SDK (ORT + llama.cpp)"
log "  2. 确认 Go 1.25+ 已安装: go version"
log "  3. 构建: cd build && make hub   # 或 make worker / make hub_x64"
