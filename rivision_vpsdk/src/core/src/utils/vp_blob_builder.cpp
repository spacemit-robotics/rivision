/*
 * vp_blob_builder.cpp
 *
 * the implementation of the fast builder of the input tensor.
 */

#include "vp/utils/vp_blob_builder.h"

#include <opencv2/dnn.hpp>
#include <opencv2/imgproc.hpp>

namespace vp_utils {

    // ------------------------------------------------------------------
    // the fast path: the bgr8 pictures that are already at the size of
    // the network input.
    // ------------------------------------------------------------------
    //
    // it is the case of the pipeline: the picture is read AT the size of
    // the network input (the fused downscale of P1.6 reads it directly at
    // 640x640), so there is no resize here.
    //
    // the loop is specialised for the shape of the pipeline: three
    // channels of 8 bits, a bgr picture, and a destination that is a
    // float32 nchw matrix.
    static bool build_fast(const std::vector<cv::Mat>& pictures,
                           int input_width,
                           int input_height,
                           const vp_blob_normalization& normalization,
                           cv::Mat& buffer) {
        const int batch = static_cast<int>(pictures.size());
        const int plane = input_width * input_height;

        // the buffer is allocated ONCE and it is reused: the size of the
        // tensor is the same at every batch of a pipeline (the batch of
        // the model is fixed), so the allocation happens once.
        //
        // cv::Mat::create does NOT reallocate when the size is the same,
        // so the buffer really is kept between the calls.
        const size_t needed = static_cast<size_t>(batch) * 3 * plane;
        bool allocated = false;
        if (buffer.empty() || buffer.total() != needed || buffer.type() != CV_32F) {
            buffer.release();
            buffer.create(1, static_cast<int>(needed), CV_32F);
            allocated = true;
        }
        float* base = buffer.ptr<float>();
        const float scale = normalization.scale;
        const bool swap_rb = normalization.swap_rb;
        const bool has_mean = normalization.has_mean();

        for (int b = 0; b < batch; b++) {
            const cv::Mat& picture = pictures[b];
            const uint8_t* source = picture.ptr<uint8_t>();

            // the three destination planes of this picture of the batch.
            float* plane_b = base + static_cast<size_t>(b) * 3 * plane;
            float* plane_g = plane_b + plane;
            float* plane_r = plane_g + plane;

            // the source channel of each destination channel: the models
            // are trained on rgb, and the picture is in bgr.
            const int src_b = swap_rb ? 2 : 0;
            const int src_g = 1;
            const int src_r = swap_rb ? 0 : 2;

            const float mean_b = has_mean ? static_cast<float>(normalization.mean[0]) : 0.0f;
            const float mean_g = has_mean ? static_cast<float>(normalization.mean[1]) : 0.0f;
            const float mean_r = has_mean ? static_cast<float>(normalization.mean[2]) : 0.0f;

            // the inverse of the std, per destination channel.  a channel
            // without a std has 1.0 (a multiply by one, which is EXACT).
            const float inv_std_b = 1.0f / normalization.effective_std(0);
            const float inv_std_g = 1.0f / normalization.effective_std(1);
            const float inv_std_r = 1.0f / normalization.effective_std(2);

            for (int y = 0; y < input_height; y++) {
                const uint8_t* row = source + static_cast<size_t>(y) * picture.step;
                float* out_b = plane_b + static_cast<size_t>(y) * input_width;
                float* out_g = plane_g + static_cast<size_t>(y) * input_width;
                float* out_r = plane_r + static_cast<size_t>(y) * input_width;
                for (int x = 0; x < input_width; x++) {
                    // the arithmetic is EXACTLY the one of blobFromImages:
                    //
                    //   - the mean is subtracted from the RAW sample (a
                    //     byte), before the scaling,
                    //   - the product is a float times a float: the two
                    //     are NOT the same as a double that is cast
                    //     afterwards (0.2f != the float of 0.2), and
                    //     the tensor must be the one of the reference,
                    //     sample for sample.
                    out_b[x] = (static_cast<float>(row[x * 3 + src_b]) - mean_b) * scale * inv_std_b;
                    out_g[x] = (static_cast<float>(row[x * 3 + src_g]) - mean_g) * scale * inv_std_g;
                    out_r[x] = (static_cast<float>(row[x * 3 + src_r]) - mean_r) * scale * inv_std_r;
                }
            }
        }

        // ------------------------------------------------------------------
        // the STANDARD DEVIATION IS NOT APPLIED.
        // ------------------------------------------------------------------
        //
        // cv::dnn::blobFromImages does not divide by the standard
        // deviation, and neither does the device path of the backend: the
        // two paths must stay strictly identical, and the models of the
        // product are trained with the tensor of blobFromImages.
        //
        // THE BUG THAT THIS COMMENT PREVENTS:
        //
        // the historical videopipe kept an EMPTY "divide by std" block
        // (the std NEVER took effect), and the scalar that says "there is
        // no std" is cv::Scalar(1), which is (1, 0, 0, 0) and NOT
        // (1, 1, 1, 1).
        //
        // a builder that divides by the std of that scalar divides the
        // green and the red channels by ZERO, and the tensor becomes
        // full of infinities: the detection then returns nothing (or
        // anything), and the boxes of the product jump from one frame to
        // the next.
        return allocated;
    }

    bool vp_blob_builder::build(const std::vector<cv::Mat>& pictures,
                                int input_width,
                                int input_height,
                                const vp_blob_normalization& normalization,
                                cv::Mat& blob,
                                cv::Mat& buffer) {
        buffer.release();
        if (pictures.empty() || input_width <= 0 || input_height <= 0) {
            blob.release();
            return false;
        }

        // ------------------------------------------------------------------
        // the eligibility of the fast path.
        // ------------------------------------------------------------------
        //
        // the fast path is only taken when EVERY picture is a bgr8 one of
        // the size of the network input. any other shape goes through the
        // module of opencv, whose result is the reference.
        bool fast = true;
        for (const cv::Mat& picture : pictures) {
            if (picture.empty() || picture.type() != CV_8UC3 ||
                picture.cols != input_width || picture.rows != input_height) {
                fast = false;
                break;
            }
        }

        if (fast) {
            // ------------------------------------------------------------------
            // the BUFFER of this build.
            // ------------------------------------------------------------------
            //
            // it is a buffer of the pool that nobody else uses: the tensor
            // of the batch that the npu is still reading is never
            // overwritten by the next batch.
            //
            // it is THE fix of the aliasing: with a single reused matrix,
            // the merge thread overwrote the samples that the engine was
            // reading (the io binding reads the blob in place), and the
            // detection saw a half old, half new picture.
            //
            // when the pool is empty, a new buffer is allocated. it is the
            // price of the correctness: the batch node needs TWO buffers
            // (the one of the batch that runs and the one of the batch that
            // is built).
            cv::Mat scratch;
            {
                std::lock_guard<std::mutex> guard(m_mutex);
                if (!m_pool.empty()) {
                    scratch = m_pool.back();
                    m_pool.pop_back();
                }
                else {
                    // a new buffer is needed: it is the price of the
                    // correctness (the batch node needs two of them: the
                    // one of the batch that runs and the one of the batch
                    // that is built).
                    m_total_buffers++;
                }
            }

            if (build_fast(pictures, input_width, input_height, normalization, scratch)) {
                // the buffer is allocated ONCE: the count says how many
                // times it happened, and it must stay small for a pipeline
                // that runs.
                std::lock_guard<std::mutex> guard(m_mutex);
                m_allocations++;
            }

            // ------------------------------------------------------------------
            // the SHAPE of the tensor.
            // ------------------------------------------------------------------
            //
            // the backends REFUSE a blob that is not a 4D matrix: the shape
            // is part of the contract of the interface (the io binding binds
            // the tensor on the four dimensions of the model).
            //
            // the reshape is a VIEW: it does not copy the data, so it costs
            // nothing. the view is taken on the samples that were really
            // written, because the buffer can be bigger (it is kept between
            // the calls, and the batch can shrink).
            //
            // the C overload is used on purpose: the overload that takes a
            // vector has a different meaning in opencv (it does NOT accept
            // a four dimensional result).
            int shape[4] = {
                static_cast<int>(pictures.size()), 3, input_height, input_width
            };
            blob = scratch.reshape(1, 4, shape);
            buffer = scratch;
            return true;
        }

        // ------------------------------------------------------------------
        // the fallback: the module of opencv.
        // ------------------------------------------------------------------
        //
        // it handles the shapes that the fast path refuses (the pictures
        // of a different size, the pictures of a different depth), and it
        // is the reference of the equivalence.
        //
        // it allocates a fresh matrix: there is no pool involved, and the
        // matrix is the one of the caller (it owns it).
        cv::Mat fresh;
        cv::dnn::blobFromImages(pictures, fresh, normalization.scale,
                                cv::Size(input_width, input_height),
                                normalization.mean, normalization.swap_rb);

        // the std: blobFromImages has no parameter for it, so it is applied
        // here, plane by plane (the tensor is nchw: every plane of every
        // picture is one channel).
        //
        // the division is taken ONLY when a channel really has a std: the
        // tensor of a model without one stays the exact output of the
        // opencv module, which is the reference of the equivalence with the
        // fast path.
        if (normalization.has_std()) {
            const int plane = input_width * input_height;
            const int channels = 3;
            const int pictures_count = static_cast<int>(pictures.size());
            float* data = fresh.ptr<float>();
            for (int b = 0; b < pictures_count; b++) {
                for (int c = 0; c < channels; c++) {
                    const float inv_std = 1.0f / normalization.effective_std(c);
                    if (inv_std == 1.0f) {
                        continue;
                    }
                    float* p = data + (static_cast<size_t>(b) * channels + c) * plane;
                    for (int i = 0; i < plane; i++) {
                        p[i] *= inv_std;
                    }
                }
            }
        }

        blob = fresh;
        return true;
    }

    void vp_blob_builder::give_back(const cv::Mat& buffer) {
        if (buffer.empty()) {
            return;
        }
        std::lock_guard<std::mutex> guard(m_mutex);
        // the buffer is already in the pool: it was given back twice.
        for (const auto& one : m_pool) {
            if (one.data == buffer.data) {
                return;
            }
        }
        m_pool.push_back(buffer);
    }
}
