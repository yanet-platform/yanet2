//! The offset, length and segment-count fields of an mbuf.
//!
//! DPDK keeps them in two unions beside the raw words its vector drivers
//! write over them at once, so the bindings reach each field through its
//! union and the unnamed structure in it. A union aliases its fields
//! without moving them. Each function gives the address of a field in the
//! mbuf its pointer addresses; reading and writing through it is the
//! caller's, who knows the mbuf is valid and exclusively owned.

use core::ptr::addr_of_mut;

use crate::bindings::rte_mbuf;

/// Offset of the data in the buffer of the mbuf.
#[inline(always)]
pub(crate) fn data_off(mbuf: *const rte_mbuf) -> *mut u16 {
    // SAFETY: an address is taken through the pointer, of a field of the mbuf
    // it addresses; nothing is read or written.
    unsafe { addr_of_mut!((*mbuf.cast_mut()).__bindgen_anon_1.__bindgen_anon_1.data_off) }
}

/// Count of the segments of the packet, the head segment among them.
#[inline(always)]
pub(crate) fn nb_segs(mbuf: *const rte_mbuf) -> *mut u16 {
    // SAFETY: as for the data offset.
    unsafe { addr_of_mut!((*mbuf.cast_mut()).__bindgen_anon_1.__bindgen_anon_1.nb_segs) }
}

/// Length of the data of the first segment.
#[inline(always)]
pub(crate) fn data_len(mbuf: *const rte_mbuf) -> *mut u16 {
    // SAFETY: as for the data offset.
    unsafe { addr_of_mut!((*mbuf.cast_mut()).__bindgen_anon_2.__bindgen_anon_1.data_len) }
}

/// Length of the whole packet, the segments together.
#[inline(always)]
pub(crate) fn pkt_len(mbuf: *const rte_mbuf) -> *mut u32 {
    // SAFETY: as for the data offset.
    unsafe { addr_of_mut!((*mbuf.cast_mut()).__bindgen_anon_2.__bindgen_anon_1.pkt_len) }
}

/// Size of the buffer of the first segment.
#[inline(always)]
pub(crate) fn buf_len(mbuf: *const rte_mbuf) -> *mut u16 {
    // SAFETY: as for the data offset.
    unsafe { addr_of_mut!((*mbuf.cast_mut()).__bindgen_anon_2.__bindgen_anon_1.buf_len) }
}
