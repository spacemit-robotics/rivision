/*
 * llama_mgr.cpp
 *
 * llama-server subprocess manager for worker_ai_vlm (C++ version)
 *
 * Features:
 *   - fork/exec llama-server subprocess
 *   - Health monitoring + crash-restart
 *   - Prometheus /metrics fetch
 *   - TCM auto-clear DISABLED (LLAMA_MGR_ENABLE_TCM=0)
 *
 * Architecture (C++):
 *   - std::thread for monitor thread (RAII)
 *   - std::mutex + std::condition_variable for state
 *   - std::atomic for crash flag (async-signal-safe alternative)
 *   - pipeFd for SIGCHLD notification (no waitpid in signal handler)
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

#ifndef LLAMA_MGR_ENABLE_TCM
#define LLAMA_MGR_ENABLE_TCM 1   /* DISABLED for worker_ai_vlm */
#endif
#ifndef LLAMA_MGR_ENABLE_METRICS
#define LLAMA_MGR_ENABLE_METRICS 1
#endif

#include "llama_mgr.h"

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstdlib>
#include <cstring>
#include <csignal>
#include <cstdio>
#include <cstdarg>
#include <functional>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include <curl/curl.h>
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <sys/select.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>

/* Get environ for child process (glibc extension) */
extern char** environ;

/*==============================================================================
 * Compile-time Flags
 *============================================================================*/

#define CRASH_WINDOW_SEC              300
#define DEFAULT_MAX_RESTART_ATTEMPTS    3
#define DEFAULT_HEALTH_CHECK_MS         5000
#define DEFAULT_STARTUP_TIMEOUT_MS      60000

/*==============================================================================
 * Binary Search Paths
 *============================================================================*/

static const char* DETECTED_BINARY_PATHS[] = {
    "/opt/rivision/rivision-worker/bin/llama-server",
    "/opt/rivision/rivision-worker/llama-server",
    "/opt/rivision/rivision-hub/bin/llama-server",
    "/opt/rivision/rivision-hub/llama-server",
    "third_party/spacemit-llama.cpp/bin/llama-server",
    "third_party/llama.cpp/riscv64/bin/llama-server",
    "/opt/rivision/llama.cpp/riscv64/bin/llama-server",
    "/opt/rivision/rivision_worker/bin/llama-server",
    "/usr/local/bin/llama-server",
    "llama-server",
    nullptr
};

/*==============================================================================
 * Logging
 *============================================================================*/

static LlamaMgrLogger g_logger = nullptr;

static void default_log(LlamaMgrLogLevel level, const char* msg) {
    const char* prefix;
    switch (level) {
        case LLAMA_MGR_LOG_DEBUG: prefix = "DEBUG"; break;
        case LLAMA_MGR_LOG_INFO:  prefix = "INFO";  break;
        case LLAMA_MGR_LOG_WARN:  prefix = "WARN";  break;
        case LLAMA_MGR_LOG_ERROR: prefix = "ERROR"; break;
        default: prefix = "LOG"; break;
    }
    fprintf(stderr, "[LLAMA-MGR] [%s] %s\n", prefix, msg);
}

static void do_log(LlamaMgrLogLevel level, const char* fmt, ...) {
    char buf[1024];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(buf, sizeof(buf), fmt, ap);
    va_end(ap);
    if (g_logger) {
        g_logger(level, buf);
    } else {
        default_log(level, buf);
    }
}

#define LOG_INFO(fmt, ...)  do_log(LLAMA_MGR_LOG_INFO, fmt, ##__VA_ARGS__)
#define LOG_ERROR(fmt, ...) do_log(LLAMA_MGR_LOG_ERROR, fmt, ##__VA_ARGS__)
#define LOG_WARN(fmt, ...)  do_log(LLAMA_MGR_LOG_WARN, fmt, ##__VA_ARGS__)

/*==============================================================================
 * Time Utilities
 *============================================================================*/

static LMGS64 getCurrentTimeMs() {
    using std::chrono::duration_cast;
    using std::chrono::milliseconds;
    using std::chrono::system_clock;
    return (LMGS64)duration_cast<milliseconds>(
        system_clock::now().time_since_epoch()).count();
}

/*==============================================================================
 * Helper: Find Binary
 *============================================================================*/

static const char* findBinary(const char* hint) {
    if (hint && hint[0] != '\0') {
        if (access(hint, X_OK) == 0) return hint;
    }
    for (int i = 0; DETECTED_BINARY_PATHS[i]; i++) {
        if (access(DETECTED_BINARY_PATHS[i], X_OK) == 0)
            return DETECTED_BINARY_PATHS[i];
    }
    return nullptr;
}

/*==============================================================================
 * Helper: HTTP Health Check
 *============================================================================*/

static bool checkHealthHttp(const char* endpoint) {
    CURL* curl = curl_easy_init();
    if (!curl) return false;

    char url[512];
    snprintf(url, sizeof(url), "%s/health", endpoint);

    curl_easy_setopt(curl, CURLOPT_URL, url);
    curl_easy_setopt(curl, CURLOPT_TIMEOUT, 2L);
    curl_easy_setopt(curl, CURLOPT_CONNECTTIMEOUT, 1L);
    curl_easy_setopt(curl, CURLOPT_NOBODY, 1L);

    CURLcode res = curl_easy_perform(curl);
    long http_code = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &http_code);
    curl_easy_cleanup(curl);

    return (res == CURLE_OK && http_code == 200);
}

// waitForHealthy 轮询健康检查, 直到就绪/超时.
//
// ★ cancel 非空时每次轮询都检查一次: 关停期间不应继续等待
//   (最长 startup_timeout_ms, 默认数分钟), 否则 Stop 无法及时回收线程.
static bool waitForHealthy(const char* endpoint, LMGS32 timeout_ms,
    const std::function<bool()>* cancel = nullptr) {
    LMGS32 waited = 0;
    while (waited < timeout_ms) {
        if (cancel && (*cancel)()) return false;
        if (checkHealthHttp(endpoint)) return true;
        std::this_thread::sleep_for(std::chrono::milliseconds(500));
        waited += 500;
    }
    return false;
}

/*==============================================================================
 * Helper: Metrics Parsing
 *============================================================================*/

#if LLAMA_MGR_ENABLE_METRICS

struct MetricsBuf {
    std::vector<char> data;
    size_t len = 0;

    void reset() { data.clear(); data.resize(4096); len = 0; }
};

static size_t metricsWriteCb(void* contents, size_t size, size_t nmemb, void* userp) {
    size_t add = size * nmemb;
    auto* mb = static_cast<MetricsBuf*>(userp);
    if (mb->len + add + 1 > mb->data.size()) {
        mb->data.resize(std::max(mb->data.size() * 2, mb->len + add + 1));
    }
    memcpy(mb->data.data() + mb->len, contents, add);
    mb->len += add;
    mb->data[mb->len] = '\0';
    return add;
}

static bool tryParseMetric(const char* line, const char* name, LMGS64* out) {
    size_t namelen = strlen(name);
    if (strncmp(line, name, namelen) != 0) return false;
    char c = line[namelen];
    if (c && c != ' ' && c != '\t' && c != '{') return false;
    const char* p = line + namelen;
    if (*p == '{') {
        const char* close = strchr(p, '}');
        if (!close) return false;
        p = close + 1;
    }
    while (*p == ' ' || *p == '\t') ++p;
    char* endp = nullptr;
    long long v = strtoll(p, &endp, 10);
    if (endp == p) return false;
    *out = (LMGS64)v;
    return true;
}

static bool tryParseFloat(const char* line, const char* name, LMG_F32* out) {
    size_t namelen = strlen(name);
    if (strncmp(line, name, namelen) != 0) return false;
    const char* p = line + namelen;
    if (*p == '{') {
        const char* close = strchr(p, '}');
        if (!close) return false;
        p = close + 1;
    }
    while (*p == ' ' || *p == '\t') ++p;
    char* endp = nullptr;
    double v = strtod(p, &endp);
    if (endp == p) return false;
    *out = (LMG_F32)v;
    return true;
}

#endif /* LLAMA_MGR_ENABLE_METRICS */

/*==============================================================================
 * Helper: Build Command Line
 *============================================================================*/

struct CmdLine {
    std::vector<const char*> argv;
    std::vector<std::string> storage;  // owns string copies

    void build(const LlamaMgrConfig* cfg, const char* binary) {
        argv.clear();
        storage.clear();

        argv.push_back(binary);

        if (cfg->model_path[0]) {
            argv.push_back("-m");
            storage.emplace_back(cfg->model_path);
            argv.push_back(storage.back().c_str());
        }

        if (cfg->smt_config_dir[0]) {
            argv.push_back("--media-backend");
            argv.push_back("smt");
            argv.push_back("--smt-config-dir");
            storage.emplace_back(cfg->smt_config_dir);
            argv.push_back(storage.back().c_str());
        }

        if (cfg->mmproj_path[0]) {
            argv.push_back("--mmproj");
            storage.emplace_back(cfg->mmproj_path);
            argv.push_back(storage.back().c_str());
        }

        argv.push_back("--host");
        argv.push_back(cfg->host[0] ? cfg->host : "127.0.0.1");

        argv.push_back("--port");
        storage.emplace_back(std::to_string(cfg->port > 0 ? cfg->port : 9090));
        argv.push_back(storage.back().c_str());

        argv.push_back("-c");
        storage.emplace_back(std::to_string(cfg->context_length > 0 ? cfg->context_length : 2048));
        argv.push_back(storage.back().c_str());

        argv.push_back("-t");
        storage.emplace_back(std::to_string(cfg->threads > 0 ? cfg->threads : 4));
        argv.push_back(storage.back().c_str());

        argv.push_back("-np");
        storage.emplace_back(std::to_string(cfg->parallel > 0 ? cfg->parallel : 1));
        argv.push_back(storage.back().c_str());

        argv.push_back("--cache-ram");
        storage.emplace_back(std::to_string(cfg->cache_ram_mb > 0 ? cfg->cache_ram_mb : 256));
        argv.push_back(storage.back().c_str());

        argv.push_back("--no-cache-idle-slots");
        argv.push_back("--no-warmup");
        argv.push_back("--log-disable");
        argv.push_back("--reasoning");
        argv.push_back("off");

        argv.push_back(nullptr);
    }
};

/*==============================================================================
 * Helper: Setup Child Process Environment
 *
 * Build LD_LIBRARY_PATH for the spawned llama-server child process:
 *   1. cfg->ld_library_path (CLI/yaml explicit override, highest priority)
 *   2. Inherited from worker_ai_vlm's environment (set by systemd, recommended)
 *   3. cwd-relative fallback for dev builds
 *
 * Recommended production setup (single config point in systemd):
 *   Environment=LD_LIBRARY_PATH=/opt/rivision/rivision-worker/lib
 *   in rivision-worker-ai-vlm.service
 *
 * Mirrors src/rivision_hub/hub_ai/src/llama_server_manager.c
 *============================================================================*/

static void setupChildEnv(const LlamaMgrConfig* cfg) {
    char cwd[1024];
    if (getcwd(cwd, sizeof(cwd)) == nullptr) cwd[0] = '\0';

    /* Build LD_LIBRARY_PATH: only use paths that exist.
     * When cfg->ld_library_path is empty, we default to "./lib" (relative).
     * Absolute paths like /opt/.../third_party/... are UNRELIABLE because
     * those directories may not exist at deploy time.
     * This matches the CLI and test_spawn behavior which both use "./lib". */
    char child_ld_path[4096];
    if (cfg->ld_library_path[0]) {
        snprintf(child_ld_path, sizeof(child_ld_path), "%s", cfg->ld_library_path);
    } else {
        /* Use ./lib (relative) — this is the ONLY reliable path.
         * The llama-server binary is in $PWD/bin/ and its .so deps
         * are in $PWD/lib/. Both CLI tests and test_spawn confirm ./lib works. */
        snprintf(child_ld_path, sizeof(child_ld_path), "./lib");
    }

    if (child_ld_path[0]) {
        setenv("LD_LIBRARY_PATH", child_ld_path, 1);
    }

    /* Unset ALL Spacemit env vars before setting known-good values.
     * The parent environment (bash/systemd) may contain stale or empty
     * Spacemit variables (e.g. SPACEMIT_PERFER_CORE_ARCH="") that cause
     * ggml-cpu.so's spine_env_info to call std::stoi("") and SIGABRT.
     * We must clean the slate and only set what we explicitly want.
     * Confirmed: SPACEMIT_PERFER_CORE_ARCH="" triggers stoi crash
     * (tested on node7, same libggml-cpu.so.0.16.0). */
    unsetenv("SPACEMIT_PERFER_CORE_ID");
    unsetenv("SPACEMIT_PERFER_CORE_ARCH");
    unsetenv("SPACEMIT_CORE_ARCH");
    unsetenv("SPACEMIT_MEM_BACKEND");
    unsetenv("SPACEMIT_DISABLE_TCM");

    /* SPACEMIT_PERFER_CORE_ID: actively set for worker_ai_vlm.
     *
     * Why we set it (whereas hub_ai unsetenvs it):
     *   - sample_vlm.npu (the upstream reference implementation) sets
     *     SPACEMIT_PERFER_CORE_ID="12,13,14,15" and WORKS on the same
     *     libggml-cpu.so.0.16.0 (md5 0af83845349c18cfbce29bf0003d0ca8).
     *   - hub_ai attempted to set "8,9,10,11,12,13,14,15" (8 cores) and
     *     observed SIGABRT. Their conclusion (llama_server_manager.c:419-430)
     *     was that stoi() in ggml-cpu.so is buggy on certain inputs.
     *   - WORKAROUND: worker_ai_vlm uses 4 cores (12,13,14,15) which
     *     avoids the "8,9,..." SIGABRT path observed in hub_ai. libggml-cpu.so
     *     reads the value, parses it token-by-token, and pins NPU kernels
     *     to those cores. CPU host threads continue to use cgroup mask
     *     (0-7). Hybrid scheduling is the design.
     *   - If unset, libggml-cpu.so falls back to cpu_mask=ff00 (cores 8-15)
     *     from /proc/cpuinfo — which still includes 8-11 that worker_ai
     *     uses for CLIP/ONNX. Setting 12,13,14,15 avoids that overlap.
     *
     * Field precedence: cfg->text_core_affinity > built-in default "12,13,14,15".
     * yaml's "npu_cores" field is mapped to text_core_affinity by config.cpp.
     *
     * Reference: sample_vlm.npu/config/1_stream.yaml doc:
     *     vlm:
     *       port: 9080
     *       cores: [12, 13, 14, 15]
     */
    const char* affinity = cfg->text_core_affinity[0]
                            ? cfg->text_core_affinity
                            : "12,13,14,15";
    setenv("SPACEMIT_PERFER_CORE_ID", affinity, 1);
    LOG_INFO("Set SPACEMIT_PERFER_CORE_ID=%s for llama-server child", affinity);

    /* DEBUG: dump the resolved LD_LIBRARY_PATH to /tmp BEFORE the stdio
     * redirect runs (so we can see it post-fork). Mirrors hub_ai's
     * /tmp/llama-spawn-debug.txt convention. */
    {
        int dbg_fd = open("/tmp/llama-spawn-debug.txt",
                        O_WRONLY | O_CREAT | O_TRUNC, 0644);
        if (dbg_fd >= 0) {
            char dbg[4096];
            int n = snprintf(dbg, sizeof(dbg),
                "[LLAMA-SPAWN] binary=%s cwd=%s LD_LIBRARY_PATH=%s "
                "SPACEMIT_PERFER_CORE_ID=%s\n",
                "<resolved-in-spawn>", cwd, child_ld_path, affinity);
            ssize_t wn = write(dbg_fd, dbg, (size_t)n);
            (void)wn;
            close(dbg_fd);
        }
    }

    /* DEBUG: dump ALL environment variables BEFORE redirecting. This lets us
     * see whether the parent (bash/systemd) leaked a stale SPACEMIT var
     * that we missed. Mirrors hub_ai's /tmp/llama-spawn-env.txt. */
    {
        int env_fd = open("/tmp/llama-spawn-env.txt",
                        O_WRONLY | O_CREAT | O_TRUNC, 0644);
        if (env_fd >= 0) {
            extern char** environ;
            char line[1024];
            for (char** e = environ; *e; e++) {
                int n = snprintf(line, sizeof(line), "%s\n", *e);
                ssize_t wn = write(env_fd, line, (size_t)n);
                (void)wn;
            }
            close(env_fd);
        }
    }
}

static void redirectStdio() {
    int devnull = open("/dev/null", O_WRONLY);
    if (devnull >= 0) {
        dup2(devnull, STDOUT_FILENO);
        close(devnull);
    }
    int err_fd = open("/tmp/llama-spawn-stderr.txt",
                    O_WRONLY | O_CREAT | O_TRUNC, 0644);
    if (err_fd >= 0) {
        dup2(err_fd, STDERR_FILENO);
        close(err_fd);
    }
}

/*==============================================================================
 * SIGCHLD Handling — pipe-based notification
 *
 * Instead of waitpid() in the signal handler (unsafe), we use a pipe.
 * SIGCHLD handler only writes one byte to the pipe.
 * Monitor thread polls the pipe read end with select().
 *============================================================================*/

static int g_sigchld_pipe[2] = {-1, -1};

static void sigchldHandler(int sig) {
    (void)sig;
    if (g_sigchld_pipe[1] >= 0) {
        char c = 1;
        (void)!write(g_sigchld_pipe[1], &c, 1);
    }
}

/*==============================================================================
 * LlamaServerManager Implementation (C++)
 *============================================================================*/

struct LlamaServerManager {
    LlamaMgrConfig  config;
    pid_t           server_pid = -1;
    bool            running = false;
    bool            should_stop = false;

    std::thread     monitor_thread;
    std::mutex      mu;
    std::condition_variable cv;

    // ★ restart_exhausted: 连续崩溃达到上限, 监控线程已放弃恢复.
    //   main 在清理完成后据此返回非零退出码, 让 systemd (Restart=on-failure)
    //   真正重启服务. 仅靠 SIGTERM 不行: 信号处理器只置停止标志,
    //   main 正常返回 0, 服务反而不会被重启.
    bool            restart_exhausted = false;

    LMGS64             start_time_ms = 0;
    LMGS32             restart_count = 0;
    time_t          last_crash_time = 0;
    LMGS32             consecutive_crash_count = 0;

    char            binary_path[512] = {0};
    char            endpoint[256] = {0};

    LlamaMgrStatusCallback status_callback = nullptr;
    LlamaMgrLogger logger = nullptr;

    CmdLine         cmdline;

    bool            monitor_thread_started = false;
};

/*==============================================================================
 * Public API
 *============================================================================*/

extern "C" {

LlamaServerManager* LlamaServerManager_Create() {
    // Setup pipe for SIGCHLD notification
    if (g_sigchld_pipe[0] >= 0) close(g_sigchld_pipe[0]);
    if (g_sigchld_pipe[1] >= 0) close(g_sigchld_pipe[1]);
    if (pipe(g_sigchld_pipe) < 0) {
        fprintf(stderr, "[LLAMA-MGR] pipe() failed: %s\n", strerror(errno));
        return nullptr;
    }

    // Make pipe non-blocking for signal handler (write end always O_NONBLOCK)
    int flags = fcntl(g_sigchld_pipe[1], F_GETFL, 0);
    if (flags >= 0) fcntl(g_sigchld_pipe[1], F_SETFL, flags | O_NONBLOCK);

    // Install SIGCHLD handler
    struct sigaction sa;
    memset(&sa, 0, sizeof(sa));
    sa.sa_handler = sigchldHandler;
    sigemptyset(&sa.sa_mask);
    sa.sa_flags = SA_RESTART | SA_NOCLDSTOP;
    sigaction(SIGCHLD, &sa, nullptr);

    curl_global_init(CURL_GLOBAL_DEFAULT);

    LlamaServerManager* mgr = new LlamaServerManager();
    mgr->start_time_ms = getCurrentTimeMs();

    LOG_INFO("LlamaServerManager created");
    return mgr;
}

void LlamaServerManager_Destroy(LlamaServerManager* mgr) {
    if (!mgr) return;

    // ★ 顺序很重要: 先 Stop (join 监控线程), 再关 pipe, 最后释放 mgr.
    //
    //   修复前先关 pipe 再 Stop, 且监控线程是 detach 的:
    //   线程可能在 Destroy 返回后继续访问已释放的 mgr.
    LlamaServerManager_Stop(mgr);

    if (g_sigchld_pipe[0] >= 0) { close(g_sigchld_pipe[0]); g_sigchld_pipe[0] = -1; }
    if (g_sigchld_pipe[1] >= 0) { close(g_sigchld_pipe[1]); g_sigchld_pipe[1] = -1; }

    curl_global_cleanup();

    LOG_INFO("LlamaServerManager destroyed");
    delete mgr;
}

void LlamaServerManager_SetBinaryPath(LlamaServerManager* mgr, const char* path) {
    if (mgr && path) snprintf(mgr->binary_path, sizeof(mgr->binary_path), "%s", path);
}

void LlamaServerManager_SetStatusCallback(LlamaServerManager* mgr,
                                        LlamaMgrStatusCallback cb) {
    if (mgr) mgr->status_callback = cb;
}

void LlamaServerManager_SetLogger(LlamaServerManager* mgr, LlamaMgrLogger logger) {
    if (mgr) {
        mgr->logger = logger;
        g_logger = logger;
    }
}

const char* LlamaServerManager_GetEndpoint(LlamaServerManager* mgr) {
    return mgr ? mgr->endpoint : "";
}

void LlamaServerManager_GetStats(LlamaServerManager* mgr,
                                LMGS64* out_uptime_ms,
                                LMGS32* out_restart_count) {
    if (!mgr) return;
    std::lock_guard<std::mutex> lock(mgr->mu);
    if (out_uptime_ms) *out_uptime_ms = getCurrentTimeMs() - mgr->start_time_ms;
    if (out_restart_count) *out_restart_count = mgr->restart_count;
}

LMG_BOOL LlamaServerManager_RestartExhausted(LlamaServerManager* mgr) {
    if (!mgr) return FALSE;
    std::lock_guard<std::mutex> lock(mgr->mu);
    return mgr->restart_exhausted ? TRUE : FALSE;
}

/*==============================================================================
 * Spawn Child Process
 *============================================================================*/

static pid_t spawnChild(LlamaServerManager* mgr, const LlamaMgrConfig* cfg,
                        const char* binary) {
    mgr->cmdline.build(cfg, binary);

    pid_t pid = fork();
    if (pid < 0) {
        LOG_ERROR("fork failed: %s", strerror(errno));
        return -1;
    }

    if (pid == 0) {
        // Child — VERY EARLY env dump (before setupChildEnv)
        {
            int early_fd = open("/tmp/child-very-early-env.txt",
                                O_WRONLY | O_CREAT | O_TRUNC, 0644);
            if (early_fd >= 0) {
                char hdr[128];
                int n = snprintf(hdr, sizeof(hdr),
                    "[VERY-EARLY] pid=%d, argc-argv below\n", (int)getpid());
                (void)!write(early_fd, hdr, n);
                for (char** e = environ; *e; e++) {
                    (void)!write(early_fd, *e, strlen(*e));
                    (void)!write(early_fd, "\n", 1);
                }
                close(early_fd);
            }
            int early_argv_fd = open("/tmp/child-very-early-argv.txt",
                                    O_WRONLY | O_CREAT | O_TRUNC, 0644);
            if (early_argv_fd >= 0) {
                char hdr[128];
                int n = snprintf(hdr, sizeof(hdr),
                    "[VERY-EARLY-ARGV] binary=%s\n", binary);
                (void)!write(early_argv_fd, hdr, n);
                for (char* const* a = (char* const*)mgr->cmdline.argv.data(); *a; a++) {
                    n = snprintf(hdr, sizeof(hdr), "  argv: %s\n", *a);
                    (void)!write(early_argv_fd, hdr, n);
                }
                close(early_argv_fd);
            }
        }
        // Child
        setupChildEnv(cfg);
        redirectStdio();

        char cwd[1024];
        if (getcwd(cwd, sizeof(cwd)) != nullptr) (void)!chdir(cwd);

        execve(binary, (char* const*)mgr->cmdline.argv.data(), environ);
        // If execve returns, it failed
        int err_out = open("/tmp/llama-spawn-stderr.txt",
                        O_WRONLY | O_CREAT | O_APPEND, 0644);
        if (err_out >= 0) {
            char msg[512];
            int n = snprintf(msg, sizeof(msg),
                "[LLAMA-SPAWN] execve failed: %s\n", strerror(errno));
            (void)!write(err_out, msg, (size_t)n);
            close(err_out);
        }
        _exit(1);
    }

    return pid;
}

/*==============================================================================
 * Child Process Teardown
 *============================================================================*/

// 终止并回收子进程: SIGTERM → 限时轮询 → SIGKILL 兜底 → waitpid 回收.
//
// ★ 必须在这里回收: monitor 线程与 Stop() 只处理 server_pid 仍有效的进程,
//   若调用方先 kill 再把 server_pid 置 -1, 子进程就无人回收 (僵尸),
//   不响应 SIGTERM 时还会继续占用监听端口与推理资源.
static void terminateAndReap(pid_t pid, int grace_ms) {
    if (pid <= 0) return;

    kill(pid, SIGTERM);
    for (int waited = 0; waited < grace_ms; waited += 100) {
        int status = 0;
        pid_t r = waitpid(pid, &status, WNOHANG);
        if (r == pid || (r < 0 && errno == ECHILD)) return;
        std::this_thread::sleep_for(std::chrono::milliseconds(100));
    }

    LOG_WARN("child PID=%d ignored SIGTERM for %dms, sending SIGKILL", (int)pid, grace_ms);
    kill(pid, SIGKILL);
    int status = 0;
    while (waitpid(pid, &status, 0) < 0 && errno == EINTR) { /* retry */ }
}

/*==============================================================================
 * Restart Logic
 *============================================================================*/

static bool restartInternal(LlamaServerManager* mgr) {
    const LlamaMgrConfig* cfg = &mgr->config;

    // ★ 配置里的 binary_path 优先: 入口只把它写进 mgr->config, 若这里
    //   只读 mgr->binary_path (需显式 SetBinaryPath), 配好的路径会被忽略.
    const char* override_path = nullptr;
    if (cfg->binary_path[0]) {
        override_path = cfg->binary_path;
    } else if (mgr->binary_path[0]) {
        override_path = mgr->binary_path;
    }
    const char* binary = findBinary(override_path);
    if (!binary) {
        LOG_ERROR("restart: llama-server binary not found");
        return false;
    }

    // 关停期间不再重启: 否则会 spawn 新子进程并长时间等待健康检查.
    {
        std::lock_guard<std::mutex> lock(mgr->mu);
        if (mgr->should_stop) return false;
    }

    pid_t pid = spawnChild(mgr, cfg, binary);
    if (pid < 0) return false;

    {
        std::lock_guard<std::mutex> lock(mgr->mu);
        mgr->server_pid = pid;
        mgr->restart_count++;
    }

    LOG_INFO("llama-server restarted (PID=%d, attempt=%d)",
            pid, mgr->restart_count);

    LMGS32 timeout_ms = cfg->startup_timeout_ms > 0
                        ? cfg->startup_timeout_ms
                        : DEFAULT_STARTUP_TIMEOUT_MS;

    // ★ 健康检查必须可取消: Stop() 可能恰好在这段时间执行,
    //   若继续等到超时, 监控线程会长时间存活, Destroy() 便可能
    //   在线程仍访问 mgr 时释放它 (use-after-free).
    std::function<bool()> cancelCheck = [mgr]() {
        std::lock_guard<std::mutex> lock(mgr->mu);
        return mgr->should_stop;
    };

    if (waitForHealthy(mgr->endpoint, timeout_ms, &cancelCheck)) {
        std::lock_guard<std::mutex> lock(mgr->mu);
        mgr->running = true;
        mgr->start_time_ms = getCurrentTimeMs();
        LOG_INFO("llama-server ready after restart at %s", mgr->endpoint);
        if (mgr->status_callback)
            mgr->status_callback(TRUE, "llama-server recovered");
        return true;
    }

    LOG_ERROR("llama-server did not become healthy after restart; killing PID=%d", pid);
    // ★ 先终止并回收, 再清 PID: 否则 monitor 线程和 Stop() 都看不到该进程.
    terminateAndReap(pid, 5000);
    {
        std::lock_guard<std::mutex> lock(mgr->mu);
        mgr->server_pid = -1;
    }
    return false;
}

/*==============================================================================
 * Monitor Thread (C++ std::thread)
 *============================================================================*/

static void monitorThreadFunc(LlamaServerManager* mgr) {
    LMGS32 max_attempts = mgr->config.max_restart_attempts > 0
                        ? mgr->config.max_restart_attempts
                        : DEFAULT_MAX_RESTART_ATTEMPTS;

    LOG_INFO("monitor thread started (max_attempts=%d, window=%ds)",
            max_attempts, CRASH_WINDOW_SEC);

    fd_set rfds;
    int pipe_fd = g_sigchld_pipe[0];

    while (true) {
        FD_ZERO(&rfds);
        FD_SET(pipe_fd, &rfds);
        struct timeval tv = {1, 0};

        int n = select(pipe_fd + 1, &rfds, nullptr, nullptr, &tv);
        if (n < 0) {
            if (errno == EINTR) continue;
            // EBADF 等: 通常是 Destroy() 已关闭 pipe, 线程应立即退出.
            break;
        }

        // Consume pipe byte
        if (n > 0 && FD_ISSET(pipe_fd, &rfds)) {
            char c;
            (void)!read(pipe_fd, &c, 1);
        }

        // Check stop flag
        {
            std::lock_guard<std::mutex> lock(mgr->mu);
            if (mgr->should_stop) {
                LOG_INFO("monitor thread exiting (should_stop)");
                return;
            }
        }

        // Check for crash via waitpid (now safe — called from monitor thread, not signal handler)
        {
            std::lock_guard<std::mutex> lock(mgr->mu);
            if (mgr->server_pid > 0) {
                int status;
                pid_t ret = waitpid(mgr->server_pid, &status, WNOHANG);
                if (ret == mgr->server_pid) {
                    // Child exited
                    if (WIFEXITED(status)) {
                        LOG_INFO("llama-server (PID %d) exited with status %d",
                                ret, WEXITSTATUS(status));
                    } else if (WIFSIGNALED(status)) {
                        LOG_INFO("llama-server (PID %d) killed by signal %d",
                                ret, WTERMSIG(status));
                    }
                    mgr->running = false;
                    mgr->server_pid = -1;
                } else if (ret < 0 && errno == ECHILD) {
                    // Child already reaped somehow
                    mgr->running = false;
                    mgr->server_pid = -1;
                }
            }
        }

        // If not running, handle crash
        //
        // ★ 锁纪律: mgr->mu 是非递归互斥锁, 而 restartInternal() 内部会再次
        //   加锁. 因此这里只在锁内做判断与快照, 释放锁后再执行重启, 最后
        //   重新加锁更新共享状态. 否则监控线程会在首次崩溃时自死锁.
        bool need_restart = false;
        {
            std::lock_guard<std::mutex> lock(mgr->mu);
            if (!mgr->running && mgr->server_pid == -1) {
                time_t now = time(nullptr);
                if (now - mgr->last_crash_time <= CRASH_WINDOW_SEC) {
                    mgr->consecutive_crash_count++;
                } else {
                    mgr->consecutive_crash_count = 1;
                }
                mgr->last_crash_time = now;

                LOG_WARN("llama-server crashed (consecutive=%d/%d within %ds)",
                        mgr->consecutive_crash_count, max_attempts, CRASH_WINDOW_SEC);

                if (mgr->status_callback)
                    mgr->status_callback(FALSE, "llama-server crashed");

                if (mgr->consecutive_crash_count >= max_attempts) {
                    LOG_ERROR("exceeded max_restart_attempts=%d in %ds; "
                            "giving up and exiting so outer supervisor restarts",
                            max_attempts, CRASH_WINDOW_SEC);
                    // ★ 标记重试耗尽: main 清理后必须返回非零, 否则
                    //   rivision-hub-ai.service (Restart=on-failure) 不会重启.
                    mgr->restart_exhausted = true;
                    kill(getpid(), SIGTERM);
                    return;
                }
                need_restart = true;
            }
        }

        if (need_restart) {
            // 此时不持有 mgr->mu, restartInternal 可以安全加锁.
            if (restartInternal(mgr)) {
                LOG_INFO("llama-server recovered from crash");
                std::lock_guard<std::mutex> lock(mgr->mu);
                mgr->consecutive_crash_count = 0;
                mgr->last_crash_time = 0;
            } else {
                LOG_ERROR("restart failed; will retry on next crash");
            }
        }
    }
}

/*==============================================================================
 * Start / Stop
 *============================================================================*/

LMGS32 LlamaServerManager_Start(LlamaServerManager* mgr, const LlamaMgrConfig* cfg) {
    if (!mgr || !cfg) return -1;

    std::lock_guard<std::mutex> lock(mgr->mu);
    mgr->config = *cfg;

    // ★ 配置里的 binary_path 优先: 入口只把它写进 mgr->config, 若这里
    //   只读 mgr->binary_path (需显式 SetBinaryPath), 配好的路径会被忽略.
    const char* override_path = nullptr;
    if (cfg->binary_path[0]) {
        override_path = cfg->binary_path;
    } else if (mgr->binary_path[0]) {
        override_path = mgr->binary_path;
    }
    const char* binary = findBinary(override_path);
    if (!binary) {
        LOG_ERROR("llama-server binary not found");
        return -1;
    }

    snprintf(mgr->endpoint, sizeof(mgr->endpoint),
            "http://%s:%d",
            cfg->host[0] ? cfg->host : "127.0.0.1",
            cfg->port > 0 ? cfg->port : 9090);

    pid_t pid = spawnChild(mgr, cfg, binary);
    if (pid < 0) return -1;

    mgr->server_pid = pid;
    LOG_INFO("Started llama-server (PID: %d)", pid);

    LMGS32 timeout_ms = cfg->startup_timeout_ms > 0
                        ? cfg->startup_timeout_ms
                        : DEFAULT_STARTUP_TIMEOUT_MS;

    if (!waitForHealthy(mgr->endpoint, timeout_ms)) {
        LOG_ERROR("llama-server startup timeout after %dms", timeout_ms);
        terminateAndReap(mgr->server_pid, 5000);
        mgr->server_pid = -1;
        return -1;
    }

    mgr->running = true;
    mgr->start_time_ms = getCurrentTimeMs();

    // Start monitor thread
    //
    // ★ 不 detach: 线程持有裸 mgr 指针, 必须由 Stop()/Destroy() join
    //   之后才能释放管理器 (见 LlamaServerManager_Destroy).
    if (!mgr->monitor_thread_started) {
        mgr->monitor_thread = std::thread(monitorThreadFunc, mgr);
        mgr->monitor_thread_started = true;
        LOG_INFO("crash-restart monitor started "
                "(max_attempts=%d, window=%ds)",
                cfg->max_restart_attempts > 0
                    ? cfg->max_restart_attempts
                    : DEFAULT_MAX_RESTART_ATTEMPTS,
                CRASH_WINDOW_SEC);
    }

    LOG_INFO("llama-server ready at %s", mgr->endpoint);
    if (mgr->status_callback)
        mgr->status_callback(TRUE, "llama-server started");

    return 0;
}

void LlamaServerManager_Stop(LlamaServerManager* mgr) {
    if (!mgr) return;

    // ★★★ 关停顺序 (竞态修复):
    //
    //   【问题】旧实现在等待子进程退出时反复 unlock/lock, 而 should_stop
    //   直到回收**之后**才置位. 监控线程在这段窗口里可以:
    //     ① 用 waitpid 抢先把同一个子进程回收掉;
    //     ② 把 server_pid 改写成 -1;
    //     ③ 把"正常退出"误判成崩溃, 触发 restartInternal 重新拉起进程.
    //   关停线程随后还会用**已经变化的** PID 调用 waitpid, 甚至可能
    //   对已被复用的 PID 发信号.
    //
    //   【修法】先立"停止意图", 再让监控线程退出, 最后由唯一所有者
    //   (本函数) 终止并回收子进程:
    //     1) 锁内置 should_stop = true, 并取出 pid 快照;
    //     2) 唤醒并 join 监控线程 ⇒ 此后没有任何并发者碰这个 pid;
    //     3) 再 terminateAndReap, 一次性完成 SIGTERM → 超时 → SIGKILL 回收.
    {
        std::lock_guard<std::mutex> lock(mgr->mu);
        mgr->should_stop = true;
        mgr->running = false;
    }

    // 唤醒监控线程: 它可能在 select() 中 (最多 1s), 也可能正在等待重启.
    if (g_sigchld_pipe[1] >= 0) {
        char c = 'S';
        (void)!write(g_sigchld_pipe[1], &c, 1);
    }
    if (mgr->monitor_thread_started && mgr->monitor_thread.joinable()) {
        mgr->monitor_thread.join();
        mgr->monitor_thread_started = false;
        LOG_INFO("monitor thread joined");
    }

    // 此时监控线程已退出 ⇒ 本函数是子进程的唯一所有者.
    //
    // ★ 必须在 join 之后**重新读取** server_pid: 监控线程可能在关停窗口内
    //   完成了重启 (spawn 新子进程并写回 server_pid), 用关停前的快照会
    //   漏掉新进程, 甚至对一个已被回收的 PID 发信号.
    pid_t pid = -1;
    {
        std::lock_guard<std::mutex> lock(mgr->mu);
        pid = mgr->server_pid;
        mgr->server_pid = -1;
        mgr->running = false;
    }

    if (pid > 0) {
        LOG_INFO("Stopping llama-server (PID: %d)", pid);
        terminateAndReap(pid, 5000);
    }

    if (mgr->status_callback)
        mgr->status_callback(FALSE, "llama-server stopped");
}

LMG_BOOL LlamaServerManager_IsRunning(LlamaServerManager* mgr) {
    if (!mgr) return FALSE;
    std::lock_guard<std::mutex> lock(mgr->mu);
    return mgr->running ? TRUE : FALSE;
}

LMG_BOOL LlamaServerManager_CheckHealth(LlamaServerManager* mgr) {
    if (!mgr) return FALSE;
    {
        std::lock_guard<std::mutex> lock(mgr->mu);
        if (!mgr->running) return FALSE;
    }
    return checkHealthHttp(mgr->endpoint) ? TRUE : FALSE;
}

/*==============================================================================
 * Metrics
 *============================================================================*/

LMGS32 LlamaServerManager_FetchMetrics(LlamaServerManager* mgr,
                                    LlamaMgrMetrics* out) {
#if !LLAMA_MGR_ENABLE_METRICS
    (void)mgr; (void)out;
    return -1;
#else
    if (!mgr || !out) return -1;
    memset(out, 0, sizeof(*out));

    char endpoint[256];
    {
        std::lock_guard<std::mutex> lock(mgr->mu);
        if (!mgr->running || !mgr->endpoint[0]) return -1;
        snprintf(endpoint, sizeof(endpoint), "%s", mgr->endpoint);
    }

    CURL* curl = curl_easy_init();
    if (!curl) return -1;

    char url[512];
    snprintf(url, sizeof(url), "%s/metrics", endpoint);

    MetricsBuf mb;
    mb.reset();
    curl_easy_setopt(curl, CURLOPT_URL, url);
    curl_easy_setopt(curl, CURLOPT_TIMEOUT, 5L);
    curl_easy_setopt(curl, CURLOPT_CONNECTTIMEOUT, 2L);
    curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, metricsWriteCb);
    curl_easy_setopt(curl, CURLOPT_WRITEDATA, &mb);

    CURLcode res = curl_easy_perform(curl);
    long http_code = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &http_code);
    curl_easy_cleanup(curl);

    if (res != CURLE_OK || http_code != 200 || mb.len == 0) {
        return -1;
    }

    // Parse line by line
    char* saveptr = nullptr;
    char* line = strtok_r(mb.data.data(), "\n", &saveptr);
    while (line) {
        if (line[0] != '#' && line[0] != '\0') {
            LMGS64 i64 = 0;
            LMG_F32 f32 = 0.0f;
            if (tryParseMetric(line, "llama_prompt_tokens_total", &i64))
                out->prompt_tokens_total = i64;
            else if (tryParseMetric(line, "llama_tokens_predicted_total", &i64))
                out->predicted_tokens_total = i64;
            else if (tryParseMetric(line, "llama_requests_total", &i64))
                out->requests_total = i64;
            else if (tryParseMetric(line, "llama_slots_id", &i64))
                out->slots_idle = i64;
            else if (tryParseMetric(line, "llama_slots", &i64))
                out->slots_total = i64;
            else if (tryParseFloat(line, "llama_cache_usage_ratio", &f32))
                out->kv_cache_usage_ratio = f32;
        }
        line = strtok_r(nullptr, "\n", &saveptr);
    }

    if (out->kv_cache_usage_ratio == 0.0f && out->slots_total > 0) {
        out->kv_cache_usage_ratio =
            1.0f - (LMG_F32)out->slots_idle / (LMG_F32)out->slots_total;
    }

    out->fetched_at_ms = getCurrentTimeMs();
    return 0;
#endif /* LLAMA_MGR_ENABLE_METRICS */
}

} /* extern "C" */
