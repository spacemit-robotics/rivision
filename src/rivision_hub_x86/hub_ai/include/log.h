/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT / Rivision. All rights reserved.
 * BSD-style license.
 *
 * @File      :    log.h
 * @Brief     :    hub_ai 日志系统 C-compatible 声明
 *
 *                  - 4 级日志: DEBUG(0) / INFO(1) / WARN(2) / ERROR(3)
 *                  - Log_Init / Log_SetLevel / Log_GetLevel / Log_Cleanup
 *                  - LOG_DEBUG / LOG_INFO / LOG_WARN / LOG_ERROR 宏
 *                    （保留 printf 风格格式串，无需修改调用点）
 *
 *                  实现见 src/log.cpp（spdlog 后端 + rivision_json_formatter 统一 JSON 格式）
 *------------------------------------------------------------------------------
 */

#ifndef HUB_AI_LOG_H
#define HUB_AI_LOG_H

#ifdef __cplusplus
extern "C" {
#endif

// Log levels
#define LOG_LEVEL_DEBUG 0
#define LOG_LEVEL_INFO  1
#define LOG_LEVEL_WARN  2
#define LOG_LEVEL_ERROR 3

// Initialize log system
void Log_Init(int level);

// Set log level at runtime
void Log_SetLevel(int level);

// Get current log level
int Log_GetLevel(void);

// Cleanup
void Log_Cleanup(void);

// Core log function (called by macros)
void Log_Print(int level, const char* file, int line, const char* fmt, ...);

// Convenience macros
#define LOG_DEBUG(fmt, ...) \
    Log_Print(LOG_LEVEL_DEBUG, __FILE__, __LINE__, fmt, ##__VA_ARGS__)
#define LOG_INFO(fmt, ...)  \
    Log_Print(LOG_LEVEL_INFO,  __FILE__, __LINE__, fmt, ##__VA_ARGS__)
#define LOG_WARN(fmt, ...)  \
    Log_Print(LOG_LEVEL_WARN,  __FILE__, __LINE__, fmt, ##__VA_ARGS__)
#define LOG_ERROR(fmt, ...) \
    Log_Print(LOG_LEVEL_ERROR, __FILE__, __LINE__, fmt, ##__VA_ARGS__)

#ifdef __cplusplus
}
#endif

#endif  // HUB_AI_LOG_H
