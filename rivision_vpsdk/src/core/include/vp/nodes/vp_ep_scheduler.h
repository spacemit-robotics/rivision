#pragma once

#include <condition_variable>
#include <cstdint>
#include <map>
#include <memory>
#include <mutex>
#include <string>
#include <vector>

/*
* ############################################################################
* vp_ep_scheduler.h
*
* the ALLOCATION of the NPU cores to the inference sessions.
*
* ############################################################################
* WHY:
*
* the application developer of a multi camera pipeline must NOT have to know
* that the npu of the board is made of 8 cores numbered 8 to 15, that the
* execution provider of the vendor wants a "SPACEMIT_EP_INTRA_THREAD_AFFINITY"
* string like "8;9;10;11;12;13;14;15", that the number of the threads of the
* provider MUST be equal to the number of the cores of its mask, and that the
* tcm pool of the board only has 8 blocks of 384KB.
*
* all of that is a property of the HARDWARE and of the VENDOR LIBRARY. it is
* not a property of the application. the application knows which MODELS it
* runs and how many cameras each model watches.
*
* the scheduler is the translation layer between the two:
*
*     the application asks for a model with a given "weight" (how much of the
*     npu it deserves), the scheduler gives it a mask, a number of threads
*     and a batch size that FIT, and it guarantees that the sum of the
*     allocations does not exceed the resources of the board.
*
* THE RULES IT ENFORCES (all of them are measured, see the comments):
*
*   R1. the number of the threads of the provider MUST be equal to the number
*       of the cores of the mask. the provider refuses the session otherwise
*       ("intra_thread_affinity size mismatch: expected 2, got 1").
*
*   R2. the sum of the thread allocations of the resident sessions MUST NOT
*       exceed the number of the physical cores of the npu. the tcm pool has
*       one 384KB block per core pair: a session that asks for more threads
*       than there are cores makes the provider fail with
*       "tcm buffer acquire failed for core id -1".
*
*   R3. several sessions that share the SAME mask share the tcm blocks: they
*       can coexist. it is the only way to have more resident models than
*       there are cores.
*
*   R4. the affinity mask is only meaningful for the npu: it is an EMPTY
*       string for the other backends, so the caller does not have to know
*       whether the board has an npu or not.
*
* ############################################################################
*/
namespace vp_nodes {

    // the description of the npu of the board.
    //
    // it is discovered at runtime: the cores are numbered 8 to 15 on the
    // spacemit k3, but the number must not be hardcoded: the scheduler reads
    // it from the system (the /sys of the board) and falls back on the
    // defaults of the vendor.
    struct vp_npu_topology {
        // the ids of the cores of the npu, in ascending order.
        //
        // it is empty when the board has no npu: the scheduler then hands
        // out empty masks and the caller uses the cpu provider.
        std::vector<int> core_ids;

        // the number of the cores.
        int core_count() const {
            return static_cast<int>(core_ids.size());
        }

        // true when the board has an npu.
        bool has_npu() const {
            return !core_ids.empty();
        }
    };

    // the allocation of the npu cores to ONE session.
    struct vp_ep_allocation {
        // the id of the model the allocation belongs to.
        std::string model_id;

        // the mask of the cores of the session, as the vendor wants it:
        // "8;9;10;11;12;13;14;15".
        //
        // it is EMPTY when the session does not run on the npu.
        std::string affinity;

        // the number of the threads of the provider: it MUST be equal to the
        // number of the cores of the mask (rule R1).
        int intra_op_threads = 1;

        // the number of the threads BETWEEN the operations: one is enough,
        // the npu pipelines the operations itself.
        int inter_op_threads = 1;

        // the batch of the model: the models with a batch bigger than 1 must
        // be the ones that are converted (see vp_onnx_batch.h).
        int batch_size = 1;

        // the number of the tcm blocks the session consumes.
        //
        // it is the number of the threads of the provider when the session
        // has a mask of its own, and it is SHARED when the session shares
        // the mask of another one (rule R3).
        int tcm_blocks = 0;

        // true when the session shares its cores with another session.
        bool shared = false;

        // ----------------------------------------------------------------
        // the PRIORITY of the model (the gap G-17).
        // ----------------------------------------------------------------
        //
        // it is the ORDER in which the models compete for the npu: a model
        // with a HIGHER priority is served FIRST, and it is the one that
        // keeps its own cores when the npu is oversubscribed.
        //
        // it is 0 by default, and 0 means "the historical behaviour": the
        // order is then the one of the number of the cameras (the weight).
        //
        // WHY IT IS A SEPARATE FIELD AND NOT A WEIGHT:
        //
        // the weight (the number of the cameras) answers "how much of the
        // npu does this model deserve". the priority answers "who goes
        // first when they both want the npu at the same time". the two
        // questions are different, and a deployment needs to answer the
        // second one (a safety camera against a background analysis).
        int model_priority = 0;

        // the RANK of the model in the order of the allocation of the
        // cores: 0 is the model that owns the first cores of the npu.
        //
        // it is the MEASUREMENT of the core level priority (the gap G-18):
        // the rank says who got the cores, and it is what the report
        // shows.
        int core_rank = 0;

        // ----------------------------------------------------------------
        // the RESERVED models.
        // ----------------------------------------------------------------
        //
        // a reserved model is one that runs from time to time (a vlm): its
        // session is RESIDENT (it is never recreated, the "hot start"), and
        // its cores are a PRIORITY and not a LOCK.
        //
        // WHY (measured, the probes of the scripts/ folder):
        //
        //   two sessions with the SAME mask, only one of them running:
        //     mode 0: one session, 4 cores, running       : HOST 1.00, AI 3.83
        //     mode 1: two sessions, same 4 cores, one idle : HOST 1.00, AI 3.81
        //
        //   => a session that does not submit any work uses NO npu core.
        //      the affinity is a PERMISSION, not a LOCK.
        //
        // so the cores of a reserved model are given to the other models as
        // well: they are used by the detectors ALL THE TIME, and the
        // reserved model takes them when it needs them (the gate of
        // vp_core_gate decides who submits).
        //
        // the flag says that this model uses the reserved cores: it is the
        // information the report needs.
        bool reserved_user = false;

        // the number of the cores this model RESERVES (it is a subset of
        // the cores of the npu, it can be shared with the other models).
        int reserved_cores = 0;
    };

    // the scheduler of the npu.
    //
    // it is a singleton: the sessions of a process share the npu, the
    // allocation must therefore be global. it is created on the first use.
    class vp_ep_scheduler {
    public:
        // the scheduler of the process.
        static vp_ep_scheduler& instance();

        // the topology of the npu of the board.
        //
        // it is discovered once and cached: the discovery reads the /sys of
        // the board, it must not be done for every session.
        const vp_npu_topology& topology();

        // ----------------------------------------------------------------
        // the allocation of a model.
        // ----------------------------------------------------------------
        //
        // the caller gives:
        //
        //   - the id of the model (the key of the registry),
        //   - the number of the cameras that watch it (the weight of the
        //     model: a model that watches 5 cameras deserves more of the npu
        //     than a model that watches one),
        //   - the batch size of the model (the number of the frames that
        //     are merged into one run).
        //
        // the scheduler gives an allocation that FITS: the mask, the number
        // of the threads and the batch size.
        //
        // it is the caller's job to release the allocation when the model is
        // destroyed (see release()).
        //
        // it never fails: when the npu is already saturated, the model gets
        // the SMALLEST possible allocation (one core, a batch of 1) and
        // shares the cores of the model that has the most cameras. the
        // pipeline then runs, at a lower rate.
        //
        // THE PRIORITY (the gap G-17):
        //
        // model_priority is the ORDER in which the models compete for the
        // npu. it is 0 by default, and the default order is then the one
        // of the weights (the number of the cameras), so the behaviour of
        // the existing deployments does NOT change.
        //
        // a model with a HIGHER priority:
        //   - is served FIRST: it takes the first cores of the npu,
        //   - keeps at least ONE core of its own when the npu is
        //     oversubscribed (a model that shares a core with a model of a
        //     higher priority would be starved),
        //   - and the models of a LOWER priority are the ones that share.
        //
        // the priority is a POLICY of the deployment, and it is not a
        // guarantee of the throughput: the npu is the bottleneck, and the
        // sum of the throughputs of the models is conserved.
        vp_ep_allocation allocate(const std::string& model_id,
                                  int camera_count = 1,
                                  int requested_batch = 1,
                                  int max_cores = 0,
                                  int model_priority = 0);

        // ----------------------------------------------------------------
        // the RESERVATION of the cores.
        // ----------------------------------------------------------------
        //
        // it is for the models that run from time to time (a vlm).
        //
        // WHAT IT DOES:
        //
        // the model gets a mask of `core_count` cores, and those cores are
        // NOT taken away from the other models: they are shared.
        //
        // WHY:
        //
        // the reservation is a PRIORITY and not a LOCK, because the
        // affinity of the cores is fixed at the creation of the session and
        // because a session that does not submit any work uses no core at
        // all (measured: two sessions with the same mask, one of them idle:
        // the idle one costs 0 npu core and 0 host core).
        //
        // so the reserved cores are used by the detectors ALL THE TIME (they
        // are never wasted), and the reserved model takes them when it runs
        // (the gate of vp_core_gate stops the detectors from submitting).
        //
        // the core_count is a SEMANTIC parameter: the application does not
        // write a core mask.
        //
        // it returns the allocation of the model, like allocate() does.
        //
        // THE PRIORITY (the gap G-17):
        //
        // the priority of a RESERVED model is the priority of its BORROW:
        // a vlm that is declared with a high priority is served before the
        // detectors when the cores are contended, and the gate lets it in
        // first (see the priority of the gate, the gap G-18).
        vp_ep_allocation reserve(const std::string& model_id,
                                 int core_count = 2,
                                 int camera_count = 1,
                                 int model_priority = 0);

        // release the reservation of a model.
        void release(const std::string& model_id);

        // ----------------------------------------------------------------
        // the ALLOCATION OF A MODEL, READ BACK.
        // ----------------------------------------------------------------
        //
        // it returns the allocation of the model (its mask of cores, its
        // number of threads, its batch, whether it shares its cores) and
        // whether the model has one at all.
        //
        // WHY IT EXISTS:
        //
        // the report() of the scheduler is a TEXT: it is made for a human,
        // and it is NOT a machine interface.  a caller that must check
        // the behaviour of ONE model -- for instance to know which cores
        // of the npu it may use, to measure the load of exactly those
        // cores, or to verify that a core is given back when the model
        // stops -- has no way to ask the question, and it must PARSE the
        // text, which is fragile.
        //
        // the S6 group of the scenario matrix ("a model must not hold the
        // cores of the npu when it is idle") needs exactly this: the
        // load of the cores of the MASK of a model, before and after it
        // runs.
        //
        // it is a CONST query: it does not change the state of the
        // scheduler, and it does not reserve anything.
        bool allocation_of(const std::string& model_id,
                           vp_ep_allocation& out) const;

        // the ids of the cores of the mask of a model.
        //
        // it is the same thing as allocation_of(), but the mask is parsed
        // into the ids of the cores: the mask is a string ("8;9;10") for
        // the vendor, and a list of ids is what the monitor of the load
        // needs.
        //
        // it returns false when the model has no allocation, or when the
        // mask names a core that is not a core of the npu.
        bool core_ids_of(const std::string& model_id,
                         std::vector<int>& out) const;

        // ----------------------------------------------------------------
        // the READINESS of the cores.
        // ----------------------------------------------------------------
        //
        // it is the requirement N2: the borrower waits for the inferences
        // that run on its cores to finish before it runs.
        //
        // it waits until no model whose mask OVERLAPS the given mask has
        // a submission in flight.
        //
        // it returns true when the cores are ready, false on a timeout.
        bool wait_cores_ready(const std::string& mask, int timeout_ms = 5000);

        // the number of the submissions that are in flight on the cores
        // that OVERLAP the given mask.
        int in_flight_on(const std::string& mask) const;

        // ----------------------------------------------------------------
        // the report.
        // ----------------------------------------------------------------
        //
        // it is the answer to the questions of the user of the pipeline:
        //   - "why is my pipeline slow?"      -> the report
        //   - "how much of the npu is used?"  -> the report
        //
        // it is a human readable text, it is logged by the framework.
        std::string report() const;

        // the number of the tcm blocks that are used.
        int used_tcm_blocks() const;

        // the number of the tcm blocks that are available.
        int total_tcm_blocks() const;

    private:
        vp_ep_scheduler();
        ~vp_ep_scheduler();

        // the state of the allocation of ONE model.
        struct vp_model_slot {
            vp_ep_allocation alloc;
            int camera_count = 0;
            // the id of the model whose mask this model shares.
            std::string shares_with;
            // the batch that the caller asked for.
            //
            // it is ZERO when the caller did not ask for anything: the
            // scheduler then decides the batch from the number of the
            // cameras.
            //
            // WHY IT MATTERS:
            //
            // the batch of a model is the size of the MODEL FILE: the
            // provider of the npu pins it. the scheduler must therefore
            // NOT change the batch of a model that the application
            // declared, it would then infer with a blob that the session
            // refuses.
            int requested_batch = 0;
            // the number of the cores this model RESERVES (0 when it does
            // not reserve any).
            int reserved_cores = 0;
            // the number of the submissions of this model that are in
            // flight on the npu.
            int in_flight = 0;
            // the MAXIMUM number of the npu cores this model may use (0
            // when there is no limit).
            //
            // WHY IT EXISTS:
            //
            // the npu of the k3 is a set of cores that work in PAIRS, and a
            // session that drives MORE cores than the model can feed is
            // SLOWER, not faster: the vendor provider synchronises its
            // spines, and a batch of five pictures cannot keep eight spines
            // busy (measured on the k3: a batch of five on 8 cores takes
            // 57ms, the same batch on 2 cores takes 33ms).
            //
            // the caller that knows the shape of its model declares the
            // limit, and the scheduler honours it.
            int max_cores = 0;

            // the PRIORITY of the model (the gap G-17).
            //
            // 0 is the DEFAULT priority: the order of the models is then
            // the one of their weight (the number of the cameras), and the
            // behaviour of the existing deployments does NOT change.
            //
            // a model with a HIGHER priority is served FIRST: it takes
            // the first cores of the npu, and it keeps a core of its own
            // when the npu is oversubscribed.
            int model_priority = 0;
        };

        mutable std::mutex m_mutex;

        // ----------------------------------------------------------------
        // the PAIRS of the tcm that this process has taken (E-67).
        // ----------------------------------------------------------------
        //
        // it is the registry of the pairs of the process: a pair that is
        // taken by a model of this process is busy for the other models of
        // the same process.
        //
        // WHY IT IS NEEDED: without it, the second call of reserve() for
        // the same model (the one of ensure_session()) would choose the
        // SAME pair as the first one, and the two calls would not agree.
        // it also makes the choice consistent inside one process, when
        // several models reserve at the same time.
        std::map<std::string, int> m_taken_pairs;

        // the condition variable of the readiness of the cores.
        //
        // it is woken up when a submission ends: a borrower that waits for
        // the cores must not poll.
        std::condition_variable m_ready_cv;

        // the topology of the npu.
        mutable vp_npu_topology m_topology;

        // the allocations, by model id.
        std::map<std::string, vp_model_slot> m_slots;

        // the discovery of the topology was made.
        mutable bool m_topology_resolved = false;

        // discover the topology of the npu of the board.
        //
        // it is CONST: the report must be able to show the topology of the
        // board even when no model was allocated yet.
        void resolve_topology() const;

        // the number of the tcm blocks of the board.
        //
        // it is one block of 384KB per PAIR of cores (the k3 has 4 pairs:
        // 8/9, 10/11, 12/13, 14/15), so there are 4 blocks per worker
        // thread.
        //
        // the number is read from the /sys of the board when it is there.
        int resolve_tcm_block_count() const;

        // ----------------------------------------------------------------
        // the LOCK of the choice of the pair of the tcm (the defect E-66).
        // ----------------------------------------------------------------
        //
        // the choice of the pair and the acquisition of the blocks by the
        // driver are two different moments: without a mutual exclusion,
        // two processes that start at the same time both see the same
        // pair as free, and they both take it -> they serialise on it.
        //
        // it was MEASURED on the 2026-11-27: three workers that started
        // together all took the same pair, and the repetition took 121 s
        // instead of 9.4 s.  an offset by the pid did NOT fix it (the
        // pids were congruent modulo 4).
        //
        // the lock is a file on the board and it is a lock of the KERNEL
        // (`flock`): it is released when the process dies, so there is no
        // stale lock.
        //
        // IT IS SCOPED (the defect E-67): it is held for the DURATION OF
        // THE CHOICE of the pair only, and it is released before the
        // session is created.  a lock that was held until the creation of
        // the session DEADLOCKED the process against itself, because
        // reserve() is called twice for the same model (once by the
        // registry, once by ensure_session()) and `flock` is a lock of the
        // OPEN FILE DESCRIPTION: two descriptors of the same file in the
        // same process conflict.
        class tcm_pair_guard {
        public:
            tcm_pair_guard();
            ~tcm_pair_guard();

            tcm_pair_guard(const tcm_pair_guard&) = delete;
            tcm_pair_guard& operator=(const tcm_pair_guard&) = delete;

            // the descriptor of the lock (-1 when the lock is not available).
            int fd() const { return m_fd; }

        private:
            int m_fd = -1;
        };

        // ----------------------------------------------------------------
        // the pairs of the tcm that are really BUSY (the defect E-66).
        // ----------------------------------------------------------------
        //
        // the blocks of the tcm are a resource of the BOARD: they are
        // shared by every process, and the driver records the owner of
        // every one of them.
        //
        // it is the ONLY index that is correct across the processes: the
        // map of the slots of the scheduler only knows the models of its
        // OWN process, so the index of a model in that map is the same
        // in every process (they all start with an empty map).
        //
        // the return value: the index of the pair (0 is the pair of the
        // cores 8;9, 1 is the pair of the cores 10;11, and so on).
        std::vector<int> busy_tcm_pairs() const;

        // ----------------------------------------------------------------
        // the pairs of the tcm that THIS PROCESS has taken (E-67).
        // ----------------------------------------------------------------
        //
        // it is the registry of the pairs of the process: a pair that is
        // taken by a model of this process is busy for the other models of
        // the same process, and it is given back when the model is
        // released.
        //
        // WHY IT IS NEEDED: without it, the second call of reserve() for
        // the same model (the one of ensure_session()) would choose the
        // SAME pair as the first one, and the two calls would not agree.
        std::vector<int> taken_tcm_pairs() const;

        // takes the pair of the tcm for a model of this process.
        void take_tcm_pair(const std::string& model_id, int pair_index);

        // gives the pair of the tcm back (when the model is released).
        void release_tcm_pair(const std::string& model_id);

        // ----------------------------------------------------------------
        // the SHARED registry of the pairs (the defect E-66).
        // ----------------------------------------------------------------
        //
        // WHY IT IS NEEDED:
        //
        // the lock (flock) only SERIALISES the scan: two processes do not
        // scan at the same time.  but the state that the scan reads was
        // the state of the DRIVER (the blocks that are acquired), and
        // the driver only acquires the blocks when the session is created
        // -- a few hundred milliseconds AFTER the scan.
        //
        // the measurement on the board (2026-11-27) shows the gap:
        //
        //   three workers that started together, and the log says:
        //     315 reservations, ALL of them on the pair '8;9'
        //
        // the three processes were serialised by the lock, but they all
        // saw '8;9' as free, because none of them had created its
        // session yet.  the serialisation of the scan is NOT a
        // distribution of the resource.
        //
        // the state of the choice is therefore SHARED: every process
        // writes the pair it has chosen in a common file, and reads the
        // pairs that the other processes have chosen.  the file is
        // written under the SAME lock, so the read-modify-write is
        // atomic.
        //
        // the entries of the dead processes are STALE and they are
        // ignored (the same rule as the blocks of the driver).
        static std::vector<int> shared_taken_tcm_pairs();
        static void share_tcm_pair(const std::string& model_id, int pair_index);
        static void unshare_tcm_pair();
        static std::string shared_state_path();

        // ----------------------------------------------------------------
        // the index of the pair of the tcm that a mask of the affinity
        // names.
        // ----------------------------------------------------------------
        //
        // the mask of a block of the tcm is the mask of the CORES of its
        // pair (0x300 -> the cores 8;9 -> the pair 0, 0xc00 -> the cores
        // 10;11 -> the pair 1).  the index is the index of the first
        // core of the pair in the topology of the npu, divided by two.
        //
        // it returns -1 when the mask names no core of the npu.
        static int tcm_pair_of_mask(uint64_t mask, const std::vector<int>& core_ids);

        // the number of the tcm blocks that are used.
        //
        // it is the version WITHOUT the lock: it is called by report(),
        // which already holds the lock.
        int used_tcm_blocks_locked() const;

        // rebuild the allocations when the set of the models changes.
        //
        // the allocation of the cores is NOT incremental: the masks are
        // recomputed from scratch, so that the npu is always used as
        // efficiently as the demand allows.
        void replan();

        // the ids of the cores of a mask.
        static std::vector<int> parse_affinity(const std::string& affinity);

        // the mask of a list of cores.
        static std::string format_affinity(const std::vector<int>& cores);

        // ----------------------------------------------------------------
        // the SUBMISSIONS.
        // ----------------------------------------------------------------
        //
        // the number of the submissions that are in flight is tracked by
        // the scheduler: it is what the requirement N2 needs ("the borrower
        // waits for the inferences that run on its cores to finish").
        //
        // the tracking is done here and not only in vp_core_gate because
        // the readiness is a property of the CORES: a borrower waits for
        // the models whose mask OVERLAPS its own mask.
    public:
        // the number of the submissions of a model that are in flight.
        int in_flight(const std::string& model_id) const;

        // register the beginning of a submission.
        void note_submit_begin(const std::string& model_id);

        // register the end of a submission.
        void note_submit_end(const std::string& model_id);
    };
}
