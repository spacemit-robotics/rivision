/*
* ############################################################################
* vp_rate_controller.h
*
* THE CLOSED LOOP CONTROL OF THE RATE OF A CAMERA.
*
* ############################################################################
* WHY IT EXISTS:
*
* the rate of a camera must follow the capacity of the vpu, and the capacity
* is NOT a constant that can be written in a table: it depends on the
* resolution, on the number of the streams, on the bitrate, and on what the
* rest of the pipeline holds.  the historical code chose the rate from the
* NUMBER of the streams only:
*
*     n <= 8  -> 30 fps     n >= 12 -> 15 fps     (a linear interpolation)
*
* that rule is WRONG in both directions: at 12 streams of 720p it throws
* away half of the pictures for nothing (the vpu is at 44% of its pixels),
* and at 12 streams of 1080p it keeps 15 fps while the demand is 360 fps of
* 1080p, which is still over the capacity.
*
* THE MEASUREMENT INSTEAD OF THE TABLE:
*
* the decoder of the board tells two things that bound the capacity:
*
*   backpressure : the input queue of the decoder was full and an access
*                  unit had to wait.  it is the signal that the vpu is
*                  SATURATED.
*   idle polls   : the decoder had no picture ready.  it is the signal that
*                  the vpu is IDLE, and that the rate could be higher.
*
* the controller drives the two signals to zero: it lowers the rate when the
* backpressure appears, and it raises the rate while the decoder is idle.
* it converges to the highest rate that the vpu sustains, which is the
* optimum by definition of the two signals.
*
* THE SHAPE OF THE CONTROL: AIMD (additive increase, multiplicative
* decrease).  it is the classic control of a shared resource:
*
*   - the INCREASE is additive (a small step), so the loop does not
*     overshoot the capacity,
*   - the DECREASE is multiplicative (a fraction), so the loop leaves the
*     saturated region quickly.
*
* it converges, and it is stable: the probe of the capacity is the small
* additive step, and the penalty of exceeding it is the multiplicative cut.
* ############################################################################
*/

#pragma once

#include <atomic>
#include <cstdint>
#include <memory>

namespace vp_utils {

// the configuration of the controller.
struct vp_rate_controller_config {
    // the rate is never below it: a stream that publishes nothing is worse
    // than a stream that publishes few pictures.
    double min_fps = 1.0;
    // the rate is never above it: it is the rate of the camera, and the
    // controller must not invent pictures.
    double max_fps = 30.0;
    // the rate of the first decision: it is the rate of the camera when the
    // controller starts, and the loop moves it from there.
    double initial_fps = 30.0;
    // the additive step of the increase, in pictures per second.
    double increase_step = 0.5;
    // the multiplicative factor of the decrease (0 < factor < 1).
    double decrease_factor = 0.85;
    // the period of the decisions, in milliseconds.
    int period_ms = 1000;
    // the share of the backpressure above which the vpu is saturated.
    //
    // it is a share and not a count: the count grows with the duration of
    // the run, and a threshold on it would change its meaning with the time.
    double saturation_share = 0.02;
    // the share of the idle polls above which the vpu is idle.
    double idle_share = 0.30;

    // ------------------------------------------------------------------
    // THE FAIRNESS BETWEEN THE STREAMS.
    // ------------------------------------------------------------------
    //
    // WHY IT IS NEEDED:
    //
    // every camera runs its OWN loop, but the resource they compete for (the
    // vpu, the npu, the encoders) is SHARED.  independent AIMD loops on a
    // shared resource do not converge to a fair allocation: a stream that
    // happens to be probed first takes the capacity, and the others fall to
    // the minimum and stay there (measured on the board: 1 fps on one camera
    // while another was at 30 fps, with the same input).
    //
    // the correction is a SHARE band around the mean rate of all the
    // streams of the process:
    //
    //   - a stream far ABOVE the mean does not probe upwards,
    //   - a stream far BELOW the mean probes upwards even without an idle
    //     signal, because it is starved and not saturated.
    //
    // it keeps the total close to the capacity (the mean follows the sum)
    // while removing the starvation of a single camera.
    //
    // the band is a factor: 1.0 disables the correction (the historical
    // behaviour of the loop).
    //
    // 1.6 was MEASURED to be too WIDE on the board (12 cameras, 2026-12-15):
    // a stream at 30 fps is not "dominant" until the mean reaches 18.75, so
    // two streams stayed at the ceiling while ten were pinned at 6-8 fps.
    // 1.25 makes the band act on a stream that takes a quarter more than
    // the mean, which is the scale of the imbalance that was observed.
    double fairness_band = 1.25;

    // the weight of the new sample in the mean that the streams share.
    // a smaller value is a smoother (and slower) mean.
    double fairness_mean_weight = 0.1;
};

// the decision of the controller for one period.
struct vp_rate_controller_decision {
    // the rate to publish at, in pictures per second.
    double fps = 0.0;
    // the reason of the decision, for the observability.
    enum class reason {
        hold = 0,   // the two signals are in the band: nothing to do
        lower = 1,  // the vpu is saturated: the rate goes down
        raise = 2   // the vpu is idle: the rate goes up
    };
    reason why = reason::hold;
};

// the controller of the rate of ONE camera.
//
// it is NOT thread safe: it is called by the thread that drains the decoder
// of the camera (the publish path), and it is the only one that touches it.
// the GROUP of the rate controllers that share a fairness reference.
//
// the mean of the rates is what a controller compares its own rate with
// (see fairness_band), and a group is the population that shares it: one
// group per pipeline.  the controllers of a group are the loops of the
// streams of that pipeline, and nothing else.
//
// WHY A GROUP AND NOT A PROCESS WIDE STATIC: a controller at the FLOOR
// reads itself as STARVED when the mean is far above it, and it probes
// upwards while the vpu is saturated.  with one static for the whole
// process, a population that is all at the floor pulls the mean to the
// floor and every controller climbs back: the cut is undone (measured:
// the rate went 1.0 -> 1.5 in RateController.TheRateIsClamped).
class vp_rate_controller_group {
public:
    explicit vp_rate_controller_group(double initial_fps = 30.0);

    // the mean rate of the streams of the group.
    double mean_fps() const;

    // set the mean: a new population of streams starts from it (and the
    // tests isolate themselves with it).
    void set_mean_fps(double fps);

    // fold a sample (the rate of one stream) into the mean.
    void fold(double sample, double weight);

    // ------------------------------------------------------------------
    // THE SHARED CONGESTION SIGNAL.
    // ------------------------------------------------------------------
    //
    // WHY IT IS SHARED:
    //
    // the loop of a stream reads the backpressure of ITS OWN decoder, but
    // the resource that saturates (the vpu) is SHARED.  a stream that takes
    // most of the capacity sees no backpressure of its own (it is served
    // first), and it never cuts; the streams that are left with the crumbs
    // read themselves as IDLE and they probe upwards.  the allocation then
    // stays unfair for ever: measured on the board (12 cameras, 2026-12-15),
    // 10 streams were pinned at 5.6-8.3 fps while 2 stayed at the 30 fps
    // ceiling with a single cut.
    //
    // the group therefore carries the SATURATION of the whole population:
    // every controller folds the share that it measured, and every
    // controller reads the mean.  a stream cuts when the POPULATION is
    // saturated, not only when its own decoder is.
    void fold_saturation(double share, double weight);
    double mean_saturation() const;

private:
    std::atomic<double> m_mean;
    std::atomic<double> m_saturation;
};

class vp_rate_controller {
public:
    vp_rate_controller() = default;
    explicit vp_rate_controller(const vp_rate_controller_config& config);
    // the controller joins an explicit group: it is the constructor of a
    // pipeline, and it is what keeps two pipelines (or two tests) apart.
    vp_rate_controller(const vp_rate_controller_config& config,
                       std::shared_ptr<vp_rate_controller_group> group);

    // the counters of the decoder since the last call: the access units that
    // were submitted, the ones that met the backpressure, and the polls that
    // found no picture.
    //
    // the controller folds them into a decision when the period is over, and
    // it returns the decision. the "decided" field of the result tells
    // whether the period was over: when it is false, the returned fps is the
    // current one and the counters were only accumulated.
    vp_rate_controller_decision update(uint64_t submitted,
                                       uint64_t backpressure,
                                       uint64_t idle_polls,
                                       uint64_t now_us);

    // the current rate, in pictures per second.
    double fps() const { return m_fps; }

    // the number of the decreases and of the increases: the observability of
    // the loop.
    uint64_t decreases() const { return m_decreases; }
    uint64_t increases() const { return m_increases; }

    // the mean rate of all the streams of the process: it is the reference
    // of the fairness band. it is shared, and it is read only for the
    // observability.
    //
    // it reads the DEFAULT group (see rate_controller_group), which is the
    // one of a controller that was built without an explicit group.
    static double shared_mean_fps();

    // the group of a controller that was built without an explicit one.
    static std::shared_ptr<vp_rate_controller_group>& default_group();

private:
    vp_rate_controller_config m_config;

    double m_fps = 30.0;

    // the group that carries the fairness reference (never null).
    std::shared_ptr<vp_rate_controller_group> m_group;

    // the origin of the period.
    bool m_started = false;
    uint64_t m_period_start_us = 0;

    // the counters of the current period.
    uint64_t m_submitted = 0;
    uint64_t m_backpressure = 0;
    uint64_t m_idle_polls = 0;

    // the last values that were read from the decoder: the counters of the
    // decoder are CUMULATIVE, and the difference is what belongs to the
    // period.
    uint64_t m_last_submitted = 0;
    uint64_t m_last_backpressure = 0;
    uint64_t m_last_idle_polls = 0;

    uint64_t m_decreases = 0;
    uint64_t m_increases = 0;
};

} // namespace vp_utils
