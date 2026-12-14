/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT / Rivision. All rights reserved.
 * BSD-style license.
 *
 * @File      :    config.cpp
 * @Brief     :    hub_ai 配置加载与解析实现
 *
 *                  支持两种配置来源:
 *                    1. YAML 文件（默认 config/hub_ai.yaml）— 模型路径、NPU 核、采样参数、TCM 策略等
 *                    2. CLI 参数覆盖（--config, --port, --model-path, --threads 等）
 *
 *                  配置优先级: CLI > YAML > 内置默认值
 *                  辅助函数: YAML 行解析、引号剥离、section 前缀匹配（model./tcm.）
 *                  C-compatible API（extern "C"），与 include/config.h 配合
 *------------------------------------------------------------------------------
 */

#include "config.h"
#include "log.h"

#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <cctype>
#include <getopt.h>
#include <string>

/* --- HubAIConfig_InitDefaults ----------------------------------------- */

extern "C" void HubAIConfig_InitDefaults(HubAIConfig* cfg) {
    if (!cfg) return;
    std::memset(cfg, 0, sizeof(*cfg));

    /*
     * http_port semantics:
     *   It means "the port llama-server listens on".
     *   hub_ai no longer exposes an HTTP server; hub_app connects to this port directly.
     */
    cfg->http_port = 9090;
    cfg->log_level = LOG_LEVEL_INFO;
    cfg->model.enable = true;
    cfg->model.threads = 8;
    cfg->model.context_length = 8192;
    cfg->model.parallel = 1;
    cfg->model.batch_size = 512;
    cfg->model.temperature = 0.7f;
    cfg->model.max_tokens = 512;
    cfg->model.top_p = 0.9f;
    std::snprintf(cfg->model.text_core_affinity, sizeof(cfg->model.text_core_affinity),
                  "8,9,10,11,12,13,14,15");

    cfg->startup_timeout_ms = 60000;
    cfg->health_check_ms = 5000;
    cfg->max_restart_attempts = 3;

    /* TCM defaults: auto-detect-and-clear enabled, conservative window.
     * These match libllama_mgr's default TCM policy (auto_clear=true). */
    cfg->tcm.auto_clear = true;
    cfg->tcm.detect_window_sec = 30;
    cfg->tcm.clear_timeout_ms = 5000;
    cfg->tcm.smi_path[0] = '\0';
}

/* --- helpers --------------------------------------------------------- */

static inline const char* field_or_unset(const char* s) {
    return (s && *s) ? s : "(unset)";
}

/* Strip leading whitespace. */
static const char* ltrim(const char* s) {
    while (s && (*s == ' ' || *s == '\t')) ++s;
    return s;
}

/* Strip a single matching pair of surrounding double or single quotes.
 * Mirrors worker_ai_vlm/config.cpp:strip_quotes(). */
static char* strip_quotes(char* s) {
    if (!s) return s;
    size_t n = std::strlen(s);
    if (n >= 2 && (s[0] == '"' || s[0] == '\'') && s[n-1] == s[0]) {
        s[n-1] = '\0';
        return s + 1;
    }
    return s;
}

/* Parse a single YAML line into a (key, value) pair. */
static int parse_yaml_line(HubAIConfig* cfg, const char* line) {
    if (!cfg || !line) return 0;
    const char* p = ltrim(line);
    if (!*p || *p == '#') return 0;

    char key[128] = {0};
    char value[1024] = {0};
    if (std::sscanf(p, "%127[^: \t]: %1023[^\n]", key, value) != 2) {
        /* Section header ("model:") with no value — skip */
        return 0;
    }

    /* Strip inline comments from value: "# foo" at end-of-line */
    char* hash = std::strchr(value, '#');
    if (hash && (hash == value || *(hash - 1) == ' ')) {
        *hash = '\0';
        size_t n = std::strlen(value);
        while (n > 0 && (value[n-1] == ' ' || value[n-1] == '\t')) {
            value[--n] = '\0';
        }
    }

    /* Strip surrounding quotes */
    char* unquoted = strip_quotes(value);
    if (unquoted != value) {
        std::memmove(value, unquoted, std::strlen(unquoted) + 1);
    }

    /* Match key (with optional "model." / "tcm." prefix stripped). */
    const char* k = key;
    if (std::strncmp(k, "model.", 6) == 0) k += 6;
    if (std::strncmp(k, "tcm.",   4) == 0) k += 4;

    /* --- http_port / llama_server_port --- */
    if (std::strcmp(k, "http_port") == 0 ||
        std::strcmp(k, "llama_server_port") == 0 ||
        std::strcmp(key, "http_port") == 0) {
        cfg->http_port = std::atoi(value);
    }
    /* --- unix_sock_path (legacy, informational) --- */
    else if (std::strcmp(k, "unix_sock_path") == 0 || std::strcmp(key, "unix_sock_path") == 0) {
        std::snprintf(cfg->unix_sock_path, sizeof(cfg->unix_sock_path), "%s", value);
    }
    /* --- model.* fields --- */
    else if (std::strcmp(k, "model_path") == 0 || std::strcmp(key, "model_path") == 0) {
        std::snprintf(cfg->model.path, sizeof(cfg->model.path), "%s", value);
    } else if (std::strcmp(k, "threads") == 0 || std::strcmp(key, "model_threads") == 0) {
        cfg->model.threads = std::atoi(value);
    } else if (std::strcmp(k, "context_length") == 0 || std::strcmp(key, "model_context_length") == 0) {
        cfg->model.context_length = std::atoi(value);
    } else if (std::strcmp(k, "parallel") == 0 || std::strcmp(key, "model_parallel") == 0) {
        cfg->model.parallel = std::atoi(value);
    } else if (std::strcmp(k, "batch_size") == 0 || std::strcmp(key, "model_batch_size") == 0) {
        cfg->model.batch_size = std::atoi(value);
    } else if (std::strcmp(k, "temperature") == 0 || std::strcmp(key, "model_temperature") == 0) {
        cfg->model.temperature = static_cast<float>(std::atof(value));
    } else if (std::strcmp(k, "max_tokens") == 0 || std::strcmp(key, "model_max_tokens") == 0) {
        cfg->model.max_tokens = std::atoi(value);
    } else if (std::strcmp(k, "top_p") == 0 || std::strcmp(key, "model_top_p") == 0) {
        cfg->model.top_p = static_cast<float>(std::atof(value));
    } else if (std::strcmp(k, "npu_cores") == 0 ||
               std::strcmp(k, "text_core_affinity") == 0 ||
               std::strcmp(key, "npu_cores") == 0) {
        std::snprintf(cfg->model.text_core_affinity, sizeof(cfg->model.text_core_affinity), "%s", value);
    } else if (std::strcmp(k, "enable") == 0) {
        cfg->model.enable = (std::strcmp(value, "true") == 0 ||
                             std::strcmp(value, "1") == 0);
    }
    /* --- lifecycle / startup fields --- */
    else if (std::strcmp(key, "startup_timeout_ms") == 0) {
        cfg->startup_timeout_ms = std::atoi(value);
    } else if (std::strcmp(key, "health_check_ms") == 0) {
        cfg->health_check_ms = std::atoi(value);
    } else if (std::strcmp(key, "max_restart_attempts") == 0) {
        cfg->max_restart_attempts = std::atoi(value);
    } else if (std::strcmp(key, "timeout_ms") == 0 || std::strcmp(key, "request_timeout_ms") == 0) {
        cfg->timeout_ms = std::atoi(value);
    } else if (std::strcmp(key, "ld_library_path") == 0) {
        std::snprintf(cfg->ld_library_path, sizeof(cfg->ld_library_path), "%s", value);
    } else if (std::strcmp(key, "binary_path") == 0 || std::strcmp(key, "llama_server_binary") == 0) {
        std::snprintf(cfg->binary_path, sizeof(cfg->binary_path), "%s", value);
    }
    /* --- log_level --- */
    else if (std::strcmp(key, "log_level") == 0) {
        if (std::strcmp(value, "debug") == 0) cfg->log_level = LOG_LEVEL_DEBUG;
        else if (std::strcmp(value, "info") == 0) cfg->log_level = LOG_LEVEL_INFO;
        else if (std::strcmp(value, "warn") == 0) cfg->log_level = LOG_LEVEL_WARN;
        else if (std::strcmp(value, "error") == 0) cfg->log_level = LOG_LEVEL_ERROR;
    }
    /* --- tcm.* fields --- */
    else if (std::strcmp(k, "auto_clear") == 0 ||
             std::strcmp(k, "tcm_auto_clear") == 0) {
        cfg->tcm.auto_clear = (std::strcmp(value, "true") == 0 ||
                                std::strcmp(value, "1") == 0 ||
                                std::strcmp(value, "yes") == 0);
    } else if (std::strcmp(k, "detect_window_sec") == 0 ||
               std::strcmp(k, "tcm_detect_window_sec") == 0) {
        cfg->tcm.detect_window_sec = std::atoi(value);
    } else if (std::strcmp(k, "clear_timeout_ms") == 0 ||
               std::strcmp(k, "tcm_clear_timeout_ms") == 0) {
        cfg->tcm.clear_timeout_ms = std::atoi(value);
    } else if (std::strcmp(k, "smi_path") == 0 || std::strcmp(k, "tcm_smi_path") == 0) {
        std::snprintf(cfg->tcm.smi_path, sizeof(cfg->tcm.smi_path), "%s", value);
    }
    /* --- unknown key --- */
    else {
        LOG_DEBUG("yaml: ignoring unknown key: %s", key);
    }

    return 1;
}

/* --- public API ------------------------------------------------------ */

extern "C" int HubAIConfig_LoadYaml(HubAIConfig* cfg, const char* yaml_path) {
    if (!cfg || !yaml_path) return -1;

    FILE* f = std::fopen(yaml_path, "r");
    if (!f) {
        LOG_WARN("Config file not found: %s", yaml_path);
        return -1;
    }

    char line[2048];
    int n_parsed = 0;
    while (std::fgets(line, sizeof(line), f)) {
        /* Strip trailing newline for sscanf cleanliness. */
        size_t n = std::strlen(line);
        if (n > 0 && line[n-1] == '\n') line[n-1] = '\0';
        n_parsed += parse_yaml_line(cfg, line);
    }
    std::fclose(f);
    LOG_INFO("Loaded %d YAML entries from %s", n_parsed, yaml_path);
    return 0;
}

extern "C" int HubAIConfig_ParseArgs(HubAIConfig* cfg, int argc, char* argv[]) {
    if (!cfg || !argv) return 1;

    static const char* g_config_path = "config/hub_ai.yaml";
    bool explicit_config = false;

    static struct option long_options[] = {
        {"help",        no_argument,       0, 'h'},
        {"config",      required_argument, 0, 'c'},
        {"port",        required_argument, 0, 'p'},
        {"model-path",  required_argument, 0, 'm'},
        {"threads",     required_argument, 0, 't'},
        {"log-level",   required_argument, 0, 'l'},
        {"cores",       required_argument, 0, 'e'},
        {"binary",      required_argument, 0, 'b'},
        {"unix-sock",   required_argument, 0, 'u'},
        {0, 0, 0, 0}
    };

    int opt;
    int option_index = 0;
    while ((opt = getopt_long(argc, argv, "hc:p:m:t:l:", long_options, &option_index)) != -1) {
        switch (opt) {
            case 'h':
                return 1;  /* signal to print usage */
            case 'c':
                g_config_path = optarg;
                explicit_config = true;
                HubAIConfig_LoadYaml(cfg, g_config_path);
                break;
            case 'p':
                cfg->http_port = std::atoi(optarg);
                break;
            case 'm':
                std::snprintf(cfg->model.path, sizeof(cfg->model.path), "%s", optarg);
                break;
            case 't':
                cfg->model.threads = std::atoi(optarg);
                break;
            case 'l':
                if (std::strcmp(optarg, "debug") == 0) cfg->log_level = LOG_LEVEL_DEBUG;
                else if (std::strcmp(optarg, "info") == 0) cfg->log_level = LOG_LEVEL_INFO;
                else if (std::strcmp(optarg, "warn") == 0) cfg->log_level = LOG_LEVEL_WARN;
                else if (std::strcmp(optarg, "error") == 0) cfg->log_level = LOG_LEVEL_ERROR;
                break;
            case 'e':
                std::snprintf(cfg->model.text_core_affinity, sizeof(cfg->model.text_core_affinity), "%s", optarg);
                break;
            case 'b':
                std::snprintf(cfg->binary_path, sizeof(cfg->binary_path), "%s", optarg);
                break;
            case 'u':
                std::snprintf(cfg->unix_sock_path, sizeof(cfg->unix_sock_path), "%s", optarg);
                break;
            default:
                return 1;
        }
    }

    /* If --config was NOT passed, load the default YAML */
    if (!explicit_config) {
        HubAIConfig_LoadYaml(cfg, g_config_path);
    }

    return 0;
}

extern "C" int HubAIConfig_Validate(const HubAIConfig* cfg) {
    if (!cfg) return -1;
    if (!cfg->model.path[0]) {
        LOG_ERROR("model_path is required");
        return -1;
    }
    return 0;
}

extern "C" void HubAIConfig_Print(const HubAIConfig* cfg) {
    if (!cfg) return;
    std::fprintf(stderr, "=== HubAI Config (SPAWN-ONLY supervisor) ===\n");
    std::fprintf(stderr, "  llama_port:    %d  (where llama-server listens)\n", cfg->http_port);
    if (cfg->unix_sock_path[0]) {
        std::fprintf(stderr, "  unix_sock:     %s (legacy, ignored)\n", cfg->unix_sock_path);
    }
    std::fprintf(stderr, "  model_path:    %s\n", cfg->model.path);
    std::fprintf(stderr, "  model_threads: %d\n", cfg->model.threads);
    std::fprintf(stderr, "  context_len:   %d\n", cfg->model.context_length);
    std::fprintf(stderr, "  npu_cores:     %s\n", cfg->model.text_core_affinity);
    std::fprintf(stderr, "  temperature:    %.2f\n", cfg->model.temperature);
    std::fprintf(stderr, "  max_tokens:    %d\n", cfg->model.max_tokens);
    std::fprintf(stderr, "  startup_to_ms: %d\n", cfg->startup_timeout_ms);
    std::fprintf(stderr, "  health_chk_ms: %d\n", cfg->health_check_ms);
    std::fprintf(stderr, "  tcm.auto_clear: %s\n", cfg->tcm.auto_clear ? "true" : "false");
    std::fprintf(stderr, "  tcm.detect_window_sec: %d\n", cfg->tcm.detect_window_sec);
    std::fprintf(stderr, "  tcm.clear_timeout_ms: %d\n", cfg->tcm.clear_timeout_ms);
    std::fprintf(stderr, "  tcm.smi_path: %s\n",
                 cfg->tcm.smi_path[0] ? cfg->tcm.smi_path : "(auto-detect)");
    std::fprintf(stderr, "=========================================\n");
}

extern "C" void HubAIConfig_Destroy(HubAIConfig* cfg) {
    (void)cfg;
    /* Nothing dynamic to free */
}
