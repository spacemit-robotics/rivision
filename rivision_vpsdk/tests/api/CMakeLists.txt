# ---------------------------------------------------------------------
# the tests of the PUBLIC API of the sdk.
# ---------------------------------------------------------------------
#
# they link against the SHARED library (the one that the application of
# the third party links): they check the contract as the application sees
# it, including the export set of the package.
# ---------------------------------------------------------------------

set(VPSDK_API_TESTS
    test_api_validation
    test_embedding)

foreach(test_name ${VPSDK_API_TESTS})
    add_executable(${test_name} ${test_name}.cpp)
    target_link_libraries(${test_name} PRIVATE vpsdk gtest gtest_main)
    set_target_properties(${test_name} PROPERTIES
        RUNTIME_OUTPUT_DIRECTORY ${CMAKE_BINARY_DIR}/bin)
    target_compile_options(${test_name} PRIVATE -Wall -Wextra)

    add_test(NAME api.${test_name} COMMAND ${test_name})
    # the working directory is the SOURCE root: the configuration of the
    # tests names the models with a RELATIVE path ("models/model_zoo/..."),
    # and the build directory has no models.  running them from the build
    # tree made every test that builds a pipeline fail with "the model file
    # does not exist", which is a failure of the harness and not of the sdk.
    set_tests_properties(api.${test_name} PROPERTIES
        TIMEOUT 120
        WORKING_DIRECTORY ${PROJECT_SOURCE_DIR}
        LABELS "api")
endforeach()

# ---------------------------------------------------------------------
# THE TEST OF THE GOVERNANCE OF THE SYMBOLS.
# ---------------------------------------------------------------------
#
# it reads the dynamic symbol table of the shared library, and it needs
# its path: the path is given through the environment of the test.
#
# it is in its OWN target (and not in the loop above) because it needs
# the environment of the test, and because it does not use the public
# api: it only reads the library.
#
# the test is SKIPPED when the path is not set (a test that is run by
# hand, outside of ctest), and it FAILS when the library exports a symbol
# of the engine.
# ---------------------------------------------------------------------
add_executable(test_abi_visibility test_abi_visibility.cpp)
target_link_libraries(test_abi_visibility PRIVATE gtest gtest_main)
set_target_properties(test_abi_visibility PROPERTIES
    RUNTIME_OUTPUT_DIRECTORY ${CMAKE_BINARY_DIR}/bin)
target_compile_options(test_abi_visibility PRIVATE -Wall -Wextra)

add_test(NAME api.abi_visibility
    COMMAND test_abi_visibility
    WORKING_DIRECTORY ${CMAKE_BINARY_DIR})
set_tests_properties(api.abi_visibility PROPERTIES
    ENVIRONMENT "VPSDK_ABI_LIBRARY=${CMAKE_BINARY_DIR}/libs/libvpsdk.so"
    TIMEOUT 120
    LABELS "api")
