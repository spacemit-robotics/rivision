/*
 * vpsdk_profiles.cpp
 *
 * the PROFILES of a workload: the intent of the operator, translated into
 * the knobs of the scheduler.
 *
 * THE NUMBERS ARE MEASURED, NOT GUESSED.  they come from the sweep on the
 * spacemit k3 with the 0.5B fastvlm over twelve rtsp cameras:
 *
 *   - the episodic model serves about TWENTY runs per minute (98% of the
 *     time is spent in the vlm at that rate: the capacity is the limit,
 *     and no configuration raises it);
 *   - one run takes about 3.2 s with 16 tokens and 6 threads, and about
 *     3.7 s with 32 tokens and 4 threads;
 *   - the text threads help a lot (the decode is pure cpu while the vision
 *     encoder is on the npu): 2 -> 6 threads took the latency from 3.7 s
 *     to 3.2 s and the detection from 29 to 40 fps;
 *   - more tokens cost proportionally.
 *
 * A PROFILE IS A STARTING POINT: it writes the fields, and an application
 * that sets a field afterwards wins.
 */

#include "vpsdk/vpsdk_config.h"

#include <algorithm>

namespace vpsdk {

namespace {

// the runs per minute that the board sustains, measured.
constexpr int k_runs_per_minute = 20;

// the milliseconds of one run, measured (a short answer, six threads).
constexpr int k_run_ms = 3200;

// the debounce that keeps the duty cycle sane for a number of cameras:
// with c cameras and a debounce of d, the runs per minute are about
// c * 60000 / d, and they must stay under the capacity.
int debounce_for(int camera_count, int share_of_capacity) {
    const int cameras = std::max(1, camera_count);
    const int runs = std::max(1, k_runs_per_minute * share_of_capacity / 100);
    return std::max(1000, cameras * 60000 / runs);
}

}  // namespace

void apply_profile(OnDemandTriggerConfig& trigger,
                   WorkloadProfile profile,
                   int camera_count) {
    switch (profile) {
    case WorkloadProfile::Patrol:
        // the coverage first: every camera waits a full turn, and the
        // total is the capacity.
        trigger.debounce_ms = debounce_for(camera_count, 100);
        trigger.global_debounce_ms = k_run_ms;
        trigger.max_runs_per_window = std::max(1, k_runs_per_minute / 4);
        trigger.priority = 0;
        break;

    case WorkloadProfile::Alert:
        // the reaction first: a short window, and a priority that puts
        // this trigger before the surveys.
        trigger.debounce_ms = std::max(1000, debounce_for(camera_count, 40));
        trigger.global_debounce_ms = k_run_ms;
        trigger.max_runs_per_window = 0;
        trigger.priority = 10;
        break;

    case WorkloadProfile::Balanced:
    default:
        trigger.debounce_ms = debounce_for(camera_count, 70);
        trigger.global_debounce_ms = k_run_ms;
        trigger.max_runs_per_window = std::max(1, k_runs_per_minute / 8);
        trigger.priority = 0;
        break;
    }
}

void apply_profile(ModelConfig& model,
                   WorkloadProfile profile,
                   int camera_count) {
    // the tokens: the answer is a SHORT description, and the capacity
    // grows when it shrinks.  the budget is spread over the cameras, with
    // a floor that keeps the answer readable and a ceiling that keeps it
    // useful.
    const int cameras = std::max(1, camera_count);
    const int tokens = std::clamp(240 / cameras, 16, 48);

    // the threads: the decode is cpu bound, and six was the best of the
    // sweep (the vision encoder is on the npu meanwhile).
    const int threads = 6;

    switch (profile) {
    case WorkloadProfile::Patrol:
        // the coverage: the shortest answer, the most threads.
        if (model.text_max_tokens == 0) {
            model.text_max_tokens = std::max(16, tokens);
        }
        if (model.text_threads == 4) {
            model.text_threads = threads;
        }
        break;

    case WorkloadProfile::Alert:
        // the content: a longer answer is worth a slower run.
        if (model.text_max_tokens == 0) {
            model.text_max_tokens = std::max(24, tokens);
        }
        if (model.text_threads == 4) {
            model.text_threads = threads;
        }
        break;

    case WorkloadProfile::Balanced:
    default:
        if (model.text_max_tokens == 0) {
            model.text_max_tokens = tokens;
        }
        if (model.text_threads == 4) {
            model.text_threads = threads;
        }
        break;
    }
}

}  // namespace vpsdk
