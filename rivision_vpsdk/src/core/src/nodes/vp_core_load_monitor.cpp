#include "vp/nodes/vp_core_load_monitor.h"

#include <cctype>
#include <chrono>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <dirent.h>
#include <fstream>
#include <sstream>

#include <unistd.h>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

namespace vp_nodes {

    namespace {
        // the clock ticks of the kernel: the cpu times of the /proc are
        // expressed in them.
        long vp_clock_ticks() {
            static const long hz = sysconf(_SC_CLK_TCK);
            return (hz > 0) ? hz : 100;
        }

        // ----------------------------------------------------------------
        // the reading of the state of the threads of the process.
        // ----------------------------------------------------------------
        //
        // the file /proc/<pid>/task/<tid>/stat holds the state of ONE
        // thread. the name of the thread (the comm field) is between the
        // two parentheses, and it MAY contain spaces and parentheses: the
        // fields are therefore counted from the LAST parenthesis of the
        // line, not from the first.
        //
        // the fields that are used:
        //
        //   - the utime (14) and the stime (15): the cpu time of the
        //     thread, in clock ticks,
        //   - the processor (39): the core the thread ran on.
        //
        // after the closing parenthesis, the fields are numbered from 1:
        // the state is the field 3, so the utime is the field 12 of the
        // split (the index 11), and the processor is the field 37 (the
        // index 36).
        bool vp_read_thread_stat(const std::string& path, int& core, long long& ticks) {
            std::ifstream stream(path);
            if (!stream.good()) {
                return false;
            }
            std::string content;
            std::getline(stream, content);
            const size_t close = content.rfind(')');
            if (close == std::string::npos) {
                return false;
            }
            // the fields after the closing parenthesis.
            std::istringstream fields(content.substr(close + 1));
            std::string token;
            long long utime = 0;
            long long stime = 0;
            long long processor = 0;

        // the state (field 3) and the eleven fields that follow it are
        // skipped: the utime is the twelfth one.
        //
        // THE INDEXES ARE CAREFUL: the split starts AT THE STATE (the
        // field 3), so the index i of the split is the field (i + 3) of
        // the line. the utime is the field 14, so it is the index 11, and
        // the stime (the field 15) is the index 12.
        //
        // (the previous version read the index 10 and the index 11: it
        // was reading the fields 13 and 14, that are the faults, not the
        // cpu times.  the load of a thread was therefore always ~0.)
        for (int i = 0; i < 13; i++) {
            if (!(fields >> token)) {
                return false;
            }
            if (i == 11) {
                utime = atoll(token.c_str());
            }
            else if (i == 12) {
                stime = atoll(token.c_str());
            }
        }
        // the processor is the field 39 of the line: the fields 16 to 38
        // are skipped (23 of them), and the field 39 is then read.
        for (int i = 0; i < 24; i++) {
            if (!(fields >> token)) {
                return false;
            }
            if (i == 23) {
                processor = atoll(token.c_str());
            }
        }

            core = static_cast<int>(processor);
            ticks = utime + stime;
            return true;
        }
    }

    vp_core_load_monitor::vp_core_load_monitor() = default;

    vp_core_load_monitor::~vp_core_load_monitor() {
        stop();
    }

    vp_core_load_monitor& vp_core_load_monitor::instance() {
        // it is NEVER destroyed on purpose: it owns a thread, and the order
        // of the destruction of the static objects is not defined.
        static vp_core_load_monitor* monitor = new vp_core_load_monitor();
        return *monitor;
    }

    void vp_core_load_monitor::set_interval_ms(int interval_ms) {
        if (interval_ms > 0) {
            m_interval_ms.store(interval_ms);
        }
    }

    void vp_core_load_monitor::set_window_samples(int samples) {
        if (samples > 0) {
            m_window_samples.store(samples);
        }
    }

    void vp_core_load_monitor::set_ai_core_ids(const std::vector<int>& ids) {
        std::lock_guard<std::mutex> guard(m_mutex);
        m_ai_core_ids = ids;
    }

    std::vector<int> vp_core_load_monitor::ai_core_ids() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return m_ai_core_ids;
    }

    bool vp_core_load_monitor::take_sample(
            std::map<int, std::pair<int, long long>>& out) const {
        // the tasks of the process: every thread has its own directory.
        //
        // IT MUST BE READ WITH THE DIRECTORY API AND NOT WITH A STREAM:
        // a std::ifstream on a DIRECTORY opens WITHOUT AN ERROR (the
        // good() is true) but it reads ZERO LINES, so the monitor
        // believed that the process had no thread at all, and the load
        // of the cores was ALWAYS 0.  (the defect was found by the S6
        // group of the matrix, that needs a REAL load to measure.)
        char root[64];
        snprintf(root, sizeof(root), "/proc/%d/task", static_cast<int>(getpid()));
        DIR* dir = opendir(root);
        if (dir == nullptr) {
            return false;
        }

        bool any = false;
        struct dirent* entry = nullptr;
        while ((entry = readdir(dir)) != nullptr) {
            const char* name = entry->d_name;
            // the entries "." and ".." are not threads.
            if (name[0] == '.') {
                continue;
            }
            // the name of a task is its tid, in decimal.
            if (!std::isdigit(static_cast<unsigned char>(name[0]))) {
                continue;
            }
            // the size of the buffer is the size of the LONGEST path that
            // can be built here: "/proc/" (6) + the pid (at most 11) +
            // "/task/" (6) + the name of the task (at most NAME_MAX-1 =
            // 255) + "/stat" (5) + the null terminator (1).
            char path[320];
            snprintf(path, sizeof(path), "/proc/%d/task/%s/stat",
                     static_cast<int>(getpid()), name);
            int core = 0;
            long long ticks = 0;
            if (!vp_read_thread_stat(path, core, ticks)) {
                // the thread died between the listing and the reading: it
                // is not an error.
                continue;
            }
            out[atoi(name)] = std::make_pair(core, ticks);
            any = true;
        }
        closedir(dir);
        return any;
    }

    void vp_core_load_monitor::sample_loop() {
        const long hz = vp_clock_ticks();
        auto previous = std::map<int, std::pair<int, long long>>();

        while (!m_stop.load()) {
            const auto begin = std::chrono::steady_clock::now();

            std::map<int, std::pair<int, long long>> current;
            if (take_sample(current) && !previous.empty()) {
                // the duration of the window, in seconds.
                const auto now_us = std::chrono::duration_cast<std::chrono::microseconds>(
                    begin.time_since_epoch()).count();
                long long window_start_us = 0;
                {
                    std::lock_guard<std::mutex> guard(m_mutex);
                    window_start_us = m_window_start_us;
                }
                if (window_start_us == 0) {
                    // THE FIRST WINDOW: the start is NOW, and the window
                    // has no duration yet.  the sample is therefore NOT
                    // computed, and the loop waits for the next one.
                    //
                    // (the previous version did NOT store this start: the
                    // variable stayed at 0, and the duration was therefore
                    // ALWAYS 0, so the block below was NEVER entered, and
                    // the monitor NEVER recorded a single sample.  the load
                    // of the cores was ALWAYS 0, and no report could ever
                    // say otherwise.)
                    std::lock_guard<std::mutex> guard(m_mutex);
                    m_window_start_us = now_us;
                }
                else {
                    const double window_s = static_cast<double>(now_us - window_start_us) / 1e6;
                    if (window_s > 0.001) {
                        // the load of every core: the sum of the ticks of
                        // the threads that ran on it, over the window.
                        std::map<int, double> load;
                        for (const auto& entry : current) {
                            const int tid = entry.first;
                            const auto it = previous.find(tid);
                            if (it == previous.end()) {
                                // a thread that was created during the window: it
                                // is counted from the moment it was seen, and it
                                // would report a wrong load. it is skipped.
                                continue;
                            }
                            const long long delta = entry.second.second - it->second.second;
                            if (delta <= 0) {
                                continue;
                            }
                            const int core = entry.second.first;
                            const double percent = (100.0 * static_cast<double>(delta) /
                                                    (static_cast<double>(hz) * window_s));
                            load[core] += percent;
                        }

                        std::lock_guard<std::mutex> guard(m_mutex);
                        m_window.push_back(load);
                        const int wanted = m_window_samples.load();
                        while (static_cast<int>(m_window.size()) > wanted) {
                            m_window.erase(m_window.begin());
                        }
                        m_window_start_us = now_us;
                    }
                }
            }
            previous = current;

            // the sleep: it is done in small slices, so that the stop is
            // honoured quickly.
            const int slice_ms = 50;
            const int total_ms = m_interval_ms.load();
            int slept = 0;
            while (slept < total_ms && !m_stop.load()) {
                std::this_thread::sleep_for(std::chrono::milliseconds(slice_ms));
                slept += slice_ms;
            }
        }
    }

    void vp_core_load_monitor::start() {
        bool expected = false;
        if (!m_started.compare_exchange_strong(expected, true)) {
            return;
        }
        m_stop.store(false);
        m_thread = std::thread([this]() { sample_loop(); });
    }

    void vp_core_load_monitor::stop() {
        if (!m_started.load()) {
            return;
        }
        m_stop.store(true);
        if (m_thread.joinable()) {
            m_thread.join();
        }
        m_started.store(false);
    }

    vp_core_load_snapshot vp_core_load_monitor::snapshot() const {
        std::lock_guard<std::mutex> guard(m_mutex);

        vp_core_load_snapshot result;
        result.window_s = 0.0;
        result.samples = static_cast<int>(m_window.size());
        result.ai_cores_total = static_cast<int>(m_ai_core_ids.size());

        if (m_window.empty()) {
            return result;
        }

        // THE DURATION OF THE WINDOW: it is the time that separates the
        // first sample of the window from the last one.
        //
        // (the previous version left it at 0.0 forever: the field was
        // published in the header of the snapshot, and it was ALWAYS zero,
        // so a caller could not tell an empty window from a real one.)
        {
            const long long now_us = std::chrono::duration_cast<std::chrono::microseconds>(
                std::chrono::steady_clock::now().time_since_epoch()).count();
            const long long start_us = m_window_start_us;
            if (start_us > 0 && now_us > start_us) {
                result.window_s = static_cast<double>(now_us - start_us) / 1e6;
            }
        }

        // the load of every core: the AVERAGE over the samples of the
        // window.
        std::map<int, double> sums;
        for (const auto& sample : m_window) {
            for (const auto& entry : sample) {
                sums[entry.first] += entry.second;
            }
        }
        const double count = static_cast<double>(m_window.size());
        for (const auto& entry : sums) {
            result.per_core[entry.first] = entry.second / count;
        }

        // the ai cores and the host ones.
        for (const auto& entry : result.per_core) {
            const bool is_ai = std::find(m_ai_core_ids.begin(), m_ai_core_ids.end(),
                                         entry.first) != m_ai_core_ids.end();
            if (is_ai) {
                result.ai_total += entry.second;
                result.ai_cores_used++;
            }
            else {
                result.host_total += entry.second;
                result.host_cores_used++;
            }
        }
        return result;
    }

    std::string vp_core_load_monitor::report() const {
        const auto snapshot = this->snapshot();
        std::ostringstream s;
        s << "=== the load of the cores of the process ===\n";
        if (snapshot.samples == 0) {
            s << "  no sample yet (the monitor has not started)\n";
            return s.str();
        }
        // THE LIST OF THE AI CORES IS TAKEN ONCE: the previous version
        // called ai_core_ids() twice, and the iterators of the two calls
        // belonged to two DIFFERENT vectors (the function returns a copy).
        // the comparison of the iterators of two containers is undefined,
        // and the report marked the host cores as the ai ones.
        const auto ai_ids = ai_core_ids();
        s << "  the window: " << snapshot.samples << " sample(s)\n";
        for (const auto& entry : snapshot.per_core) {
            const bool is_ai = std::find(ai_ids.begin(), ai_ids.end(),
                                         entry.first) != ai_ids.end();
            s << "  core " << entry.first << ": " << entry.second << "%"
              << (is_ai ? "   <- AI core" : "") << "\n";
        }
        s << "  the AI cores: " << snapshot.ai_total << "% ("
          << (snapshot.ai_total / 100.0) << " core(s) busy of "
          << snapshot.ai_cores_total << ")\n";
        s << "  the host cores: " << snapshot.host_total << "% ("
          << (snapshot.host_total / 100.0) << " core(s) busy of "
          << snapshot.host_cores_used << ")\n";
        if (snapshot.ai_cores_total > 0) {
            s << "  the utilisation of the npu: "
              << (snapshot.ai_utilisation() * 100.0) << "%\n";
        }
        return s.str();
    }
}
