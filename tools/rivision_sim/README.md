# RiVision Sim - 视频流模拟器

生成 RTSP/GB28181/ONVIF 测试视频流，用于开发调试和产品演示。

## 组件

| 组件 | 功能 | 协议 |
|------|------|------|
| `rtsp-server` | RTSP 视频服务器 | RTSP |
| `gb28181-sim` | GB28181 设备模拟器 | GB28181/SIP |
| `onvif-sim` | ONVIF 摄像头模拟器 | ONVIF/WS-Discovery |
| `owl` | 视频管理平台 (可选) | HTTP/SIP |

## 快速开始

```bash
# 构建模拟器
make

# 构建 OWL (GB28181 测试需要)
make owl

# 运行测试
./run.sh gb28181    # GB28181 完整测试
./run.sh onvif      # ONVIF 测试
./run.sh rtsp       # RTSP 文件服务
./run.sh            # 查看帮助
```

## 使用方法

### 1. GB28181 完整测试 (推荐)

```bash
# 一键启动 ZLMediaKit + OWL + GB28181 模拟器
./run.sh gb28181

# 指定本机 IP (多网卡环境)
LOCAL_IP=192.168.1.100 ./run.sh gb28181

# 停止服务
./run.sh stop

# 查看状态
./run.sh status
```

### 2. ONVIF 测试

```bash
# 启动 ONVIF 模拟器 (自动启动 rtsp-server)
./run.sh onvif
```

### 3. RTSP 文件服务

```bash
# 启动 RTSP 服务器
./run.sh rtsp

# 访问视频流 (认证: admin:123456)
ffplay rtsp://admin:123456@localhost:8554/cam1.mp4
```

### 4. 单独运行组件

```bash
# GB28181 模拟器
./bin/gb28181-sim -c config/gb28181.yaml

# ONVIF 模拟器
./bin/onvif-sim -c config/onvif.yaml

# RTSP 服务器 (auth loop dir port)
./bin/rtsp-server 1 1 ./mp4path/ 8554
```

## 目录结构

```
rivision_sim/
├── Makefile                    # 构建脚本
├── run.sh                      # 运行脚本 (一键启动)
├── README.md
├── bin/                        # 二进制输出
│   ├── owl, gb28181-sim, onvif-sim, rtsp-server
│   └── config.toml, data.db    # OWL 运行时配置
├── config/                     # 配置目录
│   ├── gb28181.yaml            # GB28181 模拟器配置
│   ├── onvif.yaml              # ONVIF 模拟器配置
│   ├── owl/config.toml         # OWL 配置模板
│   └── zlm.ini                 # ZLMediaKit 配置
├── mp4path/                    # 视频文件目录
│   └── cam1~4.mp4
├── gb28181-sim/                # GB28181 模拟器源码
├── onvif-sim/                  # ONVIF 模拟器源码
├── third_party/simple-rtsp-server/  # RTSP 服务器 (C, 上游 BreakingY/simple-rtsp-server)
└── onvif-go/                   # ONVIF 服务端库
```

## 环境变量

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `LOCAL_IP` | 自动检测 | 本机 IP 地址 |
| `OWL_SIP_PORT` | 15060 | OWL SIP 端口 |
| `OWL_HTTP_PORT` | 15123 | OWL HTTP 端口 |
| `ZLM_HTTP_PORT` | 8220 | ZLMediaKit HTTP 端口 |
| `RTSP_PORT` | 8554 | RTSP 端口 |

## 架构图

```
┌─────────────────┐     视频流      ┌─────────────────┐
│  rivision_sim   │ ──────────────► │  rivision_owl   │
│  (模拟器)        │  RTSP/GB28181   │  (视频平台)      │
└─────────────────┘    /ONVIF       └────────┬────────┘
                                             │
                                             ▼
                                    ┌─────────────────┐
                                    │ rivision_worker │
                                    │  (推理节点)      │
                                    └─────────────────┘
```

## 许可证

Apache-2.0
