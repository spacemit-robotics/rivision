#!/usr/bin/env bash
#
# ############################################################################
# vpsdk_env.sh
#
# the ENVIRONMENT of the sdk on a board of spacemit.
#
# ############################################################################
# WHY IT EXISTS:
#
# the sdk uses THREE things that the loader of the system does NOT find by
# itself:
#
#   1. the PLUGINS of the media sdk (the codec of the decoder and the
#      driver of the camera): the media sdk looks for them in
#      "$HOME/.mpp/plugins", and NOT in the path of the libraries.  when
#      they are missing, the encoder answers
#      "can not find v4l2_linlonv5v7 plugin" and NO stream is ever
#      published.  this is the FIRST symptom of a missing plugin.
#
#   2. the LIBRARY of the npu provider (libspacemit_ep.so): it is loaded
#      with dlopen by the backend, so it MUST be in the library path.  and
#      it MUST be the one of the vendored sdk: the board holds another
#      version of it, and the version that is loaded decides the behaviour
#      of the npu.
#
#   3. the MANAGER of the memory of the npu (libspine_tcm.so): the provider
#      of the npu allocates the memory of the tensors with it.
#
# the script installs the plugins (when they are missing) and it puts the
# directories of the vendored sdk FIRST in the library path.
#
# usage:
#     source vpsdk_env.sh [the root of the sdk]
#
# it is a SOURCE, not an execution: the variables it sets (LD_LIBRARY_PATH)
# only reach the children of the shell that sources it.
# ############################################################################

# -----------------------------------------------------------------------------
# the root of the sdk.
# -----------------------------------------------------------------------------
VPSDK_ROOT="${1:-${VPSDK_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}}"
export VPSDK_ROOT

# -----------------------------------------------------------------------------
# the directories of the vendored sdk.
# -----------------------------------------------------------------------------
VPSDK_ORT_LIB_DIR=""
if [ -f "$VPSDK_ROOT/vendor/spacemit-ort/lib/libonnxruntime.so" ] || \
   [ -f "$VPSDK_ROOT/vendor/spacemit-ort/lib/libonnxruntime.so.1" ]; then
    VPSDK_ORT_LIB_DIR="$VPSDK_ROOT/vendor/spacemit-ort/lib"
fi

VPSDK_MPP_LIB_DIR=""
if [ -f "$VPSDK_ROOT/vendor/spacemit-mpp/lib/libmpp.so" ] || \
   [ -f "$VPSDK_ROOT/vendor/spacemit-mpp/lib/libmpp.so.1" ]; then
    VPSDK_MPP_LIB_DIR="$VPSDK_ROOT/vendor/spacemit-mpp/lib"
fi

VPSDK_TCM_LIB_DIR=""
if [ -f "$VPSDK_ROOT/vendor/spine-tcm/lib/libspine_tcm.so" ] || \
   [ -f "$VPSDK_ROOT/vendor/spine-tcm/lib/libspine_tcm.so.3" ]; then
    VPSDK_TCM_LIB_DIR="$VPSDK_ROOT/vendor/spine-tcm/lib"
fi

# the opencv of the board.
VPSDK_OPENCV_LIB_DIR=""
if [ -d /opt/opencv-spacemit/lib ]; then
    VPSDK_OPENCV_LIB_DIR=/opt/opencv-spacemit/lib
fi

# -----------------------------------------------------------------------------
# the library path: the vendored directories come FIRST.
#
# the board holds its own version of the onnxruntime and of the media sdk:
# the one that is loaded decides the behaviour of the npu and of the
# encoder, and the sdk must use the pair that it was built against.
# -----------------------------------------------------------------------------
for _dir in "$VPSDK_ORT_LIB_DIR" "$VPSDK_MPP_LIB_DIR" "$VPSDK_TCM_LIB_DIR" \
            "$VPSDK_OPENCV_LIB_DIR"; do
    if [ -n "$_dir" ] && [ -d "$_dir" ]; then
        export LD_LIBRARY_PATH="$_dir:${LD_LIBRARY_PATH:-}"
    fi
done
export LD_LIBRARY_PATH="${LD_LIBRARY_PATH:-}"

# -----------------------------------------------------------------------------
# the plugins of the media sdk.
#
# the media sdk looks for them in "$HOME/.mpp/plugins": they are installed
# there by the deployment of the sdk.
#
# the plugins are ALWAYS refreshed (and not only when the directory is
# missing): a deployment that updates the sdk must not keep the plugins of
# the previous version, and a stale plugin of the decoder is a source of
# corrupted pictures that is very hard to diagnose.
# -----------------------------------------------------------------------------
if [ -d "$VPSDK_ROOT/vendor/spacemit-mpp/lib/plugins" ]; then
    mkdir -p "$HOME/.mpp/plugins"
    cp -f "$VPSDK_ROOT/vendor/spacemit-mpp/lib/plugins/"*.so "$HOME/.mpp/plugins/" 2>/dev/null || true
fi

echo "vpsdk_env.sh:"
echo "    root          : $VPSDK_ROOT"
echo "    media sdk     : ${VPSDK_MPP_LIB_DIR:-not found}"
echo "    onnxruntime   : ${VPSDK_ORT_LIB_DIR:-not found}"
echo "    npu memory    : ${VPSDK_TCM_LIB_DIR:-not found}"
echo "    opencv        : ${VPSDK_OPENCV_LIB_DIR:-not found}"
echo "    mpp plugins   : $HOME/.mpp/plugins"
echo "    LD_LIBRARY_PATH: $LD_LIBRARY_PATH"