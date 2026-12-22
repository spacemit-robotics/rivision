#pragma once

#include <cstdint>
#include <condition_variable>
#include <map>
#include <memory>
#include <mutex>
#include <vector>

#include "vp/objects/vp_frame_target.h"
#include "vp/objects/vp_hw_frame.h"

namespace vp_objects {
    // the meta of a frame: the slot holds a WEAK reference to it.
    //
    // it is forward declared here: the slot does not need the whole
    // definition, and including it would create a cycle (the meta knows
    // the slot).
    class vp_frame_meta;
}

/*
* ############################################################################
* vp_detection_slot.h
*
* the LAST result of an ASYNCHRONOUS detector.
*
* ############################################################################
* WHY:
*
* an asynchronous detector does NOT publish its results in the frame meta.
*
* the reason is a race that cannot be avoided: the detector hands the frame
* over to its worker thread and the frame goes on down the pipeline. the
* inference takes 60ms, the frame is published long before that. the results
* therefore belong to a frame that the pipeline has ALREADY delivered.
*
* writing them in the meta would be a data race (the osd node reads the
* targets of the meta while the worker writes them) and it would be a lie
* (the targets of a frame would be the targets of another one).
*
* the results are published HERE instead, in a slot that the detector writes
* and the osd nodes read. the osd draws the FRESHEST results it can find:
* they are a bit older than the picture they are drawn on. that is the price
* of the decoupling, and it is the price every industrial vision pipeline
* pays (a box that is 80ms old is far more useful than no box at all).
*
* the slot holds the LAST result of EACH channel only: a live pipeline wants
* the freshest boxes, not a history of them.
*
* it is thread safe: the detector writes it from its worker thread, the osd
* reads it from its handle thread.
*
* THE CHANNELS:
*
* a slot is the meeting point of a detector and the osd nodes. when ONE
* detector watches SEVERAL cameras (the batched detection of the framework),
* the results of the cameras must not be mixed: the osd of the camera 1
* would otherwise draw the boxes of the camera 3. the slot therefore keeps
* one result per channel, and the reader gives its channel.
* ############################################################################
*/
namespace vp_nodes {

    class vp_detection_slot {
    public:
        // ONE published result.
        struct vp_detection_result {
            // true when the slot holds a result at all.
            //
            // it is false until the first inference is over: an osd that
            // draws nothing is better than an osd that draws garbage.
            bool valid = false;

            // the frame the detection was made on.
            int frame_index = -1;
            int channel_index = -1;

            // the timestamp of the frame the detection was made on.
            uint64_t pts_us = 0;

            // the geometry the boxes are in.
            //
            // the boxes are in the coordinate space of the picture of THAT
            // geometry: an osd that draws them on a picture of another
            // geometry must rescale them.
            int width = 0;
            int height = 0;

            // the time between the dispatch of the frame and the
            // publication of its results, in microseconds.
            //
            // it is the LATENCY of the detection: the boxes of a frame are
            // drawn that much later. it is the number that tells whether the
            // decoupling is worth it.
            int64_t latency_us = 0;

            // the time of the publication, in microseconds since the epoch of
            // the steady clock.
            //
            // it tells how old the results are: an osd that draws boxes that
            // are 500ms old draws the boxes of a scene that has moved.
            int64_t published_at_us = 0;

            // the targets themselves.
            //
            // they are shared with the detector: the detector does not modify
            // them after the publication, they are read only from that moment
            // on.
            std::vector<std::shared_ptr<vp_objects::vp_frame_target>> targets;

            // ----------------------------------------------------------------
            // the FRAME the detection was made on.
            // ----------------------------------------------------------------
            //
            // WHY IT IS HERE:
            //
            // a CONSUMER of the detections sometimes needs the PICTURE the
            // detection was made on: a multimodal model (a vlm) that
            // describes the scene needs the pixels, not only the boxes.
            //
            // the slot holds the LAST result of each channel: keeping the
            // meta of the frame is not a leak, because the meta of the
            // PREVIOUS result is replaced by the next one.
            //
            // it is a WEAK reference to the meta: the pipeline owns the
            // frame, and the slot must NOT keep it alive (a pipeline that
            // runs for days would then hold every picture it ever saw).
            //
            // it is null when the detector does not provide it: a consumer
            // that needs the picture must then refuse to run.
            std::weak_ptr<vp_objects::vp_frame_meta> meta;

            // ----------------------------------------------------------------
            // the PICTURE of the frame, for the evidence of a trigger.
            // ----------------------------------------------------------------
            //
            // THE TWO SOURCES, in the order of preference:
            //
            //   - hw_frame: the frame of the DEVICE, at the FULL resolution
            //     of the camera.  it is the exact picture the detection was
            //     made on, and it is what a human looks at when an alarm
            //     fires.
            //   - infer_picture: the host copy at the resolution of the
            //     NETWORK (640x640).  it is always there (the detector read
            //     it), and it is the honest fallback when the device frame
            //     is gone.
            //
            // WHY THEY ARE NOT KEPT IN THE HISTORY:
            //
            // the history is a ring of 64 results per channel.  a device
            // frame holds a dma buffer of the decoder, and a ring of 64 of
            // them per channel would exhaust the CMA of the board in a
            // second.  the publication therefore MOVES them into ONE
            // evidence per channel (see publish()), and the history keeps
            // only the metadata and the targets.
            //
            // the hw_frame is held by a STRONG reference on purpose: it is
            // the ONE frame of the channel, it is replaced at every
            // publication, and it is released as soon as the next one
            // arrives.  a pipeline that holds a frame of the device for a
            // few dozen milliseconds is a pipeline that has ONE buffer of
            // the decoder in flight, which is what the decoder is sized for.
            std::shared_ptr<vp_objects::vp_hw_frame> hw_frame;
            // the host picture at the resolution of the source, when the
            // source is not a camera.
            //
            // a cv::Mat is a counted reference: the copy shares the pixels,
            // and they are released when the next publication replaces this
            // one.
            cv::Mat source_picture;
            cv::Mat infer_picture;
            int picture_width = 0;
            int picture_height = 0;
        };

        // the evidence of ONE channel: the exact frame of its last
        // detection.
        //
        // it is what a trigger reads when it wants the picture of the event
        // (`TriggerConfig::capture_picture`).  it is a COPY of the two
        // shared buffers (a shared_ptr and a cv::Mat share their memory),
        // and it is empty when the channel has not published yet.
        struct vp_evidence_frame {
            std::shared_ptr<vp_objects::vp_hw_frame> hw_frame;
            cv::Mat source_picture;
            cv::Mat infer_picture;
            int width = 0;
            int height = 0;
            int channel_index = -1;
            int frame_index = -1;
            uint64_t pts_us = 0;

            bool valid() const {
                return hw_frame != nullptr || !source_picture.empty() ||
                       !infer_picture.empty();
            }
        };

        // the evidence of a channel, empty when there is none.
        vp_evidence_frame evidence(int channel_index) const;

        // ----------------------------------------------------------------
        // the KEEPING of the evidence (see publish).
        //
        // it is OFF by default, and it is turned on by the pipeline when a
        // trigger of the channel asks for the picture of the event
        // (TriggerConfig::capture_picture).
        //
        // WHY IT IS A SWITCH AND NOT ALWAYS ON:
        //
        // the kept device frame holds a dma buffer of the decoder, and the
        // quota of the pictures held by a channel is 3: keeping one frame
        // for ever costs a THIRD of it.  it was measured on the board: with
        // the keeping always on, the decoded frames fell from 2798 to 1889
        // in 60 s over 10 cameras (-32%), with NO trigger configured at all.
        // ----------------------------------------------------------------
        void set_evidence_enabled(bool enabled);

        // publish a result. the last one wins.
        //
        // the result belongs to the CHANNEL of the frame it was made on:
        // the slot keeps ONE result per channel, so that the osd node of a
        // camera draws the boxes of THAT camera when several cameras share
        // the same detector (the batched detection).
        void publish(vp_detection_result result);

        // the last published result.
        //
        // it is a COPY: the caller owns the targets it gets, and the slot can
        // be written again while the caller draws them.
        //
        // the argument is the channel of the reader: the result of THAT
        // channel is returned. a negative channel (the default) reads the
        // result of the LAST channel that published: it is the behaviour of
        // a pipeline that has ONE camera, and it is the default of the
        // single camera detectors.
        vp_detection_result snapshot(int channel_index = -1) const;

        // the number of the published results.
        //
        // it is the version of the slot: a consumer that caches the targets
        // rebuilds them when this number changes.
        //
        // the argument is the channel of the reader: the version of THAT
        // channel is returned.
        uint64_t publish_count(int channel_index = -1) const;

        // ----------------------------------------------------------------
        // the CHANNELS that have published.
        // ----------------------------------------------------------------
        //
        // it is the list of the channels that have published at least ONE
        // result, in the order of their first publication.
        //
        // WHY IT EXISTS:
        //
        // a consumer that watches EVERY channel (the channel -1) must know
        // which channels there are. without this list, it would have to
        // guess the channel numbers, and it would miss the cameras whose
        // numbers are not consecutive (0, 1, 5, ...).
        //
        // it is the companion of wait_publish(): a waiter that watches
        // every channel uses it to know which channels it must re-check.
        std::vector<int> published_channels() const;

        // ----------------------------------------------------------------
        // the WAIT for a publication.
        // ----------------------------------------------------------------
        //
        // it blocks until a NEW result is published, and it returns the
        // version it waited for.
        //
        // WHY IT EXISTS:
        //
        // a consumer that POLLS the slot (every 5 ms, say) misses the
        // publications that happen between two polls, and it adds the
        // period of the poll to the latency of its decision. the wait
        // removes both: the consumer is woken by the publication itself.
        //
        // IT IS THE RIGHT TOOL FOR THE TRIGGER OF A VLM:
        //
        // the trigger must not miss a detection: the policy is evaluated on
        // EVERY detection, and a missed one is a missed event (the
        // debounce counts consecutive frames, and a hole in the series
        // breaks it).
        //
        // the argument is the channel of the reader: the version of THAT
        // channel is waited for. a negative channel waits for a version of
        // ANY channel.
        //
        // it returns false when the timeout is over (nothing was published).
        // a negative timeout waits FOREVER.
        bool wait_publish(int channel_index, uint64_t& version, int timeout_ms = -1);

        // ----------------------------------------------------------------
        // the HISTORY of the publications.
        // ----------------------------------------------------------------
        //
        // IT EXISTS FOR THE GAP G-19:
        //
        // the slot holds the LAST result of each channel: it is a
        // "last writer wins" register, NOT an event queue.  a consumer
        // that reads it in a loop can MISS the publications that happen
        // between two of its reads: the intermediate results are
        // OVERWRITTEN before the consumer sees them.
        //
        // it was MEASURED on the board (2026-11-25): ten cameras at
        // 10 fps, the trigger saw 593 of the 600 publications.  the
        // missing ones are not a rate limit: they are a RACE between the
        // publishing thread and the consuming thread.
        //
        // WHY A HISTORY AND NOT A QUEUE:
        //
        //   - the consumers of the slot have DIFFERENT needs:
        //     the osd wants the FRESHEST result (a queue would make it
        //     draw a stale box), and the trigger wants EVERY result (a
        //     register makes it miss the events).
        //   - the osd must never be slowed down by the trigger: it reads
        //     the LAST result and it is done.
        //
        // so the slot keeps BOTH: the last result (for the osd) and a
        // BOUNDED history of the results (for the consumers that must
        // not miss any).
        //
        // THE HISTORY IS A RING BUFFER:
        //
        // it is bounded (the oldest entries are dropped), so a consumer
        // that falls far behind does not make the memory grow without
        // limit.  the bound is per channel, and it is the number of the
        // publications that a consumer can recover.
        //
        // THE TWO READERS:
        //
        //   - read_history(channel, from_version) returns the results
        //     that were published AFTER the version, in the order of
        //     their publication.  it returns the results AND the version
        //     of the LAST of them: the consumer then passes that version
        //     to the next call, and it sees EVERY publication exactly
        //     once (as long as it does not fall behind the bound of the
        //     ring buffer).
        //   - the gap is REPORTED: when the consumer has fallen behind the
        //     bound of the ring buffer, the entries it missed are counted
        //     and returned, so that the consumer (and the report of the
        //     test) can say "N events were lost" instead of silently
        //     evaluating a policy on a series with holes in it.
        struct vp_history_readout {
            // the results, in the order of their publication.
            std::vector<vp_detection_result> results;

            // the version of the LAST result of the list.
            //
            // it is the version that the consumer must pass to the next
            // call: it is the position of the reader in the history.
            uint64_t last_version = 0;

            // the number of the publications that were DROPPED because
            // the consumer was too far behind.
            //
            // it is ZERO in the normal case.  it is NOT zero when the
            // consumer could not keep up with the producer, and it is the
            // honest measure of what the consumer has missed.
            uint64_t lost = 0;

            // true when the consumer fell behind the bound of the ring.
            bool overflowed = false;
        };

        // the results that were published on a channel AFTER the version.
        //
        // the argument is the channel of the reader (a negative channel
        // means "every channel": the results are then returned in the
        // order of their publication, whatever their channel).
        //
        // it returns an empty list when nothing was published after the
        // version.
        vp_history_readout read_history(int channel_index, uint64_t from_version);

        // the number of the publications that the ring buffer of a channel
        // still holds.
        //
        // it is the number of the events that a consumer can still
        // recover: it is the bound of the recovery.
        size_t history_capacity(int channel_index) const;

    private:
        mutable std::mutex m_mutex;

        // the CONDITION VARIABLE of the publications.
        //
        // it is notified by publish(): a consumer that waits on it is woken
        // by the publication itself, and it does not miss anything.
        mutable std::condition_variable m_cv;

        // the last published result of EACH channel.
        //
        // WHY A MAP AND NOT A SINGLE RESULT:
        //
        // a slot is the meeting point of a detector and the osd nodes. when
        // ONE detector watches SEVERAL cameras (the batched detection of the
        // framework), the results of the cameras must not be mixed: the osd
        // of the camera 1 would draw the boxes of the camera 3.
        //
        // the key is the channel of the frame the result was made on. the
        // channel comes from the source node of the camera and it travels
        // with the frame all the way down to the publication.
        std::map<int, vp_detection_result> m_latest_by_channel;

        // ----------------------------------------------------------------
        // the EVIDENCE of each channel: the exact frame of its last
        // detection.
        // ----------------------------------------------------------------
        //
        // it is NOT the history: it is ONE frame per channel, replaced at
        // every publication, and it is what a trigger reads when it wants
        // the picture of the event.
        //
        // the device frame is held by a STRONG reference (it is the dma
        // buffer of the decoder, and it is released when the next frame
        // arrives), and the host picture is held by a cv::Mat.
        std::map<int, vp_evidence_frame> m_evidence_by_channel;

        // true when a trigger wants the picture of the event: the evidence
        // is only kept then (see set_evidence_enabled).
        bool m_evidence_enabled = false;

        // the number of the published results of EACH channel.
        std::map<int, uint64_t> m_publish_count_by_channel;

        // ----------------------------------------------------------------
        // the HISTORY of the publications, PER CHANNEL.
        // ----------------------------------------------------------------
        //
        // it is a RING BUFFER: the entries are pushed at the back and the
        // oldest one is dropped when the buffer is full.
        //
        // WHY THE HISTORY IS PER CHANNEL:
        //
        // the history of a channel is consumed by a consumer of THAT
        // channel (the trigger of a camera), and the version of a channel
        // is tracked separately from the others.  a single global ring
        // would make the consumer of a channel walk the entries of the
        // other channels.
        //
        // the version of an entry is the number of the publications of the
        // channel AT THE MOMENT of the publication: it is the position of
        // the entry in the sequence of the channel, and it is what the
        // consumer passes back to read_history().
        struct vp_history_entry {
            // the version of the publication, in the sequence of the
            // CHANNEL of the entry.
            uint64_t version = 0;

            // the ORDER of the publication, in the sequence of the WHOLE
            // slot.
            //
            // it is the global counter of the publications at the moment
            // of the publication: it is the only way to MERGE the
            // histories of several channels in the order of the real
            // publications (the versions of the channels are the counts
            // of their own publications, and they are not comparable).
            uint64_t order = 0;

            vp_detection_result result;
        };
        std::map<int, std::vector<vp_history_entry>> m_history_by_channel;

        // the number of the publications of a channel that were DROPPED
        // from its ring buffer.
        //
        // it is the count of the events that a consumer that fell too far
        // behind can NEVER recover: it is the honest measure of the loss.
        std::map<int, uint64_t> m_history_dropped_by_channel;

        // the BOUND of the ring buffer of a channel.
        //
        // it is generous enough for the rate of the detector of the board
        // (the publications come at the rate of the frame rate, and the
        // consumer must be able to catch up after a pause of a second),
        // and it is small enough to be a bounded memory: a result holds
        // the targets of a frame, and the targets are shared pointers.
        static constexpr size_t k_history_capacity = 64;

        // the channel of the LAST publication.
        //
        // it is the answer of a reader that does not give a channel: the
        // pipeline of ONE camera has a single channel anyway.
        int m_last_channel = -1;

        // the total number of the publications.
        //
        // it is the version of the WHOLE slot: a reader that does not give
        // a channel uses it, and it changes when ANY channel publishes.
        uint64_t m_publish_count = 0;

        // the channels that have published, in the order of their FIRST
        // publication.
        //
        // WHY IT IS HERE:
        //
        // a consumer that watches EVERY channel must know which channels
        // exist. it cannot guess them (the numbers are not consecutive),
        // and it cannot read the map while it holds the lock in a loop
        // without risking a livelock.
        //
        // it is what makes the "watch every channel" mode of the trigger
        // correct: it re-checks each channel, and the version of each
        // channel is tracked SEPARATELY (a global version would hide the
        // publications of a channel behind those of another one).
        std::vector<int> m_channel_order;
    };
}
