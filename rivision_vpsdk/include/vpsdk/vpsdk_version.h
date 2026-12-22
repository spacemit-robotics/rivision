#pragma once

/*
* ############################################################################
* vpsdk_version.h
*
* the version of the sdk.
*
* it is a plain header (and not a generated one): the version of a sdk that
* is integrated by a third party must be readable WITHOUT building it.
* ############################################################################
*/

#define VPSDK_VERSION_MAJOR 1
#define VPSDK_VERSION_MINOR 0
#define VPSDK_VERSION_PATCH 4

#define VPSDK_VERSION_STRING "1.0.4"

namespace vpsdk {

    // ---------------------------------------------------------------------
    // the version of the sdk.
    // ---------------------------------------------------------------------
    //
    // it is a STRING ("1.0.0"), and it is the form the logs and the
    // reports carry.
    //
    // it is INLINE: the function is in the header, and it does not need
    // the library.  an application that only wants to print the version of
    // the sdk it was built against does not need to link it.
    inline const char* version() {
        return VPSDK_VERSION_STRING;
    }

    // ---------------------------------------------------------------------
    // the version of the sdk, as a NUMBER.
    // ---------------------------------------------------------------------
    //
    // it is the form the applications compare:
    //
    //     if (vpsdk::version_number() >= 10000) {
    //         // the version 1.0.0 or later
    //     }
    //
    // it is major * 10000 + minor * 100 + patch: the version 1.2.3 is
    // 10203, and the comparison is a comparison of the numbers.
    inline int version_number() {
        return VPSDK_VERSION_MAJOR * 10000 +
               VPSDK_VERSION_MINOR * 100 +
               VPSDK_VERSION_PATCH;
    }

} // namespace vpsdk
