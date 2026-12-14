#!/bin/bash
# ============================================================
# rivision-hub v3 卸载脚本
# ============================================================
set -e

INSTALL_DIR="/opt/rivision/rivision-hub"
GREEN='\033[0;32m'; YELLOW='\033[1;33m'; RED='\033[0;31m'; NC='\033[0m'

KEEP_DATA=false
YES=false

for arg in "$@"; do
    case "$arg" in
        --keep-data)  KEEP_DATA=true ;;
        --yes|-y)     YES=true ;;
        --help|-h)
            echo "用法: $0 [--keep-data] [--yes]"
            echo ""
            echo "选项:"
            echo "  --keep-data  保留数据目录 (config/, data/, logs/)"
            echo "  --yes, -y   跳过确认"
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
    exit 0
fi

echo ""
echo "╔═══════════════════════════════════════════════════════════╗"
echo "║  🗑️  卸载 rivision-hub v3                          ║"
echo "╚═══════════════════════════════════════════════════════════╝"
echo "  目标: $INSTALL_DIR"
echo ""

if ! $YES; then
    echo -e "${RED}警告: 此操作将停止并卸载 rivision-hub v3 服务${NC}"
    read -p "确认卸载? [y/N] " confirm
    case "$confirm" in [yY][eE][sS]|[yY]) ;; *) echo "已取消"; exit 0 ;; esac
    echo ""
fi

# 停止服务 (v3: 两个独立 service - hub-app + hub-ai)
echo "停止服务..."
for svc in rivision-hub-app rivision-hub-ai rivision-hub; do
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

# 删除目录 (v3: 没有 web/ 子目录)
if $KEEP_DATA; then
    echo ""
    echo -e "${YELLOW}保留数据目录 (--keep-data)${NC}"
    [ -d "$INSTALL_DIR/bin" ]     && rm -rf "${INSTALL_DIR:?}/bin"      && echo "  ✅ 已删除: bin/"
    [ -d "$INSTALL_DIR/services" ] && rm -rf "${INSTALL_DIR:?}/services"  && echo "  ✅ 已删除: services/"
    [ -d "$INSTALL_DIR" ] && [ -z "$(ls -A "$INSTALL_DIR" 2>/dev/null)" ] && rmdir "${INSTALL_DIR:?}" 2>/dev/null && echo "  ✅ 已删除: $INSTALL_DIR"
else
    echo ""
    echo "删除安装目录..."
    [ -d "$INSTALL_DIR" ] && rm -rf "$INSTALL_DIR" && echo "  ✅ 已删除: $INSTALL_DIR"
fi

echo ""
echo -e "${GREEN}✅ 卸载完成${NC}"
