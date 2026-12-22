// ---------------------------------------------------------------------------
// test_lean_tracker.cpp -- the unit tests of the tracker of the objects.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// the tracker is what gives the STABILITY of the ids, and the ids are
// what a count is built on.  a tracker that flips its ids makes a count
// meaningless, and a tracker that never forgets makes a count grow for
// ever.
//
// the tests below cover the four properties that the product needs:
//
//   1. an object that stays in the picture keeps its id,
//   2. an object that disappears is FORGOTTEN after the bound,
//   3. the fan-out (three streams of the SAME picture) does NOT create
//      three objects, and it does not age the tracker three times,
//   4. two cameras never share an id.
//
// they also cover the guards that the upstream tracker did not have: an
// empty frame, a detection with a zero area, a box that is off the
// screen, and a frame with more detections than the matrix can hold.
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include <array>
#include <set>
#include <vector>

#include "vp/nodes/infers/vp_lean_tracker.h"

using vp_nodes::vp_lean_tracker;
using vp_nodes::vp_lean_tracker_pool;

namespace {

// build the flat box list that the tracker takes: x, y, w, h, x, y, w, h...
std::vector<int> boxes_of(const std::vector<std::array<int, 4>>& boxes) {
    std::vector<int> flat;
    flat.reserve(boxes.size() * 4);
    for (const auto& box : boxes) {
        flat.push_back(box[0]);
        flat.push_back(box[1]);
        flat.push_back(box[2]);
        flat.push_back(box[3]);
    }
    return flat;
}

} // namespace

// ---------------------------------------------------------------------------
// the stability of the ids.
// ---------------------------------------------------------------------------

TEST(LeanTracker, AnObjectKeepsItsIdWhileItStaysInThePicture) {
    vp_lean_tracker tracker;

    std::vector<int> ids;
    const auto boxes = boxes_of({{100, 100, 50, 50}});

    ASSERT_TRUE(tracker.track(boxes, ids));
    ASSERT_EQ(ids.size(), 1u);
    const int first_id = ids[0];
    EXPECT_GE(first_id, 0);

    // the object moves a little (a person walks): the id must not change.
    for (int i = 0; i < 10; ++i) {
        std::vector<int> moved_ids;
        const auto moved = boxes_of({{100 + i * 2, 100, 50, 50}});
        ASSERT_TRUE(tracker.track(moved, moved_ids));
        ASSERT_EQ(moved_ids.size(), 1u);
        EXPECT_EQ(moved_ids[0], first_id);
    }
}

TEST(LeanTracker, TwoObjectsKeepTheirOwnIds) {
    vp_lean_tracker tracker;

    std::vector<int> ids;
    const auto boxes = boxes_of({{100, 100, 50, 50}, {400, 400, 50, 50}});
    ASSERT_TRUE(tracker.track(boxes, ids));
    ASSERT_EQ(ids.size(), 2u);
    EXPECT_NE(ids[0], ids[1]);

    // the ids are attached to the objects, not to the positions.
    std::vector<int> next_ids;
    const auto moved = boxes_of({{400, 400, 50, 50}, {100, 100, 50, 50}});
    ASSERT_TRUE(tracker.track(moved, next_ids));
    ASSERT_EQ(next_ids.size(), 2u);
    EXPECT_EQ(next_ids[0], ids[1]);
    EXPECT_EQ(next_ids[1], ids[0]);
}

TEST(LeanTracker, AnEmptyFrameIsAcceptedAndAgesTheTrackers) {
    vp_lean_tracker tracker;

    std::vector<int> ids;
    const auto boxes = boxes_of({{100, 100, 50, 50}});
    ASSERT_TRUE(tracker.track(boxes, ids));
    ASSERT_EQ(ids.size(), 1u);

    // an empty frame is a frame in which the objects were NOT seen: the
    // tracker must not crash and must not give an id.
    std::vector<int> empty_ids;
    EXPECT_FALSE(tracker.track(std::vector<int>(), empty_ids));
    EXPECT_TRUE(empty_ids.empty());
}

// ---------------------------------------------------------------------------
// the expiration.
// ---------------------------------------------------------------------------

TEST(LeanTracker, AnObjectThatDisappearsIsForgotten) {
    vp_lean_tracker tracker;

    std::vector<int> ids;
    const auto boxes = boxes_of({{100, 100, 50, 50}});
    ASSERT_TRUE(tracker.track(boxes, ids));
    const int first_id = ids[0];

    // the object disappears for a long time.
    std::vector<int> empty_ids;
    for (int i = 0; i < 200; ++i) {
        tracker.track(std::vector<int>(), empty_ids);
    }

    // and it comes back: it is a NEW object, and the id must NOT be the
    // one it had (otherwise a count would count an object that left and
    // came back as the same one).
    std::vector<int> new_ids;
    ASSERT_TRUE(tracker.track(boxes, new_ids));
    ASSERT_EQ(new_ids.size(), 1u);
    EXPECT_NE(new_ids[0], first_id);
}

TEST(LeanTracker, TheTraceCountsTheDetectionsAndTheMatches) {
    vp_lean_tracker tracker;

    std::vector<int> ids;
    const auto boxes = boxes_of({{100, 100, 50, 50}, {400, 400, 50, 50}});
    ASSERT_TRUE(tracker.track(boxes, ids));

    const auto& trace = tracker.last_trace();
    EXPECT_EQ(trace.detections, 2);
    // the first frame creates two objects: nothing can be matched.
    EXPECT_EQ(trace.matched, 0);
    EXPECT_EQ(trace.alive, 2);

    // the second frame matches the two objects.
    std::vector<int> second_ids;
    ASSERT_TRUE(tracker.track(boxes, second_ids));
    EXPECT_EQ(trace.matched, 2);
    EXPECT_EQ(trace.refused, 0);
}

// ---------------------------------------------------------------------------
// the fan-out: the SAME picture published by three streams.
// ---------------------------------------------------------------------------

TEST(LeanTracker, TheSamePictureThreeTimesGivesTheSameIds) {
    // THE CASE OF THE FAN-OUT: the camera publishes the SAME picture on
    // three streams, and the three pictures reach the tracker.
    //
    // the ids must be the SAME (they are the same object), and the
    // tracker must not be advanced three times.
    vp_lean_tracker tracker;

    const auto boxes = boxes_of({{100, 100, 50, 50}});

    std::vector<int> ids_1;
    ASSERT_TRUE(tracker.track(boxes, ids_1, 1000));
    ASSERT_EQ(ids_1.size(), 1u);

    std::vector<int> ids_2;
    ASSERT_TRUE(tracker.track(boxes, ids_2, 1000));
    ASSERT_EQ(ids_2.size(), 1u);
    EXPECT_EQ(ids_2[0], ids_1[0]);

    std::vector<int> ids_3;
    ASSERT_TRUE(tracker.track(boxes, ids_3, 1000));
    ASSERT_EQ(ids_3.size(), 1u);
    EXPECT_EQ(ids_3[0], ids_1[0]);

    // the three streams are the same picture: the tracker holds ONE
    // object, not three.
    EXPECT_EQ(tracker.last_trace().alive, 1);
}

TEST(LeanTracker, ADifferentPictureIsANewFrame) {
    // the opposite: a frame key that CHANGES is a new picture, and the
    // tracker must advance.
    vp_lean_tracker tracker;

    const auto boxes = boxes_of({{100, 100, 50, 50}});

    std::vector<int> ids_1;
    ASSERT_TRUE(tracker.track(boxes, ids_1, 1000));

    std::vector<int> ids_2;
    ASSERT_TRUE(tracker.track(boxes, ids_2, 2000));
    EXPECT_EQ(ids_2[0], ids_1[0]);
    EXPECT_EQ(tracker.last_trace().matched, 1);
}

// ---------------------------------------------------------------------------
// the guards.
// ---------------------------------------------------------------------------

TEST(LeanTracker, ADetectionWithAZeroAreaIsNotFatal) {
    vp_lean_tracker tracker;

    std::vector<int> ids;
    const auto boxes = boxes_of({{100, 100, 0, 0}, {400, 400, 50, 50}});

    // the call must not crash and must not read past the end.
    const bool tracked = tracker.track(boxes, ids);
    EXPECT_TRUE(tracked);
    EXPECT_EQ(ids.size(), 2u);
}

TEST(LeanTracker, ADetectionWithANegativeAreaIsNotFatal) {
    vp_lean_tracker tracker;

    std::vector<int> ids;
    const auto boxes = boxes_of({{100, 100, -20, -20}});

    const bool tracked = tracker.track(boxes, ids);
    EXPECT_TRUE(tracked);
    EXPECT_EQ(ids.size(), 1u);
}

TEST(LeanTracker, ABoxThatIsOffTheScreenIsNotFatal) {
    vp_lean_tracker tracker;

    std::vector<int> ids;
    const auto boxes = boxes_of({{-500, -500, 50, 50}, {9000, 9000, 50, 50}});

    const bool tracked = tracker.track(boxes, ids);
    EXPECT_TRUE(tracked);
    EXPECT_EQ(ids.size(), 2u);
}

TEST(LeanTracker, MoreDetectionsThanTheMatrixCanHoldIsTruncated) {
    // the cost matrix is 64 x 64: a frame with more detections than that
    // must be TRUNCATED, and the call must not overrun the matrix.
    //
    // the ids of the detections that were NOT tracked stay at -1: they
    // are reported as "not matched", and the caller can tell that they
    // were not followed.
    vp_lean_tracker tracker;

    std::vector<std::array<int, 4>> many;
    for (int i = 0; i < 200; ++i) {
        many.push_back({i * 10, i * 10, 20, 20});
    }

    std::vector<int> ids;
    const bool tracked = tracker.track(boxes_of(many), ids);
    EXPECT_TRUE(tracked);

    // the ids cover EVERY detection (the caller pairs them with the
    // boxes by their position).
    ASSERT_EQ(ids.size(), 200u);

    // the first ones were tracked, and they have real ids.
    for (size_t i = 0; i < 64; ++i) {
        EXPECT_GE(ids[i], 0) << "at " << i;
    }

    // the trackers that were created are bounded: the matrix was not
    // overrun, and the memory did not explode.
    EXPECT_LE(tracker.last_trace().alive, 64);

    // the detections that were NOT tracked have no id.
    for (size_t i = 64; i < ids.size(); ++i) {
        EXPECT_EQ(ids[i], -1) << "at " << i;
    }
}

// ---------------------------------------------------------------------------
// the pool: several groups (the cameras).
// ---------------------------------------------------------------------------

TEST(LeanTrackerPool, TwoGroupsDoNotShareTheirIds) {
    vp_lean_tracker_pool pool;

    const auto boxes = boxes_of({{100, 100, 50, 50}});

    std::vector<int> ids_0;
    std::vector<int> ids_1;
    pool.track(0, boxes, ids_0);
    pool.track(1, boxes, ids_1);

    ASSERT_EQ(ids_0.size(), 1u);
    ASSERT_EQ(ids_1.size(), 1u);
    // the ids of two cameras must never collide: a count that adds them
    // would count the same number twice.
    EXPECT_NE(ids_0[0], ids_1[0]);
    EXPECT_EQ(pool.group_count(), 2);
}

TEST(LeanTrackerPool, TheSamePictureOnTwoGroupsIsTwoObjects) {
    // the fan-out of two cameras: the same picture on two groups is two
    // views of the same scene, and the two groups count separately.
    vp_lean_tracker_pool pool;

    const auto boxes = boxes_of({{100, 100, 50, 50}});

    std::vector<int> ids_0;
    std::vector<int> ids_1;
    pool.track(0, boxes, ids_0, 777);
    pool.track(1, boxes, ids_1, 777);

    EXPECT_EQ(pool.total_id_count(), 2);
}

TEST(LeanTrackerPool, TheSamePictureThreeTimesOnOneGroupIsOneObject) {
    // the fan-out of ONE camera on three streams: the count must count
    // the object ONCE.
    vp_lean_tracker_pool pool;

    const auto boxes = boxes_of({{100, 100, 50, 50}});

    std::vector<int> ids_1;
    std::vector<int> ids_2;
    std::vector<int> ids_3;
    pool.track(0, boxes, ids_1, 777);
    pool.track(0, boxes, ids_2, 777);
    pool.track(0, boxes, ids_3, 777);

    EXPECT_EQ(ids_1[0], ids_2[0]);
    EXPECT_EQ(ids_2[0], ids_3[0]);
    EXPECT_EQ(pool.total_id_count(), 1);
}

TEST(LeanTrackerPool, TheCountGrowsWithTheNewObjects) {
    vp_lean_tracker_pool pool;

    const auto one = boxes_of({{100, 100, 50, 50}});
    const auto two = boxes_of({{100, 100, 50, 50}, {400, 400, 50, 50}});

    std::vector<int> ids;
    pool.track(0, one, ids);
    EXPECT_EQ(pool.total_id_count(), 1);

    pool.track(0, two, ids);
    EXPECT_EQ(pool.total_id_count(), 2);
}

TEST(LeanTrackerPool, TheTrajectoryOfATrackerIsRecorded) {
    vp_lean_tracker_pool pool;

    const auto boxes = boxes_of({{100, 100, 50, 50}});

    std::vector<int> ids;
    pool.track(0, boxes, ids);
    ASSERT_EQ(ids.size(), 1u);

    std::vector<std::array<int, 4>> rects;
    pool.track_rects(0, ids[0], rects);

    // the trajectory holds the boxes that the tracker really SAW: the
    // first one is the detection of the frame.
    EXPECT_FALSE(rects.empty());
    EXPECT_EQ(rects[0][0], 100);
    EXPECT_EQ(rects[0][2], 50);
}

TEST(LeanTrackerPool, TheTrajectoryOfAnUnknownIdIsEmpty) {
    vp_lean_tracker_pool pool;

    std::vector<std::array<int, 4>> rects;
    pool.track_rects(0, 12345, rects);
    EXPECT_TRUE(rects.empty());
}

TEST(LeanTrackerPool, TheTraceOfAnUnknownGroupIsNull) {
    vp_lean_tracker_pool pool;
    EXPECT_EQ(pool.trace_of(42), nullptr);
}
