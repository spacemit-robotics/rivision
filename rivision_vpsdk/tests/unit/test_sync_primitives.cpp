// ---------------------------------------------------------------------------
// test_sync_primitives.cpp -- the unit tests of the synchronisation
// primitives of the sdk.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// the pipeline is a set of THREADS that hand the pictures to each other,
// and a defect in a primitive is a defect that shows up as a DEADLOCK or
// as a LOSS of a picture, under the load, in production, and never in a
// test that runs once.
//
// the tests below cover:
//
//   - the bounded queue: the drop of the oldest item when it is full (the
//     policy that keeps the latency bounded), the counting of the drops,
//     the close that wakes the consumer up, and the predicate that keeps
//     the control items,
//   - the gate: the open and the close, and the wake up of EVERY waiter,
//   - the semaphore: the accounting of the permits.
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include <atomic>
#include <chrono>
#include <string>
#include <thread>
#include <vector>

#include "vp/utils/vp_bounded_queue.h"
#include "vp/utils/vp_gate.h"
#include "vp/utils/vp_semaphore.h"

using vp_utils::vp_bounded_queue;
using vp_utils::vp_gate;

// ---------------------------------------------------------------------------
// the bounded queue.
// ---------------------------------------------------------------------------

TEST(BoundedQueue, PushAndPop) {
    vp_bounded_queue<int> queue;

    EXPECT_FALSE(queue.push(1));
    EXPECT_FALSE(queue.push(2));
    EXPECT_EQ(queue.size(), 2u);

    int value = 0;
    ASSERT_TRUE(queue.try_pop(value));
    EXPECT_EQ(value, 1);
    ASSERT_TRUE(queue.try_pop(value));
    EXPECT_EQ(value, 2);
    EXPECT_FALSE(queue.try_pop(value));
}

TEST(BoundedQueue, TheOldestIsDroppedWhenTheQueueIsFull) {
    vp_bounded_queue<int> queue(2);

    EXPECT_FALSE(queue.push(1));
    EXPECT_FALSE(queue.push(2));
    // the queue is full: the oldest is dropped to make room.
    EXPECT_TRUE(queue.push(3));
    EXPECT_EQ(queue.size(), 2u);
    EXPECT_EQ(queue.dropped_count(), 1u);

    int value = 0;
    ASSERT_TRUE(queue.try_pop(value));
    EXPECT_EQ(value, 2);
    ASSERT_TRUE(queue.try_pop(value));
    EXPECT_EQ(value, 3);
}

TEST(BoundedQueue, TheDropCountIsResettable) {
    vp_bounded_queue<int> queue(1);

    queue.push(1);
    queue.push(2);
    EXPECT_EQ(queue.dropped_count(), 1u);

    EXPECT_EQ(queue.reset_dropped_count(), 1u);
    EXPECT_EQ(queue.dropped_count(), 0u);
}

TEST(BoundedQueue, TheItemsThePredicateRejectsAreKept) {
    // the control metas must survive the drop: they carry the life cycle
    // of the pipeline, and losing one hangs the pipeline.
    //
    // the policy is "drop the OLDEST DROPPABLE item": the queue scans the
    // items from the front and it drops the first one that the predicate
    // accepts.  the control metas are therefore never the ones that go.
    vp_bounded_queue<std::string> queue(2);
    queue.set_drop_predicate([](const std::string& item) { return item != "control"; });

    queue.push("control");
    queue.push("frame1");
    // the queue is full: the oldest DROPPABLE item ("frame1") goes, and
    // the control meta stays.
    EXPECT_TRUE(queue.push("frame2"));
    EXPECT_EQ(queue.size(), 2u);
    EXPECT_EQ(queue.dropped_count(), 1u);

    // the control meta is still there.
    bool found_control = false;
    std::string item;
    while (queue.try_pop(item)) {
        if (item == "control") {
            found_control = true;
        }
    }
    EXPECT_TRUE(found_control);
}

TEST(BoundedQueue, AQueueOfOnlyControlItemsGrowsInsteadOfDroppingThem) {
    // the extreme case: EVERY item is a control meta.  the queue must
    // GROW rather than lose a life cycle message: a bounded queue that
    // drops the control metas hangs the pipeline.
    vp_bounded_queue<std::string> queue(2);
    queue.set_drop_predicate([](const std::string&) { return false; });

    queue.push("control1");
    queue.push("control2");
    queue.push("control3");

    EXPECT_EQ(queue.size(), 3u);
    EXPECT_EQ(queue.dropped_count(), 0u);
}

TEST(BoundedQueue, CloseWakesTheConsumerUp) {
    vp_bounded_queue<int> queue;

    std::atomic<bool> returned{false};
    std::thread consumer([&queue, &returned] {
        int value = 0;
        const bool ok = queue.wait_pop(value);
        EXPECT_FALSE(ok);
        returned = true;
    });

    // give the consumer the time to block.
    std::this_thread::sleep_for(std::chrono::milliseconds(50));
    EXPECT_FALSE(returned.load());

    queue.close();
    consumer.join();
    EXPECT_TRUE(returned.load());
}

TEST(BoundedQueue, WaitPopReturnsTheItemWhenThereIsOne) {
    vp_bounded_queue<int> queue;
    queue.push(42);

    int value = 0;
    ASSERT_TRUE(queue.wait_pop(value));
    EXPECT_EQ(value, 42);
}

TEST(BoundedQueue, DropAllButLastKeepsTheFreshest) {
    vp_bounded_queue<int> queue(10);
    queue.push(1);
    queue.push(2);
    queue.push(3);

    EXPECT_EQ(queue.drop_all_but_last(), 2u);
    EXPECT_EQ(queue.size(), 1u);

    int value = 0;
    ASSERT_TRUE(queue.try_pop(value));
    EXPECT_EQ(value, 3);
}

TEST(BoundedQueue, DropAllButLastOnAnEmptyQueueIsHarmless) {
    vp_bounded_queue<int> queue;
    EXPECT_EQ(queue.drop_all_but_last(), 0u);
}

// ---------------------------------------------------------------------------
// the gate.
// ---------------------------------------------------------------------------

TEST(Gate, KnockBlocksUntilTheGateIsOpen) {
    vp_gate gate;

    std::atomic<bool> passed{false};
    std::thread waiter([&gate, &passed] {
        gate.knock();
        passed = true;
    });

    std::this_thread::sleep_for(std::chrono::milliseconds(50));
    EXPECT_FALSE(passed.load());

    gate.open();
    waiter.join();
    EXPECT_TRUE(passed.load());
}

TEST(Gate, KnockReturnsImmediatelyWhenTheGateIsOpen) {
    vp_gate gate;
    gate.open();
    EXPECT_TRUE(gate.is_open());

    // it must not block.
    gate.knock();
}

TEST(Gate, CloseBlocksTheGateAgain) {
    vp_gate gate;
    gate.open();
    gate.close();
    EXPECT_FALSE(gate.is_open());

    std::atomic<bool> passed{false};
    std::thread waiter([&gate, &passed] {
        gate.knock();
        passed = true;
    });

    std::this_thread::sleep_for(std::chrono::milliseconds(50));
    EXPECT_FALSE(passed.load());

    gate.open();
    waiter.join();
}

TEST(Gate, OpenWakesEveryWaiter) {
    // THE CASE OF THE HARDWARE SOURCE: the node waits on the gate from
    // two threads (the feeder and the drain).  a notify_one would leave
    // the other one blocked for ever.
    vp_gate gate;

    std::atomic<int> passed{0};
    std::vector<std::thread> waiters;
    for (int i = 0; i < 4; ++i) {
        waiters.emplace_back([&gate, &passed] {
            gate.knock();
            passed++;
        });
    }

    std::this_thread::sleep_for(std::chrono::milliseconds(100));
    EXPECT_EQ(passed.load(), 0);

    gate.open();
    for (auto& waiter : waiters) {
        waiter.join();
    }
    EXPECT_EQ(passed.load(), 4);
}

// ---------------------------------------------------------------------------
// the semaphore.
// ---------------------------------------------------------------------------

TEST(Semaphore, SignalMakesAWaitReturn) {
    vp_utils::vp_semaphore semaphore;

    std::atomic<bool> returned{false};
    std::thread waiter([&semaphore, &returned] {
        semaphore.wait();
        returned = true;
    });

    std::this_thread::sleep_for(std::chrono::milliseconds(50));
    EXPECT_FALSE(returned.load());

    semaphore.signal();
    waiter.join();
    EXPECT_TRUE(returned.load());
}

TEST(Semaphore, TheCountOfThePermitsIsAccounted) {
    vp_utils::vp_semaphore semaphore;

    // two signals, two waits: both of them return.
    semaphore.signal();
    semaphore.signal();

    std::atomic<int> returned{0};
    std::vector<std::thread> waiters;
    for (int i = 0; i < 2; ++i) {
        waiters.emplace_back([&semaphore, &returned] {
            semaphore.wait();
            returned++;
        });
    }
    for (auto& waiter : waiters) {
        waiter.join();
    }
    EXPECT_EQ(returned.load(), 2);
}

TEST(Semaphore, ResetDropsThePermits) {
    vp_utils::vp_semaphore semaphore;
    semaphore.signal();
    semaphore.reset();

    std::atomic<bool> returned{false};
    std::thread waiter([&semaphore, &returned] {
        semaphore.wait();
        returned = true;
    });

    std::this_thread::sleep_for(std::chrono::milliseconds(50));
    EXPECT_FALSE(returned.load());

    // the waiter is still blocked: the reset took its permit away.
    semaphore.signal();
    waiter.join();
    EXPECT_TRUE(returned.load());
}
