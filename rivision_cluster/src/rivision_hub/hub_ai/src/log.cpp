/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT / Rivision. All rights reserved.
 * BSD-style license.
 *
 * @File      :    log.cpp
 * @Brief     :    hub_ai 日志系统实现 — spdlog 后端
 *
 *                  - spdlog stdout_color_sink 多线程安全彩色控制台输出
 *                  - rivision::JsonLogFormatter 统一 JSON 线格式
 *                    （可通过 RIVISION_LOG_FORMAT=text 切回纯文本调试模式）
 *                  - 保留 C-compatible Log_Print 接口
 *                    （LOG_INFO 等宏无需修改调用点）
 *                  - 生产 JSON 格式不包含文件来源/行号；
 *                    调试时设置 RIVISION_LOG_FORMAT=text 恢复
 *------------------------------------------------------------------------------
 */

#include "log.h"
#include "rivision_json_formatter.h"

#include <cstdarg>
#include <cstdio>
#include <cstdlib>
#include <memory>
#include <string>

#include <spdlog/spdlog.h>
#include <spdlog/sinks/stdout_color_sinks.h>

namespace {

// One logger per process, lazily initialized on first use.
std::shared_ptr<spdlog::logger>& get_logger() {
    // _mt suffix = multi-threaded (spdlog::logger is internally thread-safe).
    static auto logger = spdlog::stdout_color_mt("hub_ai");
    return logger;
}

spdlog::level::level_enum to_spdlog_level(int level) {
    // Match the LOG_LEVEL_* constants from log.h (0=DEBUG, 1=INFO, 2=WARN, 3=ERROR)
    switch (level) {
        case LOG_LEVEL_DEBUG: return spdlog::level::debug;
        case LOG_LEVEL_INFO:  return spdlog::level::info;
        case LOG_LEVEL_WARN:  return spdlog::level::warn;
        case LOG_LEVEL_ERROR: return spdlog::level::err;
        default:              return spdlog::level::info;
    }
}

int from_spdlog_level(spdlog::level::level_enum lvl) {
    switch (lvl) {
        case spdlog::level::debug: return LOG_LEVEL_DEBUG;
        case spdlog::level::info:  return LOG_LEVEL_INFO;
        case spdlog::level::warn:  return LOG_LEVEL_WARN;
        case spdlog::level::err:   return LOG_LEVEL_ERROR;
        default:                   return LOG_LEVEL_INFO;
    }
}

void format_message(char* buffer, size_t buf_size, const char* fmt, va_list args) {
    int len = vsnprintf(buffer, buf_size, fmt, args);
    if (len < 0) {
        buffer[0] = '\0';
    } else if (static_cast<size_t>(len) >= buf_size) {
        buffer[buf_size - 1] = '\0';
    }
}

} // namespace

extern "C" {

void Log_Init(int level) {
    auto logger = get_logger();
    /*
     * Wire format (unified across hub_ai / worker_ai / *_app):
     *   {"ts":"2026-08-04T19:51:00.123+0800","level":"info","component":"hub_ai","pid":12345,"msg":"..."}
     *
     * The custom JSON formatter keeps spdlog's existing API (LOG_INFO etc.)
     * but emits parseable JSON instead of plain text. systemd/journald, Loki,
     * Promtail, and Vector can ingest this without per-source rules.
     *
     * Tunable via RIVISION_LOG_FORMAT env: "json" (default) or "text" (legacy
     * colored format, useful for local debugging).
     */
    const char* fmt_env = std::getenv("RIVISION_LOG_FORMAT");
    if (fmt_env && std::string(fmt_env) == "text") {
        logger->set_pattern("[%^%l%$] [%P] %v");
    } else {
        logger->set_formatter(
            std::make_unique<rivision::JsonLogFormatter>("hub_ai"));
    }
    logger->set_level(to_spdlog_level(level));
    logger->flush_on(spdlog::level::warn);
}

void Log_SetLevel(int level) {
    get_logger()->set_level(to_spdlog_level(level));
}

int Log_GetLevel(void) {
    return from_spdlog_level(get_logger()->level());
}

void Log_Cleanup(void) {
    // spdlog drops the logger automatically; nothing to clean up here.
    // We don't call spdlog::drop_all() because that would also kill loggers
    // owned by other translation units (none today, but defensive).
}

void Log_Print(int level, const char* file, int line, const char* fmt, ...) {
    /*
     * We deliberately drop file/line from the output: the spdlog pattern above
     * doesn't include them, and adding them would change the wire format that
     * downstream tooling (journald filters, grep) already keys on.
     *
     * If a future debug session needs source location, set a richer pattern
     * in Log_Init() — see spdlog pattern flags [%s:%#].
     */
    char buffer[4096];
    va_list args;
    va_start(args, fmt);
    format_message(buffer, sizeof(buffer), fmt, args);
    va_end(args);

    auto logger = get_logger();
    switch (level) {
        case LOG_LEVEL_DEBUG: logger->debug("{}", buffer); break;
        case LOG_LEVEL_INFO:  logger->info("{}", buffer); break;
        case LOG_LEVEL_WARN:  logger->warn("{}", buffer); break;
        case LOG_LEVEL_ERROR: logger->error("{}", buffer); break;
        default:              logger->info("{}", buffer); break;
    }
    (void)file;
    (void)line;
}

} // extern "C"
