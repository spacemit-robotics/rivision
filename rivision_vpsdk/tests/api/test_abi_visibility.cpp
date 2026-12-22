/*
* ############################################################################
* test_abi_visibility.cpp
*
* THE TEST OF THE GOVERNANCE OF THE SYMBOLS (the task 4.1).
*
* ############################################################################
* WHY THIS TEST EXISTS:
*
* the sdk embeds the whole engine, and the shared library of the sdk is
* linked with the application of the third party.  every symbol that the
* library exports is part of its ABI, whether the sdk wanted it or not.
*
* before the fix, the library exported 1725 symbols and only 50 of them
* belonged to the public api.  the other 1675 were the internal symbols
* of the engine (vp_objects::, vp_nodes::, vp_utils::, vp_media::, ...),
* and they were a REAL hazard: the framework that embeds the sdk exports
* the VERY SAME symbols, and the loader resolves the internal calls of
* the sdk to the symbols of the OTHER library when the two are loaded in
* the same process.  the behaviour of the pipeline then depends on the
* ORDER of the loads.
*
* the fix has two layers:
*
*   1. -fvisibility=hidden hides every symbol by default, and the public
*      api is annotated with VPSDK_API in the public headers,
*   2. the version script (cmake/vpsdk.map) exports the namespace vpsdk
*      and NOTHING else.
*
* THIS TEST CHECKS THE RESULT, and not the mechanism: it reads the
* DYNAMIC symbol table of the library and it checks that nothing that
* belongs to the engine escapes.
*
* WHY IT IS A TEST AND NOT A CHECK IN THE BUILD:
*
* the version script is accepted by the linker even when its patterns are
* wrong: a pattern that matches nothing is NOT an error, and the library
* is simply exported with nothing.  the defect is then invisible until
* the application fails to link, and it is invisible at the configure
* time.
*
* the test is the guard that turns the defect into a failure of the CI.
* ############################################################################
*/

#include <gtest/gtest.h>

#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <sstream>
#include <string>
#include <vector>

namespace {

// the path of the library that is checked.
//
// the path comes from the environment: the test is built in the build
// tree, and the library is a build artefact whose name depends on the
// configuration.
std::string library_path() {
    const char* from_env = std::getenv("VPSDK_ABI_LIBRARY");
    if (from_env != nullptr && from_env[0] != '\0') {
        return std::string(from_env);
    }
    return std::string();
}

// the symbols of the DYNAMIC symbol table of a shared library.
//
// the read is done with the TOOL of the system ("nm -D --defined-only"),
// because the dynamic symbol table is not exposed by a portable api of
// the elf: the test must not depend on the internals of the loader.
std::vector<std::string> exported_symbols(const std::string& path) {
    std::vector<std::string> symbols;
    if (path.empty()) {
        return symbols;
    }

    const std::string command = "nm -D --defined-only '" + path + "' 2>/dev/null";
    FILE* pipe = popen(command.c_str(), "r");
    if (pipe == nullptr) {
        return symbols;
    }

    char line[4096];
    while (fgets(line, sizeof(line), pipe) != nullptr) {
        std::istringstream stream(line);
        std::string address;
        std::string type;
        std::string name;
        if (!(stream >> address >> type >> name)) {
            continue;
        }
        // the version script adds the "@@VPSDK_1.0" to the names.
        const size_t at = name.find("@@");
        if (at != std::string::npos) {
            name = name.substr(0, at);
        }
        symbols.push_back(name);
    }
    pclose(pipe);
    return symbols;
}

// the namespaces of the engine that must NOT escape.
const char* const kEngineNamespaces[] = {
    "vp_objects", "vp_nodes",  "vp_utils",  "vp_media",
    "vp_excepts", "vp_control", "vp_core",  "vp_log",
};

} // namespace

// ---------------------------------------------------------------------
// THE TEST.
// ---------------------------------------------------------------------
TEST(abi, the_engine_does_not_escape) {
    const std::string path = library_path();
    if (path.empty()) {
        GTEST_SKIP() << "the path of the library is not set (VPSDK_ABI_LIBRARY)";
    }

    const std::vector<std::string> symbols = exported_symbols(path);
    ASSERT_FALSE(symbols.empty())
        << "the dynamic symbol table of '" << path << "' is empty: "
        << "the tool \"nm\" is missing, or the library is not a shared one.";

    for (const std::string& symbol : symbols) {
        for (const char* namespace_name : kEngineNamespaces) {
            // the mangled name of a symbol of a namespace holds the name
            // of the namespace: "_ZN10vp_objects...".
            const std::string needle = std::string("_ZN") + std::to_string(
                std::string(namespace_name).size()) + namespace_name;
            EXPECT_EQ(symbol.find(needle), std::string::npos)
                << "the internal symbol '" << symbol << "' of the engine "
                << "escapes the library: the symbol is part of the ABI of the "
                << "library, and it collides with the symbols of the other "
                << "libraries of the process.";
        }
    }
}

// ---------------------------------------------------------------------
// THE PUBLIC API IS STILL EXPORTED.
// ---------------------------------------------------------------------
//
// the governance must not go TOO FAR: a symbol that is not exported is
// a symbol that the application of the third party cannot reach.
TEST(abi, the_public_api_is_exported) {
    const std::string path = library_path();
    if (path.empty()) {
        GTEST_SKIP() << "the path of the library is not set (VPSDK_ABI_LIBRARY)";
    }

    const std::vector<std::string> symbols = exported_symbols(path);
    ASSERT_FALSE(symbols.empty());

    // the constructor and the destructor of the pipeline.
    bool has_constructor = false;
    bool has_destructor = false;
    bool has_const_method = false;

    for (const std::string& symbol : symbols) {
        if (symbol.find("_ZN5vpsdk8PipelineC") != std::string::npos) {
            has_constructor = true;
        }
        if (symbol.find("_ZN5vpsdk8PipelineD") != std::string::npos) {
            has_destructor = true;
        }
        // a CONST method: it is mangled with the "K" qualifier
        // ("_ZNK5vpsdk8Pipeline..."), and it is the class of symbols that a
        // too narrow pattern drops silently.
        if (symbol.find("_ZNK5vpsdk8Pipeline") != std::string::npos) {
            has_const_method = true;
        }
    }

    EXPECT_TRUE(has_constructor)
        << "the constructor of vpsdk::Pipeline is not exported: "
        << "the application of the third party cannot build a pipeline.";
    EXPECT_TRUE(has_destructor)
        << "the destructor of vpsdk::Pipeline is not exported: "
        << "the application of the third party cannot destroy a pipeline.";
    EXPECT_TRUE(has_const_method)
        << "no const method of vpsdk::Pipeline is exported: the pattern of "
        << "the version script is too narrow (the const methods are mangled "
        << "with the \"K\" qualifier).";
}

// ---------------------------------------------------------------------
// THE LIBRARY IS NOT EMPTY.
// ---------------------------------------------------------------------
TEST(abi, the_library_is_not_stripped_to_nothing) {
    const std::string path = library_path();
    if (path.empty()) {
        GTEST_SKIP() << "the path of the library is not set (VPSDK_ABI_LIBRARY)";
    }

    const std::vector<std::string> symbols = exported_symbols(path);
    // the public api is a few dozen symbols: a library that exports less
    // than ten of them is broken.
    EXPECT_GE(symbols.size(), 20U)
        << "the library exports only " << symbols.size()
        << " symbols: the version script is probably wrong.";
}
