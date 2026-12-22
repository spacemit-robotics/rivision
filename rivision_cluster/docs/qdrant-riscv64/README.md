# Qdrant RISC-V64 支持

Qdrant 官方**不提供 RISC-V64 的预编译包**，因此在 K3 等 RISC-V 平台上
需要自行编译。本目录保存了 SpacemiT 的 RISC-V 适配改动、编译说明和
功能等价性报告。

## 为什么二进制不入 git

编译产物约 **121.6 MB**（127,569,824 字节），超过 GitHub 单文件
**100 MB** 的硬限制，无法直接提交。Git LFS 虽然可以绕过该限制，但会让
CI 在检出阶段下载 128 MB 对象，实测导致 Board CI 在 `检出 PR 提交`
阶段中断。因此二进制不入库，改为：

- 从归档服务器获取（推荐）：
  ```bash
  ./scripts/setup-deps.sh --binaries
  ```
  脚本会下载到 `src/rivision_worker/third_party/qdrant/bin/qdrant`
  并做 sha256 校验。

- 或按本文档在 RISC-V64 Linux 上自行编译（见 `BUILD_RISCV64.md`）。

## 目录结构

```
docs/qdrant-riscv64/
├── BUILD_RISCV64.md                  # 完整编译步骤（工具链、选项、排错）
├── FUNCTIONAL_EQUIVALENCE_REPORT.md   # 与标量实现的功能等价性验证
├── rvv_test.c                        # RVV 1.0 intrinsics 验证程序
└── patched/                          # RISC-V 适配后的源文件
    ├── Cargo.toml
    ├── lib/...
    └── src/...
```

`patched/` 中的文件按 Qdrant 仓库内的原始路径存放，基于 Qdrant **1.19.0**。

## 适配要点

| 文件 | 作用 |
| --- | --- |
| `lib/quantization/src/riscv_detect.rs` | 运行时探测 RVV 支持 |
| `lib/quantization/cpp/riscv64.c` | 量化内核的 RVV 实现 |
| `lib/quantization/build.rs` | 按目标架构选择编译选项 |
| `lib/segment/src/spaces/riscv_detect.rs` | 距离计算的 RVV 探测 |
| `lib/segment/src/spaces/simple_rvv.rs` | 距离计算的 RVV 实现 |
| `Cargo.toml` | riscv64 目标的依赖与特性调整 |

## 应用改动并编译

1. 获取 Qdrant 1.19.0 源码：
   ```bash
   git clone --depth 1 --branch v1.19.0 https://github.com/qdrant/qdrant.git
   cd qdrant
   ```
2. 覆盖本目录中的适配文件（路径与仓库内一致）：
   ```bash
   cp -r docs/qdrant-riscv64/patched/. /path/to/qdrant/
   ```
3. 按 `BUILD_RISCV64.md` 安装工具链并编译：
   ```bash
   cargo build --release --target riscv64gc-unknown-linux-gnu
   ```
4. 把产物放到 Worker 目录：
   ```bash
   cp target/riscv64gc-unknown-linux-gnu/release/qdrant \
      src/rivision_worker/third_party/qdrant/bin/qdrant
   ```

## 校验和

当前归档中的二进制：

```
sha256  256b60c119890d41965b52c7b1b7c54f029cb0dbcb700047184755870fa1db2f
size    127569824 bytes
arch    riscv64 (ELF, lp64d)
```

自行编译的产物哈希会不同，此时请同步更新
`scripts/setup-deps.sh` 中的期望值。
