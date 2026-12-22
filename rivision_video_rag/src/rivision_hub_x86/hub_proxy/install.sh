#!/usr/bin/env bash
# =============================================================================
# 部署 rivision_hub Go 反向代理 (替代 nginx, port 8280)
#
# 当 apt install nginx 受限时使用。
#
# 流程：
#   1. 上传 hub_proxy 二进制到 /opt/rivision/hub_proxy/bin/
#   2. 安装 systemd 服务
#   3. 启动并验证
# =============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SERVICE_FILE="/etc/systemd/system/hub_proxy.service"
INSTALL_DIR="/opt/rivision/hub_proxy"
BIN_DIR="${INSTALL_DIR}/bin"

echo "=========================================="
echo "  rivision_hub Go Proxy 部署"
echo "=========================================="

# 1. 创建目录
echo "[1/5] 创建安装目录..."
sudo mkdir -p "${BIN_DIR}"

# 2. 上传二进制 (来源: bin/hub_proxy 构建产物, 或 同目录 hub_proxy 手部署)
echo "[2/5] 上传二进制..."
SRC_BIN=""
if [ -f "${SCRIPT_DIR}/bin/hub_proxy" ]; then
    SRC_BIN="${SCRIPT_DIR}/bin/hub_proxy"
elif [ -f "${SCRIPT_DIR}/hub_proxy" ]; then
    SRC_BIN="${SCRIPT_DIR}/hub_proxy"
else
    echo "ERROR: hub_proxy 二进制未找到. 请先构建:"
    echo "       cd ${SCRIPT_DIR} && CGO_ENABLED=0 go build -ldflags \"-s -w\" -o bin/hub_proxy ."
    exit 1
fi
sudo cp "${SRC_BIN}" "${BIN_DIR}/hub_proxy"
sudo chmod 755 "${BIN_DIR}/hub_proxy"

# 3. 安装 systemd service
echo "[3/5] 安装 systemd 服务..."
sudo cp "${SCRIPT_DIR}/hub_proxy.service" "${SERVICE_FILE}"
sudo chmod 644 "${SERVICE_FILE}"

# 4. 重载并启动
echo "[4/5] 重载 systemd 并启动..."
sudo systemctl daemon-reload
sudo systemctl enable hub_proxy.service
sudo systemctl restart hub_proxy.service

# 5. 等待启动并验证
echo "[5/5] 等待启动..."
sleep 2

if sudo systemctl is-active --quiet hub_proxy.service; then
    echo "✅ hub_proxy 服务运行中"
    sudo systemctl status hub_proxy.service --no-pager
else
    echo "❌ hub_proxy 启动失败"
    sudo journalctl -u hub_proxy.service --no-pager -n 20
    exit 1
fi

echo ""
echo "=========================================="
echo "  部署完成"
echo "=========================================="
echo ""
echo "监听端口: 8280"
echo "健康检查: curl http://127.0.0.1:8280/health"
echo "日志:     sudo journalctl -u hub_proxy -f"
echo ""
