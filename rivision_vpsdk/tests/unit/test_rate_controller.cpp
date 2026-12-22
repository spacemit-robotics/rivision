// ---------------------------------------------------------------------------
// test_rate_controller.cpp -- the unit tests of the closed loop control of
// the rate of a camera.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// the controller is a FEEDBACK loop: a sign error, a wrong denominator or a
// missing clamp does not crash, it makes the loop DIVERGE (the rate climbs to
// the maximum while the vpu is saturated) or COLLAPSE (the rate falls to the
// minimum while the vpu is idle). both are silent in a run of a few seconds
// and fatal in a deployment.
//
// the tests below pin the three decisions, the clamps, the reset of a rebuilt
// decoder, and the convergence of the loop on a model of the vpu.
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include "vp/utils/vp_rate_controller.h"

using vp_utils::vp_rate_controller;
using vp_utils::vp_rate_controller_config;
using vp_utils::vp_rate_controller_decision;

namespace {

    constexpr uint64_t kSecond = 1000000ULL;

    vp_rate_controller_config make_config() {
        vp_rate_controller_config config;
        config.min_fps = 1.0;
        config.max_fps = 30.0;
        config.initial_fps = 30.0;
        config.increase_step = 0.5;
        config.decrease_factor = 0.85;
        config.period_ms = 1000;
        config.saturation_share = 0.02;
        config.idle_share = 0.30;
        return config;
    }

} // namespace

// ---------------------------------------------------------------------------
// the first call only starts the period: it must not decide anything.
// ---------------------------------------------------------------------------
TEST(RateController, TheFirstCallOnlyStartsThePeriod) {
    vp_rate_controller controller(make_config(), std::make_shared<vp_utils::vp_rate_controller_group>(30.0));
    const auto decision = controller.update(10, 0, 0, 5 * kSecond);
    EXPECT_EQ(decision.why, vp_rate_controller_decision::reason::hold);
    EXPECT_DOUBLE_EQ(decision.fps, 30.0);
}

// ---------------------------------------------------------------------------
// the backpressure lowers the rate MULTIPLICATIVELY.
// ---------------------------------------------------------------------------
TEST(RateController, TheBackpressureLowersTheRateMultiplicatively) {
    vp_rate_controller controller(make_config(), std::make_shared<vp_utils::vp_rate_controller_group>(30.0));
    controller.update(0, 0, 0, 0);
    // 100 access units, 50 of them met the backpressure: the vpu is saturated.
    const auto decision = controller.update(100, 50, 0, kSecond);
    EXPECT_EQ(decision.why, vp_rate_controller_decision::reason::lower);
    EXPECT_NEAR(decision.fps, 30.0 * 0.85, 1e-9);
    EXPECT_EQ(controller.decreases(), 1u);
}

// ---------------------------------------------------------------------------
// the idle decoder raises the rate ADDITIVELY.
// ---------------------------------------------------------------------------
TEST(RateController, TheIdleDecoderRaisesTheRateAdditively) {
    vp_rate_controller_config config = make_config();
    config.initial_fps = 10.0;
    vp_rate_controller controller(config, std::make_shared<vp_utils::vp_rate_controller_group>(10.0));
    controller.update(0, 0, 0, 0);
    // 80 polls found no picture out of 100 events: the vpu is idle.
    const auto decision = controller.update(20, 0, 80, kSecond);
    EXPECT_EQ(decision.why, vp_rate_controller_decision::reason::raise);
    EXPECT_NEAR(decision.fps, 10.5, 1e-9);
    EXPECT_EQ(controller.increases(), 1u);
}

// ---------------------------------------------------------------------------
// the band: a little of backpressure and a little of idle hold the rate.
// ---------------------------------------------------------------------------
TEST(RateController, TheBandHoldsTheRate) {
    vp_rate_controller controller(make_config(), std::make_shared<vp_utils::vp_rate_controller_group>(30.0));
    controller.update(0, 0, 0, 0);
    // 1000 access units, 5 backpressure (0.5%), 100 idle (10% of the events).
    const auto decision = controller.update(1000, 5, 100, kSecond);
    EXPECT_EQ(decision.why, vp_rate_controller_decision::reason::hold);
    EXPECT_DOUBLE_EQ(decision.fps, 30.0);
}

// ---------------------------------------------------------------------------
// the clamps: the rate never leaves [min, max].
// ---------------------------------------------------------------------------
TEST(RateController, TheRateIsClamped) {
    vp_rate_controller_config config = make_config();
    config.initial_fps = 1.0;
    vp_rate_controller low(config, std::make_shared<vp_utils::vp_rate_controller_group>(1.0));
    low.update(0, 0, 0, 0);
    // a saturated vpu at the minimum: the rate stays at the minimum.
    EXPECT_DOUBLE_EQ(low.update(100, 100, 0, kSecond).fps, 1.0);
    vp_rate_controller high(make_config(), std::make_shared<vp_utils::vp_rate_controller_group>(30.0));
    high.update(0, 0, 0, 0);
    // an idle vpu at the maximum: the rate stays at the maximum.
    EXPECT_DOUBLE_EQ(high.update(0, 0, 100, kSecond).fps, 30.0);
}

// ---------------------------------------------------------------------------
// a rebuilt decoder resets its counters: the difference must not be read as
// a huge negative number.
// ---------------------------------------------------------------------------
TEST(RateController, TheResetOfTheCountersIsNotAHugeDelta) {
    vp_rate_controller controller(make_config(), std::make_shared<vp_utils::vp_rate_controller_group>(30.0));
    controller.update(1000, 500, 100, 0);
    // the counters of the decoder went BACKWARDS (it was rebuilt).
    //
    // a rebuilt decoder must not be read as "no backpressure": the loop would
    // then raise the rate exactly when the pipeline is struggling.  the
    // backwards counters are a RESET, and a reset is not a measurement: the
    // period is held, and the loop resumes from the next one.
    const auto decision = controller.update(10, 0, 0, kSecond);
    EXPECT_EQ(decision.why, vp_rate_controller_decision::reason::hold);
    EXPECT_DOUBLE_EQ(decision.fps, 30.0);
}

// ---------------------------------------------------------------------------
// the pressure from the downstream: the drops of the queues of the node are
// summed with the backpressure of the decoder, and they lower the rate too.
// ---------------------------------------------------------------------------
TEST(RateController, TheDownstreamDropsLowerTheRate) {
    vp_rate_controller controller(make_config(), std::make_shared<vp_utils::vp_rate_controller_group>(30.0));
    controller.update(0, 0, 0, 0);
    // 100 access units submitted, 40 pictures dropped by the queues of the
    // node (the detector is slower than the publication): the rate is too
    // high for the pipeline, exactly as with a saturated decoder.
    const auto decision = controller.update(100, 40, 0, kSecond);
    EXPECT_EQ(decision.why, vp_rate_controller_decision::reason::lower);
    EXPECT_NEAR(decision.fps, 30.0 * 0.85, 1e-9);
}

// ---------------------------------------------------------------------------
// the loop does not count a cut that changes nothing: at the minimum, a
// saturated vpu leaves the rate and the counters alone.
// ---------------------------------------------------------------------------
TEST(RateController, TheClampedCutIsNotCounted) {
    vp_rate_controller_config config = make_config();
    config.initial_fps = 1.0;
    vp_rate_controller controller(config, std::make_shared<vp_utils::vp_rate_controller_group>(1.0));
    controller.update(0, 0, 0, 0);
    const auto decision = controller.update(100, 100, 0, kSecond);
    EXPECT_DOUBLE_EQ(decision.fps, 1.0);
    // it is at the floor: the decision is not a "lower", nothing moved.
    EXPECT_EQ(decision.why, vp_rate_controller_decision::reason::hold);
    EXPECT_EQ(controller.decreases(), 0u);
}

// ---------------------------------------------------------------------------
// the convergence: on a model of the vpu whose capacity is 12 pictures per
// second, the loop settles near 12 and never climbs far above it.
// ---------------------------------------------------------------------------
TEST(RateController, TheLoopConvergesOnTheCapacity) {
    constexpr double capacity = 12.0;

    vp_rate_controller_config config = make_config();
    config.initial_fps = 30.0;
    config.increase_step = 0.5;
    config.decrease_factor = 0.9;
    vp_rate_controller controller(config, std::make_shared<vp_utils::vp_rate_controller_group>(30.0));

    controller.update(0, 0, 0, 0);

    // the model of the vpu: it serves the capacity, the rest is
    // backpressure, and the idle is the capacity that is not used.
    //
    // the counters of the decoder are CUMULATIVE, and the model keeps them
    // so: the controller takes the difference of two calls, exactly as it
    // does with the real decoder.
    uint64_t submitted_total = 0;
    uint64_t backpressure_total = 0;
    uint64_t idle_total = 0;

    double fps = 30.0;
    uint64_t now = 0;
    for (int period = 0; period < 120; ++period) {
        now += kSecond;
        const double demand = fps;
        const uint64_t submitted = static_cast<uint64_t>(demand);
        const uint64_t served = static_cast<uint64_t>(demand < capacity ? demand : capacity);
        const uint64_t backpressure = submitted - served;
        const uint64_t idle = static_cast<uint64_t>(
            demand < capacity ? (capacity - demand) : 0.0);
        submitted_total += submitted;
        backpressure_total += backpressure;
        idle_total += idle;
        const auto decision =
            controller.update(submitted_total, backpressure_total, idle_total, now);
        fps = decision.fps;
    }

    // it settles in a band around the capacity, and it does not run away.
    EXPECT_GE(fps, capacity * 0.5);
    EXPECT_LE(fps, capacity * 1.5);
}
