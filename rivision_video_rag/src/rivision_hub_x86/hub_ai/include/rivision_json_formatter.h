/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT / Rivision. All rights reserved.
 * BSD-style license.
 *
 * @File      :    rivision_json_formatter.h
 * @Brief     :    spdlog 自定义 JSON formatter — 统一日志线格式
 *
 *                  每行输出一个 JSON 对象:
 *                    {"ts":"2026-08-04T19:51:00.123+08:00","level":"info",
 *                     "component":"hub_ai","pid":12345,"msg":"..."}
 *
 *                  跨 hub_ai / worker_ai / hub_app / worker_app 共享，
 *                  供 systemd/journald、Loki、Promtail、Vector 等日志聚合工具统一解析
 *------------------------------------------------------------------------------
 */

// rivision_json_formatter.h
//
// Custom spdlog formatter that emits one JSON object per log line:
//   {"ts":"2026-08-04T19:51:00.123+0800","level":"info","component":"hub_ai","pid":12345,"msg":"..."}
//
// Shared between hub_ai and worker_ai so downstream log aggregators (Loki,
// Promtail, Vector, Filebeat) can parse a single wire format. Keep this file
// in sync with hub_ai/log.cpp, worker_ai/log.cpp, worker_ai/log_c.cpp and
// hub_app/cmd/hub/main.go + worker_app/pkg/logger/logger.go.
//
// Schema (v1):
//   ts        ISO-8601 with timezone offset (systemd/journald will parse this)
//   level     debug|info|warn|error
//   component hub_ai|worker_ai (or other registered component names)
//   pid       integer
//   msg       the formatted user message (may itself contain JSON or
//             arbitrary text; do not rely on msg being a single token)
//
// Usage:
//   #include "rivision_json_formatter.h"
//   auto formatter = std::make_shared<spdlog::custom_log_formatter>(
//       spdlog::custom_log_formatter::UnifiedJsonFactory("hub_ai"));
//   logger->set_formatter(formatter);
//
// Or directly:
//   logger->set_formatter(std::make_shared<rivision::JsonLogFormatter>("hub_ai"));

#ifndef RIVISION_JSON_FORMATTER_H
#define RIVISION_JSON_FORMATTER_H

#include <spdlog/spdlog.h>
#include <spdlog/formatter.h>
#include <spdlog/details/log_msg.h>
#include <spdlog/fmt/fmt.h>

#include <chrono>
#include <ctime>
#include <memory>
#include <string>
#include <unistd.h>

namespace rivision {

class JsonLogFormatter final : public spdlog::formatter {
public:
    explicit JsonLogFormatter(std::string component)
        : component_(std::move(component)), pid_(::getpid()) {}

    void format(const spdlog::details::log_msg& msg,
                spdlog::memory_buf_t& dest) override {
        // 1. ISO-8601 timestamp with local TZ offset (RFC 3339)
        char ts_buf[64];
        auto now = std::chrono::system_clock::now();
        std::time_t t = std::chrono::system_clock::to_time_t(now);
        auto ms = std::chrono::duration_cast<std::chrono::milliseconds>(
                    now.time_since_epoch()).count() % 1000;
        std::tm tm_buf{};
        localtime_r(&t, &tm_buf);
        // %z yields +0800; append colon for true RFC 3339 (+08:00)
        char tzbuf[8];
        strftime(tzbuf, sizeof(tzbuf), "%z", &tm_buf);
        char tzcolon[12];
        snprintf(tzcolon, sizeof(tzcolon), "%.3s:%.2s", tzbuf, tzbuf + 3);
        std::strftime(ts_buf, sizeof(ts_buf), "%Y-%m-%dT%H:%M:%S", &tm_buf);
        char final_ts[80];
        snprintf(final_ts, sizeof(final_ts), "%s.%03lld%s",
                ts_buf, static_cast<long long>(ms), tzcolon);

        // 2. level string
        const char* level_str = "info";
        switch (msg.level) {
            case spdlog::level::trace:
            case spdlog::level::debug: level_str = "debug"; break;
            case spdlog::level::info:  level_str = "info"; break;
            case spdlog::level::warn:  level_str = "warn"; break;
            case spdlog::level::err:   level_str = "error"; break;
            case spdlog::level::critical: level_str = "fatal"; break;
            default: level_str = "info"; break;
        }

        // 3. Escape msg for JSON (replace " and \ and control chars)
        const char* p = msg.payload.data();
        size_t len = msg.payload.size();
        spdlog::memory_buf_t escaped;
        escaped.reserve(len + 16);
        for (size_t i = 0; i < len; ++i) {
            char c = p[i];
            switch (c) {
                case '"':  escaped.push_back('\\'); escaped.push_back('"');  break;
                case '\\': escaped.push_back('\\'); escaped.push_back('\\'); break;
                case '\n': escaped.push_back('\\'); escaped.push_back('n');  break;
                case '\r': escaped.push_back('\\'); escaped.push_back('r');  break;
                case '\t': escaped.push_back('\\'); escaped.push_back('t');  break;
                default:
                    if (static_cast<unsigned char>(c) < 0x20) {
                        char buf[8];
                        snprintf(buf, sizeof(buf), "\\u%04x",
                                static_cast<unsigned char>(c));
                        for (char* q = buf; *q; ++q) escaped.push_back(*q);
                    } else {
                        escaped.push_back(c);
                    }
            }
        }

        // 4. Assemble final JSON line
        fmt::format_to(std::back_inserter(dest),
                    FMT_STRING("{{\"ts\":\"{}\",\"level\":\"{}\","
                                "\"component\":\"{}\",\"pid\":{},\"msg\":\"{}\"}}\n"),
                    final_ts, level_str, component_, pid_,
                    std::string(escaped.begin(), escaped.end()));
    }

    std::unique_ptr<spdlog::formatter> clone() const override {
        return std::make_unique<JsonLogFormatter>(component_);
    }

private:
    std::string component_;
    int pid_;
};

} // namespace rivision

#endif  // RIVISION_JSON_FORMATTER_H
