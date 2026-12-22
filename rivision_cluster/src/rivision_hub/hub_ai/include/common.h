/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT / Rivision. All rights reserved.
 * BSD-style license.
 *
 * @File      :    common.h
 * @Brief     :    hub_ai 全局常量与枚举定义
 *
 *                  - 版本号 (VERSION_MAJOR / MINOR / PATCH)
 *                  - 网络默认值 (DEFAULT_HTTP_PORT, DEFAULT_LLM_PORT)
 *                  - LLM 推理默认值 (上下文长度、最大 token 数、采样温度、top_p)
 *
 *                  不含业务逻辑，仅作统一常量声明
 *------------------------------------------------------------------------------
 */

#ifndef COMMON_H
#define COMMON_H

#include <cstdint>

namespace hub_ai {

/*==============================================================================
 * Version
 *============================================================================*/

constexpr int VERSION_MAJOR = 2;
constexpr int VERSION_MINOR = 0;
constexpr int VERSION_PATCH = 0;

/*==============================================================================
 * Network defaults
 *============================================================================*/

constexpr int DEFAULT_HTTP_PORT = 8080;
constexpr int DEFAULT_LLM_PORT  = 9090;

/*==============================================================================
 * LLM defaults
 *============================================================================*/

constexpr int    DEFAULT_CONTEXT_LENGTH = 8192;
constexpr int    DEFAULT_MAX_TOKENS    = 512;
constexpr float  DEFAULT_TEMPERATURE   = 0.7f;
constexpr float  DEFAULT_TOP_P        = 0.9f;

} // namespace hub_ai

#endif  // COMMON_H
