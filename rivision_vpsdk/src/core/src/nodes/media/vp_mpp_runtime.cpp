#include "vp/nodes/media/vp_mpp_runtime.h"

#ifdef VP_WITH_MPP

#include <atomic>
#include <cstdio>
#include <cstring>

#include <fcntl.h>
#include <unistd.h>

extern "C" {
#include "sys/sys_api.h"
#include "sys/vb_api.h"
#include "vdec/vdec_api.h"
#include "venc/venc_api.h"
}

#include "vp/utils/vp_utils.h"
#include "vp/utils/logger/vp_logger.h"

namespace vp_nodes {

    vp_mpp_runtime& vp_mpp_runtime::instance() {
        static vp_mpp_runtime runtime;
        return runtime;
    }

    // acquire the sdk itself.
    //
    // the sdk is a set of PROCESS GLOBAL modules:
    //
    //   SYS_Init() : the shared memory of the sdk and the dma heap.
    //   VB_Init()  : the pools of the video buffer module.
    //
    // both of them are reference counted by the sdk itself (SYS_Init bumps
    // its own counter when it is called twice), so they can be called again
    // safely. the runtime still counts them, so that the last user releases
    // them exactly once.
    //
    // THE LOCK: the lock of the runtime is already held by the caller (the
    // acquire of a module calls this function while it holds it).  the
    // function therefore does NOT take it again.
    bool vp_mpp_runtime::acquire_core() {
        if (m_state->core_refs > 0) {
            m_state->core_refs++;
            return true;
        }

        // the sdk may already be initialised by another library of the
        // process (a pipeline that also uses the sdk directly, for instance).
        // SYS_Init is reference counted, so calling it again is safe: the
        // runtime releases it as many times as it acquired it.
        if (SYS_Init() != 0) {
            m_state->last_error = "SYS_Init failed";
            VP_ERROR(vp_utils::string_format("[mpp] SYS_Init failed: %s",
                                              m_state->last_error.c_str()));
            return false;
        }
        if (VB_Init() != 0) {
            SYS_Exit();
            m_state->last_error = "VB_Init failed";
            VP_ERROR(vp_utils::string_format("[mpp] VB_Init failed: %s",
                                              m_state->last_error.c_str()));
            return false;
        }

        m_state->core_owned = true;
        m_state->core_refs = 1;
        return true;
    }

    void vp_mpp_runtime::release_core() {
        if (m_state->core_refs <= 0) {
            return;
        }
        m_state->core_refs--;
        if (m_state->core_refs > 0) {
            return;
        }

        if (m_state->core_owned) {
            VB_Exit();
            SYS_Exit();
            m_state->core_owned = false;
        }
    }

    bool vp_mpp_runtime::acquire_vdec() {
        // ONE LOCK for the core and for the module: the acquisition of the
        // module acquires the core, and the two levels of resources must
        // not be protected by two locks of OPPOSITE orders (the deadlock
        // that the two locks produced is described in vp_mpp_runtime.h).
        std::lock_guard<std::mutex> guard(m_state->mutex);

        if (m_state->vdec_refs > 0) {
            // the module is already up: only the counter changes.
            m_state->vdec_refs++;
            return true;
        }

        // the core is acquired FIRST: the module needs the pools of the sdk.
        if (!acquire_core()) {
            return false;
        }

        // VDEC_Init returns ERR_VDEC_ALREADY_INIT when the module is
        // already up: it means another library of the process initialised
        // it. it is not an error for us, but the module is then NOT ours:
        // it must not be released by this runtime.
        const int ret = VDEC_Init();
        if (ret == ERR_VDEC_ALREADY_INIT) {
            m_state->vdec_owned = false;
        }
        else if (ret != ERR_VDEC_OK) {
            m_state->last_error = "VDEC_Init failed with " + std::to_string(ret);
            VP_ERROR(vp_utils::string_format("[mpp] VDEC_Init failed: %d", ret));
            release_core();
            return false;
        }
        else {
            m_state->vdec_owned = true;
        }

        m_state->vdec_refs = 1;
        // the channels of the decoder are leased when they are needed: the
        // size comes from the sdk.
        m_state->vdec_channels.assign(VDEC_MAX_CHN, false);
        return true;
    }

    void vp_mpp_runtime::release_vdec() {
        std::lock_guard<std::mutex> guard(m_state->mutex);

        if (m_state->vdec_refs <= 0) {
            return;
        }
        m_state->vdec_refs--;
        if (m_state->vdec_refs > 0) {
            return;
        }

        if (m_state->vdec_owned) {
            // VDEC_Exit refuses to release the module while a channel is
            // still alive: the channels are checked here, the mistake is
            // reported instead of being silently ignored.
            for (size_t i = 0; i < m_state->vdec_channels.size(); i++) {
                if (m_state->vdec_channels[i]) {
                    VP_ERROR(vp_utils::string_format(
                        "[mpp] the decoder channel %d is still leased, the module is not released",
                        static_cast<int>(i)));
                    m_state->vdec_refs = 1;
                    return;
                }
            }
            VDEC_Exit();
            m_state->vdec_owned = false;
        }
        m_state->vdec_channels.clear();
        // the core is released with the lock held: the order of the locks
        // is then always the same, and there is no deadlock.
        release_core();
    }

    bool vp_mpp_runtime::acquire_venc() {
        std::lock_guard<std::mutex> guard(m_state->mutex);

        if (m_state->venc_refs > 0) {
            m_state->venc_refs++;
            return true;
        }

        if (!acquire_core()) {
            return false;
        }

        const int ret = VENC_Init();
        if (ret == ERR_VENC_ALREADY_INIT) {
            m_state->venc_owned = false;
        }
        else if (ret != ERR_VENC_OK) {
            m_state->last_error = "VENC_Init failed with " + std::to_string(ret);
            VP_ERROR(vp_utils::string_format("[mpp] VENC_Init failed: %d", ret));
            release_core();
            return false;
        }
        else {
            m_state->venc_owned = true;
        }

        m_state->venc_refs = 1;
        m_state->venc_channels.assign(VENC_MAX_CHN, false);
        return true;
    }

    void vp_mpp_runtime::release_venc() {
        std::lock_guard<std::mutex> guard(m_state->mutex);

        if (m_state->venc_refs <= 0) {
            return;
        }
        m_state->venc_refs--;
        if (m_state->venc_refs > 0) {
            return;
        }

        if (m_state->venc_owned) {
            for (size_t i = 0; i < m_state->venc_channels.size(); i++) {
                if (m_state->venc_channels[i]) {
                    VP_ERROR(vp_utils::string_format(
                        "[mpp] the encoder channel %d is still leased, the module is not released",
                        static_cast<int>(i)));
                    m_state->venc_refs = 1;
                    return;
                }
            }
            VENC_Exit();
            m_state->venc_owned = false;
        }
        m_state->venc_channels.clear();
        release_core();
    }

    int vp_mpp_runtime::acquire_vdec_channel() {
        std::lock_guard<std::mutex> guard(m_state->mutex);

        if (m_state->vdec_refs <= 0) {
            m_state->last_error = "the decoder module is not acquired";
            return -1;
        }
        for (size_t i = 0; i < m_state->vdec_channels.size(); i++) {
            if (!m_state->vdec_channels[i]) {
                m_state->vdec_channels[i] = true;
                return static_cast<int>(i);
            }
        }
        m_state->last_error = "no decoder channel is free";
        VP_ERROR(vp_utils::string_format("[mpp] %s", m_state->last_error.c_str()));
        return -1;
    }

    void vp_mpp_runtime::release_vdec_channel(int channel_id) {
        std::lock_guard<std::mutex> guard(m_state->mutex);
        if (channel_id < 0 ||
            channel_id >= static_cast<int>(m_state->vdec_channels.size())) {
            return;
        }
        m_state->vdec_channels[channel_id] = false;
    }

    int vp_mpp_runtime::acquire_venc_channel() {
        std::lock_guard<std::mutex> guard(m_state->mutex);

        if (m_state->venc_refs <= 0) {
            m_state->last_error = "the encoder module is not acquired";
            return -1;
        }
        for (size_t i = 0; i < m_state->venc_channels.size(); i++) {
            if (!m_state->venc_channels[i]) {
                m_state->venc_channels[i] = true;
                return static_cast<int>(i);
            }
        }
        m_state->last_error = "no encoder channel is free";
        VP_ERROR(vp_utils::string_format("[mpp] %s", m_state->last_error.c_str()));
        return -1;
    }

    void vp_mpp_runtime::release_venc_channel(int channel_id) {
        std::lock_guard<std::mutex> guard(m_state->mutex);
        if (channel_id < 0 ||
            channel_id >= static_cast<int>(m_state->venc_channels.size())) {
            return;
        }
        m_state->venc_channels[channel_id] = false;
    }

    bool vp_mpp_runtime::vdec_ready() const {
        std::lock_guard<std::mutex> guard(m_state->mutex);
        return m_state->vdec_refs > 0;
    }

    bool vp_mpp_runtime::venc_ready() const {
        std::lock_guard<std::mutex> guard(m_state->mutex);
        return m_state->venc_refs > 0;
    }

    std::string vp_mpp_runtime::last_error() const {
        std::lock_guard<std::mutex> guard(m_state->mutex);
        return m_state->last_error;
    }

    // ---------------------------------------------------------------------
    // the LEVEL of the log of the media sdk.
    // ---------------------------------------------------------------------
    //
    // the function is EXPORTED by the library, but its header is NOT
    // published by the vendor.  it is therefore declared HERE, and the
    // symbol is resolved at the LINK time.
    //
    // WHY A WEAK SYMBOL AND NOT A DIRECT CALL:
    //
    // the library is the vendored one of the vendor, and it always exports
    // the symbol.  the declaration is guarded anyway, so that a build
    // against another version of the media sdk (one that does not export
    // it) does not break at the LINK step: the level of the vendor traces
    // is then simply not set, and the traces keep their default level.
    //
    // the integers of the levels were PROBED on the board (see the header):
    //   1 FATAL   2 ERROR   3 WARN   4 INFO   5 DEBUG   6 TRACE
    extern "C" {
        extern int mpp_set_log_level(int level) __attribute__((weak));
        extern int mpp_get_log_level(void) __attribute__((weak));
    }

    void vp_mpp_runtime::set_log_level(const std::string& level) {
        // the ENVIRONMENT wins: the operator of a deployment must be able
        // to turn the traces of the vendor on WITHOUT a rebuild of the
        // application (the traces are a diagnostic tool, and the moment
        // they are needed is always a moment of production).
        //
        // the value is either a NAME ("error", "warn", "info", "debug",
        // "trace") or a NUMBER of the vendor (1 FATAL, 2 ERROR, 3 WARN,
        // 4 INFO, 5 DEBUG, 6 TRACE).
        const char* from_env = std::getenv("VPSDK_MPP_LOG_LEVEL");
        std::string effective = level;
        if (from_env != nullptr && std::strlen(from_env) > 0) {
            effective = from_env;
        }

        int vendor_level = 2;    // ERROR: the errors of the media sdk only
        if (effective == "warn") {
            vendor_level = 3;
        }
        else if (effective == "info") {
            vendor_level = 4;
        }
        else if (effective == "debug") {
            vendor_level = 5;
        }
        else if (effective == "trace") {
            vendor_level = 6;
        }
        else if (effective.size() == 1 && effective[0] >= '1' && effective[0] <= '6') {
            // the raw number of the vendor: it is the escape hatch for the
            // operator who knows the exact level he needs.
            vendor_level = effective[0] - '0';
        }

        if (mpp_set_log_level != nullptr) {
            mpp_set_log_level(vendor_level);
        }

        // -----------------------------------------------------------------
        // THE LIMIT OF THE VENDOR, AND WHAT THE SDK DOES ABOUT IT.
        // -----------------------------------------------------------------
        //
        // the level above is applied to the library of the media sdk, and
        // it works for its own traces.
        //
        // IT DOES NOT WORK FOR THE PLUGINS, and this is a limitation of
        // the vendor, not of the sdk:
        //
        //   - the plugins of the codec (the ones of ~/.mpp/plugins) hold
        //     their OWN COPY of the logger, statically linked,
        //   - they do NOT export mpp_set_log_level,
        //   - and their copy of the level variable is a DIFFERENT variable
        //     from the one of the library.
        //
        // the consequence is that the traces of the plugins (the lines
        // "[MPP-DEBUG] ... al_dec_init ...", which are the majority of the
        // lines) CANNOT be silenced by the level.
        //
        // WHAT THE SDK DOES:
        //
        // it redirects the STANDARD ERROR of the process to the file of
        // the log, when the application asked for a log file.  the traces
        // of the plugins then land in the log file, next to the lines of
        // the framework, and the CONSOLE stays readable.
        //
        // the redirection is done with dup2(), and it is RESTORED when the
        // pipeline is destroyed: the application that writes on the
        // standard error keeps working.
        // -----------------------------------------------------------------
        redirect_vendor_traces();

        VP_INFO(vp_utils::string_format(
            "[mpp] the level of the traces of the media sdk is %d "
            "(the level of the sdk is '%s')", vendor_level, effective.c_str()));
    }

    // ---------------------------------------------------------------------
    // the REDIRECTION of the traces of the vendor.
    // ---------------------------------------------------------------------
    //
    // it is a REAL limitation of the vendor sdk: the plugins of the codec
    // hold their own copy of the logger, and their traces cannot be
    // silenced by the level.
    //
    // the redirection puts them in the file of the log, so that the
    // console of a deployment stays readable: the lines of the framework
    // ("[Info ] ...") are the ones the operator reads, and the traces of
    // the vendor are the ones the operator looks for when something is
    // wrong.
    void vp_mpp_runtime::redirect_vendor_traces() {
        // the redirection is done ONCE: it is a process global thing.
        static std::atomic<bool> done {false};
        if (done.exchange(true)) {
            return;
        }

        // the file of the log: when it is empty, the traces of the vendor
        // stay on the standard output (the default of the vendor).
        const std::string path = vp_utils::vp_logger::get_logger().get_log_file();
        if (path.empty()) {
            VP_INFO("[mpp] the traces of the media sdk stay on the standard "
                    "output: no log file was asked for");
            return;
        }

        const int fd = ::open(path.c_str(), O_WRONLY | O_CREAT | O_APPEND, 0644);
        if (fd < 0) {
            VP_WARN(vp_utils::string_format(
                "[mpp] the traces of the media sdk cannot be redirected to '%s': "
                "they stay on the standard output", path.c_str()));
            return;
        }

        // the standard output is duplicated BEFORE it is replaced, so that
        // it can be restored later.
        //
        // IT IS THE STANDARD OUTPUT AND NOT THE STANDARD ERROR: the traces
        // of the media sdk are written on the standard output (it was
        // measured on the board: the lines "[MPP-DEBUG] ..." are on the
        // standard output, and the standard error holds nothing of the
        // media sdk).
        //
        // the lines of the framework do NOT follow the redirection: they
        // go to the copy of the standard output that the logger took when
        // it was initialised (see vp_logger::console_fd).
        //
        // ----------------------------------------------------------------
        // THE FLUSH, AND WHY IT IS MANDATORY.
        // ----------------------------------------------------------------
        //
        // the traces of the vendor are written with printf(), and the
        // STANDARD OUTPUT IS BUFFERED when it is not a terminal (which is
        // the case of a pipeline under a supervisor: its output goes to a
        // file or to a pipe).
        //
        // the buffer of the stream belongs to the DESCRIPTOR 1, and
        // dup2() changes what the descriptor 1 POINTS TO, not the buffer
        // that is already filled.
        //
        // WITHOUT THE FLUSH, the traces that were printed BEFORE the
        // redirection stay in the buffer, and they are flushed WHEN the
        // buffer is full or at the exit of the process: their destination
        // is then decided by the timing, and not by the intention.  half
        // of the traces ended up on the console, and half in the file.
        //
        // the flush therefore happens BEFORE the redirection: the content
        // that was already printed goes to the console, where it was
        // meant to be, and everything that comes after goes to the file.
        // ----------------------------------------------------------------
        std::fflush(stdout);

        m_state->saved_stdout = ::dup(STDOUT_FILENO);
        if (m_state->saved_stdout < 0) {
            ::close(fd);
            return;
        }
        ::dup2(fd, STDOUT_FILENO);
        ::close(fd);

        m_state->stdout_redirected = true;
        VP_INFO(vp_utils::string_format(
            "[mpp] the traces of the media sdk are redirected to '%s': "
            "the plugins of the codec have their own logger and their level "
            "cannot be changed", path.c_str()));
    }

    void vp_mpp_runtime::restore_vendor_traces() {
        if (!m_state->stdout_redirected) {
            return;
        }
        // the flush BEFORE the restoration: the content that is in the
        // buffer belongs to the file of the log, and it must be written
        // there before the descriptor is restored.
        std::fflush(stdout);
        ::dup2(m_state->saved_stdout, STDOUT_FILENO);
        ::close(m_state->saved_stdout);
        m_state->saved_stdout = -1;
        m_state->stdout_redirected = false;
    }
}

#endif // VP_WITH_MPP
