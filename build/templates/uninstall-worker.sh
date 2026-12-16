#!/bin/bash
# ============================================================
# rivision-worker v3 卸载脚本
# ============================================================
set -e

INSTALL_DIR="/opt/rivision/rivision-worker"
GREEN='\033[0;32m'; YELLOW='\033[1;33m'; RED='\033[0;31m'; NC='\033[0m'

KEEP_DATA=false
YES=false
REMOVE_VISION_TASKD=false

for arg in "$@"; do
    case "$arg" in
        --keep-data)         KEEP_DATA=true ;;
        --remove-vision-taskd) REMOVE_VISION_TASKD=true ;;
        --yes|-y)            YES=true ;;
        --help|-h)
            echo "用法: $0 [--keep-data] [--remove-vision-taskd] [--yes]"
            echo ""
            echo "选项:"
            echo "  --keep-data         保留数据目录 (config/, data/, logs/)"
            echo "  --remove-vision-taskd  同时卸载 vision-taskd DEB 包"
            echo "  --yes, -y          跳过确认"
            exit 0
            ;;
    esac
done

if [ "$EUID" -ne 0 ]; then
    echo -e "${RED}错误: 需要 root 权限${NC}"
    echo "请使用: sudo $0"
    exit 1
fi

if [ ! -d "$INSTALL_DIR" ]; then
    echo "未检测到安装: $INSTALL_DIR"
fi

echo ""
echo "╔═══════════════════════════════════════════════════════════╗"
echo "║  🗑️  卸载 rivision-worker v3                        ║"
echo "╚═══════════════════════════════════════════════════════════╝"
echo "  目标: $INSTALL_DIR"
echo ""

if ! $YES; then
    echo -e "${RED}警告: 此操作将停止并卸载 rivision-worker v3 服务${NC}"
    if $REMOVE_VISION_TASKD; then
        echo -e "${RED}警告: 还会卸载 vision-taskd DEB 包${NC}"
    fi
    read -p "确认卸载? [y/N] " confirm
    case "$confirm" in [yY][eE][sS]|[yY]) ;; *) echo "已取消"; exit 0 ;; esac
    echo ""
fi

# 停止服务 (v3: 两个 service: app + qdrant, go2rtc 由 worker_app 内嵌管理)
echo "停止服务..."
for svc in rivision-worker-app rivision-worker-qdrant; do
    if systemctl is-active --quiet "$svc" 2>/dev/null; then
        systemctl stop "$svc" && echo "  ✅ 已停止: $svc" || true
    fi
    if systemctl is-enabled --quiet "$svc" 2>/dev/null; then
        systemctl disable "$svc" 2>/dev/null || true
    fi
    if [ -f "/etc/systemd/system/$svc.service" ]; then
        rm -f "/etc/systemd/system/$svc.service"
        echo "  ✅ 已删除: /etc/systemd/system/$svc.service"
    fi
done
systemctl daemon-reload

# 删除目录
if [ -d "$INSTALL_DIR" ]; then
    if $KEEP_DATA; then
        echo ""
        echo -e "${YELLOW}保留数据目录 (--keep-data)${NC}"
        [ -d "$INSTALL_DIR/bin" ]     && rm -rf "${INSTALL_DIR:?}/bin"      && echo "  ✅ 已删除: bin/"
        [ -d "$INSTALL_DIR/services" ] && rm -rf "${INSTALL_DIR:?}/services"  && echo "  ✅ 已删除: services/"
        [ -d "$INSTALL_DIR" ] && [ -z "$(ls -A "$INSTALL_DIR" 2>/dev/null)" ] && rmdir "${INSTALL_DIR:?}" 2>/dev/null && echo "  ✅ 已删除: $INSTALL_DIR"
    else
        echo ""
        echo "删除安装目录..."
        rm -rf "$INSTALL_DIR" && echo "  ✅ 已删除: $INSTALL_DIR"
    fi
fi

# 可选: 卸载 vision-taskd DEB
if $REMOVE_VISION_TASKD; then
    echo ""
    echo "卸载 vision-taskd DEB..."
    if dpkg -l vision-taskd 2>/dev/null | grep -q '^ii'; then
        apt-get remove -y vision-taskd && echo "  ✅ 已卸载 vision-taskd" || true
        apt-get autoremove -y || true
    else
        echo "  ℹ️  vision-taskd 未安装"
    fi
fi

echo ""
echo -e "${GREEN}✅ 卸载完成${NC}"
echo ""
echo "  ⚠️  提示: qdrant 数据默认在 /var/lib/qdrant, 如需清理请手动执行:"
echo "       sudo rm -rf /var/lib/qdrant"