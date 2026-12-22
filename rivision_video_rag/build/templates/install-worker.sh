#!/bin/bash
# ============================================================
# rivision-worker v3 安装脚本 (智能增量版)
#
# v3 三进程架构:
#   - vision-taskd 通过 DEB 安装 (apt install)
#   - go2rtc + qdrant 是 prebuilt 二进制, 直接放在 bin/
#   - 两个独立 systemd service: worker-app(含go2rtc) / qdrant
#   - worker 配置: config/worker_app.yaml (唯一配置文件)
#
# 策略:
#   - 新安装: 创建目录，复制所有文件
#   - 升级: 逐文件 checksum 比较，只复制有变化的文件
#   - 大文件优先比较 size，再比较 cksum (避免对 GB 级文件做完整 hash)
#   - 模型文件智能同步: 只复制不同的文件
#   - 服务运行时自动停止后再替换二进制
# ============================================================
set -o pipefail

DEFAULT_INSTALL_DIR="/opt/rivision/rivision-worker"
INSTALL_DIR="${RIVISION_INSTALL_DIR:-$DEFAULT_INSTALL_DIR}"
CURRENT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# ── 提权: 默认安装路径自动 sudo ──────────────────────────
if [ "$EUID" -ne 0 ] && [ "$INSTALL_DIR" = "$DEFAULT_INSTALL_DIR" ] && ! $DRY_RUN; then
    exec sudo --preserve-env=RIVISION_INSTALL_DIR,RIVISION_HUB_ADDRESS,WORKER_HUB_ADDRESS "$0" "$@"
fi

if [ -z "$INSTALL_DIR" ] || [ "$INSTALL_DIR" = "/" ] || [[ "$INSTALL_DIR" != /* ]]; then
    echo "错误: 安装目录必须是非根目录的绝对路径: $INSTALL_DIR" >&2
    exit 2
fi

# 颜色
GREEN='\033[0;32m'; YELLOW='\033[1;33m'; RED='\033[0;31m'; BLUE='\033[1;34m'; NC='\033[0m'

on_error() {
    local exit_code=$?
    echo -e "${RED}❌ 安装失败${NC} (退出码: $exit_code, 行: ${BASH_LINENO[0]}, 命令: $BASH_COMMAND)" >&2
    exit "$exit_code"
}
trap on_error ERR
# 关闭 set -e, 让比较函数用 0/1/2 表示“相同/不同/不存在”而不是被
# 误判为致命错误。失败通过 run_or_die + trap 显式处理。
set +e

sudo_if() {
    if [ "$EUID" -eq 0 ]; then "$@"; else sudo "$@" || { echo -e "${RED}⚠ sudo 执行失败: $*${NC}"; return 1; }; fi
}

# ── 服务运行用户 (用于目录权限) ─────────────────────────────
INSTALL_USER="${SUDO_USER:-$(id -un)}"
INSTALL_GROUP="${SUDO_USER:+$(id -gn $SUDO_USER)}"
if [ -z "$INSTALL_GROUP" ]; then
    INSTALL_GROUP=$(id -gn)
fi

DRY_RUN=false
SKIP_PROMPT=false
SKIP_SERVICE=false
SKIP_MODELS=false
START_SERVICE=false

# ── 参数解析 ─────────────────────────────────────────
for arg in "$@"; do
    case "$arg" in
        --dry-run|-n)
            DRY_RUN=true
            echo "  ⚠️  演练模式 (dry-run): 仅显示将要执行的操作，不会实际修改文件"
            echo ""
            ;;
        --skip-prompt)
            SKIP_PROMPT=true
            ;;
        --skip-service)
            SKIP_SERVICE=true
            ;;
        --start-service)
            START_SERVICE=true
            ;;
        --skip-models)
            SKIP_MODELS=true
            ;;
        --help|-h)
            echo "用法: $0 [--dry-run] [--skip-prompt] [--skip-service] [--skip-models]"
            echo ""
            echo "选项:"
            echo "  --dry-run, -n    演练模式: 显示将执行的操作，但不实际写入"
            echo "  --skip-prompt    跳过管理员权限确认"
            echo "  --skip-service   不安装 systemd 服务"
            echo "  --skip-models    跳过模型文件同步"
            exit 0
            ;;
    esac
done

if $DRY_RUN; then
    DRY_RUN_MARK="[DRY-RUN] "
    check_sudo() { :; }
    sudo_if()  { echo "${YELLOW}[DRY-RUN]${NC} $*"; }
else
    DRY_RUN_MARK=""
    check_sudo() {
        if [ "$EUID" -ne 0 ]; then
            echo -e "${YELLOW}需要管理员权限...${NC}"
            if ! sudo -n true 2>/dev/null; then
                echo -e "${YELLOW}提示: 后续操作可能需要 sudo 密码${NC}"
            fi
        fi
    }
    run_or_die() {
        "$@"
        local rc=$?
        if [ $rc -ne 0 ]; then
            echo -e "${RED}❌ 命令失败 (rc=$rc): $*${NC}" >&2
            exit $rc
        fi
    }
    sudo_if() {
        if [ "$EUID" -eq 0 ]; then
            run_or_die "$@"
        else
            sudo "$@"
            if [ $? -ne 0 ]; then
                echo -e "${RED}⚠ sudo 执行失败: $*${NC}" >&2
                exit 1
            fi
        fi
    }
fi

# ============================================================
# 文件比较工具函数
# ============================================================

# 比较单个文件: src vs dst
# 返回 0 = 相同, 1 = 不同, 2 = 目标不存在
compare_file() {
    local src="$1"
    local dst="$2"

    if [ ! -f "$src" ]; then
        return 2
    fi

    if [ ! -f "$dst" ]; then
        return 2
    fi

    local src_size dst_size
    src_size=$(stat -c%s "$src" 2>/dev/null)
    dst_size=$(stat -c%s "$dst" 2>/dev/null)
    if [ "$src_size" != "$dst_size" ]; then
        return 1
    fi

    if [ "$src_size" -gt 1048576 ]; then
        local src_sum dst_sum
        src_sum=$(cksum "$src" 2>/dev/null | awk '{print $1}')
        dst_sum=$(cksum "$dst" 2>/dev/null | awk '{print $1}')
        if [ "$src_sum" != "$dst_sum" ]; then
            return 1
        fi
        return 0
    fi

    if ! cmp -s "$src" "$dst"; then
        return 1
    fi

    return 0
}

# 比较整个目录: src/ vs dst/
# 返回 0 = 相同, 1 = 不同, 2 = 目标不存在
compare_dir() {
    local src="$1"
    local dst="$2"

    if [ ! -d "$src" ]; then
        return 2
    fi

    if [ ! -d "$dst" ]; then
        return 2
    fi

    # 比较文件数量
    local src_count=$(find "$src" -type f | wc -l)
    local dst_count=$(find "$dst" -type f | wc -l)
    if [ "$src_count" -ne "$dst_count" ]; then
        return 1
    fi

    # 比较每个文件
    while IFS= read -r -d '' src_file; do
        local rel="${src_file#$src/}"
        local dst_file="$dst/$rel"
        local r
        r=0
        compare_file "$src_file" "$dst_file" || r=$?
        if [ "$r" -ne 0 ]; then
            return 1
        fi
    done < <(find "$src" -type f -print0 | sort -z)
    # also need to check dst has no extra files
    while IFS= read -r -d '' dst_file; do
        local rel="${dst_file#$dst/}"
        local src_file="$src/$rel"
        if [ ! -f "$src_file" ]; then
            return 1
        fi
    done < <(find "$dst" -type f -print0 | sort -z)

    return 0
}

# 复制单个文件 (带比较)
copy_file() {
    local src="$1"
    local dst="$2"
    local label="$3"
    local size_human=""
    COPY_CHANGED=false

    if [ -f "$src" ]; then
        size_human=$(du -sh "$src" 2>/dev/null | cut -f1)
    fi

    local result
    result=0
    compare_file "$src" "$dst" || result=$?

    case $result in
        0)
            echo -e "  ${DRY_RUN_MARK}${GREEN}✓${NC}  $label (未变, $size_human)   → 跳过"
            return 0
            ;;
        1)
            COPY_CHANGED=true
            if [ -n "$DRY_RUN_MARK" ]; then
                echo -e "  ${DRY_RUN_MARK}${YELLOW}⚡${NC}  $label ($size_human)   → 将更新"
                return 1
            fi
            sudo_if mkdir -p "$(dirname "$dst")"
            sudo_if cp "$src" "$dst"
            echo -e "  ${DRY_RUN_MARK}${YELLOW}⚡${NC}  $label ($size_human)   → 已更新"
            return 1
            ;;
        2)
            COPY_CHANGED=true
            if [ -n "$DRY_RUN_MARK" ]; then
                echo -e "  ${DRY_RUN_MARK}${GREEN}+${NC}  $label ($size_human)   → 将新增"
                return 1
            fi
            sudo_if mkdir -p "$(dirname "$dst")"
            sudo_if cp "$src" "$dst"
            echo -e "  ${DRY_RUN_MARK}${GREEN}+${NC}  $label ($size_human)   → 新增"
            return 1
            ;;
    esac
}

# 复制目录 (带比较)
copy_dir() {
    local src="$1"
    local dst="$2"
    local label="$3"
    COPY_CHANGED=false

    if [ ! -d "$src" ]; then
        return 0
    fi

    local src_size
    src_size=$(du -sh "$src" 2>/dev/null | cut -f1)

    local result
    result=0
    compare_dir "$src" "$dst" || result=$?

    case $result in
        0)
            echo -e "  ${DRY_RUN_MARK}${GREEN}✓${NC}  $label ($src_size) → 目录未变, 跳过"
            return 0
            ;;
        1|2)
            COPY_CHANGED=true
            sudo_if mkdir -p "$dst"
            if [ -n "$DRY_RUN_MARK" ]; then
                echo -e "  ${DRY_RUN_MARK}${YELLOW}⚡${NC}  $label ($src_size) → 将同步"
                return 1
            fi
            #   compare_dir 已完成变更检测, 直接走 cp 路径即可.
            sudo_if mkdir -p "$dst"
            sudo_if cp -a "$src/." "$dst/"
            echo -e "  ${DRY_RUN_MARK}${YELLOW}⚡${NC}  $label ($src_size) → 已同步"
            return 1
            ;;
    esac
}

# ============================================================
# 模型文件智能同步 (只复制有变化的文件)
# ============================================================
sync_models() {
    local src="$1"
    local dst="$2"

    if [ ! -d "$src" ] || [ -z "$(ls -A "$src" 2>/dev/null)" ]; then
        return 0
    fi

    echo ""
    echo "  🧠 智能同步模型文件 (大文件比较 size + cksum)..."

    local updated_count skipped_count new_count
    updated_count=0
    skipped_count=0
    new_count=0

    while IFS= read -r -d '' src_file; do
        local rel dst_file size_human result
        rel="${src_file#$src/}"
        dst_file="$dst/$rel"
        size_human=$(du -sh "$src_file" 2>/dev/null | cut -f1)

        result=0
        compare_file "$src_file" "$dst_file" || result=$?

        case $result in
            0)
                echo -e "  ${DRY_RUN_MARK}${GREEN}✓${NC}  $rel ($size_human) → 跳过"
                skipped_count=$((skipped_count+1))
                ;;
            1)
                if [ -n "$DRY_RUN_MARK" ]; then
                    echo -e "  ${DRY_RUN_MARK}${YELLOW}⚡${NC}  $rel ($size_human) → 将更新"
                else
                    sudo_if mkdir -p "$(dirname "$dst_file")"
                    sudo_if cp "$src_file" "$dst_file"
                    echo -e "  ${YELLOW}⚡${NC}  $rel ($size_human) → 已更新"
                fi
                updated_count=$((updated_count+1))
                ;;
            2)
                if [ -n "$DRY_RUN_MARK" ]; then
                    echo -e "  ${DRY_RUN_MARK}${GREEN}+${NC}  $rel ($size_human) → 将新增"
                else
                    sudo_if mkdir -p "$(dirname "$dst_file")"
                    sudo_if cp "$src_file" "$dst_file"
                    echo -e "  ${GREEN}+${NC}  $rel ($size_human) → 新增"
                fi
                new_count=$((new_count+1))
                ;;
        esac
    done < <(find "$src" -type f -print0 | sort -z)

    echo ""
    echo -e "  模型同步完成: 更新 $updated_count, 新增 $new_count, 跳过 $skipped_count"

    [ $updated_count -gt 0 ] || [ $new_count -gt 0 ]
}

# copy_file/copy_dir 通过 COPY_CHANGED 表达状态，避免 set -e 误判。
track_copy() {
    COPY_CHANGED=false
    "$@"
    if $COPY_CHANGED; then
        updated_count=$((updated_count+1))
    else
        skipped_count=$((skipped_count+1))
    fi
}

# ============================================================
# 主流程
# ============================================================

# ── 版本 & 包大小提取 ────────────────────────────────
IS_UPGRADE=false
SERVICE_WAS_ACTIVE=false
if [ -d "$INSTALL_DIR" ] && [ -f "$INSTALL_DIR/.rivision/manifest.json" ]; then
    IS_UPGRADE=true
fi

# 全新安装时默认启动服务，升级时由 SERVICE_WAS_ACTIVE 控制
if ! $IS_UPGRADE; then
    START_SERVICE=true
fi

VERSION="unknown"
if [ -f "$CURRENT_DIR/.rivision/manifest.json" ]; then
    VERSION=$(grep -o '"version"[[:space:]]*:[[:space:]]*"[^"]*"' "$CURRENT_DIR/.rivision/manifest.json" 2>/dev/null | head -1 | sed 's/.*"version"[[:space:]]*:[[:space:]]*"//;s/"//' || true)
fi

TOTAL_SIZE=$(du -sh "$CURRENT_DIR" 2>/dev/null | cut -f1 || echo "unknown")

SERVICE_USER="${SUDO_USER:-$(id -un)}"
echo ""
echo "╔═══════════════════════════════════════════════════════════╗"
echo "║  📥 安装 rivision-worker                             ║"
echo "╚═══════════════════════════════════════════════════════════╝"
echo "  版本: $VERSION"
echo "  来源: $CURRENT_DIR"
echo "  目标: $INSTALL_DIR"
echo "  服务用户: $SERVICE_USER"
echo "  包大小: $TOTAL_SIZE"
echo "  模式: $(if $IS_UPGRADE; then echo "升级"; else echo "全新安装"; fi)"
echo ""

check_sudo

# ── 升级时: 停止旧服务 ──────────────────────────────
# v3: 两个 service: rivision-worker-app(含内嵌go2rtc) / rivision-worker-qdrant
# 兼容 v2: 也尝试停止旧 v2 服务 (worker-ai, worker-ai-vlm, rivision-worker)
if $IS_UPGRADE; then
    echo "检测到已有安装，执行增量升级..."
    if command -v systemctl >/dev/null 2>&1; then
        for svc in rivision-worker-app rivision-worker-ai rivision-worker-ai-vlm; do
            if systemctl is-active --quiet "$svc" 2>/dev/null; then
                SERVICE_WAS_ACTIVE=true
                echo "停止服务 ($svc)..."
                sudo_if systemctl stop "$svc"
                echo "  ✅ $svc 已停止"
            fi
        done
        if [ -f "/etc/systemd/system/rivision-worker.service" ]; then
            sudo_if systemctl stop rivision-worker 2>/dev/null || true
            sudo_if rm -f /etc/systemd/system/rivision-worker.service
        fi
    fi
fi

# ── 创建目录结构 ─────────────────────────────────
echo ""
echo "准备目录..."
for subdir in bin lib config logs data services models .rivision; do
    sudo_if mkdir -p "$INSTALL_DIR/$subdir"
done
sudo_if chown "$INSTALL_USER:$INSTALL_GROUP" "$INSTALL_DIR"
sudo_if chown -R "$INSTALL_USER:$INSTALL_GROUP" "$INSTALL_DIR/logs" "$INSTALL_DIR/data" 2>/dev/null || true

# ── qdrant 数据目录 (FHS 合规, 必须在 daemon-reload/start 之前就绪) ──
# rivision-worker-qdrant.service 通过 ReadWritePaths= 限制 qdrant 只能写这些目录,
# systemd 在 spawn 前会校验路径存在. 缺失任何一个都会导致:
#   Failed to set up mount namespacing: ... : No such file or directory
#   status=226/NAMESPACE
for qdir in \
    /var/lib/rivision/qdrant/storage \
    /var/lib/rivision/qdrant/archive \
    /var/cache/rivision/qdrant/snapshots \
    /var/cache/rivision/qdrant/tmp \
    /var/log/rivision/qdrant; do
    sudo_if mkdir -p "$qdir"
    sudo_if chown "$INSTALL_USER:$INSTALL_GROUP" "$qdir"
done
echo "  ✅ 目录就绪 (含 qdrant 数据目录)"

# ── 逐文件复制 + 比较 ──────────────────────────────
echo ""
echo "复制/同步文件:"

updated_count=0
skipped_count=0

# 1. worker_app 二进制 (v3: 由 make worker 产出, 命名与 v2 对齐为 worker_app)
if [ -f "$CURRENT_DIR/bin/worker_app" ]; then
    track_copy copy_file "$CURRENT_DIR/bin/worker_app" "$INSTALL_DIR/bin/worker_app" "worker_app (Go)"
    sudo_if chmod +x "$INSTALL_DIR/bin/worker_app"
else
    echo -e "${RED}❌ 分发包缺少必需文件: bin/worker_app${NC}" >&2
    echo -e "${RED}   请先运行: cd build_v3 && make worker${NC}" >&2
    exit 1
fi

# 2. go2rtc (prebuilt, RISC-V64)
if [ -f "$CURRENT_DIR/bin/go2rtc" ]; then
    track_copy copy_file "$CURRENT_DIR/bin/go2rtc" "$INSTALL_DIR/bin/go2rtc" "go2rtc (媒体服务)"
    sudo_if chmod +x "$INSTALL_DIR/bin/go2rtc"
fi

# 3. qdrant (prebuilt, RISC-V64)
if [ -f "$CURRENT_DIR/bin/qdrant" ]; then
    track_copy copy_file "$CURRENT_DIR/bin/qdrant" "$INSTALL_DIR/bin/qdrant" "qdrant (向量数据库)"
    sudo_if chmod +x "$INSTALL_DIR/bin/qdrant"
fi

# 4. 共享库 (lib/) - v3 通常无 .so (vision-taskd 自带运行时)
if [ -d "$CURRENT_DIR/lib" ] && [ -n "$(ls -A "$CURRENT_DIR/lib" 2>/dev/null)" ]; then
    track_copy copy_dir "$CURRENT_DIR/lib" "$INSTALL_DIR/lib" "共享库 (lib/)"
fi

# ── 节点标识推导 (必须在配置文件复制前执行) ────────────────────
# 用于注入到 worker_app.yaml 和 systemd service 文件
_node_id=""
_worker_name=""
_controller_id=""

# ── 推导 node_id (物理唯一标识) ──
if [ -n "$WORKER_NODE_ID" ]; then
    _node_id="$WORKER_NODE_ID"
elif [ -n "$WORKER_MAC" ]; then
    _node_id="worker-mac-${WORKER_MAC: -8}"  # 大写, 末 8 位
elif command -v ip >/dev/null 2>&1; then
    mac=$(ip link show 2>/dev/null | grep -oE 'link/ether [0-9a-f:]+' | head -1 | awk '{print toupper($2)}' | tr -d ':' | tail -c 8) || true
    [ -n "$mac" ] && _node_id="worker-mac-$mac"
fi
[ -z "$_node_id" ] && _node_id=""  # 留空兜底

# ── 推导 name (人类可读标识) ──
if [ -n "$WORKER_NAME" ]; then
    _worker_name="$WORKER_NAME"
elif command -v ip >/dev/null 2>&1; then
    ip1=$(ip route get 1.1.1.1 2>/dev/null | grep -oP 'src \K[\d.]+' | cut -d. -f4) || true
    [ -n "$ip1" ] && _worker_name="worker-ip-$ip1"
fi
[ -z "$_worker_name" ] && _worker_name=""  # 留空兜底

# controller_id 与 node_id 一致
_controller_id="$_node_id"

# 调试输出 (仅全新安装时)
if ! $IS_UPGRADE; then
    if [ -n "$WORKER_NODE_ID" ]; then
        echo "  🔖 node_id 注入源: WORKER_NODE_ID 环境变量 = $_node_id"
    elif [ -n "$WORKER_MAC" ]; then
        echo "  🔖 node_id 注入源: WORKER_MAC 环境变量 = $_node_id"
    elif command -v ip >/dev/null 2>&1 && ip link show >/dev/null 2>&1; then
        echo "  🔖 node_id 注入源: 系统 MAC = $_node_id"
    fi
    [ -z "$_node_id" ] && echo "  ⚠️  node_id: 无可用源, 留空"
    if [ -n "$WORKER_NAME" ]; then
        echo "  🔖 name 注入源: WORKER_NAME 环境变量 = $_worker_name"
    elif [ -n "$ip1" ]; then
        echo "  🔖 name 注入源: IP 末 1 段 = $_worker_name"
    fi
    [ -z "$_worker_name" ] && echo "  ⚠️  name: 无可用源, 留空"
fi

# 5. 配置文件 (v3: 统一为 worker_app.yaml)
#    FORCE_CONFIG=1 时强制覆盖已有配置文件 (生产环境慎用)
#    注入节点标识: node_id, name, controller_id
if [ -f "$CURRENT_DIR/config/worker_app.yaml" ]; then
    if [ ! -f "$INSTALL_DIR/config/worker_app.yaml" ] || [ "${FORCE_CONFIG:-0}" = "1" ]; then
        # 使用 sed 注入节点标识后再复制
        if [ -n "$DRY_RUN_MARK" ]; then
            echo -e "  ${DRY_RUN_MARK}  worker_app.yaml → 将注入并复制"
        else
            sed -e "s|^\\( *node_id: *\\).*|\\1\"$_node_id\"|" \
                -e "s|^\\( *name: *\\).*|\\1\"$_worker_name\"|" \
                -e "s|^\\( *controller_id: *\\).*|\\1\"$_controller_id\"|" \
                "$CURRENT_DIR/config/worker_app.yaml" > "/tmp/.tmp-worker-app-$$.yaml"
            sudo_if cp "/tmp/.tmp-worker-app-$$.yaml" "$INSTALL_DIR/config/worker_app.yaml"
            rm -f "/tmp/.tmp-worker-app-$$.yaml"
            echo -e "  ${GREEN}+${NC}  worker_app.yaml → 已注入 node_id=\"$_node_id\" name=\"$_worker_name\""
        fi
    else
        echo -e "  ${GREEN}✓${NC}  worker_app.yaml → 已存在, 跳过 (设 FORCE_CONFIG=1 强制覆盖)"
        skipped_count=$((skipped_count+1))
    fi
fi

# go2rtc 配置: v3 不再使用 go2rtc.yaml，GortsplibRelay 动态生成配置

# 6c. qdrant.yaml (qdrant 向量数据库配置)
#   v3 设计: Qdrant 与 worker_app 部署在同一节点, 通过 127.0.0.1:6333 访问
#   Qdrant 由 systemd 独立管理 (rivision-worker-qdrant.service)
if [ -f "$CURRENT_DIR/config/qdrant.yaml" ]; then
    if [ ! -f "$INSTALL_DIR/config/qdrant.yaml" ] || [ "${FORCE_CONFIG:-0}" = "1" ]; then
        track_copy copy_file "$CURRENT_DIR/config/qdrant.yaml" "$INSTALL_DIR/config/qdrant.yaml" "qdrant.yaml"
    else
        echo -e "  ${GREEN}✓${NC}  qdrant.yaml → 已存在, 跳过 (设 FORCE_CONFIG=1 强制覆盖)"
        skipped_count=$((skipped_count+1))
    fi
fi

# systemd 服务文件 (v3: 两个独立 service)
#   1. rivision-worker-qdrant.service - Qdrant 向量数据库 (由 systemd 管理)
#   2. rivision-worker-app.service     - worker_app 主进程 (内嵌管理 go2rtc)

# qdrant systemd service
if [ -f "$CURRENT_DIR/services/rivision-worker-qdrant.service" ]; then
    track_copy copy_file "$CURRENT_DIR/services/rivision-worker-qdrant.service" "$INSTALL_DIR/services/rivision-worker-qdrant.service" "服务文件 (worker-qdrant)"
fi

# worker_app systemd service
if [ -f "$CURRENT_DIR/services/rivision-worker-app.service" ]; then
    track_copy copy_file "$CURRENT_DIR/services/rivision-worker-app.service" "$INSTALL_DIR/services/rivision-worker-app.service" "服务文件 (worker-app)"
fi

# 7. 模型文件 - 智能同步
if ! $SKIP_MODELS; then
    if [ -d "$CURRENT_DIR/models" ] && [ -n "$(ls -A "$CURRENT_DIR/models" 2>/dev/null)" ]; then
        if sync_models "$CURRENT_DIR/models" "$INSTALL_DIR/models"; then
            updated_count=$((updated_count+1))
        else
            skipped_count=$((skipped_count+1))
        fi
    fi
else
    echo ""
    echo "  ℹ️  跳过模型同步 (--skip-models)"
fi

# 8. manifest 和校验文件
if [ -d "$CURRENT_DIR/.rivision" ]; then
    for f in "$CURRENT_DIR/.rivision/"*; do
        [ -f "$f" ] || continue
        fname=$(basename "$f")
        track_copy copy_file "$f" "$INSTALL_DIR/.rivision/$fname" "元数据 (.rivision/$fname)"
    done
fi

# 8b. 卸载脚本与文档 (保留在安装目录, 便于后续运维: 卸载/查看说明)
#    install.sh 不保留 (首次安装后无意义)
if [ -f "$CURRENT_DIR/uninstall.sh" ]; then
    track_copy copy_file "$CURRENT_DIR/uninstall.sh" "$INSTALL_DIR/uninstall.sh" "卸载脚本 (uninstall.sh)"
    sudo_if chmod +x "$INSTALL_DIR/uninstall.sh"
fi
if [ -f "$CURRENT_DIR/README.md" ]; then
    track_copy copy_file "$CURRENT_DIR/README.md" "$INSTALL_DIR/README.md" "分发包说明 (README.md)"
fi
if [ -f "$CURRENT_DIR/VISION_TASK_README.md" ]; then
    track_copy copy_file "$CURRENT_DIR/VISION_TASK_README.md" "$INSTALL_DIR/VISION_TASK_README.md" "vision-taskd 安装说明"
fi

# ── 安装 vision-taskd (外部 DEB 包) ────────────────────────────
# v3 关键差异: vision-taskd 由外部 DEB 提供, 通过 apt 安装
echo ""
echo "检查 vision-taskd 安装状态..."
INSTALL_VISION_TASKD=false

# 检查是否已安装
if dpkg -s vision-taskd >/dev/null 2>&1; then
    VT_VER=$(dpkg-query -W -f='${Version}' vision-taskd 2>/dev/null)
    echo "  ✅ vision-taskd 已安装 (版本: $VT_VER)"
else
    # 查找本地 DEB 包
    DEB_FILE=""
    for f in vision-taskd_*.deb; do
        if [ -f "$f" ]; then
            DEB_FILE="$f"
            break
        fi
    done
    if [ -z "$DEB_FILE" ]; then
        echo -e "  ${YELLOW}⚠️  vision-taskd DEB 包未找到${NC}"
        echo "     预期位置: $CURRENT_DIR/vision-taskd_*.deb"
        echo "     请从内部源获取 DEB 包并放入分发包根目录"
    else
        echo "  📦 发现 DEB 包: $DEB_FILE"
        if [ -n "$DRY_RUN_MARK" ]; then
            echo "  ${DRY_RUN_MARK}⚡  vision-taskd → 将安装"
        else
            echo "  安装 vision-taskd (需要 sudo)..."
            if sudo dpkg -i "$DEB_FILE" 2>&1 | tail -5; then
                sudo apt-get install -f -y 2>&1 | tail -3 || true
                if dpkg -s vision-taskd >/dev/null 2>&1; then
                    VT_VER=$(dpkg-query -W -f='${Version}' vision-taskd 2>/dev/null)
                    echo "  ✅ vision-taskd 已安装 (版本: $VT_VER)"
                    INSTALL_VISION_TASKD=true
                else
                    echo -e "  ${RED}❌ vision-taskd 安装失败${NC}"
                fi
            else
                echo -e "  ${RED}❌ DEB 安装失败${NC}"
            fi
        fi
    fi
fi

# ── 安装 systemd 服务 (v3 三进程架构) ──────────────────────────
echo ""
echo "配置 systemd 服务 (rivision-worker v3 两进程架构)..."
echo "  1. rivision-worker-qdrant.service - Qdrant 向量数据库"
echo "  2. rivision-worker-app.service     - worker_app 主进程 (内嵌 go2rtc)"
if ! $SKIP_SERVICE && command -v systemctl >/dev/null 2>&1; then
    service_user="${SUDO_USER:-$(id -un)}"
    service_group="$(id -gn "$service_user" 2>/dev/null || id -gn)"

    # ── 安装 qdrant service ──
    if [ -f "$CURRENT_DIR/services/rivision-worker-qdrant.service" ]; then
        if [ -n "$DRY_RUN_MARK" ]; then
            echo -e "  ${DRY_RUN_MARK}⚡  rivision-worker-qdrant.service → 将注册"
        else
            # sed 输出到用户目录（不需要 sudo），然后 sudo cp 到 systemd 目录
            local_tmp="$CURRENT_DIR/.tmp-rivision-worker-qdrant.service.$$"
            sed -e "s|__INSTALL_DIR__|$INSTALL_DIR|g" \
                -e "s|__USER__|$service_user|g" \
                -e "s|__GROUP__|$service_group|g" \
                "$CURRENT_DIR/services/rivision-worker-qdrant.service" > "$local_tmp"
            sudo_if cp "$local_tmp" /etc/systemd/system/rivision-worker-qdrant.service
            sudo_if systemctl enable rivision-worker-qdrant.service
            rm -f "$local_tmp"
            echo "  ✅ rivision-worker-qdrant.service 已注册"
        fi
    fi

    # ── 安装 worker_app service ──
    # 注意: node_id/name/controller_id 已在前面推导完成，存储在 _node_id/_worker_name/_controller_id
    if [ -f "$CURRENT_DIR/services/rivision-worker-app.service" ]; then
        # ── 使用已推导的节点标识 ──
        # 注: 为兼容 upgrade 场景，变量名为 node_id/worker_name/controller_id
        node_id="$_node_id"
        worker_name="$_worker_name"
        controller_id="$_controller_id"

        if [ -n "$DRY_RUN_MARK" ]; then
            echo -e "  ${DRY_RUN_MARK}⚡  rivision-worker-app.service → 将注册 (node_id=$node_id)"
        else
            # sed 输出到用户目录（不需要 sudo），然后 sudo cp 到 systemd 目录
            local_tmp="$CURRENT_DIR/.tmp-rivision-worker-app.service.$$"
            sed -e "s|__INSTALL_DIR__|$INSTALL_DIR|g" \
                -e "s|__USER__|$service_user|g" \
                -e "s|__GROUP__|$service_group|g" \
                -e "s|__NODE_ID__|$node_id|g" \
                -e "s|__WORKER_NAME__|$worker_name|g" \
                "$CURRENT_DIR/services/rivision-worker-app.service" > "$local_tmp"
            sudo_if cp "$local_tmp" /etc/systemd/system/rivision-worker-app.service
            sudo_if systemctl enable rivision-worker-app.service
            rm -f "$local_tmp"
            echo "  ✅ rivision-worker-app.service 已注册 (node_id=$node_id)"
        fi
    fi

    sudo_if systemctl daemon-reload

    # ── 磁盘保护配置 (bug #disk-full-crash-loop, 2026-11-04) ──
    #
    #  事故: 2026-11-03 ~ 11-04, 70 节点 / 分区写满 (100%),
    #        Worker 崩溃循环 11 小时, /var/log 占 53G.
    #  根因: SpacemiT MPP v2d 驱动调试刷屏 2.85GB/天,
    #        而 rsyslog 把每条内核日志**双写** (syslog + kern.log),
    #        且 logrotate 是 "weekly / rotate 4" ⇒ 峰值 ~80G.
    #
    #  本节做三件事:
    #    1. 替换 rsyslog 规则: 不再双写内核日志, 丢弃 v2d 调试刷屏
    #       (内核日志仍完整保存在 journald, 且 journald 有上限)
    #    2. 替换 logrotate 规则: daily + size 200M 双触发 (size 是关键)
    #    3. 新增 worker_app 自身日志的轮转规则
    #
    #  ★ 这些是**兜底**, 不改写系统行为之外的任何东西:
    #    - 原文件先备份为 .orig, 可随时还原
    #    - rsyslog 改完立即 restart 并验证配置有效性
    if [ -n "$DRY_RUN_MARK" ]; then
        echo -e "  ${DRY_RUN_MARK}⚡  磁盘保护配置 (rsyslog/logrotate) → 将安装"
    else
        install_log_guards() {
            # 1) rsyslog 规则
            local rsyslog_src="$CURRENT_DIR/services/rsyslog-50-default.conf"
            if [ -f "$rsyslog_src" ]; then
                if [ ! -f /etc/rsyslog.d/50-default.conf.orig ]; then
                    sudo_if cp /etc/rsyslog.d/50-default.conf /etc/rsyslog.d/50-default.conf.orig 2>/dev/null || true
                fi
                sudo_if cp "$rsyslog_src" /etc/rsyslog.d/50-default.conf
                echo "  ✅ rsyslog 内核日志去重规则已安装"
            fi

            # 2) /var/log 轮转规则
            local logrotate_src="$CURRENT_DIR/services/logrotate-rsyslog"
            if [ -f "$logrotate_src" ]; then
                if [ ! -f /etc/logrotate.d/rsyslog.orig ]; then
                    sudo_if cp /etc/logrotate.d/rsyslog /etc/logrotate.d/rsyslog.orig 2>/dev/null || true
                fi
                sudo_if cp "$logrotate_src" /etc/logrotate.d/rsyslog
                echo "  ✅ /var/log 轮转规则已加固 (daily + size 200M)"
            fi

            # 3) worker_app 自身日志轮转
            local worker_logrotate_src="$CURRENT_DIR/services/logrotate-rivision-worker"
            if [ -f "$worker_logrotate_src" ]; then
                sudo_if cp "$worker_logrotate_src" /etc/logrotate.d/rivision-worker
                echo "  ✅ worker_app 日志轮转规则已安装"
            fi

            # 4) journald 限流 (兜底)
            #
            #  ★ 为什么需要: rsyslog 规则只能拦住**落盘**的路径,
            #    但 journald 是**独立**从 /dev/kmsg 读内核日志的,
            #    不经过 rsyslog ⇒ rsyslog 的 stop 规则对它无效.
            #    实测: journald 仍在以 8MB/30s 的速率吃 v2d 刷屏.
            #
            #  ★ RateLimitBurst 取 2000 而不是更小:
            #    journald 的限流是**按服务**的, 不作用于内核消息本身
            #    (内核消息走 kernel facility, 不经 per-service 限流) ⇒
            #    这个设置**不会**压掉 v2d 刷屏, 但能给**用户态服务**一个上限,
            #    防止某个失控服务刷爆 journald.
            #    取 2000 而不是 200: worker_app 正常日志量很大
            #    (实测一天 1 万条 "dispatchFrame: frame dropped"),
            #    限流太紧会把**真实的诊断日志**一起压掉 ⇒ 反而妨碍排障.
            #
            #  ★ journald 的磁盘占用本身有硬顶 (SystemMaxUse, 实测 1G),
            #    所以它不是磁盘耗尽的原因; 这里只是防止"服务级刷屏"这一类风险.
            local journald_dir="/etc/systemd/journald.conf.d"
            if [ -f "$CURRENT_DIR/services/journald-rivision-ratelimit.conf" ]; then
                sudo_if mkdir -p "$journald_dir"
                sudo_if cp "$CURRENT_DIR/services/journald-rivision-ratelimit.conf" \
                    "$journald_dir/10-rivision-ratelimit.conf"
                echo "  ✅ journald 限流配置已安装"
            fi

            # 重启 rsyslog 使新规则生效; 配置非法时 rsyslog 会拒绝启动,
            # 此时回滚到备份, 避免把系统日志搞挂.
            if sudo_if systemctl restart rsyslog 2>/dev/null; then
                echo "  ✅ rsyslog 已重启并加载新规则"
            else
                echo -e "  ${RED}❌ rsyslog 重启失败, 回滚到原始配置${NC}"
                if [ -f /etc/rsyslog.d/50-default.conf.orig ]; then
                    sudo_if cp /etc/rsyslog.d/50-default.conf.orig /etc/rsyslog.d/50-default.conf
                    sudo_if systemctl restart rsyslog 2>/dev/null || true
                fi
            fi

            # journald 限流需要重启 journald 才生效.
            # (journald 重启不会丢日志: 未落盘的条目会从 /run 重新读取)
            sudo_if systemctl restart systemd-journald 2>/dev/null || true
        }
        install_log_guards
    fi

    # 全新安装时立即启动服务 (按依赖顺序)
    if ! $IS_UPGRADE && $START_SERVICE; then
        echo ""
        echo "启动服务 (按依赖顺序)..."
        if [ -n "$DRY_RUN_MARK" ]; then
            echo "  ${DRY_RUN_MARK}⚡  rivision-worker-qdrant.service → 将启动"
            echo "  ${DRY_RUN_MARK}⚡  rivision-worker-app.service → 将启动"
        else
            sudo_if systemctl start rivision-worker-qdrant.service
            echo "  ✅ rivision-worker-qdrant.service 已启动"
            sudo_if systemctl start rivision-worker-app.service
            sleep 3
            # 验证服务实际运行状态
            app_active=false
            systemctl is-active --no-pager rivision-worker-app 2>/dev/null | grep -q "^active" && app_active=true
            if $app_active; then
                echo "  ✅ rivision-worker-app.service 已启动"
            else
                echo -e "  ${YELLOW}⚠️  服务状态待确认, 请运行: systemctl status rivision-worker-app${NC}"
            fi
        fi
    fi
elif $SKIP_SERVICE; then
    echo "  ℹ️  跳过 (--skip-service)"
else
    echo "  ℹ️  systemctl 不可用, 跳过"
fi

# ── 升级后: 重启服务 (v3) ──────────────────────────────
if $IS_UPGRADE && $SERVICE_WAS_ACTIVE && ! $SKIP_SERVICE; then
    echo ""
    if [ -n "$DRY_RUN_MARK" ]; then
        echo "  ${DRY_RUN_MARK}⚡  服务 → 将恢复运行"
    else
        echo "恢复服务 (按依赖顺序)..."
        sudo_if systemctl start rivision-worker-qdrant.service || true
        echo "  ✅ rivision-worker-qdrant.service 已恢复"
        sudo_if systemctl start rivision-worker-app.service || true
        echo "  ✅ rivision-worker-app.service 已恢复 (内嵌 go2rtc)"
    fi
fi

# ── 统计 ─────────────────────────────────────────
echo ""
echo "──────────────────────────────────────────"
echo "  更新: $updated_count 项"
echo "  跳过: $skipped_count 项"
echo "──────────────────────────────────────────"

echo ""
echo -e "${GREEN}✅ 安装完成${NC}"
echo ""
echo "  配置: $INSTALL_DIR/config/worker_app.yaml"
echo "  二进制: $INSTALL_DIR/bin/worker_app"
echo "        $INSTALL_DIR/bin/go2rtc"
echo "        $INSTALL_DIR/bin/qdrant"
echo "  模型: $INSTALL_DIR/models/"
echo "  vision-taskd: $(dpkg-query -W -f='\${Version}' vision-taskd 2>/dev/null || echo 'NOT INSTALLED')"
echo ""
echo "启动:"
echo "  sudo systemctl enable --now rivision-worker-app"
echo "  sudo systemctl status rivision-worker-app"
echo ""
echo "查看日志:"
echo "  journalctl -u rivision-worker-app -f"
echo ""
echo "vision-taskd 端点: ws://\$(hostname -i | awk '{print \$1}'):9088"
echo "  /vision-task/v1/control"
echo "  /vision-task/v1/events"
echo "  /vision-task/v1/compute"
echo ""
