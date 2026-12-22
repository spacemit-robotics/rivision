//! Runtime RISC-V feature detection for the quantization layer.
//!
//! Provides a stable runtime RVV detection API, mirroring `is_x86_feature_detected!`
//! and `is_aarch64_feature_detected!`. Used by the quantized vector scoring paths
//! to dispatch to RVV-accelerated implementations when the running CPU supports
//! the RISC-V V extension.
//!
//! Detection method: reads AT_HWCAP from the auxiliary vector on Linux.
//! For "v" (Vector extension): HWCAP_ISA_V = 1 << ('V' - 'A') = 1 << 21.

#![cfg(target_arch = "riscv64")]

use std::sync::OnceLock;

/// Index of AT_HWCAP in the auxiliary vector.
const AT_HWCAP: u64 = 16;

/// Bit for ISA_V in AT_HWCAP.
/// See Linux kernel: `arch/riscv/include/uapi/asm/hwcap.h`.
const HWCAP_ISA_V: u64 = 1 << ('V' as u64 - 'A' as u64);

static HWCAP: OnceLock<u64> = OnceLock::new();

fn read_hwcap() -> u64 {
    #[cfg(target_os = "linux")]
    unsafe {
        let mut sp: *const u64;
        std::arch::asm!("mv {}, sp", out(reg) sp);

        let argc = *sp;
        sp = sp.add(1);

        for _ in 0..argc + 1 {
            sp = sp.add(1);
        }

        while *sp != 0 {
            sp = sp.add(1);
        }
        sp = sp.add(1);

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

#[inline]
fn hwcap() -> u64 {
    *HWCAP.get_or_init(read_hwcap)
}

/// Detect whether the running CPU supports the RISC-V Vector extension.
///
/// Mirrors the API of `is_x86_feature_detected!` and `is_aarch64_feature_detected!`.
///
/// # Examples
///
/// ```
/// use quantization::riscv_detect;
///
/// if riscv_detect::rvv_available() {
///     // use RVV-accelerated path
/// }
/// ```
#[inline]
pub(crate) fn is_riscv_feature_detected(feature: &str) -> bool {
    match feature {
        "v" | "rvv" => (hwcap() & HWCAP_ISA_V) != 0,
        _ => false,
    }
}

/// Returns true if the running CPU supports the RISC-V Vector extension.
#[inline]
pub(crate) fn rvv_available() -> bool {
    is_riscv_feature_detected("v")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_rvv_detection() {
        let _ = is_riscv_feature_detected("v");
        let _ = is_riscv_feature_detected("rvv");
        let _ = rvv_available();
    }

    #[test]
    fn test_unknown_feature() {
        assert!(!is_riscv_feature_detected("nonexistent"));
    }

    #[test]
    fn test_hwcap_cached() {
        let h1 = hwcap();
        let h2 = hwcap();
        assert_eq!(h1, h2);
    }
}
