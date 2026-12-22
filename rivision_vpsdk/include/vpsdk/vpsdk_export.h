#pragma once

/*
* ############################################################################
* vpsdk_export.h
*
* THE VISIBILITY OF THE SYMBOLS OF THE SDK.
*
* ############################################################################
* WHY THIS HEADER EXISTS:
*
* the shared library of the sdk is linked with the application, and the
* loader resolves the symbols of the application against the symbols of
* the library.  every symbol that the library exports is therefore part
* of its ABI, whether the sdk wanted it or not.
*
* the sdk is built with -fvisibility=hidden: by default, a symbol is
* NOT visible outside of the library, and only the ones that are marked
* with VPSDK_API are exported.
*
* WHY IT MATTERS:
*
* the sdk embeds the whole engine (the node graph, the dma buffers, the
* sessions of the npu, the rtsp server).  before the fix, the library
* exported 1725 symbols and only 50 of them belonged to the public api:
* the internal symbols (vp_objects::, vp_nodes::, vp_utils::, ...) were
* part of the ABI of the library, and they COLLIDED with the symbols of
* the other libraries of the process (the video_pipe framework that
* embeds the sdk exports the SAME symbols: the two were linked together
* in the same process, and the loader picked ONE of them).
*
* it is not only a matter of tidiness: an exported symbol of the engine
* can be REPLACED by an interposed symbol of another library (the LD_PRELOAD
* trick, or simply two libraries that embed the same engine), and the
* behaviour of the sdk then depends on the order of the loads.
*
* ############################################################################
* THE TWO LAYERS OF THE GOVERNANCE:
*
*   1. VPSDK_API marks the PUBLIC api: the classes, the functions and the
*      free functions of the namespace vpsdk.  they are exported.
*
*   2. the version script (cmake/vpsdk.map) is the BACKSTOP: it exports
*      the namespace vpsdk and NOTHING else, whatever the annotations
*      of the code say.  a symbol that is forgotten in the map is not
*      exported, and the map is the authority.
*
* WHY THE VERSION SCRIPT AND NOT ONLY THE ANNOTATIONS:
*
* the annotations are in the HEADERS, and a header is copied into the
* tree of a third party, or read by a tool that does not compile it.  a
* symbol that is exported because of a header that was edited by hand is
* a symbol that nobody audited.
*
* the version script is in the build system, it is reviewed, and it is
* the single place that decides what the ABI of the library is.
* ############################################################################
*/

#if defined(_WIN32) || defined(__CYGWIN__)
    #if defined(VPSDK_BUILDING_SHARED)
        #define VPSDK_API __declspec(dllexport)
    #elif defined(VPSDK_USING_SHARED)
        #define VPSDK_API __declspec(dllimport)
    #else
        #define VPSDK_API
    #endif
#else
    // on the ELF platforms, the annotation is the SAME on the two sides:
    // the library exports the symbol (the version script decides whether
    // it is REALLY exported), and the application declares that it wants
    // to reach it.
    //
    // WHY IT CANNOT BE EMPTY ON THE SIDE OF THE CONSUMER:
    // the application is built with -fvisibility=hidden (the flag is
    // global to the build), and a declaration that is not annotated is
    // hidden in its own objects.  the linker then looks for a LOCAL
    // definition of the symbol, and the application fails to link even
    // though the symbol IS exported by the library.
    #define VPSDK_API __attribute__((visibility("default")))
#endif

/*
* THE ANNOTATION OF THE CONSUMER (the ELF platforms).
*
* WHY IT IS NOT ENOUGH TO ANNOTATE ONLY THE BUILD OF THE LIBRARY:
*
* the library is built with -fvisibility=hidden: a symbol that is not
* annotated is hidden.  the APPLICATION is built with the same flag (it
* is a global flag of the build), and the declarations that it sees in
* the public headers are therefore HIDDEN in its own objects.
*
* the consequence is a link error that looks like a missing symbol:
*
*   undefined reference to `vpsdk::Pipeline::camera_status(int) const'
*
* and the symbol IS in the library: the application did not create a
* DYNAMIC reference to it, because its own declaration was hidden, and
* the linker therefore looked for a LOCAL one.
*
* the annotation is therefore needed on BOTH sides: the library exports
* the symbol, and the application declares that it wants to reach it.
*
* it is harmless on the side of the library: the version script is the
* authority on what is exported, and the annotation only says that the
* symbol is VISIBLE.  a symbol that is visible but not matched by the
* version script stays local.
*/

/*
* the version of the ABI of the sdk.
*
* it is the version of the version script of the linker: the symbols of
* the namespace vpsdk are exported under the tag VPSDK_1.0, and a
* future version of the sdk that breaks the ABI will export them under
* another tag, and the two can live in the same process.
*/
#define VPSDK_ABI_VERSION "1.0"
