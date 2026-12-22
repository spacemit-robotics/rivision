#!/bin/sh
# hub 模型同步 helper: 目录级 hash 粗筛 + 细粒度 diff 增量复制
# 用法: sync-models.sh <src_models_dir> <dst_models_dir> <kind>
#   - src_models_dir: 模型源目录（含若干子目录）
#   - dst_models_dir: 模型目标目录（空着会被创建）
#   - kind: 用于显示的标签 (LLM模型)
#   排除: 顶层 vlm 子目录
#
# 策略:
#   1. 用 ls -l 一次性读出目录内所有文件的 size+mtime（1次网络 I/O）
#   2. 聚合 hash 与 .sync-manifest 中存储的上次值比较
#   3. hash 未变 → 跳过，零 I/O
#   4. hash 变了 → 遍历文件做 size + cksum diff，只复制实际不同的文件
#
# 退出码 (POSIX 友好, 适用于 set -e 调用方):
#   0 = 成功 (无论是否有文件被复制, 都视为成功)
#   1 = 出错 (源目录不存在)
#   "是否有变更" 通过检查目标目录的 .sync-changes 文件传递
#   (调用方用 `[ -s "$DST/.sync-changes" ]` 判定)
set -u

SRC_DIR="$1"
DST_ROOT="$2"
KIND="$3"
MANIFEST="$DST_ROOT/.sync-manifest"

if [ ! -d "$SRC_DIR" ]; then
    echo "  ⚠️  ${KIND}源目录不存在 ($SRC_DIR)" >&2
    rm -f "$MANIFEST" 2>/dev/null
    exit 2
fi

# 快速目录 hash: ls -l 一次性获取所有文件 size+mtime，排序后 hash
#   - ls -l 每行: -rw-r--r-- 1 u g 1234 Jan 1 00:00 name
#   - 我们只取 size(5) 和 mtime(6) 和 basename(8)
#   - 不读文件内容，纯 metadata，单次 I/O
dir_hash() {
    # 使用 stat 更可靠（跨平台 mtime）
    (cd "$1" && stat -c '%s %Y' -- * 2>/dev/null | sort | sha256sum | awk '{print $1}')
}

# 列出所有子目录（排除 vlm）
SUBDIRS=$(for d in "$SRC_DIR"/*/; do
    [ -d "$d" ] || continue
    case "$d" in
        */vlm/) continue ;;
    esac
    basename "$d"
done)

ANY_CHANGED=0

# 清理上次构建的变更标记 (本次重新累计)
rm -f "$DST_ROOT/.sync-changes" 2>/dev/null || true

for sub in $SUBDIRS; do
    src_dir="$SRC_DIR/$sub"
    dst_dir="$DST_ROOT/$sub"
    [ ! -d "$src_dir" ] && continue

    echo "  📦 同步${KIND}: $sub"

    # Step 1: 目录级 hash 粗筛
    src_hash=$(dir_hash "$src_dir")
    old_hash=$(awk -F'|' -v s="$sub" '$1==s{print $2}' "$MANIFEST" 2>/dev/null)

    if [ "$src_hash" = "${old_hash:-}" ]; then
        echo "    ✅ 已是最新"
        continue
    fi

    mkdir -p "$dst_dir"

    # Step 2: hash 变了，细粒度 diff
    copied=0
    for f in "$src_dir"/*; do
        [ -f "$f" ] || continue
        rel=$(basename "$f")
        d="$dst_dir/$rel"
        mkdir -p "$(dirname "$d")"

        if [ -f "$d" ]; then
            ss=$(stat -c%s "$f" 2>/dev/null || echo 0)
            ds=$(stat -c%s "$d" 2>/dev/null || echo 0)
            if [ "$ss" = "$ds" ]; then
                if [ "$ss" -gt 1048576 ]; then
                    # >1MB: cksum 比对
                    f1=$(cksum "$f" 2>/dev/null | awk '{print $1}')
                    f2=$(cksum "$d" 2>/dev/null | awk '{print $1}')
                    [ "$f1" = "$f2" ] && continue
                else
                    # ≤1MB: byte-for-byte
                    cmp -s "$f" "$d" && continue
                fi
            fi
        fi

        if cp "$f" "$d" 2>/dev/null; then
            copied=$((copied + 1))
            case "$d" in
                "$DST_ROOT"/*) echo "${d#"$DST_ROOT"/}" ;;
                *)              echo "$d" ;;
            esac >> "$DST_ROOT/.sync-changes"
        fi
    done

    # 更新 manifest
    {
        grep -vF "$sub|" "$MANIFEST" 2>/dev/null || true
        printf '%s|%s\n' "$sub" "$src_hash"
    } > "${MANIFEST}.tmp" && mv "${MANIFEST}.tmp" "$MANIFEST"

    if [ "$copied" -gt 0 ]; then
        echo "    ⚡ 复制了 $copied 个文件"
        ANY_CHANGED=1
    else
        echo "    ✅ 已是最新"
    fi
done

# 退出码 (POSIX 友好):
#   0 = 成功 (无论是否有变更)
#   1 = 源目录不存在 (前置检查失败)
# "是否实际复制了文件" 通过 $DST_ROOT/.sync-changes 是否存在且非空判断
exit 0
