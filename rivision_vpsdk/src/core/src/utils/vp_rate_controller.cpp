/*
* ############################################################################
* vp_rate_controller.cpp
*
* THE CLOSED LOOP CONTROL OF THE RATE OF A CAMERA (the AIMD loop).
*
* ############################################################################
*/

#include "vp/utils/vp_rate_controller.h"

#include <algorithm>
#include <atomic>
#include <cmath>

namespace vp_utils {

    // ------------------------------------------------------------------
    // THE MEAN RATE OF THE STREAMS (the fairness reference).
    // ------------------------------------------------------------------
    //
    // the loops of the cameras are independent objects, and they live in the
    // threads of their decoders.
    //
    // WHY IT IS NOT A PROCESS WIDE STATIC (and it was): the mean is the
    // reference of the fairness band, so a controller that is at the FLOOR
    // reads itself as STARVED when the mean is far above it ("m_fps *
    // fairness_band < mean"), and it then probes UPWARDS while the vpu is
    // saturated.  with one static for the whole process, a population of
    // controllers that are all at the floor pulls the mean down to the
    // floor, and EVERY one of them then climbs back: the loop oscillates
    // and the cut of the saturation is undone.  measured in
    // RateController.TheRateIsClamped: the rate went 1.0 -> 1.5.
    //
    // the mean is now carried by a GROUP (see rate_controller_group): the
    // controllers of a pipeline share one, and the controllers of another
    // pipeline (or of another test) share nothing.
    //
    // the mean is an exponentially weighted one: every decision folds the
    // rate of its stream into it.  it is not a global lock and it does not
    // synchronise the loops: it is only the REFERENCE of the band.
    namespace {
        // the fold of a sample into the mean.  a compare exchange loop: the
        // atomic<double> has no fetch_add on every platform.
        void fold_into_mean(std::atomic<double>& mean, double sample, double weight) {
            double current = mean.load(std::memory_order_relaxed);
            for (;;) {
                const double next = current + weight * (sample - current);
                if (mean.compare_exchange_weak(current, next,
                                                std::memory_order_relaxed)) {
                    return;
                }
            }
        }
    }

    vp_rate_controller_group::vp_rate_controller_group(double initial_fps):
        m_mean(initial_fps),
        m_saturation(0.0) {
    }

    double vp_rate_controller_group::mean_fps() const {
        return m_mean.load(std::memory_order_relaxed);
    }

    void vp_rate_controller_group::set_mean_fps(double fps) {
        m_mean.store(fps, std::memory_order_relaxed);
    }

    void vp_rate_controller_group::fold(double sample, double weight) {
        fold_into_mean(m_mean, sample, weight);
    }

    void vp_rate_controller_group::fold_saturation(double share, double weight) {
        fold_into_mean(m_saturation, share, weight);
    }

    double vp_rate_controller_group::mean_saturation() const {
        return m_saturation.load(std::memory_order_relaxed);
    }

    std::shared_ptr<vp_rate_controller_group>& vp_rate_controller::default_group() {
        static std::shared_ptr<vp_rate_controller_group> group =
            std::make_shared<vp_rate_controller_group>(30.0);
        return group;
    }

    double vp_rate_controller::shared_mean_fps() {
        return default_group()->mean_fps();
    }

    vp_rate_controller::vp_rate_controller(const vp_rate_controller_config& config):
        m_config(config),
        m_fps(config.initial_fps),
        m_group(default_group()) {
        m_fps = std::clamp(m_fps, m_config.min_fps, m_config.max_fps);
    }

    vp_rate_controller::vp_rate_controller(const vp_rate_controller_config& config,
                                           std::shared_ptr<vp_rate_controller_group> group):
        m_config(config),
        m_fps(config.initial_fps),
        m_group(group != nullptr ? std::move(group) : default_group()) {
        m_fps = std::clamp(m_fps, m_config.min_fps, m_config.max_fps);
    }

    vp_rate_controller_decision vp_rate_controller::update(uint64_t submitted,
                                                           uint64_t backpressure,
                                                           uint64_t idle_polls,
                                                           uint64_t now_us) {
        vp_rate_controller_decision decision;
        decision.fps = m_fps;

        // the counters of the decoder are CUMULATIVE: the difference from the
        // last read is what happened since then.  a counter that went
        // backwards means that the decoder was rebuilt, and its counters with
        // it: the baseline is then reset, and the difference is taken as zero
        // rather than as a huge number.
        const uint64_t delta_submitted =
            submitted >= m_last_submitted ? submitted - m_last_submitted : 0;
        const uint64_t delta_backpressure =
            backpressure >= m_last_backpressure ? backpressure - m_last_backpressure : 0;
        const uint64_t delta_idle =
            idle_polls >= m_last_idle_polls ? idle_polls - m_last_idle_polls : 0;
        m_last_submitted = submitted;
        m_last_backpressure = backpressure;
        m_last_idle_polls = idle_polls;

        m_submitted += delta_submitted;
        m_backpressure += delta_backpressure;
        m_idle_polls += delta_idle;

        if (!m_started) {
            // the FIRST call only opens the period: the counters that the
            // decoder had already accumulated belong to the past, and they
            // must not drive the first decision (it would cut the rate on a
            // history that the loop was not controlling).
            m_started = true;
            m_period_start_us = now_us;
            m_submitted = 0;
            m_backpressure = 0;
            m_idle_polls = 0;
            return decision;
        }

        const uint64_t period_us = static_cast<uint64_t>(m_config.period_ms) * 1000ULL;
        if (now_us - m_period_start_us < period_us) {
            return decision;
        }

        // the period is over: the shares are computed and the rate moves.
        //
        // the denominator is the number of the events that could have
        // saturated the decoder OR left it idle.  when nothing happened at
        // all (a stalled stream), the denominator is zero and the loop holds
        // its rate: it must not read "no backpressure" as "raise the rate".
        const uint64_t events = m_submitted + m_idle_polls;
        if (events > 0) {
            const double saturation =
                static_cast<double>(m_backpressure) / static_cast<double>(events);
            const double idle =
                static_cast<double>(m_idle_polls) / static_cast<double>(events);

            // ------------------------------------------------------------
            // THE FAIRNESS BAND.
            // ------------------------------------------------------------
            //
            // the mean of the streams is the reference of the share that
            // this stream should get.  a stream far above it is not allowed
            // to probe upwards (it would take the capacity of the others),
            // and a stream far below it probes upwards even without an idle
            // signal (it is STARVED, not saturated).
            const double mean = m_group->mean_fps();
            const bool starved =
                m_config.fairness_band > 1.0 && mean > 0.0 &&
                m_fps * m_config.fairness_band < mean;
            const bool dominant =
                m_config.fairness_band > 1.0 && mean > 0.0 &&
                m_fps > mean * m_config.fairness_band;

            // ------------------------------------------------------------
            // THE SHARED SATURATION WAS TRIED AND REVERTED.
            // ------------------------------------------------------------
            //
            // the attempt to share the saturation between the streams of a
            // group was MEASURED on the board (2026-12-15, 12 cameras):
            //
            //   the mean of the shares of a saturated population stays high
            //   for ever (every stream folds its own share into it), so every
            //   stream reads itself as "dominant" and cuts: all 12 fell to
            //   the floor (1 fps), with hysteresis and without it.  sharing a
            //   CONGESTION signal is not the same as sharing a RATE: the
            //   first one has no fixed point that a population can escape.
            //
            // the fairness stays on the band of the RATE (above), which does
            // have one: the mean of the rates follows the allocation, and the
            // allocation follows the band.

            if (saturation > m_config.saturation_share && !starved) {
                // THE VPU IS SATURATED: a multiplicative cut.
                const double next = std::max(m_config.min_fps, m_fps * m_config.decrease_factor);
                // the counter follows the RATE, not the intent: at the
                // minimum the cut changes nothing, and counting it would
                // make a converged loop look like an oscillating one.
                if (next < m_fps) {
                    m_fps = next;
                    m_decreases++;
                    decision.why = vp_rate_controller_decision::reason::lower;
                }
            }
            else if ((idle > m_config.idle_share && !dominant) || starved) {
                // THE VPU IS IDLE, or this stream is starved: an additive
                // probe towards the capacity.
                const double next = std::min(m_config.max_fps, m_fps + m_config.increase_step);
                // at the maximum the probe changes nothing: the camera
                // cannot supply more pictures than it produces.
                if (next > m_fps) {
                    m_fps = next;
                    m_increases++;
                    decision.why = vp_rate_controller_decision::reason::raise;
                }
            }
            else {
                // THE BAND: the rate is the one the vpu sustains.
                decision.why = vp_rate_controller_decision::reason::hold;
            }

            // the ACHIEVED rate of this stream is folded into the mean that
            // the other streams read: the loop is not synchronised by it,
            // the reference just follows the population.
            //
            // IT IS THE ACHIEVED RATE AND NOT THE TARGET (m_fps), and the
            // difference is the whole fairness problem that was measured on
            // the board (12 cameras, 2026-12-15):
            //
            //   camera 2 sat at its 30 fps target while it decoded 13 fps --
            //   the WORST stream of the twelve -- and it folded 30 into the
            //   mean every second.  the mean was therefore far above the
            //   real allocation, and the ten streams at 8 fps read
            //   themselves as NOT starved (8 * band > mean): they never got
            //   the upward probe that the band is supposed to give them.
            //
            // the target is an INTENT, and a stream may fail to reach it for
            // ever (a slow camera, a saturated port, a stalled decoder).  the
            // mean must describe what the population REALLY gets, or the
            // band corrects an allocation that does not exist.
            const double period_s =
                static_cast<double>(std::max(1, m_config.period_ms)) / 1000.0;
            const double achieved =
                events > 0 ? static_cast<double>(m_submitted) / period_s : m_fps;
            m_group->fold(achieved, m_config.fairness_mean_weight);
        }

        decision.fps = m_fps;

        // the next period starts here, with empty counters.
        m_period_start_us = now_us;
        m_submitted = 0;
        m_backpressure = 0;
        m_idle_polls = 0;
        return decision;
    }

} // namespace vp_utils
