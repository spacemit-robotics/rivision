#!/bin/bash
# 模拟器启动脚本 (GB28181 / ONVIF / RTSP)
# 用法: ./run.sh [gb28181|onvif|stop]

set -e
cd "$(dirname "$0")"

# 颜色
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m'

# 工作目录
WORK_DIR="$(cd "$(dirname "$0")" && pwd)"
PID_DIR="$WORK_DIR/.pids"

# 自动检测本机 IP (优先物理网卡)
detect_ip() {
    # 优先匹配物理网卡 (eth/enp/wlan/wlp/ens)
    ip -4 addr show | grep -E '(eth|enp|wlan|wlp|ens)[0-9]' | \
        grep -oP '(?<=inet\s)\d+\.\d+\.\d+\.\d+' | head -1
}

# 可配置参数 (环境变量覆盖)
LOCAL_IP=${LOCAL_IP:-$(detect_ip)}
LOCAL_IP=${LOCAL_IP:-127.0.0.1}
# GB28181 SIP 端口: 由 Hub 内置的 gbs 服务监听 (hub_app.toml [owl.gb28181] port)
SIP_PORT=${SIP_PORT:-15060}
RTSP_PORT=${RTSP_PORT:-8554}

log() { echo -e "${GREEN}[+]${NC} $1"; }
warn() { echo -e "${YELLOW}[!]${NC} $1"; }
err() { echo -e "${RED}[-]${NC} $1"; }

# 检查二进制
check_binaries() {
    if [ ! -x "bin/gb28181-sim" ]; then
        err "缺失: bin/gb28181-sim"
        echo ""
        echo "请先运行: make gb28181-sim"
        exit 1
    fi
}

# 检查端口是否被占用
check_port() {
    local port=$1
    if nc -z 127.0.0.1 $port 2>/dev/null; then
        err "端口 $port 已被占用"
        lsof -i :$port 2>/dev/null | head -2
        echo ""
        echo "请先运行: ./run.sh stop"
        return 1
    fi
    return 0
}

# 探测 Hub 的 GB28181 SIP 服务是否就绪
#
# ★ OWL / ZLMediaKit 已随旧架构移除: GB28181 平台现在是 Hub 内置的
#   src/rivision_hub/hub_app/pkg/gbs.
#
# ★ 必须用 UDP 探测: gbs 通过 net.ListenUDP 监听 SIP, 而 `nc -z` 默认探测 TCP.
#   同端口上并没有 TCP 监听 ⇒ 即使服务正常也会被误判为未运行.
#   这里发一条 SIP OPTIONS 并等待 200 OK 响应.
sip_probe() {
    python3 - "$SIP_PORT" <<'PY' 2>/dev/null
import socket, sys
port = int(sys.argv[1])
msg = ("OPTIONS sip:34020000002000000001@127.0.0.1 SIP/2.0\r\n"
       "Via: SIP/2.0/UDP 127.0.0.1:5060;rport;branch=z9hG4bK-probe\r\n"
       "From: <sip:34020000002000000001@3402000000>;tag=probe\r\n"
       "To: <sip:34020000002000000001@3402000000>\r\n"
       "Call-ID: probe-%d\r\n"
       "CSeq: 1 OPTIONS\r\n"
       "Content-Length: 0\r\n\r\n") % port
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.settimeout(2)
try:
    s.sendto(msg.encode(), ("127.0.0.1", port))
    data, _ = s.recvfrom(4096)
except OSError:
    sys.exit(1)
sys.exit(0 if data.startswith(b"SIP/2.0 200") else 1)
PY
}

check_sip_platform() {
    if sip_probe; then
        log "GB28181 SIP 平台已就绪 (UDP 端口 $SIP_PORT)"
        return 0
    fi
    err "SIP 服务无响应 (UDP 端口 $SIP_PORT)"
    echo "  请先启动 Hub (hub_app 内置 GB28181 服务), 或修改 hub_app.toml:"
    echo "    [owl.gb28181] port = $SIP_PORT"
    exit 1
}

# 启动 GB28181 模拟器
start_gb28181_sim() {
    log "启动 GB28181 模拟器..."
    cd "$WORK_DIR" && ./bin/gb28181-sim -c config/gb28181.yaml
}

# 启动 ONVIF 模拟器
start_onvif_sim() {
    log "启动 ONVIF 模拟器..."
    cd "$WORK_DIR" && ./bin/onvif-sim -c config/onvif.yaml
}

# 启动 RTSP 服务器
start_rtsp_server() {
    log "启动 RTSP 服务器..."
    log "  端口: $RTSP_PORT"
    log "  目录: mp4path/"
    log "  认证: admin:123456"
    echo ""
    cd "$WORK_DIR" && ./bin/rtsp-server 1 1 ./mp4path/ $RTSP_PORT
}

# 停止所有
stop_all() {
    log "停止所有服务..."
    for pidfile in "$PID_DIR"/*.pid; do
        if [ -f "$pidfile" ]; then
            pid=$(cat "$pidfile")
            if kill -0 "$pid" 2>/dev/null; then
                kill "$pid" 2>/dev/null || true
                log "停止 PID $pid"
            fi
            rm -f "$pidfile"
        fi
    done
    # 清理所有相关进程 (模拟器自身的进程; Hub 由 systemd 管理, 不在此停止)
    pkill -f "rtsp-server\|rtsp_server" 2>/dev/null || true
    pkill -f "gb28181-sim" 2>/dev/null || true
    pkill -f "onvif-sim" 2>/dev/null || true
    sleep 1
    log "所有服务已停止"
}

# 显示状态
status() {
    echo ""
    echo "服务状态:"
    if sip_probe; then
        log "GB28181 SIP 平台 (Hub): 运行中 (UDP 端口 $SIP_PORT)"
    else
        warn "GB28181 SIP 平台 (Hub): 未运行"
    fi
    echo ""
}

# 帮助
usage() {
    echo "用法: $0 [命令]"
    echo ""
    echo "命令 (互斥场景):"
    echo "  gb28181   GB28181 模拟器 (需先启动 Hub)"
    echo "  onvif     ONVIF 模拟器 (含 RTSP)"
    echo "  rtsp      RTSP 文件服务器"
    echo "  stop      停止所有后台服务"
    echo "  status    查看服务状态"
    echo ""
    echo "配置 (环境变量):"
    echo "  LOCAL_IP       本机 IP (默认: 自动检测)"
    echo "  SIP_PORT       Hub GB28181 SIP 端口 (默认: 15060)"
    echo "  RTSP_PORT      RTSP 端口 (默认: 8554)"
    echo ""
    echo "示例:"
    echo "  ./run.sh gb28181                      # GB28181 测试"
    echo "  ./run.sh onvif                        # ONVIF 测试"
    echo "  ./run.sh rtsp                         # RTSP 服务"
    echo "  LOCAL_IP=192.168.1.100 ./run.sh gb28181  # 指定 IP"
    echo ""
}

# 主逻辑
case "${1:-help}" in
    gb28181)
        check_binaries
        echo ""
        echo "╔══════════════════════════════════════════════════════════════╗"
        echo "║  GB28181 完整测试                                            ║"
        echo "╚══════════════════════════════════════════════════════════════╝"
        echo ""
        log "本机 IP: $LOCAL_IP"
        echo ""
        check_sip_platform
        echo ""
        log "后台服务已就绪，启动 GB28181 模拟器..."
        echo "    按 Ctrl+C 停止模拟器，然后运行 ./run.sh stop 停止后台服务"
        echo ""
        start_gb28181_sim
        ;;
    onvif)
        if [ ! -x "bin/onvif-sim" ]; then
            err "缺失: bin/onvif-sim"
            echo "请先运行: make onvif-sim"
            exit 1
        fi
        start_onvif_sim
        ;;
    rtsp)
        if [ ! -x "bin/rtsp-server" ]; then
            err "缺失: bin/rtsp-server"
            echo "请先运行: make rtsp-server"
            exit 1
        fi
        echo ""
        echo "╔══════════════════════════════════════════════════════════════╗"
        echo "║  RTSP 文件服务器                                              ║"
        echo "╚══════════════════════════════════════════════════════════════╝"
        echo ""
        start_rtsp_server
        ;;
    stop)
        stop_all
        ;;
    status)
        status
        ;;
    *)
        usage
        ;;
esac
