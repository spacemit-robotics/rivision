//! Runtime RISC-V feature detection
//!
//! Provides Rust equivalents to `is_x86_feature_detected!` and
//! `is_aarch64_feature_detected!`. These are stable APIs on x86/aarch64 but
//! not yet stable for RISC-V (tracking issue: rust-lang/rust#77404).
//!
//! On RISC-V Linux, the kernel exposes the available hardware capabilities via
//! AT_HWCAP in the auxiliary vector. By reading it we can detect whether the
//! process is running on a CPU that supports RVV at runtime.
//!
//! This is important because:
//! 1. We want to support **fat binaries** - one binary that runs efficiently
//!    on both RVV and non-RVV RISC-V hardware.
//! 2. We want to fall back gracefully when RVV is not available.
//!
//! ## Linux riscv_hwcap bits
//!
//! From `arch/riscv/include/uapi/asm/hwcap.h`:
//! ```c
//! #define COMPAT_HWCAP_ISA_V  (1 << ('V' - 'A'))  // = 1 << 21
//! ```
//!
//! ## Usage
//!
//! ```ignore
//! use crate::spaces::riscv_detect;
//!
//! if riscv_detect::is_riscv_feature_detected("v") {
//!     // use RVV-accelerated path
//! } else {
//!     // use scalar fallback
//! }
//! ```

#![cfg(target_arch = "riscv64")]

use std::sync::OnceLock;

/// Index of AT_HWCAP in the auxiliary vector.
const AT_HWCAP: u64 = 16;

/// Bit for ISA_V (RISC-V Vector extension) in AT_HWCAP.
/// See Linux kernel: `arch/riscv/include/uapi/asm/hwcap.h`.
/// HWCAP_ISA_V = 1 << ('V' - 'A') = 1 << 21.
#[allow(dead_code)]
const HWCAP_ISA_V: u64 = 1 << ('V' as u64 - 'A' as u64);

/// Cached AT_HWCAP value, initialized on first call.
static HWCAP: OnceLock<u64> = OnceLock::new();

/// Read AT_HWCAP from the auxiliary vector.
///
/// On non-Linux platforms (or if the aux vector can't be read), this returns 0,
/// meaning no features are detected.
fn read_hwcap() -> u64 {
    #[cfg(target_os = "linux")]
    unsafe {
        // Get the auxiliary vector. The stack layout for ELF binaries is:
        //   argc, argv[0], argv[1], ..., NULL, envp[0], envp[1], ..., NULL, auxv[0], ...
        // We find argc by reading from the stack pointer, then walk argv (NULL-terminated),
        // then envp (NULL-terminated), then the aux vector (each entry is a pair of u64,
        // terminated by AT_NULL=0).
        let mut sp: *const u64;
        std::arch::asm!("mv {}, sp", out(reg) sp);

        // argc
        let argc = *sp;
        sp = sp.add(1);

        // skip argv
        for _ in 0..argc + 1 {
            sp = sp.add(1);
        }

        // skip envp
        while *sp != 0 {
            sp = sp.add(1);
        }
        sp = sp.add(1);

        // walk auxv
        while *sp != 0 {
            let key = *sp;
            let val = *sp.add(1);
            if key == AT_HWCAP {
                return val;
            }
            sp = sp.add(2);
        }

        0
    }
    #[cfg(not(target_os = "linux"))]
    {
        0
    }
}

/// Get the cached AT_HWCAP value.
#[inline]
fn hwcap() -> u64 {
    *HWCAP.get_or_init(read_hwcap)
}

/// Detect whether the running CPU supports the RISC-V Vector extension.
///
/// Mirrors the API of `is_x86_feature_detected!` and `is_aarch64_feature_detected!`.
///
/// Currently supports:
/// - `"v"` - RISC-V V (Vector) extension
///
/// # Examples
///
/// ```
/// use segment::spaces::riscv_detect;
///
/// if riscv_detect::rvv_available() {
///     println!("RVV is available, using vectorized path");
/// }
/// ```
#[inline]
pub fn is_riscv_feature_detected(feature: &str) -> bool {
    match feature {
        "v" => (hwcap() & HWCAP_ISA_V) != 0,
        _ => false,
    }
}

/// Returns true if the running CPU supports the RISC-V Vector extension.
/// Convenience wrapper around `is_riscv_feature_detected("v")`.
#[inline]
pub fn rvv_available() -> bool {
    is_riscv_feature_detected("v")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_rvv_detection() {
        // This will be true on RISC-V CPUs with V extension, false otherwise.
        // Just verify it doesn't crash.
        let _ = is_riscv_feature_detected("v");
        let _ = rvv_available();
    }

    #[test]
    fn test_unknown_feature() {
        // Unknown features should return false, not crash.
        assert!(!is_riscv_feature_detected("nonexistent_feature"));
    }

    #[test]
    fn test_hwcap_cached() {
        // Multiple calls should return consistent results.
        let h1 = hwcap();
        let h2 = hwcap();
        assert_eq!(h1, h2);
    }
}
