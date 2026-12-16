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
set(CMAKE_C_FLAGS "${CMAKE_C_FLAGS} -Wall -Wextra -O3 -fPIC")
set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -Wall -Wextra -O3 -fPIC")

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
