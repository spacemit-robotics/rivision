// ---------------------------------------------------------------------------
// test_utils.cpp -- the unit tests of the utilities of the sdk.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// the string_format is the function that builds EVERY message of the sdk
// (the logs, the warnings, the errors), and it used to have a defect that
// was found by the sanitizer: it computed the size of the buffer with
// snprintf(nullptr, 0, ...) and then allocated a VARIABLE LENGTH ARRAY on
// the stack.
//
// the defect was a stack overflow: when snprintf returns a NEGATIVE value
// (an encoding error), the size became 1 + (size_t)(-1), that is 18
// exabytes, and the array was allocated on the stack.
//
// the tests below cover:
//
//   - the normal formats (the integers, the strings, the doubles),
//   - the zero argument overload (the one that no longer goes through
//     snprintf, and that no longer triggers -Wformat-security),
//   - the null pointer (it must not crash),
//   - a format that produces a very long string (the buffer must grow,
//     and the stack must stay untouched),
//   - the other utilities (the split, the round, the padding, the time).
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include <chrono>
#include <cmath>
#include <string>
#include <vector>

#include "vp/utils/vp_utils.h"

using vp_utils::string_format;

// ---------------------------------------------------------------------------
// the format of the strings.
// ---------------------------------------------------------------------------

TEST(Utils, StringFormatWithAnInteger) {
    EXPECT_EQ(string_format("the camera %d is up", 3), "the camera 3 is up");
}

TEST(Utils, StringFormatWithSeveralArguments) {
    EXPECT_EQ(string_format("%s has %d objects at %.2f", "camera 0", 12, 4.5),
              "camera 0 has 12 objects at 4.50");
}

TEST(Utils, StringFormatWithAStringAndAPointer) {
    const char* name = "node";
    EXPECT_EQ(string_format("[%s] the message", name), "[node] the message");
}

TEST(Utils, StringFormatWithoutArgumentsCopiesTheString) {
    // the overload without arguments does NOT go through snprintf: it is a
    // plain copy, and the "%%" is unescaped.
    EXPECT_EQ(string_format("a plain message"), "a plain message");
    EXPECT_EQ(string_format("100%% sure"), "100% sure");
    EXPECT_EQ(string_format(""), "");
}

TEST(Utils, StringFormatOnANullFormatIsEmpty) {
    // a null format must not crash: the sdk calls it with the result of
    // a function that may fail.
    EXPECT_EQ(string_format(static_cast<const char*>(nullptr)), "");
    EXPECT_EQ(string_format(static_cast<const char*>(nullptr), 1), "");
}

TEST(Utils, StringFormatGrowsTheBufferWithoutTouchingTheStack) {
    // a format that produces a LONG string: the old implementation
    // allocated a variable length array on the stack of that size, and
    // the stack of a thread of the pipeline is not big.
    const std::string long_text(4096, 'x');
    const std::string result = string_format("%s", long_text.c_str());

    EXPECT_EQ(result.size(), long_text.size());
    EXPECT_EQ(result, long_text);
}

TEST(Utils, StringFormatWithAVeryLongFormat) {
    // the same with a format that is long: the result must be exact.
    const std::string format = std::string(1000, 'a') + "%d" + std::string(1000, 'b');
    const std::string result = string_format(format.c_str(), 42);

    EXPECT_EQ(result.size(), 2000u + 2u);
    EXPECT_NE(result.find("42"), std::string::npos);
}

// ---------------------------------------------------------------------------
// the other utilities.
// ---------------------------------------------------------------------------

TEST(Utils, EndsWith) {
    EXPECT_TRUE(vp_utils::ends_with("video.mp4", ".mp4"));
    EXPECT_FALSE(vp_utils::ends_with("video.mp4", ".mkv"));
    EXPECT_FALSE(vp_utils::ends_with("mp4", "video.mp4"));
    EXPECT_TRUE(vp_utils::ends_with("same", "same"));
}

TEST(Utils, StringSplit) {
    const auto tokens = vp_utils::string_split("a,b,c", ',');
    ASSERT_EQ(tokens.size(), 3u);
    EXPECT_EQ(tokens[0], "a");
    EXPECT_EQ(tokens[1], "b");
    EXPECT_EQ(tokens[2], "c");
}

TEST(Utils, StringSplitOnAnEmptyStringGivesNoToken) {
    EXPECT_TRUE(vp_utils::string_split("", ',').empty());
}

TEST(Utils, RoundAny) {
    EXPECT_EQ(vp_utils::round_any(1.2345, 2), "1.23");
    EXPECT_EQ(vp_utils::round_any(1.0, 2), "1");
    EXPECT_EQ(vp_utils::round_any(0.0, 2), "0");
}

TEST(Utils, SetWidthAndFillPadsOnTheRight) {
    // the signature is (text, width, fill, fill_left): the fill is the
    // character of the padding, and the flag says on which side.
    EXPECT_EQ(vp_utils::set_width_and_fill("ab", 5, ' ', false), "ab   ");
}

TEST(Utils, SetWidthAndFillPadsOnTheLeft) {
    EXPECT_EQ(vp_utils::set_width_and_fill("ab", 5, ' ', true), "   ab");
}

TEST(Utils, SetWidthAndFillZeroPadsByDefault) {
    // the default of the fill is the zero: it is the padding of the
    // numbers (the month, the day, the hour) in time_format.
    EXPECT_EQ(vp_utils::set_width_and_fill("5", 2), "05");
    EXPECT_EQ(vp_utils::set_width_and_fill("12", 2), "12");
}

TEST(Utils, SetWidthAndFillDoesNotTruncateWhenTheTextIsTooLong) {
    // the padding is for the ALIGNMENT, not for the truncation: a text
    // that is longer than the width stays as it is.
    //
    // (it is what the callers of the sdk need: the time parts are
    // padded, and a value that is already too long is not cut in half.)
    EXPECT_EQ(vp_utils::set_width_and_fill("abcdefgh", 5, ' ', false), "abcdefgh");
}

TEST(Utils, UnixTimeToCivil) {
    std::tm out{};
    // the epoch: 1970-01-01 00:00:00 UTC.
    ASSERT_TRUE(vp_utils::unix_time_to_civil(0, out));
    EXPECT_EQ(out.tm_year, 70);
    EXPECT_EQ(out.tm_mon, 0);
    EXPECT_EQ(out.tm_mday, 1);
}

TEST(Utils, UnixTimeToCivilOfAKnownDate) {
    std::tm out{};
    // 2024-01-01 00:00:00 UTC.
    ASSERT_TRUE(vp_utils::unix_time_to_civil(1704067200, out));
    EXPECT_EQ(out.tm_year, 124);
    EXPECT_EQ(out.tm_mon, 0);
    EXPECT_EQ(out.tm_mday, 1);
}

TEST(Utils, TimeFormatProducesTheExpectedShape) {
    const auto now = std::chrono::system_clock::now();
    const std::string formatted = vp_utils::time_format(now);

    // the shape is <year>-<mon>-<day> <hour>:<min>:<sec>.<mili>
    EXPECT_EQ(formatted.size(), 23u);
    EXPECT_EQ(formatted[4], '-');
    EXPECT_EQ(formatted[7], '-');
    EXPECT_EQ(formatted[10], ' ');
    EXPECT_EQ(formatted[13], ':');
    EXPECT_EQ(formatted[16], ':');
    EXPECT_EQ(formatted[19], '.');
}
