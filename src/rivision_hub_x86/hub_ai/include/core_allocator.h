/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT / Rivision. All rights reserved.
 * BSD-style license.
 *
 * @File      :    core_allocator.h
 * @Brief     :    llama-server 子进程的 CPU/NPU 核预留管理
 *
 *                  - CORE_ALLOC_STATIC: 启动时固定分配核集
 *                  - CORE_ALLOC_DYNAMIC: 按需动态分配
 *                  - CoreAllocation:    命名核集及核 ID 列表
 *
 *                  SpacemiT K3 A100 16 核布局:
 *                    Core 0-7:   系统 / Vision ONNX
 *                    Core 8-11: Vision ONNX (SMT)
 *                    Core 12-15: Text GGUF (llama.cpp)
 *
 *                  C-compatible API (extern "C")
 *------------------------------------------------------------------------------
 */

#ifndef HUB_AI_CORE_ALLOCATOR_H
#define HUB_AI_CORE_ALLOCATOR_H

#include <stdbool.h>

#ifdef __cplusplus
extern "C" {
#endif

/* ============================================================================
 * Core allocation types
 * ============================================================================*/
typedef struct {
    int  id;
    char name[64];
    int  core_ids[16];
    int  core_count;
} CoreAllocation;

typedef enum {
    CORE_ALLOC_STATIC = 0,  /* Pre-allocated, fixed cores */
    CORE_ALLOC_DYNAMIC = 1, /* On-demand allocation */
} CoreAllocMode;

/* ============================================================================
 * API
 * ============================================================================*/

/* Initialize core allocator (reserve NPU cores for llama-server) */
int CoreAllocator_Init(CoreAllocMode mode);

/* Allocate a named core set for a given purpose.
 * Returns pointer to static allocation — do NOT free. */
const CoreAllocation* CoreAllocator_Alloc(const char* name, int num_cores, int* core_ids);

/* Find an existing allocation by name */
const CoreAllocation* CoreAllocator_Find(const char* name);

/* Release an allocation */
void CoreAllocator_Release(const char* name);

/* Cleanup all allocations */
void CoreAllocator_Cleanup(void);

#ifdef __cplusplus
}
#endif

#endif /* HUB_AI_CORE_ALLOCATOR_H */
