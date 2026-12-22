#include "vp/nodes/vp_core_gate.h"

#include <chrono>

#include "vp/utils/logger/vp_logger.h"
#include "vp/utils/vp_utils.h"

namespace vp_nodes {

    // -------------------------------------------------------------------
    // the state of the gate.
    // -------------------------------------------------------------------
    bool vp_core_gate::can_run() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return m_open;
    }

    bool vp_core_gate::is_open() const {
        return can_run();
    }

    // -------------------------------------------------------------------
    // the wait.
    // -------------------------------------------------------------------
    //
    // it blocks on the condition variable: the thread that waits here does
    // NOT consume any cpu.
    //
    // this matters a lot: a detector that waited on the SESSION of the npu
    // would spin, and the spinning of the caller of the vendor provider
    // costs a whole core of the host (the measurement of the FINDINGS:
    // "HOST 核数 = 并发 session 数 (EP caller 纯自旋)").
    //
    // THE STOP IS HONORED:
    //
    // a wait without a timeout is UNBOUNDED: if the gate is closed by a
    // borrower that never gives it back, the thread that waits here would
    // stay blocked FOREVER, and the process could not be stopped: the
    // destructor of the node joins the thread, and the join would never
    // return.
    //
    // it is the defect F12 of the test matrix.
    // -------------------------------------------------------------------
    bool vp_core_gate::wait_open(int timeout_ms) {
        std::unique_lock<std::mutex> lock(m_mutex);
        if (timeout_ms < 0) {
            m_cv.wait(lock, [this]() { return m_open || m_stopped; });
            return m_open;
        }
        return m_cv.wait_for(lock, std::chrono::milliseconds(timeout_ms),
                             [this]() { return m_open || m_stopped; });
    }

    // -------------------------------------------------------------------
    // the borrow.
    // -------------------------------------------------------------------
    //
    // the CLOSE and the OPEN are the two ends of a borrow. the duration of
    // the borrow is measured here, under the lock, so that the duty cycle
    // cannot lie.
    //
    // THE BORROWS ARE REFERENCE COUNTED:
    //
    // several borrowers can share the SAME gate (two vlms, or a vlm and a
    // "rare" model). the gate stays closed until the LAST of them gives
    // the cores back.
    //
    // WHY A BINARY FLAG IS WRONG:
    //
    // with a binary flag, the first borrower that releases the gate opens
    // it, while the other borrowers are STILL running: the detectors
    // resume their submissions on cores that are in use, and the two
    // models fight for them. the exclusivity that the gate exists to
    // guarantee is then lost, and it is lost SILENTLY (no error, no log).
    //
    // the counter also makes the METRIC exact: the borrow_count is the
    // number of the borrows, and it must be the number of the close/open
    // PAIRS. with a binary flag, the second close of a nested borrow was
    // not counted at all, and the counter reported fewer borrows than the
    // application made.
    void vp_core_gate::close() {
        std::lock_guard<std::mutex> guard(m_mutex);
        if (m_stopped) {
            // the gate is STOPPED: it must not be closed again. a borrower
            // that borrows the cores after the stop would close a gate that
            // nobody will ever open, and the detectors would wait forever.
            //
            // the depth is NOT incremented either: the borrow did not
            // happen, and the matching open() must not decrement it.
            return;
        }
        if (m_open) {
            // the FIRST borrower: the borrow starts now.
            m_close_count++;
            m_borrow_count++;
            // the clock of the borrow starts now.
            m_closed_at = std::chrono::steady_clock::now();
        }
        else {
            // a NESTED borrower: the gate is already closed, and it stays
            // closed until this borrower gives the cores back too.
            //
            // the borrow_count is incremented here as well: it is the
            // number of the borrows, not the number of the periods during
            // which the gate was closed.
            m_borrow_count++;
        }
        m_borrow_depth++;
        m_open = false;
    }

    // -------------------------------------------------------------------
    // the BORROW with a priority (the gap G-18).
    // -------------------------------------------------------------------
    //
    // it is the close() of the gate, and the priority of the borrower is
    // given to the gate at the same time: the gate is the arbiter of the
    // cores, and it must know the standing of the borrower that holds
    // them.
    //
    // THE CHECK OF THE ADMISSION IS DONE BY THE CALLER (may_admit):
    //
    // the caller must ask BEFORE it closes the gate, because the check
    // and the close must be ATOMIC: a borrower that checks, is preempted,
    // and then closes the gate would take the cores in spite of a holder
    // of a higher priority.
    //
    // the priority is the HIGHEST one of the borrowers that hold the gate:
    // a borrower of a high priority that joins a borrow of a low priority
    // raises the standing of the holder.
    void vp_core_gate::close_with_priority(int priority) {
        std::lock_guard<std::mutex> guard(m_mutex);
        if (priority > m_priority) {
            m_priority = priority;
        }
        close_locked();
    }

    void vp_core_gate::close_locked() {
        if (m_stopped) {
            return;
        }
        if (m_open) {
            m_close_count++;
            m_borrow_count++;
            m_closed_at = std::chrono::steady_clock::now();
        }
        else {
            m_borrow_count++;
        }
        m_borrow_depth++;
        m_open = false;
    }
    void vp_core_gate::open() {
        open_internal(false);
    }

    // the gate is opened because the DEADLINE of the lease is over.
    //
    // it is the failure mode of the bounded lease: the borrower did not
    // give the cores back in time, and the detectors must not be stopped
    // any longer.
    //
    // it is counted apart, because a borrow that is cut by its deadline is
    // a DEFECT of the borrower, and the operator must see it.
    void vp_core_gate::open_expired() {
        open_internal(true);
    }

    void vp_core_gate::open_internal(bool expired) {
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            if (m_stopped) {
                // the gate is STOPPED: it is open, and it stays open. the
                // borrows are not counted any more: the close() that
                // follows a stop does not increment the depth, so the
                // open() must not decrement it either.
                //
                // the waiters are woken up below, whatever the state of the
                // borrows.
                m_open = true;
            }
            else if (m_borrow_depth > 0) {
                // one borrower gives the cores back: the gate stays closed
                // while the other borrowers are still running.
                m_borrow_depth--;
                if (m_borrow_depth > 0) {
                    // the other borrowers are LEGITIMATE: they are running
                    // and they need the cores. the gate must stay closed
                    // for them, and their own leases are bounded too, so
                    // the depth drains on its own.
                    if (expired) {
                        // the borrow that was cut is counted apart: it is
                        // a DEFECT of the borrower and the operator must
                        // see it.
                        m_expired_borrows++;
                    }
                    return;
                }
            }
            if (!m_open) {
                // the borrow is over: its duration is accumulated.
                const auto now = std::chrono::steady_clock::now();
                const int64_t us = std::chrono::duration_cast<std::chrono::microseconds>(
                    now - m_closed_at).count();
                if (us > 0) {
                    m_closed_us += us;
                }
                m_closed_at = std::chrono::steady_clock::time_point{};
                if (expired) {
                    m_expired_borrows++;
                }
            }
            // the gate is OPEN: nobody holds the cores any more, and the
            // standing of the borrowers is reset to the default. the next
            // borrower starts from zero, and the priority that was
            // declared for the borrowers of the LAST borrow does not
            // arbitrate the next one (the gap G-18: the arbitration must
            // be about the borrowers that are ACTUALLY contending).
            if (m_borrow_depth == 0) {
                m_priority = 0;
            }
            m_open = true;
        }
        // the waiters are woken up: they are the detectors that were
        // blocked, they must resume their work.
        m_cv.notify_all();
    }

    int vp_core_gate::borrow_depth() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return m_borrow_depth;
    }

    // -------------------------------------------------------------------
    // the ADMISSION of a borrower (the core level arbitration).
    // -------------------------------------------------------------------
    //
    // THE RULE:
    //
    //   - the gate is OPEN: everybody may take the cores. the admission
    //     succeeds.
    //   - the gate is CLOSED and nobody holds it: the admission succeeds
    //     (the gate is about to be closed by this very borrower).
    //   - the gate is CLOSED and a holder has a priority HIGHER than the
    //     one of the borrower: the admission is REFUSED, and the borrower
    //     must wait.
    //   - the gate is CLOSED and the holder has the SAME priority: the
    //     admission succeeds (the reference counted borrow: the two
    //     borrowers share the cores, and the gate is opened when the LAST
    //     of them gives them back). this is the historical behaviour.
    //   - the gate is CLOSED and the holder has a LOWER priority: the
    //     admission succeeds: the higher priority borrower takes the cores
    //     at once, and the previous holder is asked to give them back at
    //     its next release (the lease of the holder is BOUNDED, so the
    //     cores always come back).
    //
    // WHY A HIGHER PRIORITY MAY STEAL THE CORES:
    //
    // the priority is a POLICY of the deployment, and a policy that is
    // never enforced is a policy that does not exist. the alternative (the
    // borrower waits for the holder) would make the priority an
    // "eventually" and not a "now": a safety model that must answer in
    // 200 ms cannot wait for a background analysis.
    //
    // WHY IT IS SAFE:
    //
    // the cores are not really owned by the holder: the affinity is a
    // PERMISSION and not a LOCK (a session that does not submit uses no
    // npu core, measured). so the holder keeps running on its cores until
    // it releases them, and the new holder takes its turn. the npu is
    // shared, and the sum of the throughputs is conserved.
    bool vp_core_gate::may_admit(int borrower_priority) const {
        std::lock_guard<std::mutex> guard(m_mutex);
        if (m_open || m_borrow_depth == 0) {
            // nobody holds the cores: the borrower may take them.
            return true;
        }
        // the holder has a HIGHER priority: the borrower must wait.
        return borrower_priority >= m_priority;
    }

    // -------------------------------------------------------------------
    // the WAIT for the admission.
    // -------------------------------------------------------------------
    //
    // it waits on the CONDITION VARIABLE of the gate: a wait that spins
    // would cost a whole core of the host.
    //
    // the predicate is the admission itself: the borrower may take the
    // cores when the gate is open, when nobody holds them, or when the
    // holder has a priority that is not higher than its own.
    //
    // the wait is BOUNDED: a borrower of a low priority must not wait
    // forever for a holder of a high priority. the deadline of the lease
    // of the holder forces the cores back, and the wait returns then.
    int vp_core_gate::wait_for_admission(int borrower_priority, int timeout_ms) {
        const auto begin = std::chrono::steady_clock::now();
        std::unique_lock<std::mutex> lock(m_mutex);
        const auto admitted = [this, borrower_priority]() {
            if (m_open || m_borrow_depth == 0) {
                return true;
            }
            return borrower_priority >= m_priority;
        };
        if (timeout_ms < 0) {
            m_cv.wait(lock, admitted);
        }
        else {
            const bool ok = m_cv.wait_for(lock,
                                          std::chrono::milliseconds(timeout_ms),
                                          admitted);
            if (!ok) {
                // the wait was INTERRUPTED: the borrower must not take the
                // cores, because a holder of a higher priority still has
                // them.
                //
                // the refusal is COUNTED: it is the measurement of the core
                // level arbitration.
                m_refused_by_priority++;
                return -1;
            }
        }
        const int64_t waited = std::chrono::duration_cast<std::chrono::milliseconds>(
            std::chrono::steady_clock::now() - begin).count();
        return static_cast<int>(waited);
    }

    // -------------------------------------------------------------------
    // the STOP of the gate.
    // -------------------------------------------------------------------
    //
    // it wakes up the waiters and it opens the gate, whatever the state of
    // the borrows: a borrower that hangs must not stop the detectors
    // FOREVER, and the process must be able to exit.
    //
    // it is the defect F12 of the test matrix.
    // -------------------------------------------------------------------
    void vp_core_gate::stop() {
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            m_stopped = true;
            // the gate is FORCED open: the waiters are released, and the
            // detectors resume their submissions.
            //
            // the depth is NOT reset: the borrowers that are still running
            // will give the cores back, and their open() will find the
            // depth back to zero. the reset here would make their open()
            // close the gate again.
            if (!m_open) {
                const auto now = std::chrono::steady_clock::now();
                const int64_t us = std::chrono::duration_cast<std::chrono::microseconds>(
                    now - m_closed_at).count();
                if (us > 0) {
                    m_closed_us += us;
                }
                m_closed_at = std::chrono::steady_clock::time_point{};
            }
            m_open = true;
        }
        // the waiters are woken up: they are the detectors that were
        // blocked, they must resume their work.
        m_cv.notify_all();
    }

    // -------------------------------------------------------------------
    // the BOUNDED LEASE.
    // -------------------------------------------------------------------
    //
    // it is the TIME SLICE of the P2: the exclusive borrow of the cores
    // has a maximum duration.
    //
    // WHY IT IS NOT A PLAIN RAII:
    //
    // the plain lease of vp_vlm_node gives the cores back when the
    // borrower is done. it is correct when the borrower is well behaved,
    // and it is CATASTROPHIC when it is not: a model that hangs (a
    // deadlock in the provider, a thread that is killed, an exception
    // that is swallowed) leaves the gate closed, and the detectors of the
    // product are stopped FOREVER.
    //
    // the bounded lease makes the failure mode BOUNDED: the worst case is
    // that the detectors lose max_ms of throughput, and then they run
    // again.
    //
    // WHY IT IS THE RIGHT ALGORITHM AND NOT THE FINE GRAINED SLICING:
    //
    // the affinity of the cores is fixed at the creation of a session, and
    // a session that does not submit uses no core (measured). so the cores
    // of the detectors and the cores of the vlm CANNOT be separated at
    // run time: the only thing the framework can do is to decide WHO
    // SUBMITS.
    //
    // the fine grained slicing (the detectors keep the cores the vlm does
    // not use) would need the two sessions to have DISJOINT masks, and the
    // masks are fixed. the only way to have disjoint masks is to create
    // the sessions with disjoint masks, and that means that the cores of
    // the vlm are IDLE while it is idle: the measurement shows that a
    // detector on 4 cores runs at 9.7 ms/frame and on 8 cores at 6.1
    // ms/frame, so the static partition costs 37% of the throughput of
    // the detectors for nothing.
    //
    // so the EXCLUSIVE borrow with a BOUNDED duration is the correct
    // algorithm, and the duty cycle is the metric that tells whether the
    // product tolerates it.
    // -------------------------------------------------------------------
    // the lease, WITHOUT a priority.
    // -------------------------------------------------------------------
    vp_core_gate::vp_bounded_lease::vp_bounded_lease(vp_core_gate_ptr gate, int max_ms):
        m_gate(std::move(gate)) {
        if (m_gate == nullptr) {
            return;
        }
        m_gate->close();
        m_held = true;
        start_watchdog(max_ms);
    }

    // -------------------------------------------------------------------
    // the lease, WITH the priority of the borrower.
    // -------------------------------------------------------------------
    //
    // it closes the gate with close_with_priority(): the STANDING of the
    // borrower is then known by the gate, and the arbitration of the cores
    // (the gap G-18) is not blind.
    //
    // it closes the gate EXACTLY ONCE: the caller must NOT close it
    // itself, or the depth of the borrows would be counted twice, and the
    // gate would stay closed after the lease gave it back.
    vp_core_gate::vp_bounded_lease::vp_bounded_lease(vp_core_gate_ptr gate, int max_ms,
                                                      int priority):
        m_gate(std::move(gate)) {
        if (m_gate == nullptr) {
            return;
        }
        m_gate->close_with_priority(priority);
        m_held = true;
        start_watchdog(max_ms);
    }

    // -------------------------------------------------------------------
    // the WATCHDOG of the lease.
    // -------------------------------------------------------------------
    //
    // it gives the gate back when the deadline is over.
    //
    // it is a THREAD and not a timer of the gate: the gate must not own a
    // thread (it is a shared object of the process, and it must not keep a
    // thread alive when nobody borrows the cores).
    //
    // the thread waits on a condition variable with a timeout: it wakes up
    // either when the lease is destroyed (the normal case) or when the
    // deadline is over (the failure case). it costs NOTHING while the lease
    // lives.
    void vp_core_gate::vp_bounded_lease::start_watchdog(int max_ms) {
        // a lease without a deadline is a plain lease: it is the behaviour
        // of the historical code.
        if (max_ms <= 0) {
            return;
        }
        std::shared_ptr<std::atomic<bool>> done = std::make_shared<std::atomic<bool>>(false);
        std::shared_ptr<std::atomic<bool>> released = std::make_shared<std::atomic<bool>>(false);
        std::shared_ptr<std::condition_variable> cv = std::make_shared<std::condition_variable>();
        std::shared_ptr<std::mutex> mutex = std::make_shared<std::mutex>();
        m_watchdog_state = std::make_shared<vp_lease_watchdog_state>();
        m_watchdog_state->done = done;
        m_watchdog_state->released = released;
        m_watchdog_state->cv = cv;
        m_watchdog_state->mutex = mutex;

        auto state = m_watchdog_state;
        auto gate_ref = m_gate;
        const auto begin = std::chrono::steady_clock::now();
        m_watchdog = std::thread([state, gate_ref, begin, max_ms]() {
            std::unique_lock<std::mutex> lock(*state->mutex);
            const bool released_normally = state->cv->wait_for(
                lock, std::chrono::milliseconds(max_ms),
                [state]() { return state->done->load(); });
            if (released_normally) {
                // the lease was destroyed before the deadline: it gave the
                // gate back itself.
                return;
            }
            // the deadline is over and the borrower did not give the cores
            // back: the gate is opened, the detectors resume.
            lock.unlock();
            // the release is IDEMPOTENT: the destructor of the lease may
            // have released the gate in the meantime (it wins the race
            // against the watchdog, because it joins the thread first).
            if (!state->released->exchange(true)) {
                gate_ref->open_expired();
            }
        });
    }

    vp_core_gate::vp_bounded_lease::~vp_bounded_lease() {
        if (m_watchdog_state) {
            // the watchdog is woken up: it must not open the gate AFTER the
            // lease gave it back (the gate would be closed for nothing).
            std::lock_guard<std::mutex> guard(*m_watchdog_state->mutex);
            m_watchdog_state->done->store(true);
            m_watchdog_state->cv->notify_all();
        }
        if (m_watchdog.joinable()) {
            m_watchdog.join();
        }
        if (m_held && m_gate != nullptr) {
            // the gate is opened HERE, and the watchdog is stopped: the
            // gate is given back exactly once.
            //
            // the ORDER matters: the watchdog is stopped first, otherwise
            // it could open the gate a second time after a new borrow.
            //
            // the "released" flag makes the release idempotent: the
            // watchdog may have released the gate already (the deadline
            // was over), and the reference counting of the gate must not
            // see TWO releases for ONE borrow.
            //
            // when there is NO watchdog (a lease without a deadline), the
            // release is always the one of the destructor.
            bool should_release = true;
            if (m_watchdog_state) {
                bool expected = false;
                should_release = m_watchdog_state->released->compare_exchange_strong(
                    expected, true);
            }
            if (should_release) {
                m_gate->open();
            }
            m_held = false;
        }
    }

    // -------------------------------------------------------------------
    // the in-flight work.
    // -------------------------------------------------------------------
    //
    // try_begin_submit() is the ATOMIC version of "can I submit? and
    // register that I am submitting".
    //
    // it is the only safe way to submit: a detector that checks the gate
    // and is preempted before it registers its submission would let the
    // borrower start its run on cores that are about to be used.
    bool vp_core_gate::try_begin_submit() {
        std::lock_guard<std::mutex> guard(m_mutex);
        if (!m_open) {
            // the submission is REFUSED: it is the price of the borrow.
            //
            // the counter is what tells whether the borrows are stealing
            // the throughput of the detectors: a detector that waits for
            // the gate is a detector that does not work.
            m_refused_submissions++;
            return false;
        }
        m_in_flight++;
        // the counter of the submissions is incremented HERE, under the lock
        // of the gate: it cannot lie about when the work was given to the
        // npu.
        m_submissions++;
        m_accepted_submissions++;
        return true;
    }

    void vp_core_gate::note_submit_end() {
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            if (m_in_flight > 0) {
                m_in_flight--;
            }
        }
        // a borrower that waits for the idle state must be woken up.
        m_cv.notify_all();
    }

    int vp_core_gate::in_flight() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return m_in_flight;
    }

    // -------------------------------------------------------------------
    // the wait for the idle state: the requirement N2.
    // -------------------------------------------------------------------
    //
    // "the vlm waits for the inferences that are running on its cores to
    //  finish before it runs".
    //
    // the work that is already in the queue of the provider CANNOT be
    // cancelled: it will be executed. the wait is therefore done BEFORE the
    // submission, so that the borrower never queues its work next to a work
    // that is still running.
    bool vp_core_gate::wait_idle(int timeout_ms) {
        const auto begin = std::chrono::steady_clock::now();
        std::unique_lock<std::mutex> lock(m_mutex);
        const bool idle = m_cv.wait_for(lock, std::chrono::milliseconds(timeout_ms),
                                        [this]() { return m_in_flight == 0; });
        // the cost of the exclusivity: the time the borrower waited for
        // the work that was already running.
        //
        // it is the price of the borrow, and it is the number that says
        // whether the borrow is worth it: a borrower that waits long for
        // the cores is a borrower that steals a lot.
        m_borrower_wait_us += std::chrono::duration_cast<std::chrono::microseconds>(
            std::chrono::steady_clock::now() - begin).count();
        return idle;
    }

    // -------------------------------------------------------------------
    // the duty cycle.
    // -------------------------------------------------------------------
    vp_core_gate::vp_duty_cycle vp_core_gate::duty_cycle() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return duty_cycle_unlocked();
    }

    double vp_core_gate::duty_ratio() const {
        const auto cycle = duty_cycle();
        const int64_t total = cycle.closed_us + cycle.open_us;
        if (total <= 0) {
            return 0.0;
        }
        return static_cast<double>(cycle.closed_us) / static_cast<double>(total);
    }

    // -------------------------------------------------------------------
    // the report.
    // -------------------------------------------------------------------
    std::string vp_core_gate::report() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        const auto cycle = duty_cycle_unlocked();
        const int64_t total_us = cycle.closed_us + cycle.open_us;
        const double ratio = (total_us > 0)
            ? (100.0 * static_cast<double>(cycle.closed_us) /
               static_cast<double>(total_us))
            : 0.0;
        return vp_utils::string_format(
            "  the core gate: %s%s, %d submission(s) in flight, closed %d time(s)\n"
            "    the duty cycle: %.1f%% closed (%lld ms closed, %lld ms open), "
            "%lld borrow(s), %lld refused submission(s), %lld accepted\n"
            "    the cost of the exclusivity: %lld ms of waiting for the idle state",
            m_open ? "open" : "CLOSED", m_stopped ? " (STOPPED)" : "",
            m_in_flight, m_close_count,
            ratio,
            (long long)(cycle.closed_us / 1000), (long long)(cycle.open_us / 1000),
            (long long)cycle.borrow_count, (long long)cycle.refused_submissions,
            (long long)cycle.accepted_submissions,
            (long long)(cycle.borrower_wait_us / 1000));
    }

    // the duty cycle, without taking the lock again: it is called by
    // report(), which already holds it.
    vp_core_gate::vp_duty_cycle vp_core_gate::duty_cycle_unlocked() const {
        vp_duty_cycle result;
        result.closed_us = m_closed_us;
        result.borrow_count = m_borrow_count;
        result.expired_borrows = m_expired_borrows;
        result.refused_submissions = m_refused_submissions;
        result.accepted_submissions = m_accepted_submissions;
        result.borrower_wait_us = m_borrower_wait_us;

        const auto now = std::chrono::steady_clock::now();
        if (!m_open && m_closed_at != std::chrono::steady_clock::time_point{}) {
            result.closed_us += std::chrono::duration_cast<std::chrono::microseconds>(
                now - m_closed_at).count();
        }
        const int64_t total = std::chrono::duration_cast<std::chrono::microseconds>(
            now - m_started_at).count();
        result.open_us = (total > result.closed_us) ? (total - result.closed_us) : 0;
        return result;
    }
}
