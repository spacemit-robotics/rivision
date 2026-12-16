#!/bin/bash
# ============================================================
# rivision-hub 安装脚本 (智能增量版)
#
# 策略:
#   - 新安装: 创建目录，复制所有文件
#   - 升级: 逐文件 checksum 比较，只复制有变化的文件
#   - 大文件优先比较 size，再比较 cksum (避免对 GB 级文件做完整 hash)
#   - 服务运行时自动停止后再替换二进制
#   - 模型文件智能同步: 只复制不同的文件
# ============================================================
set -o pipefail

DEFAULT_INSTALL_DIR="/opt/rivision/rivision-hub"
INSTALL_DIR="${RIVISION_INSTALL_DIR:-$DEFAULT_INSTALL_DIR}"
CURRENT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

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
# 关键: set -e + 比较函数用返回码表示业务状态天然冲突,这里显式关闭
# 并在所有可能失败的命令后用 $? 显式判断。
set +e

DRY_RUN=false
SKIP_PROMPT=false
SKIP_SERVICE=false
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
        --help|-h)
        echo "用法: $0 [--dry-run] [--skip-prompt] [--skip-service] [--start-service]"
        echo ""
        echo "选项:"
        echo "  --dry-run, -n    演练模式: 显示将执行的操作，但不实际写入"
        echo "  --skip-prompt    跳过管理员权限确认"
        echo "  --skip-service   不安装/注册 systemd 服务"
        echo "  --start-service  安装后立即启动并启用服务 (默认行为)"
            exit 0
            ;;
    esac
done

# ── 请求管理员权限 ──────────────────────────────────────
# RIVISION_INSTALL_DIR 可用于沙箱/测试；默认 /opt 安装才需要整体提权。
if [ "$EUID" -ne 0 ] && [ "$INSTALL_DIR" = "$DEFAULT_INSTALL_DIR" ] && ! $DRY_RUN; then
    exec sudo --preserve-env=RIVISION_INSTALL_DIR "$0" "$@"
fi

# ── 记录实际运行服务的用户 ───────────────────────────────
INSTALL_USER="${SUDO_USER:-$(id -un)}"
INSTALL_GROUP="$(id -gn "$INSTALL_USER" 2>/dev/null || echo root)"

VERSION="unknown"
if [ -f "$CURRENT_DIR/.rivision/manifest.json" ]; then
    VERSION=$(grep -o '"version"[[:space:]]*:[[:space:]]*"[^"]*"' "$CURRENT_DIR/.rivision/manifest.json" 2>/dev/null | head -1 | sed 's/.*"version"[[:space:]]*:[[:space:]]*"//;s/"//' || true)
fi

TOTAL_SIZE=$(du -sh "$CURRENT_DIR" 2>/dev/null | cut -f1 || echo "unknown")

IS_UPGRADE=false
SERVICE_WAS_ACTIVE=false
if [ -d "$INSTALL_DIR" ] && [ -f "$INSTALL_DIR/.rivision/manifest.json" ]; then
    IS_UPGRADE=true
fi

# 全新安装时默认启动服务，升级时由 SERVICE_WAS_ACTIVE 控制
if ! $IS_UPGRADE; then
    START_SERVICE=true
fi

# 提权完成后只显示一次安装信息。
echo ""
echo "╔═══════════════════════════════════════════════════════════╗"
echo "║  📥 安装 rivision-hub                               ║"
echo "╚═══════════════════════════════════════════════════════════╝"
echo "  版本: $VERSION"
echo "  来源: $CURRENT_DIR"
echo "  目标: $INSTALL_DIR"
echo "  服务用户: $INSTALL_USER"
echo "  包大小: $TOTAL_SIZE"
echo "  模式: $(if $IS_UPGRADE; then echo "升级"; else echo "全新安装"; fi)"
echo ""

# sudo_if: 提权后直接执行 (dry-run 时仅打印)
# 重要: 失败必须显式 exit, 配合 on_error trap, 让 cp 等真实失败可见。
run_or_die() {
    "$@"
    local rc=$?
    if [ $rc -ne 0 ]; then
        echo -e "${RED}❌ 命令失败 (rc=$rc): $*${NC}" >&2
        exit $rc
    fi
}

if $DRY_RUN; then
    sudo_if() { echo "${YELLOW}[DRY-RUN]${NC} $*"; }
    DRY_RUN_MARK="[DRY-RUN] "
else
    sudo_if() { run_or_die "$@"; }
    DRY_RUN_MARK=""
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

    local src_size=$(du -sh "$src" 2>/dev/null | cut -f1)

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
            sudo_if cp -a "$src/." "$dst/"
            echo -e "  ${DRY_RUN_MARK}${YELLOW}⚡${NC}  $label ($src_size) → 已同步"
            return 1
            ;;
    esac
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

# ── 升级时: 停止旧服务 ──────────────────────────────
if $IS_UPGRADE; then
    echo "检测到已有安装，执行增量升级..."
    if command -v systemctl >/dev/null 2>&1; then
        # 停止所有可能的服务名称
        for svc in rivision-hub-app rivision-hub-ai; do
            if systemctl is-active --quiet "$svc" 2>/dev/null; then
                SERVICE_WAS_ACTIVE=true
                echo "停止服务 ($svc)..."
                sudo_if systemctl stop "$svc"
                echo "  ✅ $svc 已停止"
            fi
        done
    fi
fi

# ── 创建目录结构 ─────────────────────────────────
echo ""
echo "准备目录..."
for subdir in bin web config logs data services lib models .rivision; do
    sudo_if mkdir -p "$INSTALL_DIR/$subdir"
done
sudo_if chown -R "$INSTALL_USER:$INSTALL_GROUP" "$INSTALL_DIR"
echo "  ✅ 目录就绪"

# ── 逐文件复制 + 比较 ──────────────────────────────
echo ""
echo "复制/同步文件:"

updated_count=0
skipped_count=0

# 1. 二进制
if [ -f "$CURRENT_DIR/bin/hub_app" ]; then
    track_copy copy_file "$CURRENT_DIR/bin/hub_app" "$INSTALL_DIR/bin/hub_app" "二进制 (bin/hub_app)"
    sudo_if chmod +x "$INSTALL_DIR/bin/hub_app"
else
    echo -e "${RED}❌ 分发包缺少必需文件: bin/hub_app${NC}" >&2
    exit 1
fi

# 2. 可选的本地 LLM 服务
if [ -f "$CURRENT_DIR/bin/llama-server" ]; then
    track_copy copy_file "$CURRENT_DIR/bin/llama-server" "$INSTALL_DIR/bin/llama-server" "二进制 (bin/llama-server)"
    sudo_if chmod +x "$INSTALL_DIR/bin/llama-server"
fi

# 3. hub_ai (C++ 推理面)
if [ -f "$CURRENT_DIR/bin/hub_ai" ]; then
    track_copy copy_file "$CURRENT_DIR/bin/hub_ai" "$INSTALL_DIR/bin/hub_ai" "二进制 (bin/hub_ai)"
    sudo_if chmod +x "$INSTALL_DIR/bin/hub_ai"
fi

# 3b. hub_ai 配置
if [ -f "$CURRENT_DIR/config/hub_ai.yaml" ]; then
    track_copy copy_file "$CURRENT_DIR/config/hub_ai.yaml" "$INSTALL_DIR/config/hub_ai.yaml" "hub_ai 配置 (config/hub_ai.yaml)"
fi

# 3. Web UI 目录
if [ -d "$CURRENT_DIR/web" ] && [ -n "$(ls -A "$CURRENT_DIR/web" 2>/dev/null)" ]; then
    track_copy copy_dir "$CURRENT_DIR/web" "$INSTALL_DIR/web" "Web UI (web/)"
fi

# 3. 配置文件
if [ -f "$CURRENT_DIR/config/hub_app.toml" ]; then
    if [ ! -f "$INSTALL_DIR/config/hub_app.toml" ]; then
        track_copy copy_file "$CURRENT_DIR/config/hub_app.toml" "$INSTALL_DIR/config/hub_app.toml" "配置文件 (config/hub_app.toml)"
    else
        echo -e "  ${GREEN}✓${NC}  配置文件 (config/hub_app.toml)   → 已存在, 跳过"
        skipped_count=$((skipped_count+1))
    fi
fi

# 3b. 提示词配置 (config/prompts/)
if [ -d "$CURRENT_DIR/config/prompts" ]; then
    track_copy copy_dir "$CURRENT_DIR/config/prompts" "$INSTALL_DIR/config/prompts" "提示词配置 (config/prompts/)"
fi

# 3.1 nginx 反向代理配置
# 关键修复 (2026-10-10):
#   1) 确保 nginx 已安装 (apt-get install -y nginx)，否则后续 reload 静默失败
#   2) 只要 config/rivision-hub.conf 复制成功（覆盖也算），就 nginx_reload=true
#      —— 旧逻辑：symlink 已存在时跳过 reload，导致配置变更不生效
#   3) 默认禁用 /etc/nginx/sites-enabled/default，避免和 rivision-hub.conf
#      在 listen 80 上的 default_server 冲突
if [ -f "$CURRENT_DIR/config/rivision-hub.conf" ]; then
    # 3.1.0 确保 nginx 已安装
    if ! command -v nginx >/dev/null 2>&1; then
        if [ -n "$DRY_RUN_MARK" ]; then
            echo -e "  ${DRY_RUN_MARK}⚠️  nginx 未安装 → 将执行: sudo apt-get install -y nginx"
        else
            echo -e "  ${YELLOW}⚠️  nginx 未安装，正在安装...${NC}"
            sudo_if apt-get update -y >/dev/null 2>&1 || true
            sudo_if apt-get install -y nginx
        fi
    fi

    # 3.1.1 禁用冲突的 default 站点 (它是 default_server，会抢走所有 :80 请求)
    if [ -L "/etc/nginx/sites-enabled/default" ] || [ -f "/etc/nginx/sites-enabled/default" ]; then
        if [ -n "$DRY_RUN_MARK" ]; then
            echo -e "  ${DRY_RUN_MARK}⚠️  /etc/nginx/sites-enabled/default 存在 → 将禁用 (避免 default_server 冲突)"
        else
            sudo_if rm -f /etc/nginx/sites-enabled/default
            echo -e "  ${YELLOW}⚠️${NC}  已禁用 /etc/nginx/sites-enabled/default (避免与 rivision-hub 冲突)"
            nginx_reload=true
        fi
    fi

    # 3.1.2 渲染并复制 nginx 配置
    #
    # ★ 必须先按实际安装目录渲染 root:
    #   分发包里的 rivision-hub.conf 硬编码 root /opt/rivision/rivision-hub/web,
    #   而本脚本支持 RIVISION_INSTALL_DIR 自定义目录 (web/ 也会复制到那里).
    #   直接原样部署 ⇒ 自定义安装时 Web UI 404;
    #   若默认目录残留旧版本 ⇒ 继续提供旧页面.
    #   渲染后再与目标比较, 保证"内容一致才跳过"的判断仍然准确.
    _nginx_dst="/etc/nginx/sites-available/rivision-hub.conf"
    _nginx_src="$CURRENT_DIR/config/rivision-hub.conf"
    _nginx_rendered=""
    if [ -f "$_nginx_src" ]; then
        _nginx_rendered="$(mktemp)"
        # 只替换 root 指令的路径部分, 其余内容 (代理/超时/auth_request) 保持不变.
        sed -E "s#^([[:space:]]*root[[:space:]]+)[^;]+/web;#\\1${INSTALL_DIR}/web;#" "$_nginx_src" > "$_nginx_rendered"

        # 渲染结果必须仍含正确的 root, 否则宁可失败也不部署错误配置.
        if ! grep -q "^[[:space:]]*root[[:space:]]*${INSTALL_DIR}/web;" "$_nginx_rendered"; then
            echo -e "  ${YELLOW}⚠️${NC}  nginx 配置渲染失败 (未找到 root .../web 指令) → 跳过 nginx 配置更新" >&2
            rm -f "$_nginx_rendered"
            _nginx_rendered=""
        fi
    fi

    if [ -n "$_nginx_rendered" ]; then
        _nginx_need_copy=true
        if [ -f "$_nginx_dst" ] && cmp -s "$_nginx_rendered" "$_nginx_dst"; then
            _nginx_need_copy=false
        fi
        if [ "$_nginx_need_copy" = true ]; then
            if [ -n "$DRY_RUN_MARK" ]; then
                echo -e "  ${DRY_RUN_MARK}  nginx 配置 → 将渲染 root=${INSTALL_DIR}/web 并部署"
            else
                sudo_if mkdir -p "$(dirname "$_nginx_dst")"
                sudo_if cp "$_nginx_rendered" "$_nginx_dst"
                echo -e "  ${GREEN}+${NC}  nginx 配置 (root=${INSTALL_DIR}/web)"
            fi
            nginx_reload=true
            updated_count=$((updated_count+1))
        else
            echo -e "  ${GREEN}✓${NC}  nginx 配置 (root=${INSTALL_DIR}/web)   → 已最新, 跳过"
            skipped_count=$((skipped_count+1))
        fi
        rm -f "$_nginx_rendered"
    fi

    # 3.1.3 启用站点
    if [ -f "/etc/nginx/sites-available/rivision-hub.conf" ]; then
        if [ -L "/etc/nginx/sites-enabled/rivision-hub.conf" ]; then
            echo -e "  ${GREEN}✓${NC}  nginx 站点已启用 (sites-enabled/)"
        else
            sudo_if ln -sf /etc/nginx/sites-available/rivision-hub.conf /etc/nginx/sites-enabled/rivision-hub.conf
            echo -e "  ${GREEN}✓${NC}  nginx 站点已启用 (sites-enabled/)"
            nginx_reload=true
        fi
    fi
fi

# 4. systemd 服务文件（由脚本动态生成，忽略分发包中的旧文件）

# 5. Llama 库文件 (lib/)
if [ -d "$CURRENT_DIR/lib" ] && [ -n "$(ls -A "$CURRENT_DIR/lib" 2>/dev/null)" ]; then
    track_copy copy_dir "$CURRENT_DIR/lib" "$INSTALL_DIR/lib" "LLM 库 (lib/)"
fi

# 6. 模型文件 (models/) - 智能同步
if [ -d "$CURRENT_DIR/models" ] && [ -n "$(ls -A "$CURRENT_DIR/models" 2>/dev/null)" ]; then
    echo ""
    echo "  🧠 智能同步模型文件..."
    model_updated=0; model_skipped=0; model_new=0
    while IFS= read -r -d '' src_file; do
        rel="${src_file#$CURRENT_DIR/models/}"
        dst_file="$INSTALL_DIR/models/$rel"
        size_human=$(du -sh "$src_file" 2>/dev/null | cut -f1)
        result=0
        compare_file "$src_file" "$dst_file" || result=$?
        case "$result" in
            0)
                echo -e "  ${DRY_RUN_MARK}${GREEN}✓${NC}  $rel ($size_human) → 跳过"
                model_skipped=$((model_skipped+1))
                ;;
            1)
                if [ -n "$DRY_RUN_MARK" ]; then
                    echo -e "  ${DRY_RUN_MARK}${YELLOW}⚡${NC}  $rel ($size_human) → 将更新"
                else
                    sudo_if mkdir -p "$(dirname "$dst_file")"
                    sudo_if cp "$src_file" "$dst_file"
                    echo -e "  ${YELLOW}⚡${NC}  $rel ($size_human) → 已更新"
                fi
                model_updated=$((model_updated+1))
                ;;
            2)
                if [ -n "$DRY_RUN_MARK" ]; then
                    echo -e "  ${DRY_RUN_MARK}${GREEN}+${NC}  $rel ($size_human) → 将新增"
                else
                    sudo_if mkdir -p "$(dirname "$dst_file")"
                    sudo_if cp "$src_file" "$dst_file"
                    echo -e "  ${GREEN}+${NC}  $rel ($size_human) → 新增"
                fi
                model_new=$((model_new+1))
                ;;
        esac
    done < <(find "$CURRENT_DIR/models" -type f -print0 | sort -z)
    echo ""
    echo -e "  模型同步完成: 更新 $model_updated, 新增 $model_new, 跳过 $model_skipped"
    models_changed=false
    [ $model_updated -gt 0 ] || [ $model_new -gt 0 ] && models_changed=true
    if $models_changed; then
        updated_count=$((updated_count+1))
    else
        skipped_count=$((skipped_count+1))
    fi
fi

# 7. manifest 和校验文件
if [ -d "$CURRENT_DIR/.rivision" ]; then
    for f in "$CURRENT_DIR/.rivision/"*; do
        [ -f "$f" ] || continue
        fname=$(basename "$f")
        track_copy copy_file "$f" "$INSTALL_DIR/.rivision/$fname" "元数据 (.rivision/$fname)"
    done
fi

# 7b. 安装/卸载脚本与文档 (保留在安装目录, 便于后续运维: 重装/卸载/查看说明)
if [ -f "$CURRENT_DIR/install.sh" ]; then
    track_copy copy_file "$CURRENT_DIR/install.sh" "$INSTALL_DIR/install.sh" "安装脚本 (install.sh)"
    sudo_if chmod +x "$INSTALL_DIR/install.sh"
fi
if [ -f "$CURRENT_DIR/uninstall.sh" ]; then
    track_copy copy_file "$CURRENT_DIR/uninstall.sh" "$INSTALL_DIR/uninstall.sh" "卸载脚本 (uninstall.sh)"
    sudo_if chmod +x "$INSTALL_DIR/uninstall.sh"
fi
if [ -f "$CURRENT_DIR/README.md" ]; then
    track_copy copy_file "$CURRENT_DIR/README.md" "$INSTALL_DIR/README.md" "分发包说明 (README.md)"
fi

# ── 安装 systemd 服务 ──────────────────────────────
# v3: 与 worker 模式完全对称, 使用 templates/rivision-hub-{ai,app}.service
#    模板 (DRY: 唯一真相源), sed 流式替换占位符为运行时参数
#    关键收益: 模板保留 UnsetEnvironment=SPACEMIT_* 修复, 防止 hub_ai
#    fork llama-server 时因残留环境变量触发 abort (signal 6)
echo ""
echo "配置 systemd 服务..."
if ! $SKIP_SERVICE && command -v systemctl >/dev/null 2>&1; then
    if [ -n "$DRY_RUN_MARK" ]; then
        echo -e "  ${DRY_RUN_MARK}⚡  systemd 服务 (hub-ai + hub-app) → 将注册"
    else
        # 停止旧服务 (从 v2 兼容)
        old_svc="rivision-hub.service"
        if [ -f "/etc/systemd/system/$old_svc" ]; then
            sudo_if systemctl stop "$old_svc" 2>/dev/null || true
            sudo_if rm -f "/etc/systemd/system/$old_svc"
        fi
    fi

    # 循环生成两个 service (与 install-worker.sh sed 模式完全对称)
    for svc in hub-ai hub-app; do
        template="$CURRENT_DIR/services/rivision-$svc.service"
        [ -f "$template" ] || { echo "  ⚠️  模板缺失: $template"; continue; }
        if [ -n "$DRY_RUN_MARK" ]; then
            echo -e "  ${DRY_RUN_MARK}⚡  rivision-$svc.service → 将注册"
        else
            # sed 输出到用户目录（不需要 sudo），然后 sudo cp 到 systemd 目录
            local_tmp="$CURRENT_DIR/.tmp-rivision-$svc.service.$$"
            sed -e "s|__INSTALL_DIR__|$INSTALL_DIR|g" \
                -e "s|__USER__|$INSTALL_USER|g" \
                -e "s|__GROUP__|$INSTALL_GROUP|g" \
                -e "s|__LLAMA_BIN__|$INSTALL_DIR/lib|g" \
                -e "s|__RW_PATHS__|$INSTALL_DIR/logs $INSTALL_DIR/data|g" \
                "$template" > "$local_tmp"
            sudo_if cp "$local_tmp" /etc/systemd/system/rivision-$svc.service
            rm -f "$local_tmp"
        fi
    done

    if [ -z "$DRY_RUN_MARK" ]; then
        sudo_if systemctl daemon-reload
        echo "  ✅ systemd 服务已注册 (rivision-hub-ai + rivision-hub-app)"
    fi

    # ── 磁盘保护配置 (bug #disk-full-crash-loop, 2026-11-04) ──
    #
    #  与 Worker 侧同源的问题 (bug #disk-full-crash-loop):
    #    70 节点因 /var/log 占 53G 把 117G 分区写满, Worker 崩溃循环 11 小时.
    #    根因: 发行版默认 logrotate 是 "weekly / rotate 4" ⇒ 单文件可涨到 20G+,
    #          且 rsyslog 把每条内核日志**双写** (syslog + kern.log).
    #
    #  本节做三件事 (与 install-worker.sh 完全对称):
    #    1. rsyslog 规则: 不再双写内核日志 (内核日志仍在 journald, 且 journald 有上限)
    #    2. logrotate 规则: daily + size 200M 双触发 (size 是关键)
    #    3. journald 上限 + 限流 (journald 是独立读 /dev/kmsg 的, 不受 rsyslog 规则约束)
    #
    #  ★ 这些是**兜底**: 原文件先备份为 .orig, 可随时还原.
    if [ -n "$DRY_RUN_MARK" ]; then
        echo -e "  ${DRY_RUN_MARK}⚡  磁盘保护配置 (rsyslog/logrotate/journald) → 将安装"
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

            # 3) hub_app 自身日志轮转
            local hub_logrotate_src="$CURRENT_DIR/services/logrotate-rivision-hub"
            if [ -f "$hub_logrotate_src" ]; then
                sudo_if cp "$hub_logrotate_src" /etc/logrotate.d/rivision-hub
                echo "  ✅ hub_app 日志轮转规则已安装"
            fi

            # 4) journald 上限 + 限流 (兜底)
            #    ★ 为什么需要: rsyslog 的 stop 规则只能拦住**落盘**路径,
            #      但 journald 是**独立**从 /dev/kmsg 读内核日志的 ⇒ rsyslog 对它无效.
            #      实测 187 节点 journald 已涨到 1.9G 且 SystemMaxUse 未设置 ⇒ 无上限.
            local journald_dir="/etc/systemd/journald.conf.d"
            if [ -f "$CURRENT_DIR/services/journald-rivision-ratelimit.conf" ]; then
                sudo_if mkdir -p "$journald_dir"
                sudo_if cp "$CURRENT_DIR/services/journald-rivision-ratelimit.conf" \
                    "$journald_dir/10-rivision-ratelimit.conf"
                echo "  ✅ journald 上限/限流配置已安装"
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

            # journald 限流/上限需要重启 journald 才生效.
            sudo_if systemctl restart systemd-journald 2>/dev/null || true
        }
        install_log_guards
    fi
elif $SKIP_SERVICE; then
    echo "  ℹ️  跳过 (--skip-service)"
else
    echo "  ℹ️  systemctl 不可用，跳过"
fi

# ── nginx 配置重载 ─────────────────────────────────────
if [ "$nginx_reload" = true ] && command -v nginx >/dev/null 2>&1; then
    echo ""
    if [ -n "$DRY_RUN_MARK" ]; then
        echo -e "  ${DRY_RUN_MARK}⚡  nginx 配置 → 将重载 (nginx -s reload)"
    else
        if sudo_if nginx -t 2>&1 | grep -q "syntax is ok"; then
            sudo_if nginx -s reload
            echo "  ✅ nginx 配置已重载"
        else
            echo -e "  ${YELLOW}⚠️  nginx 配置测试失败，请检查 /etc/nginx/sites-available/rivision-hub.conf${NC}"
        fi
    fi
fi

# ── 启动服务 ───────────────────────────────────────────
# 全新安装: --start-service (默认) 时立即 enable + start
# 升级: 恢复升级前的运行状态
SHOULD_START=false
if ! $SKIP_SERVICE && command -v systemctl >/dev/null 2>&1; then
    if [ -n "$DRY_RUN_MARK" ]; then
        :
    elif $IS_UPGRADE && $SERVICE_WAS_ACTIVE; then
        echo ""
        echo "恢复服务..."
        sudo_if systemctl start rivision-hub-ai
        sudo_if systemctl start rivision-hub-app
        echo "  ✅ 服务已恢复"
    elif ! $IS_UPGRADE && $START_SERVICE; then
        echo ""
        echo "启动服务..."
        sudo_if systemctl enable --now rivision-hub-ai || true
        sleep 1
        sudo_if systemctl start rivision-hub-ai || true
        sleep 1
        sudo_if systemctl enable --now rivision-hub-app || true
        sleep 1
        sudo_if systemctl start rivision-hub-app || true
        # 验证服务实际运行状态
        sleep 1
        ai_active=false; app_active=false
        systemctl is-active --no-pager rivision-hub-ai 2>/dev/null | grep -q "^active" && ai_active=true
        systemctl is-active --no-pager rivision-hub-app 2>/dev/null | grep -q "^active" && app_active=true
        if $ai_active && $app_active; then
            echo "  ✅ 服务已启动并启用"
        elif $ai_active; then
            echo "  ✅ hub_ai 已启动, hub_app 未就绪"
        elif $app_active; then
            echo "  ⚠️  hub_app 已启动, hub_ai 未就绪"
        else
            echo "  ⚠️  服务状态待确认，请运行: systemctl status rivision-hub-ai rivision-hub-app"
        fi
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
echo "  配置: $INSTALL_DIR/config/hub_app.toml"
echo "  hub_ai 配置: $INSTALL_DIR/config/hub_ai.yaml"
echo "  二进制: $INSTALL_DIR/bin/"
echo "  库: $INSTALL_DIR/lib/"
echo "  模型: $INSTALL_DIR/models/"
echo ""
echo "服务:"
echo "  sudo systemctl enable --now rivision-hub-ai"
echo "  sudo systemctl enable --now rivision-hub-app"
echo ""
echo "查看日志:"
echo "  journalctl -u rivision-hub-ai -f"
echo "  journalctl -u rivision-hub-app -f"
echo ""
