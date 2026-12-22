# 在 RISC-V64 Linux 上编译 Qdrant 1.19.0

本文档详细说明如何在 RISC-V64 Linux 系统上编译 Qdrant 1.19.0（已添加 RVV 支持的版本）。

---

## 1. 系统要求

### 1.1 硬件

| 等级 | CPU | VLEN | 推荐度 |
|------|-----|------|--------|
| **推荐** | SpacemiT K1 / K1Pro | 256/512 bit | ⭐⭐⭐ |
| 推荐 | SG2042 (Pioneer) | 512 bit | ⭐⭐⭐ |
| 推荐 | Sipeed Lichee Pi 4A (TH1520) | 128 bit | ⭐⭐ |
| 推荐 | StarFive VisionFive 2 (JH7110) | 128 bit | ⭐⭐ |
| 兼容 | 任何 RV64GC CPU（无 V 扩展）| - | ⭐ (fallback only) |

最低要求：RV64GC（不支持向量时使用标量 fallback）。

### 1.2 操作系统

- **推荐**: Ubuntu 24.04+ for RISC-V, Debian sid RISC-V, RevyOS, OpenEuler RISC-V
- **内核**: Linux 5.18+ （更早的内核可能没有 RVV hwcap 报告，需要 ≥ 6.0）
- **包管理器**: apt (Debian/Ubuntu) / dnf/yum (OpenEuler)

### 1.3 工具链

- **Rust**: 1.97 或更新（项目要求）
- **C 编译器**: GCC 13+ 或 Clang 17+（支持 RVV 1.0）
- **链接器**: 默认即可
- **pkg-config**: 用于系统库检测

---

## 2. 安装工具链

### 2.1 Rust 工具链

```bash
# 方式 1: rustup（推荐）
curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs | sh
source "$HOME/.cargo/env"

# 添加 RISC-V target
rustup target add riscv64gc-unknown-linux-gnu

# 验证版本
rustc --version  # 必须 ≥ 1.97
```

### 2.2 C 工具链

#### Ubuntu/Debian (RISC-V)
```bash
sudo apt update
sudo apt install -y \
    build-essential \
    gcc-riscv64-linux-gnu \
    g++-riscv64-linux-gnu \
    binutils-riscv64-linux-gnu \
    pkg-config \
    libssl-dev \
    protobuf-compiler
```

#### RevyOS（深度衍生发行版）
```bash
sudo pacman -S \
    base-devel \
    gcc \
    rust \
    openssl \
    protobuf
```

#### 自编译 GCC（如果系统包太旧）

```bash
# 下载 GCC 13.2 源码
wget https://ftp.gnu.org/gnu/gcc/gcc-13.2.0/gcc-13.2.0.tar.xz
tar xf gcc-13.2.0.tar.xz
cd gcc-13.2.0

# 配置（启用 RISC-V + RVV）
./contrib/download_prerequisites
mkdir build && cd build
../configure \
    --target=riscv64-unknown-linux-gnu \
    --prefix=/opt/riscv64-toolchain \
    --with-arch=rv64gcv_zfhmin \
    --with-abi=lp64d \
    --enable-languages=c,c++ \
    --disable-multilib
make -j$(nproc)
sudo make install

# 加入 PATH
export PATH=/opt/riscv64-toolchain/bin:$PATH
```

### 2.3 验证工具链

```bash
# 检查 GCC 是否支持 RVV
riscv64-linux-gnu-gcc -v
riscv64-linux-gnu-gcc -march=rv64gcv -mabi=lp64d -E - < /dev/null > /dev/null && echo "RVV supported"

# 检查 QEMU（如果有）
which qemu-riscv64-static
```

---

## 3. 项目准备

### 3.1 克隆代码

```bash
git clone <your-qdrant-repo-url> qdrant_riscv64
cd qdrant_riscv64
# 或者直接使用已有的目录
cd /home/jdsk/work/tmp/rivision/tmp/qdrant_riscv64
```

### 3.2 修改 Cargo 配置（关键）

**创建/编辑 `.cargo/config.toml`**：

```bash
mkdir -p .cargo
cat > .cargo/config.toml <<'EOF'
[build]
target = "riscv64gc-unknown-linux-gnu"

[target.riscv64gc-unknown-linux-gnu]
linker = "riscv64-linux-gnu-gcc"
ar = "riscv64-linux-gnu-ar"
EOF
```

### 3.3 检查 RISC-V 工具链路径

```bash
which riscv64-linux-gnu-gcc
# 应该输出: /usr/bin/riscv64-linux-gnu-gcc 或类似
```

如果工具链不在 PATH 中，设置环境变量：

```bash
export CARGO_TARGET_RISCV64GC_UNKNOWN_LINUX_GNU_LINKER=/usr/bin/riscv64-linux-gnu-gcc
```

---

## 4. 编译选项

### 4.1 推荐编译（启用 RVV）

```bash
# 启用 RVV + 优化
export RUSTFLAGS="-C target-feature=+v -C opt-level=3"
export CC_riscv64gc_unknown_linux_gnu=riscv64-linux-gnu-gcc
export CXX_riscv64gc_unknown_linux_gnu=riscv64-linux-gnu-g++

# 使用原生 target 编译（如果直接在 RISC-V 硬件上运行）
cargo build --release --target riscv64gc-unknown-linux-gnu
```

### 4.2 通用二进制（不依赖 RVV）

如果你想构建一个能在 RVV 和非 RVV 硬件上运行的"胖二进制"：

```bash
# 不设置 RUSTFLAGS
unset RUSTFLAGS

# 运行时检测会自动 fallback 到标量路径
cargo build --release --target riscv64gc-unknown-linux-gnu
```

### 4.3 在 x86_64 上交叉编译

```bash
# 安装 target
rustup target add riscv64gc-unknown-linux-gnu

# 设置交叉编译
export CC_riscv64gc_unknown_linux_gnu=riscv64-linux-gnu-gcc
export CXX_riscv64gc_unknown_linux_gnu=riscv64-linux-gnu-g++
export CARGO_TARGET_RISCV64GC_UNKNOWN_LINUX_GNU_LINKER=riscv64-linux-gnu-gcc

# 启用 RVV
export RUSTFLAGS="-C target-feature=+v"

cargo build --release --target riscv64gc-unknown-linux-gnu
```

### 4.4 完整发布构建示例

```bash
#!/bin/bash
set -e

cd /home/jdsk/work/tmp/rivision/tmp/qdrant_riscv64

# 工具链
export PATH=/usr/bin:$PATH
export CC_riscv64gc_unknown_linux_gnu=riscv64-linux-gnu-gcc
export CXX_riscv64gc_unknown_linux_gnu=riscv64-linux-gnu-g++
export CARGO_TARGET_RISCV64GC_UNKNOWN_LINUX_GNU_LINKER=riscv64-linux-gnu-gcc

# RVV 优化
export RUSTFLAGS="-C target-feature=+v -C opt-level=3 -C codegen-units=1"

# 编译
cargo build \
    --release \
    --target riscv64gc-unknown-linux-gnu \
    --features deb

# 输出位置
echo "Binary: target/riscv64gc-unknown-linux-gnu/release/qdrant"
```

---

## 5. 验证编译

### 5.1 检查二进制架构

```bash
file target/riscv64gc-unknown-linux-gnu/release/qdrant
# 应输出: ELF 64-bit LSB executable, UCB RISC-V, ...

# 架构详细信息
readelf -h target/riscv64gc-unknown-linux-gnu/release/qdrant | grep -E "Class|Machine|Flags"
```

### 5.2 检查 RVV 指令是否生成

```bash
# 反汇编并查找 RVV 指令
riscv64-linux-gnu-objdump -d target/riscv64gc-unknown-linux-gnu/release/qdrant \
    | grep -E "vsetvli|vle\.|vse\.|vfmacc" | head -20

# 应该看到 vfmacc.vv, vle32.v, vse32.v 等指令
```

### 5.3 运行测试

```bash
# 直接在 RISC-V 硬件上运行
cargo test --release --target riscv64gc-unknown-linux-gnu

# 或通过 QEMU（仅供冒烟测试）
qemu-riscv64 -L /usr/riscv64-linux-gnu \
    target/riscv64gc-unknown-linux-gnu/release/qdrant --help
```

### 5.4 验证 RVV 运行时检测

启动 qdrant 时观察启动日志，应该看到类似：

```
INFO qdrant: Available CPU features: {"rvv": true}
```

或者通过 API 验证：

```bash
# 检查 telemetry API
curl http://localhost:6333/telemetry | jq '.result.app.cpu_flags'
```

---

## 6. 常见问题排查

### 6.1 编译错误：`undefined reference to '__riscv_v...'`

**原因**: C 编译时没有启用 RVV。

**解决**: 确保 `build.rs` 中有正确的 RISC-V 标志。检查 `target/riscv64gc-unknown-linux-gnu/release/build/quantization-*/output`：

```bash
ls target/riscv64gc-unknown-linux-gnu/release/build/quantization-*/
cat target/riscv64gc-unknown-linux-gnu/release/build/quantization-*/output | grep riscv64
```

应看到 `-march=rv64gcv_zvfhmin -mabi=lp64d`。

### 6.2 链接错误：`cc: error: unrecognized command-line option '-march=rv64gcv'`

**原因**: GCC 版本太旧（< 13）。

**解决**: 升级 GCC 或使用 Clang：
```bash
export CC_riscv64gc_unknown_linux_gnu=clang
```

### 6.3 运行时崩溃：`Illegal instruction` 在 RVV 函数中

**原因**: 运行时 CPU 不支持 RVV，但代码路径被执行了。

**解决**: 检查 `riscv_detect::rvv_available()`：

```bash
# 在 CPU 上检查是否真的支持 RVV
cat /proc/cpuinfo | grep -i "isa"
# 应该看到 "rv64imafdcv" 或包含 'v' 的字符串
```

如果没有 'v'，说明硬件不支持 RVV，二进制应该 fallback 到标量路径。

### 6.4 jemalloc 链接失败

**问题**: `error: failed to run custom build command for tikv-jemalloc-sys`

**解决**: jemalloc 已经为 RISC-V 启用了（在 Cargo.toml 中检查 `target_arch = "riscv64"`）。如果失败，可能需要：

```bash
# 安装额外依赖
sudo apt install -y autoconf automake libtool
```

### 6.5 编译时间过长

**优化建议**:

```bash
# 使用 mold 链接器（快 5-10 倍）
sudo apt install mold
export CARGO_TARGET_RISCV64GC_UNKNOWN_LINUX_GNU_LINKER=/usr/bin/riscv64-linux-gnu-ld.mold

# 减少 LTO（编译更快但运行稍慢）
export RUSTFLAGS="-C target-feature=+v -C opt-level=3 -C codegen-units=16 -C lto=thin"

# 或使用 sccache
cargo install sccache
export RUSTC_WRAPPER=sccache
```

---

## 7. 性能调优

### 7.1 验证 RVV 加速生效

```bash
# 创建一个 1000 维的测试集合
# 比较 RVV vs 标量实现的吞吐
cargo bench --target riscv64gc-unknown-linux-gnu --bench encode
```

### 7.2 关键参数

```toml
# Cargo.toml 中可以调整
[profile.release]
lto = "fat"           # 完全 LTO（更慢编译，更快运行）
codegen-units = 1     # 最大化跨 crate 优化
opt-level = 3         # 完全优化

[profile.release.package."*"]
opt-level = 3
```

### 7.3 CPU 亲和性

```bash
# 绑定到特定 RISC-V 核心（小核 vs 大核）
taskset -c 0-3 ./target/release/qdrant
```

### 7.4 内存分配器

#### Page size tuning

`jemalloc` 已经为 RISC-V 启用。RISC-V 服务器 CPU (SpacemiT K1、SG2042、JH7110) 默认使用 **64 KiB (lg_page=16)** 内核页，远大于 x86_64 的 4 KiB。`.cargo/config.toml` 已默认设置 `JEMALLOC_SYS_WITH_LG_PAGE=16` 让 jemalloc 分配器页与内核页一致，从而：

- 减少 metadata 开销
- 大块分配（HNSW graph nodes、segment payloads、vector storage）能用上更大的 run/page
- 避免 sub-page 浪费

**验证当前 jemalloc 配置：**

```bash
# 启动时观察 jemalloc 设置
getconf PAGE_SIZE
# 在 RISC-V 服务器上应输出 65536
```

**自定义 page size：**

```bash
# 4 KiB（与 x86_64 一致，兼容性最好但 metadata 开销大）
export JEMALLOC_SYS_WITH_LG_PAGE=12
cargo clean -p tikv-jemalloc-sys && cargo build --release

# 2 MiB（hugepage，需要内核支持）
export JEMALLOC_SYS_WITH_LG_PAGE=21
cargo clean -p tikv-jemalloc-sys && cargo build --release
```

> ⚠️ **`lg_page` 必须在 tikv-jemalloc-sys 编译时设置**。修改后必须 `cargo clean -p tikv-jemalloc-sys` 强制重建。

#### Runtime MALLOC_CONF

运行时可通过环境变量调整 jemalloc 行为（无需重编译）：

```bash
# 加速 dirty/muzzy decay（减少 RSS 占用，但 CPU 略增）
export MALLOC_CONF="dirty_decay_ms:1000,muzzy_decay_ms:0"

# 调试模式（配置错误时 panic）
export MALLOC_CONF="abort_conf:true"
```

#### Fallback to system allocator

如果遇到 jemalloc 问题，回退到系统分配器：

```bash
MALLOC=system ./target/release/qdrant
```

---

## 8. 部署

### 8.1 复制二进制到目标

```bash
# 本机编译
scp target/riscv64gc-unknown-linux-gnu/release/qdrant user@riscv-host:/opt/qdrant/

# 或打包 .deb
cargo deb --target riscv64gc-unknown-linux-gnu
ls target/riscv64gc-unknown-linux-gnu/debian/
```

### 8.2 启动服务

```bash
# 复制 systemd 单元
sudo cp tools/qdrant.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now qdrant

# 查看日志
sudo journalctl -u qdrant -f
```

---

## 9. 参考链接

- [Qdrant 官方文档](https://qdrant.tech/documentation/)
- [RISC-V V 扩展规范](https://github.com/riscv/riscv-v-spec)
- [RVV Intrinsics 编程指南](https://github.com/riscv/rvv-intrinsic-doc)
- [SpacemiT K1 文档](https://www.spacemit.com/)
- [RISC-V 工具链 wiki](https://github.com/riscv-collab/riscv-gnu-toolchain)

---

## 10. 完整编译脚本

保存为 `build-riscv64.sh`：

```bash
#!/bin/bash
set -euo pipefail

# ============ 配置 ============
TARGET="riscv64gc-unknown-linux-gnu"
BUILD_TYPE="${1:-release}"  # debug 或 release
ENABLE_RVV="${2:-yes}"      # yes 或 no
QDRANT_DIR="$(cd "$(dirname "$0")" && pwd)"

cd "$QDRANT_DIR"

echo "==> Qdrant RISC-V64 build script"
echo "    Target: $TARGET"
echo "    Build type: $BUILD_TYPE"
echo "    RVV: $ENABLE_RVV"

# ============ 检查工具链 ============
if ! command -v "rustup" &> /dev/null; then
    echo "ERROR: rustup not found"
    exit 1
fi

if ! rustup target list --installed | grep -q "$TARGET"; then
    echo "==> Adding target $TARGET"
    rustup target add "$TARGET"
fi

if ! command -v "${TARGET%-*}-gcc" &> /dev/null && ! command -v "riscv64-linux-gnu-gcc" &> /dev/null; then
    echo "ERROR: RISC-V GCC not found"
    echo "Install with: sudo apt install gcc-riscv64-linux-gnu"
    exit 1
fi

# ============ 设置环境 ============
if [ "$ENABLE_RVV" = "yes" ]; then
    export RUSTFLAGS="-C target-feature=+v -C opt-level=3 -C codegen-units=1"
    echo "==> RVV enabled via RUSTFLAGS"
fi

if command -v "riscv64-linux-gnu-gcc" &> /dev/null; then
    export CC_riscv64gc_unknown_linux_gnu="riscv64-linux-gnu-gcc"
    export CXX_riscv64gc_unknown_linux_gnu="riscv64-linux-gnu-g++"
fi

# ============ cargo config ============
mkdir -p .cargo
cat > .cargo/config.toml <<EOF
[build]
target = "$TARGET"

[target.$TARGET]
linker = "${CC_riscv64gc_unknown_linux_gnu:-riscv64-linux-gnu-gcc}"
ar = "riscv64-linux-gnu-ar"
EOF

# ============ 编译 ============
echo "==> Building qdrant..."
cargo build --"$BUILD_TYPE" --target "$TARGET"

echo ""
echo "==> Build complete!"
echo "    Binary: target/$TARGET/$BUILD_TYPE/qdrant"
echo ""
echo "==> Verifying..."
file "target/$TARGET/$BUILD_TYPE/qdrant"
echo ""
echo "==> To verify RVV usage:"
echo "    riscv64-linux-gnu-objdump -d target/$TARGET/$BUILD_TYPE/qdrant | grep -E 'vfmacc|vle' | head"
```

```bash
chmod +x build-riscv64.sh
./build-riscv64.sh release yes
```

---

**最终验证清单**：

- [ ] `rustc --version` ≥ 1.97
- [ ] `rustup target list --installed | grep riscv64`
- [ ] `riscv64-linux-gnu-gcc --version | grep -E "13|14|15"` (≥ GCC 13)
- [ ] `cat /proc/cpuinfo | grep "isa"` 包含 'v' (运行时)
- [ ] `file target/riscv64gc-unknown-linux-gnu/release/qdrant` 报告 RISC-V
- [ ] `objdump -d` 包含 RVV 指令（如果启用）

完成上述步骤后，您应该拥有一个完整的、在 RISC-V64 上高效运行的 Qdrant 实例。
