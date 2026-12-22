#pragma once

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstdint>
#include <memory>
#include <mutex>
#include <string>
#include <thread>

/*
* ############################################################################
* vp_core_gate.h
*
* the GATE of the npu cores: the mechanism that lets a model that runs from
* time to time (a vlm) take the cores of the models that run continuously
* (the detectors), and give them back when it is done.
*
* ############################################################################
* WHY:
*
* the affinity of the cores of the vendor provider is a property of the
* SESSION, and it is fixed at the creation of the session. a session cannot
* be told "your cores are borrowed now, stop working".
*
* the measurement that changed the design (see the scripts/ folder of this
* repository, the probes vp_probe_shared_core and vp_probe_core_overlap):
*
*   two sessions with the SAME mask, only ONE of them running:
*
*       mode 0: one session, 4 cores, running       : HOST 1.00, AI 3.83
*       mode 1: two sessions, same 4 cores, one idle : HOST 1.00, AI 3.81
*
*   => a session that does not submit any work uses NO npu core and NO host
*      core. the affinity is a PERMISSION, not a LOCK.
*
* and the second measurement:
*
*   two sessions with OVERLAPPING masks, running at the same time:
*
*       A on 8 cores, B on 4 of them : wall = 22.4 ms, A = 22.5, B = 22.6
*       A on 4 cores, B on 4 others   : wall = 15.8 ms, A = 16.0, B = 16.1
*
*   => the sessions that share cores FIGHT for them, the ones that do not
*      share cores run in PARALLEL.
*
* THE CONSEQUENCE:
*
* the solution is NOT to move the cores around (the affinity is fixed, and
* recreating a session costs 500 ms), and it is NOT to reserve the cores of
* the vlm for good (they would be wasted while the vlm is idle).
*
* the solution is to OVERLAP the masks and to decide at the FRAMEWORK level
* who submits the work:
*
*   - the detectors keep their full mask (all the cores of the npu): the
*     cores are never wasted, they are used by the detectors all the time.
*   - the vlm keeps its own mask (a subset of the cores): its session is
*     RESIDENT, it is never recreated (the "hot start").
*   - a GATE tells the detectors to stop submitting while the vlm runs.
*
* the gate is therefore the mechanism that turns the "overlap" into a real
* exclusivity, without ever touching a session.
*
* ############################################################################
*/
namespace vp_nodes {

    // the shared pointer of a gate: the vlm holds it to close it, the
    // detectors hold it to obey it.
    //
    // it is declared BEFORE the class, because the class uses it (the
    // lease takes a gate).
    class vp_core_gate;
    using vp_core_gate_ptr = std::shared_ptr<vp_core_gate>;

    // the gate of the cores of the npu.
    //
    // it is shared: the vlm holds it to close it, the detectors hold it to
    // obey it.
    class vp_core_gate {
    public:
        vp_core_gate() :
            m_started_at(std::chrono::steady_clock::now()) {
        }
        ~vp_core_gate() = default;

        vp_core_gate(const vp_core_gate&) = delete;
        vp_core_gate& operator=(const vp_core_gate&) = delete;

        // ----------------------------------------------------------------
        // the state of the gate.
        // ----------------------------------------------------------------

        // true when the work may be submitted.
        //
        // it is the answer to "can I run now?". a detector that gets a
        // false MUST NOT submit anything to the npu.
        bool can_run() const;

        // true when the gate is open (nobody borrows the cores).
        bool is_open() const;

        // ----------------------------------------------------------------
        // the wait.
        // ----------------------------------------------------------------

        // wait until the gate is open.
        //
        // it blocks on the CONDITION VARIABLE of the gate, and it does NOT
        // burn any cpu: a detector that waits here must not spin, the
        // spinning of a caller of the provider costs a WHOLE CORE of the
        // host (measured: the caller of the vendor provider spins with
        // voluntary_ctxt_switches = 0).
        //
        // it returns false when the wait was interrupted by a stop.
        bool wait_open(int timeout_ms = -1);

        // ----------------------------------------------------------------
        // the BORROW.
        // ----------------------------------------------------------------

        // ----------------------------------------------------------------
        // the PRIORITY of the borrowers (the gap G-18).
        // ----------------------------------------------------------------
        //
        // THE PROBLEM IT SOLVES:
        //
        // the gate is a BINARY flag: it is either open (the detectors may
        // submit) or closed (a borrower holds the cores). the borrowers
        // themselves are NOT ordered: a model that runs from time to time
        // and a model that runs from time to time have the SAME standing,
        // and the one that borrows SECOND waits exactly as long as the one
        // that borrows first.
        //
        // WHY IT MATTERS:
        //
        // the cores of the npu are the scarce resource, and the models
        // that compete for them are not equivalent: a safety model that
        // must answer in 200 ms cannot wait for a background analysis that
        // takes its time. the priority of the borrowers is what decides
        // who goes FIRST.
        //
        // IT IS A PRIORITY AND NOT A LOCK:
        //
        // the priority does NOT reserve the cores: the cores are still
        // used by the detectors all the time (a session that does not
        // submit uses no npu core, measured). the priority only decides
        // the ORDER of the borrowers when they CONTEND for the cores.
        //
        // THE DEFAULT IS ZERO:
        //
        // a borrower that does not declare a priority has the DEFAULT
        // priority (0), and the historical behaviour is kept: the
        // reference counted borrow, the gate closed until the LAST
        // borrower gives the cores back.
        // ----------------------------------------------------------------

        // declare the priority of a borrower.
        //
        // the priority is a property of the BORROWER (the model), and it
        // is declared when the borrower takes the cores.
        //
        // it is kept in the gate because the gate is the ARBITER of the
        // cores: the arbitration happens here, and the arbiter must know
        // the standing of the borrowers.
        void set_priority(int priority) {
            std::lock_guard<std::mutex> guard(m_mutex);
            m_priority = priority;
        }

        // the priority of the borrower that holds the cores.
        int priority() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_priority;
        }

        // ----------------------------------------------------------------
        // the BORROW with a priority.
        // ----------------------------------------------------------------
        //
        // it is close(), and the priority of the borrower is given to the
        // gate at the same time.
        //
        // THE CHECK OF THE ADMISSION IS DONE BY THE CALLER (may_admit),
        // BEFORE it calls this method: the check and the close must be
        // atomic, and a borrower that checked, was preempted, and then
        // closed the gate would take the cores in spite of a holder of a
        // higher priority.
        void close_with_priority(int priority);

        // close the gate: the borrowers stop submitting.
        //
        // it is called by the vlm before it runs, and it is paired with
        // open().
        //
        // WHY THE CLOSE IS NOT THE SAME AS THE "BORROW" OF A LEASE:
        //
        // the lease of vp_vlm_node closes the gate, it waits for the work
        // that is in flight, it runs the vision encoder, and it opens the
        // gate again. the gate is therefore closed for the WHOLE duration
        // of the borrow.
        //
        // that duration is bounded by the lease itself (see the lease of
        // this class): a borrower that hangs (a model that never returns)
        // would otherwise stop the detectors FOREVER, and a product whose
        // detectors are stopped is a product that sees nothing.
        //
        // IT IS REFERENCE COUNTED:
        //
        // several borrowers can share the SAME gate (two vlms that watch
        // different sets of cameras, or a vlm and a "rare" model): the
        // gate is closed until the LAST of them gives the cores back.
        //
        // WHY IT MATTERS:
        //
        // a binary flag is wrong for the shared gate: the first borrower
        // that releases it would OPEN it while the other borrowers are
        // still running, and the detectors would resume their submissions
        // on cores that are in use. the two models would then fight for
        // the cores, and the exclusivity that the gate is there to
        // guarantee would be lost.
        //
        // it is the same reason the borrow_count is incremented on EVERY
        // close: it is the number of the borrows, and it must be the
        // number of the close/open PAIRS.
        void close();

        // open the gate: the borrowers resume.
        //
        // it only opens the gate when the LAST borrower gave the cores
        // back (the borrows are reference counted).
        void open();

        // open the gate because the DEADLINE of the borrow is over.
        //
        // it is the failure mode of the bounded lease: the borrower did
        // not give the cores back in time, and the detectors must not be
        // stopped any longer.
        //
        // it is counted apart: a borrow that is cut by its deadline is a
        // DEFECT of the borrower, and the operator must see it.
        //
        // it FORCES the gate open, whatever the other borrowers: a
        // borrower that hangs must not stop the detectors FOREVER.
        void open_expired();

        // ----------------------------------------------------------------
        // the STOP of the gate.
        // ----------------------------------------------------------------
        //
        // it wakes up the threads that wait for the gate, and it makes the
        // gate OPEN: the detectors resume, whatever the state of the
        // borrows.
        //
        // WHY IT EXISTS:
        //
        // the wait of a detector is unbounded (see wait_open). if the gate
        // is closed by a borrower that never gives the cores back, the
        // detectors would wait FOREVER, and the process could not be
        // stopped: the destructor of the node joins its worker thread, and
        // the join would never return.
        //
        // the owner of the gate must call it before it destroys the nodes
        // that obey it.
        //
        // it is the defect F12 of the test matrix.
        void stop();

        // the number of the borrows that are currently held (the borrowers
        // that have not given the cores back yet).
        //
        // it is 0 when the gate is open.
        int borrow_depth() const;

        // ----------------------------------------------------------------
        // the ADMISSION of a borrower (the core level arbitration).
        // ----------------------------------------------------------------
        //
        // it is the answer to "may THIS borrower take the cores now?".
        //
        // the borrowers that hold the cores are ORDERED by their priority:
        // a borrower whose priority is HIGHER than the priority of the
        // current holder may take the cores immediately (the previous
        // holder is asked to give them back at its next release), and a
        // borrower whose priority is LOWER must WAIT.
        //
        // WHY THE WAIT IS BOUNDED:
        //
        // a borrower of a low priority must not wait FOREVER: the holder
        // may be a model that runs from time to time, and it may be busy
        // for a long time. the wait is therefore bounded by the deadline
        // of the lease of the holder (see vp_bounded_lease), and the
        // deadline FORCES the cores back (open_expired).
        //
        // IT IS THE ANSWER TO THE GAP G-18:
        //
        // before this method, the gate was a binary flag and the order of
        // the borrowers was the order in which they happened to ask. the
        // core level priority is now EXPLICIT, and it is enforced at the
        // only place where the cores are handed out.
        bool may_admit(int borrower_priority) const;

        // ----------------------------------------------------------------
        // the WAIT for the admission.
        // ----------------------------------------------------------------
        //
        // it waits until the borrower may take the cores, and it returns
        // the number of the milliseconds it waited (0 when it did not
        // wait).
        //
        // IT DOES NOT BURN ANY CPU:
        //
        // the wait is on the CONDITION VARIABLE of the gate. a wait that
        // spins would cost a whole core of the host (the caller of the
        // vendor provider spins, and the spinning burns a core).
        //
        // THE WAIT IS BOUNDED:
        //
        // the holder of the cores is a model that runs from time to time,
        // and its borrow is bounded (the lease forces the cores back when
        // its deadline is over). the wait is bounded by the same kind of
        // deadline, so a borrower of a low priority cannot wait forever.
        //
        // it returns -1 when the wait was INTERRUPTED by a stop.
        int wait_for_admission(int borrower_priority, int timeout_ms);

        // the number of the borrowers that were REFUSED because a holder
        // of a higher priority had the cores.
        //
        // it is the MEASUREMENT of the core level arbitration: a value of
        // zero means that the priority never had to arbitrate (there was
        // no contention).
        int64_t refused_by_priority() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_refused_by_priority;
        }

        // ----------------------------------------------------------------
        // the LEASE.
        // ----------------------------------------------------------------
        //
        // it is the object that holds the gate closed for a BOUNDED time.
        //
        // WHY IT EXISTS:
        //
        // the gate is a mechanism of exclusion: while it is closed, the
        // detectors do not submit anything. the exclusion is only correct
        // while the borrower really needs the cores. a borrower that
        // crashes, or that is killed, leaves the gate closed, and the
        // detectors are stopped until the process dies.
        //
        // the lease bounds the duration of the exclusion: when the deadline
        // is over, the gate is opened even if the borrower did not give it
        // back.
        //
        // it is the "TIME SLICE" of the P2: the exclusive borrow of the
        // cores has a maximum duration, and the detectors are never
        // stopped for longer than that.
        class vp_bounded_lease {
        public:
            vp_bounded_lease(vp_core_gate_ptr gate, int max_ms);

            // the SAME lease, with the PRIORITY of the borrower.
            //
            // WHY IT EXISTS:
            //
            // the plain lease closes the gate with close(), and the
            // priority of the borrower cannot be given: the arbitration of
            // the cores (the gap G-18) would then be blind.
            //
            // a borrower that has a priority MUST use this constructor:
            // it closes the gate with close_with_priority(), and the
            // STANDING of the borrower is known by the gate.
            //
            // it closes the gate EXACTLY ONCE, exactly like the plain
            // lease: the caller must NOT close it itself.
            vp_bounded_lease(vp_core_gate_ptr gate, int max_ms, int priority);

            ~vp_bounded_lease();

            vp_bounded_lease(const vp_bounded_lease&) = delete;
            vp_bounded_lease& operator=(const vp_bounded_lease&) = delete;

            // true when the lease holds the gate.
            bool held() const {
                return m_held;
            }

            // true when the lease gave the gate back because its deadline
            // was over (the borrower was too slow).
            bool expired() const {
                return m_expired;
            }

            // the number of the milliseconds the lease held the gate.
            int64_t held_ms() const {
                return m_held_ms;
            }

        private:
            // start the WATCHDOG of the lease: it gives the gate back when
            // the deadline is over.
            void start_watchdog(int max_ms);

            vp_core_gate_ptr m_gate;
            bool m_held = false;
            bool m_expired = false;
            int64_t m_held_ms = 0;

            // the state of the watchdog: it is SHARED with the thread of
            // the watchdog, and it is released with the lease.
            //
            // the "released" flag makes the RELEASE IDEMPOTENT: the
            // watchdog and the destructor can both fire (the deadline is
            // over, and the lease is destroyed at the same moment), and the
            // gate must be given back EXACTLY ONCE.
            //
            // it is REQUIRED by the reference counting of the gate: a
            // double release would decrement the depth twice, and the gate
            // would open while another borrower was still running.
            struct vp_lease_watchdog_state {
                std::shared_ptr<std::atomic<bool>> done;
                std::shared_ptr<std::atomic<bool>> released;
                std::shared_ptr<std::condition_variable> cv;
                std::shared_ptr<std::mutex> mutex;
            };
            std::shared_ptr<vp_lease_watchdog_state> m_watchdog_state;

            // the watchdog: it gives the gate back when the deadline of
            // the lease is over.
            std::thread m_watchdog;
    };

        // ----------------------------------------------------------------
        // the DUTY CYCLE.
        // ----------------------------------------------------------------
        //
        // it is the METRIC of the P2: the question "what is the price of
        // the borrow?" is answered by the ratio of the time the gate was
        // closed over the total time.
        //
        // the DETECTORS' duty cycle is the ratio of the time they were
        // ALLOWED to submit over the total time. it is the number that
        // tells whether the borrows are stealing the throughput of the
        // product.
        struct vp_duty_cycle {
            // the total time the gate was closed, in microseconds.
            int64_t closed_us = 0;
            // the total time the gate was open, in microseconds.
            int64_t open_us = 0;
            // the number of the borrows.
            int64_t borrow_count = 0;
            // the number of the borrows that were CUT by the deadline.
            int64_t expired_borrows = 0;
            // the number of the submissions that were REFUSED because the
            // gate was closed.
            int64_t refused_submissions = 0;
            // the number of the submissions that were accepted.
            int64_t accepted_submissions = 0;
            // the time the borrowers waited for the idle state, in
            // microseconds (the cost of the exclusivity).
            int64_t borrower_wait_us = 0;
        };

        // the duty cycle of the gate.
        vp_duty_cycle duty_cycle() const;

        // the ratio of the time the gate was closed over the total time.
        //
        // it is the answer to "how much of the npu does the vlm take?".
        //
        // IT IS THE NUMBER THAT DECIDES WHETHER THE TIME SLICE IS
        // WORTH IT:
        //
        //   - a duty cycle below 25% means that the detectors lose less
        //     than a quarter of their throughput: the exclusive borrow is
        //     acceptable and the fine grained slicing would only add
        //     complexity,
        //   - a duty cycle above 50% means that the exclusive borrow costs
        //     more than half of the throughput of the detectors: the time
        //     slice (the detectors keep the cores they do not need) is
        //     REQUIRED.
        double duty_ratio() const;

        // ----------------------------------------------------------------
        // the in-flight work.
        // ----------------------------------------------------------------
        //
        // the requirement N2 is: "the vlm waits for the inferences that are
        // running on its cores to finish before it runs".
        //
        // the ep does NOT allow a work item to be cancelled: once the work
        // is in the queue of the provider, it WILL be executed. the wait is
        // therefore done at the framework level: the borrower registers
        // that it is about to submit, the gate knows how many submissions
        // are in flight, and the borrower waits for them to be over.
        //
        // the counter is incremented by the detector right before it calls
        // the session, and decremented right after.
        //
        // try_begin_submit() is the ATOMIC version of the check and of the
        // increment: it is the only safe way to submit.
        //
        // WHY IT MATTERS:
        //
        // a detector that checks the gate, sees that it is open, and is
        // preempted BEFORE it increments the counter: the borrower sees an
        // idle gate, it starts its own run, and the two fight for the
        // cores. the check and the increment must be done under the SAME
        // lock as the close of the gate.
        //
        // it returns false when the gate is closed: the caller must NOT
        // submit.
        bool try_begin_submit();

        // the end of a submission.
        void note_submit_end();

        // the number of the submissions that are in flight.
        int in_flight() const;

        // ----------------------------------------------------------------
        // the number of the SUBMISSIONS.
        // ----------------------------------------------------------------
        //
        // it is incremented INSIDE try_begin_submit(), under the lock of
        // the gate: it is the exact moment when the work was given to the
        // npu.
        //
        // WHY IT MUST BE HERE AND NOT IN THE NODE:
        //
        // a node that checks the gate, is preempted, and increments its own
        // counter later would report a submission that happened while the
        // cores were borrowed. the counter of the gate is incremented under
        // the SAME lock as the close: it cannot lie.
        int64_t submission_count() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_submissions;
        }

        // wait until no submission is in flight.
        //
        // it is what the borrower calls before it runs: it is the
        // implementation of the requirement N2.
        //
        // it returns false when the timeout is over.
        bool wait_idle(int timeout_ms = 5000);

        // ----------------------------------------------------------------
        // the report.
        // ----------------------------------------------------------------
        std::string report() const;

    private:
        // open the gate, and say whether it is the deadline that did it.
        void open_internal(bool expired);

        // the close of the gate, WITHOUT taking the lock: it is called by
        // close_with_priority(), which holds the lock already.
        void close_locked();

        // the duty cycle, without taking the lock: it is called by
        // report(), which already holds it.
        vp_duty_cycle duty_cycle_unlocked() const;

        // the state of the gate.
        //
        // m_open is false when a borrower holds the cores.
        //
        // m_in_flight is the number of the submissions that are running:
        // a borrower waits for it to be zero before it takes the cores.
        mutable std::mutex m_mutex;
        std::condition_variable m_cv;

        bool m_open = true;

        // ----------------------------------------------------------------
        // the STOP of the gate.
        // ----------------------------------------------------------------
        //
        // it is set when the owner of the gate is destroyed: the threads
        // that wait for it must be woken up, whatever the state of the
        // borrows.
        //
        // WHY IT EXISTS:
        //
        // a wait without a timeout is unbounded. a borrower that never
        // gives the cores back (a crash, a kill, a leak of the reference
        // count) leaves the gate closed, and the detectors wait FOREVER:
        // the destructor of the node joins its worker, and the join never
        // returns. the process then hangs on exit.
        //
        // it is the defect F12 of the test matrix.
        // ----------------------------------------------------------------
        bool m_stopped = false;

        // the number of the submissions that are in flight.
        int m_in_flight = 0;

        // the number of the times the gate was closed.
        int m_close_count = 0;

        // ----------------------------------------------------------------
        // the DEPTH of the borrows.
        // ----------------------------------------------------------------
        //
        // it is the number of the borrowers that have not given the cores
        // back yet.
        //
        // it is NOT the number of the borrows (that is m_borrow_count): it
        // is the number of the borrows that are CURRENTLY HELD. the gate
        // is closed while it is not zero.
        //
        // it is what makes the shared gate correct: several borrowers can
        // hold the same gate, and it is opened when the LAST of them
        // releases it.
        int m_borrow_depth = 0;

        // ----------------------------------------------------------------
        // the PRIORITY of the borrowers (the gap G-18).
        // ----------------------------------------------------------------
        //
        // it is the standing of the CURRENT holder of the cores: the
        // HIGHEST priority of the borrowers that hold the gate right now.
        //
        // it is the arbitration of the cores: a borrower whose priority is
        // LOWER than this one must wait, and a borrower whose priority is
        // HIGHER takes the cores at once (see may_admit()).
        int m_priority = 0;

        // the number of the borrowers that were REFUSED because the holder
        // of the cores had a HIGHER priority.
        //
        // it is the MEASUREMENT of the core level arbitration: it counts the
        // times the priority actually decided something (a value of zero
        // means that there was never any contention).
        int64_t m_refused_by_priority = 0;

        // the total number of the submissions that were given to the npu
        // while the gate was open.
        //
        // it is incremented under the lock of the gate, together with the
        // registration of the in-flight work: it is the exact moment when
        // the work was given to the npu.
        int64_t m_submissions = 0;

        // ----------------------------------------------------------------
        // the METRICS of the duty cycle.
        // ----------------------------------------------------------------
        //
        // they are the answer to the question of the P2: "what is the
        // price of the borrow?".
        //
        // they are kept under the same lock as the state of the gate, so
        // that they cannot lie about the moments of the borrows.
        //
        // the closed time is measured with the steady clock, from the close
        // to the open. it is the sum of the durations of the borrows.
        // the total time the gate was closed, in microseconds.
        //
        // it is accumulated under the lock of the gate, at the end of each
        // borrow.
        int64_t m_closed_us = 0;
        int64_t m_borrow_count = 0;
        int64_t m_expired_borrows = 0;
        int64_t m_refused_submissions = 0;
        int64_t m_accepted_submissions = 0;
        int64_t m_borrower_wait_us = 0;

        // the moment the gate was closed the last time.
        //
        // it is ZERO when the gate is open: the closed time is only
        // accumulated when the gate is opened again.
        std::chrono::steady_clock::time_point m_closed_at =
            std::chrono::steady_clock::time_point{};

        // the moment the gate was created: the open time is the total
        // time minus the closed time.
        std::chrono::steady_clock::time_point m_started_at;
    };
}
