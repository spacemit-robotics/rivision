#include "vp/nodes/vp_ep_scheduler.h"

#include <algorithm>
#include <chrono>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <fstream>
#include <set>
#include <sstream>

#include <fcntl.h>
#include <sys/file.h>
#include <sched.h>
#include <unistd.h>
#include <dlfcn.h>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"
#include "vp/nodes/vp_core_load_monitor.h"

namespace vp_nodes {

    namespace {
        // -------------------------------------------------------------------
        // the MUTATION HARNESS OF THE EXCLUSIVITY (TEST ONLY).
        // -------------------------------------------------------------------
        //
        // the environment variable VP_MUTATE_EXCLUSIVE selects the mutation:
        //
        //   "" (unset)  -> the real code, nothing is mutated
        //   "X1"        -> EVERY MODEL GETS THE SAME TWO CORES: the npu is
        //                  OVER-COMMITTED, the models fight for the same
        //                  cores, and the total load does NOT grow with
        //                  the number of the active models
        //                  (S6-2-b must FAIL).
        //   "X2"        -> THE IDLE MODELS KEEP HOLDING THEIR CORES: the
        //                  session of a model that does not submit any
        //                  frame keeps burning the npu
        //                  (S6-1-a and S6-1-d must FAIL).  it is implemented
        //                  in vp_batch_infer_node, not here.
        //   "X3"        -> EVERY MODEL GETS THE WHOLE NPU: the load of the
        //                  total saturates and does not grow
        //                  (S6-2-b must FAIL).
        //
        // the S6 group is the ONLY automated executor of the constraint
        // 2-2 of the user ("a model must not hold the cores of the npu").
        // a check that PASSES on the real code proves NOTHING unless the
        // mutation that breaks the mechanism makes it FAIL.
        //
        // the defect E-80 is the proof that this was needed: S6-3-a was
        // an EMPTY assertion (it compared a state with itself), and it
        // PASSED.  only a mutation can prove that an assertion has teeth.
        //
        // it is read ONCE, at the first call, so the cost in the hot path
        // is a single atomic load.
        // -------------------------------------------------------------------
        static int vp_exclusive_mutation_id() {
            static const int id = []() -> int {
                const char* env = std::getenv("VP_MUTATE_EXCLUSIVE");
                if (env == nullptr || env[0] == '\0') {
                    return 0;
                }
                if (std::strcmp(env, "X1") == 0) {
                    return 1;
                }
                if (std::strcmp(env, "X2") == 0) {
                    return 2;
                }
                if (std::strcmp(env, "X3") == 0) {
                    return 3;
                }
                return 0;
            }();
            return id;
        }

        // -------------------------------------------------------------------
        // the MUTATION HARNESS OF THE DYNAMIC ALLOCATION (TEST ONLY).
        // -------------------------------------------------------------------
        //
        // the environment variable VP_MUTATE_DYNAMIC selects the mutation
        // of the S4 group (the dynamic change of the number of the cores
        // and of the set of the models):
        //
        //   "" (unset)  -> the real code, nothing is mutated
        //   "Y1"        -> THE REPLAN IGNORES THE NUMBER OF THE CORES that
        //                  is asked for: the mask of the model keeps the
        //                  cores it had.  the dynamic change becomes a
        //                  SILENT NO-OP, and the caller that asked for 4
        //                  cores still gets the old mask.
        //                  (S4-1-b must FAIL)
        //   "Y2"        -> THE RELEASED CORES ARE NOT GIVEN BACK: the mask
        //                  of a model that was removed stays in the plan of
        //                  the scheduler, and the union of the masks does
        //                  NOT go down when a model leaves.
        //                  (S4-2-b must FAIL)
        //   "Y3"        -> THE REPLAN OVER-SUBSCRIBES THE NPU: every model
        //                  gets the WHOLE npu, and the union of the masks
        //                  is greater than the number of the cores.
        //                  (S4-1-c and S4-2-c must FAIL)
        //
        // WHY THIS HARNESS IS NEEDED:
        //
        // the S4 group is the automated executor of the constraint 2-3
        // of the user ("the algorithm and the npu cores support a
        // dynamic change").  a check that PASSES on the real code proves
        // NOTHING unless the mutation that breaks the mechanism makes it
        // FAIL.
        //
        // it is read ONCE, at the first call, so the cost in the hot path
        // is a single atomic load.
        // -------------------------------------------------------------------
        static int vp_dynamic_mutation_id() {
            static const int id = []() -> int {
                const char* env = std::getenv("VP_MUTATE_DYNAMIC");
                if (env == nullptr || env[0] == '\0') {
                    return 0;
                }
                if (std::strcmp(env, "Y1") == 0) {
                    return 1;
                }
                if (std::strcmp(env, "Y2") == 0) {
                    return 2;
                }
                if (std::strcmp(env, "Y3") == 0) {
                    return 3;
                }
                return 0;
            }();
            return id;
        }

        // -------------------------------------------------------------------
        // the discovery of the cores of the npu.
        // -------------------------------------------------------------------
        //
        // the npu of the spacemit boards is made of cores whose ids are the
        // ids of the cpus of the system (8 to 15 on a k3). they are the
        // cores that are NOT the application cores: the application runs on
        // the cores 0 to 7.
        //
        // the discovery is done by reading the list of the cpus of the
        // system and by keeping the ones that are NOT the application ones.
        // the number of the application cores is read from the affinity of
        // the process when it is set, and it is 8 by default.
        // -------------------------------------------------------------------

        // read the ids of the cpus of the system from the /sys.
        std::vector<int> vp_read_cpu_ids() {
            std::vector<int> ids;

            // the layout of the /sys is NOT the same on every board:
            //
            //   - the file "cpuN/present" does not exist on the boards of
            //     the kernel 5.x (the one of the k3): the mask of the cpus
            //     is in the files "possible" and "online" of the root of the
            //     cpus.
            //   - the file "cpuN/present" holds a BIT MASK (not a 0/1) on
            //     the boards that have it.
            //
            // the three sources are therefore tried, in this order:
            //
            //   1. the file "online" of the root (the simplest: a list),
            //   2. the file "possible" of the root,
            //   3. the files "cpuN/present" (one per cpu).
            const char* list_files[] = {"/sys/devices/system/cpu/online",
                                       "/sys/devices/system/cpu/possible"};
            for (const char* file : list_files) {
                std::ifstream stream(file);
                if (!stream.good()) {
                    continue;
                }
                std::string content;
                std::getline(stream, content);
                // the ranges are split on the commas, the ends of the ranges
                // on the dashes ("0-15" or "0-3,8-11").
                std::stringstream parts(content);
                std::string range;
                while (std::getline(parts, range, ',')) {
                    const size_t dash = range.find('-');
                    if (dash != std::string::npos) {
                        const int from = atoi(range.substr(0, dash).c_str());
                        const int to = atoi(range.substr(dash + 1).c_str());
                        for (int i = from; i <= to; i++) {
                            ids.push_back(i);
                        }
                    }
                    else if (!range.empty()) {
                        ids.push_back(atoi(range.c_str()));
                    }
                }
                if (!ids.empty()) {
                    // the list is sorted and deduplicated.
                    std::sort(ids.begin(), ids.end());
                    ids.erase(std::unique(ids.begin(), ids.end()), ids.end());
                    return ids;
                }
            }

            // the fallback: one file per cpu.
            for (int i = 0; i < 64; i++) {
                char path[128];
                snprintf(path, sizeof(path), "/sys/devices/system/cpu/cpu%d/present", i);
                std::ifstream probe(path);
                if (!probe.good()) {
                    continue;
                }
                long long value = 0;
                probe >> value;
                // the file holds a bit mask: the cpu i is present when the
                // bit i is set.
                if (value & (1LL << i)) {
                    ids.push_back(i);
                }
            }
            return ids;
        }

        // the number of the cores that the application runs on.
        //
        // it is the number of the cpus of the affinity of the process when it
        // is set, and it is the number of the physical cores of the board
        // otherwise.
        int vp_application_core_count(const std::vector<int>& all_cpus) {
            // the affinity of the process: it gives the number of the cores
            // the application is allowed to use. the npu cores are the ones
            // OUTSIDE of it.
            cpu_set_t mask;
            CPU_ZERO(&mask);
            if (sched_getaffinity(0, sizeof(mask), &mask) == 0) {
                const int count = CPU_COUNT(&mask);
                if (count > 0 && count < static_cast<int>(all_cpus.size())) {
                    return count;
                }
            }
            // the default of the spacemit boards: the cores 0 to 7 are the
            // application cores, the cores 8 to 15 are the npu.
            return 8;
        }
    }

    vp_ep_scheduler::vp_ep_scheduler() = default;
    vp_ep_scheduler::~vp_ep_scheduler() = default;

    vp_ep_scheduler& vp_ep_scheduler::instance() {
        // the scheduler is NEVER destroyed on purpose: it is a singleton
        // that lives as long as the process (see the comment of the
        // registry: the order of the destruction of the static objects is
        // not defined, and the destruction of the sessions at that point
        // corrupts the heap).
        static vp_ep_scheduler* scheduler = new vp_ep_scheduler();
        return *scheduler;
    }

    void vp_ep_scheduler::resolve_topology() const {
        if (m_topology_resolved) {
            return;
        }
        m_topology_resolved = true;

        const std::vector<int> all_cpus = vp_read_cpu_ids();
        if (all_cpus.empty()) {
            // the board does not expose the cpus: there is no npu to talk
            // about, the scheduler hands out empty masks.
            VP_INFO("[ep-scheduler] the cpus of the board are not exposed, "
                    "the npu is not used");
            return;
        }

        const int app_cores = vp_application_core_count(all_cpus);
        const int total = static_cast<int>(all_cpus.size());
        const int npu_cores = total - app_cores;

        if (npu_cores <= 0) {
            VP_INFO("[ep-scheduler] the board has no core apart from the application ones");
            return;
        }

        // the npu cores are the HIGHEST ones: the ids 8 to 15 on a k3.
        for (int i = total - npu_cores; i < total; i++) {
            m_topology.core_ids.push_back(all_cpus[i]);
        }

        // ----------------------------------------------------------------
        // THE TEST HOOK: THE NUMBER OF THE CORES OF THE NPU (VP_NPU_CORES).
        // ----------------------------------------------------------------
        //
        // WHY IT IS NEEDED:
        //
        // the number of the cores that a session drives is a REAL axis of
        // the product (the S3 and S5 groups of the scenario matrix walk
        // it), and a board has ONE number of cores: the axis can only be
        // walked by telling the scheduler that the npu has another number.
        //
        // IT IS THE SAME HOOK AS THE ONE OF video_pipe (VP_NPU_CORES), so
        // that a measurement of one can be compared with a measurement of
        // the other with the same variable set.
        //
        // IT IS OFF BY DEFAULT: without the variable, the topology is the
        // one of the board.  it only SHORTENS the list of the cores (it
        // never invents a core that the board does not have), and it keeps
        // the ids of the board.
        {
            const char* env = std::getenv("VP_NPU_CORES");
            if (env != nullptr && env[0] != '\0') {
                const int wanted = std::atoi(env);
                if (wanted > 0 && wanted < static_cast<int>(m_topology.core_ids.size())) {
                    m_topology.core_ids.resize(static_cast<size_t>(wanted));
                    VP_WARN(vp_utils::string_format(
                        "[ep-scheduler] the TEST HOOK VP_NPU_CORES limits the npu to %d core(s)",
                        wanted));
                }
            }
        }

        // the monitor of the load of the cores is told which cores are the
        // ai ones: it is the same discovery, and the two must not drift
        // apart.
        vp_core_load_monitor::instance().set_ai_core_ids(m_topology.core_ids);

        // the sampling of the load starts here: the board has an npu, and
        // the load of its cores is the metric that says whether the
        // pipeline uses it well.
        //
        // the cost is a thread that wakes up once a second and reads the
        // /proc of the process: it is a few hundred microseconds, and it
        // is the price of a metric that used to be available only in a
        // benchmark run from the outside.
        vp_core_load_monitor::instance().start();

        VP_INFO(vp_utils::string_format(
            "[ep-scheduler] the npu of the board has %d core(s): %s",
            m_topology.core_count(),
            format_affinity(m_topology.core_ids).c_str()));
    }

    const vp_npu_topology& vp_ep_scheduler::topology() {
        std::lock_guard<std::mutex> guard(m_mutex);
        resolve_topology();
        return m_topology;
    }

    std::vector<int> vp_ep_scheduler::parse_affinity(const std::string& affinity) {
        std::vector<int> ids;
        std::stringstream stream(affinity);
        std::string item;
        while (std::getline(stream, item, ';')) {
            // a range is accepted too ("8;9;10" but also "8-11")
            const size_t dash = item.find('-');
            if (dash != std::string::npos) {
                const int from = atoi(item.substr(0, dash).c_str());
                const int to = atoi(item.substr(dash + 1).c_str());
                for (int i = from; i <= to; i++) {
                    ids.push_back(i);
                }
            }
            else if (!item.empty()) {
                ids.push_back(atoi(item.c_str()));
            }
        }
        return ids;
    }

    std::string vp_ep_scheduler::format_affinity(const std::vector<int>& cores) {
        std::string result;
        for (size_t i = 0; i < cores.size(); i++) {
            if (i > 0) {
                result += ";";
            }
            result += std::to_string(cores[i]);
        }
        return result;
    }

    // -------------------------------------------------------------------
    // the ALLOCATION OF A MODEL, READ BACK.
    // -------------------------------------------------------------------
    //
    // it is the machine interface of the report(): a caller that must
    // reason about ONE model (its mask of cores, its number of threads,
    // whether it shares its cores) asks the question here, and it does
    // not parse a text.
    //
    // it is a CONST query: it changes nothing, and it reserves nothing.
    bool vp_ep_scheduler::allocation_of(const std::string& model_id,
                                        vp_ep_allocation& out) const {
        std::lock_guard<std::mutex> guard(m_mutex);
        const auto it = m_slots.find(model_id);
        if (it == m_slots.end()) {
            return false;
        }
        out = it->second.alloc;
        return true;
    }

    bool vp_ep_scheduler::core_ids_of(const std::string& model_id,
                                      std::vector<int>& out) const {
        std::lock_guard<std::mutex> guard(m_mutex);
        const auto it = m_slots.find(model_id);
        if (it == m_slots.end()) {
            return false;
        }
        // the mask is a string for the vendor ("8;9;10"), and a list of
        // ids is what the caller needs.
        out = parse_affinity(it->second.alloc.affinity);
        // a mask that names a core that is NOT a core of the npu is a
        // broken mask: it is rejected, so that a caller that sums the load
        // of the cores does not sum the load of a core that does not
        // exist.
        resolve_topology();
        for (const int id : out) {
            if (std::find(m_topology.core_ids.begin(),
                          m_topology.core_ids.end(), id) == m_topology.core_ids.end()) {
                out.clear();
                return false;
            }
        }
        return !out.empty();
    }

    int vp_ep_scheduler::resolve_tcm_block_count() const {
        // the number of the blocks of the pool of tcm.
        //
        // it is the number of the CORES of the npu: the driver hands out one
        // block of 384KB per core of the npu (8 blocks on a k3).
        //
        // the value is read from the driver when it can be reached, the
        // number of the cores of the npu is the fallback.
        int blocks = 0;
#ifdef VP_WITH_ORT_SPACEMIT
        // the layout of the pool is asked to the runtime of the driver.
        // the helper of the backend does the same thing, the value is
        // duplicated here to avoid a dependency of the scheduler on the
        // onnxruntime.
        {
            struct vp_tcm_runtime {
                int (*layout_info)(void* info) = nullptr;
            };
            struct vp_tcm_layout {
                size_t block_size;
                size_t block_num;
                int is_fake_tcm;
            };
            void* handle = dlopen("libspine_tcm.so", RTLD_NOW | RTLD_GLOBAL);
            if (handle == nullptr) {
                handle = dlopen("libspine_tcm.so.3", RTLD_NOW | RTLD_GLOBAL);
            }
            if (handle != nullptr) {
                auto layout_info = reinterpret_cast<int (*)(void*)>(
                    dlsym(handle, "spine_tcm_runtime_layout_info"));
                if (layout_info != nullptr) {
                    vp_tcm_layout layout;
                    memset(&layout, 0, sizeof(layout));
                    if (layout_info(&layout) == 0 && layout.block_num > 0) {
                        blocks = static_cast<int>(layout.block_num);
                    }
                }
            }
        }
#endif
        if (blocks <= 0) {
            blocks = m_topology.core_count();
        }
        return blocks;
    }

    // -------------------------------------------------------------------
    // the allocation.
    // -------------------------------------------------------------------
    //
    // THE ALGORITHM:
    //
    // the models are sorted by their weight (the number of the cameras they
    // watch). the biggest one takes the biggest share of the npu.
    //
    // the npu is divided into GROUPS of cores. a group is a pair of cores
    // (8/9, 10/11, 12/13, 14/15): it is the unit the tcm blocks are
    // attached to, and it is the granularity that the provider likes (the
    // vendor sample uses "8;9" for one instance and "12;13;14;15" for a
    // vlm).
    //
    // the rules:
    //
    //   - a model that watches MANY cameras gets a group of its own and a
    //     batch that covers its cameras. it is the model that gives the
    //     npu its throughput.
    //
    //   - a model that watches FEW cameras shares the group of a bigger
    //     model. the sessions then share the tcm blocks of the group
    //     (rule R3), which is the ONLY way to have more resident models
    //     than there are groups.
    //
    //   - when the number of the models is bigger than the number of the
    //     groups, the models SHARE the groups. the sharing is allowed only
    //     between the models whose batch is 1: two batched models cannot
    //     share the cores, they would fight for them.
    //
    // the result is always a valid configuration: the sum of the
    // allocations never exceeds the resources of the board.
    // -------------------------------------------------------------------
    void vp_ep_scheduler::replan() {
        const int npu_cores = m_topology.core_count();
        if (npu_cores <= 0) {
            // no npu: every model gets the empty mask and the cpu provider.
            for (auto& item : m_slots) {
                item.second.alloc.affinity = "";
                item.second.alloc.intra_op_threads = 1;
                item.second.alloc.inter_op_threads = 1;
                item.second.alloc.tcm_blocks = 0;
                item.second.alloc.shared = false;
            }
            return;
        }

        // ------------------------------------------------------------------
        // THE ALLOCATION OF THE CORES.
        // ------------------------------------------------------------------
        //
        // WHY IT IS NOT "TWO CORES PER MODEL":
        //
        // the naive rule (a pair of cores per model) leaves the npu IDLE
        // when there are few models: the measurement on the k3 is clear.
        //
        //   1 session, batch 5, 8 cores, 1 caller : 103.3 img/s, AI 98%,
        //                                         HOST 1.00 core
        //   1 session, batch 5, 2 cores, 1 caller :  37.0 img/s, AI 22%
        //
        // the npu is a PIPELINE of 8 cores: a model that watches 5 cameras
        // needs the WHOLE pipeline to reach the full throughput, and it
        // needs only ONE caller thread (the host side of the provider spins
        // on one core whatever the number of the cores of the npu).
        //
        // THE RULE:
        //
        //   the cores of the npu are shared BETWEEN THE MODELS, in the
        //   proportion of their weight (the number of the cameras they
        //   watch), and the whole npu is always used.
        //
        //   - the models that watch several cameras are served first (they
        //     are the ones that need the throughput),
        //   - every model gets AT LEAST ONE core (a session with zero core
        //     cannot run),
        //   - the remaining cores are given in the proportion of the weights,
        //     with the largest remainder first (the sum of the allocations
        //     is always exactly the number of the cores of the npu).
        //
        // the number of the threads of the provider MUST be the number of
        // the cores of the mask: the provider refuses the session otherwise
        // ("intra_thread_affinity size mismatch: expected 2, got 1").
        // ------------------------------------------------------------------
        const int total_cores = npu_cores;

        // the models, sorted by weight (the number of the cameras): the
        // heaviest ones are served first.
        //
        // the RESERVED models are NOT in the list: they do not take the
        // cores of the npu away from the other models, they SHARE them.
        // their mask was given by reserve() and it does not change here.
        //
        // THE ORDER (the gap G-17):
        //
        // the models are sorted by their PRIORITY first, and by their
        // weight (the number of the cameras) second.
        //
        // WHY THE PRIORITY COMES FIRST:
        //
        // the priority answers "who goes first when they both want the
        // npu at the same time", and the weight answers "how much of the
        // npu does this model deserve". the priority is the POLICY of the
        // deployment, and it must not be diluted by the weight: a model
        // that watches one camera but MATTERS must not be served after a
        // model that watches ten cameras and does not.
        //
        // the DEFAULT priority is 0, and 0 means "the historical order":
        // the models of the default priority keep the order of their
        // weight, exactly as before. so the behaviour of the existing
        // deployments does NOT change.
        std::vector<std::pair<std::string, int>> ordered;
        for (const auto& item : m_slots) {
            if (item.second.alloc.reserved_user) {
                continue;
            }
            ordered.push_back({item.first, item.second.camera_count});
        }
        std::sort(ordered.begin(), ordered.end(),
                  [this](const std::pair<std::string, int>& a,
                         const std::pair<std::string, int>& b) {
                      // the priority is the FIRST key: it is the policy.
                      const int pa = m_slots.at(a.first).model_priority;
                      const int pb = m_slots.at(b.first).model_priority;
                      if (pa != pb) {
                          return pa > pb;
                      }
                      // then the weight: the historical order.
                      if (a.second != b.second) {
                          return a.second > b.second;
                      }
                      return a.first < b.first;
                  });

        // the batch of a model is the number of the cameras it watches, but
        // it never exceeds what the npu can give: a model that watches 20
        // cameras does not need a batch of 20 when the whole npu does 100
        // images/s.
        const int max_batch = 8;
        for (const auto& item : ordered) {
            auto& slot = m_slots[item.first];
            if (slot.requested_batch > 0) {
                // the caller declared the batch of the model: it is the size
                // of the MODEL FILE, it cannot be changed here.
                slot.alloc.batch_size = slot.requested_batch;
                continue;
            }
            int batch = std::min(std::max(item.second, 1), max_batch);
            slot.alloc.batch_size = batch;
        }

        // --- the number of the cores of every model.
        //
        // the cores are given by the WEIGHT of the models. the weight of a
        // model is the number of the cameras it watches: a model that
        // watches 5 cameras does 5 times the work of a model that watches
        // one.
        const int model_count = static_cast<int>(ordered.size());
        std::vector<int> cores_of(model_count, 0);
        if (model_count > 0) {
            // the total weight.
            long long total_weight = 0;
            for (const auto& item : ordered) {
                total_weight += std::max(1, item.second);
            }

            if (model_count >= total_cores) {
                // there are MORE models than cores: every model gets ONE
                // core, and the models that have the same core SHARE it.
                //
                // this is the configuration that was measured as working on
                // the k3: 12 sessions with epT=1 on the 8 cores of the npu
                // (143 img/s, HOST 6.24 cores).
                for (int i = 0; i < model_count; i++) {
                    cores_of[i] = 1;
                }
            }
            else {
                // the ideal share of every model.
                std::vector<double> ideal(model_count, 0.0);
                for (int i = 0; i < model_count; i++) {
                    ideal[i] = static_cast<double>(std::max(1, ordered[i].second)) *
                               total_cores / total_weight;
                }

                // every model gets at least one core.
                int used = 0;
                for (int i = 0; i < model_count; i++) {
                    cores_of[i] = 1;
                    used += 1;
                }

                // the remaining cores are given in the proportion of the
                // weights: the largest remainder first.
                std::vector<std::pair<double, int>> remainders;
                int remaining = total_cores - used;
                for (int i = 0; i < model_count; i++) {
                    const double want = ideal[i] - 1.0;
                    if (want <= 0.0) {
                        continue;
                    }
                    const int whole = static_cast<int>(want);
                    for (int k = 0; k < whole && remaining > 0; k++) {
                        cores_of[i]++;
                        remaining--;
                    }
                    remainders.push_back({want - whole, i});
                }
                // the cores that are left (the remainders) are given to the
                // models that lost the most.
                std::sort(remainders.begin(), remainders.end(),
                          [](const std::pair<double, int>& a,
                             const std::pair<double, int>& b) {
                              if (a.first != b.first) {
                                  return a.first > b.first;
                              }
                              return a.second < b.second;
                          });
                for (const auto& r : remainders) {
                    if (remaining <= 0) {
                        break;
                    }
                    cores_of[r.second]++;
                    remaining--;
                }
                // the cores that are STILL left (there are none when the
                // weights are integers, but the rounding may leave one) go
                // to the heaviest model.
                while (remaining > 0) {
                    cores_of[0]++;
                    remaining--;
                }

                // ------------------------------------------------------------------
                // THE LIMIT OF CORES OF A MODEL.
                // ------------------------------------------------------------------
                //
                // a model that declared a limit gets it: the cores it did not
                // take are given BACK to the pool, and the models that share
                // the npu can use them.
                //
                // WHY IT MATTERS (measured on the k3):
                //
                //   a batch of five pictures on EIGHT cores : 57ms  (87 fps)
                //   the same batch of five on TWO cores      : 33ms  (146 fps)
                //
                // the npu of the k3 is a set of spines that the provider
                // synchronises: a session that drives more cores than its
                // model can feed SPINS on the extra cores (they burn a whole
                // host core each) and the spines wait for each other.
                //
                // the limit is a property of the MODEL (the caller knows it),
                // not of the hardware: the scheduler only honours it.
                for (int i = 0; i < model_count; i++) {
                    const auto& slot = m_slots[ordered[i].first];
                    if (slot.max_cores <= 0) {
                        continue;
                    }
                    if (cores_of[i] <= slot.max_cores) {
                        continue;
                    }
                    const int given = cores_of[i] - slot.max_cores;
                    cores_of[i] = slot.max_cores;
                    remaining += given;
                }
                // the cores that were given back are given to the models
                // that have no limit and that can use them.
                for (int i = 0; i < model_count && remaining > 0; i++) {
                    const auto& slot = m_slots[ordered[i].first];
                    if (slot.max_cores > 0 && cores_of[i] >= slot.max_cores) {
                        continue;
                    }
                    cores_of[i]++;
                    remaining--;
                }

                // ------------------------------------------------------------------
                // THE DEFAULT LIMIT OF THE CORES OF A MODEL.
                // ------------------------------------------------------------------
                //
                // WHY IT EXISTS (the measurement of the board, 2026-12-04):
                //
                //   1 camera, 8 cores (the default of the scheduler):
                //       60% of the cpu, 21 results/s, 14.6ms of latency
                //   1 camera, 4 cores:
                //       0.6% of the cpu, 17 results/s, 12.8ms of latency
                //   1 camera, 2 cores:
                //       0.6% of the cpu, 10 results/s, 11.6ms of latency
                //
                // the eight cores are NOT faster: the latency is WORSE (the
                // spines of the npu wait for each other), and the eight
                // threads of the provider burn EIGHT WHOLE HOST CORES while
                // they wait.
                //
                // the reason is structural: the number of the threads of the
                // provider MUST be the number of the cores of its mask (the
                // provider refuses the session otherwise:
                // "intra_thread_affinity size mismatch"), and every one of
                // those threads spins while it waits for its spine.
                //
                // so the cores that a model gets must be the cores it can
                // FEED: a model that watches ONE camera cannot feed eight
                // cores, and the extra ones are pure waste.
                //
                // the default limit is therefore the number of the cameras of
                // the model, rounded up to a PAIR of cores (the npu works in
                // pairs of spines: a single core is half a pair).
                //
                // a model that watches MANY cameras keeps the whole npu, and
                // a model that declares an explicit limit (max_cores) keeps
                // it: the limit of the deployment always wins.
                for (int i = 0; i < model_count; i++) {
                    const auto& slot = m_slots[ordered[i].first];
                    if (slot.max_cores > 0) {
                        // the deployment declared a limit: it wins.
                        continue;
                    }
                    const int cameras = std::max(1, ordered[i].second);
                    const int default_limit = std::min(
                        total_cores, ((cameras + 1) / 2) * 2);
                    if (cores_of[i] <= default_limit) {
                        continue;
                    }
                    const int given = cores_of[i] - default_limit;
                    cores_of[i] = default_limit;
                    remaining += given;
                }
            }
        }

        // --- the masks.
        //
        // the cores are given in the order of the npu: the model that comes
        // first in the order takes the first ones.
        //
        // when there are more models than cores, the models that share a
        // core are the LAST ones (the first ones have a core of their
        // own).
        std::vector<bool> core_taken(m_topology.core_ids.size(), false);
        for (int i = 0; i < model_count; i++) {
            auto& slot = m_slots[ordered[i].first];
            // the RANK of the model in the order of the allocation: it is
            // the MEASUREMENT of the core level priority (the gap G-18).
            // 0 is the model that owns the first cores of the npu.
            slot.alloc.core_rank = i;
            std::vector<int> mask;
            // the number of the cores that are really taken: the loop walks
            // over ALL the cores of the npu, it does not stop at the count.
            int taken_count = 0;

            // ----------------------------------------------------------------
            // THE MUTATION HARNESS OF THE EXCLUSIVITY (see the top of the
            // file).  it is OFF in the real code.
            // ----------------------------------------------------------------
            const int mutation = vp_exclusive_mutation_id();
            const int dyn_mutation = vp_dynamic_mutation_id();
            if (mutation == 1) {
                // X1: EVERY MODEL GETS THE SAME FIXED SET OF CORES.
                //
                // the npu is OVER-COMMITTED: the models fight for the same
                // cores, and the cores are saturated by the first model
                // alone.
                //
                // the consequence that the S6 group must catch: the TOTAL
                // load does NOT grow with the number of the active models
                // (the cores are already at their maximum), and the model
                // that is already running is SQUEEZED when the next one is
                // activated (its throughput collapses).
                //
                // that is exactly the symptom of the exclusivity: the
                // "total does not grow" and the "the others are squeezed".
                const size_t shared = (m_topology.core_ids.size() >= 2) ? 2 : 1;
                for (size_t k = 0; k < shared && k < m_topology.core_ids.size(); k++) {
                    mask.push_back(m_topology.core_ids[k]);
                }
            }
            else if (mutation == 3) {
                // X3: EVERY MODEL GETS THE WHOLE NPU.
                //
                // the sessions fight for ALL the cores: the load of the
                // total saturates at the maximum of the npu, and it does
                // NOT grow with the number of the models.
                mask = m_topology.core_ids;
            }
            else if (dyn_mutation == 3) {
                // Y3: THE REPLAN OVER-SUBSCRIBES THE NPU.
                //
                // every model gets the WHOLE npu, and the union of the
                // masks is then GREATER than the number of the cores.
                //
                // the consequence that the S4 group must catch: the rule
                // R2 is broken (the union of the masks is not greater than
                // the npu), and it is broken at EVERY step of the dynamic
                // change.
                mask = m_topology.core_ids;
            }
            else if (dyn_mutation == 1) {
                // Y1: THE REPLAN IGNORES THE NUMBER OF THE CORES THAT IS
                // ASKED FOR.
                //
                // the mask of the model KEEPS the cores it had: the
                // dynamic change of the number of the cores becomes a
                // SILENT NO-OP.
                //
                // the consequence that the S4 group must catch: the caller
                // that asks for 4 cores still reads back the old mask, and
                // the assertion S4-1-b ("the number of the cores does not
                // exceed the number that was asked for, and the change is
                // really applied") must FAIL.
                //
                // the mask is the one of the PREVIOUS plan: it is kept in
                // "slot.alloc.affinity", and it is decoded here.
                const std::string& prev = slot.alloc.affinity;
                if (!prev.empty()) {
                    size_t start = 0;
                    while (start < prev.size()) {
                        const size_t sep = prev.find(';', start);
                        const std::string one = prev.substr(
                            start, (sep == std::string::npos) ? std::string::npos
                                                              : sep - start);
                        if (!one.empty()) {
                            mask.push_back(std::atoi(one.c_str()));
                        }
                        if (sep == std::string::npos) {
                            break;
                        }
                        start = sep + 1;
                    }
                }
                if (mask.empty()) {
                    // no previous mask: the model takes the first core.
                    mask.push_back(m_topology.core_ids[0]);
                }
            }
            else {
            for (size_t c = 0; c < m_topology.core_ids.size(); c++) {
                if (taken_count >= cores_of[i]) {
                    break;
                }
                if (core_taken[c]) {
                    continue;
                }
                core_taken[c] = true;
                mask.push_back(m_topology.core_ids[c]);
                taken_count++;
            }
            }
            if (mask.empty()) {
                // there is no free core: the model SHARES one with the
                // models that are already there. the provider accepts it:
                // the sessions with epT=1 share the tcm blocks of their
                // pair.
                for (size_t c = 0; c < m_topology.core_ids.size(); c++) {
                    if (!core_taken[c]) {
                        core_taken[c] = true;
                        mask.push_back(m_topology.core_ids[c]);
                        break;
                    }
                }
                if (mask.empty()) {
                    mask.push_back(m_topology.core_ids[0]);
                }
                slot.alloc.shared = true;
                slot.shares_with = ordered[0].first;
            }
            else {
                slot.alloc.shared = false;
                slot.shares_with.clear();
            }

            slot.alloc.affinity = format_affinity(mask);
            slot.alloc.intra_op_threads = static_cast<int>(mask.size());
            // the tcm blocks are attached to the CORES, not to the pairs.
            //
            // the measurement on the k3:
            //
            //   one session on 2 cores              : 2 blocks
            //   one session on 4 cores              : 4 blocks
            //   one session on 8 cores              : 8 blocks
            //   one on 8 cores + one on 4 of them   : 8 blocks (not 12)
            //   one on 4 cores + one on 4 others    : 8 blocks
            //   two sessions on the same 8 cores    : 8 blocks
            //
            // so a session consumes ONE BLOCK PER CORE of its mask, and the
            // sessions that cover the same core SHARE its block.
            //
            // the AGGREGATE of the blocks is computed by
            // used_tcm_blocks_locked(), and it counts the DISTINCT cores:
            // it is the number that decides whether the configuration fits.
            slot.alloc.tcm_blocks = static_cast<int>(mask.size());
        }
    }

    vp_ep_allocation vp_ep_scheduler::allocate(const std::string& model_id,
                                               int camera_count,
                                               int requested_batch,
                                               int max_cores,
                                               int model_priority) {
        std::lock_guard<std::mutex> guard(m_mutex);
        resolve_topology();

        vp_model_slot& slot = m_slots[model_id];
        slot.camera_count = std::max(1, camera_count);
        slot.model_priority = model_priority;
        // THE ID OF THE MODEL IN ITS OWN ALLOCATION.
        //
        // it was NEVER set, and the allocation was handed back to the
        // caller with an empty id.  the callers ignored it (they know
        // their own model), so it did not break anything, but it was a
        // lie: a field that exists and is always empty is a field that
        // a reader will trust.
        //
        // it matters now that the allocation is READ BACK
        // (allocation_of()): the read-back must identify the model it
        // belongs to, otherwise the caller has to remember which model
        // it asked about -- and a caller that mixes them up gets the
        // mask of ANOTHER model, and measures the wrong cores.
        slot.alloc.model_id = model_id;
        if (max_cores > 0) {
            // the caller knows the shape of its model: it declares the
            // number of the npu cores that the model can really feed.
            slot.max_cores = std::min(max_cores, m_topology.core_count());
        }
        if (requested_batch > 0) {
            // the caller knows better than the scheduler: it knows that the
            // model is a batched one, and the batch is the size of the
            // MODEL FILE (the provider of the npu pins it).
            slot.requested_batch = requested_batch;
            slot.alloc.batch_size = requested_batch;
        }

        replan();

        VP_INFO(vp_utils::string_format(
            "[ep-scheduler] the model '%s' (%d camera(s), priority %d) got "
            "the cores '%s', %d thread(s), batch %d%s%s",
            model_id.c_str(), slot.camera_count, slot.model_priority,
            slot.alloc.affinity.c_str(), slot.alloc.intra_op_threads,
            slot.alloc.batch_size, slot.alloc.shared ? " (shared)" : "",
            slot.max_cores > 0 ? " (core limit)" : ""));

        return slot.alloc;
    }

    void vp_ep_scheduler::release(const std::string& model_id) {
        std::lock_guard<std::mutex> guard(m_mutex);

        // ----------------------------------------------------------------
        // THE MUTATION HARNESS OF THE DYNAMIC ALLOCATION (see the top of
        // the file).  it is OFF in the real code.
        // ----------------------------------------------------------------
        //
        // Y2: THE RELEASED CORES ARE NOT GIVEN BACK.
        //
        // the slot of the model is NOT erased: the model keeps its mask in
        // the plan of the scheduler, and the cores it held are NOT given
        // back to the pool.
        //
        // the consequence that the S4 group must catch: the union of the
        // masks does NOT go down when a model leaves, and the model that
        // was removed still reads back an allocation.
        // (S4-2-b must FAIL)
        if (vp_dynamic_mutation_id() == 2) {
            replan();
            return;
        }

        m_slots.erase(model_id);
        // the pair of the tcm is given back (the defect E-67): the model
        // does not use it any more, and the other models of this process
        // may take it.
        release_tcm_pair(model_id);
        // and it is given back in the SHARED state (E-66, third round):
        // the other processes of the board must be able to take it.
        {
            vp_ep_scheduler::tcm_pair_guard shared_guard;
            unshare_tcm_pair();
        }
        replan();
    }

    // -------------------------------------------------------------------
    // the RESERVATION of the cores.
    // -------------------------------------------------------------------
    //
    // WHAT IT DOES:
    //
    // the model gets a mask of `core_count` cores, and those cores are NOT
    // taken away from the other models: they are SHARED.
    //
    // WHY:
    //
    // the reservation is a PRIORITY and not a LOCK:
    //
    //   - the affinity of the cores is fixed at the creation of the
    //     session: a session cannot be moved to another set of cores
    //     without being recreated (500 ms),
    //   - and a session that does not submit any work uses NO npu core
    //     (measured: two sessions with the same mask, one of them idle:
    //     the idle one costs 0 npu core and 0 host core).
    //
    // so the reserved cores are used by the detectors ALL THE TIME (they
    // are never wasted), and the reserved model takes them when it runs:
    // the gate of vp_core_gate stops the detectors from submitting while
    // the borrow lasts.
    //
    // THE CORES THAT ARE RESERVED:
    //
    // they are the cores of the npu, taken in PAIRS (the pairs of the
    // blocks of the tcm: 8/9, 10/11, 12/13, 14/15), and the pair that
    // is taken is the FIRST pair whose blocks are free (the defect
    // E-66: the mask used to be always the LAST cores, and every
    // process fought for the same pair of the tcm).
    //
    // the reservation is a SUBSET of the mask of the detectors, and the
    // two masks overlap: the detectors can use the reserved cores when
    // the vlm is idle.
    vp_ep_allocation vp_ep_scheduler::reserve(const std::string& model_id,
                                              int core_count,
                                              int camera_count,
                                              int model_priority) {
        std::lock_guard<std::mutex> guard(m_mutex);
        resolve_topology();

        const int npu_cores = m_topology.core_count();
        const int want = std::max(1, std::min(core_count, npu_cores));

        vp_model_slot& slot = m_slots[model_id];
        slot.camera_count = std::max(1, camera_count);
        slot.model_priority = model_priority;
        slot.reserved_cores = want;
        slot.alloc.reserved_user = true;
        slot.alloc.reserved_cores = want;
        slot.alloc.model_priority = model_priority;
        // the id of the model in its own allocation (see allocate()).
        slot.alloc.model_id = model_id;

        // the mask of the reservation: the cores of the npu, taken in
        // PAIRS (a pair of the cores is a pair of the blocks of the tcm:
        // the blocks come in pairs, and a session that is on a core
        // without its block cannot work).
        //
        // -----------------------------------------------------------------
        // WHY IT IS NOT ALWAYS THE LAST CORES (the defect E-66).
        // -----------------------------------------------------------------
        //
        // the mask used to be ALWAYS the last `want` cores of the npu.
        // the consequence is measured on the board (2026-11-27):
        //
        //   the model 'the vlm' RESERVES 2 core(s): '14;15'
        //   ... three different processes, each with its own vlm:
        //       the provider threads of the worker 1: cores 14, 15
        //       the provider threads of the worker 2: cores 14, 15
        //       the provider threads of the worker 3: cores 14, 15
        //
        //   the blocks of the tcm that were really acquired:
        //       blk 6: mask=0xc000 (cores 14;15) owner=1454658
        //       blk 7: mask=0xc000 (cores 14;15) owner=1454661
        //       **the other SIX blocks were NOT acquired at all**
        //
        // so the three sessions CONTEND for the SAME pair of the tcm, and
        // they serialise on it: the repetition that took 9.4 s alone took
        // **more than 10 minutes** with three of them.
        //
        // WHY IT MATTERS: the reservation is supposed to be a way to give
        // the cores to the model that has the priority.  giving the same
        // cores to EVERY model makes the reservation a **naming** and not
        // a **distribution**: the npu has four pairs of the tcm, and
        // every model was fighting for the last one.
        //
        // THE RULE: the pairs are distributed over the models that
        // reserve, in the order of the reservation.  the first model
        // takes the FIRST pair, the second the next one, and so on; when
        // they are more than the number of the pairs, they share (the
        // reservation is a priority, not a lock).
        //
        // the pairs are the pairs of the CONSECUTIVE cores of the npu
        // (8;9), (10;11), (12;13), (14;15) -- the layout of the blocks
        // of the tcm of the driver.
        //
        // -----------------------------------------------------------------
        // THE DISTRIBUTION IS CROSS-PROCESS (the defect E-66).
        // -----------------------------------------------------------------
        //
        // the index of the model in the map of the slots is NOT enough:
        // **every process has its own scheduler**, and every process
        // starts with an empty map, so the FIRST model of every process
        // got the FIRST pair -- and the three processes of the
        // repetitions of the case S7-09 all asked for the same pair.
        //
        // the index is therefore computed from the blocks of the tcm
        // that are **really acquired by a living process**: the pair of
        // this model is the first pair whose blocks are FREE.
        //
        // this is the only index that is correct across the processes:
        // the blocks of the tcm are a **resource of the board**, shared
        // by every process, and the driver hands them out by the mask.
            // ----------------------------------------------------------------
            // THE CHOICE OF THE PAIR IS CROSS-PROCESS (the defect E-66).
            // ----------------------------------------------------------------
            //
            // the index of the model in the map of the slots is NOT enough:
            // **every process has its own scheduler**, and every process
            // starts with an empty map, so the FIRST model of every process
            // got the FIRST pair -- and the three processes of the
            // repetitions of the case S7-09 all asked for the same pair.
            //
            // the index is therefore computed from the blocks of the tcm
            // that are **really acquired by a living process**: the pair of
            // this model is the first pair whose blocks are FREE.
            //
            // this is the only index that is correct across the processes:
            // the blocks of the tcm are a **resource of the board**, shared
            // by every process, and the driver hands them out by the mask.
            //
            // ----------------------------------------------------------------
            // AND THE CHOICE IS DONE UNDER A CROSS-PROCESS LOCK.
            // ----------------------------------------------------------------
            //
            // the choice of the pair and the ACQUISITION of the blocks are
            // two different moments: the scheduler chooses the pair, and
            // the driver acquires the blocks later, when the session is
            // created.
            //
            // so two processes that start at the SAME time both see the
            // pair as free, and they both take it.  this was MEASURED on
            // the 2026-11-27, TWICE:
            //
            //   1. three workers that started together all took the pair 1
            //      (the cores 10;11), and the repetition took **121 s**
            //      instead of 9.4 s;
            //   2. the offset by the pid did NOT fix it: the three pids
            //      (1602466, 1602578, 1603154) are **CONGRUENT modulo 4**,
            //      so they all started their scan at the same place and
            //      all took the pair 2 (the cores 12;13) -- the run did
            //      98 iterations in 5 minutes and then **STALLED**.
            //
            // A HASH OF THE PID IS NOT A LOCK.  the only correct answer
            // is a real mutual exclusion over the resource.
            //
            // the lock is a LOCKFILE on the board: it is held while the
            // pair is chosen, and it is released when the session is
            // created (the driver has acquired the blocks by then).
            //
            // it is a lock of the KERNEL (`flock`): it is released when
            // the process dies, so there is **no stale lock**.
            std::vector<int> mask;
            const std::vector<int>& ids = m_topology.core_ids;
            const int total = static_cast<int>(ids.size());
            if (total <= 0) {
                // no npu: the mask stays empty (the session runs on the cpu).
            } else {
                // the pairs of the tcm: two consecutive cores.
                const int pair_size = 2;
                const int npairs = (total + pair_size - 1) / pair_size;

                // -----------------------------------------------------------------
                // THE LOCK IS A SCOPED GUARD (the defect E-67).
                // -----------------------------------------------------------------
                //
                // WHY THE LOCK MUST NOT OUTLIVE THE SCAN:
                //
                // the lock used to be kept until the session was created,
                // so that the next process would not choose the same pair
                // before the driver had really acquired the blocks.  that
                // CREATED A DEADLOCK (the defect E-67), measured on the
                // board on the 2026-11-27:
                //
                //   the backtrace of the hung process:
                //     flock() <- acquire_pair_lock() <- reserve()
                //                <- ensure_session() <- create_session()
                //
                //   and the process held TWO descriptors on the same file:
                //     fd 4 -> /tmp/vp_tcm_pair.lock  (LOCKED)
                //     fd 7 -> /tmp/vp_tcm_pair.lock  (WAITING)
                //
                // the reason is that reserve() is called TWICE for the same
                // model: once by the registry (when the model is declared)
                // and once by ensure_session() (when the session is
                // created).  the first call kept the lock, and the second
                // call tried to take it AGAIN, on ANOTHER descriptor.
                //
                // `flock` is a lock of the OPEN FILE DESCRIPTION, not of
                // the process: two descriptors of the same file in the same
                // process CONFLICT, and the second one blocks FOREVER.
                //
                // THE PATTERN THAT IS CORRECT is the classic
                // "choose under the lock, then register":
                //
                //   1. the lock is taken,
                //   2. the pair is chosen among the pairs that are free,
                //   3. the lock is RELEASED (the guard goes out of scope),
                //   4. the pair is REGISTERED as taken by this process, so
                //      that the NEXT reserve() of the SAME process sees it
                //      as busy (this is what makes the two calls of
                //      reserve() consistent, and it is what removes the
                //      deadlock),
                //   5. the session is created (the driver acquires the
                //      blocks), and the pair is given back when the model
                //      is released.
                //
                // the residual window between 3 and 5 is harmless: the
                // other processes see the blocks of the driver as busy as
                // soon as the session is created, and there are only 4
                // pairs on the k3.
                {
                    vp_ep_scheduler::tcm_pair_guard guard;

                    // -----------------------------------------------------------------
                    // THE PAIR OF THIS MODEL IS ALREADY CHOSEN (the defect E-68).
                    // -----------------------------------------------------------------
                    //
                    // reserve() is called TWICE for the same model: once by
                    // the registry (when the model is declared) and once by
                    // ensure_session() (when the session is created).
                    //
                    // the second call MUST return the SAME mask as the
                    // first one.  it did not: the measurement on the board
                    // (2026-11-27) shows the two calls disagreeing:
                    //
                    //   the model 'vlm_test_19' RESERVES 2 core(s): '10;11'
                    //   the model 'vlm_test_19' RESERVES 2 core(s): '8;9'
                    //
                    // the reason is that the first call REGISTERED its
                    // pair as taken, so the second call saw it as busy and
                    // chose ANOTHER one.  the mask that is used by the
                    // session is the one of the SECOND call, and the
                    // blocks of the tcm that the driver acquires are the
                    // ones of that mask: the registration of the first call
                    // was therefore a LIE.
                    //
                    // the fix: when the model already has a pair, that pair
                    // is REUSED.  it is the only consistent behaviour: the
                    // decision of the pair belongs to the model, not to the
                    // call.
                    int pair_index = -1;
                    auto it = m_taken_pairs.find(model_id);
                    if (it != m_taken_pairs.end()) {
                        pair_index = it->second;
                    }

                    if (pair_index < 0) {
                        // the pairs that are really busy: the blocks that are
                        // acquired by a process that is still alive, plus the
                        // pairs that THIS process has already taken (step 4),
                        // plus the pairs that the OTHER PROCESSES have
                        // registered (the defect E-66, the third round).
                        std::vector<bool> pair_busy(npairs, false);
                        for (const auto& busy_pair : busy_tcm_pairs()) {
                            if (busy_pair >= 0 && busy_pair < npairs) {
                                pair_busy[busy_pair] = true;
                            }
                        }
                        for (const auto& taken_pair : taken_tcm_pairs()) {
                            if (taken_pair >= 0 && taken_pair < npairs) {
                                pair_busy[taken_pair] = true;
                            }
                        }
                        for (const auto& taken_pair : shared_taken_tcm_pairs()) {
                            if (taken_pair >= 0 && taken_pair < npairs) {
                                pair_busy[taken_pair] = true;
                            }
                        }

                        // the first free pair.
                        for (int tries = 0; tries < npairs; ++tries) {
                            if (!pair_busy[tries]) {
                                pair_index = tries;
                                break;
                            }
                        }
                        if (pair_index < 0) {
                            // every pair is busy: the last one is used (the
                            // reservation is a priority, not a lock).
                            pair_index = npairs - 1;
                        }
                    }

                    // the cores of the pair.
                    for (int i = 0; i < want; ++i) {
                        const int index = pair_index * pair_size + i;
                        if (index < total) {
                            mask.push_back(ids[index]);
                        }
                    }
                    // if the model wants more cores than its pair has (and
                    // the npu has more), the next pairs are added.
                    for (int i = static_cast<int>(mask.size()); i < want; ++i) {
                        const int index = i % total;
                        mask.push_back(ids[index]);
                    }

                    // THE PAIR IS REGISTERED AS TAKEN BY THIS PROCESS
                    // (step 4): it is given back when the model is released.
                    take_tcm_pair(model_id, pair_index);

                    // AND IT IS REGISTERED IN THE SHARED STATE (E-66, third
                    // round): the other processes must see that this pair is
                    // taken, otherwise they all take the same one (the
                    // measurement: 315 reservations, all of them on '8;9').
                    share_tcm_pair(model_id, pair_index);
                }
            }
        slot.alloc.affinity = format_affinity(mask);
        slot.alloc.intra_op_threads = static_cast<int>(mask.size());
        slot.alloc.inter_op_threads = 1;
        slot.alloc.batch_size = std::max(1, slot.requested_batch);
        slot.alloc.shared = false;

        // the tcm blocks of the reservation: the blocks are SHARED with the
        // sessions whose mask covers the same cores (measured: a session on
        // 8 cores and a session on 4 of those cores use 8 blocks, not 12).
        slot.alloc.tcm_blocks = static_cast<int>(mask.size());

        VP_INFO(vp_utils::string_format(
            "[ep-scheduler] the model '%s' RESERVES %d core(s): '%s' "
            "(the cores are shared with the other models: the reservation is "
            "a priority, not a lock)",
            model_id.c_str(), want, slot.alloc.affinity.c_str()));

        return slot.alloc;
    }

    // -------------------------------------------------------------------
    // the SCOPED GUARD of the lock of the choice of the pair (E-67).
    // -------------------------------------------------------------------
    vp_ep_scheduler::tcm_pair_guard::tcm_pair_guard() {
        const char* dir = ::getenv("VP_TCM_LOCK_DIR");
        const std::string path = (dir != nullptr && dir[0] != '\0')
            ? std::string(dir) + "/vp_tcm_pair.lock"
            : std::string("/tmp/vp_tcm_pair.lock");

        m_fd = ::open(path.c_str(), O_CREAT | O_RDWR, 0666);
        if (m_fd < 0) {
            // the lock is not available: the choice is made without it
            // (the worst case is a contention, not a crash).
            return;
        }
        if (::flock(m_fd, LOCK_EX) != 0) {
            ::close(m_fd);
            m_fd = -1;
        }
    }

    vp_ep_scheduler::tcm_pair_guard::~tcm_pair_guard() {
        if (m_fd < 0) {
            return;
        }
        ::flock(m_fd, LOCK_UN);
        ::close(m_fd);
        m_fd = -1;
    }

    // -------------------------------------------------------------------
    // the pairs of the tcm that THIS PROCESS has taken (the defect E-67).
    // -------------------------------------------------------------------
    std::vector<int> vp_ep_scheduler::taken_tcm_pairs() const {
        std::vector<int> taken;
        for (const auto& item : m_taken_pairs) {
            if (item.second >= 0) {
                taken.push_back(item.second);
            }
        }
        return taken;
    }

    void vp_ep_scheduler::take_tcm_pair(const std::string& model_id,
                                        int pair_index) {
        if (pair_index < 0) {
            m_taken_pairs.erase(model_id);
            return;
        }
        m_taken_pairs[model_id] = pair_index;
    }

    void vp_ep_scheduler::release_tcm_pair(const std::string& model_id) {
        m_taken_pairs.erase(model_id);
    }

    // -------------------------------------------------------------------
    // the SHARED registry of the pairs (the defect E-66, third round).
    // -------------------------------------------------------------------
    //
    // WHY IT IS NEEDED:
    //
    // the lock (flock) only SERIALISES the scan: it makes sure that two
    // processes do not scan at the same time.  but the state that the scan
    // reads was the state of the DRIVER (the blocks that are acquired),
    // and the driver only acquires the blocks when the session is created
    // -- that is, a few hundred milliseconds AFTER the scan.
    //
    // the measurement on the board (2026-11-27) shows the gap:
    //
    //   three workers that started together, and the log says:
    //     315 reservations, ALL of them on the pair '8;9'
    //
    // the three processes were serialised by the lock, but they all saw
    // the pair '8;9' as free, because none of them had created its
    // session yet.  the serialisation of the scan is NOT a distribution of
    // the resource.
    //
    // THE FIX: the state of the choice is SHARED.  every process writes
    // the pair it has chosen in a common file, and reads the pairs that
    // the other processes have chosen.  the file is written under the SAME
    // lock, so the read-modify-write is atomic.
    //
    // THE STALE ENTRIES: the file records the PID of the owner of every
    // entry.  an entry whose owner is dead is STALE and it is ignored
    // (and it is removed the next time the file is written).  this is the
    // same rule as the one of the blocks of the driver.
    //
    // THE FORMAT: one line per entry:
    //   <pid> <pair_index>
    std::string vp_ep_scheduler::shared_state_path() {
        const char* dir = ::getenv("VP_TCM_LOCK_DIR");
        return (dir != nullptr && dir[0] != '\0')
            ? std::string(dir) + "/vp_tcm_pairs.state"
            : std::string("/tmp/vp_tcm_pairs.state");
    }

    std::vector<int> vp_ep_scheduler::shared_taken_tcm_pairs() {
        std::vector<int> taken;
        std::ifstream in(shared_state_path());
        if (!in.good()) {
            return taken;
        }
        const int self = static_cast<int>(::getpid());
        std::string line;
        while (std::getline(in, line)) {
            int pid = 0;
            int pair = -1;
            if (std::sscanf(line.c_str(), "%d %d", &pid, &pair) != 2) {
                continue;
            }
            if (pair < 0) {
                continue;
            }
            // the entry of THIS process is not a conflict: it is the
            // registry of the process (m_taken_pairs), and it is already
            // counted.
            if (pid == self) {
                continue;
            }
            // the owner must be ALIVE: a dead process leaves a stale
            // entry, and it must not block the pair forever.
            char path[64];
            ::snprintf(path, sizeof(path), "/proc/%d", pid);
            if (::access(path, F_OK) != 0) {
                continue;
            }
            taken.push_back(pair);
        }
        return taken;
    }

    void vp_ep_scheduler::share_tcm_pair([[maybe_unused]] const std::string& model_id,
                                         int pair_index) {
        if (pair_index < 0) {
            return;
        }
        const std::string path = shared_state_path();
        // the file is rewritten with the entries of the living processes.
        std::vector<std::pair<int, int>> alive;
        {
            std::ifstream in(path);
            std::string line;
            while (std::getline(in, line)) {
                int pid = 0;
                int pair = -1;
                if (std::sscanf(line.c_str(), "%d %d", &pid, &pair) != 2) {
                    continue;
                }
                char proc[64];
                ::snprintf(proc, sizeof(proc), "/proc/%d", pid);
                if (::access(proc, F_OK) != 0) {
                    continue;   // the owner is dead: the entry is stale.
                }
                alive.emplace_back(pid, pair);
            }
        }
        // the entry of this process is replaced, not duplicated.
        const int self = static_cast<int>(::getpid());
        bool found = false;
        for (auto& entry : alive) {
            if (entry.first == self) {
                entry.second = pair_index;
                found = true;
            }
        }
        if (!found) {
            alive.emplace_back(self, pair_index);
        }

        // the write is ATOMIC: the file is written in a temporary file
        // and it is renamed (rename is atomic on the same file system).
        const std::string tmp = path + "." + std::to_string(self) + ".tmp";
        {
            std::ofstream out(tmp, std::ios::trunc);
            if (!out.good()) {
                return;
            }
            for (const auto& entry : alive) {
                out << entry.first << " " << entry.second << "\n";
            }
        }
        ::rename(tmp.c_str(), path.c_str());
    }

    void vp_ep_scheduler::unshare_tcm_pair() {
        const std::string path = shared_state_path();
        const int self = static_cast<int>(::getpid());
        std::vector<std::pair<int, int>> alive;
        {
            std::ifstream in(path);
            std::string line;
            while (std::getline(in, line)) {
                int pid = 0;
                int pair = -1;
                if (std::sscanf(line.c_str(), "%d %d", &pid, &pair) != 2) {
                    continue;
                }
                if (pid == self) {
                    continue;   // the entry of this process is removed.
                }
                char proc[64];
                ::snprintf(proc, sizeof(proc), "/proc/%d", pid);
                if (::access(proc, F_OK) != 0) {
                    continue;
                }
                alive.emplace_back(pid, pair);
            }
        }
        const std::string tmp = path + "." + std::to_string(self) + ".tmp";
        {
            std::ofstream out(tmp, std::ios::trunc);
            if (!out.good()) {
                return;
            }
            for (const auto& entry : alive) {
                out << entry.first << " " << entry.second << "\n";
            }
        }
        ::rename(tmp.c_str(), path.c_str());
    }

    // -------------------------------------------------------------------
    // the pairs of the tcm that are really BUSY.
    // -------------------------------------------------------------------
    //
    // WHY IT IS NEEDED (the defect E-66):
    //
    // the blocks of the tcm are a resource of the BOARD, shared by every
    // process.  the driver hands them out by the mask of the affinity,
    // and it records the owner of every block.
    //
    // the scheduler of a process only knows the models of ITS OWN
    // process: the index of a model in the map of the slots is
    // therefore **useless across the processes** (every process starts
    // with an empty map, so the first model of every process took the
    // first pair -- and the three processes of the repetitions of the
    // case S7-09 all fought for the same pair of the tcm).
    //
    // the only index that is correct across the processes is the one of
    // the blocks that are really acquired by a living process.
    //
    // the return value: the index of the pair (0 is the pair of the
    // cores 8;9, 1 is the pair of the cores 10;11, and so on).
    std::vector<int> vp_ep_scheduler::busy_tcm_pairs() const {
        std::vector<int> busy;
#ifdef VP_WITH_ORT_SPACEMIT
        // the layout of the pool is asked to the runtime of the driver.
        // the helper of the backend does the same thing, the value is
        // duplicated here to avoid a dependency of the scheduler on the
        // onnxruntime.
        struct vp_tcm_runtime {
            int (*layout_info)(void* info) = nullptr;
            int (*block_info)(int id, void* info) = nullptr;
        };
        struct vp_tcm_layout {
            size_t block_size;
            size_t block_num;
            int is_fake_tcm;
        };
        struct vp_tcm_block {
            int id;
            void* va;
            size_t size;
            uint64_t phys_addr;
            uint64_t cpu_affinity_mask;
            int owner_tid;
            int is_acquired;
        };

        void* handle = dlopen("libspine_tcm.so", RTLD_NOW | RTLD_GLOBAL);
        if (handle == nullptr) {
            handle = dlopen("libspine_tcm.so.3", RTLD_NOW | RTLD_GLOBAL);
        }
        if (handle != nullptr) {
            auto layout_info = reinterpret_cast<int (*)(void*)>(
                dlsym(handle, "spine_tcm_runtime_layout_info"));
            auto block_info = reinterpret_cast<int (*)(int, void*)>(
                dlsym(handle, "spine_tcm_runtime_mem_info"));
            if (layout_info != nullptr && block_info != nullptr) {
                vp_tcm_layout layout;
                memset(&layout, 0, sizeof(layout));
                if (layout_info(&layout) == 0 && layout.block_num > 0) {
                    for (size_t id = 0; id < layout.block_num; id++) {
                        vp_tcm_block block;
                        memset(&block, 0, sizeof(block));
                        if (block_info(static_cast<int>(id), &block) != 0) {
                            continue;
                        }
                        if (block.is_acquired == 0) {
                            continue;
                        }
                        // the block belongs to a process that is still
                        // alive: it is busy, and it is not ours to take.
                        if (block.owner_tid <= 0) {
                            continue;
                        }
                        char path[64];
                        snprintf(path, sizeof(path), "/proc/%d", block.owner_tid);
                        if (::access(path, F_OK) != 0) {
                            // the owner is gone: the block is stale.
                            continue;
                        }
                        // the pair of the block: the mask of the block is
                        // the pair of the cores (0x300 -> the cores 8;9,
                        // that is the pair 0).
                        const int pair_index = vp_ep_scheduler::tcm_pair_of_mask(
                            block.cpu_affinity_mask, m_topology.core_ids);
                        if (pair_index >= 0) {
                            busy.push_back(pair_index);
                        }
                    }
                }
            }
        }
#endif
        // the duplicates are removed (a pair has two blocks).
        std::sort(busy.begin(), busy.end());
        busy.erase(std::unique(busy.begin(), busy.end()), busy.end());
        return busy;
    }

    // -------------------------------------------------------------------
    // the index of the pair of the tcm that a mask of the affinity names.
    // -------------------------------------------------------------------
    //
    // the mask of a block of the tcm is the mask of the CORES of its
    // pair (0x300 -> the cores 8;9 -> the pair 0, 0xc00 -> the cores
    // 10;11 -> the pair 1, and so on).  the index is the index of the
    // first core of the pair in the topology of the npu, divided by two.
    int vp_ep_scheduler::tcm_pair_of_mask(uint64_t mask,
                                          const std::vector<int>& core_ids) {
        if (mask == 0 || core_ids.empty()) {
            return -1;
        }
        // the first core of the mask that belongs to the npu.
        int first = -1;
        for (size_t i = 0; i < core_ids.size(); i++) {
            const uint64_t bit = 1ULL << core_ids[i];
            if ((mask & bit) != 0) {
                first = static_cast<int>(i);
                break;
            }
        }
        if (first < 0) {
            return -1;
        }
        return first / 2;
    }

    // -------------------------------------------------------------------
    // the number of the tcm blocks that are used.
    // -------------------------------------------------------------------
    //
    // WHY IT IS NOT THE SUM:
    //
    // the tcm blocks are attached to the CORES, and the sessions that
    // cover the same core SHARE its block. the measurement on the k3:
    //
    //   one session on 8 cores                  : 8 blocks
    //   one session on 4 cores                  : 4 blocks
    //   one on 8 cores + one on 4 of them      : 8 blocks  (not 12)
    //   one on 4 cores + one on 4 others       : 8 blocks
    //   two sessions on the same 8 cores        : 8 blocks
    //
    // so the number of the blocks is the number of the DISTINCT cores that
    // are covered by the masks of the sessions. it is what the sum of the
    // masks over-counts, and the over-count is fatal: the pool has only 8
    // blocks, and a wrong count makes the scheduler refuse to give the
    // cores to a model that would have fitted.
    int vp_ep_scheduler::used_tcm_blocks_locked() const {
        std::set<int> cores;
        for (const auto& item : m_slots) {
            for (const int id : parse_affinity(item.second.alloc.affinity)) {
                cores.insert(id);
            }
        }
        return static_cast<int>(cores.size());
    }

    int vp_ep_scheduler::used_tcm_blocks() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return used_tcm_blocks_locked();
    }

    int vp_ep_scheduler::total_tcm_blocks() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return resolve_tcm_block_count();
    }

    // -------------------------------------------------------------------
    // the SUBMISSIONS.
    // -------------------------------------------------------------------
    //
    // they are tracked per model: a borrower waits for the models whose
    // mask OVERLAPS its own mask.
    int vp_ep_scheduler::in_flight(const std::string& model_id) const {
        std::lock_guard<std::mutex> guard(m_mutex);
        auto it = m_slots.find(model_id);
        if (it == m_slots.end()) {
            return 0;
        }
        return it->second.in_flight;
    }

    void vp_ep_scheduler::note_submit_begin(const std::string& model_id) {
        std::lock_guard<std::mutex> guard(m_mutex);
        auto it = m_slots.find(model_id);
        if (it == m_slots.end()) {
            // the model is NOT in the plan: it has been released, and the
            // submission is the last one of a worker that is dying.  the
            // slot is not created.
            return;
        }
        it->second.in_flight++;
    }

    void vp_ep_scheduler::note_submit_end(const std::string& model_id) {
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            auto it = m_slots.find(model_id);
            if (it != m_slots.end() && it->second.in_flight > 0) {
                it->second.in_flight--;
            }
        }
        // a borrower that waits for the readiness of the cores must be
        // woken up.
        m_ready_cv.notify_all();
    }

    // -------------------------------------------------------------------
    // the READINESS of the cores.
    // -------------------------------------------------------------------
    //
    // it is the requirement N2: "the vlm waits for the inferences that run
    // on its cores to finish before it runs".
    //
    // the work that is already in the queue of the provider CANNOT be
    // cancelled: it will be executed. the wait is therefore done BEFORE the
    // submission, so that the borrower never queues its work next to a work
    // that is still running.
    int vp_ep_scheduler::in_flight_on(const std::string& mask) const {
        std::lock_guard<std::mutex> guard(m_mutex);
        const std::vector<int> wanted = parse_affinity(mask);
        int total = 0;
        for (const auto& item : m_slots) {
            if (item.second.in_flight <= 0) {
                continue;
            }
            const std::vector<int> other = parse_affinity(item.second.alloc.affinity);
            // the masks overlap when they have a core in common.
            for (const int id : wanted) {
                if (std::find(other.begin(), other.end(), id) != other.end()) {
                    total += item.second.in_flight;
                    break;
                }
            }
        }
        return total;
    }

    bool vp_ep_scheduler::wait_cores_ready(const std::string& mask, int timeout_ms) {
        std::unique_lock<std::mutex> lock(m_mutex);
        const std::vector<int> wanted = parse_affinity(mask);
        if (wanted.empty()) {
            return true;
        }
        // the predicate: no model whose mask overlaps the wanted one has a
        // submission in flight.
        auto ready = [this, &wanted]() {
            for (const auto& item : m_slots) {
                if (item.second.in_flight <= 0) {
                    continue;
                }
                const std::vector<int> other = parse_affinity(item.second.alloc.affinity);
                for (const int id : wanted) {
                    if (std::find(other.begin(), other.end(), id) != other.end()) {
                        return false;
                    }
                }
            }
            return true;
        };
        if (timeout_ms < 0) {
            m_ready_cv.wait(lock, ready);
            return true;
        }
        return m_ready_cv.wait_for(lock, std::chrono::milliseconds(timeout_ms), ready);
    }

    std::string vp_ep_scheduler::report() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        // the topology is resolved here: the report must show the real
        // topology of the board even when no model was allocated yet.
        resolve_topology();

        std::string result;
        result += "=== the npu scheduler ===\n";
        if (!m_topology.has_npu()) {
            result += "  the board has no npu: the models run on the cpu\n";
            return result;
        }
        result += vp_utils::string_format(
            "  the npu has %d core(s): %s\n",
            m_topology.core_count(), format_affinity(m_topology.core_ids).c_str());
        result += vp_utils::string_format(
            "  the tcm pool: %d block(s) used of %d\n",
            used_tcm_blocks_locked(), resolve_tcm_block_count());
        result += "  the models:\n";
        for (const auto& item : m_slots) {
            const auto& a = item.second.alloc;
            result += vp_utils::string_format(
                "    %-24s cameras=%-3d priority=%-3d rank=%-3d cores=%-20s "
                "threads=%d batch=%d%s%s\n",
                item.first.c_str(), item.second.camera_count,
                item.second.model_priority, a.core_rank,
                a.affinity.empty() ? "(cpu)" : a.affinity.c_str(),
                a.intra_op_threads, a.batch_size,
                a.shared ? " shared" : "",
                a.reserved_user ? " RESERVED" : "");
        }

        // ----------------------------------------------------------------
        // the LOAD of the cores (P2.9).
        // ----------------------------------------------------------------
        //
        // it is the metric that says whether the npu is used well, and it
        // is measured from the inside of the process: it is available in
        // the log of the product, and not only in a benchmark.
        {
            const auto load = vp_core_load_monitor::instance().snapshot();
            if (load.samples > 0) {
                result += vp_utils::string_format(
                    "  the load of the cores: the AI cores are at %.1f%% "
                    "(%.2f core(s) busy of %d), the host cores are at %.1f%%\n",
                    load.ai_total, load.ai_total / 100.0, load.ai_cores_total,
                    load.host_total);
            }
            else {
                result += "  the load of the cores: no sample yet\n";
            }
        }
        return result;
    }
}
