#![allow(dead_code)]

use core::{
    cell::UnsafeCell,
    marker::PhantomData,
    sync::atomic::{AtomicU8, AtomicU32, AtomicU64},
};

mod first {
    #[repr(C)]
    pub struct Same {
        pub value: u32,
    }
}
mod second {
    #[repr(C)]
    pub struct Same {
        pub value: u64,
    }
}
#[repr(C)]
struct Pair<T, U> {
    first: T,
    second: U,
}
impl<T: Copy, U> Pair<T, U> {
    #[inline(never)]
    fn first<V>(&self, _: V) -> T {
        core::hint::black_box(self.first)
    }
}
#[repr(C, align(64))]
struct Config {
    small: u8,
    counter: AtomicU64,
    cell: UnsafeCell<u32>,
    left: first::Same,
    right: second::Same,
    pair: Pair<u16, u64>,
    other: Pair<u64, u16>,
    pointer: *const u64,
    marker: PhantomData<u8>,
}
#[repr(C)]
struct SmallAtomic {
    value: AtomicU8,
}
#[repr(C)]
struct AtomicArray {
    values: [AtomicU32; 2],
}
#[repr(i8)]
enum Signed {
    Negative = -3,
    Positive = 7,
}
#[repr(u64)]
enum Unsigned {
    High = 0x8000_0000_0000_0001,
}
#[repr(C, u8)]
enum Tagged {
    Empty,
    Value(u32),
}
#[repr(C, i8)]
enum TaggedSigned {
    Negative(u32) = -3,
    Positive(u8) = 7,
}
struct Niche {
    value: Option<core::num::NonZeroU64>,
}
#[repr(C)]
struct Reordered {
    first: u8,
    nested: RustOrder,
}
struct RustOrder {
    small: u8,
    large: u64,
    medium: u16,
}

#[repr(C, packed)]
struct Packed {
    wide: u64,
    small: u8,
}
#[repr(C, packed(2))]
struct PackedTwo {
    wide: u64,
    small: u8,
}
#[repr(C)]
union OpaqueUnion {
    niche: Option<core::num::NonZeroU64>,
    bits: u64,
}
#[repr(C)]
struct RustNames {
    abs_count: u64,
    byte: u8,
    packed: Packed,
    packed_two: PackedTwo,
    opaque: OpaqueUnion,
}

mod mirror {
    /// A type another package has a view of, as Rust mirrors of C structs
    /// are.
    #[repr(C)]
    pub struct Table<const K: usize> {
        pub words: [u64; 2],
    }
}
#[repr(u128)]
enum Wide {
    Low = 1,
    High = 1 << 100,
}
/// A one-value enum of constants without a representation: it has no tag.
enum Tagless {
    Only = 7,
}
#[repr(C)]
struct Mirrors {
    narrow: mirror::Table<4>,
    wide: mirror::Table<16>,
    count: u32,
}

/// The values a control plane takes as constants, one field each.
#[repr(C)]
pub struct Constants {
    name: &'static str,
    empty: &'static str,
    small: u8,
    wide: u64,
    negative: i32,
    index: usize,
}
pub static CONSTANTS: Constants = Constants {
    name: "fixture",
    empty: "",
    small: 7,
    wide: u64::MAX,
    negative: -5,
    index: 42,
};
std::thread_local! {
    /// Thread-local storage, whose template section has an address and no
    /// bytes in the image, overlapping what the loader maps after it.
    static SCRATCH: core::cell::Cell<[u64; 1024]> = const { core::cell::Cell::new([0; 1024]) };
}
/// A static with a field no Go constant holds.
#[repr(C)]
pub struct Flags {
    enabled: bool,
}
pub static FLAGS: Flags = Flags { enabled: true };

fn main() {
    core::hint::black_box((&CONSTANTS, &FLAGS));
    SCRATCH.with(|scratch| {
        scratch.set(core::hint::black_box([1; 1024]));
        core::hint::black_box(scratch.get());
    });
    core::hint::black_box(Pair { first: 7u16, second: 9u64 }.first(1u8));
    core::hint::black_box(core::ptr::null::<(
        Config,
        SmallAtomic,
        AtomicArray,
        Signed,
        Unsigned,
        Tagged,
        TaggedSigned,
        Niche,
        Reordered,
        RustNames,
        Mirrors,
        Wide,
        Tagless,
    )>());
    println!(
        "{} {} {} {} {}",
        core::mem::size_of::<Config>(),
        core::mem::align_of::<Config>(),
        core::mem::offset_of!(Config, counter),
        core::mem::offset_of!(Config, cell),
        core::mem::offset_of!(Config, pointer)
    );
}
