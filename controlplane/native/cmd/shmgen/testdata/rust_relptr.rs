// The SDK's relative pointer, laid out as yanet-shm declares it, under the
// crate and module path the Rust frontend maps to shm.Ptr. Built with
// --cfg unsigned_offset, its offset is unsigned, which the frontend refuses.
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
}

/// A list node: a relative pointer back to its own type.
#[repr(C)]
struct Node {
    value: u32,
    next: rel::RelPtr<Node>,
}

#[repr(C)]
struct Holder {
    node: rel::RelPtr<Node>,
    nested: rel::RelPtr<rel::RelPtr<u32>>,
    words: rel::RelPtr<[u16; 4]>,
}

fn main() {
    core::hint::black_box(core::ptr::null::<Holder>());
}
