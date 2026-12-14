// The SDK's relative pointer and its containers, laid out as yanet-shm
// declares them, under the crate and module path the Rust frontend maps to
// shm.Ptr, shm.Box and shm.Slice. The rejection cases vary one part of
// the stored representation at a time.
#![allow(dead_code)]

pub mod rel {
    use core::marker::PhantomData;

    #[repr(C)]
    pub struct RelPtr<T: ?Sized> {
        #[cfg(not(unsigned_offset))]
        offset: isize,
        #[cfg(unsigned_offset)]
        offset: usize,
        _target: PhantomData<T>,
    }

    #[cfg(not(stale_box))]
    pub use owned::ShmBox;
    #[cfg(slice_as_slot)]
    pub use owned::Slice;

    mod owned {
        use super::RelPtr;

        #[repr(C)]
        #[cfg_attr(aligned_box, repr(align(16)))]
        pub struct ShmBox<S: ?Sized + BoxShape> {
            layout: S::Layout,
            #[cfg(extra_box_field)]
            extra: u64,
        }

        pub trait BoxShape {
            type Layout;
        }

        impl<T> BoxShape for T {
            type Layout = Single<T>;
        }

        impl<T> BoxShape for [T] {
            #[cfg(not(any(single_for_slice, unsized_single, wrong_element)))]
            type Layout = Slice<T>;
            #[cfg(single_for_slice)]
            type Layout = Single<T>;
            #[cfg(unsized_single)]
            type Layout = Single<[T]>;
            #[cfg(wrong_element)]
            type Layout = Slice<u32>;
        }

        #[repr(C)]
        pub struct Single<T: ?Sized> {
            ptr: RelPtr<T>,
        }

        #[repr(C)]
        pub struct Slice<T> {
            #[cfg(reordered_slice)]
            len: u64,
            ptr: RelPtr<T>,
            #[cfg(not(reordered_slice))]
            len: u64,
        }
    }

    #[cfg(stale_box)]
    #[repr(C)]
    pub struct ShmBox<T> {
        ptr: RelPtr<T>,
    }

    #[cfg(stale_slice)]
    #[repr(C)]
    pub struct ShmSlice<T> {
        ptr: RelPtr<T>,
        len: u64,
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
pub struct Group<S> {
    value: S,
}

// A subword atomic has no Go view. Only the external box may hide it.
#[cfg(external_payload)]
#[repr(C)]
pub struct Payload {
    tag: core::sync::atomic::AtomicU8,
}

#[cfg(stale_box)]
pub type Holder = Node;

#[cfg(not(stale_box))]
#[repr(C)]
pub struct Holder {
    node: rel::RelPtr<Node>,
    nested: rel::RelPtr<rel::RelPtr<u32>>,
    words: rel::RelPtr<[u16; 4]>,
    boxed: rel::ShmBox<Node>,
    #[cfg(stale_slice)]
    items: rel::ShmSlice<u64>,
    #[cfg(not(stale_slice))]
    items: rel::ShmBox<[u64]>,
    fixed: rel::ShmBox<[u64; 4]>,
    nested_owned: rel::ShmBox<[rel::ShmBox<[u32]>]>,
    rows_owned: Group<rel::ShmBox<[[u32; 4]]>>,
    scalar_group: Group<rel::ShmBox<u64>>,
    fixed_group: Group<rel::ShmBox<[u64; 4]>>,
    slice_group: Group<rel::ShmBox<[u64]>>,
    #[cfg(external_payload)]
    external: Group<rel::ShmBox<[Payload]>>,
}
