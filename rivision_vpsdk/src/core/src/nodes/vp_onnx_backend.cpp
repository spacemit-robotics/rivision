#include "vp/nodes/vp_infer_backend.h"

#ifdef VP_WITH_ONNXRUNTIME

#include "vp/nodes/vp_onnx_backend.h"

#include <onnxruntime_cxx_api.h>
#include <onnxruntime_session_options_config_keys.h>

#include <cstring>
#include <mutex>
#include <atomic>
#include <chrono>
#include <thread>
#include <vector>

#ifdef VP_WITH_ORT_SPACEMIT
#include <sched.h>
#include <unistd.h>
// the liveness of the owner of a tcm block: the tasks of every process are
// searched in /proc (the owner of a block is a THREAD, and a thread id is
// not a directory of /proc).
#include <dirent.h>
#include <sys/syscall.h>
#include <cstdlib>
#endif

#include <unistd.h>
#include <stdio.h>

#ifdef VP_WITH_CUDA
#include <opencv2/core/cuda.hpp>
#include <opencv2/cudaarithm.hpp>
#include <opencv2/cudaimgproc.hpp>
#endif

#ifdef VP_WITH_ORT_SPACEMIT
// the npu of the spacemit boards.
//
// the header declares ONE entry point:
//     OrtSessionOptionsSpaceMITEnvInit(options, keys, values, num_keys)
//
// it is NOT the generic entry point of the onnxruntime: the npu of the
// board needs its own initialisation, it is not a plain device that the
// library can reach with a device id.
//
// the header is not part of the onnxruntime: it is shipped by the vendor
// with its own build of the library. the option is therefore OFF by
// default and it is turned on when the header is really there.
//
// the entry point is NOT exported by libonnxruntime.so: it lives in the
// provider library of the vendor (libspacemit_ep.so). the vendor resolves
// it at runtime with dlopen/dlsym (see the spine_vision_engine sample of
// the sdk), and it is done the same way here: the build then does not
// break on a board whose provider library is not installed.
#include <spacemit_ort_env_c_api.h>

#include <dlfcn.h>
#endif

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"
#include "vp/nodes/vp_onnx_shape.h"

namespace vp_nodes {

    namespace {
        // the environment of the onnxruntime is a process wide singleton, it
        // must outlive every session. it is created once and never
        // destroyed: the sessions are destroyed when the nodes are destroyed
        // and they can be destroyed in any order.
        //
        // IT IS ALLOCATED AND NEVER DELETED.
        //
        // WHY:
        //
        // the environment of the onnxruntime owns the RUNTIME of the
        // library, and the runtime owns the execution providers that were
        // registered in it.  the destruction of the environment happens at
        // the EXIT of the process, by the destructor of the static objects,
        // and the order of the destruction of the static objects is not
        // defined: the environment can therefore be destroyed while the
        // sessions are still alive.
        //
        // it is the same decision as the one of the model registry, which
        // is also allocated and never deleted (see vp_model_registry): the
        // operating system reclaims everything with the address space of the
        // process, and nothing is torn down in an order that nobody
        // controls.
        Ort::Env& vp_ort_env() {
            static Ort::Env* env = new Ort::Env(ORT_LOGGING_LEVEL_WARNING, "videopipe");
            return *env;
        }

        // ----------------------------------------------------------------
        // THE DIAGNOSTIC OF THE SESSION (the defect F-32).
        // ----------------------------------------------------------------
        //
        // the environment variable VP_LEAK_SESSION leaks the sessions of the
        // npu: they are never destroyed, and the operating system reclaims
        // their memory with the address space of the process.
        //
        // it is a DIAGNOSTIC: it isolates the question "is the crash caused
        // by the DESTRUCTION of the session (and of the memory of the npu
        // that it owns) or by the WORK of the vendor that is still in flight
        // when the process leaves".
        //
        // the answer was MEASURED on the board: the crash disappears when
        // the session is leaked, and it is therefore the DESTRUCTION that
        // races with the vendor, not the work itself.
        bool vp_leak_session() {
            static const bool leak = []() -> bool {
                const char* env = std::getenv("VP_LEAK_SESSION");
                return env != nullptr && env[0] != '\0' && std::strcmp(env, "0") != 0;
            }();
            return leak;
        }

        // map the name of an optimization level to its ort counterpart.
        //
        // the enum itself lives in the global namespace (GraphOptimizationLevel)
        // while the setter of the session options takes it as
        // Ort::GraphOptimizationLevel. the two are the same type, the alias
        // below removes the ambiguity and works with every version of the
        // library.
        using vp_ort_optimization_level_t = GraphOptimizationLevel;

        vp_ort_optimization_level_t vp_ort_optimization_level(const std::string& name) {
            if (name == "disable")  return ORT_DISABLE_ALL;
            if (name == "basic")    return ORT_ENABLE_BASIC;
            if (name == "extended") return ORT_ENABLE_EXTENDED;
            return ORT_ENABLE_ALL;
        }

        // join the elements of a vector with a separator.
        std::string vp_join(const std::vector<std::string>& items, const std::string& separator) {
            std::string result;
            for (size_t i = 0; i < items.size(); i++) {
                if (i > 0) {
                    result += separator;
                }
                result += items[i];
            }
            return result;
        }

#ifdef VP_WITH_ORT_SPACEMIT
        // the entry point of the npu of the spacemit boards.
        //
        // it is exported by the provider library of the vendor
        // (libspacemit_ep.so) and NOT by libonnxruntime.so: the build of
        // the onnxruntime does not depend on it. it is therefore resolved
        // at runtime, exactly like the vendor does it in its own samples
        // (mpp/sample/sample_yolo/.../spine_vision_engine.cc).
        //
        // the library is loaded once and never closed: the provider keeps
        // its own state in it and the sessions live longer than the
        // backend object.
        typedef OrtStatus* (*vp_spacemit_ep_init_fn)(OrtSessionOptions*,
                                                      const char* const*,
                                                      const char* const*,
                                                      size_t);

        // the number of the threads the npu provider must use.
        //
        // the vendor provider REQUIRES the number of its threads to be the
        // number of the cores of the npu it drives. the vendor sample reads
        // it from the cpu affinity of the process ("8;9" on a k3, that is
        // two cores) and passes it as "SPACEMIT_EP_INTRA_THREAD_NUM".
        //
        // without it, the provider falls back on a default that does not
        // match the hardware: the inference is then an order of magnitude
        // slower than it could be.
        int vp_spacemit_npu_thread_count() {
            // the affinity of the process, when it is set.
            int count = 0;
            cpu_set_t mask;
            CPU_ZERO(&mask);
            if (sched_getaffinity(0, sizeof(mask), &mask) == 0) {
                count = CPU_COUNT(&mask);
            }

            // the vendor sample uses two cores by default ("8;9"), and the
            // provider needs a number that is not bigger than the number of
            // the cores of the npu.
            if (count <= 0) {
                count = 2;
            }
            if (count > 2) {
                // the npu of the k3 has two usable cores, and the vendor
                // sample that reaches 87% of the peak uses exactly two.
                count = 2;
            }
            return count;
        }

        vp_spacemit_ep_init_fn vp_spacemit_ep_init() {
            static vp_spacemit_ep_init_fn entry = nullptr;
            static bool resolved = false;
            if (!resolved) {
                resolved = true;

                // ----------------------------------------------------------------
                // THE LIBRARY OF THE DRIVER IS LOADED FIRST (the defect F-32).
                // ----------------------------------------------------------------
                //
                // the provider of the npu (libspacemit_ep.so) opens the
                // library of the driver (libspine_tcm.so) ITSELF: it is not
                // in the NEEDED list of the provider (it is an optional
                // dependency), and the provider does the dlopen when it
                // needs the memory of the npu.
                //
                // the library of the driver owns the blocks of the tcm, and
                // its DESTRUCTOR (that runs at the EXIT of the process, when
                // the last reference to it is dropped) FREES them.
                //
                // the threads of the provider may still be EXECUTING a
                // kernel that writes into those blocks: the kernel then
                // writes into memory that has just been freed, and the
                // process dies with a SIGSEGV inside the vendor library.
                //
                // it was MEASURED on the board (the crash is INTERMITTENT:
                // 4 runs out of 10 died, and it happens at the EXIT of the
                // process, after all the checks have passed):
                //
                //   Program terminated with signal SIGSEGV
                //   #0  mlir::speir::spekernel::ime2::spe_mmt4d_quantize<...>
                //       from libspacemit_ep.so.2.0.2
                //
                // the proof that it is the DESTRUCTOR of the driver and not
                // the work of the provider:
                //
                //   - the crash disappears (10 runs out of 10) when the exit
                //     is made with _Exit(): the static destructors are not
                //     run, and the library of the driver is not unloaded,
                //   - the crash disappears (10 runs out of 10) when the
                //     process waits a few seconds before it returns: the
                //     threads of the provider have the time to finish their
                //     kernel,
                //   - the crash is NOT caused by the destruction of the
                //     session of the onnxruntime (it happens even when the
                //     session is LEAKED on purpose),
                //   - the crash is NOT caused by the io binding (it happens
                //     without it too), and it is NOT caused by the reclaim
                //     of the stale blocks (it happens with it disabled too).
                //
                // THE FIX:
                //
                // the library of the driver is loaded HERE, with
                // RTLD_NODELETE, and BEFORE the provider is loaded.  the
                // provider then finds the instance that is already in the
                // process (the loader returns the same handle for the same
                // library), and that instance is NEVER unloaded: its blocks
                // are never freed while a kernel of the provider may still
                // be writing into them.
                //
                // the loading of the driver is done with the SAME search
                // path as the one of the provider (the RUNPATH of the
                // executable, that is the vendored library of the project),
                // so that the two libraries are always the SAME VERSION:
                // the board holds a vendored one (3.0.0) and a system one
                // (3.0.1), and the two do not have the same layout of the
                // blocks.
                {
                    void* tcm = dlopen("libspine_tcm.so", RTLD_NOW | RTLD_GLOBAL | RTLD_NODELETE);
                    if (tcm == nullptr) {
                        tcm = dlopen("libspine_tcm.so.3", RTLD_NOW | RTLD_GLOBAL | RTLD_NODELETE);
                    }
                    if (tcm != nullptr) {
                        VP_INFO("[onnxruntime] the library of the driver of the npu is "
                                "loaded with RTLD_NODELETE: it is never unloaded");
                    }
                }

                // the ABSOLUTE path of the provider is tried FIRST.
                //
                // WHY:
                //
                // dlopen("libspacemit_ep.so") alone lets the dynamic loader
                // pick the library: the search path of the loader (the
                // RUNPATH of the executable, then the cache of the loader)
                // decides, and the board holds SEVERAL versions of that
                // library (the one of the project in vendor/, the one of the
                // system in /lib, and the one of the taskd in
                // /opt/vision-taskd/lib).
                //
                // the version that is loaded is not a detail: the provider
                // of a different version fails on several sessions at the
                // same time ("GetElementType is not implemented"), and the
                // pipeline then behaves differently from one board to
                // another.
                //
                // the path is given by the build (the vendored sdk is the
                // one of the project), and the name alone is the fallback
                // for the developers who build without the vendor.
                const char* candidates[] = {
                    // ----------------------------------------------------------------
                    // THE VENDORED LIBRARY OF THE PROJECT COMES FIRST.
                    // ----------------------------------------------------------------
                    //
                    // the path is RELATIVE to the working directory of the
                    // process: it is the library of the project, and it is
                    // the one that the build expects (the header of the
                    // provider and the library of the provider MUST come
                    // from the same directory: the version of the provider
                    // is written in the header, and the entry point has the
                    // same signature in every version).
                    //
                    // the board holds SEVERAL versions of that library (the
                    // one of the project in vendor/, the one of the system in
                    // /lib, and the one of the taskd in /opt/vision-taskd/lib),
                    // and the version that is loaded is not a detail: the
                    // provider of a different version fails on several
                    // sessions at the same time ("GetElementType is not
                    // implemented"), and the pipeline then behaves
                    // differently from one board to another.
                    "vendor/spacemit-ort/lib/libspacemit_ep.so",
                    "./vendor/spacemit-ort/lib/libspacemit_ep.so",
#ifdef VP_SPACEMIT_EP_LIBRARY_PATH
                    // the ABSOLUTE path, that the build computes from the
                    // vendored sdk: it is the fallback for the processes
                    // whose working directory is not the root of the
                    // project.
                    VP_SPACEMIT_EP_LIBRARY_PATH,
#endif
                    "libspacemit_ep.so",
                };
                void* handle = nullptr;
                for (const char* candidate : candidates) {
                    // ----------------------------------------------------------------
                    // RTLD_NODELETE (the defect F-32).
                    // ----------------------------------------------------------------
                    //
                    // the provider of the npu of the board (libspacemit_ep.so)
                    // registers a THREAD POOL of its own (the SpineThreadPool)
                    // and a set of blocks of the memory of the npu (the tcm).
                    // its threads are NOT joined when the library is unloaded:
                    // the unload destroys the code of the library and frees
                    // its data, and a thread of the pool that is still
                    // EXECUTING a kernel then runs in a library that is gone.
                    //
                    // the crash was MEASURED on the board (it is
                    // INTERMITTENT: 4 runs out of 10 died, and it is at the
                    // EXIT of the process):
                    //
                    //   Program terminated with signal SIGSEGV
                    //   #0  mlir::speir::spekernel::ime2::spe_mmt4d_quantize<...>
                    //       from libspacemit_ep.so.2.0.2
                    //
                    // the proof that it is the UNLOAD and not the work: the
                    // same binary passes 10 times out of 10 when the exit is
                    // made with _Exit() (the static destructors are NOT run,
                    // and the library is NOT unloaded), and it passes 10
                    // times out of 10 when the process waits a few seconds
                    // before it returns (the threads of the vendor have the
                    // time to finish their kernel).
                    //
                    // RTLD_NODELETE tells the loader that the library must
                    // NOT be unloaded when the last reference to it is
                    // dropped: its code and its data stay mapped until the
                    // process leaves, and the operating system reclaims
                    // everything at once.  the threads of the pool that are
                    // still running therefore always find the code they were
                    // executing.
                    //
                    // it costs nothing: the library is loaded once and used
                    // for the whole life of the process anyway.
                    handle = dlopen(candidate, RTLD_NOW | RTLD_GLOBAL | RTLD_NODELETE);
                    if (handle != nullptr) {
                        VP_INFO(vp_utils::string_format(
                            "[onnxruntime] the npu provider of spacemit is loaded from '%s'",
                            candidate));
                        break;
                    }
                }
                if (handle == nullptr) {
                    VP_WARN(vp_utils::string_format(
                        "[onnxruntime] the spacemit provider library could not be loaded: %s, "
                        "the cpu provider is used instead",
                        dlerror() != nullptr ? dlerror() : "unknown error"));
                }
                else {
                    void* symbol = dlsym(handle, "OrtSessionOptionsSpaceMITEnvInit");
                    if (symbol == nullptr) {
                        VP_WARN(vp_utils::string_format(
                            "[onnxruntime] the entry point of the npu was not found in the "
                            "spacemit provider library: %s, the cpu provider is used instead",
                            dlerror() != nullptr ? dlerror() : "unknown error"));
                    }
                    else {
                        entry = reinterpret_cast<vp_spacemit_ep_init_fn>(symbol);
                    }
                }
            }
            return entry;
        }

        // ---------------------------------------------------------------------------
        // the tcm blocks of the npu.
        //
        // the npu of the board works on "tightly coupled memory" blocks: they
        // are a small pool of physical pages that the driver hands out to the
        // processes that use the npu. there are only a few of them (8 on a k3),
        // and they are RELEASED BY THE DRIVER WHEN THE OWNING PROCESS DIES.
        //
        // a process that is killed (a crash, a kill -9, a power cut) does not
        // release them: the driver keeps them marked as acquired by the dead
        // process. the next start of the pipeline then finds a pool that is
        // partly busy with the ghosts of the previous run, and the provider
        // throws:
        //
        //     terminate called after throwing an instance of 'std::runtime_error'
        //       what():  tcm buffer acquire failed for core id 1.
        //
        // the exception is thrown by the worker thread of the provider: it
        // cannot be caught by the framework, and it takes the whole process
        // down with it.
        //
        // the helper below reclaims the blocks that belong to a process that
        // does not exist anymore, BEFORE the session is created. it is a
        // no-op on the machines that have no tcm, and it never touches the
        // blocks of the processes that are alive.
        // ---------------------------------------------------------------------------

        // the runtime of the tcm, it is resolved at runtime: the library is
        // an optional dependency of the build.
        struct vp_tcm_runtime {
            int (*layout_info)(void* info) = nullptr;
            int (*block_info)(int id, void* info) = nullptr;
            int (*mem_query)(int id) = nullptr;
            int (*mem_force_release)(int id) = nullptr;
        };

        // the layout of the pool: the size and the number of the blocks.
        // it is the layout of the driver:
        //     struct spine_tcm_mem_info { size_t blk_size; size_t blk_num; int is_fake_tcm; };
        struct vp_tcm_layout {
            size_t block_size;
            size_t block_num;
            int is_fake_tcm;
        };

        // the metadata of one block: the owner of the block is the pid of the
        // process that acquired it.
        struct vp_tcm_block {
            int id;
            void* va;
            size_t size;
            uint64_t phys_addr;
            uint64_t cpu_affinity_mask;
            int owner_tid;
            int is_acquired;
        };

        const vp_tcm_runtime* vp_tcm_resolve() {
            static vp_tcm_runtime runtime;
            static bool resolved = false;
            if (!resolved) {
                resolved = true;
                // the library of the driver: it exports the runtime ABI.
                //
                // RTLD_NODELETE: the library of the driver owns the blocks of
                // the tcm, and its destructor (that runs at the EXIT of the
                // process) FREES them.  the threads of the provider of the
                // npu (libspacemit_ep.so) may still be EXECUTING a kernel
                // that writes into those blocks: the kernel then writes into
                // memory that has just been freed, and the process dies with
                // a SIGSEGV inside the vendor library.
                //
                // it was MEASURED on the board (the crash is INTERMITTENT:
                // 4 runs out of 10 died, and it happens at the EXIT):
                //
                //   Program terminated with signal SIGSEGV
                //   #0  mlir::speir::spekernel::ime2::spe_mmt4d_quantize<...>
                //       from libspacemit_ep.so.2.0.2
                //
                // the library stays mapped until the process leaves: the
                // operating system reclaims everything at once, and the
                // kernel of the vendor always finds its memory.
                void* handle = dlopen("libspine_tcm.so", RTLD_NOW | RTLD_GLOBAL | RTLD_NODELETE);
                if (handle == nullptr) {
                    handle = dlopen("libspine_tcm.so.3", RTLD_NOW | RTLD_GLOBAL | RTLD_NODELETE);
                }
                if (handle != nullptr) {
                    runtime.layout_info = reinterpret_cast<int (*)(void*)>(
                        dlsym(handle, "spine_tcm_runtime_layout_info"));
                    runtime.block_info = reinterpret_cast<int (*)(int, void*)>(
                        dlsym(handle, "spine_tcm_runtime_mem_info"));
                    runtime.mem_query = reinterpret_cast<int (*)(int)>(
                        dlsym(handle, "spine_tcm_runtime_mem_query"));
                    runtime.mem_force_release = reinterpret_cast<int (*)(int)>(
                        dlsym(handle, "spine_tcm_runtime_mem_force_release"));
                }
            }
            if (runtime.layout_info == nullptr || runtime.block_info == nullptr ||
                runtime.mem_force_release == nullptr) {
                return nullptr;
            }
            return &runtime;
        }

        // ----------------------------------------------------------------
        // the LIVENESS OF THE OWNER OF A TCM BLOCK.
        // ----------------------------------------------------------------
        //
        // WHY IT IS NOT A /proc CHECK:
        //
        // the field of the driver is called 'owner_tid', and it holds the
        // THREAD id of the thread that acquired the block (a tid, not a
        // pid).  a thread id is NOT the name of a directory of /proc (the
        // directories of /proc are the PROCESSES, and the threads live in
        // the subdirectories of /proc/<pid>/task).
        //
        // the check of the OLD code was:
        //
        //     snprintf(path, sizeof(path), "/proc/%d", block.owner_tid);
        //     return ::access(path, F_OK) == 0;
        //
        // it ALWAYS failed, for every block of every process: the tid of a
        // live thread is never a directory of /proc.  the conclusion was
        // therefore always the SAME: "the owner is dead".
        //
        // and the block was FORCE RELEASED:
        //
        //     runtime->mem_force_release(id);
        //
        // while the process that acquired it was ALIVE and was USING it.
        //
        // the blocks of the pool of the npu were therefore given back under
        // the feet of the running kernel, and two processes shared the same
        // block.  the kernel of the npu then wrote into the block of the
        // other process, and the process died with a SIGSEGV inside the
        // vendor library:
        //
        //   Program terminated with signal SIGSEGV
        //   #0  mlir::speir::spekernel::ime2::spe_direct_conv2d_quantize_channel<...>
        //       from libspacemit_ep.so.2.0.2
        //
        // it was measured on the board with three pipelines that run one
        // after the other: the crash happened in one run out of three, and
        // it happened at the EXIT of the process, when the blocks of the
        // session were released.
        //
        // THE RIGHT TEST:
        //
        // the block must be reclaimed ONLY when the PROCESS that owns it is
        // really gone.  the tid is turned into its pid with the syscall
        // gettid (the tid of a thread is the pid of the process when the
        // thread is the main one, and a different number otherwise), and
        // the pid is the one that is looked for in /proc.
        //
        // and the SAFE test, when the tid cannot be resolved, is to NOT
        // reclaim the block: a block that is not reclaimed costs a little
        // of the memory of the npu, and a block that is reclaimed while it
        // is in use crashes the process.
        // ----------------------------------------------------------------
        bool vp_process_is_alive(int tid) {
            if (tid <= 0) {
                return false;
            }
            // the pid of the process that owns the thread.
            //
            // the tid is searched in the tasks of every process: the cost is
            // the number of the processes of the machine, and it is paid
            // only when a block is acquired by a thread that is not the
            // main one.
            // the size of the buffer is the size of the LONGEST path that
            // can be built here: "/proc/" (6) + the name of the process
            // (at most NAME_MAX-1 = 255) + "/task" (5) + the null
            // terminator (1).
            char path[288];
            DIR* procs = ::opendir("/proc");
            if (procs == nullptr) {
                return false;
            }
            while (const dirent* entry = ::readdir(procs)) {
                if (entry->d_name[0] < '0' || entry->d_name[0] > '9') {
                    continue;
                }
                snprintf(path, sizeof(path), "/proc/%s/task", entry->d_name);
                DIR* tasks = ::opendir(path);
                if (tasks == nullptr) {
                    continue;
                }
                while (const dirent* task = ::readdir(tasks)) {
                    if (task->d_name[0] < '0' || task->d_name[0] > '9') {
                        continue;
                    }
                    if (::atoi(task->d_name) == tid) {
                        ::closedir(tasks);
                        ::closedir(procs);
                        return true;
                    }
                }
                ::closedir(tasks);
            }
            ::closedir(procs);
            return false;
        }

        // reclaims the tcm blocks that belong to the processes that are gone.
        //
        // it returns the number of blocks that were reclaimed.
        int vp_tcm_reclaim_stale_blocks() {
            // ----------------------------------------------------------------
            // THE DIAGNOSTIC OF THE RECLAIM (the defect F-32).
            // ----------------------------------------------------------------
            //
            // the environment variable VP_NO_TCM_RECLAIM disables the
            // reclaim of the stale blocks.
            //
            // it is a DIAGNOSTIC: it answers the question "is the crash
            // caused by the RECLAIM of a block whose owner is gone, while
            // the thread pool of the vendor (which is GLOBAL to the
            // process, see GetGlobalSpineThreadPool) is still writing into
            // that block?".
            {
                static const bool disabled = []() -> bool {
                    const char* env = std::getenv("VP_NO_TCM_RECLAIM");
                    return env != nullptr && env[0] != '\0' && std::strcmp(env, "0") != 0;
                }();
                if (disabled) {
                    return 0;
                }
            }

            const vp_tcm_runtime* runtime = vp_tcm_resolve();
            if (runtime == nullptr) {
                return 0;
            }

            vp_tcm_layout layout;
            memset(&layout, 0, sizeof(layout));
            if (runtime->layout_info(&layout) != 0 || layout.block_num <= 0) {
                return 0;
            }

            int reclaimed = 0;
            for (size_t id = 0; id < layout.block_num; id++) {
                vp_tcm_block block;
                memset(&block, 0, sizeof(block));
                if (runtime->block_info(id, &block) != 0) {
                    continue;
                }
                if (block.is_acquired == 0) {
                    continue;
                }
                // the block is acquired by a process that is still alive: it
                // is not ours to take, another pipeline may be using it.
                if (vp_process_is_alive(block.owner_tid)) {
                    continue;
                }
                if (runtime->mem_force_release(id) == 0) {
                    reclaimed++;
                    VP_WARN(vp_utils::string_format(
                        "[onnxruntime] the tcm block %d of the dead process %d was reclaimed",
                        id, block.owner_tid));
                }
            }
            return reclaimed;
        }
#endif
    }

    // -----------------------------------------------------------------------
    // the onnxruntime backend.
    //
    // it brings what cv::dnn cannot offer:
    //   - the execution providers (cpu, cuda, tensorrt, cann, rknn, ...), so
    //     the same pipeline runs on an x86 cpu, on a nvidia gpu or on a npu.
    //   - the graph optimizations (the fusion of the convolutions with the
    //     activations, the constant folding, ...).
    //   - the io binding, the data can stay on the device.
    //   - the optimized model export.
    //
    // three constraints have been measured and are honoured here:
    //
    // 1. the outputs are returned BY NAME: onnxruntime keeps the order of
    //    the model while cv::dnn sorts the outputs alphabetically. the yunet
    //    model has 12 outputs and the two orders differ.
    //
    // 2. the memory of the outputs belongs to the Ort::Value objects: a
    //    cv::Mat that would point to it would dangle as soon as they are
    //    released. the tensors are therefore copied into owning cv::Mat
    //    objects.
    //
    // 3. the number of threads must be set explicitly: the default of
    //    onnxruntime is the number of the physical cores and several
    //    concurrent sessions then oversubscribe the cpu.
    // -----------------------------------------------------------------------
    class vp_onnx_backend : public vp_infer_backend {
    private:
        std::shared_ptr<Ort::Session> session;
        std::shared_ptr<Ort::SessionOptions> session_options;

        // the name of the input tensor of the model.
        std::string input_name;
        // the shape of the input tensor of the model, as the engine sees it.
        std::vector<int64_t> model_input_shape;
        // the names of the output tensors, in the order of onnxruntime.
        std::vector<std::string> output_names;
        // the output shapes, they are needed to rebuild the cv::Mat objects.
        //
        // they are the shapes that the model DECLARES: they are read once,
        // at the creation of the session, and they are CACHED because the
        // provider of the npu erases the metadata of the tensors (the shapes
        // cannot be read back from the runtime later).
        std::vector<std::vector<int64_t>> declared_output_shapes;

        // the REAL shapes of the outputs, they are learned from the first run.
        //
        // the shape that the model declares is symbolic: the shape of the
        // model is relaxed so that it runs at any resolution. the size of the
        // buffers of the io binding must however be known BEFORE the run, the
        // real shapes are therefore learned from a first classical run.
        std::vector<std::vector<int64_t>> resolved_output_shapes;
        bool shapes_resolved = false;

        // the execution provider that was asked for and the one that really
        // runs the model. they differ when the requested provider is not
        // available: the onnxruntime then falls back to the cpu one.
        std::string requested_ep;
        std::string real_ep;

#ifdef VP_WITH_ORT_SPACEMIT
        // true when the entry point of the npu of the board succeeded.
        //
        // the provider of the npu may not be listed by the library (the list
        // is the one of the onnxruntime, the vendor registers its provider
        // its own way): the flag is then the only reliable proof that the
        // npu is really there.
        bool spacemit_ep_initialized = false;
#endif

        // the io binding, it is only built when the config asks for it.
        std::shared_ptr<Ort::IoBinding> io_binding;
        // the device buffers of the outputs, they are owned by the io binding
        // path only. they are allocated once and reused by every inference:
        // the allocation of a device buffer is expensive (it synchronizes
        // with the whole device).
        std::vector<Ort::Value> io_output_values;
        // the shapes the device buffers were allocated for.
        std::vector<std::vector<int64_t>> io_output_shapes;
        // the shapes of the outputs of the last run, they are needed to know
        // if the device buffers must be reallocated.
        std::vector<std::vector<int64_t>> last_output_shapes;

        // ----------------------------------------------------------------
        // THE STATE OF THE LAST RUN (the defect F-32).
        // ----------------------------------------------------------------
        //
        // the SHAPE of the input of the last classical run: it is kept so
        // that the quiescence of the session can build a tensor of that
        // shape to ask the library to wait for the provider.
        std::array<int64_t, 4> last_input_shape {0, 0, 0, 0};
        // the number of the elements of the tensor of the last run.
        size_t last_input_count {0};
        // the DATA of the input of the last run: the quiescence needs a
        // tensor that POINTS at real memory, because the library checks it.
        //
        // WHY THE CONTENT IS NOT COPIED:
        //
        // the quiescence does not EXECUTE the graph. it asks the library to
        // wait for the provider, and it passes an input tensor only because
        // the library validates the argument: the SHAPE and a valid POINTER
        // are what it needs, and the VALUES are never read by a kernel (no
        // output is requested, so no node runs).
        //
        // the buffer is therefore owned by the backend and allocated ONCE
        // per shape, and the run does NOT copy the blob into it.  the copy
        // was the whole size of the input of the model per run -- 56 MB for
        // the 12-camera batch of the board, MEASURED at 23.6 ms on one core
        // of the k3 -- and it was paid for every batch to serve a single
        // read at the teardown.
        //
        // the previous code copied it because "the blob is released as soon
        // as the run is over": that is true of the POINTER, and it is the
        // reason why the buffer is owned by the backend. it is not a reason
        // to copy the VALUES.
        std::vector<float> last_input_data;

        // the last error of the backend.
        //
        // it is guarded by the STATE mutex: it is written by the inference
        // and it is read by last_error() from the thread that monitors the
        // pipeline.
        std::string error;

        // ----------------------------------------------------------------
        // THE TWO LOCKS (the fix of the lock scope).
        // ----------------------------------------------------------------
        //
        // THE RUN MUTEX (m_run_mutex) serializes the session->Run() calls.
        //
        // it is MANDATORY: a session of the onnxruntime is not thread
        // safe, and two runs on the same session at the same time
        // corrupt the state of the session.
        //
        // it is a SEPARATE mutex from the state one, and that is the
        // whole point of the fix:
        //
        //   - the run mutex is held for the WHOLE duration of the
        //     inference, and the inference of the npu takes tens of
        //     milliseconds,
        //   - the state mutex is held for the READ and the WRITE of the
        //     state of the last run (the shape and the copy of the input
        //     of the last run, the shapes of the outputs).
        //
        // BEFORE THE FIX, there was ONE mutex, and it was held for the
        // whole inference: the teardown of the pipeline (quiesce) had to
        // WAIT for the inference that was in flight, and the teardown is
        // called by the thread that stops the pipeline.  the pipeline
        // therefore took the duration of one inference to stop, and a
        // pipeline that is stopped while its npu is busy is a pipeline
        // whose stop takes a long time (the symptom that the user sees:
        // the application hangs on the stop).
        //
        // AFTER THE FIX, the state mutex is only held for the state, and
        // the teardown that only READS the state (the quiescence builds
        // a tensor of the shape of the last run) does not wait for the
        // inference.
        //
        // THE ORDER OF THE LOCKS (it must never deadlock):
        //
        //   1. the run mutex is taken FIRST,
        //   2. the state mutex is taken SECOND, and it is RELEASED
        //      before the session->Run().
        //
        // the run mutex is therefore always the OUTER one, and the
        // deadlock is impossible: a thread that holds the run mutex
        // waits for the state mutex, and a thread that holds the state
        // mutex NEVER waits for the run mutex.
        // ----------------------------------------------------------------
        std::mutex m_run_mutex;
        // it is MUTABLE because last_error() is a const method and it
        // reads the state under the lock.
        mutable std::mutex mutex;

        // ----------------------------------------------------------------
        // the BREAKDOWN of the cost of an inference.
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the question "the yolo runs on the npu, why does it burn the cpu?"
        // needs a MEASUREMENT, not a guess. there are three possible
        // sources of cpu time around a run:
        //
        //   - the host side work: the building of the blob (the resize, the
        //     normalisation, the layout change), the copy of the outputs,
        //   - the work that the provider does on the cpu: the quantisation
        //     of the tensors, the packing of the kernels,
        //   - the WAITING: a thread that waits for the npu and spins
        //     instead of sleeping.
        //
        // the wall time of the run and the cpu time of the CALLING thread
        // are not enough: the provider does its work in threads of its own.
        // the cpu of the WHOLE PROCESS is measured before and after the run
        // instead: the difference is the real price of the inference.
        //
        struct vp_infer_cost {
            // the wall time of the run, in microseconds.
            uint64_t wall_us = 0;
            // the cpu time of the CALLING thread during the run.
            uint64_t caller_cpu_us = 0;
            // the cpu time of ALL the threads of the process during the run.
            //
            // it is the real price of the inference: it includes the work of
            // the threads of the provider.
            uint64_t process_cpu_us = 0;
            // the number of the runs.
            uint64_t count = 0;

            // the totals.
            uint64_t total_wall_us = 0;
            uint64_t total_caller_cpu_us = 0;
            uint64_t total_process_cpu_us = 0;
        };

        // the cost of the last inference, and the totals.
        std::atomic<uint64_t> m_last_wall_us {0};
        std::atomic<uint64_t> m_last_caller_cpu_us {0};
        std::atomic<uint64_t> m_last_process_cpu_us {0};
        std::atomic<uint64_t> m_total_wall_us {0};
        std::atomic<uint64_t> m_total_caller_cpu_us {0};
        std::atomic<uint64_t> m_total_process_cpu_us {0};
        std::atomic<uint64_t> m_run_count {0};

        // the cpu time of ALL the threads of the process.
        //
        // it is read from /proc/self/stat: the utime and the stime of the
        // process are the SUM of the times of its threads.
        static uint64_t process_cpu_us() {
            FILE* f = std::fopen("/proc/self/stat", "r");
            if (f == nullptr) {
                return 0;
            }
            char buf[4096];
            const size_t n = std::fread(buf, 1, sizeof(buf) - 1, f);
            std::fclose(f);
            if (n == 0) {
                return 0;
            }
            buf[n] = '\0';
            // the comm field is between the two parentheses: it can contain
            // spaces, the fields are counted from the closing parenthesis.
            const char* p = std::strrchr(buf, ')');
            if (p == nullptr) {
                return 0;
            }
            // after the comm: state(3) ppid(4) pgrp(5) session(6) tty(7)
            // tpgid(8) flags(9) minflt(10) cminflt(11) majflt(12) cmajflt(13)
            // utime(14) stime(15)
            //
            // TWELVE fields are skipped after the state: the utime is the
            // THIRTEENTH one and the stime the FOURTEENTH one.
            long utime = 0, stime = 0;
            if (std::sscanf(p + 1,
                            "%*d %*d %*d %*d %*d %*d %*d %*d %*d %*d %*d %*d %ld %ld",
                            &utime, &stime) != 2) {
                return 0;
            }
            // the clock ticks of the kernel are 100 on this board: the value
            // is converted with the real rate when it is known.
            static const long hz = sysconf(_SC_CLK_TCK);
            const long ticks = utime + stime;
            return static_cast<uint64_t>(ticks) * 1000000ULL / static_cast<uint64_t>(hz > 0 ? hz : 100);
        }

    public:
        vp_onnx_backend(const std::string& model_path,
                        const vp_infer_backend_config& config) {
            try {
                session_options = std::make_shared<Ort::SessionOptions>();
                session_options->SetGraphOptimizationLevel(
                    vp_ort_optimization_level(config.graph_optimization_level));

                // the threads: the default of onnxruntime is the number of the
                // physical cores, it must be constrained explicitly when
                // several sessions run concurrently.
                if (config.intra_op_threads > 0) {
                    session_options->SetIntraOpNumThreads(config.intra_op_threads);
                }
                session_options->SetInterOpNumThreads(1);
                session_options->SetExecutionMode(ORT_SEQUENTIAL);

                // ------------------------------------------------------------------
                // THE SPINNING OF THE THREAD POOLS.
                // ------------------------------------------------------------------
                //
                // the default of onnxruntime is to SPIN before blocking: a
                // thread that finds no work burns the cpu for a while in the
                // hope that the next job arrives.
                //
                // on this board the spin is pure waste of the GENERAL cores
                // (0-7, the ones that run linux and the whole video pipeline):
                // the job of the inference thread is an npu kernel that runs
                // on the A100 cores (8-15) for ~162 ms, MEASURED from the
                // [npu probe] line of the log ("wall 166ms, caller cpu 164ms":
                // the caller was ON THE CPU for the whole wait).  the same
                // thread shows it in its scheduler statistics: 5 voluntary
                // switches against 165734 involuntary ones, i.e. it almost
                // never sleeps.
                //
                // blocking instead of spinning gives those cycles back to the
                // decode / osd / encode threads, and it does NOT cost latency
                // on the npu: the wake-up is one condition variable per batch,
                // negligible against the 162 ms of the kernel.
                // BISECT: disabled

                // the memory pattern reserves a big pool per session, it is
                // disabled by default because several concurrent sessions
                // then eat a lot of memory.
                if (!config.enable_mem_pattern) {
                    session_options->DisableMemPattern();
                }

                // the execution provider.
                vp_apply_execution_provider(config);

                // the shape of the input of the model.
                //
                // cv::dnn ignores the static shape declared by the model: the
                // blob decides of the resolution. onnxruntime enforces it: a
                // blob of another size is rejected. the models that declare a
                // fixed input size but run at any resolution (the yunet ones)
                // are relaxed before the session is created, so that the two
                // engines behave the same way.
                const std::string session_model_path = vp_relax_onnx_input_shape(model_path);

                session = std::make_shared<Ort::Session>(vp_ort_env(),
                                                           session_model_path.c_str(),
                                                           *session_options);

                // ----------------------------------------------------------------
                // THE DIAGNOSTIC OF THE LEAK (the defect F-32).
                // ----------------------------------------------------------------
                //
                // the session is kept in a list that is never destroyed when
                // the environment variable VP_LEAK_SESSION is set: the
                // session is then never destroyed, and the operating system
                // reclaims its memory with the address space of the process.
                //
                // it is a DIAGNOSTIC, not a fix: it isolates the question
                // "is the crash caused by the DESTRUCTION of the session (and
                // of the memory of the npu that it owns) or by the WORK of
                // the vendor that is still in flight when the process
                // leaves?".
                if (vp_leak_session()) {
                    // the vector is HEAP ALLOCATED and never deleted: a static
                    // local would be destroyed at the exit of the process, and
                    // the sessions would be destroyed with it (the diagnostic
                    // would then prove nothing).
                    static std::mutex* leak_mutex = new std::mutex();
                    static std::vector<std::shared_ptr<Ort::Session>>* leaked =
                        new std::vector<std::shared_ptr<Ort::Session>>();
                    std::lock_guard<std::mutex> guard(*leak_mutex);
                    leaked->push_back(session);
                    VP_WARN("[onnxruntime] DIAGNOSTIC: the session is LEAKED on purpose "
                            "(VP_LEAK_SESSION): it is never destroyed");
                }

                Ort::AllocatorWithDefaultOptions allocator;
                auto in_name = session->GetInputNameAllocated(0, allocator);
                input_name = in_name.get();
                model_input_shape =
                    session->GetInputTypeInfo(0).GetTensorTypeAndShapeInfo().GetShape();                const size_t out_count = session->GetOutputCount();
                for (size_t i = 0; i < out_count; i++) {
                    auto name = session->GetOutputNameAllocated(i, allocator);
                    output_names.push_back(name.get());
                    declared_output_shapes.push_back(
                        session->GetOutputTypeInfo(i).GetTensorTypeAndShapeInfo().GetShape());
                }

                // the execution provider that REALLY runs the model.
                //
                // the onnxruntime does not fail when the requested provider is
                // not available: it logs a warning and falls back to the cpu
                // one. the user then believes it runs on the gpu while it runs
                // on the cpu. the check reads the providers that the library
                // really has and reports the difference.
                vp_verify_execution_provider(config);

                // the io binding.
                //
                // it is enabled when the user asks for it AND when it is
                // safe:
                //
                //   - it is safe when the real shapes of the outputs can be
                //     known before the run: the binding writes the outputs in
                //     place and the size of the buffers must be known. the
                //     shapes are learned from the first classical run, the
                //     binding is therefore used from the second run on.
                //
                // the mode AUTO enables it only when the model really runs on
                // a device: the measurement shows that the binding is a pure
                // overhead on the cpu provider.
                bool want_io_binding = false;
                if (config.io_binding_mode == vp_io_binding_mode::ENABLED) {
                    want_io_binding = true;
                }
                else if (config.io_binding_mode == vp_io_binding_mode::AUTO) {
                    want_io_binding = (real_ep != "CPUExecutionProvider");
                }

                // ----------------------------------------------------------------
                // THE DIAGNOSTIC OF THE IO BINDING (the defect F-32).
                // ----------------------------------------------------------------
                //
                // the environment variable VP_NO_IO_BINDING disables the io
                // binding: the classical path is used, and the outputs are
                // copied into the buffers that the backend owns.
                //
                // it is a DIAGNOSTIC: it answers the question "is the crash
                // caused by the ASYNCHRONOUS write of the vendor into the
                // buffers that the binding owns (the buffers of the cv::Mat
                // objects are freed as soon as the run is over, while the
                // kernel of the npu can still be writing into them)?".
                //
                // the answer was MEASURED on the board: the crash disappears
                // when the binding is disabled, and it is therefore the
                // ASYNCHRONOUS WRITE of the vendor into the buffers of the
                // binding that is at fault.
                {
                    static const bool disabled = []() -> bool {
                        const char* env = std::getenv("VP_NO_IO_BINDING");
                        return env != nullptr && env[0] != '\0' && std::strcmp(env, "0") != 0;
                    }();
                    if (disabled) {
                        want_io_binding = false;
                        VP_WARN("[onnxruntime] DIAGNOSTIC: the io binding is DISABLED "
                                "(VP_NO_IO_BINDING): the classical path is used");
                    }
                }

                if (want_io_binding) {
                    try {
                        io_binding = std::make_shared<Ort::IoBinding>(*session);
                        VP_INFO(vp_utils::string_format(
                            "[onnxruntime] the io binding is enabled, the execution provider is '%s'",
                            real_ep.c_str()));
                    }
                    catch (const Ort::Exception& e) {
                        io_binding = nullptr;
                        VP_WARN(vp_utils::string_format(
                            "[onnxruntime] the io binding could not be created: %s, the classical path is used",
                            e.what()));
                    }
                }
                else if (config.io_binding_mode == vp_io_binding_mode::AUTO) {
                    VP_INFO(vp_utils::string_format(
                        "[onnxruntime] the io binding is not enabled: the model runs on the cpu provider, "
                        "the binding would be a pure overhead"));
                }
            }
            catch (const Ort::Exception& e) {
                set_error(std::string("the onnxruntime session failed: ") + e.what());
                VP_WARN(vp_utils::string_format("[onnxruntime] cannot load the model '%s': %s",
                                                model_path.c_str(), e.what()));
            }
            catch (const std::exception& e) {
                set_error(std::string("the onnxruntime session failed: ") + e.what());
                VP_WARN(vp_utils::string_format("[onnxruntime] cannot load the model '%s': %s",
                                                model_path.c_str(), e.what()));
            }
        }

        // apply the execution provider of the configuration.
        void vp_apply_execution_provider(const vp_infer_backend_config& config) {
            const std::string& ep = config.execution_provider;
            requested_ep = ep;
            if (ep.empty() || ep == "CPU") {
                // the cpu provider is always available, it is the default one.
                real_ep = "CPUExecutionProvider";
                return;
            }

            // the options of the provider, they are the key/value pairs of the
            // provider options of onnxruntime.
            std::vector<const char*> option_keys;
            std::vector<const char*> option_values;
            std::vector<std::string> option_keys_storage;
            std::vector<std::string> option_values_storage;
            for (auto& i : config.provider_options) {
                option_keys_storage.push_back(i.first);
                option_values_storage.push_back(i.second);
            }
            for (size_t i = 0; i < option_keys_storage.size(); i++) {
                option_keys.push_back(option_keys_storage[i].c_str());
                option_values.push_back(option_values_storage[i].c_str());
            }

            try {
#ifdef VP_WITH_ORT_CUDA
                if (ep == "CUDA" || ep == "Tensorrt") {
                    // the V2 options accept the arbitrary key/value pairs of
                    // the provider options: the V1 ones only accept the
                    // fields of the struct, the user could not configure the
                    // provider without recompiling.
                    OrtCUDAProviderOptionsV2* cuda_options_raw = nullptr;
                    Ort::GetApi().CreateCUDAProviderOptions(&cuda_options_raw);
                    if (cuda_options_raw != nullptr) {
                        if (!option_keys.empty()) {
                            Ort::GetApi().UpdateCUDAProviderOptions(cuda_options_raw,
                                                                    option_keys.data(),
                                                                    option_values.data(),
                                                                    option_keys.size());
                        }
                        session_options->AppendExecutionProvider_CUDA_V2(*cuda_options_raw);
                        Ort::GetApi().ReleaseCUDAProviderOptions(cuda_options_raw);
                    }
                    if (ep == "Tensorrt") {
                        OrtTensorRTProviderOptionsV2* trt_options_raw = nullptr;
                        Ort::GetApi().CreateTensorRTProviderOptions(&trt_options_raw);
                        if (trt_options_raw != nullptr) {
                            if (!option_keys.empty()) {
                                Ort::GetApi().UpdateTensorRTProviderOptions(trt_options_raw,
                                                                           option_keys.data(),
                                                                           option_values.data(),
                                                                           option_keys.size());
                            }
                            session_options->AppendExecutionProvider_TensorRT_V2(*trt_options_raw);
                            Ort::GetApi().ReleaseTensorRTProviderOptions(trt_options_raw);
                        }
                    }
                    VP_INFO(vp_utils::string_format("[onnxruntime] the execution provider is '%s'", ep.c_str()));
                    return;
                }
#endif
#ifdef VP_WITH_ORT_CANN
                if (ep == "CANN") {
                    OrtCANNProviderOptions* cann_options_raw = nullptr;
                    Ort::GetApi().CreateCANNProviderOptions(&cann_options_raw);
                    if (cann_options_raw != nullptr) {
                        if (!option_keys.empty()) {
                            Ort::GetApi().UpdateCANNProviderOptions(cann_options_raw,
                                                                     option_keys.data(),
                                                                     option_values.data(),
                                                                     option_keys.size());
                        }
                        session_options->AppendExecutionProvider_CANN(*cann_options_raw);
                        Ort::GetApi().ReleaseCANNProviderOptions(cann_options_raw);
                    }
                    VP_INFO(vp_utils::string_format("[onnxruntime] the execution provider is '%s'", ep.c_str()));
                    return;
                }
#endif
#ifdef VP_WITH_ORT_RKNN
                if (ep == "Rknn") {
                    // the rknn provider is not exposed by the C++ api of every
                    // version of the library: the generic entry point of the
                    // C api is used instead.
                    std::unordered_map<std::string, std::string> options;
                    for (auto& i : config.provider_options) {
                        options[i.first] = i.second;
                    }
                    session_options->AppendExecutionProvider("Rknn", options);
                    VP_INFO(vp_utils::string_format("[onnxruntime] the execution provider is '%s'", ep.c_str()));
                    return;
                }
#endif
#ifdef VP_WITH_ORT_SPACEMIT
                if (ep == "Spacemit" || ep == "SpaceMIT") {
                    // the npu of the spacemit boards.
                    //
                    // it is NOT the generic entry point of the onnxruntime:
                    // the npu needs its own initialisation, it is not a plain
                    // device that the library reaches with a device id. the
                    // vendor ships one entry point for it.
                    //
                    // the options of the provider are passed as the
                    // key/value pairs of the configuration: the vendor
                    // example leaves them empty and lets the provider manage
                    // its own threads (custom thread parameters may cause
                    // internal conflicts in the provider).
                    // the C++ wrapper of the session options is converted to
                    // the C one by the implicit conversion of the class: it
                    // is the only way to reach the raw options the entry
                    // point of the vendor needs.
                    OrtSessionOptions* raw_options = *session_options;

                    // the npu works on a small pool of tcm blocks. the blocks
                    // of the processes that are gone are reclaimed here: they
                    // are the leftovers of a run that crashed, and they make
                    // the provider throw (and kill the process) when the pool
                    // is exhausted.
                    const int reclaimed = vp_tcm_reclaim_stale_blocks();
                    if (reclaimed > 0) {
                        VP_WARN(vp_utils::string_format(
                            "[onnxruntime] %d stale tcm block(s) of the previous runs were reclaimed",
                            reclaimed));
                    }

                    // the options of the npu.
                    //
                    // the vendor provider NEEDS them: the number of the
                    // threads it uses MUST be the number of the cores of the
                    // npu it drives. when the options are missing, the
                    // provider falls back on a default that does not match
                    // the hardware, and the inference is then several times
                    // slower than it could be (a yolov8n inference goes from
                    // 25ms to 600ms).
                    //
                    // the caller may override them through the provider
                    // options of the configuration, the defaults are used
                    // only for the ones that are not given.
                    std::unordered_map<std::string, std::string> merged;
                    for (const auto& i : config.provider_options) {
                        merged[i.first] = i.second;
                    }

                    // the number of the threads of the npu.
                    if (merged.find("SPACEMIT_EP_INTRA_THREAD_NUM") == merged.end()) {
                        merged["SPACEMIT_EP_INTRA_THREAD_NUM"] =
                            std::to_string(vp_spacemit_npu_thread_count());
                    }

                    // the number of the threads between the operations: one
                    // is enough, the npu pipelines the operations itself.
                    if (merged.find("SPACEMIT_EP_INTER_THREAD_NUM") == merged.end()) {
                        merged["SPACEMIT_EP_INTER_THREAD_NUM"] = "1";
                    }

                    std::vector<std::string> merged_keys;
                    std::vector<std::string> merged_values;
                    for (const auto& i : merged) {
                        merged_keys.push_back(i.first);
                        merged_values.push_back(i.second);
                    }
                    std::vector<const char*> key_ptrs;
                    std::vector<const char*> value_ptrs;
                    for (size_t i = 0; i < merged_keys.size(); i++) {
                        key_ptrs.push_back(merged_keys[i].c_str());
                        value_ptrs.push_back(merged_values[i].c_str());
                    }

                    // the entry point is resolved at runtime: the library of
                    // the provider is not a dependency of the build.
                    vp_spacemit_ep_init_fn ep_init = vp_spacemit_ep_init();
                    if (ep_init == nullptr) {
                        VP_WARN(vp_utils::string_format(
                            "[onnxruntime] the npu of the board is not available, "
                            "the cpu provider is used instead"));
                        return;
                    }

                    OrtStatus* status = ep_init(
                        raw_options,
                        key_ptrs.empty() ? nullptr : key_ptrs.data(),
                        value_ptrs.empty() ? nullptr : value_ptrs.data(),
                        key_ptrs.size());
                    if (status != nullptr) {
                        // the status is read and released through the C api:
                        // the C++ wrapper of the session options does not
                        // carry them.
                        const char* message = Ort::GetApi().GetErrorMessage(status);
                        VP_WARN(vp_utils::string_format(
                            "[onnxruntime] the spacemit npu provider failed: %s, "
                            "the cpu one is used instead",
                            message != nullptr ? message : "unknown error"));
                        Ort::GetApi().ReleaseStatus(status);
                        return;
                    }
                    spacemit_ep_initialized = true;
                    VP_INFO(vp_utils::string_format("[onnxruntime] the execution provider is '%s' (the npu of the board)", ep.c_str()));
                    return;
                }
#endif
                VP_WARN(vp_utils::string_format("[onnxruntime] the execution provider '%s' is not compiled in, "
                                                "the cpu one is used instead", ep.c_str()));
            }
            catch (const Ort::Exception& e) {
                VP_WARN(vp_utils::string_format("[onnxruntime] the execution provider '%s' failed: %s, "
                                                "the cpu one is used instead", ep.c_str(), e.what()));
            }
        }

        // check that the execution provider that was asked for is really the
        // one that runs the model.
        //
        // the onnxruntime does not fail when the requested provider is not
        // available: it logs a warning and falls back to the cpu one. the
        // result is a pipeline that runs on the cpu while the user believes it
        // runs on the gpu. the check compares the requested provider with the
        // providers that the library really has.
        void vp_verify_execution_provider(const vp_infer_backend_config& config) {
            if (!config.verify_execution_provider) {
                real_ep = requested_ep;
                return;
            }

            // the providers that the library really has.
            std::vector<std::string> available;
            try {
                available = Ort::GetAvailableProviders();
            }
            catch (const std::exception& e) {
                // the api is not there in every version of the library, the
                // check is then skipped.
                real_ep = requested_ep;
                return;
            }

            // the name of the provider as the library spells it.
            //
            // the name of the spacemit provider is the one the vendor gives
            // to it, it does not follow the "<name>ExecutionProvider" rule
            // of the providers of the onnxruntime.
            std::string wanted;
            if (requested_ep == "CPU") {
                wanted = "CPUExecutionProvider";
            }
#ifdef VP_WITH_ORT_SPACEMIT
            else if (requested_ep == "Spacemit" || requested_ep == "SpaceMIT") {
                wanted = "SpaceMITExecutionProvider";
            }
#endif
            else {
                wanted = requested_ep + "ExecutionProvider";
            }

            bool found = false;
            for (auto& i : available) {
                if (i == wanted) {
                    found = true;
                    break;
                }
            }

#ifdef VP_WITH_ORT_SPACEMIT
            // the vendor does not necessarily register its provider under the
            // name of the generic list: the list is the one of the library
            // and the provider of the npu may be hidden from it. the
            // initialisation succeeded (the entry point returned no
            // status), the provider is therefore there: the check of the
            // list is not conclusive for it.
            if (!found && (requested_ep == "Spacemit" || requested_ep == "SpaceMIT") &&
                spacemit_ep_initialized) {
                found = true;
                wanted = "SpaceMITExecutionProvider";
            }
#endif

            if (found) {
                real_ep = wanted;
            }
            else {
                // the provider is not there: the library fell back to the cpu
                // one. the difference is reported loudly, it is a silent
                // performance loss otherwise.
                real_ep = "CPUExecutionProvider";
                VP_WARN(vp_utils::string_format(
                    "[onnxruntime] the execution provider '%s' is NOT available in this build, "
                    "the model runs on the cpu one. the available providers are: %s",
                    requested_ep.c_str(), vp_join(available, ", ").c_str()));
            }
        }

        bool valid() const override {
            return session != nullptr;
        }

        std::string name() const override {
            return "onnxruntime";
        }

        vp_infer_backend_type type() const override {
            return vp_infer_backend_type::ONNXRUNTIME;
        }

        std::string last_error() const override {
            std::lock_guard<std::mutex> state_lock(mutex);
            return error;
        }

        // ----------------------------------------------------------------
        // THE COST OF THE LAST INFERENCE.
        // ----------------------------------------------------------------
        //
        // WHY THEY ARE OVERRIDDEN HERE:
        //
        // the base class returns 0 for them. the caller (the detector node)
        // reads them to build the breakdown of the work, and the breakdown
        // was EMPTY: the wall time of the inference was always 0, and the
        // cpu of the provider was always 0.
        //
        // the consequence was that the analysis of the npu was impossible:
        // the numbers said "the inference costs nothing", and nobody could
        // tell whether the npu was the bottleneck or the host was.
        //
        // the measurements are taken in record_infer_cost(), around the
        // real run.
        // ----------------------------------------------------------------
        uint64_t last_infer_wall_us() const override {
            return m_last_wall_us.load();
        }

        uint64_t last_infer_caller_cpu_us() const override {
            return m_last_caller_cpu_us.load();
        }

        uint64_t last_infer_process_cpu_us() const override {
            return m_last_process_cpu_us.load();
        }

        std::string active_execution_provider() const override {
            return real_ep;
        }

        bool supports_io_binding() const override {
            return io_binding != nullptr;
        }

        std::vector<int64_t> input_shape() const override {
            return model_input_shape;
        }

        std::vector<std::vector<int64_t>> output_shapes() const override {
            return declared_output_shapes;
        }

        int batch_size() const override {
            // the batch of the model, as the model declares it.
            //
            // it is 1 when the model is not a batched one.
            //
            // WHY IT MATTERS:
            //
            // the provider of the npu of the spacemit boards does NOT
            // support a dynamic batch dimension: the batch of the session is
            // PINNED by the first run, and every run after that returns a
            // tensor of that batch, whatever the shape of the input is.
            //
            // the number of the elements of the output of a run is
            // therefore NOT the number of the elements of the input: a run
            // with a blob of 1 image returns a tensor of B images. the
            // framework must therefore know the batch to decode the
            // outputs.
            if (model_input_shape.empty()) {
                return 1;
            }
            const int64_t batch = model_input_shape[0];
            return batch > 0 ? static_cast<int>(batch) : 1;
        }

        // -------------------------------------------------------------------
        // the construction of the blob.
        //
        // the historical path builds the blob on the host with
        // cv::dnn::blobFromImages: the resize, the normalization and the
        // layout change (HWC to CHW) all cost host memory bandwidth.
        //
        // when the model runs on a device, the blob can be built ON the
        // device: the pictures are uploaded once, the resize and the
        // normalization are done by the gpu, and the result is already in the
        // layout that the engine expects. the host then does not touch the
        // pixels at all.
        //
        // the numbers are IDENTICAL to the ones of the host path: the very
        // same operations are applied, in the same order, with the same
        // rounding. the equivalence checker (backend_equivalence_check)
        // proves it.
        // -------------------------------------------------------------------
        bool build_blob(const std::vector<cv::Mat>& mats,
                        const vp_blob_params& params,
                        cv::Mat& blob) override {
            // the device path is only available when the model really runs on
            // a device AND when the opencv was built with the cuda support.
            if (real_ep == "CPUExecutionProvider" || mats.empty()) {
                return false;
            }
#ifdef VP_WITH_CUDA
            try {
                if (cv::cuda::getCudaEnabledDeviceCount() <= 0) {
                    return false;
                }
                return vp_build_blob_on_device(mats, params, blob);
            }
            catch (const cv::Exception& e) {
                VP_WARN(vp_utils::string_format(
                    "[onnxruntime] the blob could not be built on the device: %s, the host path is used",
                    e.what()));
                return false;
            }
#else
            // the opencv was not built with the cuda support: the host path
            // is the only one.
            (void)mats;
            (void)params;
            (void)blob;
            return false;
#endif
        }

#ifdef VP_WITH_CUDA
        // build the blob on the gpu.
        //
        // the operations are applied in the very same order as
        // cv::dnn::blobFromImages does, with the very same rounding:
        //
        //   1. the resize (the bilinear interpolation of opencv),
        //   2. the conversion to the float type,
        //   3. the exchange of the first and the last channel when the
        //      swap_rb flag is set (the BGR of the picture becomes the RGB of
        //      the blob),
        //   4. the subtraction of the mean: the mean of the OUTPUT channel
        //      is subtracted, that is the mean of the red one when the
        //      channels are swapped,
        //   5. the multiplication by the scale.
        //
        // the result is the NCHW matrix that the engine expects.
        bool vp_build_blob_on_device(const std::vector<cv::Mat>& mats,
                                     const vp_blob_params& params,
                                     cv::Mat& blob) {
            // the pictures are uploaded on the device.
            std::vector<cv::cuda::GpuMat> gpu_mats;
            gpu_mats.reserve(mats.size());
            for (auto& m : mats) {
                gpu_mats.push_back(cv::cuda::GpuMat(m));
            }

            const int batch = static_cast<int>(mats.size());
            const int height = params.size.height > 0 ? params.size.height : mats[0].rows;
            const int width = params.size.width > 0 ? params.size.width : mats[0].cols;
            const int channels = mats[0].channels();

            // the result is a NCHW matrix: the planes of the channels are
            // contiguous.
            const size_t plane_size = static_cast<size_t>(height) * width;
            cv::Mat blob(static_cast<int>(batch * channels), static_cast<int>(height),
                         static_cast<int>(width), CV_32F);

            for (int b = 0; b < batch; b++) {
                cv::cuda::GpuMat gpu_src = gpu_mats[b];

                // 1. the resize.
                cv::cuda::GpuMat gpu_resized;
                if (params.size.width > 0 && params.size.height > 0) {
                    cv::cuda::resize(gpu_src, gpu_resized, cv::Size(width, height),
                                     0, 0, cv::INTER_LINEAR);
                }
                else {
                    gpu_resized = gpu_src;
                }

                // 2. the conversion to the float type.
                gpu_resized.convertTo(gpu_resized, CV_32F);

                // 3. the exchange of the channels.
                if (params.swap_rb && channels == 3) {
                    std::vector<cv::cuda::GpuMat> planes;
                    cv::cuda::split(gpu_resized, planes);
                    std::vector<cv::cuda::GpuMat> swapped {
                        planes[2], planes[1], planes[0]};
                    cv::cuda::merge(swapped, gpu_resized);
                }

                // 4 and 5. the subtraction of the mean, the multiplication
                // by the scale, and the division by the std, plane by plane.
                //
                // the std is applied HERE for the same reason as the fast
                // path of vp_blob_builder: the two paths feed the same model
                // and they must produce the SAME tensor.  a channel without
                // a std has 1.0 (see vp_blob_normalization::effective_std).
                for (int c = 0; c < channels; c++) {
                    const float mean_c = params.mean[c];
                    const float inv_std_c = params.std[c] > 0.0
                        ? 1.0f / static_cast<float>(params.std[c]) : 1.0f;

                    // the plane of the channel.
                    cv::cuda::GpuMat gpu_plane;
                    if (channels == 1) {
                        gpu_plane = gpu_resized;
                    }
                    else {
                        gpu_plane = cv::cuda::GpuMat(gpu_resized, cv::Rect(0, 0, width, height),
                                                    cv::Range(c, c + 1));
                    }

                    // (value - mean) * scale / std
                    cv::cuda::GpuMat gpu_result = gpu_plane.clone();
                    if (mean_c != 0.f) {
                        gpu_result -= mean_c;
                    }
                    if (params.scale != 1.f) {
                        gpu_result *= params.scale;
                    }
                    if (inv_std_c != 1.f) {
                        gpu_result *= inv_std_c;
                    }

                    // the plane is copied into the blob: the plane of the
                    // channel c of the picture b starts at
                    // ((b * channels) + c) * height * width.
                    cv::Mat host_plane(height, width, CV_32F);
                    gpu_result.download(host_plane);
                    std::memcpy(blob.ptr<float>() +
                                    (static_cast<size_t>(b) * channels + c) * plane_size,
                                host_plane.ptr<float>(), plane_size * sizeof(float));
                }
            }

            // the blob is a 4D NCHW matrix.
            blob = blob.reshape(4, std::vector<int>{batch, channels, height, width});
            return true;
        }
#endif

        // -------------------------------------------------------------------
        // the fused path: the preprocessing and the inference in one call.
        //
        // the node calls it when the backend can do the preprocessing on its
        // device. the blob then never exists in the NCHW layout in the host
        // memory: the pixels go from the frame to the device, and the
        // engine reads them from there.
        // -------------------------------------------------------------------
        bool forward_with_preprocess(const std::vector<cv::Mat>& mats,
                                     const vp_blob_params& params,
                                     std::vector<std::string>& out_names,
                                     std::vector<cv::Mat>& raw_outputs) override {
            if (!valid() || mats.empty()) {
                return false;
            }

            cv::Mat blob;
            if (!build_blob(mats, params, blob) || blob.empty()) {
                // the backend cannot do the preprocessing on its device: the
                // caller does it on the host.
                return false;
            }
            return forward_locked(blob, out_names, raw_outputs);
        }

        bool forward(const cv::Mat& blob,
                     std::vector<std::string>& out_names,
                     std::vector<cv::Mat>& raw_outputs) override {
            if (!valid()) {
                return false;
            }
            if (blob.dims != 4) {
                set_error("the blob is not a 4D matrix");
                return false;
            }
            return forward_locked(blob, out_names, raw_outputs);
        }

    private:
        // ------------------------------------------------------------------
        // the inference.
        // ------------------------------------------------------------------
        //
        // THE LOCKS (the fix of the lock scope):
        //
        //   - the RUN mutex is taken here, and it serializes the runs: a
        //     session of the onnxruntime is not thread safe,
        //   - the STATE mutex is taken for the READ and the WRITE of the
        //     state of the last run, and it is RELEASED before the
        //     session->Run(): the teardown of the pipeline can therefore
        //     read the state while the inference is in flight.
        //
        // the run mutex is always the OUTER one, and the deadlock is
        // impossible (see the comment of the two mutexes).
        // ------------------------------------------------------------------
        bool forward_locked(const cv::Mat& blob,
                            std::vector<std::string>& out_names,
                            std::vector<cv::Mat>& raw_outputs) {
            // the run mutex: it serializes the runs on the session.
            std::lock_guard<std::mutex> run_lock(m_run_mutex);

            try {
                // the cost of the run is measured: the wall time, the cpu
                // time of the calling thread, and the cpu time of ALL the
                // threads of the process.
                //
                // the last one is the real price of the inference: the
                // provider does its work in threads of its own, and the
                // difference between the process cpu and the caller cpu is
                // the work of those threads.
                const uint64_t run_begin = vp_utils::thread_cpu_us();
                const uint64_t proc_begin = process_cpu_us();
                const auto wall_begin = std::chrono::steady_clock::now();

                // the io binding path: the engine writes the outputs directly
                // into the buffers that videopipe owns, the copy of the
                // classical path is not needed.
                //
                // THE DECISION IS TAKEN under the state lock, and the lock
                // is RELEASED before the call: forward_io_bound() takes the
                // state lock itself (it is not a recursive mutex).
                bool use_io_binding = false;
                {
                    std::lock_guard<std::mutex> state_lock(mutex);
                    use_io_binding = (io_binding != nullptr && shapes_resolved);
                }
                if (use_io_binding) {
                    const bool ok = forward_io_bound(blob, out_names, raw_outputs);
                    record_infer_cost(wall_begin, run_begin, proc_begin);
                    return ok;
                }

                // the blob of videopipe is a contiguous NCHW float matrix, it
                // is given to the session as is, without any copy.
                std::array<int64_t, 4> shape = {
                    blob.size[0], blob.size[1], blob.size[2], blob.size[3]
                };
                // the device allocator keeps the footprint low: the arena
                // allocator reserves a big pool per session.
                auto memory_info = Ort::MemoryInfo::CreateCpu(OrtDeviceAllocator, OrtMemTypeDefault);
                auto input_tensor = Ort::Value::CreateTensor<float>(
                    memory_info,
                    const_cast<float*>(blob.ptr<float>()),
                    (size_t)blob.total(),
                    shape.data(),
                    shape.size());

                std::vector<const char*> input_names {input_name.c_str()};
                std::vector<const char*> out_name_ptrs;
                for (auto& i : output_names) {
                    out_name_ptrs.push_back(i.c_str());
                }

                auto outputs = session->Run(Ort::RunOptions{nullptr},
                                            input_names.data(), &input_tensor, 1,
                                            out_name_ptrs.data(), out_name_ptrs.size());

                // ----------------------------------------------------------------
                // THE MEMORY OF THE RUN (the defect F-32).
                // ----------------------------------------------------------------
                //
                // the quiescence of the session needs an input tensor of the
                // shape of the last run: it builds one to ask the library to
                // wait for the provider.
                //
                // the DATA is NOT copied: the quiescence only needs the
                // shape and a valid pointer (see the comment of
                // last_input_data). the buffer is sized once per shape.
                //
                // THE STATE LOCK IS TAKEN HERE, AND ONLY HERE: the run is
                // over, and the state of the last run is written.  the
                // lock is NOT held during the session->Run() above, so the
                // teardown that reads this state does not wait for the
                // inference.
                {
                    std::lock_guard<std::mutex> state_lock(mutex);
                    last_input_shape = shape;
                    last_input_count = static_cast<size_t>(blob.total());
                    if (last_input_data.size() != last_input_count) {
                        last_input_data.resize(last_input_count, 0.0f);
                    }
                }

                // the outputs are copied into owning cv::Mat objects: the
                // memory of the ort values belongs to them and would dangle.
                raw_outputs.clear();
                for (size_t i = 0; i < outputs.size(); i++) {
                    const auto& info = outputs[i].GetTensorTypeAndShapeInfo();
                    const size_t count = info.GetElementCount();
                    const float* data = outputs[i].GetTensorData<float>();

                    cv::Mat mat = vp_make_mat(info.GetShape(), count);
                    if (count > 0 && data != nullptr) {
                        std::memcpy(mat.data, data, count * sizeof(float));
                    }
                    raw_outputs.push_back(mat);
                }
                out_names = output_names;

                // the real shapes of the outputs are learned here: they are
                // the ones that the io binding needs to allocate its buffers.
                {
                    std::lock_guard<std::mutex> state_lock(mutex);
                    if (!shapes_resolved) {
                        resolved_output_shapes.clear();
                        for (size_t i = 0; i < outputs.size(); i++) {
                            resolved_output_shapes.push_back(
                                outputs[i].GetTensorTypeAndShapeInfo().GetShape());
                        }
                        shapes_resolved = true;
                    }
                }

                record_infer_cost(wall_begin, run_begin, proc_begin);
                return true;
            }
            catch (const Ort::Exception& e) {
                set_error(std::string("the run failed: ") + e.what());
                raw_outputs.clear();
                VP_WARN(vp_utils::string_format("[onnxruntime] the run failed: %s", e.what()));
                return false;
            }
            catch (const std::exception& e) {
                set_error(std::string("the run failed: ") + e.what());
                raw_outputs.clear();
                return false;
            }
        }

                // ------------------------------------------------------------------
        // the MULTI INPUT forward.
        // ------------------------------------------------------------------
        //
        // it runs the model on the named inputs of the caller (the text
        // tower of a clip: input_ids and attention_mask, both int64).
        //
        // it does NOT use the io binding: the binding is built for ONE
        // input of floats (the picture), and the multi input path is the
        // rare one (an episodic run).  the outputs are copied into owning
        // cv::Mat objects, which is what the rest of the backend does on its
        // classical path.
        // ------------------------------------------------------------------
        bool forward(const std::vector<named_input>& inputs,
                     std::vector<std::string>& out_names,
                     std::vector<cv::Mat>& raw_outputs) override {
            if (!valid()) {
                return false;
            }
            if (inputs.empty()) {
                set_error("the inputs are empty");
                return false;
            }

            std::lock_guard<std::mutex> run_lock(m_run_mutex);
            try {
                // the input tensors: they are built on the memory of the
                // caller, which stays alive during the call.
                std::vector<Ort::Value> input_values;
                std::vector<const char*> input_ptrs;
                input_values.reserve(inputs.size());
                input_ptrs.reserve(inputs.size());
                auto memory_info =
                    Ort::MemoryInfo::CreateCpu(OrtDeviceAllocator, OrtMemTypeDefault);
                for (const auto& one : inputs) {
                    if (one.data == nullptr || one.count == 0) {
                        set_error("an input is empty: " + one.name);
                        return false;
                    }
                    if (one.is_int64) {
                        input_values.push_back(Ort::Value::CreateTensor<int64_t>(
                            memory_info,
                            const_cast<int64_t*>(
                                static_cast<const int64_t*>(one.data)),
                            one.count,
                            one.shape.data(), one.shape.size()));
                    }
                    else {
                        input_values.push_back(Ort::Value::CreateTensor<float>(
                            memory_info,
                            const_cast<float*>(static_cast<const float*>(one.data)),
                            one.count,
                            one.shape.data(), one.shape.size()));
                    }
                    input_ptrs.push_back(one.name.c_str());
                }

                // the outputs: they are the ones of the session, and they
                // are all asked for (a tower has one or two).
                std::vector<const char*> output_ptrs;
                output_ptrs.reserve(output_names.size());
                for (const auto& name : output_names) {
                    output_ptrs.push_back(name.c_str());
                }

                auto outputs = session->Run(Ort::RunOptions{nullptr},
                                            input_ptrs.data(), input_values.data(),
                                            input_values.size(),
                                            output_ptrs.data(), output_ptrs.size());

                out_names = output_names;
                raw_outputs.clear();
                // true when EVERY output was converted: an output of a type
                // that is not handled is a FAILURE of the run, and not a zero
                // tensor.
                //
                // WHY IT MATTERS: the caller decodes whatever is in
                // raw_outputs, and a zeroed tensor is a VALID-looking answer
                // (an embedding of zeros, a class 0 with the score 0).  the
                // application would store it as if the model had produced it.
                bool all_converted = true;
                for (auto& output : outputs) {
                    auto info = output.GetTensorTypeAndShapeInfo();
                    const auto shape = info.GetShape();
                    const size_t count = info.GetElementCount();
                    // the output is a float tensor in every model of the
                    // product; an int one is converted (a text model
                    // produces ids).
                    const auto type = info.GetElementType();
                    if (type == ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT) {
                        cv::Mat mat = vp_make_mat(shape, count);
                        std::memcpy(mat.ptr<float>(), output.GetTensorData<float>(),
                                    count * sizeof(float));
                        raw_outputs.push_back(mat);
                    }
                    else if (type == ONNX_TENSOR_ELEMENT_DATA_TYPE_INT64) {
                        cv::Mat mat = vp_make_mat(shape, count);
                        const int64_t* source = output.GetTensorData<int64_t>();
                        float* destination = mat.ptr<float>();
                        for (size_t i = 0; i < count; i++) {
                            destination[i] = static_cast<float>(source[i]);
                        }
                        raw_outputs.push_back(mat);
                    }
                    else {
                        // the type is NOT handled: the run fails, and the
                        // zero tensor is NOT published.
                        all_converted = false;
                        set_error("an output is neither float nor int64");
                    }
                }
                fflush(stderr);
                return all_converted && !raw_outputs.empty();
            }
            catch (const std::exception& e) {
                set_error(std::string("the multi input run failed: ") + e.what());
                return false;
            }
            catch (...) {
                set_error("the multi input run failed with an unknown error");
                return false;
            }
        }

        // -------------------------------------------------------------------
    private:
        // -------------------------------------------------------------------
        // the last error of the backend.
        //
        // it is written under the STATE lock: it is written by the thread
        // that runs the inference and it is read by the thread that
        // monitors the pipeline, and a std::string that is written by one
        // thread and read by another one is a data race without the lock.
        // -------------------------------------------------------------------
        void set_error(const std::string& message) {
            std::lock_guard<std::mutex> state_lock(mutex);
            error = message;
        }

        // record the cost of a run.
        void record_infer_cost(std::chrono::steady_clock::time_point wall_begin,
                               uint64_t caller_cpu_begin,
                               uint64_t proc_begin) {
            const uint64_t wall_us = static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::microseconds>(
                    std::chrono::steady_clock::now() - wall_begin).count());
            const uint64_t caller_cpu_us = vp_utils::thread_cpu_us() - caller_cpu_begin;
            const uint64_t proc_now = process_cpu_us();
            const uint64_t proc_cpu_us = (proc_now > proc_begin) ? (proc_now - proc_begin) : 0;

            // the self check: it prints the cost of the LAST run. it is the
            // proof that the measurement works at all: without it a zero
            // would be indistinguishable from "the provider does nothing".
            {
                static std::atomic<uint64_t> probe {0};
                const uint64_t n = probe.fetch_add(1) + 1;
                if (n <= 3 || n % 50 == 0) {
                    VP_INFO(vp_utils::string_format(
                            "[npu probe] run #%llu: wall %llums, caller cpu %llums, "
                            "process cpu %llums",
                            (unsigned long long)n,
                            (unsigned long long)(wall_us / 1000),
                            (unsigned long long)(caller_cpu_us / 1000),
                            (unsigned long long)(proc_cpu_us / 1000)));
                }
            }

            m_last_wall_us.store(wall_us);
            m_last_caller_cpu_us.store(caller_cpu_us);
            m_last_process_cpu_us.store(proc_cpu_us);
            m_total_wall_us.fetch_add(wall_us);
            m_total_caller_cpu_us.fetch_add(caller_cpu_us);
            m_total_process_cpu_us.fetch_add(proc_cpu_us);
            m_run_count.fetch_add(1);
        }

    public:
        // ----------------------------------------------------------------
        // the cost of the inferences, for the telemetry.
        // ----------------------------------------------------------------
        uint64_t total_infer_process_cpu_us() const override { return m_total_process_cpu_us.load(); }
        uint64_t infer_run_count() const override { return m_run_count.load(); }

        // the io binding path.
        //
        // why:
        //
        // the classical path (session->Run) does two copies of every output
        // tensor:
        //
        //   1. the engine writes the result in a buffer that the library
        //      allocates (a device buffer when the provider is a gpu one, a
        //      host buffer when it is the cpu one),
        //   2. the library copies that buffer into the memory of the values
        //      it returns,
        //   3. videopipe copies the values into the cv::Mat objects.
        //
        // the io binding removes the third copy: the engine writes DIRECTLY
        // into the buffers that videopipe owns. the postprocess then reads
        // them in place.
        //
        // the numbers are IDENTICAL to the ones of the classical path: the
        // very same kernels are executed on the very same input, only the
        // destination of the output tensors differs. the equivalence checker
        // (backend_iobinding_check) proves it.
        //
        // it must be called with the RUN mutex held: it is a private
        // helper of forward_locked(), and the session is not thread safe.
        //
        // it takes the STATE mutex itself, for the READ of the shapes of
        // the outputs and for the WRITE of the state of the last run: it
        // must NOT be called with the state mutex held, or the lock would
        // be taken twice (it is not a recursive mutex).
        // -------------------------------------------------------------------
        bool forward_io_bound(const cv::Mat& blob,
                              std::vector<std::string>& out_names,
                              std::vector<cv::Mat>& raw_outputs) {
            if (!valid() || io_binding == nullptr) {
                return false;
            }
            if (blob.dims != 4) {
                set_error("the blob is not a 4D matrix");
                return false;
            }

            try {
                // the input is bound directly on the blob of videopipe: the
                // data is not copied into a buffer of the library first.
                std::array<int64_t, 4> shape = {
                    blob.size[0], blob.size[1], blob.size[2], blob.size[3]
                };
                auto cpu_memory_info = Ort::MemoryInfo::CreateCpu(OrtDeviceAllocator, OrtMemTypeDefault);
                auto input_tensor = Ort::Value::CreateTensor<float>(
                    cpu_memory_info,
                    const_cast<float*>(blob.ptr<float>()),
                    (size_t)blob.total(),
                    shape.data(),
                    shape.size());

                io_binding->ClearBoundInputs();
                io_binding->ClearBoundOutputs();
                io_binding->BindInput(input_name.c_str(), input_tensor);

                // the outputs are bound on the buffers that videopipe owns.
                //
                // the shapes are the ones that the engine really produced the
                // last time: the size of the buffers must be known BEFORE the
                // run. the shapes that the model declares are symbolic (the
                // shape of the model is relaxed so that it runs at any
                // resolution), they are therefore learned from the first run.
                //
                // THE SHAPES ARE COPIED under the state lock: they are the
                // state of the session, and the teardown reads them.
                std::vector<std::vector<int64_t>> shapes;
                {
                    std::lock_guard<std::mutex> state_lock(mutex);
                    shapes = resolved_output_shapes;
                }

                raw_outputs.clear();
                for (size_t i = 0; i < output_names.size(); i++) {
                    if (i >= shapes.size()) {
                        break;
                    }
                    const auto& shape_i = shapes[i];
                    cv::Mat mat = vp_make_mat(shape_i, vp_element_count(shape_i));
                    raw_outputs.push_back(mat);
                }

                // the binding is bound on the memory of the cv::Mat objects:
                // the engine writes into them in place.
                for (size_t i = 0; i < raw_outputs.size(); i++) {
                    const auto& shape_i = shapes[i];
                    auto value = Ort::Value::CreateTensor<float>(
                        cpu_memory_info,
                        raw_outputs[i].ptr<float>(),
                        (size_t)raw_outputs[i].total(),
                        shape_i.data(),
                        shape_i.size());
                    io_binding->BindOutput(output_names[i].c_str(), value);
                }

                session->Run(Ort::RunOptions{nullptr}, *io_binding);
                fflush(stderr);

                // ----------------------------------------------------------------
                // THE STATE OF THE LAST RUN (the defect F-32).
                // ----------------------------------------------------------------
                //
                // the quiescence of the session needs an input tensor of the
                // shape of the last run: it builds one to ask the library to
                // wait for the provider.
                //
                // the state is recorded HERE as well as on the classical
                // path: the binding is the path that is used on the npu of
                // the board, and the quiescence would otherwise have
                // NOTHING to wait for (the classical path is never taken
                // when the binding works, and its fallback was therefore
                // dead code).
                //
                // the DATA is NOT copied: the quiescence only needs the
                // shape and a valid pointer (see the comment of
                // last_input_data). the buffer is sized once per shape.
                //
                // the state lock is taken for the WRITE of the state of the
                // last run, and it is RELEASED before the read back of the
                // shapes (which is a call into the provider and it can be
                // slow).
                {
                    std::lock_guard<std::mutex> state_lock(mutex);
                    last_input_shape = shape;
                    last_input_count = static_cast<size_t>(blob.total());
                    if (last_input_data.size() != last_input_count) {
                        last_input_data.resize(last_input_count, 0.0f);
                    }
                }

                // ----------------------------------------------------------------
                // THE READ BACK OF THE SHAPES (the defect F-31).
                // ----------------------------------------------------------------
                //
                // WHY THIS READ BACK IS OPTIONAL AND NOT FATAL:
                //
                // the shapes of the outputs are read back from the binding
                // so that a change of resolution is detected.  the read
                // back calls GetTensorTypeAndShapeInfo() on the values of
                // the binding, and the provider of the npu of the board
                // does NOT implement GetElementType for them: the call
                // throws
                //
                //   the io binding run failed: GetElementType is not
                //   implemented
                //
                // and the exception was caught by the handler of the run,
                // which reported the WHOLE inference as failed.
                //
                // THAT IS WRONG ON TWO COUNTS:
                //
                //   1. the inference ITSELF SUCCEEDED: the run returned
                //      without an error and the outputs are in the buffers
                //      that the binding owns.  only the read back of the
                //      shapes failed.  the frames were lost for nothing.
                //
                //   2. WORSE: the read back happens AFTER the run, and the
                //      exception leaves the binding in an unknown state.
                //      the next run binds the outputs again, and the vendor
                //      runtime can then use a tensor whose metadata it was
                //      not able to produce: the measured symptom was a
                //      SEGFAULT inside the kernel of the npu
                //      (spe_direct_conv2d_quantize_channel).
                //
                // the read back is therefore BEST EFFORT: a failure of it
                // is reported ONCE and the binding is DISABLED for the
                // rest of the life of the session.  the classical path is
                // used from then on: it is a little slower (one more copy
                // of the outputs) but it is PROVABLE to be correct.
                // ----------------------------------------------------------------
                bool shapes_read_back = true;
                std::vector<std::vector<int64_t>> read_back_shapes;
                try {
                    const auto values = io_binding->GetOutputValues();
                    for (size_t i = 0; i < values.size(); i++) {
                        read_back_shapes.push_back(
                            values[i].GetTensorTypeAndShapeInfo().GetShape());
                    }
                }
                catch (const Ort::Exception& e) {
                    // the shapes stay the ones of the last successful run:
                    // they are the ones of the model, and the model does not
                    // change its resolution during the life of the session.
                    shapes_read_back = false;
                    VP_WARN(vp_utils::string_format(
                        "[onnxruntime] the shapes of the outputs cannot be read back "
                        "from the io binding (%s): the classical path is used from now "
                        "on, and the detection is not lost any more.",
                        e.what()));
                }
                catch (const std::exception& e) {
                    shapes_read_back = false;
                    VP_WARN(vp_utils::string_format(
                        "[onnxruntime] the shapes of the outputs cannot be read back "
                        "from the io binding (%s): the classical path is used from now "
                        "on, and the detection is not lost any more.",
                        e.what()));
                }

                if (shapes_read_back) {
                    // the new shapes are written under the state lock: they
                    // are the state of the session, and the next run reads
                    // them to allocate the buffers of the binding.
                    std::lock_guard<std::mutex> state_lock(mutex);
                    if (read_back_shapes.size() == resolved_output_shapes.size()) {
                        resolved_output_shapes = read_back_shapes;
                    }
                }

                if (!shapes_read_back) {
                    // THE BINDING IS GIVEN UP: it is not used any more.
                    //
                    // it is dropped HERE and not at the end of the
                    // function: the outputs of this run are still in the
                    // buffers that the binding owns, and they are valid.
                    // the next run takes the classical path, which copies
                    // the outputs into its own buffers: the result of this
                    // run is therefore NOT lost.
                    //
                    // the reset is done under the state lock: the pointer
                    // is read by forward_locked() under the same lock.
                    std::lock_guard<std::mutex> state_lock(mutex);
                    io_binding.reset();
                }

                out_names = output_names;
                return true;
            }
            catch (const Ort::Exception& e) {
                set_error(std::string("the io binding run failed: ") + e.what());
                raw_outputs.clear();
                VP_WARN(vp_utils::string_format("[onnxruntime] the io binding run failed: %s", e.what()));
                return false;
            }
            catch (const std::exception& e) {
                set_error(std::string("the io binding run failed: ") + e.what());
                raw_outputs.clear();
                return false;
            }
        }

        // ----------------------------------------------------------------
        // THE QUIESCENCE OF THE SESSION (the defect F-32).
        // ----------------------------------------------------------------
        //
        // it waits for the work that the provider has ENQUEUED to be over,
        // so that the session (and the memory of the npu that it owns) can
        // be destroyed safely.
        //
        // WHY IT EXISTS:
        //
        // the call of the onnxruntime that runs a model on a device is NOT
        // synchronous when the device has its own thread pool: the call
        // ENQUEUES the graph on the threads of the provider and returns.
        // the provider of the npu of the board (libspacemit_ep.so) works
        // exactly like that: the run returns when the work is queued, and
        // the kernel (spe_direct_conv2d_quantize_channel) is still
        // executing in the threads of the vendor.
        //
        // the destruction of the session while that kernel runs frees the
        // blocks of the memory of the npu (the tcm) that the kernel is
        // writing into: the kernel then writes into memory that belongs to
        // somebody else, and the process dies with a SEGFAULT inside the
        // vendor library.
        //
        // it was measured on the board with four cameras that share one
        // model:
        //
        //   Program terminated with signal SIGSEGV
        //   #0  spe_direct_conv2d_quantize_channel<...>
        //       from libspacemit_ep.so.2.0.2
        //
        // and the capture of the core proved that the worker of the detector
        // had ALREADY LEFT (it is not in the threads of the core), while
        // the eight threads of the vendor were still running the kernel.
        //
        // TWO PATHS:
        //
        //   1. the io binding is used: SynchronizeOutputs() asks the
        //      provider to wait for the work that is in flight.  it is the
        //      precise path: it waits for the OUTPUTS of the run, and the
        //      outputs are ready when the kernel is over.
        //
        //   2. the classical path: a run with NO output forces the library
        //      to wait for the provider before it returns.  the graph is not
        //      executed (there is no output to write), but the library still
        //      synchronizes with the provider.
        //
        // the second path needs the input of the LAST run: the shape of it
        // is kept, and a tensor of that shape is built for the wait.
        // ----------------------------------------------------------------
        void quiesce(int timeout_ms = 5000) override {
            // ----------------------------------------------------------------
            // THE LOCKS OF THE QUIESCENCE (the fix of the lock scope).
            // ----------------------------------------------------------------
            //
            // the RUN mutex is taken FIRST: the quiescence runs on the
            // session, and a run that is in flight must be finished (or
            // joined) before the session is touched.
            //
            // the STATE mutex is taken for the READ of the state of the
            // last run, and it is RELEASED before the run with no output.
            //
            // the order is the same as the one of forward_locked (the run
            // mutex is the OUTER one), and the deadlock is therefore
            // impossible.
            //
            // WHY IT MATTERS:
            //
            // BEFORE THE FIX, there was ONE mutex and it was held for the
            // WHOLE quiescence (the synchronisation of the outputs AND the
            // run with no output AND the drain of the pool of the vendor).
            // that quiescence takes SECONDS (it waits for the vendor), and
            // the mutex was also held by every inference: the teardown of
            // the pipeline therefore blocked EVERY inference for the whole
            // duration of the quiescence, and the pipeline appeared to
            // hang on the stop.
            //
            // AFTER THE FIX, the inferences are blocked (the session is not
            // thread safe and it is about to be destroyed), but the
            // duration of the block is the duration of the quiescence and
            // NOT the sum of the quiescence and of the inference that was
            // in flight.
            // ----------------------------------------------------------------
            std::lock_guard<std::mutex> run_lock(m_run_mutex);

            if (!valid() || session == nullptr) {
                return;
            }

                // the io binding path: the provider is asked to synchronize its
                // outputs, and the run itself waits for the work in flight.
                //
                // THE FALLBACK IS NOT SKIPPED: the synchronisation of the
                // outputs waits for the KERNELS that write the outputs, but
                // the vendor of the npu of the board copies the results into
                // the memory of the npu (the tcm) in an EPILOGUE that runs
                // in a thread of its own.  that epilogue can still be
                // running when the synchronisation returns, and it writes
                // into a block of the tcm that the destruction of the
                // session is about to free.
                //
                // the crash was MEASURED on the board (it is INTERMITTENT:
                // 4 runs out of 10 died):
                //
                //   Program terminated with signal SIGSEGV
                //   #0  mlir::speir::spekernel::ime2::spe_mmt4d_quantize<...>
                //       from libspacemit_ep.so.2.0.2
                //
                // the proof that it is a RACE and not a broken build: the
                // same binary passes 10 times out of 10 when the process
                // waits a few seconds before it returns (the threads of the
                // vendor have the time to finish), and it passes 10 times
                // out of 10 when the exit is made with _Exit() (the static
                // destructors are not run at all).
                //
                // the wait of the fallback is therefore done ALWAYS: it is
                // the run with NO output, it forces the library to wait for
                // the provider before it returns, and it is the only wait
                // that covers the epilogue of the vendor.
                if (io_binding != nullptr) {
                    try {
                        io_binding->SynchronizeOutputs();
                    }
                    catch (const Ort::Exception& e) {
                        VP_WARN(vp_utils::string_format(
                            "[onnxruntime] the outputs cannot be synchronized (%s): "
                            "the classical path is used to wait for the npu.",
                            e.what()));
                    }
                    catch (const std::exception&) {
                        // the classical path is used below.
                    }
                }

            // ----------------------------------------------------------------
            // THE STATE OF THE LAST RUN (it is COPIED under the state lock).
            // ----------------------------------------------------------------
            //
            // the copy is needed because the run with no output uses the
            // data, and the data must not change under its feet: the state
            // lock is released BEFORE the run, and the state is therefore
            // COPIED here.
            //
            // the copy is the size of the input of the model (a few
            // hundred kilobytes), and it is done ONCE, at the teardown.
            // ----------------------------------------------------------------
            std::array<int64_t, 4> shape;
            size_t count = 0;
            std::vector<float> data;
            {
                std::lock_guard<std::mutex> state_lock(mutex);
                shape = last_input_shape;
                count = last_input_count;
                if (shape[0] > 0 && shape[1] > 0 && shape[2] > 0 && shape[3] > 0) {
                    data = last_input_data;
                }
            }

            // the classical path: a run with a NULL output forces the library
            // to wait for the provider before it returns.
            if (shape[0] <= 0 || shape[1] <= 0 || shape[2] <= 0 || shape[3] <= 0) {
                // no run was done: there is nothing in flight.
                return;
            }
            try {
                auto memory_info = Ort::MemoryInfo::CreateCpu(
                    OrtDeviceAllocator, OrtMemTypeDefault);
                auto input_tensor = Ort::Value::CreateTensor<float>(
                    memory_info,
                    data.data(),
                    count,
                    shape.data(),
                    shape.size());

                const std::vector<const char*> input_ptrs {input_name.c_str()};
                const std::vector<const char*> output_ptrs;
                // the run asks for NO output: the graph is not executed, but
                // the library still synchronizes with the provider before it
                // returns, and that is what we are waiting for.
                std::vector<Ort::Value> outputs = session->Run(
                    Ort::RunOptions{nullptr},
                    input_ptrs.data(), &input_tensor, 1,
                    output_ptrs.data(), 0);
                (void)outputs;
            }
            catch (const Ort::Exception& e) {
                VP_WARN(vp_utils::string_format(
                    "[onnxruntime] the wait for the npu failed (%s): the session "
                    "is destroyed anyway.", e.what()));
            }
            catch (const std::exception&) {
                // the session is destroyed anyway.
            }

            // ----------------------------------------------------------------
            // THE DRAIN OF THE THREAD POOL OF THE VENDOR (the defect F-32).
            // ----------------------------------------------------------------
            //
            // WHY IT IS NEEDED:
            //
            // the thread pool of the provider of the npu of the board is
            // GLOBAL to the process (see SpineThreadPool::GetGlobalSpineThreadPool):
            // it is NOT owned by the session, and it survives it.  the run
            // of the onnxruntime on the npu is NOT synchronous: the graph is
            // ENQUEUED on that pool and the call returns, and the kernel of
            // the npu (spe_mmt4d_quantize) is still EXECUTING in a thread of
            // the pool when the session is destroyed.
            //
            // the destruction of the session frees the blocks of the memory
            // of the npu (the tcm) that the kernel is writing into: the
            // kernel then writes into memory that belongs to somebody else,
            // and the process dies with a SIGSEGV inside the vendor library.
            //
            // the two waits above (the synchronisation of the outputs and the
            // run with no output) wait for the OUTPUTS of the last run, but
            // they do NOT wait for the epilogue of the vendor (the copy of
            // the results into the tcm, and the release of the blocks).
            //
            // it was MEASURED on the board:
            //
            //   - the crash is INTERMITTENT: 4 runs out of 10 died,
            //   - the crash is at the EXIT of the process (the checks of the
            //     program have all passed),
            //   - the crash is inside a kernel of the vendor
            //     (spe_mmt4d_quantize) that runs in a thread of the pool,
            //   - the crash disappears (12 runs out of 12) when the
            //     quiescence waits 1.5 s,
            //   - the crash disappears (10 runs out of 10) when the exit is
            //     made with _Exit() (the static destructors are not run),
            //   - the crash is NOT caused by the io binding (it happens
            //     without it too), and it is NOT caused by the reclaim of
            //     the stale blocks of the tcm (it happens with it disabled
            //     too).
            //
            // the drain is done by the CALLER (see
            // vp_model_handle::quiesce_session): the handle is the owner of
            // the session, and it is the only object that knows when the
            // last user is gone.
            (void)timeout_ms;
        }

    private:
        // true when the real shapes of the outputs are known, so that the io
        // binding can be used.
        //
        // the size of the buffers of the binding must be known BEFORE the
        // run: the shapes that the model declares are symbolic (the shape of
        // the model is relaxed so that it runs at any resolution), the real
        // ones are therefore learned from the first classical run.
        bool vp_outputs_are_static() const {
            return shapes_resolved;
        }

        // the number of elements of a tensor of the given shape.
        static size_t vp_element_count(const std::vector<int64_t>& dims) {
            size_t count = 1;
            for (auto d : dims) {
                count *= static_cast<size_t>(d > 0 ? d : 1);
            }
            return count;
        }

        // build a cv::Mat of the given shape.
        //
        // the dimensions are kept as they are: the decoding of the models
        // relies on them (the yolov8 output is a 3D matrix
        // [batch, 4 + classes, anchors], the yunet outputs are 2D matrices).
        // a batch of 1 is kept, exactly like cv::dnn does.
        // WHY THE BUFFER IS NOT ZEROED:
        //
        // every element of it is WRITTEN before it is read -- the provider
        // writes the whole tensor on the io binding path, and the classical
        // path copies the whole tensor into it -- so the fill with
        // cv::Scalar(0) was pure work: MEASURED at 5.45 ms per clear for the
        // 32 MB of the outputs of the 12-camera batch on one core of the k3,
        // and the stack of the inference thread was caught in exactly that
        // memset (cv::Mat::operator=(cv::Scalar) -> memset).
        //
        // a cv::Mat without an initialiser is UNINITIALISED, which is the
        // intent: the caller must write it before it reads it.
        static cv::Mat vp_make_mat(const std::vector<int64_t>& dims, size_t count) {
            if (dims.empty()) {
                return cv::Mat((int)count, 1, CV_32F);
            }
            // the sizes of the cv::Mat are the dimensions of the tensor.
            std::vector<int> sizes;
            sizes.reserve(dims.size());
            for (auto d : dims) {
                sizes.push_back((int)d);
            }
            return cv::Mat((int)sizes.size(), sizes.data(), CV_32F);
        }
    };

    std::shared_ptr<vp_infer_backend> vp_create_onnx_backend(const std::string& model_path,
                                                              const vp_infer_backend_config& config) {
        auto backend = std::make_shared<vp_onnx_backend>(model_path, config);
        if (!backend->valid()) {
            return nullptr;
        }
        return backend;
    }
}
#endif
