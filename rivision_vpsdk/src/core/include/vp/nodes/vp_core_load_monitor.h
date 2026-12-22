#pragma once

#include <atomic>
#include <map>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

/*
* ############################################################################
* vp_core_load_monitor.h
*
* the LOAD of the cores of the PROCESS, measured from the inside.
* ############################################################################
* WHY:
*
* the load of the ai cores (the cores 8 to 15 of a spacemit k3) is THE
* metric that tells whether the npu is used well. it was measured with an
* external script (scripts/core_load.sh), which reads the /proc of the
* process from the outside:
*
*     $ ./scripts/core_load.sh 10 mpp_hw_multi_stream_sample
*     === the load of the cores of the process (10 s window) ===
*     core  0:  82.3%
*     core  8:  95.8%   <- AI core
*     ...
*     AI cores 8-15 total:   766.8%  (7.67 cores busy)
*
* the script is fine for a BENCHMARK, but it is not usable in a product:
*
*   - it must be started from the outside, with the name of the executable,
*   - it reads the /proc of the process by its pid, and it needs the pid of
*     the process,
*   - it is a snapshot of one window: it does not accumulate, and it does
*     not tell WHICH part of the pipeline used the cores.
*
* the monitor below does the SAME measurement from INSIDE the process: the
* framework knows its own pid, and the metric is available at any moment,
* through a member.
*
* WHAT IT MEASURES:
*
* the load of a core is the sum of the utime and of the stime of the threads
* of the process that RAN on it, over the window. it is read from the
* /proc/<pid>/task/<tid>/stat of every thread of the process:
*
*     - the field 14 (utime) and the field 15 (stime) are the cpu time of
*       the thread, in clock ticks,
*     - the field 39 (processor) is the core the thread ran on.
*
* WHY IT IS THE RIGHT MEASUREMENT:
*
* the work of the npu provider (the vendor execution provider) is done by
* the threads OF THE PROCESS: they are the ones that pack the tensors and
* that drive the cores of the npu. the load of the ai cores is therefore
* visible in the /proc of the process, and it is the same number that the
* external script reports.
*
* IT IS A SAMPLE, NOT A METER:
*
* the reading of the /proc costs a few hundred microseconds (one open and
* one read per thread of the process), and it is done every second. the
* load of a core that changes fast is therefore an AVERAGE over the window,
* not an instantaneous value. it is the right measure for the question
* "is the npu used well?", and it is NOT the right measure for the question
* "what happened in this frame?".
*
* ############################################################################
*/
namespace vp_nodes {

    // the load of the cores of the process, over the last window.
    struct vp_core_load_snapshot {
        // the load of every core that the threads of the process used, in
        // percent (100% means that the core was busy the whole window).
        std::map<int, double> per_core;

        // the sum of the loads of the AI cores, in percent.
        double ai_total = 0.0;

        // the sum of the loads of the HOST cores, in percent.
        double host_total = 0.0;

        // the number of the AI cores that were used.
        int ai_cores_used = 0;

        // the number of the HOST cores that were used.
        int host_cores_used = 0;

        // the number of the cores of the npu of the board (0 when the board
        // has no npu).
        int ai_cores_total = 0;

        // the duration of the window, in seconds.
        double window_s = 0.0;

        // the number of the samples of the window.
        int samples = 0;

        // the ratio of the ai cores that were busy: it is the number that
        // tells whether the npu is used well.
        //
        // it is the ai_total divided by (100 * ai_cores_total): it is 0
        // when the npu is idle and 1 when all its cores are busy.
        double ai_utilisation() const {
            if (ai_cores_total <= 0) {
                return 0.0;
            }
            return ai_total / (100.0 * static_cast<double>(ai_cores_total));
        }
    };

    // the monitor of the load of the cores.
    //
    // it is a singleton: the load of the PROCESS is a global property, and
    // the nodes that report it must all see the same numbers.
    class vp_core_load_monitor {
    public:
        // the monitor of the process.
        static vp_core_load_monitor& instance();

        // ----------------------------------------------------------------
        // the configuration.
        // ----------------------------------------------------------------

        // the period of the sampling, in milliseconds.
        //
        // 1000ms is the default: the load of a core is a slow quantity, and
        // the reading of the /proc costs a little cpu.
        void set_interval_ms(int interval_ms);

        // the number of the samples that are kept: the window is
        // (interval * samples) long.
        //
        // the default is 10: the window is 10 seconds, which is long
        // enough to smooth the bursts of a pipeline and short enough to
        // follow a change of the load.
        void set_window_samples(int samples);

        // ----------------------------------------------------------------
        // the measurement.
        // ----------------------------------------------------------------

        // the load of the cores over the last window.
        vp_core_load_snapshot snapshot() const;

        // the load of the cores, as a text.
        std::string report() const;

        // ----------------------------------------------------------------
        // the CONTROL.
        // ----------------------------------------------------------------

        // start the sampling.
        //
        // it is started by the first use of the monitor: an application
        // that never asks for the load never pays the cost of the
        // sampling.
        void start();

        // stop the sampling.
        void stop();

        // ----------------------------------------------------------------
        // the AI CORES.
        // ----------------------------------------------------------------

        // the ids of the cores of the npu.
        //
        // they are the cores that are NOT the application ones: the
        // discovery is the one of the scheduler (it reads the affinity of
        // the process and the list of the cpus of the system).
        void set_ai_core_ids(const std::vector<int>& ids);

        std::vector<int> ai_core_ids() const;

    private:
        vp_core_load_monitor();
        ~vp_core_load_monitor();

        vp_core_load_monitor(const vp_core_load_monitor&) = delete;
        vp_core_load_monitor& operator=(const vp_core_load_monitor&) = delete;

        // the thread of the sampling.
        void sample_loop();

        // one sample: the cpu time and the core of every thread.
        //
        // it returns false when the /proc cannot be read.
        bool take_sample(std::map<int, std::pair<int, long long>>& out) const;

        // the state of one thread: its core and its cpu time.
        struct vp_thread_state {
            int core = 0;
            long long ticks = 0;
        };

        mutable std::mutex m_mutex;

        // the ids of the cores of the npu.
        std::vector<int> m_ai_core_ids;

        // the samples of the window: the load of every core, per sample.
        std::vector<std::map<int, double>> m_window;

        // the state of the threads at the beginning of the window.
        std::map<int, vp_thread_state> m_previous;

        // the moment of the first sample: the duration of the window.
        long long m_window_start_us = 0;

        // the interval of the sampling.
        std::atomic<int> m_interval_ms {1000};

        // the number of the samples of the window.
        std::atomic<int> m_window_samples {10};

        std::atomic<bool> m_stop {false};
        std::atomic<bool> m_started {false};

        std::thread m_thread;
    };
}
