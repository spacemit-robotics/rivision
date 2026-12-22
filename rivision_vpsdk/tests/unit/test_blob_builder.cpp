// ---------------------------------------------------------------------------
// test_blob_builder.cpp -- the unit tests of the builder of the tensor.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// the builder REPLACES cv::dnn::blobFromImages, and it is only allowed to
// do that if the tensor it produces is IDENTICAL, bit for bit, to the one
// of the opencv.
//
// a difference of one ulp in the tensor is a difference in the detections:
// the boxes move, the scores change, and the product looks like it works
// but it does not reproduce the reference.
//
// the tests below assert the identity on real pictures, and they cover
// the guards (the wrong size, the wrong number of channels) and the pool
// (the aliasing).
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include <opencv2/core.hpp>
#include <opencv2/dnn.hpp>
#include <opencv2/imgproc.hpp>

#include <cmath>
#include <vector>

#include "vp/utils/vp_blob_builder.h"

using vp_utils::vp_blob_builder;
using vp_utils::vp_blob_normalization;

namespace {

// build a deterministic picture: the content must not be random, so that
// a failure can be reproduced.
cv::Mat make_picture(int width, int height, int seed) {
    cv::Mat picture(height, width, CV_8UC3);
    for (int y = 0; y < height; ++y) {
        for (int x = 0; x < width; ++x) {
            const auto b = static_cast<uint8_t>((x * 3 + seed) & 0xFF);
            const auto g = static_cast<uint8_t>((y * 5 + seed) & 0xFF);
            const auto r = static_cast<uint8_t>((x + y + seed) & 0xFF);
            picture.at<cv::Vec3b>(y, x) = cv::Vec3b(b, g, r);
        }
    }
    return picture;
}

// the reference: the tensor of the opencv.
cv::Mat reference_blob(const std::vector<cv::Mat>& pictures,
                        int width,
                        int height,
                        const vp_blob_normalization& normalization) {
    std::vector<cv::Mat> samples;
    samples.reserve(pictures.size());
    for (const auto& picture : pictures) {
        cv::Mat resized;
        cv::resize(picture, resized, cv::Size(width, height));
        samples.push_back(resized);
    }

    // the opencv does not know about the swap of the channels: the
    // comparison is done with the same convention on the two sides.
    if (normalization.swap_rb) {
        for (auto& sample : samples) {
            cv::cvtColor(sample, sample, cv::COLOR_BGR2RGB);
        }
    }

    return cv::dnn::blobFromImages(samples, normalization.scale,
                                    cv::Size(width, height), normalization.mean,
                                    false, false);
}

} // namespace

// ---------------------------------------------------------------------------
// THE SHAPE OF A TENSOR, IN A WAY THAT WORKS ON EVERY VERSION OF THE OPENCV.
//
// WHY THIS HELPER EXISTS:
//
// the test compares the tensor of the builder with the tensor of the
// opencv, and the shape of a 4D matrix must be read WITHOUT the
// `Mat::size()` of the opencv:
//
//   - opencv 4.x: `Mat::size()` is a `MatSize`, and `MatSize::operator()`
//     asserts `dims() <= 2` with a **CV_DbgAssert**, which is a NO-OP
//     unless the library was built with `_DEBUG`.  the release build of
//     the x86_64 host therefore reads a garbage `Size` and the test
//     passes by LUCK.
//   - opencv 5.0: `Mat::size()` is a `MatShape`, and `MatShape::operator()`
//     asserts `dims <= 2` with a **CV_Assert**, which is ALWAYS active.
//     the same read throws.
//
// so the read of the shape is a **VERSION DEPENDENT TRAP**: the code
// compiles on both, it throws on one of them, and it is SILENTLY WRONG on
// the other one.  the helper below reads the shape in a way that is
// CORRECT on every version:
//
//   - `Mat::shape()` exists on opencv 5.0 and returns a `MatShape` whose
//     `vec()` gives the dimensions;
//   - on opencv 4.x, `Mat::shape()` does NOT exist, so the `size[N]`
//     subscript is used, and it is correct there.
//
// the point of the helper is not only to make the test pass: it is to
// make the test compare the shapes that it MEANS to compare, on the
// platform of the product (the board, opencv 5.0).
// ---------------------------------------------------------------------------
std::vector<int> tensor_shape(const cv::Mat& tensor) {
#if CV_VERSION_MAJOR >= 5
    return tensor.shape().vec();
#else
    std::vector<int> shape;
    for (int i = 0; i < tensor.dims; ++i) {
        shape.push_back(tensor.size[i]);
    }
    return shape;
#endif
}

// ---------------------------------------------------------------------------
// the identity with the opencv.
// ---------------------------------------------------------------------------

TEST(BlobBuilder, TheTensorIsIdenticalToTheOneOfOpencv) {
    const int width = 32;
    const int height = 32;

    std::vector<cv::Mat> pictures = {
        make_picture(width, height, 1),
        make_picture(width, height, 2),
        make_picture(width, height, 3),
    };

    vp_blob_normalization normalization;
    normalization.scale = 1.0f / 255.0f;
    normalization.mean = cv::Scalar(0, 0, 0);
    normalization.swap_rb = false;

    vp_blob_builder builder;
    cv::Mat blob;
    cv::Mat buffer;
    ASSERT_TRUE(builder.build(pictures, width, height, normalization, blob, buffer));

    const cv::Mat reference = reference_blob(pictures, width, height, normalization);

    ASSERT_EQ(tensor_shape(blob), tensor_shape(reference));
    ASSERT_EQ(blob.type(), reference.type());

    // the comparison must be EXACT: the contract is the identity.
    for (int i = 0; i < blob.size[0]; ++i) {
        for (int j = 0; j < blob.size[1]; ++j) {
            for (int k = 0; k < blob.size[2]; ++k) {
                for (int l = 0; l < blob.size[3]; ++l) {
                    const float* a = blob.ptr<float>(i, j);
                    const float* b = reference.ptr<float>(i, j);
                    EXPECT_EQ(a[k * blob.size[3] + l], b[k * reference.size[3] + l])
                        << "at (" << i << ", " << j << ", " << k << ", " << l << ")";
                }
            }
        }
    }

    builder.give_back(buffer);
}

TEST(BlobBuilder, TheTensorIsIdenticalWithAMeanAndAScale) {
    const int width = 16;
    const int height = 16;

    std::vector<cv::Mat> pictures = {
        make_picture(width, height, 7),
        make_picture(width, height, 8),
    };

    vp_blob_normalization normalization;
    normalization.scale = 0.5f;
    normalization.mean = cv::Scalar(128, 130, 132);
    normalization.swap_rb = false;

    vp_blob_builder builder;
    cv::Mat blob;
    cv::Mat buffer;
    ASSERT_TRUE(builder.build(pictures, width, height, normalization, blob, buffer));

    const cv::Mat reference = reference_blob(pictures, width, height, normalization);

    ASSERT_EQ(tensor_shape(blob), tensor_shape(reference));
    const auto* a = blob.ptr<float>();
    const auto* b = reference.ptr<float>();
    for (size_t i = 0; i < blob.total(); ++i) {
        EXPECT_EQ(a[i], b[i]) << "at " << i;
    }

    builder.give_back(buffer);
}

TEST(BlobBuilder, TheTensorIsIdenticalWithTheSwapOfTheChannels) {
    const int width = 16;
    const int height = 16;

    std::vector<cv::Mat> pictures = {make_picture(width, height, 11)};

    vp_blob_normalization normalization;
    normalization.scale = 1.0f / 255.0f;
    normalization.mean = cv::Scalar(0, 0, 0);
    normalization.swap_rb = true;

    vp_blob_builder builder;
    cv::Mat blob;
    cv::Mat buffer;
    ASSERT_TRUE(builder.build(pictures, width, height, normalization, blob, buffer));

    const cv::Mat reference = reference_blob(pictures, width, height, normalization);

    ASSERT_EQ(blob.total(), reference.total());
    const auto* a = blob.ptr<float>();
    const auto* b = reference.ptr<float>();
    for (size_t i = 0; i < blob.total(); ++i) {
        EXPECT_EQ(a[i], b[i]) << "at " << i;
    }

    builder.give_back(buffer);
}

TEST(BlobBuilder, TheStandardDeviationIsAppliedOnBothPaths) {
    // THE CONTRACT: the std is applied when it is a REAL one, and the FAST
    // path and the FALLBACK (opencv) path must produce the SAME tensor.
    //
    // it used to be "the std is never applied" (the historical videopipe
    // kept an empty "divide by std" block).  it is now applied: a clip
    // tower is trained with its own std, and feeding it the raw samples
    // gives wrong embeddings SILENTLY.
    const int width = 8;
    const int height = 8;

    std::vector<cv::Mat> pictures = {make_picture(width, height, 5)};

    vp_blob_normalization with_std;
    with_std.scale = 1.0f;
    with_std.mean = cv::Scalar(0, 0, 0);
    with_std.std = cv::Scalar(2.0f, 4.0f, 8.0f);

    // the same pictures without the std: the reference.
    vp_blob_normalization without_std = with_std;
    without_std.std = cv::Scalar(1, 1, 1);

    vp_blob_builder builder;
    cv::Mat blob_std;
    cv::Mat buffer_std;
    ASSERT_TRUE(builder.build(pictures, width, height, with_std, blob_std, buffer_std));
    cv::Mat blob_plain;
    cv::Mat buffer_plain;
    ASSERT_TRUE(builder.build(pictures, width, height, without_std, blob_plain, buffer_plain));

    // the fast path divided each channel by its std.
    const int plane = width * height;
    const float stds[3] = {2.0f, 4.0f, 8.0f};
    for (int c = 0; c < 3; c++) {
        for (int i = 0; i < plane; i++) {
            EXPECT_NEAR(blob_std.ptr<float>()[c * plane + i],
                        blob_plain.ptr<float>()[c * plane + i] / stds[c], 1e-6f)
                << "the channel " << c << " at " << i << " is not the sample / std";
        }
    }

    // the FALLBACK path applies it too: the same pictures, through opencv (a
    // batch of pictures of DIFFERENT sizes is refused by the fast path).
    cv::Mat other;
    cv::resize(pictures[0], other, cv::Size(width + 1, height + 1));
    std::vector<cv::Mat> mixed = {pictures[0], other};
    cv::Mat blob_fallback_std;
    cv::Mat buffer_fallback_std;
    ASSERT_TRUE(builder.build(mixed, width, height, with_std,
                              blob_fallback_std, buffer_fallback_std));
    cv::Mat blob_fallback_plain;
    cv::Mat buffer_fallback_plain;
    ASSERT_TRUE(builder.build(mixed, width, height, without_std,
                              blob_fallback_plain, buffer_fallback_plain));
    ASSERT_EQ(blob_fallback_std.total(), blob_fallback_plain.total());
    for (int c = 0; c < 3; c++) {
        for (int i = 0; i < plane; i++) {
            // the first picture of the batch.
            EXPECT_NEAR(blob_fallback_std.ptr<float>()[c * plane + i],
                        blob_fallback_plain.ptr<float>()[c * plane + i] / stds[c], 1e-3f)
                << "the fallback, the channel " << c << " at " << i;
        }
    }

    builder.give_back(buffer_std);
    builder.give_back(buffer_plain);
    builder.give_back(buffer_fallback_std);
    builder.give_back(buffer_fallback_plain);
}

// ---------------------------------------------------------------------------
// the guards.
// ---------------------------------------------------------------------------

TEST(BlobBuilder, APictureWithTheWrongSizeGoesThroughTheFallback) {
    const int width = 32;
    const int height = 32;

    // a picture that is not the size of the input of the network: the
    // FAST path is refused, and the FALLBACK (the module of the opencv)
    // resizes it.
    //
    // the result is still a valid tensor: the caller does not have to
    // know which path was taken.
    std::vector<cv::Mat> pictures = {make_picture(16, 16, 1)};

    vp_blob_normalization normalization;
    normalization.scale = 1.0f / 255.0f;

    vp_blob_builder builder;
    cv::Mat blob;
    cv::Mat buffer;
    ASSERT_TRUE(builder.build(pictures, width, height, normalization, blob, buffer));

    ASSERT_EQ(blob.dims, 4);
    EXPECT_EQ(blob.size[0], 1);
    EXPECT_EQ(blob.size[2], height);
    EXPECT_EQ(blob.size[3], width);

    // the fallback allocates a matrix that the caller owns: the buffer is
    // empty, and give_back() must not be called with it.
    EXPECT_TRUE(buffer.empty());
}

TEST(BlobBuilder, AGrayscalePictureGoesThroughTheFallback) {
    const int width = 16;
    const int height = 16;

    cv::Mat gray(height, width, CV_8UC1, cv::Scalar(128));
    std::vector<cv::Mat> pictures = {gray};

    vp_blob_normalization normalization;
    vp_blob_builder builder;
    cv::Mat blob;
    cv::Mat buffer;
    EXPECT_TRUE(builder.build(pictures, width, height, normalization, blob, buffer));
    EXPECT_EQ(blob.dims, 4);
}

TEST(BlobBuilder, AnEmptyBatchIsRefused) {
    vp_blob_normalization normalization;
    vp_blob_builder builder;
    cv::Mat blob;
    cv::Mat buffer;
    EXPECT_FALSE(builder.build(std::vector<cv::Mat>(), 16, 16, normalization, blob, buffer));
}

TEST(BlobBuilder, ASizeThatIsNotPositiveIsRefused) {
    const int width = 16;
    const int height = 16;
    std::vector<cv::Mat> pictures = {make_picture(width, height, 1)};

    vp_blob_normalization normalization;
    vp_blob_builder builder;
    cv::Mat blob;
    cv::Mat buffer;
    EXPECT_FALSE(builder.build(pictures, 0, height, normalization, blob, buffer));
    EXPECT_FALSE(builder.build(pictures, width, -1, normalization, blob, buffer));
}

// ---------------------------------------------------------------------------
// the pool of the buffers.
// ---------------------------------------------------------------------------

TEST(BlobBuilder, TheBuffersAreReused) {
    const int width = 16;
    const int height = 16;

    std::vector<cv::Mat> pictures = {make_picture(width, height, 1)};

    vp_blob_normalization normalization;
    vp_blob_builder builder;

    cv::Mat blob;
    cv::Mat buffer;
    ASSERT_TRUE(builder.build(pictures, width, height, normalization, blob, buffer));
    const int64_t allocations = builder.allocation_count();

    builder.give_back(buffer);

    cv::Mat blob2;
    cv::Mat buffer2;
    ASSERT_TRUE(builder.build(pictures, width, height, normalization, blob2, buffer2));

    // the buffer was given back: it must be reused, and NOT allocated
    // again (the page faults of a fresh 23 MB are expensive).
    EXPECT_EQ(builder.allocation_count(), allocations);

    builder.give_back(buffer2);
}

TEST(BlobBuilder, TheBuffersAreNotSharedWhileTheyAreInUse) {
    // THE ALIASING: the caller builds the next batch WHILE the npu runs
    // the previous one, and the engine reads the tensor in place.  a
    // single reused buffer would be a DATA RACE.
    const int width = 16;
    const int height = 16;

    std::vector<cv::Mat> pictures = {make_picture(width, height, 1)};

    vp_blob_normalization normalization;
    vp_blob_builder builder;

    cv::Mat blob1;
    cv::Mat buffer1;
    ASSERT_TRUE(builder.build(pictures, width, height, normalization, blob1, buffer1));

    cv::Mat blob2;
    cv::Mat buffer2;
    ASSERT_TRUE(builder.build(pictures, width, height, normalization, blob2, buffer2));

    // the two buffers must be DIFFERENT: the first one is still read by
    // the engine.
    EXPECT_NE(buffer1.data, buffer2.data);
    // the builder created the two buffers, and it must not create a
    // third one for the next batch: the buffers are given back to the
    // pool and reused.
    EXPECT_EQ(builder.live_buffer_count(), 2);

    builder.give_back(buffer1);
    builder.give_back(buffer2);
    EXPECT_EQ(builder.live_buffer_count(), 2);

    // the next batch reuses the buffers of the pool: no new one is
    // created.
    cv::Mat blob3;
    cv::Mat buffer3;
    ASSERT_TRUE(builder.build(pictures, width, height, normalization, blob3, buffer3));
    EXPECT_EQ(builder.live_buffer_count(), 2);
    builder.give_back(buffer3);
}

TEST(BlobBuilder, GivingTheSameBufferBackTwiceIsHarmless) {
    const int width = 16;
    const int height = 16;

    std::vector<cv::Mat> pictures = {make_picture(width, height, 1)};

    vp_blob_normalization normalization;
    vp_blob_builder builder;

    cv::Mat blob;
    cv::Mat buffer;
    ASSERT_TRUE(builder.build(pictures, width, height, normalization, blob, buffer));

    builder.give_back(buffer);
    builder.give_back(buffer);
    EXPECT_EQ(builder.live_buffer_count(), 1);
}
// ---------------------------------------------------------------------------
// the STANDARD DEVIATION, with the trap of cv::Scalar(1).
//
// the trap: the scalar that means "there is no std" is cv::Scalar(1), which is
// (1, 0, 0, 0) and NOT (1, 1, 1, 1).  a builder that divides by the raw scalar
// divides the green and the red channels by ZERO, and the tensor becomes full
// of infinities.
//
// the rule: a std that is NOT positive means "no std" (it is 1.0).
// ---------------------------------------------------------------------------
TEST(BlobBuilder, TheStandardDeviationOfTheTrapScalarIsNeutral) {
    const int width = 8;
    const int height = 8;

    std::vector<cv::Mat> pictures = {make_picture(width, height, 3)};

    vp_blob_builder builder;

    // the tensor with the historical "no std" scalar.
    vp_blob_normalization no_std;
    no_std.scale = 1.0f / 255.0f;
    no_std.std = cv::Scalar(1);
    cv::Mat blob_no_std;
    cv::Mat buffer_no_std;
    ASSERT_TRUE(builder.build(pictures, width, height, no_std, blob_no_std, buffer_no_std));

    // (1, 0, 0) means "no std" on every channel: nothing is divided, and the
    // tensor is FINITE.
    for (int i = 0; i < static_cast<int>(blob_no_std.total()); i++) {
        ASSERT_TRUE(std::isfinite(blob_no_std.ptr<float>()[i]))
            << "the element " << i << " is not finite";
    }

    // the same tensor as the one built with the explicit identity std.
    vp_blob_normalization identity;
    identity.scale = 1.0f / 255.0f;
    identity.std = cv::Scalar(1, 1, 1, 1);
    cv::Mat blob_identity;
    cv::Mat buffer_identity;
    ASSERT_TRUE(builder.build(pictures, width, height, identity, blob_identity, buffer_identity));
    for (int i = 0; i < static_cast<int>(blob_no_std.total()); i++) {
        ASSERT_EQ(blob_no_std.ptr<float>()[i], blob_identity.ptr<float>()[i])
            << "the element " << i << " differs from the identity";
    }

    builder.give_back(buffer_no_std);
    builder.give_back(buffer_identity);
}
