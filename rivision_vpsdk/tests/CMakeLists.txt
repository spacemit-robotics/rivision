# ---------------------------------------------------------------------
# the unit tests of the sdk.
# ---------------------------------------------------------------------
#
# WHY THE TESTS LIVE IN THEIR OWN DIRECTORY:
#
# the tests are NOT part of the library: they are the proof that the
# library behaves as it claims.  they are built only when
# VPSDK_BUILD_TESTS is ON, and they are never installed.
#
# WHAT IS TESTED:
#
# the tests cover the PURE LOGIC of the sdk: the modules that take a
# value and return a value, with no hardware and no network.  they are
# the modules where a regression is silent and where a bug is expensive:
#
#   - the nal units of the annex b (the split, the key frames, the
#     parameter sets, the conversion to and from the avcc),
#   - the messages of the rtsp (the url, the requests, the responses, the
#     transport header, the sdp),
#   - the tracker of the objects (the ids, the stability, the
#     expiration, the fan-out),
#   - the builder of the input tensor of a network (the bit for bit
#     identity with cv::dnn::blobFromImages),
#   - the utilities (the format of the strings, the padding, the base64),
#   - the synchronisation primitives (the queue, the gate, the semaphore),
#   - the VALIDATION of the configuration of the pipeline, which is the
#     contract that the public api of the sdk promises to the application.
#
# WHY GOOGLETEST:
#
# it is the standard: it is available on every distribution, it is
# vendored here, and it does not impose a dependency on the library
# itself (the tests are the only thing that links it).
# ---------------------------------------------------------------------

option(VPSDK_BUILD_TESTS "build the unit tests of the sdk?" OFF)

if(NOT VPSDK_BUILD_TESTS)
    return()
endif()

include(CTest)
enable_testing()
# ---------------------------------------------------------------------
# THE FRAMEWORK OF THE TESTS.
# ---------------------------------------------------------------------
#
# the framework is VENDORED in the tree (vendor/googletest), trimmed to
# what the sdk uses: the gtest itself, and NOT the gmock (the sdk has
# no mock), and NOT the samples, the ci and the documentation.
#
# WHY IT IS VENDORED AND NOT FETCHED:
#
# the board runner has NO network, and the build of the sdk must work
# OFFLINE: a build that needs to reach github.com is a build that
# breaks the day github is unreachable (and the sdk is built on a
# machine of the lab, in a network that is not always up).
#
# the version is pinned (v1.15.2) and the notice of the licence of the
# framework is kept in vendor/googletest/LICENSE: the framework is a
# BSD-3-Clause project, and its redistribution requires the notice.
#
# the system package is used when it is there (find_package below), and
# the vendored copy is the fallback: the version of the system is not
# under the control of the sdk, and the tests must be reproducible.
# ---------------------------------------------------------------------
set(VPSDK_GTEST_VENDOR_DIR "${PROJECT_SOURCE_DIR}/vendor/googletest")

find_package(GTest QUIET)

if(NOT GTest_FOUND AND NOT TARGET gtest)
    if(EXISTS "${VPSDK_GTEST_VENDOR_DIR}/CMakeLists.txt")
        message(STATUS "the tests use the vendored googletest: ${VPSDK_GTEST_VENDOR_DIR}")
        # the tests are the only thing that needs the framework, and the
        # framework brings its own warnings: they are turned off here,
        # and NOT in the sdk itself.
        set(gtest_force_shared_crt ON CACHE BOOL "" FORCE)
        set(INSTALL_GTEST OFF CACHE BOOL "" FORCE)
        set(BUILD_GMOCK OFF CACHE BOOL "" FORCE)
        add_subdirectory("${VPSDK_GTEST_VENDOR_DIR}" "${CMAKE_BINARY_DIR}/_deps/googletest" EXCLUDE_FROM_ALL)
    else()
        message(FATAL_ERROR
            "the tests need googletest and it was not found.\n"
            "  install it (the package libgtest-dev on debian), or\n"
            "  put it in ${VPSDK_GTEST_VENDOR_DIR}.")
    endif()
endif()

# the tests of the core (the modules of src/core).
# ---------------------------------------------------------------------
add_subdirectory(unit)

# ---------------------------------------------------------------------
# the tests of the PUBLIC API of the sdk (the contract with the
# application).
# ---------------------------------------------------------------------
if(VPSDK_BUILD_EXAMPLES)
    add_subdirectory(api)
endif()
