/*
 * vp_blob_builder.h
 *
 * the FAST builder of the input tensor of a network.
 *
 * WHY IT EXISTS:
 *
 * the tensor that a network takes is a float32 nchw matrix. the module
 * cv::dnn::blobFromImages builds it, but it is SLOW: on the riscv board
 * of the product, the build of the blob of a batch of five pictures of
 * 640x640 costs 8.4 ms, while the same tensor written by hand costs
 * 2.7 ms (3.1 times less).
 *
 * WHY blobFromImages IS SLOW (the principle):
 *
 * 1. it does NOT reuse its output: it allocates a new matrix of
 *    batch*3*H*W*4 bytes every time (23.4 MB for a batch of five), and
 *    the page faults of a fresh 23 MB are paid at every batch,
 *
 * 2. its generic path is written for the WHOLE cv::Mat zoo: it accepts
 *    any number of channels, any depth, any sub-matrix, and it goes
 *    through a generic per-pixel dispatch. the pipeline, on the other
 *    hand, always has the SAME shape: a bgr8 picture of the size of the
 *    network input, and the specialization of that shape is 3 times
 *    faster,
 *
 * 3. it does the conversion channel by channel, and the write of the
 *    three planes of a destination is a strided write (a plane of
 *    H*W floats every third of the row). the hand written version
 *    writes the three planes one after the other, contiguously.
 *
 * WHY THE RESULT IS THE SAME (the contract):
 *
 * the builder below produces the tensor that blobFromImages produces,
 * BIT FOR BIT: the check of blob_builder_check.cpp asserts that the
 * difference is exactly 0 on every sample of the tensor.
 *
 * the formula is the one of blobFromImages for the case that the
 * pipeline uses (a cv::Mat of 3 channels of 8 bits):
 *
 *     blob[b][c][y][x] = (double)(src[b][y][x][c] - mean[c]) * scale
 *
 * THE STANDARD DEVIATION (the rule):
 *
 * the tensor is ((sample - mean) * scale) / std, per channel.  the std of
 * a channel that is NOT positive means "no std" and it is 1.0: cv::Scalar(1)
 * is (1, 0, 0, 0), and dividing the green and the red channels by zero turns
 * the tensor into infinities.
 *
 * the division is taken ONLY when a channel really has a std: a tensor
 * without one keeps the EXACT arithmetic of cv::dnn::blobFromImages, which
 * is the reference of the equivalence.
 *
 * WHY THE TWO PATHS MUST AGREE: the fast path and the fallback (the opencv
 * module) are chosen per batch, and a model must not see two different
 * tensors depending on the size of the pictures of the moment.
 *
 * WHY THE BUFFERS ARE POOLED AND NOT REUSED IN PLACE (the aliasing):
 *
 * the buffer of the tensor is NOT overwritten by the next build: the
 * caller builds the next batch WHILE the npu runs the previous one, and
 * the io binding of the engine reads the tensor DIRECTLY in the memory
 * of the builder (there is no copy between the blob and the input of
 * the session).
 *
 * a single reused matrix would therefore be a DATA RACE: the merge
 * thread would overwrite the samples that the npu is reading, and the
 * detection would see a half old, half new picture (the boxes jump
 * from one frame to the next).
 *
 * so the builder keeps a POOL of buffers, and it hands out a buffer
 * that nobody else uses. the caller gives it back with give_back()
 * when the inference is over, and the pool gives the same memory back
 * to the next batch.
 *
 * THE PING-PONG:
 *
 * the batch node runs the merge and the inference in two threads:
 *
 *     merge  : build(batch N+1)  ->  give_back(buffer of batch N-1)
 *     worker : infer(batch N)    ->  give_back(buffer of batch N)
 *
 * so TWO buffers are alive at the same time, and the third build waits
 * for a buffer to come back. that is the price of the correctness: it
 * is TWO buffers of 23.4 MB instead of one, and the memory of the
 * process does not grow (the pool never holds more than what the
 * pipeline really needs).
 */

#ifndef VP_BLOB_BUILDER_H
#define VP_BLOB_BUILDER_H

#include <mutex>
#include <vector>

#include <opencv2/core.hpp>

namespace vp_utils {

    // ------------------------------------------------------------------
    // the description of the normalisation.
    // ------------------------------------------------------------------
    struct vp_blob_normalization {
        // the factor that is applied to every sample.
        float scale = 1.0f;

        // the mean that is SUBTRACTED, per channel.
        //
        // it is the mean of the training set: the tensor is
        // (sample - mean) * scale.
        cv::Scalar mean = cv::Scalar();

        // the standard deviation, per channel: the tensor is
        // ((sample - mean) * scale) / std.
        //
        // THE cv::Scalar TRAP:
        //
        // cv::Scalar(1) is (1, 0, 0, 0) and NOT (1, 1, 1, 1): the green and
        // the red channels are ZERO, and a builder that divides by the raw
        // scalar divides them by zero (the tensor becomes full of
        // infinities, and the detection then returns nothing).
        //
        // use effective_std() and never the array directly.
        cv::Scalar std = cv::Scalar(1, 1, 1, 1);

        // true when the red and the blue of the source are swapped.
        //
        // the models are trained on rgb, and the pictures are in bgr: the
        // swap makes the tensor the one that the model expects.
        bool swap_rb = false;

        // true when the mean is really there (the zero mean means that
        // there is no mean at all: subtracting it is a waste).
        //
        // THE cv::Scalar TRAP:
        //
        // cv::Scalar(0) is (0, 0, 0, 0) and NOT (0, 0, 0, 1): the three
        // channels are compared, and the alpha one is ignored.
        bool has_mean() const {
            return mean[0] != 0.0 || mean[1] != 0.0 || mean[2] != 0.0;
        }

        // the std of a channel, with the rule of the "no std":
        //
        // a value that is NOT positive means "no std" and it is 1.0 (a
        // division by nothing).  it is what makes cv::Scalar(1), which is
        // (1, 0, 0, 0), mean "do nothing" instead of "divide two channels
        // by zero".
        float effective_std(int channel) const {
            const double value = std[channel];
            return value > 0.0 ? static_cast<float>(value) : 1.0f;
        }

        // true when at least one channel really has a std: the builder then
        // takes the division path, and a tensor that has no std keeps the
        // EXACT arithmetic of blobFromImages (no extra multiply at all).
        bool has_std() const {
            return effective_std(0) != 1.0f || effective_std(1) != 1.0f ||
                   effective_std(2) != 1.0f;
        }
    };

    // ------------------------------------------------------------------
    // the builder of the blob.
    // ------------------------------------------------------------------
    //
    // it KEEPS its buffers between the calls: the buffers are allocated
    // once, and the next call reuses them. that is the biggest part of
    // the gain: the 23.4 MB of a batch of five are not allocated again
    // at every batch.
    //
    // THE POOL:
    //
    // the builder hands out a buffer that is NOT in use, and the caller
    // gives it back with give_back(). the pool then gives the same
    // memory back to the next batch.
    //
    // it is what makes the reuse safe: the tensor of a batch that the npu
    // is still reading is NEVER overwritten.
    //
    // THE THREADS:
    //
    // the build is done by the MERGE thread and the give back by the
    // INFERENCE thread (the one that owns the session of the npu). the
    // pool is therefore guarded by a mutex: the operations on it are
    // cheap (a few pointers), and they are not in the pixel loop.
    class vp_blob_builder {
    public:
        vp_blob_builder() = default;
        ~vp_blob_builder() = default;

        vp_blob_builder(const vp_blob_builder&) = delete;
        vp_blob_builder& operator=(const vp_blob_builder&) = delete;

        // ------------------------------------------------------------------
        // build the tensor of the pictures.
        //
        // IT RETURNS FALSE ONLY WHEN THERE IS NOTHING TO BUILD: an empty
        // batch, or a size of the network input that is not positive.
        //
        // it does NOT refuse a picture whose size or whose depth is not
        // the one of the network input: the FAST path (the one that
        // writes the samples by hand) is only taken when EVERY picture is
        // a bgr8 one of the size of the input, and the other pictures go
        // through the FALLBACK (the module of the opencv), which resizes
        // them and which is the REFERENCE of the equivalence.
        //
        // the result is therefore the same in the two paths, and the
        // caller does not have to know which one was taken.
        //
        // THE OUTPUT IS A VIEW ON A BUFFER OF THE POOL:
        //
        //   - the BUFFER output is the flat matrix that holds the
        //     samples. the caller must keep it and give it back with
        //     give_back() when the tensor is not read any more,
        //   - the BLOB output is the 4D view of that buffer. the engine
        //     reads it IN PLACE (the io binding binds the memory of the
        //     blob), so it must stay alive until the end of the run.
        //
        // the caller of the fallback path (the module of opencv) gets a
        // matrix that it owns: the buffer output is then empty, and
        // give_back() must not be called with it.
        // ------------------------------------------------------------------
        bool build(const std::vector<cv::Mat>& pictures,
                   int input_width,
                   int input_height,
                   const vp_blob_normalization& normalization,
                   cv::Mat& blob,
                   cv::Mat& buffer);

        // ------------------------------------------------------------------
        // give a buffer back to the pool.
        //
        // it MUST be called when the tensor is not read any more: the
        // tensor of the batch of the npu is read by the engine until the
        // end of the inference.
        //
        // it is safe to call it twice with the same buffer.
        // ------------------------------------------------------------------
        void give_back(const cv::Mat& buffer);

        // ------------------------------------------------------------------
        // the number of the buffers that the builder has CREATED.
        //
        // it is the proof that the aliasing is avoided: it must go to 2
        // when the caller keeps the tensor of a batch while the next one
        // is built (the ping-pong), and it must stay at 2 afterwards,
        // because the buffers are given back to the POOL and reused: it
        // must NOT grow with the number of the batches.
        //
        // (it counts the buffers that EXIST, not the ones that are in
        // use at this instant: the ones that are in the pool are alive
        // and they are ready to be used.)
        // ------------------------------------------------------------------
        int live_buffer_count() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_total_buffers;
        }

        // ------------------------------------------------------------------
        // the number of the times the buffers were (re)allocated.
        //
        // it is the proof that the buffers are reused: it must stay at 1
        // for a pipeline that runs.
        // ------------------------------------------------------------------
        int64_t allocation_count() const {
            std::lock_guard<std::mutex> guard(m_mutex);
            return m_allocations;
        }

    private:
        // the buffers that are not in use.
        //
        // a buffer is a flat float32 matrix: the tensor is a VIEW on it
        // (a reshape), so the data is written once and read in place.
        mutable std::mutex m_mutex;
        std::vector<cv::Mat> m_pool;

        // the number of the buffers that exist (in the pool or out of it).
        int m_total_buffers = 0;

        // the number of the allocations of the buffers.
        int64_t m_allocations = 0;
    };
}

#endif // VP_BLOB_BUILDER_H
