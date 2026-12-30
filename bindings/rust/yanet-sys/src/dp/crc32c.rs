//! CRC-32C as the C dataplane computes its flow hash.

#[cfg(not(any(miri, target_arch = "x86_64", target_arch = "aarch64")))]
compile_error!("no CRC-32C implementation for this architecture");

/// A running CRC-32C, with no inversion at either end.
///
/// The value depends on the bytes alone and not on how they are split into
/// words, as in C's `crc32` (common/crc32.h).
#[derive(Debug, Clone, Copy, Default)]
pub struct Crc32c(u32);

impl Crc32c {
    /// Adds four bytes.
    #[inline]
    pub fn add4(self, bytes: [u8; 4]) -> Self {
        let Self(crc) = self;
        #[cfg(miri)]
        let crc = bitwise(crc, &bytes);
        // SAFETY: the instruction is in every CPU the dataplane runs on: the
        // C parser of received packets uses it with no other implementation.
        #[cfg(all(not(miri), target_arch = "x86_64"))]
        let crc = unsafe { core::arch::x86_64::_mm_crc32_u32(crc, u32::from_le_bytes(bytes)) };
        // SAFETY: as above.
        #[cfg(all(not(miri), target_arch = "aarch64"))]
        let crc = unsafe { core::arch::aarch64::__crc32cw(crc, u32::from_le_bytes(bytes)) };
        Self(crc)
    }

    /// Adds eight bytes.
    #[inline]
    pub fn add8(self, bytes: [u8; 8]) -> Self {
        let Self(crc) = self;
        #[cfg(miri)]
        let crc = bitwise(crc, &bytes);
        // SAFETY: as for four bytes. The instruction leaves the upper half
        // of its result zero.
        #[cfg(all(not(miri), target_arch = "x86_64"))]
        let crc = unsafe { core::arch::x86_64::_mm_crc32_u64(u64::from(crc), u64::from_le_bytes(bytes)) } as u32;
        // SAFETY: as for four bytes.
        #[cfg(all(not(miri), target_arch = "aarch64"))]
        let crc = unsafe { core::arch::aarch64::__crc32cd(crc, u64::from_le_bytes(bytes)) };
        Self(crc)
    }

    /// The value over the bytes added so far.
    #[inline]
    pub fn value(self) -> u32 {
        let Self(crc) = self;
        crc
    }
}

/// The same step without the instruction.
///
/// Miri refuses the instruction unless the build enables the CPU feature,
/// which the default target does not.
#[cfg(miri)]
fn bitwise(crc: u32, bytes: &[u8]) -> u32 {
    bytes.iter().fold(crc, |crc, byte| {
        (0..8).fold(crc ^ u32::from(*byte), |crc, _| {
            (crc >> 1) ^ (0x82f6_3b78 & (crc & 1).wrapping_neg())
        })
    })
}
