// ---------------------------------------------------------------------------
// test_gop_deadline.cpp -- the deadlines must follow the gop of the camera.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// a camera whose key frames come every 8 seconds NEVER gives a key frame
// within a fixed deadline of 5 seconds.  the wait then expires on every
// round:
//
//     the wait for a key frame expires
//       -> the stream is reopened
//       -> the reopen waits for the NEXT key frame
//       -> the wait expires again
//
// and the camera is never published.  the watchdog of the source has the
// same defect in a worse form: its recovery DESTROYS the reference chain
// that the wait is waiting for, so a watchdog that is shorter than the gop
// keeps itself alive for ever.
//
// MEASURED ON THE BOARD (12 cameras, one process):
//
//   cam14, cam15, cam6: IDR every 5.00 s   (exactly the watchdog)
//   cam17:             IDR every 8.33 s   (a third longer than the watchdog)
//
// and a DIFFERENT camera was dead after every restart, which is the
// signature of a race and not of a broken camera.
//
// the rule is one function, deadline_for(), and the tests below pin it:
//
//   1. an unknown gop changes nothing,
//   2. a short gop changes nothing,
//   3. a long gop widens the deadline,
//   4. a disabled deadline (0) stays disabled,
//   5. the watchdog always gets at least as much room as the wait it
//      interrupts (the invariant that breaks the loop).
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include "vp/nodes/media/vp_rtsp_client.h"

using vp_media::vp_rtsp_client_test_access;

// 1. no gop measured yet: the configured deadline is the deadline.
TEST(GopDeadline, UnknownGopKeepsTheConfiguredDeadline) {
    EXPECT_EQ(5000, vp_rtsp_client_test_access::deadline_for(5000, 0));
    EXPECT_EQ(5000, vp_rtsp_client_test_access::watchdog_deadline_for(5000, 0));
}

// 2. a gop that fits: the configured deadline is already generous.
TEST(GopDeadline, ShortGopKeepsTheConfiguredDeadline) {
    // a gop of 1 s: a wait of 5 s spans five gops.
    EXPECT_EQ(5000, vp_rtsp_client_test_access::deadline_for(5000, 1000));
    // a gop of 2 s: the wait wants 2.5 gops = 5 s, still 5 s.
    EXPECT_EQ(5000, vp_rtsp_client_test_access::deadline_for(5000, 2000));
}

// 3. the long gop is the case that failed on the board.
TEST(GopDeadline, LongGopWidensTheDeadline) {
    // the cam17 of the board: a gop of 8.33 s.  the wait spans 2.5 gops.
    EXPECT_EQ(20825, vp_rtsp_client_test_access::deadline_for(5000, 8330));
    // the watchdog spans 2 gops (the recovery costs a whole gop, see
    // vp_mpp_vdec_node::check_watchdog).
    EXPECT_EQ(16660, vp_rtsp_client_test_access::watchdog_deadline_for(5000, 8330));

    // the cam6/14/15 of the board: a gop of exactly 5 s.  the nominal 5 s
    // deadline is NOT longer than the gop, which is the whole defect.
    EXPECT_EQ(12500, vp_rtsp_client_test_access::deadline_for(5000, 5000));
    EXPECT_EQ(10000, vp_rtsp_client_test_access::watchdog_deadline_for(5000, 5000));
}

// 4. a disabled deadline is a decision of the caller, not a default.
TEST(GopDeadline, DisabledDeadlineStaysDisabled) {
    EXPECT_EQ(0, vp_rtsp_client_test_access::deadline_for(0, 8330));
    EXPECT_EQ(0, vp_rtsp_client_test_access::watchdog_deadline_for(0, 8330));
}

// 5. THE INVARIANT: the watchdog must never fire inside the wait that it is
//    supposed to be the outer bound of.
TEST(GopDeadline, WatchdogIsNeverShorterThanTheWait) {
    const int gops[] = {0, 100, 1000, 2000, 5000, 8330, 30000, 60000};
    const int configured[] = {1000, 5000, 10000};
    for (int gop : gops) {
        for (int c : configured) {
            const int wait = vp_rtsp_client_test_access::deadline_for(c, gop);
            const int watchdog =
                vp_rtsp_client_test_access::watchdog_deadline_for(c, gop);
            EXPECT_GE(watchdog, c) << "watchdog below the configured timeout";
            EXPECT_LE(watchdog, wait)
                << "watchdog " << watchdog << " fires inside the wait " << wait
                << " (gop " << gop << ", configured " << c << ")";
        }
    }
}

// 6. the growth is linear and it is bounded by the int arithmetic: a gop of
//    an hour must not overflow into a negative deadline.
TEST(GopDeadline, HugeGopDoesNotOverflow) {
    const int huge = 3600 * 1000;
    EXPECT_GT(vp_rtsp_client_test_access::deadline_for(5000, huge), 0);
    EXPECT_GT(vp_rtsp_client_test_access::watchdog_deadline_for(5000, huge), 0);
}
