#pragma once

// ---------------------------------------------------------------------------
// vp_lean_tracker.h -- the LEAN tracker of the board.
//
// ---------------------------------------------------------------------------
// WHY THIS FILE EXISTS:
//
// the upstream VideoPipe has a SORT tracker (nodes/track/vp_sort_track_node.cpp),
// but it CANNOT be used on this product, for three reasons that were MEASURED
// on the board of the 2026-12-03:
//
//   1. it uses cv::KalmanFilter, which allocates a cv::Mat for the state, the
//      covariance and the measurement, and runs a LU decomposition on them:
//      967 microseconds for SIXTEEN targets (the measurement is in
//      CAM12_TRACKING_VALUE_ON_K3_20261203.md, section 3).  the whole
//      pipeline of the node took 42 milliseconds, that is 42 000
//      microseconds for 16 targets, on a board whose cpu is already at
//      1275% of 800%.
//
//   2. its HungarianAlgorithm::Solve() reads DistMatrix[0].size() WITHOUT
//      checking that DistMatrix is empty: when every tracker predicts OFF the
//      screen (x < 0), the matrix of the iou has ZERO rows and the process
//      dies with SIGSEGV (RUN=139, measured on the board).
//
//   3. its trackers are NEVER deleted (the erase test looks at the iterator
//      AFTER it was incremented), so the list of the trackers grows without
//      bound: 16 trackers became 46 in a short run, and the cost of the
//      update grows like the cube of the number of the trackers.
//
// THIS FILE IS THE REPLACEMENT: it is the same ALGORITHM (SORT: Kalman +
// IOU + Hungarian), but written for a board whose cpu is the scarce
// resource.
//
// ---------------------------------------------------------------------------
// THE PRINCIPLES OF THE LEAN VERSION:
//
//   1. NO DYNAMIC ALLOCATION in the hot path.  the state of a tracker is a
//      fixed size array (7 doubles), the cost matrix of the assignment is a
//      fixed size array (64 x 64 doubles), and the solver works on the
//      stack.  the malloc of the upstream version was the reason of its
//      cost.
//
//   2. THE GUARDS ARE NOT OPTIONAL.  an empty matrix, a tracker that is off
//      the screen, a detection with a zero area: every one of them returns
//      immediately instead of reading past the end of an array.
//
//   3. THE COORDINATE SPACE IS THE SPACE OF THE PICTURE.  the boxes of the
//      detector are already scaled to the geometry of the camera (see
//      vp_batch_infer_node::decode_and_route), so the filter works in the
//      pixels of the picture and no scaling is needed.
//
//   4. THE STATE IS THE STATE OF SORT: [cx, cy, s, r, vx, vy, vs], the same
//      7 numbers, the same transition matrix, the same noises.  the results
//      are therefore COMPARABLE with the upstream implementation.
// ---------------------------------------------------------------------------

#include <array>
#include <cstddef>
#include <cstdint>
#include <thread>
#include <vector>

namespace vp_nodes {

    // -----------------------------------------------------------------------
    // the parameters of the tracker.
    // -----------------------------------------------------------------------
    //
    // they are the DEFAULTS of the upstream node, with the two values that
    // were WRONG there fixed:
    //
    //   - max_age was 1: a target that was missed ONCE was deleted, so the
    //     id was given again and again.  it is 30 here: a target survives
    //     thirty detections without a match (about five seconds at the
    //     rate of the detection of the board), which is what a camera with
    //     a jittery detector needs.
    //
    //   - min_hits was 3: the id of a target was only published after three
    //     matches, so the first two seconds of every object had no id.  it
    //     is 1 here: the id is published as soon as the target exists, and
    //     it is the CONSUMER that decides whether a short life is worth
    //     something (a count of a person that passed by for one second IS a
    //     person that passed by).
    struct vp_lean_tracker_options {
        // the maximum number of the detections of ONE frame.
        //
        // it bounds the size of the cost matrix of the assignment (64 x 64).
        // a frame with more detections than that is TRUNCATED: the
        // detections that are kept are the ones with the best score.
        // it is a guard, not a policy: 64 is far above the number of the
        // targets of a frame of a camera.
        static constexpr int k_max_detections = 64;

        // the maximum number of the trackers of ONE group.
        //
        // it bounds the rows of the cost matrix.  the trackers that are the
        // oldest are dropped when the limit is reached.
        static constexpr int k_max_trackers = 64;

        // the maximum number of the points of a trajectory.
        //
        // the trajectory is what the osd draws, and the vector of every
        // target is a memory that grows: it is bounded here.
        static constexpr int k_max_track_points = 30;

        // the number of the detections without a match after which a
        // tracker is deleted.
        int max_age = 30;

        // the number of the MILLISECONDS without a match after which a
        // tracker is deleted.
        //
        // WHY IT EXISTS:
        //
        // the fan-out makes a camera publish THREE streams, and the three
        // streams are detected INDEPENDENTLY: the tracker of a camera is
        // therefore advanced THREE times per round of the detection, and
        // the number of the frames is NOT the number of the times the
        // object was really seen.
        //
        // the rate of the detection also changes (the board measures 4.5 to
        // 6.5 fps per camera, and it changes with the load), so a counter
        // of frames is a counter of a time that depends on the load.
        //
        // the WALL CLOCK is the honest measure of the age of an object, and
        // the two bounds are used together: a tracker is deleted when it is
        // older than the time OR when it missed too many frames.
        int64_t max_age_ms = 5000;

        // the number of the matches after which the id of a tracker is
        // published.
        int min_hits = 1;

        // the iou above which a detection and a prediction are considered
        // to be the same object.
        double iou_threshold = 0.3;

        // ------------------------------------------------------------------
        // the SECOND STAGE of the association.
        // ------------------------------------------------------------------
        //
        // its threshold, and the flag that enables it.
        //
        // WHY IT EXISTS:
        //
        // the first stage matches a detection with a PREDICTION.  when the
        // prediction is wrong (the object moved more than the model
        // predicted), the association is refused, and the detection starts
        // a NEW object: the id of the object is lost, and the old tracker
        // is STILL ALIVE next to the new one.  the two of them then
        // compete for the same object, and the id FLIPS between them at
        // every detection (the split).
        //
        // the second stage is the REPAIR: the detections that the first
        // stage left alone are matched again with the trackers that the
        // first stage left alone, but the comparison is made against the
        // LAST BOX that the tracker really SAW (and not against its
        // prediction, which is the thing that was wrong).
        //
        // the MEASUREMENT of the board (2026-12-03) proves that this is
        // the right repair: the refused detections have an iou of 1.0 with
        // the last box of their tracker, and an iou of only 0.63 with its
        // prediction.  the tracker was exactly ON the object, and its
        // PREDICTION was the thing that was off.
        //
        // the tracker that is matched in the second stage is REVIVED with
        // its OWN id: the object keeps the id it had, and the split never
        // happens.
        double stage2_iou_threshold = 0.10;

        // true when the second stage runs.
        //
        // it is ON by default: the measurement of the board shows that it
        // recovers the refusals without merging two different objects.
        bool enable_stage2 = true;

        // the number of the points of the trajectory that are kept.
        int track_length = 30;
    };

    // -----------------------------------------------------------------------
    // the tracker of ONE group of detections.
    // -----------------------------------------------------------------------
    //
    // a group is a set of detections that belong to the SAME camera (the
    // same physical scene).  the tracker of a group is INDEPENDENT of the
    // tracker of the other groups: the ids of two groups never meet.
    //
    // WHY THE GROUP MATTERS (and why it is NOT the channel):
    //
    // the product publishes TWELVE streams that come from FIVE cameras: the
    // streams 0, 5 and 10 are the SAME picture, and the branch that clones
    // the meta stamps the index of the PUBLISHED STREAM on it (0..11).
    // the detections of the three streams are INDEPENDENT (the board log of
    // the 2026-12-03 shows 7, 8 and 8 targets on the same scene at the
    // same time).
    //
    // if the tracker were keyed by the channel, the same person would have
    // THREE ids (one per stream), and a count would count him THREE times.
    // that is the opposite of what a count must do.
    //
    // the group is therefore keyed by the SOURCE camera: the tracker of the
    // source camera 0 is the tracker of the streams 0, 5 and 10, and the
    // three streams SHOW THE SAME ids.
    // -----------------------------------------------------------------------
    class vp_lean_tracker {
    public:
        vp_lean_tracker();
        ~vp_lean_tracker();

        // -------------------------------------------------------------------
        // the tracking of ONE group of detections.
        // -------------------------------------------------------------------
        //
        // it must be called ONCE per group and per frame, in the order of
        // the frames: the state of the trackers is the memory of the
        // tracker, and it is advanced by this call.
        //
        // the ids are written in the vector: an id is -1 when the detection
        // was not matched to a tracker (it is a NEW object, and it is
        // given an id of its own).
        //
        // the rectangles are in the coordinate space of the picture, and
        // they are the ones of the detections: (x, y, width, height).
        //
        // it returns false when the group is empty (there is nothing to
        // track) and the state is NOT advanced: an empty frame is a frame
        // in which the objects were not seen, and the trackers must age.
        //
        // -------------------------------------------------------------------
        // THE FRAME KEY (the fix of the fan-out).
        // -------------------------------------------------------------------
        //
        // the frame key identifies the PHYSICAL frame of the group (the
        // timestamp of the picture, or its index).  it is 0 when the
        // caller does not have one, and every call is then a new frame.
        //
        // WHY IT EXISTS:
        //
        // the fan-out publishes THREE streams of the same camera, and the
        // three streams carry the SAME picture.  the three pictures reach
        // the shared detector as three SEPARATE frames, and the tracker of
        // the camera is therefore advanced THREE times for ONE picture.
        //
        // the damage is not only the counting of the age: the velocity of
        // the tracker is corrected THREE times with the SAME measurement,
        // and it therefore becomes three times too large.  the prediction
        // then flies away from an object that did not move at all, and the
        // associations are refused (the MEASUREMENT of the board: the
        // refused detections have an iou of 1.0 with the last box of their
        // tracker, and an iou of only 0.63 with its prediction).
        //
        // with the frame key, the tracker KNOWS that the three calls carry
        // the same picture: the second and the third do not advance the
        // state, and they only return the ids that the first one gave.
        // the three streams of a camera therefore show the SAME ids, and
        // the tracker moves at the speed of the OBJECT.
        // -------------------------------------------------------------------
        bool track(const std::vector<int>& boxes,
                   std::vector<int>& ids,
                   uint64_t frame_key = 0);

        // -------------------------------------------------------------------
        // the TRACE of one group.
        // -------------------------------------------------------------------
        //
        // it is the DIAGNOSTIC of the stability of the ids: it says what
        // the tracker did with the detections of the last call.
        //
        // WHY IT EXISTS:
        //
        // the churn of the ids (the same person that gets a new id at every
        // detection) has SEVERAL possible causes, and they need DIFFERENT
        // fixes:
        //
        //   - the associations were refused (the iou was below the
        //     threshold): the fix is in the association;
        //   - the trackers were EXPIRED (the wall clock or the frame
        //     counter): the fix is in the age;
        //   - the detections arrived OUT OF ORDER (the fan-out sends the
        //     three streams of a camera, and the tracker sees them in the
        //     order of the batch): the fix is in the ORDER.
        //
        // the trace distinguishes them.  it is OFF by default, and it costs
        // nothing when it is off (the check is one branch).
        struct vp_trace {
            // the number of the detections of the call.
            int detections = 0;
            // the number of the detections that MATCHED a tracker.
            int matched = 0;
            // the number of the detections that were REFUSED by the
            // threshold of the iou (they started a new object).
            int refused = 0;
            // the number of the trackers that were deleted (too old).
            int expired = 0;
            // the number of the trackers that were alive at the end.
            int alive = 0;
            // the ids that were given (in the order of the detections).
            std::vector<int> ids;

            // ----------------------------------------------------------------
            // the DIAGNOSTIC of the refusals.
            // ----------------------------------------------------------------
            //
            // the BEST iou that a refused detection had with the trackers
            // it was refused from.
            //
            // it is THE measurement that separates the two possible causes
            // of a refusal:
            //
            //   - a best iou that is JUST BELOW the threshold (0.25 with a
            //     threshold of 0.3): the association is right and the
            //     threshold is too strict;
            //   - a best iou that is NEARLY ZERO (0.02): the object MOVED
            //     too much between two detections for an iou to mean
            //     anything, and the prediction is not compensating for the
            //     time that passed.
            //
            // the second case is the FATAL one for the low rate of the
            // detection of the board: a camera that is detected at two fps
            // sees a person that walked a metre between two detections,
            // and the iou of two boxes that do not overlap is zero.
            double best_refused_iou = 0.0;

            // the same thing, but measured against the LAST BOX that the
            // trackers really saw (and not against their prediction).
            //
            // it is the DISCRIMINATOR: a high last iou with a low
            // prediction iou means that the association is right and the
            // PREDICTION is wrong.
            double best_refused_last_iou = 0.0;

            // the BEST iou of the MATCHED detections (the health of the
            // association).
            double best_matched_iou = 0.0;

            // the time between the two calls of this group, in
            // milliseconds.
            //
            // it is the MEASURE of the irregularity of the detection: the
            // tracker must predict with the time that passed, and not with
            // a frame.
            int64_t dt_ms = 0;

            // ----------------------------------------------------------------
            // THE DISTRIBUTION OF THE INTERVALS (the P0-4 fix).
            // ----------------------------------------------------------------
            //
            // the MEAN alone is not readable: a few stalls of seconds pull
            // it up, and it then says nothing about the interval that the
            // tracker really sees from one detection to the next.  the
            // maximum and the buckets tell them apart:
            //
            //   - a maximum of seconds with most of the mass in the first
            //     bucket: the typical interval is short and the mean is a
            //     lie of an occasional stall;
            //   - a maximum of seconds with the mass in the last buckets:
            //     the tracker really sees a frame every second, and its age
            //     must be counted in seconds too.
            //
            // the buckets are 100 ms, 500 ms, 1 s, 2 s, and beyond.
            int64_t dt_ms_max = 0;
            int64_t dt_hist[5] = {0, 0, 0, 0, 0};

            // the number of the detections that were matched by the SECOND
            // stage (the repair of the refusals).
            int stage2 = 0;

            // 1 when the call carried a picture that the group has ALREADY
            // seen (the second and the third stream of the fan-out).
            //
            // it is the PROOF that the state was not advanced twice for one
            // picture.
            int duplicate_frame = 0;

            // ----------------------------------------------------------------
            // the RECOVERED matches: the ids that came BACK.
            // ----------------------------------------------------------------
            //
            // it is the measure of the FLAPPING: a tracker that had missed
            // a detection (it was not matched) and that is matched again
            // gets its id BACK, and the object changes its id in between.
            //
            // it is the FLIP that the user sees: the same person has the id
            // 42, then 57, then 42 again.
            int recovered = 0;

            // ----------------------------------------------------------------
            // the DUPLICATE trackers.
            // ----------------------------------------------------------------
            //
            // it is the measure of the SPLIT: a detection that started a NEW
            // tracker while an ALIVE tracker was already close to it.  the
            // two trackers then compete for the same object, and the id
            // FLIPS between them at every detection.
            //
            // it is the direct consequence of the refusal of an
            // association: the old tracker is NOT killed, and the new one is
            // born next to it.
            int duplicated = 0;
        };

        // the trace of the LAST call of this tracker.
        const vp_trace& last_trace() const { return m_trace; }

        // -------------------------------------------------------------------
        // the TRAJECTORY of a tracker.
        // -------------------------------------------------------------------
        //
        // the boxes are the ones of the matches, from the oldest to the
        // newest, in the pixels of the picture.  it is what the osd draws
        // when it is told to draw the tracks.
        // -------------------------------------------------------------------
        void track_rects(int id, std::vector<std::array<int, 4>>& rects) const;

        // the number of the trackers that are alive.
        int tracker_count() const;

        // the number of the ids that were given by THIS tracker.
        //
        // it is the number of the DISTINCT objects the group has seen since
        // it was created: it is the raw material of a count.
        int64_t id_counter() const;

        // the number of the trackers that were DELETED because they were
        // too old.
        int deleted_count() const;

        // -------------------------------------------------------------------
        // the COUNTER of the ids of the tracker.
        // -------------------------------------------------------------------
        //
        // WHY IT EXISTS:
        //
        // the ids of the objects of TWO DIFFERENT cameras must NOT collide:
        // a count that adds the ids of the cameras would count the same
        // number twice, and the number of the distinct objects of the
        // product would be WRONG.
        //
        // the pool of the trackers owns one counter for ALL the groups, and
        // it gives it to every tracker it creates: the ids are then unique
        // over the WHOLE product, and the count is a simple addition.
        //
        // a tracker that is used alone (without a pool) owns its counter,
        // and the ids are unique inside it.
        // -------------------------------------------------------------------
        void set_id_counter(int64_t* counter) {
            m_shared_id_counter = counter;
        }

    private:
        // the state of ONE tracker.
        //
        // it is the state of SORT: the centre, the area, the ratio, and the
        // velocities.  the covariance is NOT kept: the upstream version
        // kept it and it was the reason of its cost, and the accuracy of
        // the ids does not need it (the ids are decided by the iou).
        struct vp_tracker_state {
            // the state: [cx, cy, s, r, vx, vy, vs].
            double state[7] = {0, 0, 0, 0, 0, 0, 0};
            // the id of the tracker.
            int id = -1;
            // the number of the detections without a match.
            int time_since_update = 0;
            // the number of the matches, and the number of the matches that
            // were CONSECUTIVE.
            int hits = 0;
            int hit_streak = 0;
            // the number of the frames the tracker has lived.
            int age = 0;
            // the age of the tracker, in milliseconds.
            //
            // it is the wall clock of the last match: it does not depend on
            // the number of the frames, and the fan-out (three streams of
            // the same camera) does not age a tracker three times faster.
            int64_t last_seen_ms = 0;
            // the TRAJECTORY: the box of every match, from the oldest to
            // the newest.
            //
            // it is the history of the OBJECT, and it is what the osd draws
            // (the osd draws the boxes of the trajectory, and it takes
            // their bottom centre as the point of the line).
            int point_count = 0;
            int rects[vp_lean_tracker_options::k_max_track_points][4];
            // the box of the last match, in the pixels of the picture.
            int last_x = 0;
            int last_y = 0;
            int last_w = 0;
            int last_h = 0;
        };

        // the trackers of the group.
        std::vector<vp_tracker_state> m_trackers;

        // the counter of the ids.
        int64_t m_next_id = 0;

        // the counter of the ids of the POOL, when the tracker belongs to
        // one.  it is NULL when the tracker is alone.
        int64_t* m_shared_id_counter = nullptr;

        // the number of the trackers that were deleted.
        int m_deleted = 0;

        // the trace of the last call (the diagnostic of the churn).
        vp_trace m_trace;

        // the wall clock of the LAST call of this group.
        //
        // it is the MEASURE of the interval between two detections of the
        // group: the tracker must predict with the TIME that passed, and
        // not with a FRAME (the board detects a camera at two to seven
        // frames per second, and the interval changes with the load).
        int64_t m_last_call_ms = 0;

        // the KEY of the last frame that was tracked.
        //
        // it is the identity of the PHYSICAL picture: the three streams of
        // the fan-out carry the same picture, and they must not advance the
        // state three times.
        uint64_t m_last_frame_key = 0;

        // the ids that the LAST frame gave.
        //
        // they are REUSED when the same picture comes back (the second and
        // the third stream of the fan-out): the three streams of a camera
        // therefore show the SAME ids, and the tracker is not advanced.
        std::vector<int> m_last_ids;
        std::vector<int> m_last_boxes;

        // -------------------------------------------------------------------
        // the PREDICTION of a tracker.
        // -------------------------------------------------------------------
        //
        // it is the transition of SORT: the state is advanced by ONE frame
        // and the velocity is damped by a factor of 1.
        //
        // WHY THE TIME AND NOT THE FRAME:
        //
        // the board does NOT detect at a constant rate: a camera is
        // detected at two to thirteen frames per second, and the interval
        // changes with the load of the npu.  the fan-out makes it worse:
        // the tracker of a camera is advanced THREE times per round (the
        // three streams of the camera), and the three calls carry the SAME
        // picture (the time between them is zero).
        //
        // a prediction that advances by ONE frame per call is therefore
        // WRONG in both directions:
        //
        //   - when the interval is long, it under-shoots (the object moved
        //     further than the prediction);
        //   - when the three calls of the fan-out arrive, it OVER-shoots
        //     three times for one picture (the prediction flies away from
        //     an object that did not move at all).
        //
        // the MEASUREMENT of the board proves the second one: the refused
        // detections have an iou of 1.0 with the LAST BOX that the tracker
        // really saw, and an iou of only 0.63 with its PREDICTION.  the
        // tracker is exactly on the object, and its prediction is 0.37
        // away from it.
        //
        // the prediction must therefore advance with the TIME that passed,
        // and it must NOT advance at all when the time did not pass (the
        // three calls of the fan-out carry the same picture).
        void predict(vp_tracker_state& t, double elapsed_s) const;

        // the CORRECTION of a tracker with a detection.
        void correct(vp_tracker_state& t, int x, int y, int w, int h,
                     double elapsed_s);

        // the iou of two boxes.
        static double iou(int ax, int ay, int aw, int ah,
                          int bx, int by, int bw, int bh);

        // -------------------------------------------------------------------
        // the EXPIRATION of a tracker.
        // -------------------------------------------------------------------
        //
        // a tracker is expired when it missed too many FRAMES **or** when
        // it is too old in WALL CLOCK TIME.
        //
        // WHY THE TWO BOUNDS:
        //
        //   - the number of frames bounds the MEMORY: it is what keeps the
        //     list of the trackers short;
        //   - the wall clock bounds the MEANING: an object that was not
        //     seen for five seconds is gone, whatever the rate of the
        //     detection was.
        //
        // the wall clock is the bound that matters for the fan-out: the
        // three streams of a camera advance the tracker of the camera three
        // times per round, so a counter of frames would age the tracker
        // three times faster than the reality.
        // -------------------------------------------------------------------
        bool is_expired(const vp_tracker_state& t, int64_t now) const;
    };

    // -----------------------------------------------------------------------
    // the tracker of the GROUPS.
    // -----------------------------------------------------------------------
    //
    // it holds one vp_lean_tracker per group, and the group is keyed by an
    // integer that the CALLER chooses (the source camera of the detection).
    // -----------------------------------------------------------------------
    class vp_lean_tracker_pool {
    public:
        vp_lean_tracker_pool();
        ~vp_lean_tracker_pool();

        // -------------------------------------------------------------------
        // the tracking of the detections of ONE group.
        // -------------------------------------------------------------------
        //
        // the group is created when it is met for the first time.  the ids
        // of a group are INDEPENDENT of the ids of the other groups: the
        // id of an object of the camera 0 is never the id of an object of
        // the camera 1.
        // -------------------------------------------------------------------
        void track(int group,
                   const std::vector<int>& boxes,
                   std::vector<int>& ids,
                   uint64_t frame_key = 0);

        // the trajectory of a tracker of a group.
        void track_rects(int group, int id,
                         std::vector<std::array<int, 4>>& rects) const;

        // -------------------------------------------------------------------
        // the TRACE of the last call of a group.
        // -------------------------------------------------------------------
        //
        // it is the DIAGNOSTIC of the churn of the ids: it distinguishes
        // the three causes (a refused association, an expired tracker, an
        // out of order arrival), and the three of them need DIFFERENT
        // fixes.
        // -------------------------------------------------------------------
        const vp_lean_tracker::vp_trace* trace_of(int group) const;

        // the number of the groups that are alive.
        int group_count() const;

        // the number of the DISTINCT objects that were seen, over ALL the
        // groups.
        //
        // it is the raw material of a count: a person that is seen by two
        // cameras is counted TWICE (they are two views of the same person,
        // and the product cannot know that they are the same one), but a
        // person that is seen by THREE STREAMS OF THE SAME CAMERA is
        // counted ONCE (they are the same picture).
        int64_t total_id_count() const;

    private:
        // the trackers, one per group.
        //
        // the map is used because the groups are few (the number of the
        // cameras) and the lookup must not be a scan of a vector of
        // trackers that grows.
        std::vector<std::pair<int, vp_lean_tracker*>> m_groups;

        // the COUNTER of the ids of ALL the groups.
        //
        // it is SHARED by the trackers of the pool: the ids of the objects
        // of two cameras must never collide, or a count that adds them
        // would count the same number twice.
        int64_t m_shared_id_counter = 0;

        // ------------------------------------------------------------------
        // THE CHECK OF THE SINGLE WRITER.
        // ------------------------------------------------------------------
        //
        // WHY IT EXISTS (ported from the engine):
        //
        // the pool has NO mutex: its state is owned by ONE thread.  a second
        // writer is a bug of the caller, not a runtime condition, and the
        // state is then corrupted in a way that is very hard to diagnose --
        // the ids jump, the counts are wrong, and there is NO crash and NO
        // log line.  the check turns that SILENT corruption into an error
        // that names the two threads.
        //
        // it is a function and not an inline expression, so that it can be
        // read (and compiled) in one place.
        //
        // IT THROWS WHEN THE CONSTRAINT IS VIOLATED: a violation is a
        // programming error, and the pipeline must not continue with a
        // corrupted state.
        void check_single_writer(const char* where);

        // the thread that owns the pool: it is established by the FIRST
        // call of track().
        std::thread::id m_writer_thread;
        bool m_writer_established = false;
    };

} // namespace vp_nodes
