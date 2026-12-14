/*
 * hub_ai — llama-server supervisor for text-only inference (C++ version)
 *
 * Architecture:
 *   ┌──────────────────────────────────────────────────────────────────┐
 *   │  hub_ai (systemd: rivision-hub-ai.service)                    │
 *   │                                                             │
 *   │  llama-server (Text GGUF)                                    │
 *   │    └─ :9090 (internal HTTP)                                 │
 *   │                                                             │
 *   │  hub_app connects directly (no proxy in hub_ai)              │
 *   └──────────────────────────────────────────────────────────────────┘
 *
 * Design aligned with worker_ai_vlm:
 *   - Uses llama_mgr.cpp (compiled, not .so)
 *   - TCM auto-clear ENABLED for hub_ai
 *   - CoreAllocator reserves cores 12-15 for text GGUF
 *
 * Build:
 *   mkdir -p build && cd build && cmake .. && make
 */

#include <iostream>
#include <string>
#include <cstring>
#include <csignal>
#include <cstdlib>
#include <cstdio>
#include <cstdint>
#include <getopt.h>
#include <signal.h>
#include <unistd.h>
#include <time.h>
#include <atomic>
#include <thread>
#include <mutex>
#include <sys/socket.h>
#include <netinet/in.h>
#include <arpa/inet.h>
#include <netdb.h>
#include <fcntl.h>
#include <errno.h>

#include "llama_mgr.h"
#include "log.h"
#include "config.h"
#include "core_allocator.h"

#ifdef __cplusplus
extern "C" {
#endif

/*==============================================================================
 * Configuration
 *
 * HubAIConfig struct + InitDefaults/Print/LoadYaml/ParseArgs/Validate live in
 * include/config.h and src/config.cpp (so YAML loading and CLI parsing are
 * testable independently from main.cpp).
 *
 * Precedence: CLI > YAML (config/hub_ai.yaml) > built-in defaults.
 *============================================================================*/

/*==============================================================================
 * Usage
 *============================================================================*/

static void print_usage(const char* prog) {
    std::cout << "Usage: " << prog << " [options]\n";
    std::cout << "Options:\n";
    std::cout << "  -h, --help              Show this help\n";
    std::cout << "  -c, --config PATH       YAML config (default: config/hub_ai.yaml)\n";
    std::cout << "  -m, --model-path PATH   GGUF model path\n";
    std::cout << "  -p, --port PORT         llama-server HTTP port (default: 9090)\n";
    std::cout << "  -t, --threads N         Thread count (default: 4)\n";
    std::cout << "  -l, --log-level LEVEL   debug|info|warn|error\n";
    std::cout << "  --cores IDS             NPU core IDs, e.g. 12,13,14,15\n";
    std::cout << "  --binary PATH           llama-server binary override\n";
    std::cout << "========================\n";
}

#ifdef __cplusplus
}
#endif

/*==============================================================================
 * Global State
 *============================================================================*/

static volatile std::sig_atomic_t g_stop_requested = 0;

static void signal_handler(int sig) {
    (void)sig;
    g_stop_requested = 1;
}

struct GlobalState {
    LlamaServerManager* mgr;
    HubAIConfig cfg;
};
static GlobalState g_state;

/*==============================================================================
 * Main
 *============================================================================*/

int main(int argc, char* argv[]) {
    HubAIConfig cfg;
    HubAIConfig_InitDefaults(&cfg);

    /* Parse CLI + YAML (CLI > YAML > defaults).
     * HubAIConfig_ParseArgs returns 1 when --help was passed or on parse error. */
    int parse_rc = HubAIConfig_ParseArgs(&cfg, argc, argv);
    if (parse_rc == 1) {
        for (int i = 1; i < argc; ++i) {
            if (std::strcmp(argv[i], "-h") == 0 ||
                std::strcmp(argv[i], "--help") == 0) {
                print_usage(argv[0]);
                return 0;
            }
        }
        print_usage(argv[0]);
        return 1;
    }

    /* Validate required fields */
    if (HubAIConfig_Validate(&cfg) != 0) {
        return 1;
    }

    fprintf(stderr, "[HUB-AI] starting...\n");
    HubAIConfig_Print(&cfg);

    /* Initialize logging */
    Log_Init(LOG_LEVEL_INFO);
    if (cfg.log_level == 0) Log_SetLevel(LOG_LEVEL_DEBUG);
    else if (cfg.log_level == 1) Log_SetLevel(LOG_LEVEL_INFO);
    else if (cfg.log_level == 2) Log_SetLevel(LOG_LEVEL_WARN);
    else if (cfg.log_level == 3) Log_SetLevel(LOG_LEVEL_ERROR);

    std::signal(SIGINT, signal_handler);
    std::signal(SIGTERM, signal_handler);

    /* Initialize global state */
    memset(&g_state, 0, sizeof(g_state));
    g_state.cfg = cfg;

    /* Initialize NPU core allocator — reserves cores 12-15 for text GGUF */
    if (CoreAllocator_Init(CORE_ALLOC_STATIC) != 0) {
        LOG_ERROR("Failed to initialize CoreAllocator");
        return 1;
    }

    /* Build LlamaServerConfig */
    LlamaServerConfig mgr_cfg;
    memset(&mgr_cfg, 0, sizeof(mgr_cfg));
    snprintf(mgr_cfg.model_path, sizeof(mgr_cfg.model_path), "%s", cfg.model.path);
    snprintf(mgr_cfg.host, sizeof(mgr_cfg.host), "127.0.0.1");
    mgr_cfg.port = cfg.http_port;
    mgr_cfg.context_length = cfg.model.context_length;
    mgr_cfg.threads = cfg.model.threads;
    mgr_cfg.parallel = cfg.model.parallel;
    mgr_cfg.batch_size = cfg.model.batch_size;
    mgr_cfg.temperature = cfg.model.temperature;
    mgr_cfg.top_p = cfg.model.top_p;
    mgr_cfg.max_tokens = cfg.model.max_tokens;
    snprintf(mgr_cfg.text_core_affinity, sizeof(mgr_cfg.text_core_affinity),
            "%s", cfg.model.text_core_affinity);
    mgr_cfg.startup_timeout_ms = cfg.startup_timeout_ms;
    mgr_cfg.health_check_ms = cfg.health_check_ms;
    mgr_cfg.max_restart_attempts = cfg.max_restart_attempts;
    mgr_cfg.timeout_ms = cfg.timeout_ms;
    mgr_cfg.cache_ram_mb = 0;  /* use manager default */
    snprintf(mgr_cfg.ld_library_path, sizeof(mgr_cfg.ld_library_path),
            "%s", cfg.ld_library_path);
    if (cfg.binary_path[0]) {
        snprintf(mgr_cfg.binary_path, sizeof(mgr_cfg.binary_path), "%s", cfg.binary_path);
    }
    if (cfg.binary_path[0]) {
        LlamaServerManager_SetBinaryPath(g_state.mgr, cfg.binary_path);
    }

    /* TCM policy (ENABLED for hub_ai) */
    mgr_cfg.tcm.auto_clear = cfg.tcm.auto_clear ? TRUE : FALSE;
    mgr_cfg.tcm.detect_window_sec = cfg.tcm.detect_window_sec;
    mgr_cfg.tcm.clear_timeout_ms = cfg.tcm.clear_timeout_ms;
    snprintf(mgr_cfg.tcm.smi_path, sizeof(mgr_cfg.tcm.smi_path), "%s", cfg.tcm.smi_path);

    /* Create and start LlamaServerManager */
    g_state.mgr = LlamaServerManager_Create();
    if (!g_state.mgr) {
        LOG_ERROR("Failed to create LlamaServerManager");
        CoreAllocator_Cleanup();
        return 1;
    }

    // SetBinaryPath 必须在 Create 之后调用
    if (cfg.binary_path[0]) {
        LlamaServerManager_SetBinaryPath(g_state.mgr, cfg.binary_path);
    }

    if (LlamaServerManager_Start(g_state.mgr, &mgr_cfg) != 0) {
        LOG_ERROR("Failed to start llama-server");
        LlamaServerManager_Destroy(g_state.mgr);
        CoreAllocator_Cleanup();
        return 1;
    }

    const char* llama_endpoint = LlamaServerManager_GetEndpoint(g_state.mgr);
    LOG_INFO("[HUB-AI] llama-server ready at %s", llama_endpoint);
    LOG_INFO("[HUB-AI] hub_app connects here directly (no proxy in hub_ai)");
    LOG_INFO("[HUB-AI] Press Ctrl+C to stop");

    /* Main loop: periodic stats */
    uint64_t last_stats = 0;
    const uint64_t STATS_INTERVAL_SEC = 30;

    while (!g_stop_requested) {
        sleep(1);

        uint64_t now = (uint64_t)time(nullptr);
        if (now - last_stats >= STATS_INTERVAL_SEC) {
            LMGS64 uptime_ms = 0;
            LMGS32 restart_count = 0;
            LMG_BOOL healthy = LlamaServerManager_CheckHealth(g_state.mgr);
            if (healthy) {
                LlamaServerManager_GetStats(g_state.mgr, &uptime_ms, &restart_count);
            }
            LOG_INFO("[HUB-AI] llama-server healthy=%s uptime=%lds restarts=%d",
                    healthy ? "yes" : "no",
                    (long)(uptime_ms / 1000),
                    restart_count);
            last_stats = now;
        }
    }

    /* Cleanup */
    LOG_INFO("[HUB-AI] Shutting down...");
    /* ★ 先读重试耗尽标志: Destroy 之后 mgr 已释放.
     * 重试耗尽时必须返回非零, 否则 Restart=on-failure 的 systemd 不会重启服务,
     * 推理会永久不可用 (信号处理器只置停止标志, main 正常返回 0). */
    LMG_BOOL restart_exhausted = LlamaServerManager_RestartExhausted(g_state.mgr);
    LlamaServerManager_Stop(g_state.mgr);
    LlamaServerManager_Destroy(g_state.mgr);
    CoreAllocator_Cleanup();
    Log_Cleanup();

    if (restart_exhausted) {
        LOG_ERROR("[HUB-AI] crash recovery exhausted; exiting with failure "
                "so the service manager restarts it");
        return 1;
    }
    return 0;
}
