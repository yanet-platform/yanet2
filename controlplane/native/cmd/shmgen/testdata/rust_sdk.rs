// Mirror the SDK paths and descriptors so the fixture can vary the wrapper
// and its physical storage independently of the installed SDK.
#![allow(dead_code)]

pub mod dp {
    pub mod fields {
        #[cfg(any(stale_slot, stale_region))]
        use core::marker::PhantomData;

        use yanet_shm::rel::RelPtr;

        #[cfg(any(stale_slot, stale_region))]
        #[repr(C)]
        pub struct PerWorker<T> {
            slots: RelPtr<T>,
            workers: u64,
        }

        #[cfg(any(stale_slot, stale_region))]
        #[repr(C)]
        pub struct PerWorkerSlice<T> {
            regions: RelPtr<isize>,
            workers: u64,
            len: u64,
            _element: PhantomData<fn() -> T>,
        }

        /// The slice descriptor of a component's record.
        #[repr(C)]
        pub struct Slice<T> {
            ptr: RelPtr<T>,
            len: u64,
        }
    }

    pub mod chunks {
        use core::marker::PhantomData;

        use yanet_shm::rel::RelPtr;

        #[cfg(stale_chunks)]
        #[repr(C)]
        pub struct PerWorkerChunks<T> {
            table: RelPtr<isize>,
            workers: u64,
            len: u64,
            chunk_len: u64,
            _element: PhantomData<fn() -> T>,
        }

        /// The chunks descriptor of a component's record.
        #[repr(C)]
        pub struct Chunks<T> {
            table: RelPtr<isize>,
            #[cfg(not(reordered_chunks))]
            len: u64,
            chunk_len: u64,
            #[cfg(reordered_chunks)]
            len: u64,
            _element: PhantomData<T>,
        }
    }

    pub mod worker {
        use core::marker::PhantomData;

        use yanet_shm::rel::RelPtr;

        /// The unsized shape of the per-worker chunk table of earlier SDKs.
        #[cfg(any(stale_table, other_container))]
        pub struct Chunks<T> {
            _shape: [T],
        }

        pub trait WorkerShape {
            type Layout;
        }

        impl<T> WorkerShape for T {
            #[cfg(not(slice_as_slot))]
            type Layout = Slot<T>;
            #[cfg(slice_as_slot)]
            type Layout = yanet_shm::rel::Slice<T>;
        }

        impl<T> WorkerShape for [T] {
            type Layout = Region<T>;
        }

        #[cfg(any(stale_table, other_container))]
        impl<T> WorkerShape for Chunks<T> {
            #[cfg(not(other_container))]
            type Layout = ChunkTable<T>;
            #[cfg(other_container)]
            type Layout = Other<T>;
        }

        #[repr(C)]
        #[cfg_attr(aligned_worker, repr(align(16)))]
        pub struct PerWorker<S: ?Sized + WorkerShape> {
            layout: S::Layout,
            #[cfg(extra_worker_field)]
            extra: u64,
        }

        #[repr(C)]
        pub struct Slot<T> {
            slots: RelPtr<T>,
            workers: u64,
        }

        #[repr(C)]
        pub struct Region<T> {
            regions: RelPtr<isize>,
            workers: u64,
            len: u64,
            _element: PhantomData<fn() -> T>,
        }

        #[cfg(other_container)]
        #[repr(C)]
        pub struct Other<T> {
            table: RelPtr<isize>,
            workers: u64,
            len: u64,
            chunk_len: u64,
            _element: PhantomData<fn() -> T>,
        }

        /// The per-worker chunk table of earlier SDKs, which shmgen refuses.
        #[cfg(any(stale_table, direct_table, other_container))]
        #[repr(C)]
        pub struct ChunkTable<T> {
            table: RelPtr<isize>,
            workers: u64,
            len: u64,
            chunk_len: u64,
            _element: PhantomData<fn() -> T>,
        }
    }
}

/// A component's record as `derive(Storage)` generates it, a borrowed
/// header and chunks, which the component's Go package mirrors.
pub mod slab {
    use crate::dp::chunks::Chunks;

    #[repr(C)]
    pub struct Header {
        len: u32,
        free: u32,
    }

    #[repr(C)]
    pub struct Slot<T> {
        value: T,
        next: u32,
    }

    /// A member that holds a descriptor below the record's own members.
    #[repr(C)]
    pub struct Nested<T> {
        inner: Chunks<T>,
    }

    /// An enum whose variant holds a descriptor.
    #[repr(C, u8)]
    pub enum Choice<T> {
        Empty,
        Full { chunks: Chunks<T> },
    }

    /// An enum that holds no descriptor.
    #[repr(C, u8)]
    pub enum Mode {
        Idle,
        Busy { count: u32 },
    }

    #[repr(C)]
    pub struct SlabStorage<T> {
        header: Header,
        slots: Chunks<Slot<T>>,
        #[cfg(deep_descriptor)]
        nested: Nested<T>,
        #[cfg(deep_array)]
        nested: [Chunks<T>; 2],
        #[cfg(deep_variant)]
        nested: Choice<T>,
        #[cfg(deep_pointer)]
        nested: yanet_shm::rel::RelPtr<Chunks<T>>,
        #[cfg(plain_variant)]
        mode: Mode,
    }
}

/// The values of the slab's two instances.
#[repr(C)]
pub struct A {
    key: u64,
}

#[repr(C)]
pub struct B {
    address: [u8; 16],
}

/// A slab placed per worker and in place.
#[repr(C)]
pub struct Components {
    flows: PerWorker<slab::SlabStorage<A>>,
    peers: slab::SlabStorage<B>,
}

/// A value of one worker's slot.
#[repr(C)]
pub struct Budget {
    tokens: u64,
}

/// A value of one worker's region, which only the field's type names.
#[repr(C)]
pub struct Bucket {
    keys: [u32; 4],
}

/// A value of one worker's chunks, which only the field's type names.
#[repr(C)]
pub struct Record {
    flow: [u32; 3],
}

/// A component's record, as `derive(Storage)` generates it: a borrowed
/// value, the descriptors of borrowed chunks and a slice, and a copied value.
/// The two descriptors have elements of their own.
#[repr(C)]
pub struct PoolStorage<T, U> {
    used: u64,
    entries: dp::chunks::Chunks<T>,
    tail: dp::fields::Slice<U>,
    limit: u32,
}

#[cfg(any(stale_table, other_container))]
use dp::worker::Chunks;
use dp::worker::PerWorker;

#[repr(C)]
pub struct Workers {
    budgets: PerWorker<Budget>,
    fixed: PerWorker<[u64; 8]>,
    buckets: PerWorker<[Bucket]>,
    #[cfg(any(stale_table, other_container))]
    records: PerWorker<Chunks<Record>>,
    #[cfg(direct_table)]
    table: dp::worker::ChunkTable<Record>,
    chunked: PerWorker<dp::chunks::Chunks<Record>>,
    pools: PerWorker<PoolStorage<Record, Budget>>,
    pool: PoolStorage<u64, u32>,
    nested: Counters,
    slot: Group<PerWorker<u64>>,
    region: Group<PerWorker<[u64]>>,
    rows: Group<PerWorker<[[u32; 4]]>>,
    marker: Group<core::marker::PhantomData<[u8]>>,
    #[cfg(not(stale_box))]
    callback: Group<core::marker::PhantomData<fn() -> yanet_shm::rel::ShmBox<[u64]>>>,
    #[cfg(stale_slot)]
    stale: dp::fields::PerWorker<Budget>,
    #[cfg(stale_region)]
    stale: dp::fields::PerWorkerSlice<Bucket>,
    #[cfg(stale_chunks)]
    stale: dp::chunks::PerWorkerChunks<Record>,
}

#[repr(C)]
pub struct Group<T> {
    count: u64,
    value: T,
}

#[repr(C)]
pub struct Counters {
    layout: PerWorker<u64>,
}

fn main() {
    core::hint::black_box(core::ptr::null::<(yanet_shm::Holder, Workers, Components)>());
}
