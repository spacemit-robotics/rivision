/**
 * RISC-V RVV 1.0 Intrinsics Verification Test
 * 
 * Compile on SpacemiT K1:
 *   gcc -march=rv64gcv_zvfhmin -mabi=lp64d -O3 -o rvv_test rvv_test.c
 *   ./rvv_test
 */

#include <stdio.h>
#include <stdlib.h>
#include <stdint.h>
#include <string.h>
#include <time.h>
#include <riscv_vector.h>

/* ========================================================================
 * Reference implementations (ground truth)
 * ======================================================================== */

static float ref_score_dot(const uint8_t* q, const uint8_t* v, uint32_t dim) {
    uint32_t sum = 0;
    for (uint32_t i = 0; i < dim; i++) {
        sum += (uint32_t)q[i] * (uint32_t)v[i];
    }
    return (float)sum;
}

static float ref_score_l1(const uint8_t* q, const uint8_t* v, uint32_t dim) {
    uint32_t sum = 0;
    for (uint32_t i = 0; i < dim; i++) {
        uint32_t diff = (q[i] > v[i]) ? (q[i] - v[i]) : (v[i] - q[i]);
        sum += diff;
    }
    return (float)sum;
}

static uint32_t ref_xor_popcnt(const uint8_t* q, const uint8_t* v, uint32_t count) {
    uint32_t result = 0;
    for (uint32_t i = 0; i < count * 16; i++) {
        uint8_t x = q[i] ^ v[i];
        x = (x & 0x55) + ((x >> 1) & 0x55);
        x = (x & 0x33) + ((x >> 2) & 0x33);
        x = (x & 0x0F) + ((x >> 4) & 0x0F);
        result += x;
    }
    return result;
}

/* ========================================================================
 * impl_score_dot - Dot product using RVV 1.0
 * ======================================================================== */

static float impl_score_dot_rvv(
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
 * impl_score_l1 - L1 distance using RVV 1.0 (FIXED VERSION)
 * 
 * Key insight: Decompose each uint8 into lo/hi nibbles and reconstruct
 * as int16 values where the result is always positive (0-255).
 * 
 * Algorithm:
 *   uint8 val: lo = val & 0x0F, hi = (val >> 4) & 0x0F
 *   int16 full = lo + 16*hi  (range: 0-255, all positive)
 *   abs_diff = |q_full - v_full| = max(q_full - v_full, v_full - q_full)
 * ======================================================================== */

static float impl_score_l1_rvv(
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

        /* Extract low nibbles: q_lo = q & 0x0F (always 0-15) */
        vint8m1_t q_lo = __riscv_vand_vx_i8m1(q8, (int8_t)0x0F, vl);
        vint8m1_t v_lo = __riscv_vand_vx_i8m1(v8, (int8_t)0x0F, vl);

        /* Extract high nibbles with proper unsigned handling:
         * q >> 4 (arithmetic) for 0x80-0xFF gives negative values
         * Adding 16 maps them to positive: 0x80>>4=-8+16=8, 0xFF>>4=-1+16=15
         * Then mask to get 0-15 range */
        vint8m1_t q_hi = __riscv_vand_vx_i8m1(
            __riscv_vadd_vx_i8m1(__riscv_vsra_vx_i8m1(q8, 4, vl), 16, vl), 15, vl);
        vint8m1_t v_hi = __riscv_vand_vx_i8m1(
            __riscv_vadd_vx_i8m1(__riscv_vsra_vx_i8m1(v8, 4, vl), 16, vl), 15, vl);

        /* Sign-extend lo nibbles to int16 (safe: lo is always 0-15, no sign bit) */
        vint16m2_t q_lo16 = __riscv_vsext_vf2_i16m2(q_lo, vl);
        vint16m2_t v_lo16 = __riscv_vsext_vf2_i16m2(v_lo, vl);

        /* Zero-extend hi nibbles to int16:
         * Since hi is 0-15, we can sign-extend too (no negative values)
         * Multiply by 16 for proper nibble placement */
        vint16m2_t q_hi16 = __riscv_vmul_vx_i16m2(__riscv_vsext_vf2_i16m2(q_hi, vl), 16, vl);
        vint16m2_t v_hi16 = __riscv_vmul_vx_i16m2(__riscv_vsext_vf2_i16m2(v_hi, vl), 16, vl);

        /* Reconstruct full uint8 values as int16: lo + 16*hi = 0-255 (all positive) */
        vint16m2_t q_full = __riscv_vadd_vv_i16m2(q_lo16, q_hi16, vl);
        vint16m2_t v_full = __riscv_vadd_vv_i16m2(v_lo16, v_hi16, vl);

        /* Compute absolute difference using unsigned values treated as signed:
         * abs(q-v) = max(q-v, v-q) since q>=0 and v>=0 */
        vint16m2_t diff1 = __riscv_vsub_vv_i16m2(q_full, v_full, vl);
        vint16m2_t diff2 = __riscv_vsub_vv_i16m2(v_full, q_full, vl);
        vint16m2_t abs_diff = __riscv_vmax_vv_i16m2(diff1, diff2, vl);

        /* Reduction sum */
        vint16m1_t zero16 = __riscv_vmv_v_x_i16m1(0, vl);
        vint16m1_t sum_vec = __riscv_vredsum_vs_i16m2_i16m1(abs_diff, zero16, vl);
        sum += (uint32_t)__riscv_vmv_x_s_i16m1_i16(sum_vec);
    }

    return (float)sum;
}

/* ========================================================================
 * Scalar popcount helper
 * ======================================================================== */

static inline uint32_t scalar_popcount8(uint8_t x) {
    x = (x & 0x55) + ((x >> 1) & 0x55);
    x = (x & 0x33) + ((x >> 2) & 0x33);
    x = (x & 0x0F) + ((x >> 4) & 0x0F);
    return x;
}

/* ========================================================================
 * impl_xor_popcnt - XOR + popcount using RVV 1.0
 * ======================================================================== */

static uint32_t impl_xor_popcnt_rvv_uint128(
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

/* ========================================================================
 * Test infrastructure
 * ======================================================================== */

static int passed = 0;
static int failed = 0;

static void test_eq_f32(const char* name, float expected, float actual) {
    float eps = 0.01f;
    if (actual < expected - eps || actual > expected + eps) {
        printf("  FAIL: %s - expected %.2f, got %.2f\n", name, expected, actual);
        failed++;
    } else {
        printf("  PASS: %s = %.2f\n", name, actual);
        passed++;
    }
}

static void test_eq_u32(const char* name, uint32_t expected, uint32_t actual) {
    if (actual != expected) {
        printf("  FAIL: %s - expected %u, got %u\n", name, expected, actual);
        failed++;
    } else {
        printf("  PASS: %s = %u\n", name, actual);
        passed++;
    }
}

static void fill_random(uint8_t* buf, uint32_t len, uint32_t seed) {
    uint32_t x = seed;
    for (uint32_t i = 0; i < len; i++) {
        x ^= x << 13;
        x ^= x >> 17;
        x ^= x << 5;
        buf[i] = (uint8_t)(x & 0xFF);
    }
}

/* ========================================================================
 * Tests
 * ======================================================================== */

static void test_l1_all_byte_pairs(void) {
    printf("\n=== L1: All 256x256 byte pairs ===\n");
    
    int errors = 0;
    uint8_t qb, vb;
    
    for (int q = 0; q < 256; q++) {
        for (int v = 0; v < 256; v++) {
            qb = (uint8_t)q;
            vb = (uint8_t)v;
            
            float ref = ref_score_l1(&qb, &vb, 1);
            float rvv = impl_score_l1_rvv(&qb, &vb, 1);
            
            if (rvv != ref) {
                errors++;
                if (errors <= 5) {
                    printf("  Error at q=%d, v=%d: ref=%.0f, rvv=%.0f\n", q, v, ref, rvv);
                }
            }
        }
    }
    
    printf("  Total errors: %d / 65536\n", errors);
    if (errors == 0) {
        printf("  ALL CORRECT\n");
        passed++;
    } else {
        failed++;
    }
}

static void test_l1_known_cases(void) {
    printf("\n=== L1: Known test cases ===\n");
    
    uint8_t q[] = {0};
    uint8_t v[] = {255};
    
    test_eq_f32("|0-255|", 255.0f, impl_score_l1_rvv(q, v, 1));
    test_eq_f32("|255-0|", 255.0f, impl_score_l1_rvv(v, q, 1));
    
    q[0] = 128; v[0] = 128;
    test_eq_f32("|128-128|", 0.0f, impl_score_l1_rvv(q, v, 1));
    
    q[0] = 0; v[0] = 0;
    test_eq_f32("|0-0|", 0.0f, impl_score_l1_rvv(q, v, 1));
    
    q[0] = 200; v[0] = 100;
    test_eq_f32("|200-100|", 100.0f, impl_score_l1_rvv(q, v, 1));
    
    q[0] = 100; v[0] = 200;
    test_eq_f32("|100-200|", 100.0f, impl_score_l1_rvv(q, v, 1));
    
    q[0] = 127; v[0] = 128;
    test_eq_f32("|127-128|", 1.0f, impl_score_l1_rvv(q, v, 1));
    
    q[0] = 255; v[0] = 0;
    test_eq_f32("|255-0|", 255.0f, impl_score_l1_rvv(q, v, 1));
    
    q[0] = 128; v[0] = 255;
    test_eq_f32("|128-255|", 127.0f, impl_score_l1_rvv(q, v, 1));
}

static void test_l1_random(uint32_t seed) {
    printf("\n=== L1: Random dimensions ===\n");
    
    uint32_t dims[] = {16, 32, 64, 128, 256, 512, 1024};
    uint8_t q[1024], v[1024];
    
    for (size_t d = 0; d < sizeof(dims)/sizeof(dims[0]); d++) {
        fill_random(q, dims[d], seed + dims[d] * 13);
        fill_random(v, dims[d], seed + dims[d] * 17);
        
        float expected = ref_score_l1(q, v, dims[d]);
        float actual = impl_score_l1_rvv(q, v, dims[d]);
        
        char name[32];
        snprintf(name, sizeof(name), "dim=%u", dims[d]);
        test_eq_f32(name, expected, actual);
    }
}

static void test_dot_known_cases(void) {
    printf("\n=== Dot: Known test cases ===\n");
    
    uint8_t q[] = {1, 2, 3, 4};
    uint8_t v[] = {2, 3, 4, 5};
    test_eq_f32("1,2,3,4 * 2,3,4,5", 40.0f, impl_score_dot_rvv(q, v, 4));
    
    memset(q, 0, 4); memset(v, 0, 4);
    test_eq_f32("zero * zero", 0.0f, impl_score_dot_rvv(q, v, 4));
    
    memset(q, 255, 4); memset(v, 1, 4);
    test_eq_f32("255 * 1 (4 elements)", 1020.0f, impl_score_dot_rvv(q, v, 4));
}

static void test_dot_random(uint32_t seed) {
    printf("\n=== Dot: Random dimensions ===\n");
    
    uint32_t dims[] = {16, 32, 64, 128, 256, 512, 1024};
    uint8_t q[1024], v[1024];
    
    for (size_t d = 0; d < sizeof(dims)/sizeof(dims[0]); d++) {
        fill_random(q, dims[d], seed + dims[d] * 7);
        fill_random(v, dims[d], seed + dims[d] * 11);
        
        float expected = ref_score_dot(q, v, dims[d]);
        float actual = impl_score_dot_rvv(q, v, dims[d]);
        
        char name[32];
        snprintf(name, sizeof(name), "dim=%u", dims[d]);
        test_eq_f32(name, expected, actual);
    }
}

static void test_xor_popcnt_known(void) {
    printf("\n=== XOR Popcount: Known cases ===\n");
    
    uint8_t q[16] = {0};
    uint8_t v[16] = {0};
    
    test_eq_u32("0 xor 0", 0, impl_xor_popcnt_rvv_uint128(q, v, 1));
    
    memset(v, 0xFF, 16);
    test_eq_u32("0 xor 0xFF", 128, impl_xor_popcnt_rvv_uint128(q, v, 1));
    
    memset(q, 0xAA, 16);
    memset(v, 0x55, 16);
    test_eq_u32("0xAA xor 0x55", 128, impl_xor_popcnt_rvv_uint128(q, v, 1));
}

static void test_xor_popcnt_random(uint32_t seed) {
    printf("\n=== XOR Popcount: Random ===\n");
    
    uint8_t q[128], v[128];
    fill_random(q, 128, seed);
    fill_random(v, 128, seed + 100);
    
    uint32_t expected = ref_xor_popcnt(q, v, 8);
    uint32_t actual = impl_xor_popcnt_rvv_uint128(q, v, 8);
    
    test_eq_u32("random 128 bytes", expected, actual);
}

static void test_large_dimensions(uint32_t seed) {
    printf("\n=== Large dimension stress test ===\n");
    
    uint8_t q[4096], v[4096];
    fill_random(q, 4096, seed);
    fill_random(v, 4096, seed + 999);
    
    float l1_expected = ref_score_l1(q, v, 4096);
    float l1_actual = impl_score_l1_rvv(q, v, 4096);
    test_eq_f32("L1 dim=4096", l1_expected, l1_actual);
    
    float dot_expected = ref_score_dot(q, v, 4096);
    float dot_actual = impl_score_dot_rvv(q, v, 4096);
    test_eq_f32("Dot dim=4096", dot_expected, dot_actual);
}

int main(int argc, char** argv) {
    uint32_t seed = (argc > 1) ? (uint32_t)atoi(argv[1]) : (uint32_t)time(NULL);
    
    printf("===========================================\n");
    printf("RISC-V RVV 1.0 Verification Test\n");
    printf("Target: SpacemiT K1 (rv64gcv_zvfhmin)\n");
    printf("===========================================\n");
    printf("Seed: %u\n", seed);
    printf("===========================================\n");
    
    test_l1_all_byte_pairs();
    test_l1_known_cases();
    test_l1_random(seed);
    test_dot_known_cases();
    test_dot_random(seed);
    test_xor_popcnt_known();
    test_xor_popcnt_random(seed);
    test_large_dimensions(seed);
    
    printf("\n===========================================\n");
    printf("RESULTS: %d passed, %d failed\n", passed, failed);
    printf("===========================================\n");
    
    if (failed == 0) {
        printf("\n*** ALL RVV TESTS PASSED ***\n");
        printf("*** RISC-V implementation is functionally equivalent ***\n");
    } else {
        printf("\n*** SOME TESTS FAILED ***\n");
    }
    
    return failed > 0 ? 1 : 0;
}
