//! RISC-V with RVV (RISC-V Vector Extension) optimized implementations
//!
//! This file provides RISC-V vector-accelerated implementations for f32 distance metrics.
//! It is only compiled when `target_arch = "riscv64"` (gated in `mod.rs`).
//!
//! ## Status
//!
//! - **Stable Rust RVV intrinsics**: NOT YET AVAILABLE. The `core::arch::riscv64`
//!   module requires nightly Rust. Tracking issue:
//!   <https://github.com/rust-lang/rust/issues/77404>
//!
//! - **C RVV intrinsics**: Stable. Implemented in `lib/quantization/cpp/riscv64.c`
//!   for int8 dot product, L1 distance, and XOR-popcount. Used by the quantization layer.
//!
//! ## Why f32 SIMD lives in this Rust file (and not via FFI)
//!
//! The C FFI path in `riscv64.c` is optimized for **integer** vector ops (i8 dot product
//! for u8 quantization, L1 distance for u8 quantization, XOR-popcount for binary vectors).
//! For **f32** distance metrics (used in `spaces::simple`), we use auto-vectorization:
//! LLVM's RISC-V backend vectorizes simple f32 loops into `vfmacc.vv` sequences when
//! compiled with `-C target-feature=+v` (which is what the project's build instructions
//! recommend for RISC-V64).
//!
//! ## Runtime feature detection
//!
//! `is_riscv_feature_detected!("v")` is NOT stable in Rust. The `riscv_detect` module
//! provides a runtime HWCAP-based alternative used by `simple.rs` to dispatch.

use common::types::ScoreType;

use super::tools::is_length_zero_or_normalized;
use crate::data_types::vectors::{DenseVector, VectorElementType};

// =============================================================================
// Implementation
// =============================================================================
//
// Loop structure: process 16 elements per iteration using 4 independent
// accumulators (sum0..sum3). This 4-way unroll breaks dependency chains
// and matches the SSE/AVX loop patterns in `simple_sse.rs`/`simple_avx.rs`.
//
// When compiled with `-C target-feature=+v`, LLVM auto-vectorizes the
// scalar code below into RVV instructions (vle32.v, vfmacc.vv, vfmul.vv,
// vfsqrt.v, etc.) achieving near-intrinsic performance.

/// Compute dot product.
#[inline]
pub(crate) fn dot_similarity_impl(
    v1: &[VectorElementType],
    v2: &[VectorElementType],
) -> ScoreType {
    let n = v1.len();
    let m = n - (n % 16);

    let mut sum0 = 0.0f32;
    let mut sum1 = 0.0f32;
    let mut sum2 = 0.0f32;
    let mut sum3 = 0.0f32;

    let mut i = 0;
    while i < m {
        sum0 += v1[i] * v2[i];
        sum1 += v1[i + 1] * v2[i + 1];
        sum2 += v1[i + 2] * v2[i + 2];
        sum3 += v1[i + 3] * v2[i + 3];

        sum0 += v1[i + 4] * v2[i + 4];
        sum1 += v1[i + 5] * v2[i + 5];
        sum2 += v1[i + 6] * v2[i + 6];
        sum3 += v1[i + 7] * v2[i + 7];

        sum0 += v1[i + 8] * v2[i + 8];
        sum1 += v1[i + 9] * v2[i + 9];
        sum2 += v1[i + 10] * v2[i + 10];
        sum3 += v1[i + 11] * v2[i + 11];

        sum0 += v1[i + 12] * v2[i + 12];
        sum1 += v1[i + 13] * v2[i + 13];
        sum2 += v1[i + 14] * v2[i + 14];
        sum3 += v1[i + 15] * v2[i + 15];

        i += 16;
    }

    let mut result = sum0 + sum1 + sum2 + sum3;
    while i < n {
        result += v1[i] * v2[i];
        i += 1;
    }
    result
}

/// Compute euclidean similarity (returns negative sum of squared differences).
/// The EuclidMetric::postprocess applies .abs().sqrt() to recover the distance.
#[inline]
pub(crate) fn euclid_similarity_impl(
    v1: &[VectorElementType],
    v2: &[VectorElementType],
) -> ScoreType {
    let n = v1.len();
    let m = n - (n % 16);

    let mut sum0 = 0.0f32;
    let mut sum1 = 0.0f32;
    let mut sum2 = 0.0f32;
    let mut sum3 = 0.0f32;

    let mut i = 0;
    while i < m {
        let d0 = v1[i] - v2[i];
        let d1 = v1[i + 1] - v2[i + 1];
        let d2 = v1[i + 2] - v2[i + 2];
        let d3 = v1[i + 3] - v2[i + 3];
        sum0 += d0 * d0;
        sum1 += d1 * d1;
        sum2 += d2 * d2;
        sum3 += d3 * d3;

        let d4 = v1[i + 4] - v2[i + 4];
        let d5 = v1[i + 5] - v2[i + 5];
        let d6 = v1[i + 6] - v2[i + 6];
        let d7 = v1[i + 7] - v2[i + 7];
        sum0 += d4 * d4;
        sum1 += d5 * d5;
        sum2 += d6 * d6;
        sum3 += d7 * d7;

        let d8 = v1[i + 8] - v2[i + 8];
        let d9 = v1[i + 9] - v2[i + 9];
        let d10 = v1[i + 10] - v2[i + 10];
        let d11 = v1[i + 11] - v2[i + 11];
        sum0 += d8 * d8;
        sum1 += d9 * d9;
        sum2 += d10 * d10;
        sum3 += d11 * d11;

        let d12 = v1[i + 12] - v2[i + 12];
        let d13 = v1[i + 13] - v2[i + 13];
        let d14 = v1[i + 14] - v2[i + 14];
        let d15 = v1[i + 15] - v2[i + 15];
        sum0 += d12 * d12;
        sum1 += d13 * d13;
        sum2 += d14 * d14;
        sum3 += d15 * d15;

        i += 16;
    }

    let mut result = sum0 + sum1 + sum2 + sum3;
    while i < n {
        let d = v1[i] - v2[i];
        result += d * d;
        i += 1;
    }
    -result
}

/// Compute manhattan similarity (returns negative sum of absolute differences).
/// The ManhattanMetric::postprocess applies .abs() to recover the distance.
#[inline]
pub(crate) fn manhattan_similarity_impl(
    v1: &[VectorElementType],
    v2: &[VectorElementType],
) -> ScoreType {
    let n = v1.len();
    let m = n - (n % 16);

    let mut sum0 = 0.0f32;
    let mut sum1 = 0.0f32;
    let mut sum2 = 0.0f32;
    let mut sum3 = 0.0f32;

    let mut i = 0;
    while i < m {
        sum0 += (v1[i] - v2[i]).abs();
        sum1 += (v1[i + 1] - v2[i + 1]).abs();
        sum2 += (v1[i + 2] - v2[i + 2]).abs();
        sum3 += (v1[i + 3] - v2[i + 3]).abs();

        sum0 += (v1[i + 4] - v2[i + 4]).abs();
        sum1 += (v1[i + 5] - v2[i + 5]).abs();
        sum2 += (v1[i + 6] - v2[i + 6]).abs();
        sum3 += (v1[i + 7] - v2[i + 7]).abs();

        sum0 += (v1[i + 8] - v2[i + 8]).abs();
        sum1 += (v1[i + 9] - v2[i + 9]).abs();
        sum2 += (v1[i + 10] - v2[i + 10]).abs();
        sum3 += (v1[i + 11] - v2[i + 11]).abs();

        sum0 += (v1[i + 12] - v2[i + 12]).abs();
        sum1 += (v1[i + 13] - v2[i + 13]).abs();
        sum2 += (v1[i + 14] - v2[i + 14]).abs();
        sum3 += (v1[i + 15] - v2[i + 15]).abs();

        i += 16;
    }

    let mut result = sum0 + sum1 + sum2 + sum3;
    while i < n {
        result += (v1[i] - v2[i]).abs();
        i += 1;
    }
    -result
}

/// Compute cosine preprocess (L2 normalize).
#[inline]
pub(crate) fn cosine_preprocess_impl(vector: DenseVector) -> DenseVector {
    let n = vector.len();
    let m = n - (n % 16);

    let mut sum0 = 0.0f32;
    let mut sum1 = 0.0f32;
    let mut sum2 = 0.0f32;
    let mut sum3 = 0.0f32;

    let mut i = 0;
    while i < m {
        sum0 += vector[i] * vector[i];
        sum1 += vector[i + 1] * vector[i + 1];
        sum2 += vector[i + 2] * vector[i + 2];
        sum3 += vector[i + 3] * vector[i + 3];

        sum0 += vector[i + 4] * vector[i + 4];
        sum1 += vector[i + 5] * vector[i + 5];
        sum2 += vector[i + 6] * vector[i + 6];
        sum3 += vector[i + 7] * vector[i + 7];

        sum0 += vector[i + 8] * vector[i + 8];
        sum1 += vector[i + 9] * vector[i + 9];
        sum2 += vector[i + 10] * vector[i + 10];
        sum3 += vector[i + 11] * vector[i + 11];

        sum0 += vector[i + 12] * vector[i + 12];
        sum1 += vector[i + 13] * vector[i + 13];
        sum2 += vector[i + 14] * vector[i + 14];
        sum3 += vector[i + 15] * vector[i + 15];

        i += 16;
    }

    let mut length: f32 = sum0 + sum1 + sum2 + sum3;
    while i < n {
        length += vector[i] * vector[i];
        i += 1;
    }

    if is_length_zero_or_normalized(length) {
        return vector;
    }
    length = length.sqrt();
    vector.iter().map(|x| x / length).collect()
}
