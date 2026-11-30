//! Layout contract of shared-memory types.
//!
//! A configuration is a `#[repr(C)]` struct implementing `ShmLayout`. The
//! trait is `unsafe`; this crate implements it for an allow-list of leaves,
//! arrays and the owned edges, and a struct or an enum gets it from
//! `#[derive(ShmLayout)]`, so every implementor is valid for every bit pattern
//! C may write, needs no drop and is aligned to at most 64. An enum's tag is
//! the one exception: its producers write only its variants' tags, and zero is
//! one of them, so zeroed memory holds a value. Padding may be uninitialized
//! and is never accessed as data. An IPv4 or IPv6 address of
//! `core::net` is a leaf too: the standard library documents no layout for
//! it, so the build checks the one this crate relies on.

use core::{
    marker::PhantomData,
    mem::{align_of, transmute},
    net::{Ipv4Addr, Ipv6Addr},
    sync::atomic::{AtomicI8, AtomicI16, AtomicI32, AtomicI64, AtomicU8, AtomicU16, AtomicU32, AtomicU64},
};

use crate::{
    layout::{Field, Kind, Node, Param},
    rel::{RelPtr, ShmBox, ShmSlice},
};

/// Largest alignment a shared-memory type may require.
///
/// The block allocator aligns a block to at least the smaller of this and its
/// size rounded up to a power of two, so a type aligned to at most this is
/// aligned in any block of at least its size.
///
/// C's `MEMORY_BLOCK_MAX_ALIGN` (`common/memory_block.h`): blocks are
/// naturally aligned up to the 2 MiB hugepage, but a build with the address
/// sanitizer shifts each one by its 64-byte red zone. This crate has no C, so
/// `yanet-sys` asserts the two are equal.
#[doc(alias = "MEMORY_BLOCK_MAX_ALIGN")]
pub const MAX_ALIGN: usize = 64;

/// Marks a type that may live in shared memory.
///
/// # Safety
///
/// Implementors are `#[repr(C)]` structs, allow-listed leaves, arrays or the
/// owned edges such that every bit pattern is a valid value, dropping is a
/// no-op and the alignment is at most [`MAX_ALIGN`]. A `#[repr(C)]` enum
/// relaxes the first for its tag alone, wherever the enum lies, in a struct,
/// an array or another field type too: its producers write the tag only from
/// its variants, as they write an edge only from a block, and one variant's
/// tag is zero, so zeroed memory holds a valid value. Padding may be
/// uninitialized; this trait permits typed field access, not viewing the
/// object representation as an initialized byte slice.
pub unsafe trait ShmLayout: Sized + 'static {
    /// The description of the layout, for the Go views.
    ///
    /// A type that describes nothing of itself is opaque, and the generator
    /// refuses a root that reaches it in a field holding bytes.
    const LAYOUT: &'static Node = &Node::of::<Self>(Kind::Opaque);
}

macro_rules! plain_leaf {
    ($({ signed: $signed:literal, atomic: $atomic:literal }: $($ty:ty),*;)*) => {$($(
        // SAFETY: the leaf accepts every bit pattern, has no padding, needs
        // no drop and is aligned to at most 8.
        unsafe impl ShmLayout for $ty {
            const LAYOUT: &'static Node = &Node::of::<Self>(Kind::Int { signed: $signed, atomic: $atomic });
        }
    )*)*};
}

plain_leaf! {
    { signed: false, atomic: false }: u8, u16, u32, u64;
    { signed: true, atomic: false }: i8, i16, i32, i64, isize;
    { signed: false, atomic: true }: AtomicU8, AtomicU16, AtomicU32, AtomicU64;
    { signed: true, atomic: true }: AtomicI8, AtomicI16, AtomicI32, AtomicI64;
}

// SAFETY: the unit type has no bytes, so it has no invalid pattern, no
// padding and no drop, and is aligned to 1.
unsafe impl ShmLayout for () {}

// SAFETY: PhantomData has size zero and alignment one for every T. It holds
// no value of T, accepts the empty bit pattern and never runs T's destructor.
unsafe impl<T> ShmLayout for PhantomData<T> where T: ?Sized + 'static {}

// The build proves the layout of an address that the leaves below rely on.
//
// The standard library documents no layout for its addresses. An address
// must be its octets in network order and nothing else, and a standard
// library that lays one out in another way stops the build here.
const _: () = {
    const V4: [u8; 4] = [0x0a, 0x1b, 0x2c, 0x3d];
    const V6: [u8; 16] = [
        0x20, 0x01, 0x0d, 0xb8, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
    ];
    // SAFETY: every pattern of four bytes is an address.
    //
    // The standard library makes an address of any four octets and gives
    // the same octets back, so the type has a value for every such pattern.
    // A transmute compiles only between types of one size, and a type of
    // four bytes with that many values has no invalid pattern and no
    // padding.
    let v4 = unsafe { transmute::<[u8; 4], Ipv4Addr>(V4) };
    // SAFETY: as above, over sixteen octets.
    let v6 = unsafe { transmute::<[u8; 16], Ipv6Addr>(V6) };
    // Arrays do not compare in a constant, the numbers of their bytes do.
    assert!(u32::from_be_bytes(v4.octets()) == u32::from_be_bytes(V4));
    assert!(u128::from_be_bytes(v6.octets()) == u128::from_be_bytes(V6));
    assert!(align_of::<Ipv4Addr>() == 1 && align_of::<Ipv6Addr>() == 1);
};

// SAFETY: an address is its octets alone, as the build proved above: every
// bit pattern is a value, with no padding, no drop and an alignment of 1.
unsafe impl ShmLayout for Ipv4Addr {
    const LAYOUT: &'static Node = <[u8; 4]>::LAYOUT;
}

// SAFETY: as for the IPv4 address.
unsafe impl ShmLayout for Ipv6Addr {
    const LAYOUT: &'static Node = <[u8; 16]>::LAYOUT;
}

// SAFETY: an array of layout elements has no padding between elements and
// accepts every bit pattern its elements accept.
unsafe impl<T: ShmLayout, const N: usize> ShmLayout for [T; N] {
    const LAYOUT: &'static Node = &Node::of::<Self>(Kind::Array { len: N, elem: T::LAYOUT });
}

// SAFETY: an offset accepts every bit pattern; the block it names is owned
// by the graph and aligned for `T` by the control plane.
unsafe impl<T: ShmLayout> ShmLayout for ShmBox<T> {
    const LAYOUT: &'static Node = &Node::of::<Self>(Kind::Edge {
        kind: "box",
        members: &[Field {
            name: "ptr",
            offset: ShmBox::<T>::PTR_OFFSET,
            ty: <RelPtr<Param<0>>>::LAYOUT,
        }],
        args: &[T::LAYOUT],
    });
}

// SAFETY: as for the box, over the whole element range; an empty slice is
// NULL with a zero count.
unsafe impl<T: ShmLayout> ShmLayout for ShmSlice<T> {
    const LAYOUT: &'static Node = &Node::of::<Self>(Kind::Edge {
        kind: "slice",
        members: &[
            Field {
                name: "ptr",
                offset: ShmSlice::<T>::PTR_OFFSET,
                ty: <RelPtr<Param<0>>>::LAYOUT,
            },
            Field {
                name: "len",
                offset: ShmSlice::<T>::LEN_OFFSET,
                ty: u64::LAYOUT,
            },
        ],
        args: &[T::LAYOUT],
    });
}

// SAFETY: an offset accepts every bit pattern, needs no drop and is aligned
// to 8; whoever follows it checks the target.
unsafe impl<T: ShmLayout> ShmLayout for RelPtr<T> {
    const LAYOUT: &'static Node = &Node::of::<Self>(Kind::Ptr { target: T::LAYOUT });
}

// SAFETY: a placeholder has no bytes, so it has no invalid pattern, no
// padding and no drop, and is aligned to 1.
unsafe impl<const N: usize> ShmLayout for Param<N> {
    const LAYOUT: &'static Node = &Node::of::<Self>(Kind::Param { index: N });
}
