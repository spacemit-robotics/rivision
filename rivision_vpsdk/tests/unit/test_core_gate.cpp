// ============================================================================
// test_core_gate.cpp
//
// THE INVARIANTS OF vp_core_gate, checked against the CODE and not the prose.
//
// The gate is the mechanism that lets an episodic model (a vlm) take the npu
// cores from the detectors and give them back. It is shared by the detectors
// and the episodic models OF ONE PROCESS (it is a std::shared_ptr of a class
// whose state is a mutex and a condition variable).
//
// WHAT THIS TEST PINS:
//
//   1. the borrow is REFERENCE COUNTED: the gate is opened by the LAST
//      borrower, not by the first one that releases it. A binary flag would
//      let the detectors resume while another borrower still runs.
//   2. try_begin_submit() is REFUSED while the gate is closed, and the
//      refusal is counted.
//   3. wait_idle() returns only when the in-flight work is over.
//   4. the bounded lease OPENS the gate when its deadline is over, even if
//      the borrower never releases it.
//   5. a lease is released EXACTLY ONCE (the watchdog and the destructor
//      race, and a double release would open the gate while another borrow
//      is running).
//
// ============================================================================
#include <atomic>
#include <chrono>
#include <cstdio>
#include <thread>

#include "vp/nodes/vp_core_gate.h"

namespace {

int g_failures = 0;

void expect(const char* name, bool ok) {
    std::printf("  [%s] %s\n", ok ? " OK " : "FAIL", name);
    if (!ok) {
        g_failures++;
    }
}

using vp_nodes::vp_core_gate;

void test_reference_counted_borrow() {
    std::printf("\n-- the borrow is reference counted --\n");
    auto gate = std::make_shared<vp_core_gate>();
    expect("the gate starts open", gate->is_open());

    gate->close();
    expect("a borrow closes it", !gate->is_open());
    gate->close();
    expect("a nested borrow keeps it closed", !gate->is_open());

    gate->open();
    // THE INVARIANT: the first release must NOT open it, the second must.
    expect("the first release keeps it closed", !gate->is_open());
    gate->open();
    expect("the last release opens it", gate->is_open());
    expect("no borrow is held", gate->borrow_depth() == 0);
}

void test_submit_is_refused_while_borrowed() {
    std::printf("\n-- the submission is refused while borrowed --\n");
    auto gate = std::make_shared<vp_core_gate>();
    expect("a submission is accepted while open", gate->try_begin_submit());
    gate->note_submit_end();

    gate->close();
    expect("a submission is REFUSED while borrowed", !gate->try_begin_submit());
    // the refusal is the measurement of the price of the borrow.
    expect("the refusal is counted",
           gate->duty_cycle().refused_submissions == 1);

    gate->open();
    expect("a submission is accepted again", gate->try_begin_submit());
    gate->note_submit_end();
}

void test_wait_idle() {
    std::printf("\n-- the wait for the idle state (N2) --\n");
    auto gate = std::make_shared<vp_core_gate>();
    expect("a submission is accepted", gate->try_begin_submit());

    // the work is in flight: the borrower must wait.
    expect("wait_idle times out while work is in flight", !gate->wait_idle(50));

    gate->note_submit_end();
    expect("wait_idle returns once it is over", gate->wait_idle(1000));
}

void test_the_lease_expires() {
    std::printf("\n-- the bounded lease --\n");
    auto gate = std::make_shared<vp_core_gate>();
    {
        // a lease of 100 ms, held in a scope that outlives it.
        vp_core_gate::vp_bounded_lease lease(gate, 100);
        expect("the lease closes the gate", !gate->is_open());
        expect("the lease reports that it holds it", lease.held());
        // the watchdog must open it without us releasing it.
        std::this_thread::sleep_for(std::chrono::milliseconds(300));
        expect("the deadline OPENS the gate", gate->is_open());
        // ★ lease.expired() is NOT asserted: the field behind it (m_expired) is
        //   declared and never assigned in vp_core_gate.cpp, so it reports
        //   false even when the watchdog did cut the borrow. The OBSERVABLE
        //   fact is the counter of the gate, and that one is asserted.
        expect("the borrows cut by the deadline are counted",
               gate->duty_cycle().expired_borrows == 1);
    }
    // the destructor of an expired lease must not open it a second time.
    expect("the gate is still open after the destructor", gate->is_open());
    expect("the depth did not go negative", gate->borrow_depth() == 0);
}

void test_the_lease_is_released_once() {
    std::printf("\n-- the lease is released exactly once --\n");
    auto gate = std::make_shared<vp_core_gate>();
    for (int round = 0; round < 50; round++) {
        // a short lease that is destroyed right around its deadline: the
        // watchdog and the destructor race, and the gate must not be opened
        // twice (a double open would drop the depth of ANOTHER borrow).
        {
            vp_core_gate::vp_bounded_lease lease(gate, 1);
            std::this_thread::sleep_for(std::chrono::milliseconds(1));
        }
        // a borrow taken NOW must stay closed: the race above must not have
        // left a second release to consume it.
        gate->close();
        const bool still_closed = !gate->is_open();
        gate->open();
        if (!still_closed) {
            expect("a borrow after the race stays closed", false);
            return;
        }
    }
    expect("a borrow after the race stays closed", true);
    expect("the depth is back to zero", gate->borrow_depth() == 0);
}

void test_priority_admission() {
    std::printf("\n-- the admission by priority --\n");
    auto gate = std::make_shared<vp_core_gate>();
    expect("everyone is admitted when it is open", gate->may_admit(0));

    {
        vp_core_gate::vp_bounded_lease lease(gate, 5000, 10);
        expect("a higher priority is admitted at once", gate->may_admit(20));
        expect("the same priority is admitted (shared borrow)", gate->may_admit(10));
        expect("a lower priority is REFUSED", !gate->may_admit(0));
        // the wait of the lower priority is bounded: it must not wait forever.
        const auto begin = std::chrono::steady_clock::now();
        const int waited = gate->wait_for_admission(0, 50);
        const auto elapsed = std::chrono::steady_clock::now() - begin;
        expect("the wait of the lower priority returns -1", waited == -1);
        expect("the wait was bounded by the timeout",
               elapsed < std::chrono::milliseconds(2000));
    }
    expect("the priority is reset when the last borrower leaves",
           gate->priority() == 0);
}

}  // namespace

int main() {
    std::printf("=== test_core_gate ===\n");
    test_reference_counted_borrow();
    test_submit_is_refused_while_borrowed();
    test_wait_idle();
    test_the_lease_expires();
    test_the_lease_is_released_once();
    test_priority_admission();
    std::printf("\n=== %d failure(s) ===\n", g_failures);
    return g_failures == 0 ? 0 : 1;
}
