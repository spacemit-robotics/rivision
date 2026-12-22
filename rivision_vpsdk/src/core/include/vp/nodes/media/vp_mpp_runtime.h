#pragma once

#ifdef VP_WITH_MPP

#include <memory>
#include <mutex>
#include <string>
#include <vector>

/*
* ############################################################################
* vp_mpp_runtime.h
*
* the process wide runtime of the media sdk: the modules (the decoder, the
* encoder) and the channels they expose.
*
* why a runtime and not direct calls in the nodes:
*
* the sdk of the media accelerators is a set of PROCESS GLOBAL modules:
*
*     VDEC_Init()   : initialises the decoder module for the whole process.
*     VDEC_Exit()   : releases it.
*     VENC_Init()   : initialises the encoder module for the whole process.
*     VENC_Exit()   : releases it.
*
* and their semantics are strict:
*
*   - VDEC_Init() returns ERR_VDEC_ALREADY_INIT when the module is already
*     initialised. the SAME holds for VENC_Init(). a second init is an
*     ERROR, not a no-op.
*
*   - VDEC_Exit() returns ERR_VDEC_BUSY when a channel of the module is still
*     alive. the channels must be destroyed first.
*
* a pipeline with SEVERAL cameras (a source node per camera) therefore
* cannot let every node call VDEC_Init() in its constructor: the second node
* would fail, and the first node would destroy the module under the feet of
* the others when it is deleted.
*
* the runtime solves it with the usual pattern:
*
*   - the module is initialised ONCE, when the first user acquires it,
*   - it is released when the LAST user releases it,
*   - the channels are leased from a pool: every channel id is given to one
*     user at a time.
*
* the runtime is a process wide singleton (it is a RAII object with a
* function local static instance), it holds NO reference to the nodes: a node
* acquires the modules it needs and releases them in its destructor. the
* runtime outlives every node.
*
* example:
*   auto& runtime = vp_nodes::vp_mpp_runtime::instance();
*   if (!runtime.acquire_vdec()) { ... }
*   int channel = runtime.acquire_vdec_channel();
*   ...
*   runtime.release_vdec_channel(channel);
*   runtime.release_vdec();
* ############################################################################
*/
namespace vp_nodes {

    class vp_mpp_runtime {
    public:
        // the runtime of the process.
        static vp_mpp_runtime& instance();

        vp_mpp_runtime(const vp_mpp_runtime&) = delete;
        vp_mpp_runtime& operator=(const vp_mpp_runtime&) = delete;

        // acquire the decoder module.
        //
        // it initialises the sdk (the shared memory, the dma heap and the
        // pools of the video buffer module) and the decoder module itself.
        //
        // it returns false when the sdk is not usable on this machine (the
        // dma heap of the kernel is missing, the v4l2 device of the codec is
        // missing, ...).
        bool acquire_vdec();

        // release the decoder module.
        //
        // the module is really released when the LAST user releases it.
        void release_vdec();

        // acquire the encoder module.
        bool acquire_venc();

        // release the encoder module.
        void release_venc();

        // lease a channel of the decoder.
        //
        // it returns -1 when no channel is free (the sdk exposes 64 of them)
        // or when the module is not acquired.
        int acquire_vdec_channel();

        // give a channel of the decoder back to the pool.
        void release_vdec_channel(int channel_id);

        // lease a channel of the encoder.
        //
        // it returns -1 when no channel is free (the sdk exposes 16 of them)
        // or when the module is not acquired.
        int acquire_venc_channel();

        // give a channel of the encoder back to the pool.
        void release_venc_channel(int channel_id);

        // true when the decoder module is acquired.
        bool vdec_ready() const;

        // true when the encoder module is acquired.
        bool venc_ready() const;

        // the last error message, empty when there was no error.
        std::string last_error() const;

    // ---------------------------------------------------------------------
    // the LEVEL of the log of the media sdk.
    // ---------------------------------------------------------------------
    //
    // the media sdk of spacemit writes its own traces on the console
    // ("[MPP-DEBUG]", "[MPP-INFO]", "[MPP-ERROR]"), and it writes
    // them REGARDLESS of the level of the log of the framework.
    //
    // WHY IT MATTERS:
    //
    // the debug level of the media sdk writes SEVERAL LINES per frame,
    // per channel.  a pipeline of four cameras at 25 fps produced
    // hundreds of lines per second, and they drowned the lines of the
    // framework: the operator could not read the report of the pipeline,
    // and a deployment could not see its own errors.
    //
    // the level is therefore set by the sdk, from the level of the log of
    // the configuration, and it is set ONCE (the level of the media sdk
    // is a process global thing).
    //
    // THE MAPPING:
    //
    // the header of the function is NOT published by the vendor, and the
    // integers were therefore PROBED on the board (the disassembly of
    // _mpp_log_l shows the test: the message is printed when
    // mpp_log_level >= level_of_the_message, and the levels of the
    // messages are 1..6).
    //
    //   1 -> FATAL   2 -> ERROR   3 -> WARN
    //   4 -> INFO    5 -> DEBUG   6 -> TRACE
    //
    // the sdk maps its own levels:
    //
    //   "error" -> 2   "warn" -> 3   "info" -> 4
    //   "debug" -> 5   "trace" -> 6
    //
    // the DEFAULT is "error": the traces of the vendor sdk are a
    // diagnostic tool, and a deployment that wants them turns them on
    // explicitly.
        void set_log_level(const std::string& level);

        // ----------------------------------------------------------------
        // the REDIRECTION of the traces of the vendor.
        // ----------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // the plugins of the codec (the ones of ~/.mpp/plugins) hold their
        // OWN COPY of the logger of the vendor, statically linked.  they
        // do not export mpp_set_log_level, and their copy of the level
        // variable is a DIFFERENT variable from the one of the library.
        //
        // the consequence is that the traces of the plugins CANNOT be
        // silenced by the level.  they are the majority of the lines
        // ("[MPP-DEBUG] ... al_dec_init ..."), and they drowned the lines
        // of the framework on the console.
        //
        // WHAT IT DOES:
        //
        // it redirects the STANDARD OUTPUT of the process to the file of
        // the log (when the application asked for one).  the traces of the
        // plugins then land in the file, next to the lines of the
        // framework, and the console stays readable.
        //
        // the lines of the framework do NOT follow the redirection: the
        // logger writes them to the copy of the standard output that it
        // took when it was initialised (see vp_logger::console_fd).
        //
        // the redirection is RESTORED by restore_vendor_traces(), so that
        // the application that writes on the standard output keeps working
        // after the pipeline is destroyed.
        void redirect_vendor_traces();

        // restore the standard output of the process.
        void restore_vendor_traces();

    private:
        vp_mpp_runtime() = default;
        ~vp_mpp_runtime() = default;

        // acquire the sdk itself (the shared memory, the dma heap and the
        // pools of the video buffer module).
        //
        // it is the base of the two modules: they all need the pools.
        bool acquire_core();

        // release the sdk itself.
        void release_core();

        // the state of the runtime.
        //
        // ONE LOCK FOR EVERYTHING.
        //
        // WHY:
        //
        // the runtime has two levels of resources: the core (the sdk
        // itself: the shared memory, the dma heap and the pools of the video
        // buffer module) and the modules (the decoder and the encoder).
        // the release of a module releases the core, and the acquisition of
        // a module acquires the core.
        //
        // with two locks, the acquisition takes them in the order
        // (core, module) and the release in the order (module, core): the
        // two paths have OPPOSITE orders, and a thread that acquires while
        // another one releases DEADLOCKS (each of them holds the lock that
        // the other one waits for).
        //
        // the deadlock happened at the teardown of several pipelines at the
        // same time: the last encoder was released while the module was
        // acquired for a new pipeline, and the process waited for ever.
        //
        // the calls of the sdk (VDEC_Init, VENC_Exit, ...) are made while
        // the lock is held: they are fast (they take a lock of their own in
        // the sdk), and the serialisation they get is exactly what a
        // process wide module needs.
        struct vp_mpp_state {
            // the lock of the core, of the modules and of the channels.
            mutable std::mutex mutex;

            // the number of users of the sdk itself.
            int core_refs = 0;
            // true when the sdk was initialised by this runtime: when it was
            // already initialised by another library of the process, it must
            // NOT be released here.
            bool core_owned = false;

            // the number of users of the decoder module.
            int vdec_refs = 0;
            // true when this runtime initialised the decoder module.
            bool vdec_owned = false;

            // the number of users of the encoder module.
            int venc_refs = 0;
            // true when this runtime initialised the encoder module.
            bool venc_owned = false;

            // the channels of the decoder that are leased.
            std::vector<bool> vdec_channels;
            // the channels of the encoder that are leased.
            std::vector<bool> venc_channels;

            // the last error message.
            std::string last_error;

            // the saved standard output of the process, when the traces of
            // the vendor were redirected (see redirect_vendor_traces).
            //
            // -1 means "not redirected".
            int saved_stdout = -1;
            // true when the standard output of the process was redirected.
            bool stdout_redirected = false;
        };

        std::shared_ptr<vp_mpp_state> m_state = std::make_shared<vp_mpp_state>();
    };
}

#endif // VP_WITH_MPP
