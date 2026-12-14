/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT / Rivision. All rights reserved.
 * BSD-style license.
 *
 * @File      :    core_allocator.c
 * @Brief     :    llama-server 子进程 CPU/NPU 核预留管理器实现
 *
 *                  - pthread_mutex 保护的命名核集注册表（MAX_ALLOCATIONS=16）
 *                  - CoreAllocator_Alloc / _Find / _Release / _Cleanup 全生命周期 API
 *                  - 当前 Release() 为 no-op（分配在进程生命周期内持久化）
 *
 *                  与 worker_ai/src/core_allocator.c 共用实现，通过 symlink 避免重复
 *------------------------------------------------------------------------------
 */

#include "core_allocator.h"
#include "log.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <pthread.h>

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
        LOG_INFO("CoreAllocator initialized (mode=%d)", mode);
    }
    pthread_mutex_unlock(&g_allocator.mu);
    return 0;
}

const CoreAllocation* CoreAllocator_Alloc(const char* name, int num_cores, int* core_ids) {
    if (!name || num_cores <= 0 || num_cores > 16) return NULL;

    pthread_mutex_lock(&g_allocator.mu);

    // Check if already exists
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
    for (int i = 0; i < num_cores && i < 16; i++) {
        alloc->core_ids[i] = core_ids[i];
    }

    LOG_INFO("CoreAllocator: allocated '%s' on cores [%s]",
             name, alloc->core_ids[0] >= 0 ? "configured" : "none");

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
    // Currently no-op — allocations persist for process lifetime
}

void CoreAllocator_Cleanup(void) {
    pthread_mutex_lock(&g_allocator.mu);
    g_allocator.count = 0;
    g_allocator.initialized = 0;
    pthread_mutex_unlock(&g_allocator.mu);
    LOG_INFO("CoreAllocator cleaned up");
}
