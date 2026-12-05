// The SDK's relative pointer and its containers, laid out as yanet-shm
// declares them, under the crate and module path the Rust frontend maps to
// shm.Ptr, shm.Box and shm.Slice. Built with --cfg unsigned_offset, the
// pointer's offset is unsigned, and with --cfg reordered_slice, a slice
// keeps its length first; the frontend refuses both.
#![allow(dead_code)]

pub mod rel {
    use core::marker::PhantomData;

    #[repr(C)]
    pub struct RelPtr<T> {
        #[cfg(not(unsigned_offset))]
        offset: isize,
        #[cfg(unsigned_offset)]
        offset: usize,
        _target: PhantomData<T>,
    }

    #[repr(C)]
    pub struct ShmBox<T> {
        ptr: RelPtr<T>,
    }

    #[cfg(not(reordered_slice))]
    #[repr(C)]
    pub struct ShmSlice<T> {
        ptr: RelPtr<T>,
        len: u64,
    }
    #[cfg(reordered_slice)]
    #[repr(C)]
    pub struct ShmSlice<T> {
        len: u64,
        ptr: RelPtr<T>,
    }
}

/// A list node: a relative pointer and a box back to its own type.
#[repr(C)]
pub struct Node {
    value: u32,
    next: rel::RelPtr<Node>,
    child: rel::ShmBox<Node>,
}

#[repr(C)]
pub struct Holder {
    node: rel::RelPtr<Node>,
    nested: rel::RelPtr<rel::RelPtr<u32>>,
    words: rel::RelPtr<[u16; 4]>,
    boxed: rel::ShmBox<Node>,
    items: rel::ShmSlice<u64>,
}
