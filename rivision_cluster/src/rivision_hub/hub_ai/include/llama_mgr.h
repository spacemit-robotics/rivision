/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT / Rivision. All rights reserved.
 * BSD-style license.
 *
 * @File      :    llama_mgr.h
 * @Brief     :    Unified llama-server subprocess manager
 *
 * worker_ai_vlm variant: compiled with LLAMA_MGR_ENABLE_TCM=0.
 *
 * Core Allocation Strategy (SpacemiT K3 A100, 16 cores):
 *   Core 0-7:   System / Vision ONNX
 *   Core 8-11:  Vision ONNX (SMT)
 *   Core 12-15: Text GGUF (llama.cpp)
 *
 * History:
 *   2026-08-07: C++ rewrite with RAII and std::thread.
 *------------------------------------------------------------------------------
 */

#ifndef LLAMA_MGR_H
#define LLAMA_MGR_H

#include <stdbool.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/*==============================================================================
 * Primitive Types
 *============================================================================*/

typedef intptr_t  LMGSptr;
typedef int32_t   LMGS32;
typedef int64_t   LMGS64;
typedef uint32_t  LMGU32;
typedef uint64_t  LMGU64;
typedef float     LMG_F32;
typedef bool      LMG_BOOL;
#ifndef TRUE
#define TRUE  1
#endif
#ifndef FALSE
#define FALSE 0
#endif

/* Log level (mirrors rivision log.h) */
typedef enum {
    LLAMA_MGR_LOG_DEBUG = 0,
    LLAMA_MGR_LOG_INFO  = 1,
    LLAMA_MGR_LOG_WARN  = 2,
    LLAMA_MGR_LOG_ERROR = 3,
} LlamaMgrLogLevel;

/*==============================================================================
 * TCM (Tightly-Coupled Memory) Policy
 *
 * worker_ai_vlm: TCM is DISABLED (compiled with LLAMA_MGR_ENABLE_TCM=0).
 * All TCM fields are ignored.
 *============================================================================*/
typedef struct {
    LMG_BOOL auto_clear;          /* DISABLED for worker_ai_vlm */
    LMGS32  detect_window_sec;  /* DISABLED */
    LMGS32  clear_timeout_ms;   /* DISABLED */
    char smi_path[256];      /* DISABLED */
} LlamaMgrTcmPolicy;

/*==============================================================================
 * Metrics (Prometheus /metrics endpoint)
 *
 * Compact summary intended to be exposed via RPC/WS to upstream services.
 * All fields default to 0 if not present in the response.
 *============================================================================*/
typedef struct {
    LMGS64  prompt_tokens_total;
    LMGS64  predicted_tokens_total;
    LMGS64  requests_total;
    LMGS64  slots_idle;
    LMGS64  slots_total;
    LMG_F32  kv_cache_usage_ratio;
    LMGS64  fetched_at_ms;     /* CLOCK_MONOTONIC ms, for staleness check */
} LlamaMgrMetrics;

/*==============================================================================
 * Configuration
 *
 * Passed to LlamaServerManager_Start(). All string fields must be
 * null-terminated C strings. Zero-initialized = use defaults.
 *============================================================================*/
typedef struct {
    /* Model */
    char  model_path[512];         /* GGUF model path (-m flag) */

    /* Multimodal (SMT / mmproj) */
    char  mmproj_path[512];        /* Legacy VLM mmproj path (--mmproj) */
    char  smt_config_dir[512];     /* SMT multimodal config dir (--smt-config-dir) */

    /* Network */
    char  host[64];                /* Listen host (default: 127.0.0.1) */
    LMGS32   port;                    /* HTTP port (default: 9090) */

    /* llama.cpp performance parameters */
    LMGS32   context_length;          /* -c: context size (default: 2048) */
    LMGS32   threads;                 /* -t: thread count (default: 4) */
    LMGS32   batch_size;             /* -b: batch size (NOT supported by spacemit-llama-server) */
    LMGS32   parallel;                /* -np: parallel sessions (default: 1) */

    /* Sampling */
    LMG_F32   temperature;
    LMG_F32   top_p;
    LMGS32   max_tokens;

    /* Text GGUF core affinity (set via SPACEMIT_PERFER_CORE_ID env var).
     * On SpacemiT K3: "12,13,14,15" for VLM cores (worker_ai_vlm).
     * Note: llama-server auto-detects cores when this is empty/unset.
     * Do NOT pass empty string — always unset the env var instead. */
    char  text_core_affinity[128];

    /* Lifecycle */
    LMGS32   startup_timeout_ms;     /* Wait for /health before returning (default: 60000) */
    LMGS32   health_check_ms;        /* Periodic health-check interval (default: 5000) */
    LMGS32   max_restart_attempts;   /* Crash retries within window before giving up (default: 3) */
    LMGS32   timeout_ms;             /* Per-request timeout (ms), informational only */

    /* Environment */
    char  ld_library_path[1024];  /* Override LD_LIBRARY_PATH for child. Empty=inherit parent env */
    char  binary_path[512];       /* Override llama-server binary path. Empty=auto-detect */

    /* TCM policy (DISABLED for worker_ai_vlm) */
    LlamaMgrTcmPolicy tcm;

    /* Memory control: prompt-cache ceiling (MiB) for llama-server child.
     * Default 256 MiB is safe for 4 GB cgroup + small VLM.
     * Set > 0 to override. 0 = manager default (256 MiB). */
    LMGS32   cache_ram_mb;
} LlamaMgrConfig;

/*
 * LlamaServerConfig — alias for LlamaMgrConfig.
 */
typedef LlamaMgrConfig LlamaServerConfig;

/*==============================================================================
 * Status Callback (optional)
 *
 * If set via LlamaServerManager_SetStatusCallback, the manager will invoke
 * this function whenever the health status changes.
 *
 * Thread safety: the callback is invoked from the manager's monitor thread
 * only; it will not be called concurrently with other manager operations.
 *============================================================================*/
typedef void (*LlamaMgrStatusCallback)(LMG_BOOL healthy, const char* message);

/*==============================================================================
 * Logger (optional)
 *
 * By default, the manager uses fprintf to stderr.
 * Set a custom logger to redirect logs to your own facility.
 *============================================================================*/
typedef void (*LlamaMgrLogger)(LlamaMgrLogLevel level, const char* msg);

/*==============================================================================
 * Opaque Handle
 *============================================================================*/
typedef struct LlamaServerManager LlamaServerManager;

/*==============================================================================
 * Lifecycle
 *============================================================================*/

/**
 * Create a new LlamaServerManager instance.
 * @return Manager handle, or NULL on allocation failure.
 */
LlamaServerManager* LlamaServerManager_Create(void);

/**
 * Destroy a manager. Stops llama-server if running, frees all resources.
 */
void LlamaServerManager_Destroy(LlamaServerManager* mgr);

/**
 * Start llama-server subprocess with the given config.
 * Blocks until the server is ready (/health returns 200) or timeout.
 *
 * On success (return 0):
 *   - llama-server is running at http://host:port
 *   - Crash-restart monitor thread is running
 * On failure (return -1):
 *   - llama-server was not started (check stderr /tmp/llama-spawn-stderr.txt)
 *   - Caller should destroy the manager and retry with fresh instance
 *
 * @return 0 on success, -1 on error/timeout
 */
LMGS32 LlamaServerManager_Start(LlamaServerManager* mgr, const LlamaMgrConfig* cfg);

/**
 * Stop llama-server subprocess. Blocks until process exits.
 * Safe to call multiple times (idempotent after first call).
 */
void LlamaServerManager_Stop(LlamaServerManager* mgr);

/*==============================================================================
 * Status & Configuration
 *============================================================================*/

/** Check if llama-server is currently running and healthy. */
LMG_BOOL LlamaServerManager_IsRunning(LlamaServerManager* mgr);

/** Get the HTTP endpoint URL, e.g. "http://127.0.0.1:9090". */
const char* LlamaServerManager_GetEndpoint(LlamaServerManager* mgr);

/** Probe /health endpoint over HTTP. Returns TRUE if llama-server responds 200. */
LMG_BOOL LlamaServerManager_CheckHealth(LlamaServerManager* mgr);

/** Get runtime statistics. NULL pointers are ignored (safe to pass). */
void LlamaServerManager_GetStats(LlamaServerManager* mgr,
                                LMGS64* out_uptime_ms,
                                LMGS32* out_restart_count);

/**
 * Whether crash recovery gave up (consecutive crashes hit max_restart_attempts).
 *
 * The monitor thread sets this before terminating the process with SIGTERM.
 * The signal handler only sets a stop flag, so main() would otherwise exit 0
 * and systemd (Restart=on-failure) would not restart the service. Callers must
 * return a non-zero exit code when this is TRUE.
 */
LMG_BOOL LlamaServerManager_RestartExhausted(LlamaServerManager* mgr);

/**
 * Override the llama-server binary path before Start().
 * Empty path = auto-detect from well-known locations.
 * Must be called before Start() (has no effect otherwise).
 */
void LlamaServerManager_SetBinaryPath(LlamaServerManager* mgr, const char* path);

/**
 * Set an optional status change callback.
 * The callback is invoked from the monitor thread on health transitions.
 * NULL = no callback (default).
 */
void LlamaServerManager_SetStatusCallback(LlamaServerManager* mgr,
                                        LlamaMgrStatusCallback cb);

/**
 * Set a custom logger. NULL = use default (fprintf to stderr).
 */
void LlamaServerManager_SetLogger(LlamaServerManager* mgr, LlamaMgrLogger logger);

/*==============================================================================
 * Metrics
 *
 * Fetch compact summary from llama-server /metrics (Prometheus format).
 * Returns 0 on success, -1 on connection error or if server is not running.
 * On failure, all output fields are zeroed.
 *============================================================================*/

/**
 * Fetch llama-server /metrics and parse a fixed subset of metric names.
 * Matches names by prefix (e.g. "llama_prompt_tokens_total") to tolerate
 * minor label changes across llama.cpp versions.
 *
 * @return 0 on success, -1 on error
 */
LMGS32 LlamaServerManager_FetchMetrics(LlamaServerManager* mgr,
                                    LlamaMgrMetrics* out);

#ifdef __cplusplus
}
#endif

#endif /* LLAMA_MGR_H */
