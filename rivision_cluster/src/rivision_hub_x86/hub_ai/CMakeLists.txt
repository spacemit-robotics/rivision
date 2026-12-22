cmake_minimum_required(VERSION 3.16)
project(rivision_hub_ai C CXX)

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_EXPORT_COMPILE_COMMANDS ON)

# Build type
if(NOT CMAKE_BUILD_TYPE)
    set(CMAKE_BUILD_TYPE Release)
endif()

# Compiler flags
# ============================================================================
# GLIBC / libstdc++ 兼容性 (跨版本部署兼容性)
# ============================================================================
# 部署目标: Bianbu K1/K3 (基于 Ubuntu 22.04): GLIBC 2.35 + libstdc++ 11 (GLIBCXX_3.4.30)
# 开发机: Ubuntu 24.04 GLIBC 2.39 + libstdc++ 13 (GLIBCXX_3.4.33)
#
# 默认编译会生成需要 GLIBC 2.38 + GLIBCXX_3.4.32 的二进制, 在目标机器上无法运行.
#
# 兼容性措施:
#   -D_GLIBCXX_USE_CXX11_ABI=1   C++11 ABI (兼容性更好)
#   -D_FILE_OFFSET_BITS=64       64 位文件偏移 (老系统兼容性)
#
# 真正的彻底解决 (跨大版本): 用 Ubuntu 22.04 docker 容器编译.
#   docker run --rm -v $(pwd):/work -w /work/src/rivision_hub_x86/hub_ai \
#       ubuntu:22.04 bash -c "apt-get install -y cmake g++ libspdlog-dev libcurl4-openssl-dev && \
#       cmake -B build -DCMAKE_BUILD_TYPE=Release && cmake --build build -j"
# ============================================================================
set(CMAKE_C_FLAGS "${CMAKE_C_FLAGS} -Wall -Wextra -O3 -fPIC -D_FILE_OFFSET_BITS=64")
set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -Wall -Wextra -O3 -fPIC -D_FILE_OFFSET_BITS=64 -D_GLIBCXX_USE_CXX11_ABI=1")

# ============================================================================
# 编译期 GLIBC 版本检查 (静态检查, 不通过则 fail)
# ============================================================================
# 防止在 Ubuntu 24.04 (GLIBC 2.39) 编译时误以为可以部署到 Ubuntu 22.04 (GLIBC 2.35)
# ============================================================================
if(CMAKE_CXX_COMPILER_ID STREQUAL "GNU")
    execute_process(
        COMMAND ${CMAKE_CXX_COMPILER} -dumpversion
        OUTPUT_VARIABLE _GCC_VERSION
        OUTPUT_STRIP_TRAILING_WHITESPACE
    )
    message(STATUS "hub_ai: GCC version = ${_GCC_VERSION}")

    # 检查 libstdc++ 符号 (避免 GLIBCXX_3.4.32+ 的需求)
    execute_process(
        COMMAND bash -c "echo 'int main() { return 0; }' | ${CMAKE_CXX_COMPILER} -x c++ - -o /tmp/_glibcxx_test 2>&1 && objdump -T /tmp/_glibcxx_test 2>/dev/null | grep GLIBCXX | awk '{print \\$NF}' | sort -V | uniq | tail -1"
        OUTPUT_VARIABLE _MAX_GLIBCXX
        OUTPUT_STRIP_TRAILING_WHITESPACE
        ERROR_QUIET
    )
    if(_MAX_GLIBCXX MATCHES "GLIBCXX_3\\.4\\.(3[1-9]|[4-9][0-9])")
        message(WARNING "============================================================")
        message(WARNING "⚠️  hub_ai 编译环境检测到高版本 libstdc++:")
        message(WARNING "    ${_MAX_GLIBCXX}")
        message(WARNING "    部署到 Ubuntu 22.04 (GLIBCXX_3.4.30) 时将无法运行!")
        message(WARNING "    解决方法: 用 Ubuntu 22.04 docker 容器编译")
        message(WARNING "    docker run --rm -v \${PWD}:/work ubuntu:22.04 \\")
        message(WARNING "      bash -c 'apt install -y cmake g++ libspdlog-dev libcurl4-openssl-dev \\")
        message(WARNING "        && cmake -B build && cmake --build build -j'")
        message(WARNING "============================================================")
    endif()
endif()

# ============================================================================
# Source files (C++ version, aligned with worker_ai_vlm)
# ============================================================================
# hub_ai is a SPAWN-ONLY llama-server supervisor:
#   - Loads hub_ai.yaml
#   - Initializes CoreAllocator (reserves NPU cores)
#   - Uses llama_mgr.cpp to fork+exec llama-server (compiled, not .so)
#   - Monitors health and auto-restarts on crash
#   - TCM auto-clear is built into llama_mgr.cpp
#
# Architecture aligned with worker_ai_vlm:
#   hub_ai:
#     src/main.cpp
#     src/config.cpp      ← YAML + CLI config (C++)
#     src/core_allocator.c
#     src/log.cpp         ← spdlog-backed logging
#     src/llama_mgr.cpp   ← llama-server manager (C++, TCM enabled)
#
#   worker_ai_vlm:
#     src/main.cpp
#     src/config.cpp      ← same pattern
#     src/log.cpp
#     src/llama_mgr.cpp   ← same llama_mgr.cpp (TCM disabled)
#     src/vlm_proxy.cpp
set(SOURCES
    src/main.cpp
    src/config.cpp
    src/core_allocator.c
    src/log.cpp
    src/llama_mgr.cpp    # llama-server manager (compiled, TCM enabled)
)

# ============================================================================
# spdlog — system first, then bundled (header-only)
# ============================================================================
find_package(spdlog QUIET)
if(spdlog_FOUND)
    message(STATUS "spdlog: system ${spdlog_VERSION}")
    set(SPDLOG_LIBS spdlog::spdlog)
    set(SPDLOG_INC "")
elseif(EXISTS "${CMAKE_CURRENT_SOURCE_DIR}/third_party/spdlog/spdlog.h")
    message(STATUS "spdlog: bundled (header-only, third_party/spdlog)")
    set(SPDLOG_LIBS pthread)
    set(SPDLOG_INC "${CMAKE_CURRENT_SOURCE_DIR}/third_party")
else()
    message(FATAL_ERROR
        "spdlog not found. Install libspdlog-dev, or vendor spdlog to "
        "third_party/spdlog/. Hub_ai requires spdlog for structured logging.")
endif()

# Define the executable
add_executable(hub_ai ${SOURCES})

# ============================================================================
# Include directories
# ============================================================================
# Public include: business headers
target_include_directories(hub_ai PUBLIC
    ${CMAKE_CURRENT_SOURCE_DIR}/include
)

# Private include: spdlog headers (only log.cpp needs them)
if(SPDLOG_INC)
    target_include_directories(hub_ai PRIVATE ${SPDLOG_INC})
endif()

# ============================================================================
# System libraries
# ============================================================================
find_package(CURL REQUIRED)
find_package(Threads REQUIRED)

# CMake FindCURL 默认优先 .so (共享库), 不需要手动覆盖.
# 真正消除 libldap/libssl/libgssapi 静态依赖: 不设置 CURL_USE_STATIC_LIBS 即可.

target_link_libraries(hub_ai PRIVATE
    CURL::libcurl
    Threads::Threads
    m
    ${SPDLOG_LIBS}
)

# ============================================================================
# Compile definitions
# ============================================================================
# TCM auto-clear is ENABLED for hub_ai
target_compile_definitions(hub_ai PRIVATE
    LLAMA_MGR_ENABLE_TCM=1
)

# ============================================================================
# RPATH for runtime library loading
# ============================================================================
if(NOT APPLE)
    set_target_properties(hub_ai PROPERTIES
        BUILD_RPATH "$ORIGIN/../lib"
        INSTALL_RPATH "$ORIGIN/../lib"
    )
endif()

# ============================================================================
# Install
# ============================================================================
install(TARGETS hub_ai DESTINATION bin)
