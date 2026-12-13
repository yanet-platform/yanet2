//! Logical worker fields and their fixed-size shared-memory descriptors.

use core::marker::PhantomData;

use yanet_shm::{rel::RelPtr, shm::ShmLayout};

/// Private state for each worker, selected by what one worker borrows.
///
/// `PerWorker<T>` holds one slot per worker, even for a fixed array.
/// `PerWorker<[T]>` gives each worker a contiguous region of runtime length.
/// `PerWorker<Chunks<T>>` spans independently allocated blocks. Preparation
/// resolves a handle for the current worker. Only the handler's call can
/// open it, and its borrow ends before the next call.
#[repr(C)]
pub struct PerWorker<S: ?Sized + WorkerShape> {
    pub(super) layout: S::Layout,
}

// SAFETY: the single repr(C) field determines validity, size and alignment.
// The wrapper has no destructor and imposes no extra validity requirements.
unsafe impl<S> ShmLayout for PerWorker<S>
where
    S: ?Sized + WorkerShape + 'static,
    S::Layout: ShmLayout,
{
}

/// A sequence stored in separate blocks, opened as
/// [`ChunksMut`](super::ChunksMut).
///
/// The unsized tail distinguishes this shape from a fixed-size slot. Only
/// the descriptor is stored, never a value of this type.
pub struct Chunks<T> {
    _shape: [T],
}

// Only the representation depends on the shape. Payload bounds belong on
// the operations so a generic component can name its fields without them.
pub trait WorkerShape {
    type Layout;
}

impl<T> WorkerShape for T {
    type Layout = Slot<T>;
}

impl<T> WorkerShape for [T] {
    type Layout = Region<T>;
}

impl<T> WorkerShape for Chunks<T> {
    type Layout = ChunkTable<T>;
}

#[repr(C)]
pub struct Slot<T> {
    pub slots: RelPtr<T>,
    pub workers: u64,
}

#[repr(C)]
pub struct Region<T> {
    pub regions: RelPtr<isize>,
    pub workers: u64,
    pub len: u64,
    _element: PhantomData<fn() -> T>,
}

#[repr(C)]
pub struct ChunkTable<T> {
    pub table: RelPtr<isize>,
    pub workers: u64,
    pub len: u64,
    pub chunk_len: u64,
    _element: PhantomData<fn() -> T>,
}

// SAFETY: each descriptor is a frozen relative pointer and unsigned counts.
// They accept every bit pattern, have word alignment and need no drop.
// The graph owns all blocks, and payloads cannot own further storage.
unsafe impl<T> ShmLayout for Slot<T> where T: Copy + ShmLayout {}
// SAFETY: as for slots, with an additional element count.
unsafe impl<T> ShmLayout for Region<T> where T: Copy + ShmLayout {}
// SAFETY: as for regions, with an additional chunk length.
unsafe impl<T> ShmLayout for ChunkTable<T> where T: Copy + ShmLayout {}

// SAFETY: the descriptor is frozen. Only the current worker can open its
// handle, and a call cannot leave that worker's thread. The payload can
// move from its initializing thread to the worker.
unsafe impl<T> Sync for Slot<T> where T: Copy + ShmLayout + Send {}
// SAFETY: as for slots, with a frozen table of private regions.
unsafe impl<T> Sync for Region<T> where T: Copy + ShmLayout + Send {}
// SAFETY: as for slots, with a frozen table of private chunks.
unsafe impl<T> Sync for ChunkTable<T> where T: Copy + ShmLayout + Send {}

// Offsets are relative to the field's first word, including through the
// nominal wrapper. The control plane writes the counts in this order.
const _: () = {
    use core::mem::offset_of;

    assert!(size_of::<PerWorker<u64>>() == 16);
    assert!(align_of::<PerWorker<u64>>() == 8);
    assert!(offset_of!(PerWorker<u64>, layout.slots) == 0);
    assert!(offset_of!(PerWorker<u64>, layout.workers) == 8);
    assert!(size_of::<PerWorker<[u64]>>() == 24);
    assert!(align_of::<PerWorker<[u64]>>() == 8);
    assert!(offset_of!(PerWorker<[u64]>, layout.regions) == 0);
    assert!(offset_of!(PerWorker<[u64]>, layout.workers) == 8);
    assert!(offset_of!(PerWorker<[u64]>, layout.len) == 16);
    assert!(size_of::<PerWorker<Chunks<u64>>>() == 32);
    assert!(align_of::<PerWorker<Chunks<u64>>>() == 8);
    assert!(offset_of!(PerWorker<Chunks<u64>>, layout.table) == 0);
    assert!(offset_of!(PerWorker<Chunks<u64>>, layout.workers) == 8);
    assert!(offset_of!(PerWorker<Chunks<u64>>, layout.len) == 16);
    assert!(offset_of!(PerWorker<Chunks<u64>>, layout.chunk_len) == 24);
};
