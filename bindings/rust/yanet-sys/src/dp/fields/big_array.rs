//! Per-worker arrays larger than one block of the allocator.

use core::marker::PhantomData;

use yanet_shm::{layout::Param, rel::RelPtr, root::ShmRoot, shm::ShmLayout};

use super::{PerWorkerSlice, next_line};
use crate::dp::{
    cx::{Cx, PrepareCx},
    module::Module,
};

/// An array of values of `T` per dataplane worker, each worker's array split
/// into equal chunks of blocks of their own, so it may exceed the allocator's
/// largest block; a prepare step makes the handle of its worker's array with
/// [`Self::handle`], and the handler reads and writes its values in place
/// through it.
///
/// Every chunk holds `chunk_len` values, so a value never straddles two chunks
/// and its chunk is its index divided by that length; the control plane sizes
/// the chunks, and with them the values, which are whole chunks. The field
/// holds a table of the `chunk_count` chunks of each worker in turn, each
/// entry the offset of its chunk's block from the entry. A chunk is laid out as
/// a region of [`PerWorkerSlice`]: it starts on a 128-byte line and spans whole
/// lines of its block, so no chunk shares a cache line of up to 128 bytes with
/// another worker's.
///
/// Values live as long as the configuration that holds them: state that must
/// survive updates belongs in an object.
#[repr(C)]
pub struct PerWorkerBigArray<T> {
    chunks: RelPtr<isize>,
    workers: u64,
    chunk_count: u64,
    chunk_len: u64,
    // What a chunk holds; the field stores the table and the counts only.
    _element: PhantomData<fn() -> T>,
}

impl<T: Copy + ShmLayout> PerWorkerBigArray<T> {
    /// Bytes of the block of a chunk of the given number of values, as of a
    /// region of [`PerWorkerSlice`].
    #[doc(hidden)]
    pub const fn chunk_block(len: usize) -> Option<usize> {
        PerWorkerSlice::<T>::region_block(len)
    }

    /// Address of the first value of the chunk block at the given address:
    /// the next 128-byte line.
    #[doc(hidden)]
    #[inline(always)]
    pub const fn first_element(block: usize) -> usize {
        next_line(block)
    }

    /// A handle on the array of the prepare context's worker, for its
    /// prepared value: the only way to its values, which the handler borrows
    /// through it; `None` when a module's context is not among its
    /// generation's worker contexts, when the field holds no array for the
    /// context's worker, or when its counts overflow. A field of no table, or
    /// of no values, makes the handle of an empty array.
    ///
    /// ```
    /// use yanet_sys::dp::{Batch, CommitCx, Cx, Module, PerWorkerBigArray, Verdict, WorkerBigArray};
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = PerWorkerBigArray<u64>;
    ///     type Prepared<'p> = Option<WorkerBigArray<'p, u64>>;
    ///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         let table = *cx.prepared();
    ///         batch.dispatch(|packet| {
    ///             if let Some(table) = table {
    ///                 let hash = usize::from(packet.data()[0]);
    ///                 if let Some(bucket) = hash
    ///                     .checked_rem(table.len())
    ///                     .and_then(|idx| table.get_mut(cx, idx))
    ///                 {
    ///                     *bucket += 1;
    ///                 }
    ///             }
    ///             Verdict::Pass
    ///         });
    ///     }
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Option<WorkerBigArray<'p, u64>> {
    ///         cx.config().handle(cx)
    ///     }
    /// }
    /// ```
    ///
    /// Only a prepare context makes one:
    ///
    /// ```compile_fail,E0277
    /// # use yanet_sys::dp::{Cx, Module, PerWorkerBigArray};
    /// fn late<'id, M: Module<Config = PerWorkerBigArray<u64>>>(cx: &Cx<'id, M>) {
    ///     let _ = cx.config().handle(cx);
    /// }
    /// ```
    #[inline(always)]
    pub fn handle<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Option<WorkerBigArray<'p, T>> {
        const { assert!(size_of::<T>() != 0, "a big array holds values that take bytes") };
        let worker = cx.prepare_worker()?;
        if worker >= self.workers {
            return None;
        }
        let root = cx.graph().root();
        let len = usize::try_from(self.chunk_count.checked_mul(self.chunk_len)?).ok()?;
        self.chunk_len.checked_mul(size_of::<T>() as u64)?;
        if self.chunks.offset() == 0 || len == 0 {
            return Some(WorkerBigArray {
                root,
                row: 0,
                len: 0,
                chunk_len: 1,
                _brand: PhantomData,
                _element: PhantomData,
            });
        }
        let row = worker
            .checked_mul(self.chunk_count)?
            .checked_mul(size_of::<isize>() as u64)?;
        let table = core::ptr::from_ref(self)
            .addr()
            .wrapping_add_signed(self.chunks.offset());
        Some(WorkerBigArray {
            root,
            row: table.wrapping_add(usize::try_from(row).ok()?),
            len,
            chunk_len: usize::try_from(self.chunk_len).ok()?,
            _brand: PhantomData,
            _element: PhantomData,
        })
    }
}

/// The array of one worker of a [`PerWorkerBigArray`], made by that worker's
/// prepare step and kept in its prepared value; the handler borrows a value
/// through it with its call context, shared or mutably, and changes it in
/// place.
///
/// Only the handler's call context of the same brand reaches the values, as
/// for a [`super::WorkerSlice`]; a prepare step makes and stores the handle
/// but cannot use it:
///
/// ```compile_fail,E0308
/// # use yanet_sys::dp::{CommitCx, Module, PerWorkerBigArray};
/// fn early<'p, M: Module<Config = PerWorkerBigArray<u64>>>(cx: &CommitCx<'p, M>) {
///     if let Some(table) = cx.config().handle(cx) {
///         table.get_mut(cx, 0);
///     }
/// }
/// ```
///
/// The handle is `Copy` and, for `Send` values, `Send`, as the prepared value
/// travels from the assigner thread to its worker, and not `Sync`:
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::WorkerBigArray;
/// fn shared<T: Sync>() {}
/// shared::<WorkerBigArray<'static, u64>>();
/// ```
///
/// It has no shared-memory layout, so it is never a configuration field,
/// which would outlive the chunks it points into:
///
/// ```compile_fail,E0277
/// # use yanet_shm::shm::ShmLayout;
/// # use yanet_sys::dp::WorkerBigArray;
/// fn layout<T: ShmLayout>() {}
/// layout::<WorkerBigArray<'static, u64>>();
/// ```
pub struct WorkerBigArray<'p, T> {
    root: ShmRoot,
    // Address of the worker's first table entry.
    row: usize,
    len: usize,
    // Values in a chunk, not zero.
    chunk_len: usize,
    // Invariant brand of the context that made or read the handle: only the
    // call context of the same brand, on the handle's worker, uses it.
    _brand: PhantomData<fn(&'p ()) -> &'p ()>,
    // What the chunks hold.
    _element: PhantomData<fn() -> T>,
}

impl<T: Copy + ShmLayout> Clone for WorkerBigArray<'_, T> {
    fn clone(&self) -> Self {
        *self
    }
}

impl<T: Copy + ShmLayout> Copy for WorkerBigArray<'_, T> {}

// SAFETY: the handle is the mapping, an address and counts and touches nothing
// by itself; every borrow takes the call context of the handle's brand, which
// is neither `Send` nor `Sync` and runs on the handle's worker; the values it
// reaches are `Send`, as they move to that worker's thread.
unsafe impl<T: Copy + ShmLayout + Send> Send for WorkerBigArray<'_, T> {}

impl<'id, T: Copy + ShmLayout> WorkerBigArray<'id, T> {
    /// Number of values in the array.
    #[inline(always)]
    pub fn len(&self) -> usize {
        self.len
    }

    /// Whether the array is empty.
    #[inline(always)]
    pub fn is_empty(&self) -> bool {
        self.len == 0
    }

    /// The value at the index, borrowed shared while the call context stays
    /// borrowed; `None` past the array.
    ///
    /// Every write to a value takes the context mutably, through
    /// [`Self::get_mut`], as for a [`super::WorkerSlice`], so a shared borrow
    /// never overlaps a mutable one:
    ///
    /// ```compile_fail,E0502
    /// # use yanet_sys::dp::{Cx, Module, WorkerBigArray};
    /// fn peek<'id, M>(cx: &mut Cx<'id, M>)
    /// where
    ///     M: Module<Prepared<'id> = Option<WorkerBigArray<'id, u64>>>,
    /// {
    ///     if let Some(table) = cx.prepared() {
    ///         let value = table.get(cx, 1);
    ///         if let Some(changed) = table.get_mut(cx, 0) {
    ///             *changed = value.copied().unwrap_or(0);
    ///         }
    ///     }
    /// }
    /// ```
    #[inline(always)]
    pub fn get<'a, M: Module>(&self, _cx: &'a Cx<'id, M>, idx: usize) -> Option<&'a T> {
        // SAFETY: as for the value's address; nothing writes the value while
        // the borrow lives: the context stays borrowed for as long, and every
        // write to a value, through this handle or any copy of any handle,
        // takes that context mutably.
        self.value(idx).map(|value| unsafe { &*value })
    }

    /// The value at the index, borrowed mutably while the call context stays
    /// mutably borrowed, which changes it in place; `None` past the array.
    ///
    /// While the borrow lives, no other value is borrowed, even through a
    /// copy of the handle:
    ///
    /// ```compile_fail,E0499
    /// # use yanet_sys::dp::{Cx, Module, WorkerBigArray};
    /// fn twice<'id, M>(cx: &mut Cx<'id, M>)
    /// where
    ///     M: Module<Prepared<'id> = Option<WorkerBigArray<'id, u64>>>,
    /// {
    ///     if let Some(table) = cx.prepared() {
    ///         let copy = *table;
    ///         let first = table.get_mut(cx, 0);
    ///         let second = copy.get_mut(cx, 1);
    ///         if let (Some(first), Some(second)) = (first, second) {
    ///             *first = *second;
    ///         }
    ///     }
    /// }
    /// ```
    #[inline(always)]
    pub fn get_mut<'a, M: Module>(&self, _cx: &'a mut Cx<'id, M>, idx: usize) -> Option<&'a mut T> {
        // SAFETY: as for the value's address; the borrow is unique while it
        // lives: the context stays mutably borrowed for as long, and every
        // borrow of a value, through this handle or any copy of any handle,
        // takes that context, so nothing else reaches the value.
        self.value(idx).map(|value| unsafe { &mut *value })
    }

    /// The address of the value at the index, none past the array.
    ///
    /// A prepare step made the handle for its context's worker, and it
    /// reached the caller only through the prepared value of that context or
    /// of the object context it links, under the call's brand, so the row is
    /// the call's worker's: an entry per chunk, written whole by the build
    /// and frozen with the configuration (attach: frozen), each the offset of
    /// a block whose first line starts the chunk's values, as many as the
    /// chunk length, aligned for `T`, written whole by the build, in a block
    /// the configuration or object holds at least as long as the call's
    /// generation (attach: reclaim), and touched by no other thread (attach:
    /// frozen).
    #[inline(always)]
    fn value(&self, idx: usize) -> Option<*mut T> {
        if idx >= self.len {
            return None;
        }
        let entry = self
            .row
            .wrapping_add((idx / self.chunk_len).wrapping_mul(size_of::<isize>()));
        // SAFETY: the index is in the array, so its chunk has an entry in the
        // worker's row, aligned and frozen, as above.
        let offset = unsafe { self.root.ptr::<isize>(entry).read() };
        let first = next_line(entry.wrapping_add_signed(offset));
        let within = idx % self.chunk_len;
        let value = self
            .root
            .ptr::<T>(first.wrapping_add(within.wrapping_mul(size_of::<T>())));
        debug_assert!(value.is_aligned(), "misaligned big array value");
        Some(value)
    }
}

// SAFETY: the shared field is an offset and three counts, which accept every
// bit pattern, with no padding and no drop; the chunks live in their blocks,
// which only the handles reach, each a worker's own chunks, used only with
// that worker's call context, which is neither `Send` nor `Sync` and so never
// leaves the worker's thread; the values are `Send`, as each chunk is reached
// from its worker's thread. The table is frozen with the configuration.
unsafe impl<T: Copy + ShmLayout + Send> Sync for PerWorkerBigArray<T> {}

// SAFETY: as above; the table and the chunks it names are owned by the graph,
// and the chunks hold plain values aligned for `T` by the control plane.
unsafe impl<T: Copy + ShmLayout> ShmLayout for PerWorkerBigArray<T> {
    edge_layout!(
        "per_worker_big_array",
        PerWorkerBigArray<Param<0>>,
        [chunks, workers, chunk_count, chunk_len],
        [T]
    );
}

// The field is four raw words, the table offset, then the worker count, the
// chunk count and the chunk length right after it, and its layout must stay
// what these assertions state.
const _: () = {
    assert!(size_of::<PerWorkerBigArray<u64>>() == 32);
    assert!(core::mem::offset_of!(PerWorkerBigArray<u64>, workers) == size_of::<isize>());
    assert!(core::mem::offset_of!(PerWorkerBigArray<u64>, chunk_count) == 2 * size_of::<isize>());
    assert!(core::mem::offset_of!(PerWorkerBigArray<u64>, chunk_len) == 3 * size_of::<isize>());
};
