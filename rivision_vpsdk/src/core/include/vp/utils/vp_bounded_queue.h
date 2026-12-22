#pragma once
#include <condition_variable>
#include <cstddef>
#include <functional>
#include <mutex>
#include <queue>
#include <utility>

namespace vp_utils {
    /*
    * a bounded queue with a "drop the oldest" policy.
    *
    * why: the queues of vp_node used to be unbounded. when a node is slower
    * than its producer (a detector running at 20fps fed by a source running
    * at 30fps for instance), the backlog grows without limit until the whole
    * memory of the machine is consumed. in a live video pipeline the frames
    * that are late are worthless: the freshest picture is the only one that
    * matters. the oldest frame is therefore dropped when the queue is full,
    * which keeps the latency bounded and the memory usage constant.
    *
    * the number of dropped frames is counted, it is reported by the nodes so
    * that a slow pipeline can be spotted.
    */
    template<typename T>
    class vp_bounded_queue {
    public:
        // the predicate tells whether an item may be dropped. the items it
        // rejects (the control metas for instance) are always kept.
        using vp_drop_predicate = std::function<bool(const T&)>;

        vp_bounded_queue() = default;
        explicit vp_bounded_queue(size_t max_size): max_size(max_size) {}
        vp_bounded_queue(size_t max_size, vp_drop_predicate predicate):
            max_size(max_size), drop_predicate(std::move(predicate)) {}

        void set_max_size(size_t size) {
            std::lock_guard<std::mutex> guard(mutex);
            max_size = size;
        }

        // tell the queue whether an item may be dropped. the items it
        // rejects are always kept.
        void set_drop_predicate(vp_drop_predicate predicate) {
            std::lock_guard<std::mutex> guard(mutex);
            drop_predicate = std::move(predicate);
        }

        size_t get_max_size() const {
            std::lock_guard<std::mutex> guard(mutex);
            return max_size;
        }

        // push a new item, drop the oldest one when the queue is full.
        // return true when an item has been dropped.
        bool push(T value) {
            bool dropped = false;
            {
                std::lock_guard<std::mutex> guard(mutex);
                if (max_size > 0 && items.size() >= max_size) {
                    dropped = drop_oldest_locked();
                }
                items.push(std::move(value));
            }
            cv.notify_one();
            return dropped;
        }

        // wait until an item is available, then move it out.
        // return false when the queue has been closed.
        bool wait_pop(T& out) {
            std::unique_lock<std::mutex> lock(mutex);
            cv.wait(lock, [this] { return !items.empty() || closed; });
            if (items.empty()) {
                return false;
            }
            out = std::move(items.front());
            items.pop();
            return true;
        }

        // move the front item out without waiting, return false when empty.
        bool try_pop(T& out) {
            std::lock_guard<std::mutex> guard(mutex);
            if (items.empty()) {
                return false;
            }
            out = std::move(items.front());
            items.pop();
            return true;
        }

        // wake up the consumer, it returns false from wait_pop.
        void close() {
            {
                std::lock_guard<std::mutex> guard(mutex);
                closed = true;
            }
            cv.notify_all();
        }

        // remove every droppable item of the queue but the last one.
        //
        // it is used by the nodes that only care about the most recent frame:
        // the frames that piled up while the node was busy are worthless,
        // dropping them keeps the results fresh and the latency low.
        // the items the drop predicate rejects (the control metas) are kept.
        // returns the number of dropped items.
        size_t drop_all_but_last() {
            std::lock_guard<std::mutex> guard(mutex);
            if (items.size() <= 1) {
                return 0;
            }
            // the last item is kept, the others are dropped.
            std::vector<T> all;
            while (!items.empty()) {
                all.push_back(std::move(items.front()));
                items.pop();
            }
            T last = std::move(all.back());
            all.pop_back();
            size_t dropped_count = 0;
            for (auto& item : all) {
                if (is_droppable(item)) {
                    dropped++;
                    dropped_count++;
                    continue;
                }
                items.push(std::move(item));
            }
            items.push(std::move(last));
            return dropped_count;
        }

        void clear() {
            std::lock_guard<std::mutex> guard(mutex);
            std::queue<T> empty;
            items.swap(empty);
        }

        size_t size() const {
            std::lock_guard<std::mutex> guard(mutex);
            return items.size();
        }

        size_t dropped_count() const {
            std::lock_guard<std::mutex> guard(mutex);
            return dropped;
        }

        // return the number of frames dropped since the last call, reset it.
        size_t reset_dropped_count() {
            std::lock_guard<std::mutex> guard(mutex);
            auto d = dropped;
            dropped = 0;
            return d;
        }

    private:
        // remove the oldest droppable item of the queue.
        // return true when an item has been dropped.
        bool drop_oldest_locked() {
            if (items.empty()) {
                return false;
            }
            std::queue<T> kept;
            bool dropped_one = false;
            while (!items.empty()) {
                T item = std::move(items.front());
                items.pop();
                if (!dropped_one && is_droppable(item)) {
                    dropped_one = true;
                    dropped++;
                    continue;
                }
                kept.push(std::move(item));
            }
            items.swap(kept);
            return dropped_one;
        }

        bool is_droppable(const T& item) const {
            if (!drop_predicate) {
                return true;
            }
            return drop_predicate(item);
        }

        mutable std::mutex mutex;
        std::condition_variable cv;
        std::queue<T> items;
        size_t max_size = 0;   // 0 means unbounded
        size_t dropped = 0;
        bool closed = false;
        vp_drop_predicate drop_predicate;
    };
}
