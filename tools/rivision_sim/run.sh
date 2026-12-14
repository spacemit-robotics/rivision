#!/bin/bash
# GB28181 完整测试启动脚本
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
OWL_SIP_PORT=${OWL_SIP_PORT:-15060}
OWL_HTTP_PORT=${OWL_HTTP_PORT:-15123}
ZLM_HTTP_PORT=${ZLM_HTTP_PORT:-8220}
RTSP_PORT=${RTSP_PORT:-8554}

log() { echo -e "${GREEN}[+]${NC} $1"; }
warn() { echo -e "${YELLOW}[!]${NC} $1"; }
err() { echo -e "${RED}[-]${NC} $1"; }

# 检查二进制
check_binaries() {
    local missing=0
    for bin in bin/ZLMediaKit bin/owl bin/gb28181-sim; do
        if [ ! -x "$bin" ]; then
            err "缺失: $bin"
            missing=1
        fi
    done
    if [ $missing -eq 1 ]; then
        echo ""
        echo "请先运行: make owl gb28181-sim"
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

# 启动 ZLMediaKit
start_zlm() {
    if pgrep -f "ZLMediaKit" > /dev/null; then
        warn "ZLMediaKit 已在运行"
        return
    fi
    # 检查端口
    check_port $ZLM_HTTP_PORT || exit 1
    check_port 8554 || exit 1
    
    log "启动 ZLMediaKit..."
    mkdir -p "$WORK_DIR/logs" "$PID_DIR"
    cd "$WORK_DIR" && ./bin/ZLMediaKit -c config/zlm.ini > logs/zlm.log 2>&1 &
    echo $! > "$PID_DIR/zlm.pid"
    
    # 等待 ZLM 启动完成
    for i in {1..5}; do
        if nc -z 127.0.0.1 $ZLM_HTTP_PORT 2>/dev/null; then
            log "ZLMediaKit 已启动 (HTTP: $ZLM_HTTP_PORT, RTSP: 8554)"
            return 0
        fi
        sleep 1
    done
    err "ZLMediaKit 启动超时，检查 logs/zlm.log"
    tail -5 logs/zlm.log 2>/dev/null
    exit 1
}

# 启动 OWL
start_owl() {
    if pgrep -f "owl" > /dev/null; then
        warn "OWL 已在运行"
        return
    fi
    log "启动 OWL..."
    # owl 配置必须在二进制同目录
    cp "$WORK_DIR/config/owl/config.toml" "$WORK_DIR/bin/config.toml"
    mkdir -p "$WORK_DIR/bin/logs" "$WORK_DIR/bin/recordings" "$PID_DIR"
    cd "$WORK_DIR/bin" && ./owl -conf . > logs/owl.log 2>&1 &
    echo $! > "$PID_DIR/owl.pid"
    cd "$WORK_DIR"
    
    # 等待 OWL 启动完成 (检查 SIP 端口)
    log "等待 OWL 启动..."
    for i in {1..10}; do
        if nc -z 127.0.0.1 $OWL_SIP_PORT 2>/dev/null; then
            log "OWL 已启动 (HTTP: $OWL_HTTP_PORT, SIP: $OWL_SIP_PORT)"
            return 0
        fi
        sleep 1
    done
    err "OWL 启动超时，检查 bin/logs/owl.log"
    tail -5 "$WORK_DIR/bin/logs/owl.log" 2>/dev/null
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
    # 清理所有相关进程
    pkill -f "ZLMediaKit" 2>/dev/null || true
    pkill -f "owl.*-conf" 2>/dev/null || true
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
    if pgrep -f "ZLMediaKit" > /dev/null; then
        log "ZLMediaKit: 运行中"
    else
        warn "ZLMediaKit: 未运行"
    fi
    if pgrep -f "owl.*-conf" > /dev/null; then
        log "OWL: 运行中"
    else
        warn "OWL: 未运行"
    fi
    echo ""
}

# 帮助
usage() {
    echo "用法: $0 [命令]"
    echo ""
    echo "命令 (互斥场景):"
    echo "  gb28181   ZLM + OWL + GB28181 模拟器"
    echo "  onvif     ONVIF 模拟器 (含 RTSP)"
    echo "  rtsp      RTSP 文件服务器"
    echo "  stop      停止所有后台服务"
    echo "  status    查看服务状态"
    echo ""
    echo "配置 (环境变量):"
    echo "  LOCAL_IP       本机 IP (默认: 自动检测)"
    echo "  OWL_SIP_PORT   OWL SIP 端口 (默认: 15060)"
    echo "  OWL_HTTP_PORT  OWL HTTP 端口 (默认: 15123)"
    echo "  ZLM_HTTP_PORT  ZLM HTTP 端口 (默认: 8220)"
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
        start_zlm
        start_owl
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
