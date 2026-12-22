// ---------------------------------------------------------------------------
// test_media_nal.cpp -- the unit tests of the nal units of the annex b.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// the nal units are the boundary between the network and the decoder: a
// start code that is not found, a key frame that is not seen, a parameter
// set that is missed, and the decoder CONCEALS the error (the macroblock
// mosaic) instead of reporting it.
//
// the tests below cover the cases that were MEASURED as faults on the
// board:
//
//   - an access unit that starts with an sei: the key frame is NOT the
//     first nal unit, and a check that looks at the first unit only
//     misses every real key frame,
//   - a truncated buffer: the splitter must not read past the end,
//   - a buffer with no start code at all: the result must be empty, and
//     the caller must not crash on an empty vector,
//   - the round trip annexb -> avcc -> annexb must be the identity.
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include <cstdint>
#include <vector>

#include "vp/nodes/media/vp_media_common.h"
#include "vp/nodes/media/vp_media_nal.h"

using vp_media::vp_codec_type;
using vp_media::vp_nal_type;

namespace {

// the h264 nal types that the tests use.
constexpr uint8_t kNalSliceNonIdr = 0x01;
constexpr uint8_t kNalSliceIdr = 0x05;
constexpr uint8_t kNalSei = 0x06;
constexpr uint8_t kNalSps = 0x07;
constexpr uint8_t kNalPps = 0x08;
constexpr uint8_t kNalAud = 0x09;

// build an annex b buffer from a list of nal units.
std::vector<uint8_t> build_annexb(const std::vector<std::pair<uint8_t, size_t>>& units,
                                  bool four_byte_start_code = true) {
    std::vector<uint8_t> out;
    for (const auto& unit : units) {
        if (four_byte_start_code) {
            out.push_back(0x00);
            out.push_back(0x00);
            out.push_back(0x00);
            out.push_back(0x01);
        }
        else {
            out.push_back(0x00);
            out.push_back(0x00);
            out.push_back(0x01);
        }
        out.push_back(unit.first);
        for (size_t i = 0; i < unit.second; ++i) {
            out.push_back(static_cast<uint8_t>(0xA0 + (i & 0x0F)));
        }
    }
    return out;
}

} // namespace

// ---------------------------------------------------------------------------
// the splitter.
// ---------------------------------------------------------------------------

TEST(MediaNal, SplitFindsEveryUnit) {
    const auto buffer = build_annexb({
        {kNalAud, 2},
        {kNalSps, 4},
        {kNalPps, 3},
        {kNalSliceIdr, 40},
    });

    const auto units = vp_media::split_annexb(buffer.data(), buffer.size(),
                                              vp_codec_type::h264);

    ASSERT_EQ(units.size(), 4u);
    EXPECT_EQ(units[0].type, vp_nal_type::aud);
    EXPECT_EQ(units[1].type, vp_nal_type::sps);
    EXPECT_EQ(units[2].type, vp_nal_type::pps);
    EXPECT_EQ(units[3].type, vp_nal_type::idr_slice);

    // the start code is EXCLUDED from the unit: the offset points at the
    // nal header byte.
    for (const auto& unit : units) {
        EXPECT_EQ(unit.data()[0], unit.type == vp_nal_type::aud ? kNalAud
                          : unit.type == vp_nal_type::sps  ? kNalSps
                          : unit.type == vp_nal_type::pps  ? kNalPps
                                                           : kNalSliceIdr);
    }
}

TEST(MediaNal, SplitAcceptsThreeByteStartCodes) {
    const auto buffer = build_annexb({
        {kNalSliceIdr, 8},
        {kNalSliceNonIdr, 8},
    }, false);

    const auto units = vp_media::split_annexb(buffer.data(), buffer.size(),
                                              vp_codec_type::h264);

    ASSERT_EQ(units.size(), 2u);
    EXPECT_EQ(units[0].type, vp_nal_type::idr_slice);
    EXPECT_EQ(units[1].type, vp_nal_type::slice);
}

TEST(MediaNal, SplitOnEmptyBufferIsEmpty) {
    const auto units = vp_media::split_annexb(nullptr, 0, vp_codec_type::h264);
    EXPECT_TRUE(units.empty());
}

TEST(MediaNal, SplitWithoutStartCodeIsEmpty) {
    // a buffer that carries bytes but no start code: the caller must be
    // able to handle the empty result without crashing.
    const uint8_t junk[] = {0x41, 0x42, 0x43, 0x44, 0x45};
    const auto units = vp_media::split_annexb(junk, sizeof(junk), vp_codec_type::h264);
    EXPECT_TRUE(units.empty());
}

TEST(MediaNal, SplitIgnoresAUnitWithNoPayload) {
    // a start code at the very end of the buffer: there is no nal header
    // byte, and the unit must not be reported.
    std::vector<uint8_t> buffer = {0x00, 0x00, 0x00, 0x01, kNalSliceIdr};
    buffer.insert(buffer.end(), {0x00, 0x00, 0x00, 0x01});

    const auto units = vp_media::split_annexb(buffer.data(), buffer.size(),
                                              vp_codec_type::h264);

    ASSERT_EQ(units.size(), 1u);
    EXPECT_EQ(units[0].type, vp_nal_type::idr_slice);
}

TEST(MediaNal, SplitIgnoresLeadingZeros) {
    // a stream that starts with a burst of zeros before the first start
    // code: the zeros belong to the start code, and no empty unit must be
    // reported.
    //
    // the buffer is { 00 00 00 00 01, <nal header>, <payload> }: the
    // splitter finds the code at the offset 2 (00 00 01), and it knows
    // that the zero that precedes it makes it a FOUR byte code.
    std::vector<uint8_t> buffer = {0x00, 0x00, 0x00, 0x00, 0x01, kNalSliceIdr, 0x11};

    const auto units = vp_media::split_annexb(buffer.data(), buffer.size(),
                                              vp_codec_type::h264);

    ASSERT_EQ(units.size(), 1u);
    // the payload is the nal header AND the byte that follows it: the
    // unit ends where the next start code begins.
    EXPECT_EQ(units[0].length, 2u);
    EXPECT_EQ(units[0].data()[0], kNalSliceIdr);
}

// ---------------------------------------------------------------------------
// the types of the nal units.
// ---------------------------------------------------------------------------

TEST(MediaNal, GetNalTypeOfAnH264Unit) {
    const uint8_t idr[] = {kNalSliceIdr, 0x00};
    const uint8_t sps[] = {kNalSps, 0x00};
    const uint8_t sei[] = {kNalSei, 0x00};

    EXPECT_EQ(vp_media::get_nal_type(idr, sizeof(idr), vp_codec_type::h264),
              vp_nal_type::idr_slice);
    EXPECT_EQ(vp_media::get_nal_type(sps, sizeof(sps), vp_codec_type::h264),
              vp_nal_type::sps);
    EXPECT_EQ(vp_media::get_nal_type(sei, sizeof(sei), vp_codec_type::h264),
              vp_nal_type::sei);
}

TEST(MediaNal, GetNalTypeOfAnEmptyUnitIsUnspecified) {
    EXPECT_EQ(vp_media::get_nal_type(nullptr, 0, vp_codec_type::h264),
              vp_nal_type::unspecified);
}

TEST(MediaNal, GetNalTypeOfAnH265Unit) {
    // the h265 nal header is two bytes and the type is in the SIX bits
    // that follow the forbidden zero bit: the raw type is (byte >> 1)
    // & 0x3F.
    //
    // the idr_w_radl is the type 19: the first byte is 19 << 1 = 0x26.
    const uint8_t idr_wvcg[] = {0x26, 0x01};
    EXPECT_EQ(vp_media::get_nal_type(idr_wvcg, sizeof(idr_wvcg), vp_codec_type::h265),
              vp_nal_type::h265_irap);

    // the vps is the type 32: the first byte is 32 << 1 = 0x40.
    const uint8_t vps[] = {0x40, 0x01};
    EXPECT_EQ(vp_media::get_nal_type(vps, sizeof(vps), vp_codec_type::h265),
              vp_nal_type::vps);

    // the sps is the type 33: the first byte is 33 << 1 = 0x42.
    const uint8_t sps[] = {0x42, 0x01};
    EXPECT_EQ(vp_media::get_nal_type(sps, sizeof(sps), vp_codec_type::h265),
              vp_nal_type::sps);

    // a trail picture is the type 0: it is a vcl unit, but not a key
    // frame.
    const uint8_t trail[] = {0x00, 0x01};
    EXPECT_EQ(vp_media::get_nal_type(trail, sizeof(trail), vp_codec_type::h265),
              vp_nal_type::h265_slice);
}

TEST(MediaNal, IsVclNal) {
    const uint8_t idr[] = {kNalSliceIdr, 0x00};
    const uint8_t sps[] = {kNalSps, 0x00};

    EXPECT_TRUE(vp_media::is_vcl_nal(idr, sizeof(idr), vp_codec_type::h264));
    EXPECT_FALSE(vp_media::is_vcl_nal(sps, sizeof(sps), vp_codec_type::h264));
}

TEST(MediaNal, IsKeyFrameNal) {
    const uint8_t idr[] = {kNalSliceIdr, 0x00};
    const uint8_t slice[] = {kNalSliceNonIdr, 0x00};

    EXPECT_TRUE(vp_media::is_key_frame_nal(idr, sizeof(idr), vp_codec_type::h264));
    EXPECT_FALSE(vp_media::is_key_frame_nal(slice, sizeof(slice), vp_codec_type::h264));
}

// ---------------------------------------------------------------------------
// the key frame of an ACCESS UNIT.
// ---------------------------------------------------------------------------

TEST(MediaNal, AccessUnitHasKeyFrameWhenTheIdrIsNotTheFirstUnit) {
    // THE CASE THAT MATTERS: a real key frame starts with an aud, an sei
    // and the parameter sets, and the idr comes AFTER them.
    //
    // a check that only looks at the FIRST nal unit of the access unit
    // misses every key frame of a real camera, and the skip interval of
    // the decoder then drops the key frames: the stream publishes nothing.
    const auto buffer = build_annexb({
        {kNalAud, 2},
        {kNalSei, 10},
        {kNalSps, 4},
        {kNalPps, 3},
        {kNalSliceIdr, 100},
    });

    EXPECT_FALSE(vp_media::access_unit_has_key_frame(buffer.data(), buffer.size(),
                                                      vp_codec_type::h264)
                     ? false
                     : true);
    EXPECT_TRUE(vp_media::access_unit_has_key_frame(buffer.data(), buffer.size(),
                                                     vp_codec_type::h264));
}

TEST(MediaNal, AccessUnitWithoutIdrHasNoKeyFrame) {
    const auto buffer = build_annexb({
        {kNalAud, 2},
        {kNalSliceNonIdr, 100},
    });

    EXPECT_FALSE(vp_media::access_unit_has_key_frame(buffer.data(), buffer.size(),
                                                      vp_codec_type::h264));
}

TEST(MediaNal, AccessUnitWithoutParamSetsHasNoKeyFrame) {
    // an access unit that carries only an sps and a pps is NOT a key
    // frame: the picture itself is missing.
    const auto buffer = build_annexb({
        {kNalSps, 4},
        {kNalPps, 3},
    });

    EXPECT_FALSE(vp_media::access_unit_has_key_frame(buffer.data(), buffer.size(),
                                                      vp_codec_type::h264));
}

// ---------------------------------------------------------------------------
// the parameter sets.
// ---------------------------------------------------------------------------

TEST(MediaNal, CollectParamSetsFindsTheThreeSets) {
    const auto buffer = build_annexb({
        {kNalSps, 4},
        {kNalPps, 3},
        {kNalSliceIdr, 20},
    });

    vp_media::vp_param_sets sets;
    EXPECT_TRUE(vp_media::collect_param_sets(buffer.data(), buffer.size(),
                                              vp_codec_type::h264, sets));
    // the set is stored WITH its nal header byte: the decoder expects the
    // header, and the size is the size of the nal unit.
    EXPECT_EQ(sets.sps_size(), 5u);
    EXPECT_EQ(sets.pps_size(), 4u);
    EXPECT_TRUE(sets.complete(vp_codec_type::h264));
}

TEST(MediaNal, CollectParamSetsAccumulatesAcrossCalls) {
    // the sets of a stream can arrive in DIFFERENT access units: the
    // function must accumulate them and leave the ones it did not find
    // untouched.
    const auto sps_only = build_annexb({{kNalSps, 6}});
    const auto pps_only = build_annexb({{kNalPps, 5}});

    vp_media::vp_param_sets sets;
    EXPECT_TRUE(vp_media::collect_param_sets(sps_only.data(), sps_only.size(),
                                              vp_codec_type::h264, sets));
    EXPECT_FALSE(sets.complete(vp_codec_type::h264));

    EXPECT_TRUE(vp_media::collect_param_sets(pps_only.data(), pps_only.size(),
                                              vp_codec_type::h264, sets));
    EXPECT_TRUE(sets.complete(vp_codec_type::h264));
    // the sps of the first call was NOT lost by the second one.
    EXPECT_EQ(sets.sps_size(), 7u);
    EXPECT_EQ(sets.pps_size(), 6u);
}

TEST(MediaNal, CollectParamSetsOnAnEmptyBufferChangesNothing) {
    vp_media::vp_param_sets sets;
    EXPECT_FALSE(vp_media::collect_param_sets(nullptr, 0, vp_codec_type::h264, sets));
    EXPECT_EQ(sets.sps_size(), 0u);
    EXPECT_EQ(sets.pps_size(), 0u);
}

TEST(MediaNal, HasParamSets) {
    const auto with_sets = build_annexb({{kNalSps, 4}});
    const auto without_sets = build_annexb({{kNalSliceIdr, 4}});

    EXPECT_TRUE(vp_media::has_param_sets(with_sets.data(), with_sets.size(),
                                         vp_codec_type::h264));
    EXPECT_FALSE(vp_media::has_param_sets(without_sets.data(), without_sets.size(),
                                           vp_codec_type::h264));
}

// ---------------------------------------------------------------------------
// the conversion annexb <-> avcc.
// ---------------------------------------------------------------------------

TEST(MediaNal, AnnexbToAvccRoundTripIsTheIdentity) {
    const auto buffer = build_annexb({
        {kNalSps, 7},
        {kNalPps, 3},
        {kNalSliceIdr, 21},
    });

    std::vector<uint8_t> avcc(buffer.size() + 16, 0xEE);
    const size_t avcc_size = vp_media::annexb_to_avcc(buffer.data(), buffer.size(),
                                                      avcc.data(), avcc.size());
    ASSERT_GT(avcc_size, 0u);

    std::vector<uint8_t> back(avcc_size + 32, 0xEE);
    const size_t back_size = vp_media::avcc_to_annexb(avcc.data(), avcc_size,
                                                      back.data(), back.size());
    ASSERT_GT(back_size, 0u);

    // the round trip must give the SAME bytes: the start codes are the
    // same (four bytes) and the payloads are the same.
    ASSERT_EQ(back_size, buffer.size());
    EXPECT_EQ(std::vector<uint8_t>(back.begin(), back.begin() + back_size), buffer);
}

TEST(MediaNal, AnnexbToAvccStopsAtTheCapacity) {
    const auto buffer = build_annexb({{kNalSliceIdr, 100}});

    // a capacity of four bytes: the length prefix fits, and the payload
    // does not.  the function must not overrun the buffer.
    std::vector<uint8_t> out(4, 0xEE);
    const size_t written = vp_media::annexb_to_avcc(buffer.data(), buffer.size(),
                                                    out.data(), out.size());
    EXPECT_LE(written, out.size());
}

TEST(MediaNal, AvccToAnnexbStopsAtTheCapacity) {
    const std::vector<uint8_t> avcc = {0x00, 0x00, 0x00, 0x02, 0x41, 0x42};

    std::vector<uint8_t> out(5, 0xEE);
    const size_t written = vp_media::avcc_to_annexb(avcc.data(), avcc.size(),
                                                    out.data(), out.size());
    EXPECT_LE(written, out.size());
}

TEST(MediaNal, AnnexbToAvccOnAnEmptyBuffer) {
    std::vector<uint8_t> out(16, 0xEE);
    EXPECT_EQ(vp_media::annexb_to_avcc(nullptr, 0, out.data(), out.size()), 0u);
}

// ---------------------------------------------------------------------------
// the base64.
// ---------------------------------------------------------------------------

TEST(MediaNal, Base64RoundTrip) {
    const uint8_t data[] = {0x00, 0x01, 0x02, 0xFD, 0xFE, 0xFF, 0x10};

    const std::string encoded = vp_media::base64_encode(data, sizeof(data));
    EXPECT_FALSE(encoded.empty());

    const auto decoded = vp_media::base64_decode(encoded);
    ASSERT_EQ(decoded.size(), sizeof(data));
    EXPECT_EQ(std::vector<uint8_t>(decoded.begin(), decoded.end()),
              std::vector<uint8_t>(data, data + sizeof(data)));
}

TEST(MediaNal, Base64OfAnEmptyBuffer) {
    EXPECT_TRUE(vp_media::base64_encode(nullptr, 0).empty());
    EXPECT_TRUE(vp_media::base64_decode("").empty());
}

TEST(MediaNal, Base64DecodeSkipsTheInvalidCharacters) {
    // a base64 with a line break in it (the sdp sometimes wraps the
    // parameter sets): the invalid characters must be skipped, and not
    // counted.
    const std::string with_space = "QUJD\nREVG";
    const auto decoded = vp_media::base64_decode(with_space);
    EXPECT_EQ(std::string(decoded.begin(), decoded.end()), "ABCDEF");
}
