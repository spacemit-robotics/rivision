/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT / Rivision. All rights reserved.
 * BSD-style license.
 *
 * @File      :    core_allocator.c
 * @Brief     :    CPU/NPU 核预留管理器 (x86_64 简化版)
 *
 *                  x86_64 平台说明:
 *                    - x86_64 没有异构 NPU 核 (不像 SpacemiT K3 的 16 核布局)
 *                    - 不需要预留特定核给 llama-server
 *                    - llama-server 自动使用全部可用 CPU 核
 *                    - 本模块简化为 no-op，仅保留 API 兼容
 *
 *                  原始 SpacemiT K3 A100 16 核布局 (riscv64):
 *                    Core 0-7:   系统 / Vision ONNX
 *                    Core 8-11:  Vision ONNX (SMT)
 *                    Core 12-15: Text GGUF (llama.cpp)
 *
 *                  x86_64 替代方案:
 *                    - 系统层: systemd cgroup 控制 CPU 份额
 *                    - 进程层: taskset / numactl 绑定物理核
 *                    - 应用层: llama-server --threads N 自动使用 CPU
 *------------------------------------------------------------------------------
 */

#include "core_allocator.h"
#include "log.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <pthread.h>

/*
 * x86_64 上 CoreAllocator 是 no-op
 *
 * 设计理由:
 *   1. x86_64 是通用 CPU 架构，没有专用的 NPU 核需要预留
 *   2. llama-server 在 x86_64 上自动检测 CPU 核心并使用
 *   3. 进程隔离通过 cgroup / systemd 实现，不需要应用层核预留
 *   4. 如果未来需要做核绑定，可以通过 cpuset cgroup 实现
 *
 * 保留 API 的目的:
 *   - 保持与 riscv64 版本的代码兼容性
 *   - main.cpp 仍然调用 Init/Cleanup，不需要改业务逻辑
 *   - 未来如果需要做精细 CPU 资源管理，可以重新启用
 */

#define MAX_ALLOCATIONS 16

static struct {
    CoreAllocation allocs[MAX_ALLOCATIONS];
    int count;
    pthread_mutex_t mu;
    int initialized;
} g_allocator = { .count = 0, .initialized = 0, .mu = PTHREAD_MUTEX_INITIALIZER };

int CoreAllocator_Init(CoreAllocMode mode) {
    pthread_mutex_lock(&g_allocator.mu);
    if (!g_allocator.initialized) {
        g_allocator.count = 0;
        g_allocator.initialized = 1;
        LOG_INFO("CoreAllocator initialized (x86_64 mode=%d, no-op)", mode);
    }
    pthread_mutex_unlock(&g_allocator.mu);
    return 0;
}

const CoreAllocation* CoreAllocator_Alloc(const char* name, int num_cores, int* core_ids) {
    /*
     * x86_64: 不做实际核预留，仅记录分配请求（用于调试和日志）
     *
     * 注: 实际核绑定不在应用层做，而是依赖:
     *   - llama-server 自身: --threads N (CPU 线程数)
     *   - 系统层: systemd cgroup (CPU 份额)
     *   - 可选: taskset / numactl 在启动脚本中绑定
     */
    if (!name || num_cores <= 0 || num_cores > 16) return NULL;

    pthread_mutex_lock(&g_allocator.mu);

    /* Check if already exists */
    for (int i = 0; i < g_allocator.count; i++) {
        if (strcmp(g_allocator.allocs[i].name, name) == 0) {
            pthread_mutex_unlock(&g_allocator.mu);
            return &g_allocator.allocs[i];
        }
    }

    if (g_allocator.count >= MAX_ALLOCATIONS) {
        pthread_mutex_unlock(&g_allocator.mu);
        LOG_ERROR("CoreAllocator: max allocations reached");
        return NULL;
    }

    CoreAllocation* alloc = &g_allocator.allocs[g_allocator.count++];
    memset(alloc, 0, sizeof(*alloc));
    snprintf(alloc->name, sizeof(alloc->name), "%s", name);
    alloc->core_count = num_cores;
    if (core_ids) {
        for (int i = 0; i < num_cores && i < 16; i++) {
            alloc->core_ids[i] = core_ids[i];
        }
    }

    LOG_DEBUG("CoreAllocator (x86_64 no-op): registered '%s' request for %d cores (no actual binding)",
             name, num_cores);

    pthread_mutex_unlock(&g_allocator.mu);
    return alloc;
}

const CoreAllocation* CoreAllocator_Find(const char* name) {
    if (!name) return NULL;
    pthread_mutex_lock(&g_allocator.mu);
    for (int i = 0; i < g_allocator.count; i++) {
        if (strcmp(g_allocator.allocs[i].name, name) == 0) {
            pthread_mutex_unlock(&g_allocator.mu);
            return &g_allocator.allocs[i];
        }
    }
    pthread_mutex_unlock(&g_allocator.mu);
    return NULL;
}

void CoreAllocator_Release(const char* name) {
    (void)name;
    /* No-op on x86_64 - allocations are not bound to actual resources */
}

void CoreAllocator_Cleanup(void) {
    pthread_mutex_lock(&g_allocator.mu);
    g_allocator.count = 0;
    g_allocator.initialized = 0;
    pthread_mutex_unlock(&g_allocator.mu);
    LOG_INFO("CoreAllocator cleaned up (x86_64 no-op)");
}
