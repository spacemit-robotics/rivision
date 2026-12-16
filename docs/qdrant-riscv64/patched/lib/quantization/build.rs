use std::env;

fn main() {
    println!("cargo:rerun-if-changed=cpp");
    let mut builder = cc::Build::new();

    let target_arch = env::var("CARGO_CFG_TARGET_ARCH")
        .expect("CARGO_CFG_TARGET_ARCH env-var is not defined or is not UTF-8");

    // TODO: Is `CARGO_CFG_TARGET_FEATURE` *always* defined?
    //
    // Cargo docs says that "boolean configurations are present if they are set,
    // and not present otherwise", so, what about "target features"?
    //
    // https://doc.rust-lang.org/cargo/reference/environment-variables.html (Ctrl-F CARGO_CFG_<cfg>)
    let target_feature = env::var("CARGO_CFG_TARGET_FEATURE")
        .expect("CARGO_CFG_TARGET_FEATURE env-var is not defined or is not UTF-8");

    if target_arch == "x86_64" {
        builder.file("cpp/sse.c");
        builder.file("cpp/avx2.c");

        if builder.get_compiler().is_like_msvc() {
            builder.flag("/arch:AVX");
            builder.flag("/arch:AVX2");
            builder.flag("/arch:SSE");
            builder.flag("/arch:SSE2");
        } else {
            builder.flag("-march=haswell");
        }

        // O3 optimization level
        builder.flag("-O3");
        // Use popcnt instruction
        builder.flag("-mpopcnt");
    } else if target_arch == "aarch64" && target_feature.split(',').any(|feat| feat == "neon") {
        builder.file("cpp/neon.c");
        builder.flag("-O3");
    } else if target_arch == "riscv64" {
        // RISC-V with RVV 1.0 support (SpacemiT K1, SG2042, etc.)
        // ============================================================
        //
        // Runtime vs Compile-time detection strategy:
        //
        // 1. The C side is ALWAYS built with RVV 1.0 enabled (`-march=rv64gcv_zvfhmin`).
        //    The resulting object file contains RVV instructions for the FFI helpers
        //    (impl_score_dot_rvv, impl_score_l1_rvv, impl_xor_popcnt_*_rvv_*).
        //
        // 2. The Rust side uses RUNTIME detection via `crate::riscv_detect::rvv_available()`,
        //    which reads AT_HWCAP from the auxiliary vector at startup.
        //
        // 3. Only when `rvv_available()` returns true will the Rust side call into the
        //    RVV FFI helpers. Otherwise it falls back to scalar implementations.
        //
        // This gives us a "fat binary" that runs correctly on both RVV-capable CPUs
        // (e.g., SpacemiT K1, SG2042, JH7110) and plain RV64GC CPUs (no V extension).
        //
        // Build the C side with RVV intrinsics support.
        builder.file("cpp/riscv64.c");

        if builder.get_compiler().is_like_msvc() {
            // MSVC for RISC-V is not common, but handle it
            builder.flag("/O2");
        } else {
            // GCC/Clang for RISC-V
            // rv64gcv = RV64I + G (general) + V (vector)
            // zvfhmin = minimal vector FP16 for better compatibility
            builder.flag("-march=rv64gcv_zvfhmin");
            builder.flag("-mabi=lp64d");
            builder.flag("-O3");
            // Suppress warnings for RVV intrinsics compatibility
            builder.flag("-Wno-unknown-pragmas");
        }

        // Tell cargo to enable RVV codegen for the Rust side as well.
        // This is OPTIONAL - if not set, the Rust scalar code in simple_rvv.rs will
        // still auto-vectorize when RVV hwcap is available at runtime, but the
        // Rust compiler won't emit RVV instructions itself for the hot paths.
        // For maximum performance, set `RUSTFLAGS="-C target-feature=+v"` in your
        // build environment. The runtime detection still gates the FFI calls,
        // so the binary remains safe on non-RVV CPUs.
        if target_feature.split(',').any(|f| f == "v") {
            println!("cargo:warning=[qdrant/riscv64] RVV codegen ENABLED via RUSTFLAGS=\"-C target-feature=+v\" (C FFI compiled with -march=rv64gcv_zvfhmin; runtime FFI/SIMD gating via rvv_available() reads AT_HWCAP)");
        } else {
            println!("cargo:warning=[qdrant/riscv64] RVV codegen NOT enabled in Rust - set RUSTFLAGS=\"-C target-feature=+v\" for best performance. The C FFI side (impl_score_dot_rvv, impl_score_l1_rvv, impl_xor_popcnt_*_rvv_*) is still RVV-capable and runtime detection keeps the binary safe on plain RV64GC CPUs.");
        }
    }

    builder.compile("simd_utils");
}
