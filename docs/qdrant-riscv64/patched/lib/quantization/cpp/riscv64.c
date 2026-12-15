/**
 * RISC-V RVV 1.0 optimized quantization operations for SpacemiT K1
 *
 * Compiler: GCC 15.2+ or Clang 17+ with RVV 1.0 intrinsics
 * Build flags: -march=rv64gcv_zvfhmin -mabi=lp64d -O3
 *
 * 功能说明:
 *   impl_score_dot: 计算两个 uint8 向量的点积 (sum of products)
 *   impl_score_l1: 计算两个 uint8 向量的 L1 距离 (sum of absolute differences)
 *   impl_xor_popcnt: 计算 XOR 后的人口计数 (用于二进制量化)
 *
 * GCC 15.2 兼容性:
 *   - 类型使用 "v" 前缀: vint8m1_t, vint16m2_t, vint32m4_t 等
 *   - vsext.vf2 用于有符号扩展 (sext to int16)
 *   - vwmul.vv 用于有符号乘法 int8 * int8 -> int16
 *   - vredsum 用于向量归约求和
 *
 * 关键算法:
 *   - impl_score_dot: 4位分解 (q_lo*v_lo + 16*(q_lo*v_hi + q_hi*v_lo) + 256*q_hi*v_hi)
 *   - impl_score_l1: 半字节分解避免有符号扩展问题
 */

#include <stdlib.h>
#include <stdint.h>
#include <riscv_vector.h>

#include "export_macro.h"

/* ========================================================================
 * Helper: scalar popcount for uint8
 * ======================================================================== */

static inline uint32_t scalar_popcount8(uint8_t x) {
    x = (x & 0x55) + ((x >> 1) & 0x55);
    x = (x & 0x33) + ((x >> 2) & 0x33);
    x = (x & 0x0F) + ((x >> 4) & 0x0F);
    return x;
}

/* ========================================================================
 * impl_score_dot - Dot product of two uint8 vectors
 *
 * SSE:   _mm_maddubs_epi16 + _mm_cvtepi16_epi32 + horizontal add
 * NEON:  vmull_u8 + vpadalq_u16
 * RVV:   4-bit decomposition + vwmul + vredsum
 *
 * 数学公式: sum(q[i] * v[i])
 * ======================================================================== */

EXPORT float impl_score_dot_rvv(
    const uint8_t* query_ptr,
    const uint8_t* vector_ptr,
    uint32_t dim
) {
    uint64_t sum = 0;
    size_t vl;

    for (uint32_t i = 0; i < dim; i += vl) {
        vl = __riscv_vsetvl_e8m1(dim - i);

        vint8m1_t q_s = __riscv_vle8_v_i8m1((const int8_t*)(query_ptr + i), vl);
        vint8m1_t v_s = __riscv_vle8_v_i8m1((const int8_t*)(vector_ptr + i), vl);

        vint8m1_t q_lo = __riscv_vand_vx_i8m1(q_s, (int8_t)0x0F, vl);
        vint8m1_t v_lo = __riscv_vand_vx_i8m1(v_s, (int8_t)0x0F, vl);

        vint8m1_t q_hi_shifted = __riscv_vsra_vx_i8m1(q_s, (int8_t)4, vl);
        vint8m1_t q_hi_padded = __riscv_vadd_vx_i8m1(q_hi_shifted, (int8_t)16, vl);
        vint8m1_t q_hi = __riscv_vand_vx_i8m1(q_hi_padded, (int8_t)0x0F, vl);

        vint8m1_t v_hi_shifted = __riscv_vsra_vx_i8m1(v_s, (int8_t)4, vl);
        vint8m1_t v_hi_padded = __riscv_vadd_vx_i8m1(v_hi_shifted, (int8_t)16, vl);
        vint8m1_t v_hi = __riscv_vand_vx_i8m1(v_hi_padded, (int8_t)0x0F, vl);

        vint16m2_t ll = __riscv_vwmul_vv_i16m2(q_lo, v_lo, vl);
        vint16m2_t lh = __riscv_vwmul_vv_i16m2(q_lo, v_hi, vl);
        vint16m2_t hl = __riscv_vwmul_vv_i16m2(q_hi, v_lo, vl);
        vint16m2_t hh = __riscv_vwmul_vv_i16m2(q_hi, v_hi, vl);

        vint32m4_t ll32 = __riscv_vwcvt_x_x_v_i32m4(ll, vl);
        vint32m4_t lh32 = __riscv_vwcvt_x_x_v_i32m4(lh, vl);
        vint32m4_t hl32 = __riscv_vwcvt_x_x_v_i32m4(hl, vl);
        vint32m4_t hh32 = __riscv_vwcvt_x_x_v_i32m4(hh, vl);

        vint32m4_t lh_hl = __riscv_vadd_vv_i32m4(lh32, hl32, vl);
        vint32m4_t lh_hl_16 = __riscv_vmul_vx_i32m4(lh_hl, 16, vl);
        vint32m4_t hh_256 = __riscv_vmul_vx_i32m4(hh32, 256, vl);

        vint32m4_t total = __riscv_vadd_vv_i32m4(ll32, lh_hl_16, vl);
        total = __riscv_vadd_vv_i32m4(total, hh_256, vl);

        vint32m1_t zero32 = __riscv_vmv_v_x_i32m1(0, vl);
        vint32m1_t sum_vec = __riscv_vredsum_vs_i32m4_i32m1(total, zero32, vl);
        sum += (uint64_t)(uint32_t)__riscv_vmv_x_s_i32m1_i32(sum_vec);
    }

    return (float)sum;
}

/* ========================================================================
 * impl_score_l1 - L1 distance (sum of absolute differences)
 *
 * SSE:   _mm_subs_epu8 + _mm_max_epu8 + horizontal sum
 * NEON:  vabdq_u8 + vmovl_u8 + vpaddlq_u16
 * RVV:   nibble decomposition for unsigned byte handling
 *
 * 数学公式: sum(|query[i] - vector[i]|)
 *
 * 关键: 必须正确处理 uint8 值 128-255
 * 使用 nibble 分解来避免有符号扩展问题
 * ======================================================================== */

EXPORT float impl_score_l1_rvv(
    const uint8_t* query_ptr,
    const uint8_t* vector_ptr,
    uint32_t dim
) {
    uint32_t sum = 0;
    size_t vl;

    for (uint32_t i = 0; i < dim; i += vl) {
        vl = __riscv_vsetvl_e8m1(dim - i);

        vint8m1_t q8 = __riscv_vle8_v_i8m1((const int8_t*)(query_ptr + i), vl);
        vint8m1_t v8 = __riscv_vle8_v_i8m1((const int8_t*)(vector_ptr + i), vl);

        /* 提取低半字节: q_lo = q & 0x0F (总是 0-15) */
        vint8m1_t q_lo = __riscv_vand_vx_i8m1(q8, (int8_t)0x0F, vl);
        vint8m1_t v_lo = __riscv_vand_vx_i8m1(v8, (int8_t)0x0F, vl);

        /* 提取高半字节并正确处理无符号值:
         * q >> 4 (算术) 对于 0x80-0xFF 会产生负值
         * 加 16 后映射到正值: 0x80>>4=-8+16=8, 0xFF>>4=-1+16=15
         * 然后掩码得到 0-15 范围 */
        vint8m1_t q_hi = __riscv_vand_vx_i8m1(
            __riscv_vadd_vx_i8m1(__riscv_vsra_vx_i8m1(q8, 4, vl), 16, vl), 15, vl);
        vint8m1_t v_hi = __riscv_vand_vx_i8m1(
            __riscv_vadd_vx_i8m1(__riscv_vsra_vx_i8m1(v8, 4, vl), 16, vl), 15, vl);

        /* 符号扩展低半字节到 int16 (安全: lo 总是 0-15) */
        vint16m2_t q_lo16 = __riscv_vsext_vf2_i16m2(q_lo, vl);
        vint16m2_t v_lo16 = __riscv_vsext_vf2_i16m2(v_lo, vl);

        /* 符号扩展高半字节到 int16 (安全: hi 是 0-15)
         * 乘以 16 用于正确的半字节放置 */
        vint16m2_t q_hi16 = __riscv_vmul_vx_i16m2(__riscv_vsext_vf2_i16m2(q_hi, vl), 16, vl);
        vint16m2_t v_hi16 = __riscv_vmul_vx_i16m2(__riscv_vsext_vf2_i16m2(v_hi, vl), 16, vl);

        /* 重建完整的 uint8 值作为 int16: lo + 16*hi = 0-255 (全部为正) */
        vint16m2_t q_full = __riscv_vadd_vv_i16m2(q_lo16, q_hi16, vl);
        vint16m2_t v_full = __riscv_vadd_vv_i16m2(v_lo16, v_hi16, vl);

        /* 使用无符号值（作为有符号处理）计算绝对差:
         * abs(q-v) = max(q-v, v-q) 因为 q>=0 且 v>=0 */
        vint16m2_t diff1 = __riscv_vsub_vv_i16m2(q_full, v_full, vl);
        vint16m2_t diff2 = __riscv_vsub_vv_i16m2(v_full, q_full, vl);
        vint16m2_t abs_diff = __riscv_vmax_vv_i16m2(diff1, diff2, vl);

        /* 归约求和 */
        vint16m1_t zero16 = __riscv_vmv_v_x_i16m1(0, vl);
        vint16m1_t sum_vec = __riscv_vredsum_vs_i16m2_i16m1(abs_diff, zero16, vl);
        sum += (uint32_t)__riscv_vmv_x_s_i16m1_i16(sum_vec);
    }

    return (float)sum;
}

/* ========================================================================
 * impl_xor_popcnt - XOR followed by population count
 *
 * SSE:   _mm_xor_si128 + _mm_popcnt_u64
 * NEON:  veorq_u8 + vcntq_u8
 * RVV:   vxor + scalar popcount
 * ======================================================================== */

EXPORT uint32_t impl_xor_popcnt_rvv_uint128(
    const uint8_t* query_ptr,
    const uint8_t* vector_ptr,
    uint32_t count
) {
    uint32_t result = 0;

    for (uint32_t i = 0; i < count; i++) {
        size_t vl = __riscv_vsetvl_e8m4(16);

        vint8m4_t q = __riscv_vle8_v_i8m4((const int8_t*)(query_ptr + i * 16), vl);
        vint8m4_t v = __riscv_vle8_v_i8m4((const int8_t*)(vector_ptr + i * 16), vl);
        vint8m4_t x = __riscv_vxor_vv_i8m4(q, v, vl);

        int8_t x_arr[16];
        __riscv_vse8_v_i8m4(x_arr, x, vl);

        for (size_t j = 0; j < 16; j++) {
            result += scalar_popcount8((uint8_t)x_arr[j]);
        }
    }
    return result;
}

EXPORT uint32_t impl_xor_popcnt_rvv_uint64(
    const uint8_t* query_ptr,
    const uint8_t* vector_ptr,
    uint32_t count
) {
    uint32_t result = 0;

    for (uint32_t i = 0; i < count; i++) {
        size_t vl = __riscv_vsetvl_e8m1(8);

        vint8m1_t q = __riscv_vle8_v_i8m1((const int8_t*)(query_ptr + i * 8), vl);
        vint8m1_t v = __riscv_vle8_v_i8m1((const int8_t*)(vector_ptr + i * 8), vl);
        vint8m1_t x = __riscv_vxor_vv_i8m1(q, v, vl);

        int8_t x_arr[8];
        __riscv_vse8_v_i8m1(x_arr, x, vl);

        for (size_t j = 0; j < 8; j++) {
            result += scalar_popcount8((uint8_t)x_arr[j]);
        }
    }
    return result;
}

/* Scalar fallback implementations */
EXPORT uint32_t impl_xor_popcnt_scalar8_rvv_uint128(
    const uint8_t* query_ptr,
    const uint8_t* vector_ptr,
    uint32_t count
) {
    uint32_t result = 0;
    for (uint32_t i = 0; i < count; i++) {
        uint8_t v = vector_ptr[i];
        uint32_t r = 0;
        r += ((query_ptr[i] ^ v) & 0x01) ? 1 : 0;
        r += ((query_ptr[count + i] ^ v) & 0x01) ? 2 : 0;
        r += ((query_ptr[count * 2 + i] ^ v) & 0x01) ? 4 : 0;
        r += ((query_ptr[count * 3 + i] ^ v) & 0x01) ? 8 : 0;
        r += ((query_ptr[count * 4 + i] ^ v) & 0x01) ? 16 : 0;
        r += ((query_ptr[count * 5 + i] ^ v) & 0x01) ? 32 : 0;
        r += ((query_ptr[count * 6 + i] ^ v) & 0x01) ? 64 : 0;
        r += ((query_ptr[count * 7 + i] ^ v) & 0x01) ? 128 : 0;
        result += r;
    }
    return result;
}

EXPORT uint32_t impl_xor_popcnt_scalar4_rvv_uint128(
    const uint8_t* query_ptr,
    const uint8_t* vector_ptr,
    uint32_t count
) {
    uint32_t result = 0;
    for (uint32_t i = 0; i < count; i++) {
        uint8_t v = vector_ptr[i];
        uint32_t r = 0;
        r += ((query_ptr[i] ^ v) & 0x01) ? 1 : 0;
        r += ((query_ptr[count + i] ^ v) & 0x01) ? 2 : 0;
        r += ((query_ptr[count * 2 + i] ^ v) & 0x01) ? 4 : 0;
        r += ((query_ptr[count * 3 + i] ^ v) & 0x01) ? 8 : 0;
        result += r;
    }
    return result;
}

EXPORT uint32_t impl_xor_popcnt_scalar8_rvv_u8(
    const uint8_t* query_ptr,
    const uint8_t* vector_ptr,
    uint32_t count
) {
    return impl_xor_popcnt_scalar8_rvv_uint128(query_ptr, vector_ptr, count);
}

EXPORT uint32_t impl_xor_popcnt_scalar4_rvv_u8(
    const uint8_t* query_ptr,
    const uint8_t* vector_ptr,
    uint32_t count
) {
    return impl_xor_popcnt_scalar4_rvv_uint128(query_ptr, vector_ptr, count);
}
