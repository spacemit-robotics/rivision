#include "vp/nodes/vp_detection_slot.h"

#include <algorithm>
#include <chrono>

namespace vp_nodes {

    void vp_detection_slot::publish(vp_detection_result result) {
        {
            std::lock_guard<std::mutex> guard(m_mutex);
            // the result belongs to the channel of the frame it was made on.
            const int channel = result.channel_index;

            // ----------------------------------------------------------------
            // the EVIDENCE of the channel.
            // ----------------------------------------------------------------
            //
            // the picture of the frame is MOVED out of the result into ONE
            // evidence per channel, BEFORE the result is stored.
            //
            // WHY IT IS NOT KEPT IN THE HISTORY:
            //
            // the history is a ring of 64 results.  a device frame holds a
            // dma buffer of the decoder, and a 640x640 bgr picture is 1.2 MB:
            // 64 of them per channel is 78 MB, and 64 dma buffers per channel
            // is more than the CMA of the whole board.  the evidence is the
            // LAST frame only, and that is what the trigger of an alarm
            // needs.
            //
            // IT IS ONLY KEPT WHEN A TRIGGER WANTS IT: the kept device
            // frame holds a dma buffer of the decoder, and the quota of a
            // channel is 3 pictures, so keeping one for ever costs a THIRD
            // of it (measured: -32% of decoded frames with no trigger at
            // all).  a deployment that only counts the events must not pay
            // it.
            if (m_evidence_enabled) {
                vp_evidence_frame& evidence = m_evidence_by_channel[channel];
                evidence.hw_frame = std::move(result.hw_frame);
                evidence.source_picture = std::move(result.source_picture);
                evidence.infer_picture = std::move(result.infer_picture);
                evidence.width = result.picture_width;
                evidence.height = result.picture_height;
                evidence.channel_index = channel;
                evidence.frame_index = result.frame_index;
                evidence.pts_us = result.pts_us;
            }
            // the pictures are given back in BOTH cases: when the evidence
            // is not kept they would otherwise be stored in the HISTORY
            // (64 results per channel) and hold 64 dma buffers of the
            // decoder, which is the deadlock that the quota prevents.
            result.hw_frame.reset();
            result.source_picture.release();
            result.infer_picture.release();

            m_latest_by_channel[channel] = std::move(result);
            const uint64_t version = ++m_publish_count_by_channel[channel];
            m_last_channel = channel;
            m_publish_count++;

            // ----------------------------------------------------------------
            // the HISTORY of the channel (the gap G-19).
            // ----------------------------------------------------------------
            //
            // the entry keeps a COPY of the result: the one that was moved
            // into the map of the latest results cannot be reused (it holds
            // the targets, and the consumer of the history must get the
            // targets of ITS publication).
            //
            // the copy is cheap: the targets are shared pointers, and they
            // are read only after the publication.
            {
                const auto latest = m_latest_by_channel.find(channel);
                vp_history_entry entry;
                entry.version = version;
                entry.order = m_publish_count;
                if (latest != m_latest_by_channel.end()) {
                    entry.result = latest->second;
                }
                auto& ring = m_history_by_channel[channel];
                ring.push_back(std::move(entry));
                if (ring.size() > k_history_capacity) {
                    // the ring is FULL: the oldest entry is dropped, and the
                    // drop is COUNTED (the honest measure of the loss of a
                    // consumer that is too far behind).
                    ring.erase(ring.begin());
                    m_history_dropped_by_channel[channel]++;
                }
            }

            // the order of the first publication of the channels is kept:
            // a consumer that watches every channel uses it to know which
            // channels it must re-check.
            if (m_publish_count_by_channel[channel] == 1) {
                m_channel_order.push_back(channel);
            }
        }
        // the waiters are woken up: they are the consumers that watch the
        // detections (the trigger of a vlm), and they must not miss a
        // publication.
        m_cv.notify_all();
    }

    // -------------------------------------------------------------------
    // the EVIDENCE of a channel.
    // -------------------------------------------------------------------
    //
    // it is a COPY of the shared handles: the hw_frame is a shared_ptr and
    // the cv::Mat shares its buffer, so the caller gets the very same
    // pixels without a copy of them.
    //
    // it turns the keeping of the evidence on or off (see publish).
    void vp_detection_slot::set_evidence_enabled(bool enabled) {
        std::lock_guard<std::mutex> guard(m_mutex);
        m_evidence_enabled = enabled;
        if (!enabled) {
            // the kept frame is dropped at once: its dma buffer goes back
            // to the decoder now, and not at the next publication.
            m_evidence_by_channel.clear();
        }
    }

    // the copy is made under the lock, and the pixels are read OUTSIDE of
    // it: the lock of the slot is held by the detector at every
    // publication, and reading 6MB under it would stall the detector.
    vp_detection_slot::vp_evidence_frame
    vp_detection_slot::evidence(int channel_index) const {
        std::lock_guard<std::mutex> guard(m_mutex);
        vp_evidence_frame copy;
        int channel = channel_index;
        if (channel < 0) {
            channel = m_last_channel;
        }
        const auto found = m_evidence_by_channel.find(channel);
        if (found == m_evidence_by_channel.end()) {
            return copy;
        }
        const vp_evidence_frame& source = found->second;
        copy.hw_frame = source.hw_frame;
        copy.source_picture = source.source_picture;
        copy.infer_picture = source.infer_picture;
        copy.width = source.width;
        copy.height = source.height;
        copy.channel_index = source.channel_index;
        copy.frame_index = source.frame_index;
        copy.pts_us = source.pts_us;
        return copy;
    }

    // -------------------------------------------------------------------
    // the HISTORY of the publications.
    // -------------------------------------------------------------------
    //
    // IT IS THE FIX OF THE GAP G-19:
    //
    // the slot is a "last writer wins" register, and a consumer that
    // polls it MISSES the publications that happen between two of its
    // reads.  the history keeps the recent publications, so that a
    // consumer that must not miss any (the trigger of a vlm) can read
    // them ALL.
    //
    // the reader passes the version it has already consumed, and it gets
    // the results that were published AFTER it, in the order of their
    // publication.
    //
    // THE LOSS IS REPORTED:
    //
    // when the reader is further behind than the bound of the ring
    // buffer, the entries it missed are GONE: they cannot be recovered.
    // the readout says so (overflowed and lost), instead of returning a
    // series with a hole in it and letting the policy believe that it
    // saw everything.
    vp_detection_slot::vp_history_readout vp_detection_slot::read_history(
            int channel_index, uint64_t from_version) {
        std::lock_guard<std::mutex> guard(m_mutex);
        vp_history_readout readout;

        // the channels to walk.
        std::vector<int> channels;
        if (channel_index >= 0) {
            channels.push_back(channel_index);
        } else {
            channels = m_channel_order;
        }

        // the entries of the channels are MERGED by the order of their
        // publication, so that the consumer of every channel sees them in
        // the order in which they were published.
        //
        // the versions of the channels are NOT comparable (they are the
        // counts of the publications of each channel), so the merge is
        // done on the ORDER: the global counter of the publications.
        struct vp_merged_entry {
            uint64_t order = 0;
            uint64_t version = 0;
            int channel = 0;
            vp_detection_result result;
        };
        std::vector<vp_merged_entry> merged;

        for (const int channel : channels) {
            const auto ring = m_history_by_channel.find(channel);
            if (ring == m_history_by_channel.end()) {
                continue;
            }
            for (const auto& entry : ring->second) {
                if (entry.version <= from_version) {
                    // it was already consumed by the reader.
                    continue;
                }
                vp_merged_entry merged_entry;
                merged_entry.order = entry.order;
                merged_entry.version = entry.version;
                merged_entry.channel = channel;
                merged_entry.result = entry.result;
                merged.push_back(std::move(merged_entry));
            }
        }

        // the ORDER of the publications: the global counter decides, and
        // it is unique for every publication.
        std::sort(merged.begin(), merged.end(),
                  [](const vp_merged_entry& a, const vp_merged_entry& b) {
                      return a.order < b.order;
                  });

        for (const auto& entry : merged) {
            readout.results.push_back(entry.result);
            if (entry.version > readout.last_version) {
                readout.last_version = entry.version;
            }
        }

        // the LOSS: the entries of a channel that the reader missed
        // because they were dropped from the ring buffer.
        for (const int channel : channels) {
            const auto count = m_publish_count_by_channel.find(channel);
            const auto dropped = m_history_dropped_by_channel.find(channel);
            if (count == m_publish_count_by_channel.end() ||
                dropped == m_history_dropped_by_channel.end()) {
                continue;
            }
            // the number of the published entries is not needed here: the
            // loss is computed from the version of the oldest entry of
            // the ring (see below).  the lookup is kept because it
            // checks that the channel is known at all.
            (void)count->second;
            const uint64_t dropped_count = dropped->second;
            if (dropped_count == 0) {
                continue;
            }
            // the reader is behind the ring: the number of the entries it
            // can NEVER see is the number of the drops that happened
            // before the version it asked for.
            //
            // the drops are counted from the beginning of the life of the
            // channel: the reader that has consumed everything up to the
            // version V has missed the entries whose version is not in the
            // ring any more.  the count of those entries is the number of
            // the drops that happened BEFORE the oldest entry of the ring
            // that is still there.
            const auto ring = m_history_by_channel.find(channel);
            if (ring == m_history_by_channel.end() || ring->second.empty()) {
                continue;
            }
            const uint64_t oldest_in_ring = ring->second.front().version;
            // the entries that are gone: the ones with a version below the
            // oldest one of the ring, minus the ones the reader has
            // already consumed.
            const uint64_t gone = (oldest_in_ring > 1) ? (oldest_in_ring - 1) : 0;
            if (gone <= from_version) {
                // the reader has consumed all of them: no loss.
                continue;
            }
            readout.lost += (gone - from_version);
            readout.overflowed = true;
        }

        // the version that the reader must pass to the next call: the
        // highest version it has seen.
        if (readout.last_version == 0) {
            // nothing new: the reader keeps its position.
            readout.last_version = from_version;
        }

        return readout;
    }

    size_t vp_detection_slot::history_capacity(int channel_index) const {
        std::lock_guard<std::mutex> guard(m_mutex);
        if (channel_index >= 0) {
            const auto ring = m_history_by_channel.find(channel_index);
            if (ring == m_history_by_channel.end()) {
                return 0;
            }
            return ring->second.size();
        }
        size_t total = 0;
        for (const auto& entry : m_history_by_channel) {
            total += entry.second.size();
        }
        return total;
    }

    vp_detection_slot::vp_detection_result vp_detection_slot::snapshot(int channel_index) const {
        std::lock_guard<std::mutex> guard(m_mutex);
        // the reader gives its channel: it gets the result of THAT channel.
        if (channel_index >= 0) {
            auto found = m_latest_by_channel.find(channel_index);
            if (found != m_latest_by_channel.end()) {
                return found->second;
            }
            // the channel has never published: the reader gets nothing, and
            // it draws no box. it must NOT get the result of another camera.
            return vp_detection_result();
        }
        // the reader does not give a channel: it gets the last publication.
        // it is the behaviour of the pipeline of ONE camera.
        auto found = m_latest_by_channel.find(m_last_channel);
        if (found == m_latest_by_channel.end()) {
            return vp_detection_result();
        }
        return found->second;
    }

    uint64_t vp_detection_slot::publish_count(int channel_index) const {
        std::lock_guard<std::mutex> guard(m_mutex);
        if (channel_index >= 0) {
            auto found = m_publish_count_by_channel.find(channel_index);
            return found == m_publish_count_by_channel.end() ? 0 : found->second;
        }
        // the version of the WHOLE slot: it changes when ANY channel
        // publishes. it is the version of a reader that does not give a
        // channel.
        return m_publish_count;
    }

    std::vector<int> vp_detection_slot::published_channels() const {
        std::lock_guard<std::mutex> guard(m_mutex);
        return m_channel_order;
    }

    bool vp_detection_slot::wait_publish(int channel_index,
                                         uint64_t& version,
                                         int timeout_ms) {
        std::unique_lock<std::mutex> lock(m_mutex);
        // the PREDICATE is evaluated under the lock: it is the version of
        // the channel (or the version of the whole slot) that tells whether
        // a new publication happened.
        auto predicate = [this, channel_index, &version]() {
            if (channel_index >= 0) {
                auto found = m_publish_count_by_channel.find(channel_index);
                const uint64_t current =
                    (found == m_publish_count_by_channel.end()) ? 0 : found->second;
                if (current != version) {
                    version = current;
                    return true;
                }
                return false;
            }
            if (m_publish_count != version) {
                version = m_publish_count;
                return true;
            }
            return false;
        };

        if (timeout_ms < 0) {
            m_cv.wait(lock, predicate);
            return true;
        }
        return m_cv.wait_for(lock, std::chrono::milliseconds(timeout_ms), predicate);
    }
}
