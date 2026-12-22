# ---------------------------------------------------------------------
# the unit tests of the core.
# ---------------------------------------------------------------------
#
# they are built against the CORE of the sdk (the static library), not
# against the shared one: the tests are white box, they need the internal
# headers, and they must not depend on the export set of the package.
# ---------------------------------------------------------------------

set(VPSDK_UNIT_TESTS
    test_media_nal
    test_rtsp_message
    test_rtsp_au_bound
    test_gop_deadline
    test_lean_tracker
    test_yolov8_decode
    test_blob_builder
    test_utils
    test_rate_controller
    test_sync_primitives
    test_buffer_namespace
    test_text_decoder)

foreach(test_name ${VPSDK_UNIT_TESTS})
    add_executable(${test_name} ${test_name}.cpp)
    target_link_libraries(${test_name} PRIVATE vpsdk_core gtest gtest_main)
    target_include_directories(${test_name} PRIVATE
        ${CMAKE_SOURCE_DIR}/src/core/include)
    set_target_properties(${test_name} PROPERTIES
        RUNTIME_OUTPUT_DIRECTORY ${CMAKE_BINARY_DIR}/bin)

    # the tests are built with the same warnings as the library: a test
    # that does not compile cleanly hides a defect of the toolchain.
    target_compile_options(${test_name} PRIVATE -Wall -Wextra)

    add_test(NAME unit.${test_name} COMMAND ${test_name})
    set_tests_properties(unit.${test_name} PROPERTIES
        TIMEOUT 120
        LABELS "unit")
endforeach()

# ---------------------------------------------------------------------
# test_core_gate: the gate of the npu cores.
#
# it is NOT in the list above: it has its own main() and it needs no gtest.
# The invariants it pins (the reference counted borrow, the bounded lease,
# the admission by priority) are checked by plain assertions and the exit
# code, so it can also be built by hand on a board where gtest is absent.
# ---------------------------------------------------------------------
add_executable(test_core_gate test_core_gate.cpp)
target_link_libraries(test_core_gate PRIVATE vpsdk_core)
target_include_directories(test_core_gate PRIVATE
    ${CMAKE_SOURCE_DIR}/src/core/include)
set_target_properties(test_core_gate PROPERTIES
    RUNTIME_OUTPUT_DIRECTORY ${CMAKE_BINARY_DIR}/bin)
target_compile_options(test_core_gate PRIVATE -Wall -Wextra)
add_test(NAME unit.test_core_gate COMMAND test_core_gate)
set_tests_properties(unit.test_core_gate PROPERTIES
    TIMEOUT 120
    LABELS "unit")
