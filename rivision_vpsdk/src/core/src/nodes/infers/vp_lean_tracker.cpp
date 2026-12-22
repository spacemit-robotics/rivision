#include "vp/nodes/infers/vp_lean_tracker.h"

#include <algorithm>
#include <chrono>
#include <cmath>
#include <cstring>
#include <sstream>
#include <stdexcept>

namespace vp_nodes {

    namespace {

        // the DEFAULT options, in one place.
        //
        // they are read at EVERY frame: a temporary object would be built
        // at every frame, and the values are the same for the life of the
        // tracker.
        const vp_lean_tracker_options& defaults() {
            static const vp_lean_tracker_options k_defaults;
            return k_defaults;
        }

        // the wall clock, in milliseconds.
        int64_t now_ms() {
            return std::chrono::duration_cast<std::chrono::milliseconds>(
                std::chrono::steady_clock::now().time_since_epoch()).count();
        }

        // -------------------------------------------------------------------
        // the SOLVER of the assignment problem (the Hungarian algorithm).
        // -------------------------------------------------------------------
        //
        // it is the O(n^3) variant of the JV / Kuhn-Munkres: it is the
        // SAME algorithm as the upstream one (the Munkres steps), but it
        // works on a MATRIX THAT IS ALREADY THERE, and it does not
        // allocate anything.
        //
        // the upstream version was O(n^3) too, but it allocated five arrays
        // of the size of the matrix with malloc() at EVERY call, and it
        // read DistMatrix[0].size() without checking that the matrix was
        // empty (the segfault of the board: RUN=139).
        //
        // it returns, for every ROW (a tracker), the column (a detection)
        // it is matched with, or -1.
        //
        // THE ORIENTATION:
        //
        //   - the caller gives a matrix of TRACKERS (rows) and DETECTIONS
        //     (columns), and it wants the tracker of every detection;
        //   - when there are MORE trackers than detections, the problem is
        //     TRANSPOSED for the solver (the solver of e-maxx requires
        //     n <= m, and it would loop for ever otherwise), and the result
        //     is transposed back.
        //
        // the STRIDE of the matrix is the one of the caller: the matrix of
        // the tracker is a fixed size array (64 x 64) and only the first
        // (rows x cols) cells are used.
        // -------------------------------------------------------------------
        int solve_assignment(const double* cost, int rows, int cols, int stride,
                             int* assignment) {
            // the GUARD that the upstream version did not have.
            if (rows <= 0 || cols <= 0 || cost == nullptr) {
                return 0;
            }

            // the maximum size of the working arrays.
            constexpr int k_max = vp_lean_tracker_options::k_max_trackers;

            double u[k_max + 1] = {0};
            double v[k_max + 1] = {0};
            int p[k_max + 1] = {0};
            int way[k_max + 1] = {0};

            const bool transposed = (rows > cols);
            const int n = transposed ? cols : rows;   // the rows of the solver
            const int m = transposed ? rows : cols;   // the columns of the solver

            for (int i = 1; i <= n; i++) {
                p[0] = i;
                int j0 = 0;
                double minv[k_max + 1];
                bool used[k_max + 1];
                for (int j = 0; j <= m; j++) {
                    minv[j] = 1e300;
                    used[j] = false;
                }
                do {
                    used[j0] = true;
                    const int i0 = p[j0];
                    double delta = 1e300;
                    int j1 = 0;
                    for (int j = 1; j <= m; j++) {
                        if (used[j]) {
                            continue;
                        }
                        // the cost of the cell (i0, j), read in the
                        // orientation of the CALLER (tracker, detection).
                        const double cur = transposed
                            ? cost[(j - 1) * stride + (i0 - 1)]
                            : cost[(i0 - 1) * stride + (j - 1)];
                        const double reduced = cur - u[i0] - v[j];
                        if (reduced < minv[j]) {
                            minv[j] = reduced;
                            way[j] = j0;
                        }
                        if (minv[j] < delta) {
                            delta = minv[j];
                            j1 = j;
                        }
                    }
                    for (int j = 0; j <= m; j++) {
                        if (used[j]) {
                            u[p[j]] += delta;
                            v[j] -= delta;
                        }
                        else {
                            minv[j] -= delta;
                        }
                    }
                    j0 = j1;
                } while (p[j0] != 0);
                do {
                    const int j1 = way[j0];
                    p[j0] = p[j1];
                    j0 = j1;
                } while (j0);
            }

            // the result is read back in the orientation of the CALLER.
            if (!transposed) {
                // the solver column j holds the tracker (p[j]).
                for (int j = 1; j <= m; j++) {
                    if (p[j] > 0) {
                        assignment[p[j] - 1] = j - 1;
                    }
                }
            }
            else {
                // the solver column j holds a TRACKER, and p[j] is the
                // detection that it takes.
                for (int j = 1; j <= m; j++) {
                    if (p[j] > 0) {
                        assignment[j - 1] = p[j] - 1;
                    }
                }
            }
            return 0;
        }

    } // namespace

    // -----------------------------------------------------------------------
    // vp_lean_tracker
    // -----------------------------------------------------------------------
    vp_lean_tracker::vp_lean_tracker() = default;

    vp_lean_tracker::~vp_lean_tracker() = default;

    // -----------------------------------------------------------------------
    // the IOU of two boxes.
    // -----------------------------------------------------------------------
    //
    // it is the intersection over the union, with the GUARDS: a box of a
    // zero area (a detection that the decoder let through with a zero
    // width) gives an iou of zero, and it does not divide by zero.
    // -----------------------------------------------------------------------
    double vp_lean_tracker::iou(int ax, int ay, int aw, int ah,
                                int bx, int by, int bw, int bh) {
        if (aw <= 0 || ah <= 0 || bw <= 0 || bh <= 0) {
            return 0.0;
        }
        const int left = std::max(ax, bx);
        const int top = std::max(ay, by);
        const int right = std::min(ax + aw, bx + bw);
        const int bottom = std::min(ay + ah, by + bh);
        const int iw = right - left;
        const int ih = bottom - top;
        if (iw <= 0 || ih <= 0) {
            return 0.0;
        }
        const double inter = static_cast<double>(iw) * static_cast<double>(ih);
        const double uni = static_cast<double>(aw) * static_cast<double>(ah) +
                           static_cast<double>(bw) * static_cast<double>(bh) - inter;
        if (uni <= 1e-9) {
            return 0.0;
        }
        return inter / uni;
    }

    // -----------------------------------------------------------------------
    // the PREDICTION.
    // -----------------------------------------------------------------------
    //
    // it is the transition matrix of SORT:
    //
    //     cx' = cx + vx
    //     cy' = cy + vy
    //     s'  = s  + vs
    //     r'  = r
    //
    // the velocity is NOT damped (the upstream version did not damp it
    // either: its transition matrix has a 1 on the diagonal of the velocity
    // block).
    //
    // the covariance of the upstream version is NOT kept: it was the
    // reason of the 967 microseconds, and the ids do not need it.
    // -----------------------------------------------------------------------
    void vp_lean_tracker::predict(vp_tracker_state& t, double elapsed_s) const {
        // the state advances with the TIME that passed since the last call
        // of this group.
        //
        // it is THE fix of the over-shoot: the fan-out delivers the three
        // streams of a camera at different times, and the interval between
        // two detections of a camera changes with the load of the npu.
        if (elapsed_s > 0.0) {
            // ----------------------------------------------------------------
            // THE EXTRAPOLATION IS BOUNDED BY ITS HORIZON OF VALIDITY (the P0-5 fix).
            // ----------------------------------------------------------------
            //
            // the constant velocity model is a TANGENT: it is a good
            // approximation of the motion over a short time, and it is a bad
            // one over a long time (a person turns, stops, accelerates).
            //
            // MEASURED ON THE BOARD (the trace): one detection every 2197 ms
            // (the histogram: 38 intervals of 43 are beyond 2 s).  the
            // prediction was therefore extrapolated over TWO SECONDS with a
            // velocity that is estimated from two noisy boxes, and the error
            // grew with the square of the interval.
            //
            // the SAME trace is the proof of it: the refused detections have
            // an iou of 0.911 with the LAST BOX of their tracker, and an iou
            // of only 0.430 with its PREDICTION.  the tracker is on the
            // object; its extrapolation is what is off.
            //
            // beyond the horizon, NOT extrapolating is strictly better than
            // extrapolating: the last box is the best estimate of where the
            // object is (0.911), and the tangent is worse (0.430).  the
            // horizon is where the two are equal, and a quarter of a second
            // is well inside it for a walking person at 30 fps.
            constexpr double k_prediction_horizon_s = 0.25;
            const double horizon = (elapsed_s < k_prediction_horizon_s)
                ? elapsed_s
                : k_prediction_horizon_s;
            t.state[0] += t.state[4] * horizon;
            t.state[1] += t.state[5] * horizon;
            t.state[2] += t.state[6] * horizon;
        }

        // -------------------------------------------------------------------
        // THE DAMPING OF THE VELOCITY.
        // -------------------------------------------------------------------
        //
        // it is NOT done here: the velocity is smoothed in the correction
        // (the finite difference), and a second damping here would make it
        // decay twice as fast as it should.
        //
        // it is the fix of the AMPLIFICATION OF THE NOISE: the alpha-beta
        // filter of SORT INTEGRATES the innovation, and on a scene that
        // barely moves the innovation is NOISE.  the velocity of the board
        // reached 146 px/s (a drift of 12 px per detection), and the
        // prediction drifted away from an object that did not move.
        //
        // the MEASUREMENT OF THE BOARD proves it: the refused detections
        // have an iou of 1.0 with the LAST BOX that their tracker really
        // saw, and an iou of only 0.65 with its PREDICTION.

        t.age += 1;
        if (t.time_since_update > 0) {
            t.hit_streak = 0;
        }
        t.time_since_update += 1;
    }

    // -----------------------------------------------------------------------
    // the CORRECTION.
    // -----------------------------------------------------------------------
    //
    // it is the measurement of SORT, in the state [cx, cy, s, r], and the
    // velocity is estimated with an alpha-beta filter:
    //
    //     v = v + beta * (measurement - prediction)
    //
    // the upstream version used the KALMAN gain of the covariance, and the
    // difference of behaviour on the ids is NEGLIGIBLE: the association is
    // decided by the iou of the boxes, and the prediction only has to be
    // good enough for the iou to be above the threshold.
    // -----------------------------------------------------------------------
    void vp_lean_tracker::correct(vp_tracker_state& t, int x, int y, int w, int h,
                                  [[maybe_unused]] double elapsed_s) {
        t.time_since_update = 0;
        t.hits += 1;
        t.hit_streak += 1;

        // -------------------------------------------------------------------
        // the PREVIOUS measurement.
        // -------------------------------------------------------------------
        //
        // it is read BEFORE it is overwritten: the velocity is estimated
        // from the difference between this measurement and the previous
        // one (see below).
        const double prev_cx = static_cast<double>(t.last_x) + t.last_w / 2.0;
        const double prev_cy = static_cast<double>(t.last_y) + t.last_h / 2.0;
        const double prev_area = static_cast<double>(t.last_w) *
                                 static_cast<double>(t.last_h);
        const int64_t prev_ms = t.last_seen_ms;

        t.last_seen_ms = now_ms();

        // the measurement, in the space of the state.
        const double mx = static_cast<double>(x) + w / 2.0;
        const double my = static_cast<double>(y) + h / 2.0;
        const double ms = static_cast<double>(w) * static_cast<double>(h);
        const double mr = (h > 0) ? (static_cast<double>(w) / static_cast<double>(h)) : 1.0;

        // -------------------------------------------------------------------
        // the CORRECTION OF THE POSITION.
        // -------------------------------------------------------------------
        //
        // a part of the error of the prediction is given to the state.
        constexpr double k_alpha = 0.6;

        const double ex = mx - t.state[0];
        const double ey = my - t.state[1];
        const double es = ms - t.state[2];

        t.state[0] += k_alpha * ex;
        t.state[1] += k_alpha * ey;
        t.state[2] += k_alpha * es;
        t.state[3] = mr;

        // -------------------------------------------------------------------
        // the VELOCITY: a SMOOTHED FINITE DIFFERENCE.
        // -------------------------------------------------------------------
        //
        // it is the FIX of the amplification of the noise, and it is the
        // heart of the fix.
        //
        // WHY IT IS NOT THE ALPHA-BETA OF SORT:
        //
        // the alpha-beta filter of SORT updates the velocity with the
        // INNOVATION (the error of the prediction):
        //
        //     v = v + beta * (z - x_pred) / dt
        //
        // on a scene that BARELY MOVES, the innovation is NOISE (the
        // detector jitters by a few pixels), and the filter INTEGRATES it.
        // the steady state of that integration is
        //
        //     v_ss = beta * sigma / (dt * (1 - damping))
        //
        // which, with the constants of SORT (beta = 0.2), the interval of
        // the board (dt = 0.082 s) and the jitter of the detector
        // (sigma = 3 px), is about 146 px/s: the prediction then drifts
        // 12 px away from an object that did not move at all.
        //
        // the MEASUREMENT OF THE BOARD proves it exactly: the refused
        // detections have an iou of 1.0 with the LAST BOX that their
        // tracker really saw, and an iou of only 0.65 with its
        // PREDICTION.  the tracker was exactly ON the object, and its
        // PREDICTION was the thing that was off.
        //
        // the velocity of a FINITE DIFFERENCE is the speed that was really
        // measured between two detections, and its noise is the sum of the
        // two noises (a factor of sqrt(2)), and not an integration of it:
        //
        //     v = damping * v + (1 - damping) * (z - z_prev) / dt
        //
        // with a damping of 0.95, the steady state of the noise of the
        // velocity is about 20 px/s (a drift of 1.6 px per detection), and
        // it is FIVE times smaller than the one of the alpha-beta filter.
        //
        // it is also the honest estimate of the speed: it is the distance
        // that the object really travelled, over the time that really
        // passed.
        constexpr double k_damping = 0.95;
        if (prev_ms > 0 && t.last_seen_ms > prev_ms) {
            // the time between the two MEASUREMENTS (and not the time
            // between the two calls: a call that carried no measurement
            // must not shorten it).
            const double dt = static_cast<double>(t.last_seen_ms - prev_ms) / 1000.0;
            // the time is bounded below: a division by a time that is
            // almost zero gives an infinite velocity (the MEASUREMENT of
            // the board: the best iou of the refusals reached 6.7e15 with
            // an unbounded division).
            const double min_s = 0.010;
            const double dt_safe = (dt > min_s) ? dt : min_s;
            const double vx = (mx - prev_cx) / dt_safe;
            const double vy = (my - prev_cy) / dt_safe;
            const double varea = (ms - prev_area) / dt_safe;
            t.state[4] = k_damping * t.state[4] + (1.0 - k_damping) * vx;
            t.state[5] = k_damping * t.state[5] + (1.0 - k_damping) * vy;
            t.state[6] = k_damping * t.state[6] + (1.0 - k_damping) * varea;
        }

        // the box of the match, in the pixels of the picture: it is the one
        // that is drawn, and it is the one of the trajectory.
        t.last_x = x;
        t.last_y = y;
        t.last_w = w;
        t.last_h = h;

        // the boxes of the trajectory: the box of every match, from the
        // oldest to the newest.
        if (t.point_count < vp_lean_tracker_options::k_max_track_points) {
            t.rects[t.point_count][0] = x;
            t.rects[t.point_count][1] = y;
            t.rects[t.point_count][2] = w;
            t.rects[t.point_count][3] = h;
            t.point_count += 1;
        }
        else {
            // the trajectory is FULL: the oldest box is dropped.
            for (int i = 1; i < t.point_count; i++) {
                for (int k = 0; k < 4; k++) {
                    t.rects[i - 1][k] = t.rects[i][k];
                }
            }
            t.rects[t.point_count - 1][0] = x;
            t.rects[t.point_count - 1][1] = y;
            t.rects[t.point_count - 1][2] = w;
            t.rects[t.point_count - 1][3] = h;
        }
    }

    // -----------------------------------------------------------------------
    // the TRACKING of one group.
    // -----------------------------------------------------------------------
    bool vp_lean_tracker::track(const std::vector<int>& boxes,
                                std::vector<int>& ids,
                                uint64_t frame_key) {
        ids.assign(boxes.size() / 4, -1);

        const int det_num = static_cast<int>(ids.size());

        // -------------------------------------------------------------------
        // THE SAME PICTURE (the fan-out).
        // -------------------------------------------------------------------
        //
        // the three streams of a camera carry the SAME picture, and they
        // reach the tracker as three separate calls.  the SECOND and the
        // THIRD must NOT advance the state: the velocity would be corrected
        // three times with the same measurement, and the prediction would
        // fly away from an object that did not move.
        //
        // the ids of the FIRST call are REUSED, so the three streams of a
        // camera show the SAME ids (and a count counts a person ONCE).
        //
        // the ids are reused ONLY when the boxes are the same ones (the
        // detection of the same picture by the same model gives the same
        // boxes, up to the numerical noise): when they are not, the call is
        // treated as a new frame, because a DIFFERENT picture must advance
        // the tracker.
        if (frame_key != 0 && frame_key == m_last_frame_key &&
            !m_last_ids.empty() && boxes.size() == m_last_boxes.size()) {
            bool same = true;
            for (size_t i = 0; i < boxes.size(); i++) {
                // the tolerance is one pixel: the boxes are integers, and
                // the same picture gives the same integers.
                if (std::abs(boxes[i] - m_last_boxes[i]) > 1) {
                    same = false;
                    break;
                }
            }
            if (same) {
                ids = m_last_ids;
                m_trace = vp_trace();
                m_trace.detections = det_num;
                m_trace.matched = det_num;
                m_trace.duplicate_frame = 1;
                m_trace.alive = static_cast<int>(m_trackers.size());
                return true;
            }
        }

        // -------------------------------------------------------------------
        // THE GUARD: there is nothing to track.
        // -------------------------------------------------------------------
        //
        // it is the case that CRASHED the upstream version: the matrix of
        // the iou had zero rows and the solver read DistMatrix[0].size().
        // -------------------------------------------------------------------
        if (det_num <= 0) {
            // an EMPTY frame: the trackers AGE (they are not deleted yet),
            // and the ones that are too old are deleted.
            //
            // the prediction advances with the time that passed, like in
            // the normal path.
            const int64_t now = now_ms();
            const double elapsed_s = (m_last_call_ms > 0 && now > m_last_call_ms)
                ? (static_cast<double>(now - m_last_call_ms) / 1000.0)
                : 0.0;
            m_last_call_ms = now;
            for (auto& t : m_trackers) {
                predict(t, elapsed_s);
            }
            for (auto it = m_trackers.begin(); it != m_trackers.end();) {
                if (is_expired(*it, now)) {
                    it = m_trackers.erase(it);
                    m_deleted++;
                }
                else {
                    ++it;
                }
            }
            return false;
        }

        // -------------------------------------------------------------------
        // the detections that are TOO MANY are truncated.
        // -------------------------------------------------------------------
        //
        // the cost matrix is a fixed size array, and the number of the
        // detections of a frame is bounded by it.  a frame with more
        // detections than that is a pathological case (a scene with a
        // thousand of tiny objects), and it is truncated instead of
        // overflowing the array.
        // -------------------------------------------------------------------
        const int use_det = std::min(det_num,
                                     vp_lean_tracker_options::k_max_detections);

        // the trace of this call (the diagnostic of the churn).
        m_trace = vp_trace();
        m_trace.detections = det_num;

        // the wall clock of this frame: it is the age of the trackers.
        const int64_t now = now_ms();

        // the time since the LAST call of this group.
        //
        // it is the MEASURE of the irregularity of the detection: the
        // board detects a camera at two to seven frames per second, and
        // the interval changes with the load.  a tracker that predicts
        // with a FRAME and not with a TIME over-shoots when the interval
        // is long, and its prediction misses the object.
        if (m_last_call_ms > 0 && now > m_last_call_ms) {
            m_trace.dt_ms = now - m_last_call_ms;
            // the distribution: the maximum and the buckets (see the note of
            // the fields).  the mean alone cannot be read.
            if (m_trace.dt_ms > m_trace.dt_ms_max) {
                m_trace.dt_ms_max = m_trace.dt_ms;
            }
            const int64_t d = m_trace.dt_ms;
            const int bucket = (d <= 100) ? 0
                             : (d <= 500) ? 1
                             : (d <= 1000) ? 2
                             : (d <= 2000) ? 3
                             : 4;
            m_trace.dt_hist[bucket]++;
        }
        m_last_call_ms = now;

        // -------------------------------------------------------------------
        // 1. the PREDICTION of the trackers.
        // -------------------------------------------------------------------
        //
        // the state advances with the TIME that passed since the last call
        // of this group.
        //
        // it is THE fix of the over-shoot: the three calls of the fan-out
        // that carry the SAME picture have a time of zero between them,
        // and the prediction does not move at all.
        const double elapsed_s = (m_trace.dt_ms > 0)
            ? (static_cast<double>(m_trace.dt_ms) / 1000.0)
            : 0.0;
        for (auto& t : m_trackers) {
            predict(t, elapsed_s);
        }

        // -------------------------------------------------------------------
        // 2. the boxes of the PREDICTIONS.
        // -------------------------------------------------------------------
        //
        // the box of a prediction is the box of the state [cx, cy, s, r],
        // converted back to (x, y, width, height).  a tracker whose
        // prediction is DEGENERATE (a zero area, or a position that is not
        // a number) is not matched to anything: it must not create a
        // division by zero, and it must not take a detection away from a
        // tracker that can really take it.
        //
        // the arrays are FIXED SIZE and they are on the stack: there is no
        // allocation in the hot path.
        // -------------------------------------------------------------------
        constexpr int k_max = vp_lean_tracker_options::k_max_trackers;
        int pred_x[k_max];
        int pred_y[k_max];
        int pred_w[k_max];
        int pred_h[k_max];
        bool pred_valid[k_max];
        bool det_used[vp_lean_tracker_options::k_max_detections];
        // the BEST iou of every detection with ANY tracker (the diagnostic
        // of the refusals).
        double best_iou[vp_lean_tracker_options::k_max_detections];

        const int trk_num = std::min(static_cast<int>(m_trackers.size()), k_max);
        for (int i = 0; i < trk_num; i++) {
            pred_x[i] = 0;
            pred_y[i] = 0;
            pred_w[i] = 0;
            pred_h[i] = 0;
            pred_valid[i] = false;

            const auto& t = m_trackers[i];
            const double cx = t.state[0];
            const double cy = t.state[1];
            const double s = t.state[2];
            const double r = t.state[3];
            if (!std::isfinite(cx) || !std::isfinite(cy) ||
                !std::isfinite(s) || !std::isfinite(r)) {
                continue;
            }
            if (s <= 0.0 || r <= 0.0) {
                continue;
            }
            double w = std::sqrt(s * r);
            if (!std::isfinite(w) || w <= 0.0) {
                continue;
            }
            double h = s / w;
            if (!std::isfinite(h) || h <= 0.0) {
                continue;
            }
            double x = cx - w / 2.0;
            double y = cy - h / 2.0;
            if (x < 0.0 && cx > 0.0) {
                x = 0.0;
            }
            if (y < 0.0 && cy > 0.0) {
                y = 0.0;
            }
            pred_x[i] = static_cast<int>(x);
            pred_y[i] = static_cast<int>(y);
            pred_w[i] = static_cast<int>(w);
            pred_h[i] = static_cast<int>(h);
            pred_valid[i] = true;
        }

        // -------------------------------------------------------------------
        // 3. the MATRIX of the costs.
        // -------------------------------------------------------------------
        //
        // the cost is 1 - iou: the solver MINIMISES, and the iou must be
        // MAXIMISED.
        //
        // the matrix is FIXED SIZE and it is on the stack: no allocation.
        // -------------------------------------------------------------------
        static_assert(vp_lean_tracker_options::k_max_detections <= k_max,
                      "the cost matrix is square and the two limits must agree");
        // the cost of a pair that is NOT a candidate: it must be worse than
        // any real match (whose cost is at most 1.0) and worse than leaving
        // the detection unmatched, but it must stay FINITE (an infinite cell
        // breaks the potentials of the solver).
        static constexpr double k_forbidden_cost = 10.0;
        double cost[k_max * k_max];
        std::memset(cost, 0, sizeof(cost));

        for (int i = 0; i < trk_num; i++) {
            for (int j = 0; j < use_det; j++) {
                double c = 1.0;
                if (pred_valid[i]) {
                    const double v = iou(pred_x[i], pred_y[i], pred_w[i], pred_h[i],
                                         boxes[j * 4 + 0], boxes[j * 4 + 1],
                                         boxes[j * 4 + 2], boxes[j * 4 + 3]);
                    c = 1.0 - v;
                    // ------------------------------------------------------------------
                    // A PAIR THAT IS BELOW THE THRESHOLD IS NOT A CANDIDATE (the P0-2 fix).
                    // ------------------------------------------------------------------
                    //
                    // the solver MINIMISES the SUM of the costs, and it has no idea of what a
                    // threshold is: a pair with an iou of 0 has a cost of 1.0, which is a
                    // perfectly FINITE cost, so the solver happily assigns it when that keeps
                    // the total low.
                    //
                    // MEASURED ON THE BOARD (the trace of the refusals): the best iou of a
                    // refused detection with ANY tracker was 0.362 -- above the threshold of
                    // 0.3 -- and it was still refused, because the solver had given it to a
                    // tracker it did not overlap, while the tracker it DID overlap was given
                    // to another detection.  the threshold was then applied AFTERWARDS, to a
                    // pairing that was already the wrong one.
                    //
                    // the fix is to make the pair FORBIDDEN in the matrix, so that the solver
                    // never spends a detection on a tracker it cannot be the same object
                    // as: the cost is large enough to be worse than "unassigned", and a
                    // tracker with no candidate is simply left to the second stage.
                    if (v < vp_lean_tracker_options().iou_threshold) {
                        c = k_forbidden_cost;
                    }
                }
                cost[i * k_max + j] = c;
            }
        }

        // -------------------------------------------------------------------
        // 4. the ASSIGNMENT.
        // -------------------------------------------------------------------
        int assignment[k_max];
        for (int i = 0; i < k_max; i++) {
            assignment[i] = -1;
        }
        solve_assignment(cost, trk_num, use_det, k_max, assignment);

        // -------------------------------------------------------------------
        // 5. the MATCHES.
        // -------------------------------------------------------------------
        //
        // the assignment is the answer of the solver: it is used DIRECTLY.
        // the upstream version threw it away and matched the boxes again
        // with an iou > 0.8 (the defect D2): the ids were then lost when
        // the object moved fast, and the O(n^2) of the second pass was
        // pure waste.
        // -------------------------------------------------------------------
        for (int j = 0; j < use_det; j++) {
            det_used[j] = false;
        }

        // -------------------------------------------------------------------
        // the DIAGNOSTIC of the refusals.
        // -------------------------------------------------------------------
        //
        // for every detection, the BEST iou that it has with ANY tracker
        // (and not only with the one that the solver gave it).
        //
        // it is THE measurement that separates the two causes of a
        // refusal:
        //
        //   - a best iou that is just below the threshold: the association
        //     was RIGHT and the threshold is too strict;
        //   - a best iou that is nearly ZERO: the object moved too much
        //     between two detections, and the prediction does not
        //     compensate for the time that passed.
        //
        // the second case is the FATAL one at the low rate of the
        // detection of the board: a camera that is detected at two fps sees
        // a person that walked a metre between two detections, and the iou
        // of two boxes that do not overlap is ZERO.
        // -------------------------------------------------------------------
        for (int j = 0; j < use_det; j++) {
            double best = 0.0;
            for (int i = 0; i < trk_num; i++) {
                if (!pred_valid[i]) {
                    continue;
                }
                const double v = iou(pred_x[i], pred_y[i], pred_w[i], pred_h[i],
                                     boxes[j * 4 + 0], boxes[j * 4 + 1],
                                     boxes[j * 4 + 2], boxes[j * 4 + 3]);
                if (v > best) {
                    best = v;
                }
            }
            best_iou[j] = best;
        }

        for (int i = 0; i < trk_num; i++) {
            const int j = assignment[i];
            if (j < 0 || j >= use_det) {
                continue;
            }
            if (!pred_valid[i]) {
                // the prediction of this tracker was degenerate: it cannot
                // take a detection.
                continue;
            }
            // the threshold: a match that is WORSE than the threshold is
            // refused, and the detection starts a NEW tracker.
            const double v = iou(pred_x[i], pred_y[i], pred_w[i], pred_h[i],
                                 boxes[j * 4 + 0], boxes[j * 4 + 1],
                                 boxes[j * 4 + 2], boxes[j * 4 + 3]);
            if (v < defaults().iou_threshold) {
                // the association was REFUSED: the detection starts a NEW
                // object, and the id of the old one is lost.
                m_trace.refused++;
                if (best_iou[j] > m_trace.best_refused_iou) {
                    m_trace.best_refused_iou = best_iou[j];
                }
                // the SAME detection, but measured against the LAST BOX
                // that the trackers really saw (and not against their
                // prediction).
                //
                // it is THE DISCRIMINATOR between the two causes:
                //
                //   - a last iou that is HIGH and a prediction iou that is
                //     LOW: the association is right and the PREDICTION is
                //     wrong (the object moved too much for the constant
                //     velocity model, or the interval was too long);
                //   - a last iou that is LOW too: the object really is
                //     somewhere else, and a new id is CORRECT.
                const double last_v = iou(m_trackers[i].last_x, m_trackers[i].last_y,
                                          m_trackers[i].last_w, m_trackers[i].last_h,
                                          boxes[j * 4 + 0], boxes[j * 4 + 1],
                                          boxes[j * 4 + 2], boxes[j * 4 + 3]);
                if (last_v > m_trace.best_refused_last_iou) {
                    m_trace.best_refused_last_iou = last_v;
                }
                continue;
            }
            // the tracker that had MISSED a detection and that takes one
            // again gets its id BACK: the object changed its id in between.
            //
            // the value is read BEFORE the correction, because the
            // correction sets it back to zero.
            const bool was_missing = (m_trackers[i].time_since_update > 0);
            correct(m_trackers[i], boxes[j * 4 + 0], boxes[j * 4 + 1],
                    boxes[j * 4 + 2], boxes[j * 4 + 3], elapsed_s);
            ids[j] = m_trackers[i].id;
            det_used[j] = true;
            m_trace.matched++;
            if (best_iou[j] > m_trace.best_matched_iou) {
                m_trace.best_matched_iou = best_iou[j];
            }
            if (was_missing) {
                m_trace.recovered++;
            }
        }

        // -------------------------------------------------------------------
        // 5b. the SECOND STAGE: the REPAIR of the refusals.
        // -------------------------------------------------------------------
        //
        // the detections that the first stage refused, and the trackers
        // that the first stage did not take, are matched AGAIN, but the
        // comparison is made against the LAST BOX that the tracker really
        // SAW (and not against its prediction, which is the thing that was
        // wrong).
        //
        // WHY IT IS THE RIGHT REPAIR (and not a lower threshold):
        //
        // lowering the threshold of the first stage would compare a
        // detection with a PREDICTION that is known to be wrong: the
        // threshold would have to go down to zero to catch the cases, and
        // the two objects that are near each other would then be MERGED.
        //
        // the second stage compares with a MEASUREMENT (the last box), and
        // it only revives a tracker that was MISSING (that is a tracker
        // whose object was not seen in the last detection): the two
        // objects that are near each other are both alive and both
        // matched by the first stage, and the second stage does not touch
        // them.
        //
        // the tracker that is revived keeps its OWN id: the object does
        // not change its id, and the split never happens.
        //
        // THE MEASUREMENT OF THE BOARD: the refused detections have an iou
        // of 1.0 with the last box of their tracker, and an iou of only
        // 0.63 with its prediction.
        if (defaults().enable_stage2) {
            // the trackers that the first stage did not take.
            std::vector<int> free_trackers;
            free_trackers.reserve(trk_num);
            for (int i = 0; i < trk_num; i++) {
                if (assignment[i] < 0 || assignment[i] >= use_det ||
                    !pred_valid[i]) {
                    // the tracker was not matched by the first stage.
                    //
                    // it must also be a tracker that MISSED: a tracker
                    // whose object was seen in this very detection is
                    // alive, and it must not steal the detection of
                    // another object.
                    if (m_trackers[i].time_since_update > 0) {
                        free_trackers.push_back(i);
                    }
                }
            }
            if (!free_trackers.empty()) {
                // the greedy association of the second stage: the
                // detection and the tracker with the best iou win.
                //
                // it is greedy and not a solver, and that is DELIBERATE:
                // the second stage only repairs the rare refusals, and a
                // greedy pass is O(n x m) instead of O(n^3).
                std::vector<bool> trk_used(free_trackers.size(), false);
                for (int j = 0; j < use_det; j++) {
                    if (det_used[j]) {
                        continue;
                    }
                    double best = 0.0;
                    int best_k = -1;
                    for (size_t k = 0; k < free_trackers.size(); k++) {
                        if (trk_used[k]) {
                            continue;
                        }
                        const int i = free_trackers[k];
                        const double v = iou(m_trackers[i].last_x,
                                             m_trackers[i].last_y,
                                             m_trackers[i].last_w,
                                             m_trackers[i].last_h,
                                             boxes[j * 4 + 0],
                                             boxes[j * 4 + 1],
                                             boxes[j * 4 + 2],
                                             boxes[j * 4 + 3]);
                        if (v > best) {
                            best = v;
                            best_k = static_cast<int>(k);
                        }
                    }
                    if (best_k < 0 ||
                        best < defaults().stage2_iou_threshold) {
                        // no tracker can take this detection: it is a NEW
                        // object, and a new id is CORRECT.
                        continue;
                    }
                    trk_used[best_k] = true;
                    const int i = free_trackers[best_k];
                    correct(m_trackers[i], boxes[j * 4 + 0], boxes[j * 4 + 1],
                            boxes[j * 4 + 2], boxes[j * 4 + 3], elapsed_s);
                    ids[j] = m_trackers[i].id;
                    det_used[j] = true;
                    m_trace.matched++;
                    m_trace.stage2++;
                    if (best > m_trace.best_matched_iou) {
                        m_trace.best_matched_iou = best;
                    }
                }
            }
        }

        // -------------------------------------------------------------------
        // 6. the NEW trackers.
        // -------------------------------------------------------------------
        //
        // a detection that was not matched is a NEW object: it gets an id
        // of its own.
        // -------------------------------------------------------------------
        for (int j = 0; j < use_det; j++) {
            if (det_used[j]) {
                continue;
            }
            if (static_cast<int>(m_trackers.size()) >= k_max) {
                // the limit is reached: the OLDEST tracker is dropped, and
                // the drop is counted.
                m_deleted++;
                m_trackers.erase(m_trackers.begin());
            }
            vp_tracker_state t;
            // the id comes from the SHARED counter when the tracker belongs
            // to a pool: the ids of the objects of two cameras must never
            // collide.
            t.id = static_cast<int>(m_shared_id_counter != nullptr
                                        ? (*m_shared_id_counter)++
                                        : m_next_id++);
            t.hits = 1;
            t.hit_streak = 1;
            t.time_since_update = 0;
            t.age = 1;
            t.last_seen_ms = now_ms();

            const int x = boxes[j * 4 + 0];
            const int y = boxes[j * 4 + 1];
            const int w = boxes[j * 4 + 2];
            const int h = boxes[j * 4 + 3];

            // ----------------------------------------------------------------
            // the DUPLICATE: a new tracker is born next to a LIVE one.
            // ----------------------------------------------------------------
            //
            // the detection was not matched, but there IS a tracker that is
            // close to it (the best iou is not zero).  the old tracker is
            // NOT killed, and the two of them now compete for the same
            // object: the id FLIPS between them at every detection.
            //
            // this is the direct consequence of a refused association, and
            // it is the mechanism of the churn that the user sees.
            if (best_iou[j] > 0.0) {
                m_trace.duplicated++;
            }

            t.state[0] = static_cast<double>(x) + w / 2.0;
            t.state[1] = static_cast<double>(y) + h / 2.0;
            t.state[2] = static_cast<double>(w) * static_cast<double>(h);
            t.state[3] = (h > 0) ? (static_cast<double>(w) / static_cast<double>(h)) : 1.0;
            t.last_x = x;
            t.last_y = y;
            t.last_w = w;
            t.last_h = h;
            t.rects[0][0] = x;
            t.rects[0][1] = y;
            t.rects[0][2] = w;
            t.rects[0][3] = h;
            t.point_count = 1;

            m_trackers.push_back(t);
            ids[j] = t.id;
        }

        // -------------------------------------------------------------------
        // 7. the DELETION of the trackers that are too old.
        // -------------------------------------------------------------------
        //
        // the upstream version checked the iterator AFTER it was
        // incremented, so a dead tracker was NEVER deleted: the list grew
        // without bound (the defect D1).
        // -------------------------------------------------------------------
        for (auto it = m_trackers.begin(); it != m_trackers.end();) {
            if (is_expired(*it, now)) {
                it = m_trackers.erase(it);
                m_deleted++;
                m_trace.expired++;
            }
            else {
                ++it;
            }
        }

        // the trace of this call.
        m_trace.alive = static_cast<int>(m_trackers.size());
        m_trace.ids = ids;

        // -------------------------------------------------------------------
        // the MEMORY of the last frame.
        // -------------------------------------------------------------------
        //
        // it is what makes the second and the third stream of the fan-out
        // reuse the ids of the first one, without advancing the state.
        m_last_frame_key = frame_key;
        m_last_ids = ids;
        m_last_boxes = boxes;

        return true;
    }

    // -----------------------------------------------------------------------
    // the EXPIRATION of a tracker.
    // -----------------------------------------------------------------------
    bool vp_lean_tracker::is_expired(const vp_tracker_state& t, int64_t now) const {
        // -------------------------------------------------------------------
        // THE AGE IS ONE BUDGET, EXPRESSED IN THE UNIT OF THE TIME (the P0-3 fix).
        // -------------------------------------------------------------------
        //
        // the two bounds below are a FRAME count (max_age) and a WALL CLOCK
        // (max_age_ms), and they do not measure the same thing at all:
        //
        //   MEASURED ON THE BOARD: one frame WITH A DETECTION of a camera
        //   every 2197 ms, while the tracker is CALLED tens of times per
        //   second (the empty frames and the twins of the fan-out age the
        //   trackers too).
        //
        // the frame count is then exhausted in a few MILLISECONDS of stream
        // time, and the wall clock in a few detections: an object is deleted
        // in the middle of its life either way, and its next detection
        // starts a NEW object with a NEW id (the trace: 141 expirations for
        // 152 creations, a stability of 77%).
        //
        // the wall clock is therefore the ONLY budget when a rate is known:
        // it is the honest measure of the life of an object, whatever the
        // rate of the calls is.  the frame count stays for a stream that has
        // no clock at all.
        // -------------------------------------------------------------------
        int64_t max_age_frames = defaults().max_age;
        int64_t max_age_ms = defaults().max_age_ms;
        if (m_trace.dt_ms > 0 && max_age_ms > 0) {
            // the grace must span SEVERAL detections: a tracker that is kept
            // for less than a couple of them is deleted on the first miss.
            const int64_t interval_budget = m_trace.dt_ms * 5;
            if (interval_budget > max_age_ms) {
                max_age_ms = interval_budget;
            }

            // ------------------------------------------------------------------
            // THE FRAME COUNT IS NOT A SECOND BUDGET (the P0-6 fix).
            // ------------------------------------------------------------------
            //
            // time_since_update counts CALLS, and a call is made for EVERY
            // frame of the stream -- including the frames that carry NO
            // detection (the early path of track() ages every tracker too)
            // and the twins of the fan-out.
            //
            // MEASURED ON THE BOARD: the node calls the tracker tens of times
            // per second, while a frame WITH a detection of this camera comes
            // every 2197 ms.  a frame bound of 2 (which is 5000 ms / 2197 ms)
            // is therefore exhausted in a couple of calls, i.e. in a few
            // MILLISECONDS of stream time: every object was deleted long
            // before the next detection of it could come, and its next
            // detection started a NEW object (the trace: 141 expirations for
            // 152 creations, and a stability of 77%).
            //
            // the wall clock is the only honest budget when the rate of the
            // calls is not the rate of the detections.  the frame count stays
            // as the bound of a stream that has no clock (max_age_ms == 0),
            // which the condition above already excludes.
            return (t.last_seen_ms > 0 && now > t.last_seen_ms)
                ? ((now - t.last_seen_ms) > max_age_ms)
                : false;
        }
        if (t.time_since_update > max_age_frames) {
            return true;
        }
        // the wall clock: the tracker that was not seen for too long is
        // gone, whatever the rate of the detection was.
        //
        // the tracker that was NEVER seen (a new one) is never expired.
        if (t.last_seen_ms > 0 && now > t.last_seen_ms) {
            if ((now - t.last_seen_ms) > max_age_ms) {
                return true;
            }
        }
        return false;
    }

    // -----------------------------------------------------------------------
    // the TRAJECTORY of a tracker.
    // -----------------------------------------------------------------------
    void vp_lean_tracker::track_rects(int id,
                                      std::vector<std::array<int, 4>>& rects) const {
        rects.clear();
        for (const auto& t : m_trackers) {
            if (t.id != id) {
                continue;
            }
            for (int i = 0; i < t.point_count; i++) {
                rects.push_back({t.rects[i][0], t.rects[i][1],
                                 t.rects[i][2], t.rects[i][3]});
            }
            break;
        }
    }

    int vp_lean_tracker::tracker_count() const {
        return static_cast<int>(m_trackers.size());
    }

    int64_t vp_lean_tracker::id_counter() const {
        // when the counter is SHARED, the number of the ids of this tracker
        // is not known by the tracker alone: the shared counter is the sum
        // of the counters of all the groups.
        return m_shared_id_counter != nullptr ? *m_shared_id_counter : m_next_id;
    }

    int vp_lean_tracker::deleted_count() const {
        return m_deleted;
    }

    // -----------------------------------------------------------------------
    // vp_lean_tracker_pool
    // -----------------------------------------------------------------------
    vp_lean_tracker_pool::vp_lean_tracker_pool() = default;

    vp_lean_tracker_pool::~vp_lean_tracker_pool() {
        for (auto& g : m_groups) {
            delete g.second;
        }
        m_groups.clear();
    }

    // -----------------------------------------------------------------------
    // vp_lean_tracker_pool::check_single_writer
    // -----------------------------------------------------------------------
    void vp_lean_tracker_pool::check_single_writer(const char* where) {
        const std::thread::id self = std::this_thread::get_id();
        if (!m_writer_established) {
            // the FIRST call establishes the owner.
            m_writer_thread = self;
            m_writer_established = true;
            return;
        }
        if (self == m_writer_thread) {
            return;
        }
        // ------------------------------------------------------------------
        // THE VIOLATION.
        // ------------------------------------------------------------------
        //
        // the message names the owner and the violator: the fix is to call
        // track() from the thread of the owner (the decode loop of the node
        // of the detection), or to give the pool a lock if that is not
        // possible.
        std::ostringstream message;
        message << "vp_lean_tracker_pool: the SINGLE WRITER constraint is "
                << "VIOLATED in " << where << ": the pool is written by the "
                << "thread " << self << ", but it is owned by the thread "
                << m_writer_thread << ". the tracker has NO mutex, and the "
                << "state (the groups and the counter of the ids) would be "
                << "corrupted: the ids would jump and the count would be "
                << "wrong, with no crash and no log line. the caller must "
                << "call track() from the thread that owns the pool (the "
                << "decode loop of vp_batch_infer_node), or the pool must "
                << "be given a lock.";
        throw std::runtime_error(message.str());
    }

    void vp_lean_tracker_pool::track(int group,
                                     const std::vector<int>& boxes,
                                     std::vector<int>& ids,
                                     uint64_t frame_key) {
        // the SINGLE WRITER is checked on EVERY call: the constraint is
        // the one that keeps the tracker lockless, and it must be
        // enforced, not documented.
        check_single_writer("vp_lean_tracker_pool::track");

        // the group is found, or it is created.
        vp_lean_tracker* tracker = nullptr;
        for (auto& g : m_groups) {
            if (g.first == group) {
                tracker = g.second;
                break;
            }
        }
        if (tracker == nullptr) {
            tracker = new vp_lean_tracker();
            // the counter of the ids is SHARED: the ids of the objects of
            // two cameras must never collide.
            tracker->set_id_counter(&m_shared_id_counter);
            m_groups.emplace_back(group, tracker);
        }
        tracker->track(boxes, ids, frame_key);
    }

    void vp_lean_tracker_pool::track_rects(int group, int id,
                                           std::vector<std::array<int, 4>>& rects) const {
        rects.clear();
        for (const auto& g : m_groups) {
            if (g.first == group) {
                g.second->track_rects(id, rects);
                return;
            }
        }
    }

    const vp_lean_tracker::vp_trace* vp_lean_tracker_pool::trace_of(int group) const {
        for (const auto& g : m_groups) {
            if (g.first == group) {
                return &g.second->last_trace();
            }
        }
        return nullptr;
    }

    int vp_lean_tracker_pool::group_count() const {
        return static_cast<int>(m_groups.size());
    }

    int64_t vp_lean_tracker_pool::total_id_count() const {
        // the counter is SHARED: it is already the sum over all the groups,
        // and adding the counters of the groups would count every id
        // twice.
        return m_shared_id_counter;
    }

} // namespace vp_nodes
