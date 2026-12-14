/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT / Rivision. All rights reserved.
 * BSD-style license.
 *
 * @File      :    config.h
 * @Brief     :    hub_ai 配置结构体声明
 *
 *                  - HubAIConfig:       主配置（HTTP 端口、日志级别、生命周期超时）
 *                  - HubAIModelConfig:  GGUF 模型参数（路径、线程数、上下文长度、采样温度等）
 *                  - HubAITcmConfig:    SpacemiT K 系列 IME 同步内存（TCM）策略
 *
 *                  来源优先级: CLI > YAML (hub_ai.yaml) > 内置默认值
 *                  C-compatible API (extern "C")，与 llama_mgr.h 配合使用
 *------------------------------------------------------------------------------
 */

#ifndef HUB_AI_CONFIG_H
#define HUB_AI_CONFIG_H

#include <stdbool.h>

#ifdef __cplusplus
extern "C" {
#endif

/* ============================================================================
 * Model configuration
 * ============================================================================*/
typedef struct HubAIModelConfig {
    bool enable;
    char path[512];           /* GGUF model path */
    int  threads;
    int  context_length;
    int  parallel;
    int  batch_size;
    float temperature;
    int  max_tokens;
    float top_p;
    char text_core_affinity[128];  /* e.g. "8,9,10,11,12,13,14,15" for hub_ai */
} HubAIModelConfig;

/* ============================================================================
 * TCM (Tightly-Coupled Memory) policy
 *
 * Maps to LlamaMgrTcmPolicy in llama_mgr.h.
 * SpacemiT K-series IME sync memory feature.
 * ============================================================================*/
typedef struct HubAITcmConfig {
    bool auto_clear;           /* run `spacemit-tcm-smi -c` when blocked */
    int  detect_window_sec;     /* wait this long before triggering */
    int  clear_timeout_ms;      /* smi subprocess timeout */
    char smi_path[256];         /* empty = auto-detect */
} HubAITcmConfig;

/* ============================================================================
 * Main configuration
 * ============================================================================*/
typedef struct HubAIConfig {
    /* Server */
    int  http_port;                     /* llama-server HTTP port (default 9090) */
    char unix_sock_path[256];           /* Unix Domain Socket path (legacy, ignored) */

    /* Logging */
    int  log_level;                    /* 0=debug, 1=info, 2=warn, 3=error */
    bool verbose;

    /* LLM model */
    HubAIModelConfig model;

    /* TCM (SpacemiT K-series IME sync memory) */
    HubAITcmConfig tcm;

    /* Startup */
    int  startup_timeout_ms;
    int  health_check_ms;
    int  max_restart_attempts;
    int  timeout_ms;                    /* per-request timeout (ms) */
    int  request_timeout_ms;            /* alias */
    char ld_library_path[1024];
    char binary_path[512];
} HubAIConfig;

/* ============================================================================
 * API (C-compatible for FFI)
 * ============================================================================*/

/* Set defaults */
extern "C" void HubAIConfig_InitDefaults(HubAIConfig* cfg);

/* Parse command-line arguments (argc/argv) into cfg */
extern "C" int HubAIConfig_ParseArgs(HubAIConfig* cfg, int argc, char* argv[]);

/* Load from YAML config file */
extern "C" int HubAIConfig_LoadYaml(HubAIConfig* cfg, const char* yaml_path);

/* Validate configuration */
extern "C" int HubAIConfig_Validate(const HubAIConfig* cfg);

/* Print configuration to stdout */
extern "C" void HubAIConfig_Print(const HubAIConfig* cfg);

/* Free resources (if any) */
extern "C" void HubAIConfig_Destroy(HubAIConfig* cfg);

#ifdef __cplusplus
}
#endif

#endif  /* HUB_AI_CONFIG_H */
