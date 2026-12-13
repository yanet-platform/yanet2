// The SDK's per-worker fields, laid out as yanet-sys declares them, under
// the crate and module paths the Rust frontend maps to shm.PerWorker,
// shm.PerWorkerSlice and shm.PerWorkerChunks; linked with the yanet_shm
// fixture, whose relative pointer they hold. Its main retains the roots of
// both crates.
#![allow(dead_code)]

pub mod dp {
    pub mod fields {
        use core::marker::PhantomData;

        use yanet_shm::rel::RelPtr;

        #[repr(C)]
        pub struct PerWorker<T> {
            slots: RelPtr<T>,
            workers: u64,
        }

        #[repr(C)]
        pub struct PerWorkerSlice<T> {
            regions: RelPtr<isize>,
            workers: u64,
            len: u64,
            _element: PhantomData<fn() -> T>,
        }
    }

    pub mod chunks {
        use core::marker::PhantomData;

        use yanet_shm::rel::RelPtr;

        #[repr(C)]
        pub struct PerWorkerChunks<T> {
            table: RelPtr<isize>,
            workers: u64,
            #[cfg(equal_chunks)]
            chunks: u64,
            len: u64,
            #[cfg(not(equal_chunks))]
            chunk_len: u64,
            _element: PhantomData<fn() -> T>,
        }
    }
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

#[repr(C)]
pub struct Workers {
    budgets: dp::fields::PerWorker<Budget>,
    buckets: dp::fields::PerWorkerSlice<Bucket>,
    records: dp::chunks::PerWorkerChunks<Record>,
}

fn main() {
    core::hint::black_box(core::ptr::null::<(yanet_shm::Holder, Workers)>());
}
