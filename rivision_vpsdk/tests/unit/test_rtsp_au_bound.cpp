// ---------------------------------------------------------------------------
// test_rtsp_au_bound.cpp -- the memory safety guard of the reassembly.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// the reassembly of an access unit is driven by the NETWORK.  a stream
// whose marker bit never comes (a camera that was killed in the middle of
// a frame, a proxy that rewrites the rtp headers, a malicious peer) makes
// the buffer grow for ever, and the process dies of the out of memory.
//
// the guard is a BOUND (10 MB by default).  when it is reached, the
// access unit is dropped and it is delivered MARKED as broken, so that
// the owner of the decoder resynchronises it on the next key frame.
//
// a guard that is not tested is a hope.  the tests below feed SYNTHETIC
// rtp packets to the depacketizer and prove that:
//
//   1. the buffer never grows past the bound,
//   2. the access unit is dropped (not delivered whole) when it does,
//   3. the stream is NOT closed: the next good access unit goes through,
//   4. the memory is given back to the system (the capacity shrinks),
//   5. a legal stream is NOT affected by the guard.
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include <cstdint>
#include <memory>
#include <vector>

#include "vp/nodes/media/vp_media_common.h"
#include "vp/nodes/media/vp_rtsp_client.h"

using vp_media::vp_codec_type;
using vp_media::vp_media_packet;
using vp_media::vp_rtsp_client;
using vp_media::vp_rtsp_client_config;
using vp_media::vp_rtsp_client_test_access;

namespace {

// the payload type of the video (the one the client accepts).
constexpr uint8_t kVideoPayloadType = 97;
// the ssrc of the synthetic stream.
constexpr uint32_t kSsrc = 0x11223344;

// ---------------------------------------------------------------------------
// the builder of a synthetic rtp packet.
//
// the marker bit is FALSE by default: that is the whole point of the test,
// a packet that does not end the access unit.
// ---------------------------------------------------------------------------
std::vector<uint8_t> make_rtp(uint16_t sequence,
                              uint32_t timestamp,
                              const std::vector<uint8_t>& payload,
                              bool marker = false,
                              uint8_t payload_type = kVideoPayloadType) {
    std::vector<uint8_t> packet;
    packet.reserve(12 + payload.size());

    // the version is 2 (the two high bits of the first byte).
    packet.push_back(0x80);
    // the marker bit and the payload type.
    packet.push_back(static_cast<uint8_t>((marker ? 0x80 : 0x00) | (payload_type & 0x7F)));
    // the sequence number.
    packet.push_back(static_cast<uint8_t>((sequence >> 8) & 0xFF));
    packet.push_back(static_cast<uint8_t>(sequence & 0xFF));
    // the timestamp.
    packet.push_back(static_cast<uint8_t>((timestamp >> 24) & 0xFF));
    packet.push_back(static_cast<uint8_t>((timestamp >> 16) & 0xFF));
    packet.push_back(static_cast<uint8_t>((timestamp >> 8) & 0xFF));
    packet.push_back(static_cast<uint8_t>(timestamp & 0xFF));
    // the ssrc.
    packet.push_back(static_cast<uint8_t>((kSsrc >> 24) & 0xFF));
    packet.push_back(static_cast<uint8_t>((kSsrc >> 16) & 0xFF));
    packet.push_back(static_cast<uint8_t>((kSsrc >> 8) & 0xFF));
    packet.push_back(static_cast<uint8_t>(kSsrc & 0xFF));
    // the payload.
    packet.insert(packet.end(), payload.begin(), payload.end());
    return packet;
}

// a fragment of a nal unit (the h264 fragmentation unit).
//
// the first byte is the fu indicator (the nal type of the fragmented unit
// is 1, a non vcl unit), the second is the fu header (the start bit, the
// end bit and the type of the fragmented unit).
std::vector<uint8_t> make_fu_payload(uint8_t nal_type, bool start, bool end, size_t bytes) {
    std::vector<uint8_t> payload;
    payload.reserve(bytes + 2);
    // the fu indicator: the type of the fragmentation unit (28).
    payload.push_back(static_cast<uint8_t>(0x60 | 28));
    uint8_t header = static_cast<uint8_t>(nal_type & 0x1F);
    if (start) {
        header |= 0x80;
    }
    if (end) {
        header |= 0x40;
    }
    payload.push_back(header);
    payload.insert(payload.end(), bytes, 0xAA);
    return payload;
}

// the client under test, with a small bound so that the test is fast.
//
// the client is NOT copyable (it owns a socket and a thread), it is
// therefore held by a pointer.
std::unique_ptr<vp_rtsp_client> make_client(size_t bound_bytes) {
    vp_rtsp_client_config config;
    config.max_access_unit_bytes = bound_bytes;
    std::unique_ptr<vp_rtsp_client> client(new vp_rtsp_client(config));
    // the tests do not open a connection: the client must be told what
    // it is supposed to accept.
    vp_rtsp_client_test_access::set_video_payload_type(*client, kVideoPayloadType);
    vp_rtsp_client_test_access::set_codec(*client, vp_codec_type::h264);
    return client;
}

} // namespace

// ---------------------------------------------------------------------------
// the guard itself.
// ---------------------------------------------------------------------------

TEST(RtspAuBound, TheBufferNeverGrowsPastTheBound) {
    // 64 kB of bound: the test stays fast, and the behaviour is the same
    // as with the 10 MB of the production default.
    constexpr size_t kBound = 64 * 1024;
    auto client_ptr = make_client(kBound);

    vp_media_packet packet;
    uint16_t sequence = 100;

    // feed fragments of 8 kB, WITHOUT the marker bit: the access unit
    // never ends, and it grows for ever.
    for (int i = 0; i < 100; ++i) {
        auto payload = make_fu_payload(1, /*start=*/i == 0, /*end=*/false, 8192);
        auto rtp = make_rtp(sequence++, 90000 * i, payload);

        vp_media_packet out;
        vp_rtsp_client_test_access::depacketize(*client_ptr, rtp, out);

        // the buffer never holds more than the bound (plus the packet
        // that is being appended, which is bounded by 64 kB).
        EXPECT_LE(vp_rtsp_client_test_access::access_unit_size(*client_ptr), kBound + 65536)
            << "the reassembly buffer grew past its bound at the iteration " << i;
    }
}

TEST(RtspAuBound, TheOversizedAccessUnitIsDroppedAndMarkedBroken) {
    constexpr size_t kBound = 16 * 1024;
    auto client_ptr = make_client(kBound);

    vp_media_packet broken;
    bool saw_broken = false;

    uint16_t sequence = 100;
    for (int i = 0; i < 20; ++i) {
        auto payload = make_fu_payload(1, /*start=*/i == 0, /*end=*/false, 8192);
        auto rtp = make_rtp(sequence++, 90000 * i, payload);

        vp_media_packet out;
        if (vp_rtsp_client_test_access::depacketize(*client_ptr, rtp, out)) {
            // the depacketizer produced a packet: it must be the marker
            // of the broken access unit.
            EXPECT_TRUE(out.broken_reference)
                << "the oversized access unit was delivered whole at the iteration " << i;
            EXPECT_FALSE(out.key_frame);
            saw_broken = true;
        }
    }

    EXPECT_TRUE(saw_broken)
        << "the oversized access unit was never reported as broken";
    EXPECT_EQ(client_ptr->oversized_access_units(), static_cast<uint64_t>(1))
        << "the guard must count the oversized access units";
}

TEST(RtspAuBound, TheStreamSurvivesTheOversizedAccessUnit) {
    constexpr size_t kBound = 16 * 1024;
    auto client_ptr = make_client(kBound);

    uint16_t sequence = 100;

    // 1. grow the access unit past the bound.
    for (int i = 0; i < 20; ++i) {
        auto payload = make_fu_payload(1, /*start=*/i == 0, /*end=*/false, 8192);
        auto rtp = make_rtp(sequence++, 90000 * i, payload);
        vp_media_packet out;
        vp_rtsp_client_test_access::depacketize(*client_ptr, rtp, out);
    }

    // 2. now send a GOOD access unit: a single nal unit with the marker
    //    bit set.  it must go through.
    std::vector<uint8_t> good_payload;
    good_payload.push_back(0x65);  // the nal type 5: an idr.
    good_payload.insert(good_payload.end(), 1024, 0x55);

    auto rtp = make_rtp(sequence++, 90000 * 20, good_payload, /*marker=*/true);
    vp_media_packet out;
    ASSERT_TRUE(vp_rtsp_client_test_access::depacketize(*client_ptr, rtp, out))
        << "the stream must survive an oversized access unit";
    EXPECT_FALSE(out.broken_reference) << "a good access unit must not be marked broken";
    EXPECT_TRUE(out.key_frame) << "the idr must be reported as a key frame";
    EXPECT_GT(out.size(), 1024u);
}

TEST(RtspAuBound, TheMemoryIsGivenBackToTheSystem) {
    constexpr size_t kBound = 16 * 1024;
    auto client_ptr = make_client(kBound);

    uint16_t sequence = 100;

    // grow the buffer, then let the guard shrink it.
    for (int i = 0; i < 20; ++i) {
        auto payload = make_fu_payload(1, /*start=*/i == 0, /*end=*/false, 8192);
        auto rtp = make_rtp(sequence++, 90000 * i, payload);
        vp_media_packet out;
        vp_rtsp_client_test_access::depacketize(*client_ptr, rtp, out);
    }

    // the client keeps the buffer of the published stream, not its own:
    // the guard is what decides.  the memory that was held past the bound
    // must not be kept for the whole life of the process.
    EXPECT_LE(vp_rtsp_client_test_access::access_unit_capacity(*client_ptr), kBound + 65536)
        << "the memory of the oversized access unit was kept";
}

TEST(RtspAuBound, ALegalStreamIsNotAffected) {
    // a big bound: the guard must never fire.
    auto client_ptr = make_client(10 * 1024 * 1024);

    uint16_t sequence = 100;

    // 20 access units of 64 kB each: 1.2 MB in total, which is well
    // under the bound.
    for (int i = 0; i < 20; ++i) {
        auto payload = make_fu_payload(1, /*start=*/true, /*end=*/true, 64 * 1024);
        auto rtp = make_rtp(sequence++, 90000 * i, payload, /*marker=*/true);

        vp_media_packet out;
        ASSERT_TRUE(vp_rtsp_client_test_access::depacketize(*client_ptr, rtp, out))
            << "a legal access unit must go through (the iteration " << i << ")";
        EXPECT_FALSE(out.broken_reference);
    }

    EXPECT_EQ(client_ptr->oversized_access_units(), static_cast<uint64_t>(0))
        << "the guard must not fire on a legal stream";
}

TEST(RtspAuBound, TheBoundOfZeroDisablesTheGuard) {
    // a bound of zero means "no bound": it is the way to turn the guard
    // off, and it must be honoured exactly.
    auto client_ptr = make_client(0);

    uint16_t sequence = 100;
    for (int i = 0; i < 20; ++i) {
        auto payload = make_fu_payload(1, /*start=*/i == 0, /*end=*/false, 8192);
        auto rtp = make_rtp(sequence++, 90000 * i, payload);
        vp_media_packet out;
        vp_rtsp_client_test_access::depacketize(*client_ptr, rtp, out);
    }

    EXPECT_EQ(client_ptr->oversized_access_units(), static_cast<uint64_t>(0))
        << "a bound of zero must disable the guard";
    EXPECT_GT(vp_rtsp_client_test_access::access_unit_size(*client_ptr), 0u)
        << "the access unit must have grown when the guard is off";
}
