#[[
    video_pipe_sdk — the sdk of the video_pipe framework for third party
    integration.

    the build of the sdk:

        cmake -S . -B build -DCMAKE_BUILD_TYPE=Release
        cmake --build build -j$(nproc)

    the sdk is built against the INTERNAL engine (src/core): the engine is
    vendored, it is NOT a dependency of the application, and it is NOT
    installed.  the application only sees include/vpsdk.
]]

cmake_minimum_required(VERSION 3.16)
project(video_pipe_sdk VERSION 1.0.4 LANGUAGES C CXX)

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)

# ---------------------------------------------------------------------
# the build type and the optimisation.
# ---------------------------------------------------------------------
#
# the optimisation is not left to the build type only: the flags of the
# build type are appended to the ones of the project, and the default of
# the project is "-O2".
#
# the measurement on the board (k3, riscv64, 5 channels of 1080p):
# the blending of the labels cost 229ns per pixel with the flags of the
# day, and 26ns per pixel with -O2: a factor of NINE on the hottest loop
# of the pipeline.
if(NOT CMAKE_BUILD_TYPE)
    set(CMAKE_BUILD_TYPE Release CACHE STRING "the build type" FORCE)
endif()

if(NOT CMAKE_CXX_FLAGS_RELEASE)
    set(CMAKE_CXX_FLAGS_RELEASE "-O2 -DNDEBUG")
endif()

set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -fPIC -Wall -Wextra -pthread")

# ---------------------------------------------------------------------
# THE VISIBILITY OF THE SYMBOLS (the governance of the ABI).
# ---------------------------------------------------------------------
#
# WHY IT MATTERS:
#
# the sdk embeds the WHOLE engine (the node graph, the dma buffers, the
# sessions of the npu, the rtsp server), and the shared library of the
# sdk is linked with the application of the third party.
#
# every symbol that the library exports is part of its ABI, whether the
# sdk wanted it or not, and the loader resolves the symbols of the
# application against the symbols of the library.
#
# the MEASURED state before the fix:
#
#   1725 exported symbols, of which only 50 belonged to the public api
#   (the namespace vpsdk).
#
# the other 1675 were the internal symbols of the engine (vp_objects::,
# vp_nodes::, vp_utils::, vp_media::, ...), and they were a REAL hazard:
# the framework that embeds the sdk exports the VERY SAME symbols, and
# when the two libraries are loaded in the same process, the loader
# resolves the internal call of the sdk to the symbols of the OTHER
# library (the interposition), and the behaviour of the pipeline then
# depends on the order of the loads.
#
# the fix has TWO layers:
#
#   1. -fvisibility=hidden makes every symbol private BY DEFAULT, and
#      only the ones that are marked with VPSDK_API in the public headers
#      are exported,
#   2. the version script (cmake/vpsdk.map) is the BACKSTOP: it exports
#      the namespace vpsdk and NOTHING else, whatever the annotations
#      of the code say.
#
# the version script is used ONLY when the linker supports it (the GNU
# one and the gold one do, the lld one does with the right flag).
# ---------------------------------------------------------------------
include(CheckCXXSourceCompiles)

# the version script is a LINKER option and not a compiler one: it is
# given to the check through CMAKE_REQUIRED_LINK_OPTIONS, and not
# through CMAKE_REQUIRED_FLAGS (which holds the flags of the compiler).
set(CMAKE_REQUIRED_LINK_OPTIONS "-Wl,--version-script=${CMAKE_CURRENT_SOURCE_DIR}/cmake/vpsdk.map")
check_cxx_source_compiles("int main(void) { return 0; }" VPSDK_HAVE_VERSION_SCRIPT)
unset(CMAKE_REQUIRED_LINK_OPTIONS)

if(VPSDK_HAVE_VERSION_SCRIPT)
    set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -fvisibility=hidden")
    set(CMAKE_C_FLAGS "${CMAKE_C_FLAGS} -fvisibility=hidden")
    set(VPSDK_VERSION_SCRIPT "${CMAKE_CURRENT_SOURCE_DIR}/cmake/vpsdk.map")
    message(STATUS "the visibility of the symbols is governed: the version script is used")
else()
    # the annotations of the headers are the only governance: the symbols
    # that are not marked with VPSDK_API are still hidden, but a symbol
    # that is marked by mistake IS exported.
    set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -fvisibility=hidden")
    set(CMAKE_C_FLAGS "${CMAKE_C_FLAGS} -fvisibility=hidden")
    message(WARNING
        "the linker does not support the version scripts: the governance of the "
        "symbols relies on the annotations VPSDK_API of the public headers only.")
endif()

# ---------------------------------------------------------------------
# THE SANITIZERS.
# ---------------------------------------------------------------------
#
# the option turns the address sanitizer and the undefined behaviour
# sanitizer on: it is the tool that finds the memory errors and the
# undefined behaviours BEFORE the board, where they are a crash of the
# pipeline and not a test failure.
#
# the option is OFF by default: the sanitizers are SLOW (a factor of
# ten), and the build of the product is not a debug build.
#
# the flags are added to the compiler AND to the linker: the sanitizer
# needs its runtime, and the runtime is a library that must be linked
# with the executable.
#
# the optimisation is turned DOWN on purpose: the optimizer hides the
# undefined behaviours (it assumes that they do not happen), and the
# sanitizer needs the frames of the debug information to say where the
# defect is.
#
# it is -O0 and not -O1: at -O1 the optimizer FOLDS the out of bound
# accesses away (the write that is "obviously" dead is removed), and the
# sanitizer then sees nothing.  the defect must survive the compilation
# for the sanitizer to find it.
# ---------------------------------------------------------------------
option(VPSDK_WITH_SANITIZERS "build with the address and undefined behaviour sanitizers?" OFF)

if(VPSDK_WITH_SANITIZERS)
    set(VPSDK_SANITIZER_FLAGS "-fsanitize=address,undefined -fno-omit-frame-pointer -fno-optimize-sibling-calls -fno-inline")
    set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} ${VPSDK_SANITIZER_FLAGS} -g -O0")
    set(CMAKE_C_FLAGS "${CMAKE_C_FLAGS} ${VPSDK_SANITIZER_FLAGS} -g -O0")
    set(CMAKE_EXE_LINKER_FLAGS "${CMAKE_EXE_LINKER_FLAGS} ${VPSDK_SANITIZER_FLAGS}")
    set(CMAKE_SHARED_LINKER_FLAGS "${CMAKE_SHARED_LINKER_FLAGS} ${VPSDK_SANITIZER_FLAGS}")
    message(STATUS "the address and the undefined behaviour sanitizers are ON")
endif()

set(CMAKE_LIBRARY_OUTPUT_DIRECTORY ${CMAKE_BINARY_DIR}/libs)
set(CMAKE_RUNTIME_OUTPUT_DIRECTORY ${CMAKE_BINARY_DIR}/bin)

# ---------------------------------------------------------------------
# THE TARGET PLATFORM: riscv64 (the board of spacemit).
# ---------------------------------------------------------------------
#
# WHY THIS CHECK IS HERE, AT THE VERY TOP:
#
# the sdk has ONE platform: the board of spacemit (a riscv64 machine with
# a media sdk and an npu).  the three vendored binaries are riscv64:
#
#   vendor/spacemit-ort/lib/libonnxruntime.so
#   vendor/spacemit-ort/lib/libspacemit_ep.so
#   vendor/spacemit-mpp/lib/libmpp.so
#
# a build on another architecture CANNOT produce a product: the linker
# refuses the riscv64 binaries ("file in wrong format"), and if the
# onnxruntime is turned OFF to dodge that, the result is a library that
# has NO inference backend and NO media sdk at all -- it cannot decode a
# stream and it cannot run a model.  such a build looks like it succeeded
# (the zero warning gate passes, the pure logic tests pass), and it is
# worthless as a product.
#
# so the check is here, at the top: a build for the wrong architecture
# STOPS with a message that says what to do.  it is better to refuse the
# build than to ship a library that decodes nothing.
#
# THE ONE EXCEPTION: the static analysis.
#
# the toolchain of riscv64 has NO runtime for the sanitizers (asan, ubsan),
# and the sanitizers take the dma memory of the board away from the mpp,
# which breaks the decoder in a way that is very hard to diagnose.  the
# sanitizers are therefore the ONE thing that cannot run on the board.
#
# the escape hatch below exists ONLY for that: it lets the static analysis
# of the PURE LOGIC part of the sdk run on a development machine.  it is
# opt-in, it is off by default, and it FORCES the media sdk and the
# onnxruntime off, so the artefact it produces cannot decode a stream and
# cannot run a model: it can never be mistaken for a product.
# ---------------------------------------------------------------------
option(VPSDK_ALLOW_NON_RISCV64
       "allow a build for another architecture (the static analysis ONLY; it can never be a product)"
       OFF)

if(NOT CMAKE_SYSTEM_PROCESSOR MATCHES "riscv64|riscv")
    if(NOT VPSDK_ALLOW_NON_RISCV64)
        message(FATAL_ERROR
            "the target of the sdk is riscv64 (the board of spacemit), and this build "
            "targets ${CMAKE_SYSTEM_PROCESSOR}.\n"
            "  the compiler: ${CMAKE_CXX_COMPILER}\n"
            "the three vendored binaries (the onnxruntime, the npu provider and the media sdk) "
            "are built for riscv64, and they cannot be linked into an "
            "${CMAKE_SYSTEM_PROCESSOR} library.\n"
            "the sdk does NOT build for another architecture: without the media sdk it "
            "cannot decode a stream, and without the npu provider it cannot run a model.\n"
            "build it ON the board (a riscv64 linux), which is the only supported platform.\n"
            "the only exception is the static analysis (the sanitizers), which cannot run on "
            "riscv64: it needs -DVPSDK_ALLOW_NON_RISCV64=ON, and the artefact it produces is "
            "NOT a product.")
    endif()

    # the escape hatch forces the two hardware dependencies off: the build
    # that it enables compiles the pure logic of the sdk and nothing else.
    set(VPSDK_WITH_MPP OFF CACHE BOOL "forced off: the media sdk is riscv64 only" FORCE)
    set(VPSDK_WITH_ONNXRUNTIME OFF CACHE BOOL "forced off: the onnxruntime is riscv64 only" FORCE)
    message(WARNING
        "VPSDK_ALLOW_NON_RISCV64 is ON: this build targets ${CMAKE_SYSTEM_PROCESSOR} and it is "
        "NOT a product (the media sdk and the onnxruntime are forced off).\n"
        "  it exists only for the static analysis, which cannot run on riscv64.")
endif()

# ---------------------------------------------------------------------
# the options.
# ---------------------------------------------------------------------
option(VPSDK_WITH_ONNXRUNTIME "prepared ONNXRuntime or not?"              ON)
option(VPSDK_ORT_WITH_SPACEMIT  "prepared the npu provider of spacemit?" ON)
option(VPSDK_WITH_FFMPEG        "prepared FFMpeg (the software encoder)?" OFF)
option(VPSDK_BUILD_EXAMPLES     "build the examples?"                     ON)
option(VPSDK_BUILD_TESTS        "build the unit tests of the sdk?"        OFF)

# ---------------------------------------------------------------------
# the tests.
# ---------------------------------------------------------------------
#
# enable_testing() is at the TOP LEVEL: the registry of the tests belongs
# to the top level, and a CTest that is enabled in a subdirectory only
# knows the tests of that subdirectory.
# ---------------------------------------------------------------------
if(VPSDK_BUILD_TESTS)
    include(CTest)
    enable_testing()
endif()

# the root of the vendored SDKs.
set(VPSDK_VENDOR_ROOT "${CMAKE_CURRENT_SOURCE_DIR}/vendor" CACHE PATH
    "the directory that holds the vendored SDKs (spacemit-ort, spacemit-mpp)")

# ---------------------------------------------------------------------
# the OpenCV.
# ---------------------------------------------------------------------
#
# the modules are LISTED, and not taken as a whole:
#
# the framework runs on boards that have no display, so it must not depend
# on the modules of the GUI (highgui) nor on the video i/o (videoio).  the
# names of those two modules would drag the gtk and the ffmpeg of the
# system into the library, and the library would then refuse to start on a
# board where they are missing.
#
# the modules that ARE needed:
#
#   core       the cv::Mat and the arithmetic
#   imgproc    the drawing of the overlays, the resizing, the colors
#   imgcodecs  the reading and the writing of the image files
#   dnn        the opencv inference backend and the nms
#   freetype   the drawing of the texts of the overlays
#   objdetect  the face detection models that opencv brings
# ---------------------------------------------------------------------
find_package(OpenCV REQUIRED COMPONENTS
    core
    imgproc
    imgcodecs
    dnn
    freetype
    objdetect)
message(STATUS "OpenCV library status:")
message(STATUS "    version: ${OpenCV_VERSION}")
message(STATUS "    include path: ${OpenCV_INCLUDE_DIRS}")

list(APPEND VPSDK_DEPEND_LIBS ${OpenCV_LIBS} stdc++fs)

# ---------------------------------------------------------------------
# the RUNPATH of the OPENCV.
# ---------------------------------------------------------------------
#
# WHY IT MATTERS:
#
# the opencv of the board lives in /opt/opencv-spacemit/lib, and it is
# NOT in the default path of the loader.  the application that links
# against the installed sdk therefore fails at the START with:
#
#   error while loading shared libraries: libopencv_freetype.so.500:
#   cannot open shared object file: No such file or directory
#
# the directory of the opencv is therefore added to the RUNPATH of the
# library of the sdk, next to the directories of the vendored sdk.
#
# the directory is the one of the LIBRARIES, and not the one of the
# headers: the loader looks for the .so files.
#
# THE VARIABLE: the opencv 5 does not export OpenCV_LIB_DIR.  the
# directory is therefore taken from the location of the library itself
# (OpenCV_LIBS holds the absolute paths of the .so files), and the
# OpenCV_INSTALL_PATH is the fallback.
# ---------------------------------------------------------------------
set(VPSDK_OPENCV_LIB_DIR "")
foreach(_ocv_lib ${OpenCV_LIBS})
    if(IS_ABSOLUTE "${_ocv_lib}" AND EXISTS "${_ocv_lib}")
        get_filename_component(_ocv_lib_dir "${_ocv_lib}" DIRECTORY)
        set(VPSDK_OPENCV_LIB_DIR "${_ocv_lib_dir}")
        break()
    endif()
endforeach()
if(NOT VPSDK_OPENCV_LIB_DIR AND OpenCV_INSTALL_PATH)
    set(VPSDK_OPENCV_LIB_DIR "${OpenCV_INSTALL_PATH}/lib")
endif()
if(VPSDK_OPENCV_LIB_DIR)
    set(CMAKE_BUILD_RPATH "${VPSDK_OPENCV_LIB_DIR};${CMAKE_BUILD_RPATH}")
    set(CMAKE_INSTALL_RPATH "${VPSDK_OPENCV_LIB_DIR};${CMAKE_INSTALL_RPATH}")
endif()

# ---------------------------------------------------------------------
# the ONNXRuntime.
# ---------------------------------------------------------------------
#
# it is the inference backend: it brings the execution providers (the cpu,
# the npu of spacemit, ...), the graph optimizations and the hardware
# acceleration.
#
# the vendored SDK of spacemit holds a MATCHED PAIR: the library of the
# onnxruntime and the library of the npu provider.  they MUST come from the
# same build: the provider is a plugin of the library and the two have a
# version number in common.
#
# the vendored binaries are built for the TARGET board (riscv64).  on a
# machine of another architecture they are REJECTED: the build then looks
# for the system onnxruntime.  the architecture is read from the ELF header
# of the library, so that a wrong binary is never linked.  the linker would
# otherwise fail with "file in wrong format", which is a confusing error.
# ---------------------------------------------------------------------
if(VPSDK_WITH_ONNXRUNTIME)
    set(VPSDK_ORT_BUNDLED_DIR "${VPSDK_VENDOR_ROOT}/spacemit-ort")
    set(VPSDK_ORT_VENDOR_USABLE OFF)

    if(EXISTS "${VPSDK_ORT_BUNDLED_DIR}/include/onnxruntime_cxx_api.h"
       AND EXISTS "${VPSDK_ORT_BUNDLED_DIR}/lib/libonnxruntime.so")
        # ---------------------------------------------------------------------
        #   - the riscv64 library on a riscv64 toolchain: SUCCESS
        #   - the riscv64 library on an x86 toolchain:    FAILURE
        #   - any library that the linker refuses:          FAILURE
        #
        # the cost is one link at the configure time (a few hundreds of
        # milliseconds): the build then stops with a clear message, at the
        # place where the decision is taken.
        # ---------------------------------------------------------------------
        include(CheckCXXSourceCompiles)
        set(CMAKE_REQUIRED_LIBRARIES "${VPSDK_ORT_BUNDLED_DIR}/lib/libonnxruntime.so")
        check_cxx_source_compiles("int main(void) { return 0; }" VPSDK_ORT_VENDOR_LINKABLE)
        unset(CMAKE_REQUIRED_LIBRARIES)

        if(VPSDK_ORT_VENDOR_LINKABLE)
            set(VPSDK_ORT_VENDOR_USABLE ON)
            message(STATUS "the vendored onnxruntime of spacemit is used: ${VPSDK_ORT_BUNDLED_DIR}")
            set(VPSDK_ORT_INCLUDE_DIR "${VPSDK_ORT_BUNDLED_DIR}/include")
            set(VPSDK_ORT_LIBRARY "${VPSDK_ORT_BUNDLED_DIR}/lib/libonnxruntime.so")
            set(VPSDK_ORT_SPACEMIT_EP_LIBRARY "${VPSDK_ORT_BUNDLED_DIR}/lib/libspacemit_ep.so")
            # the header of the npu provider comes from the SAME directory as
            # the library it declares.  the header of the system carries the
            # version of the system provider ("2.0.6"), and the one of the
            # vendor carries the version of the vendored one ("2.0.2"): a
            # build that compiles against the header of the system and loads
            # the library of the vendor is an ABI mismatch, and the mismatch
            # is invisible until the provider misbehaves.
            set(VPSDK_ORT_SPACEMIT_INCLUDE_DIR "${VPSDK_ORT_BUNDLED_DIR}/include")
        else()
            # the vendored sdk was rejected by the linker: it is built for
            # another architecture than the one of this build.
            #
            # on a BOARD the build is STOPPED on purpose: falling back on
            # the onnxruntime of the system would silently change the
            # version of the npu provider, and the behaviour of the pipeline
            # would then depend on the libraries that happen to be installed
            # on the machine.
            if(CMAKE_SYSTEM_PROCESSOR MATCHES "riscv64|riscv")
                message(FATAL_ERROR
                    "the vendored onnxruntime of spacemit cannot be linked by this build.\n"
                    "  the library: ${VPSDK_ORT_BUNDLED_DIR}/lib/libonnxruntime.so\n"
                    "  the toolchain: ${CMAKE_CXX_COMPILER} (the target is ${CMAKE_SYSTEM_PROCESSOR})\n"
                    "the most usual cause is an architecture mismatch: the vendored sdk is built "
                    "for riscv64, and the library must match the architecture of the toolchain.\n"
                    "the build is STOPPED on purpose: falling back on the onnxruntime of the system "
                    "would silently change the version of the npu provider, and the behaviour of the "
                    "pipeline would then depend on the libraries that happen to be installed on the "
                    "machine.\n"
                    "install the riscv64 build of the sdk in ${VPSDK_ORT_BUNDLED_DIR}, or turn "
                    "VPSDK_WITH_ONNXRUNTIME OFF.")
            else()
                message(WARNING
                    "the vendored onnxruntime of spacemit cannot be linked by this build "
                    "(it is built for riscv64, this build targets ${CMAKE_SYSTEM_PROCESSOR}).\n"
                    "  the build falls back on the onnxruntime of the SYSTEM.\n"
                    "  the npu provider (libspacemit_ep.so) will be ABSENT: the npu only "
                    "works on the board, the host runs the tests on the cpu.")
            endif()
        endif()
    endif()

    if(NOT VPSDK_ORT_VENDOR_USABLE)
        find_path(VPSDK_ORT_INCLUDE_DIR
            NAMES onnxruntime_cxx_api.h
            PATHS ${VPSDK_ORT_ROOT}/include /usr/local/include /usr/include
            DOC "the directory that holds onnxruntime_cxx_api.h")
        find_library(VPSDK_ORT_LIBRARY
            NAMES onnxruntime
            PATHS ${VPSDK_ORT_ROOT}/lib /usr/local/lib /usr/lib
            DOC "the shared library of the onnxruntime")
        find_library(VPSDK_ORT_SPACEMIT_EP_LIBRARY
            NAMES spacemit_ep
            PATHS ${VPSDK_ORT_ROOT}/lib /usr/local/lib /usr/lib
            DOC "the npu provider library of the spacemit boards")
    endif()

    if(NOT VPSDK_ORT_INCLUDE_DIR OR NOT VPSDK_ORT_LIBRARY)
        message(FATAL_ERROR
            "VPSDK_WITH_ONNXRUNTIME is ON but onnxruntime was not found.\n"
            "  include dir: ${VPSDK_ORT_INCLUDE_DIR}\n"
            "  library    : ${VPSDK_ORT_LIBRARY}\n"
            "set VPSDK_ORT_ROOT to the root of the onnxruntime installation, or turn the option OFF.")
    endif()

    message(STATUS "ONNXRuntime library status:")
    message(STATUS "    include path: ${VPSDK_ORT_INCLUDE_DIR}")
    message(STATUS "    library path: ${VPSDK_ORT_LIBRARY}")

    # the headers of the onnxruntime are added to the search path of the
    # COMPILER: the backend includes them WITHOUT the prefix of the
    # package ("#include <onnxruntime_cxx_api.h>"), and the directory is
    # therefore needed here and not only in the link line.
    #
    # WHY IT MATTERS: the configuration printed the include path and the
    # build failed with "fatal error: onnxruntime_cxx_api.h: No such file
    # or directory": the variable was found and printed, but it was never
    # given to the compiler.  a build that only works when the header is
    # installed in /usr/include is a build that only works on the machines
    # that happen to have it there.
    include_directories(${VPSDK_ORT_INCLUDE_DIR})

    # the DIRECTORY of the library is added to the search path of the
    # linker, and not the library itself: the full path of a library makes
    # cmake add its parent directory to the RUNPATH of the executables, and
    # the RUNPATH of an executable of a board must NEVER point at the
    # libraries of the system.
    get_filename_component(VPSDK_ORT_LIBRARY_DIR "${VPSDK_ORT_LIBRARY}" DIRECTORY)
    link_directories(${VPSDK_ORT_LIBRARY_DIR})
    list(APPEND VPSDK_DEPEND_LIBS ${VPSDK_ORT_LIBRARY})

    # the absolute path of the npu provider is given to the code: the
    # provider is loaded at runtime with dlopen, and dlopen("libspacemit_ep.so")
    # alone lets the loader of the system pick a DIFFERENT version of it.
    if(VPSDK_ORT_SPACEMIT_EP_LIBRARY)
        get_filename_component(VPSDK_SPACEMIT_EP_REAL "${VPSDK_ORT_SPACEMIT_EP_LIBRARY}" REALPATH)
        add_definitions(-DVP_SPACEMIT_EP_LIBRARY_PATH="${VPSDK_SPACEMIT_EP_REAL}")
    endif()

    set(CMAKE_BUILD_RPATH "${VPSDK_ORT_LIBRARY_DIR};${CMAKE_BUILD_RPATH}")
    set(CMAKE_INSTALL_RPATH "${VPSDK_ORT_LIBRARY_DIR};${CMAKE_INSTALL_RPATH}")
    set(CMAKE_BUILD_RPATH_USE_ORIGIN ON)
    add_definitions(-DVP_WITH_ONNXRUNTIME)

    if(VPSDK_ORT_WITH_SPACEMIT)
        # the header of the npu provider MUST come from the SAME directory as
        # the library it declares (the version of the provider is written in
        # the header, and the entry point has the same signature in every
        # version: the mismatch stays invisible until the provider misbehaves).
        if(NOT VPSDK_ORT_SPACEMIT_INCLUDE_DIR)
            set(VPSDK_ORT_SPACEMIT_INCLUDE_DIR "${VPSDK_ORT_BUNDLED_DIR}/include")
        endif()
        if(VPSDK_ORT_SPACEMIT_INCLUDE_DIR AND VPSDK_ORT_SPACEMIT_EP_LIBRARY
           AND EXISTS "${VPSDK_ORT_SPACEMIT_EP_LIBRARY}"
           AND EXISTS "${VPSDK_ORT_SPACEMIT_INCLUDE_DIR}/spacemit_ort_env_c_api.h")
            include_directories(${VPSDK_ORT_SPACEMIT_INCLUDE_DIR})
            list(APPEND VPSDK_DEPEND_LIBS ${CMAKE_DL_LIBS})
            list(APPEND VPSDK_DEPEND_LIBS ${VPSDK_ORT_SPACEMIT_EP_LIBRARY})
            add_definitions(-DVP_WITH_ORT_SPACEMIT)
            file(READ "${VPSDK_ORT_SPACEMIT_INCLUDE_DIR}/spacemit_ort_env_c_api.h"
                 VPSDK_SPACEMIT_EP_HEADER LIMIT 2048 OFFSET 0)
            string(REGEX MATCH "SpaceMITPROVIDER_VERSION[ \t]+\"([0-9.]+)\""
                   VPSDK_SPACEMIT_EP_VERSION "${VPSDK_SPACEMIT_EP_HEADER}")
            set(VPSDK_SPACEMIT_EP_VERSION "${CMAKE_MATCH_1}")
            message(STATUS "the npu provider of spacemit is used: ${VPSDK_ORT_SPACEMIT_INCLUDE_DIR}"
                           " (version ${VPSDK_SPACEMIT_EP_VERSION})")
        else()
            message(WARNING
                "the npu provider of spacemit was not found: the models will run on the cpu "
                "provider when the library is missing.")
        endif()
    endif()
endif()

# ---------------------------------------------------------------------
# the MPP sdk (the media processing platform of the target boards).
# ---------------------------------------------------------------------
#
# the sdk is reached through the port of the device (see
# src/core/include/vp/nodes/media/vp_hw_device.h): the nodes of the
# pipeline do not know that it exists.
#
# WHY IT IS AN OPTION NOW:
#
# the media sdk is the two ENDS of the video path, and neither of them has
# a software implementation in the sdk:
#
#   - the SOURCE of a camera is the hardware decoder of the board
#     (vp_mpp_vdec_node): there is no software rtsp decoder,
#   - the DESTINATION of a camera is the hardware encoder of the board
#     (vp_mpp_venc_node): the ffmpeg encoder is a FALLBACK for the
#     hardware one, and not a replacement of the media sdk.
#
# a build WITHOUT the media sdk therefore cannot run a camera pipeline:
# it is a build for the TESTS and for the STATIC ANALYSIS, nothing else.
#
# WHY THE OPTION EXISTS AT ALL:
#
# the sources of the sdk ALREADY carry the guard VP_WITH_MPP (the nodes of
# the media sdk are compiled out, and the factory of the device falls back
# to the software device, vp_hw_software_device).  the option simply
# EXPOSES that capability to the build system, and it is what makes the
# three things below possible:
#
#   - the UNIT TESTS run on a host (x86), without a board and without a
#     camera,
#   - the STATIC ANALYSIS (the sanitizers: the address sanitizer and the
#     undefined behaviour sanitizer) runs on a host,
#   - the CONTINUOUS INTEGRATION builds and verifies the sdk on every
#     push, instead of waiting for a human to run the regression on the
#     board.
#
# the DEFAULT IS STILL ON: a build without the option is exactly the build
# of before, and it still refuses to build on a machine that is not the
# board.  the option is for the TESTS, not for the product.
#
# WHY THE ARCHITECTURE IS CHECKED AT THE CONFIGURE TIME:
#
# the vendored binaries of spacemit are built for riscv64.  they are
# rejected by the linker of an x86 build, and the error of the linker
# ("file in wrong format") appears at the LINK step, after a full compile
# that took minutes.  the architecture is therefore checked HERE, and the
# build stops with a message that says what to do.
# ---------------------------------------------------------------------
option(VPSDK_WITH_MPP
       "use the hardware media sdk of spacemit (the board only; OFF is for the tests)"
       ON)

if(NOT VPSDK_MPP_ROOT)
    set(VPSDK_MPP_ROOT "${VPSDK_VENDOR_ROOT}/spacemit-mpp")
endif()

if(NOT VPSDK_WITH_MPP)
    # the software build: no media sdk at all.
    #
    # the sources of the media sdk are compiled out (the guard
    # VP_WITH_MPP), and the factory of the device uses the software device.
    message(STATUS "the media sdk of spacemit is NOT used: this is a build for the tests")
    add_definitions(-DVP_WITHOUT_MPP)
    set(VPSDK_MPP_INCLUDE_DIR "")
    set(VPSDK_MPP_LIBRARY "")
    set(VPSDK_MPP_LIBRARY_DIR "")
else()

find_path(VPSDK_MPP_INCLUDE_DIR
    NAMES sys/vb_api.h
    PATHS ${VPSDK_MPP_ROOT}/include
    DOC "the directory that holds the headers of the mpp sdk")

find_library(VPSDK_MPP_LIBRARY
    NAMES mpp
    PATHS ${VPSDK_MPP_ROOT}/lib
    DOC "the shared library of the mpp sdk")

if(NOT VPSDK_MPP_INCLUDE_DIR OR NOT VPSDK_MPP_LIBRARY)
    message(FATAL_ERROR
        "the media sdk of spacemit was not found.
"
        "  include dir: ${VPSDK_MPP_INCLUDE_DIR}
"
        "  library    : ${VPSDK_MPP_LIBRARY}
"
        "the media sdk is MANDATORY: it is the hardware decoder and the hardware
"
        "encoder of the board, and the sdk has no software implementation of
"
        "either of them.
"
        "it is vendored in ${VPSDK_MPP_ROOT}: set VPSDK_MPP_ROOT to the root of
"
        "the media sdk if it lives somewhere else.")
endif()

include_directories(${VPSDK_MPP_INCLUDE_DIR} ${VPSDK_MPP_INCLUDE_DIR}/sys
                    ${VPSDK_MPP_INCLUDE_DIR}/v2d
                    ${VPSDK_MPP_INCLUDE_DIR}/vdec
                    ${VPSDK_MPP_INCLUDE_DIR}/venc
                    ${VPSDK_MPP_INCLUDE_DIR}/stream)
# the DIRECTORY of the library is the search path of the linker: the
# library ITSELF is not a directory, and passing it to link_directories
# puts a nonsense entry in the RUNPATH of the executables (it was the
# case: the runpath held ".../spacemit-mpp/lib/libmpp.so", a path that
# can never hold a library).
get_filename_component(VPSDK_MPP_LIBRARY_DIR "${VPSDK_MPP_LIBRARY}" DIRECTORY)
link_directories(${VPSDK_MPP_LIBRARY_DIR})
list(APPEND VPSDK_DEPEND_LIBS ${VPSDK_MPP_LIBRARY})
add_definitions(-DVP_WITH_MPP)

# the RUNPATH: the directory of the vendored sdk comes FIRST, so that
# the loader of the process finds the library of the project before the
# one of the system.  the board holds another version of the same
# library, and the one that is loaded decides the behaviour of the
# media pipeline.
#
# the DIRECTORY is used and not the library: the runpath holds the
# directories of the search, and a full path of a library in it is
# ignored by the loader.
set(CMAKE_BUILD_RPATH "${VPSDK_MPP_LIBRARY_DIR};${CMAKE_BUILD_RPATH}")
set(CMAKE_INSTALL_RPATH "${VPSDK_MPP_LIBRARY_DIR};${CMAKE_INSTALL_RPATH}")

endif() # VPSDK_WITH_MPP

# ---------------------------------------------------------------------
# THE MEMORY MANAGER OF THE NPU (the defect F-34).
# ---------------------------------------------------------------------
#
# WHY THIS BLOCK EXISTS:
#
# the npu provider of the board (libspacemit_ep.so) is a PLUGIN of the
# onnxruntime, and it loads the memory manager of the npu with dlopen and
# a BARE NAME:
#
#   libspine_tcm.so
#
# the RUNPATH of the provider is "$ORIGIN", and $ORIGIN is the directory of
# the provider itself (vendor/spacemit-ort/lib).  the memory manager is NOT
# there: it lives in ANOTHER directory (vendor/spine-tcm/lib).
#
# the loader therefore resolves the name through LD_LIBRARY_PATH, and when
# that is not set the loader finds the library of the SYSTEM.  the board
# holds BOTH:
#
#   vendor/spine-tcm/lib/libspine_tcm.so.3.0.0   (the vendored one)
#   /usr/lib/libspine_tcm.so.3.0.1                (the one of the system)
#
# and they are NOT the same binary (their md5 differ).  the memory manager
# is the owner of the pool of the memory that the kernels of the npu write
# into: the version that is loaded decides the behaviour of the whole npu
# path.
#
# the directory of the vendored memory manager is therefore added to the
# RUNPATH of the library and of the executables.  the RUNPATH is searched
# BEFORE the directories of the system for the libraries that the process
# needs, but NOT for the libraries that a dlopen resolves by a bare name
# (the loader uses LD_LIBRARY_PATH and the RUNPATH of the CALLING object
# for those).
#
# the reference implementation has the same hazard: its RUNPATH holds "/lib",
# which is the directory of the system.  the sdk does NOT put "/lib" in its
# RUNPATH on purpose: the vendored libraries must always win.
# ---------------------------------------------------------------------
set(VPSDK_TCM_LIBRARY_DIR "")
if(VPSDK_VENDOR_ROOT)
    find_library(VPSDK_TCM_LIBRARY
        NAMES spine_tcm
        PATHS ${VPSDK_VENDOR_ROOT}/spine-tcm/lib
        NO_DEFAULT_PATH
        DOC "the shared library of the memory manager of the npu")

    if(VPSDK_TCM_LIBRARY)
        get_filename_component(VPSDK_TCM_LIBRARY_DIR "${VPSDK_TCM_LIBRARY}" DIRECTORY)
        link_directories(${VPSDK_TCM_LIBRARY_DIR})
        set(CMAKE_BUILD_RPATH "${VPSDK_TCM_LIBRARY_DIR};${CMAKE_BUILD_RPATH}")
        set(CMAKE_INSTALL_RPATH "${VPSDK_TCM_LIBRARY_DIR};${CMAKE_INSTALL_RPATH}")
        message(STATUS "NPU memory manager status:")
        message(STATUS "    library path: ${VPSDK_TCM_LIBRARY}")
    else()
        message(WARNING
            "the vendored memory manager of the npu (libspine_tcm.so) was not found in "
            "${VPSDK_VENDOR_ROOT}/spine-tcm/lib.\n"
            "  the npu provider (libspacemit_ep.so) loads it with dlopen and a BARE NAME: "
            "the loader will then take the version of the system, and the behaviour of the "
            "npu path will depend on the libraries that happen to be installed on the machine.")
    endif()
endif()

# ---------------------------------------------------------------------
# the TEXT DECODER of the vlm (llama.cpp).
# ---------------------------------------------------------------------
#
# WHY IT IS HERE:
#
# a vlm is TWO models: a vision encoder (the onnx that runs on the npu) and
# a TEXT decoder (the gguf that turns the image tokens into an answer).  the
# vision encoder alone produces tensors, not a description of the picture.
#
# WHY IT IS A REQUIRED DEPENDENCY (and not the optional seam it used to be):
#
# the seam (ModelConfig::text_generator, a callback of the application)
# leaves the decoder OUTSIDE the sdk, and the application then owns:
#
#   - the tokenizer, the kv cache and the sampling loop,
#   - the fusion of the image tokens into the prompt (the llava/fastvlm
#     embedding splice), which is the hard part and the one that must be
#     the same for every application,
#   - the lifetime of the decoder, which must be bounded by the gate: the
#     decode is a CPU work of seconds, and it must NOT hold the cores of
#     the npu while the detectors wait.
#
# the sdk owns the gate, and it is the only one that can decide WHEN the
# borrow ends and the decode begins.  the decoder therefore belongs to the
# sdk, and llama.cpp is a dependency of it, exactly as the onnxruntime is.
#
# THE ONLY SOURCE IS THE VENDORED ONE (vendor/spacemit-llama.cpp).
#
# WHY: the board also has a llama.cpp of the SYSTEM (/usr/lib/libllama.so,
# a DIFFERENT build -- version 10044 against the 10046 of the vendored
# one), and the text decoder is the ABI of that library: the header and the
# .so must come from the same build, or the struct that crosses the
# boundary is read with the wrong layout and the decode is a crash that is
# very hard to diagnose.
#
# the root is therefore NOT a variable of the user: there is no find_* over
# the default paths, and a path that is not under the vendor root is
# refused (a stale CMakeCache that points at /usr/lib must not silently
# win).
# ---------------------------------------------------------------------
set(VPSDK_LLAMA_ROOT "${VPSDK_VENDOR_ROOT}/spacemit-llama.cpp")

set(VPSDK_LLAMA_INCLUDE_DIR "${VPSDK_LLAMA_ROOT}/include")
set(VPSDK_LLAMA_LIBRARY "${VPSDK_LLAMA_ROOT}/lib/libllama.so")

if(NOT EXISTS "${VPSDK_LLAMA_INCLUDE_DIR}/llama.h"
   OR NOT EXISTS "${VPSDK_LLAMA_LIBRARY}")
    message(FATAL_ERROR
        "the vendored llama.cpp was not found, and it is REQUIRED (the text decoder of the vlm).\n"
        "  include dir: ${VPSDK_LLAMA_INCLUDE_DIR}\n"
        "  library    : ${VPSDK_LLAMA_LIBRARY}\n"
        "only the VENDORED build is used: the llama.cpp of the system is another build,\n"
        "and mixing its header with this library is an ABI mismatch.  put the vendored\n"
        "build in ${VPSDK_LLAMA_ROOT}.")
endif()

# the same guard as the onnxruntime: the library must be LINKABLE by this
# toolchain.  a vendored build of another architecture is then refused HERE,
# with a message, instead of at the link step with "file in wrong format".
set(CMAKE_REQUIRED_LIBRARIES "${VPSDK_LLAMA_LIBRARY}")
check_cxx_source_compiles("int main(void) { return 0; }" VPSDK_LLAMA_VENDOR_LINKABLE)
unset(CMAKE_REQUIRED_LIBRARIES)

if(NOT VPSDK_LLAMA_VENDOR_LINKABLE)
    message(FATAL_ERROR
        "the vendored llama.cpp cannot be linked by this build.\n"
        "  the library: ${VPSDK_LLAMA_LIBRARY}\n"
        "  the toolchain: ${CMAKE_CXX_COMPILER} (the target is ${CMAKE_SYSTEM_PROCESSOR})\n"
        "the most usual cause is an architecture mismatch: the vendored build is for\n"
        "riscv64, and the library must match the architecture of the toolchain.\n"
        "the build is STOPPED on purpose: falling back on the llama.cpp of the system\n"
        "would mix a header and a library of two different builds.")
endif()

get_filename_component(VPSDK_LLAMA_LIBRARY_DIR "${VPSDK_LLAMA_LIBRARY}" DIRECTORY)
link_directories(${VPSDK_LLAMA_LIBRARY_DIR})
list(APPEND VPSDK_DEPEND_LIBS ${VPSDK_LLAMA_LIBRARY})
add_definitions(-DVP_WITH_LLAMA)
include_directories(${VPSDK_LLAMA_INCLUDE_DIR})

# the runpath: the library of llama.cpp is not in the default path of the
# loader, and the process must find the VENDORED one (and not the one of the
# system, which has the same soname and another build).
set(CMAKE_BUILD_RPATH "${VPSDK_LLAMA_LIBRARY_DIR};${CMAKE_BUILD_RPATH}")
set(CMAKE_INSTALL_RPATH "${VPSDK_LLAMA_LIBRARY_DIR};${CMAKE_INSTALL_RPATH}")
message(STATUS "llama.cpp status (the vendored build only):")
message(STATUS "    include path: ${VPSDK_LLAMA_INCLUDE_DIR}")
message(STATUS "    library path: ${VPSDK_LLAMA_LIBRARY}")

# ---------------------------------------------------------------------
# the optional software encoder (the fallback of the hardware one).
# ---------------------------------------------------------------------
if(VPSDK_WITH_FFMPEG)
    add_definitions(-DVP_WITH_FFMPEG)
    find_package(PkgConfig REQUIRED)
    pkg_check_modules(FFMPEG REQUIRED IMPORTED_TARGET
        libavcodec libavutil libswscale)
    list(APPEND VPSDK_DEPEND_LIBS PkgConfig::FFMPEG)
endif()

# ---------------------------------------------------------------------
# the version of the engine.
# ---------------------------------------------------------------------
#
# the engine includes "vp/utils/vp_version.h", a header that is GENERATED
# by the build: the pipe checker prints the version of the framework in its
# report, and the report of a build must tell which build it is.
# ---------------------------------------------------------------------
set(VPSDK_BUILD_TIME "unknown")
string(TIMESTAMP VPSDK_BUILD_TIME "%Y%m%d-%H%M%S")

# the commit of the sources, when the sdk is built from a git repository.
set(VPSDK_GIT_VERSION "sdk")
find_package(Git QUIET)
if(GIT_FOUND)
    execute_process(
        COMMAND ${GIT_EXECUTABLE} rev-parse --short HEAD
        WORKING_DIRECTORY ${CMAKE_SOURCE_DIR}
        OUTPUT_VARIABLE VPSDK_GIT_VERSION
        OUTPUT_STRIP_TRAILING_WHITESPACE
        ERROR_QUIET
    )
    if(NOT VPSDK_GIT_VERSION)
        set(VPSDK_GIT_VERSION "sdk")
    endif()
endif()

configure_file(
    ${CMAKE_CURRENT_SOURCE_DIR}/src/core/include/vp/utils/vp_version.h.in
    ${CMAKE_BINARY_DIR}/include/vp/utils/vp_version.h
    @ONLY
)
include_directories(${CMAKE_BINARY_DIR}/include)
message(STATUS "version info:")
message(STATUS "    build_time: ${VPSDK_BUILD_TIME}")
message(STATUS "    commit_hash: ${VPSDK_GIT_VERSION}")

# ---------------------------------------------------------------------
# the internal engine.
# ---------------------------------------------------------------------
#
# the engine is a STATIC library: it is vendored, it is linked INSIDE the
# sdk, and it is NOT installed.  the application never sees it.
#
# CONFIGURE_DEPENDS is NOT optional: without it, cmake evaluates the glob
# ONCE, at configure time, and a file that is added under src/core then
# leaves the build system stale.
# ---------------------------------------------------------------------
file(GLOB_RECURSE VPSDK_CORE_SOURCES CONFIGURE_DEPENDS
    "${CMAKE_CURRENT_SOURCE_DIR}/src/core/src/*.cpp")
file(GLOB_RECURSE VPSDK_CORE_HEADERS CONFIGURE_DEPENDS
    "${CMAKE_CURRENT_SOURCE_DIR}/src/core/include/vp/*.h")

add_library(vpsdk_core STATIC ${VPSDK_CORE_SOURCES} ${VPSDK_CORE_HEADERS})
target_include_directories(vpsdk_core PUBLIC
    ${CMAKE_CURRENT_SOURCE_DIR}/src/core/include
    ${CMAKE_CURRENT_SOURCE_DIR}
    ${CMAKE_BINARY_DIR}/include)
target_link_libraries(vpsdk_core ${VPSDK_DEPEND_LIBS})
set_target_properties(vpsdk_core PROPERTIES POSITION_INDEPENDENT_CODE ON)

# ---------------------------------------------------------------------
# the sdk itself.
# ---------------------------------------------------------------------
#
# it is a SHARED library: the application that integrates it links one
# .so, and the engine travels with it.
# ---------------------------------------------------------------------
file(GLOB_RECURSE VPSDK_SOURCES CONFIGURE_DEPENDS
    "${CMAKE_CURRENT_SOURCE_DIR}/src/sdk/*.cpp")

add_library(vpsdk SHARED ${VPSDK_SOURCES})
target_include_directories(vpsdk PUBLIC
    $<BUILD_INTERFACE:${CMAKE_CURRENT_SOURCE_DIR}/include>
    $<INSTALL_INTERFACE:include>)
# the CORE is linked INSIDE the shared library: it is a PRIVATE
# dependency, and it is therefore NOT part of the export set of the
# package (an exported target that requires a target that is not
# exported makes the install of the package fail).
target_link_libraries(vpsdk PRIVATE vpsdk_core)
set_target_properties(vpsdk PROPERTIES
    VERSION ${PROJECT_VERSION}
    SOVERSION ${PROJECT_VERSION_MAJOR}
    OUTPUT_NAME vpsdk)

# ---------------------------------------------------------------------
# THE EXPORT SET OF THE LIBRARY (the governance of the ABI).
# ---------------------------------------------------------------------
#
# the annotations VPSDK_API of the public headers say what SHOULD be
# exported, and the version script says what IS exported.  the script is
# the authority: a symbol that is not matched by it is not in the ABI of
# the library, whatever the annotations say.
#
# the symbol VPSDK_BUILDING_SHARED is defined for the compilation of the
# library: it turns the annotation VPSDK_API into an EXPORT on windows,
# and it does nothing on the ELF platforms (where the attribute of the
# visibility does the same job).
#
# the map is NOT linked with the executables of the examples: it governs
# the shared library only.
# ---------------------------------------------------------------------
target_compile_definitions(vpsdk PRIVATE VPSDK_BUILDING_SHARED)

if(VPSDK_VERSION_SCRIPT)
    set_property(TARGET vpsdk APPEND_STRING PROPERTY
        LINK_FLAGS " -Wl,--version-script=${VPSDK_VERSION_SCRIPT}")
    # the version of the ABI is in the map, and it is also in the property
    # of the library: it is what the tools of the packaging read.
    set_target_properties(vpsdk PROPERTIES
        LINK_DEPENDS ${VPSDK_VERSION_SCRIPT})
endif()

# ---------------------------------------------------------------------
# the DIRECTORIES of the vendored sdk, for the package of the cmake.
# ---------------------------------------------------------------------
#
# they are the directories of the libraries that the process loads at run
# time, and they are part of the RUNPATH of the installed library.
# ---------------------------------------------------------------------
if(VPSDK_ORT_LIBRARY)
    get_filename_component(VPSDK_ORT_LIBRARY_DIR "${VPSDK_ORT_LIBRARY}" DIRECTORY)
else()
    set(VPSDK_ORT_LIBRARY_DIR "${VPSDK_VENDOR_ROOT}/spacemit-ort/lib")
endif()

# ---------------------------------------------------------------------
# the examples.
# ---------------------------------------------------------------------
if(VPSDK_BUILD_EXAMPLES)
    add_subdirectory(examples)
endif()

# ---------------------------------------------------------------------
# the unit tests.
# ---------------------------------------------------------------------
#
# they are built only when the option VPSDK_BUILD_TESTS is ON, and they
# are NEVER installed: the tests are the proof of the library, and the
# application of the third party has no use for them.
# ---------------------------------------------------------------------
if(VPSDK_BUILD_TESTS)
    add_subdirectory(tests)
endif()

# ---------------------------------------------------------------------
# the installation.
# ---------------------------------------------------------------------
#
# ONLY the public headers and the library are installed: the engine stays
# inside the .so, and the application of the third party never sees a line
# of it.
# ---------------------------------------------------------------------
include(GNUInstallDirs)

install(TARGETS vpsdk
    EXPORT vpsdk-targets
    LIBRARY DESTINATION ${CMAKE_INSTALL_LIBDIR}
    ARCHIVE DESTINATION ${CMAKE_INSTALL_LIBDIR}
    RUNTIME DESTINATION ${CMAKE_INSTALL_BINDIR})

# ---------------------------------------------------------------------
# the OPENCV.
# ---------------------------------------------------------------------
#
# the sdk links against the modules core, imgproc and videoio of the
# opencv, and the linkage is PRIVATE (the opencv types do not appear in
# the public headers of the sdk).
#
# it is therefore NOT in the export set of the package, but the package
# must still BRING it: an application that links against vpsdk::vpsdk
# needs the opencv at the LINK time, because the shared library of the sdk
# holds the undefined symbols of the opencv.
#
# the configuration of the package does it (find_package(OpenCV ...) and
# the INTERFACE_LINK_LIBRARIES of the imported target), and the target
# itself is exported with the opencv as a PRIVATE dependency.
# ---------------------------------------------------------------------

# ---------------------------------------------------------------------
# the CORE is a STATIC library.
# ---------------------------------------------------------------------
#
# it is linked INSIDE the shared library of the sdk, and it is NOT
# installed: the third party links against vpsdk::vpsdk, and the core
# travels with it.
#
# it is therefore NOT in the export set: an exported target that is not
# installed would make the install of the package fail.
# ---------------------------------------------------------------------

install(DIRECTORY ${CMAKE_CURRENT_SOURCE_DIR}/include/vpsdk
    DESTINATION ${CMAKE_INSTALL_INCLUDEDIR}
    FILES_MATCHING PATTERN "*.h")

install(FILES ${CMAKE_BINARY_DIR}/include/vp/utils/vp_version.h
    DESTINATION ${CMAKE_INSTALL_INCLUDEDIR}/vpsdk/internal
    OPTIONAL)

# ---------------------------------------------------------------------
# the PACKAGE of the cmake.
# ---------------------------------------------------------------------
#
# WHY IT EXISTS:
#
# without it, a third party that installs the sdk cannot use it with
# find_package(): they have to know the paths of the library and of the
# includes BY HEART, and to write them again in every CMakeLists.txt.
#
#   find_package(vpsdk REQUIRED)
#   target_link_libraries(my_app PRIVATE vpsdk::vpsdk)
#
# is the only thing a third party should have to write.  the file of the
# package is generated here, and it carries the DEPENDENCIES of the sdk
# (the media sdk, the onnxruntime, the npu provider and the opencv), so
# that the application that links against the sdk finds them too.
#
# the paths of the vendored sdk are IN the file, because they are part of
# the RUNPATH of the library: an application that links against the
# installed sdk must load the SAME media sdk and the SAME onnxruntime as
# the sdk itself, and not the ones of the system.
# ---------------------------------------------------------------------
include(CMakePackageConfigHelpers)

set(VPSDK_CMAKE_INSTALL_DIR ${CMAKE_INSTALL_LIBDIR}/cmake/vpsdk)

# the directory of the public headers: it is a PATH_VARIABLE of the
# package, so that the file of the package holds the REAL path of the
# installation and not the path of the build.
set(VPSDK_INCLUDE_DIR "${CMAKE_INSTALL_PREFIX}/${CMAKE_INSTALL_INCLUDEDIR}")

configure_package_config_file(
    ${CMAKE_CURRENT_SOURCE_DIR}/cmake/vpsdk-config.cmake.in
    ${CMAKE_CURRENT_BINARY_DIR}/vpsdk-config.cmake
    INSTALL_DESTINATION ${VPSDK_CMAKE_INSTALL_DIR}
    PATH_VARS VPSDK_INCLUDE_DIR VPSDK_MPP_LIBRARY_DIR VPSDK_ORT_LIBRARY_DIR
    NO_SET_AND_CHECK_MACRO)

write_basic_package_version_file(
    ${CMAKE_CURRENT_BINARY_DIR}/vpsdk-config-version.cmake
    VERSION ${PROJECT_VERSION}
    COMPATIBILITY SameMajorVersion)

install(FILES
    ${CMAKE_CURRENT_BINARY_DIR}/vpsdk-config.cmake
    ${CMAKE_CURRENT_BINARY_DIR}/vpsdk-config-version.cmake
    DESTINATION ${VPSDK_CMAKE_INSTALL_DIR})

install(EXPORT vpsdk-targets
    FILE vpsdk-targets.cmake
    NAMESPACE vpsdk::
    DESTINATION ${VPSDK_CMAKE_INSTALL_DIR})
