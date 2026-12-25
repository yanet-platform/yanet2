//! Runs of values in one block or many: the descriptor that stores them, in
//! which preparation finds the address of one contiguous range, and the handle
//! a worker opens its range through.

use core::{marker::PhantomData, ptr::NonNull};

use yanet_shm::{
    rel::RelPtr,
    shm::{AddressFree, ShmLayout},
};

use crate::{
    bindings,
    dp::{
        cx::PrepareCx,
        open::Open,
        record::{Record, Storage},
        refusal::Refusal,
    },
};

/// One block of a [`VSlice`], as C's `shm_vmap_extent`: a relative pointer to
/// the block in the linear mapping and its size in bytes.
///
/// The first entry of a table holds the number of the table's entries, and the
/// others zero.
#[repr(C)]
pub struct VMapExtent {
    block: RelPtr<u8>,
    bytes: u32,
    extent_count: u32,
}

/// A run of values of runtime length, as C's `shm_vmap_desc`: the record of a
/// `&mut [T]` field, and a configuration's table of any size.
///
/// The values lie in one block or in many. A descriptor of no values holds no
/// blocks. Any other is linked to its owning configuration or object. Before
/// the dataplane first prepares a generation holding that owner, it writes the
/// address of the values into the descriptor: the block's own for a single
/// block, which the control plane takes whenever the block fits, and for
/// several that of one contiguous range it maps them into. Either way
/// preparation reads one address and a length, so an element lookup is the
/// same.
///
/// The values are [`AddressFree`]: they hold no relative pointers, raw pointers
/// or owned blocks, as a range they open over lies at other addresses than the
/// blocks behind it. A `ShmBox<[T]>` keeps values in one block of their own
/// when they need that.
///
/// A record placed for a worker, as by [`PerWorker`](crate::dp::PerWorker),
/// holds its own descriptor, so each worker's values are its own. Its handle
/// is a [`WorkerSlice`], which opens to `&mut [T]`, and claims the blocks
/// behind the range, so two handles over one block refuse the generation even
/// when the dataplane maps them at distinct addresses. Its values are plain
/// `Copy` ones.
///
/// A descriptor in a configuration or object resolves to a `&[T]` that every
/// worker shares, with [`VSlice::resolve`]. Its values may hold atomics and
/// mutexes, which the workers change together.
///
/// Preparation refuses the generation with `EINVAL` for a descriptor whose
/// blocks do not hold its values, and for one of values without an address,
/// which its owner does not list.
#[repr(C)]
pub struct VSlice<T> {
    next: RelPtr<VSlice<u8>>,
    back: RelPtr<RelPtr<VSlice<u8>>>,
    extents: RelPtr<VMapExtent>,
    elem_len: u64,
    // The dataplane's address of the first value, null for no values and while
    // no context holds the owner. It carries the provenance of the
    // dataplane's mapping of all the values.
    abs_view: *mut T,
}

impl<T> VSlice<T> {
    /// The values of a configuration's descriptor for the context's prepared
    /// value, shared by every worker.
    ///
    /// The prepared value keeps the slice, which claims nothing: the values
    /// are frozen with the configuration, except for atomics and what a mutex
    /// guards. Refuses the generation with `EINVAL` for a descriptor whose
    /// blocks do not hold its values or whose values have no address.
    ///
    /// ```
    /// use yanet_sys::dp::{Batch, CommitCx, Cx, Module, Refusal, VSlice, Verdict};
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = VSlice<u64>;
    ///     type Prepared<'p> = &'p [u64];
    ///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         let (_, weights, _) = cx.split();
    ///         batch.dispatch(|packet| {
    ///             let hash = usize::from(packet.data()[0]);
    ///             match hash.checked_rem(weights.len()).map(|idx| weights[idx]) {
    ///                 Some(0) | None => Verdict::Drop,
    ///                 Some(..) => Verdict::Pass,
    ///             }
    ///         });
    ///     }
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<&'p [u64], Refusal> {
    ///         cx.config().resolve(cx)
    ///     }
    /// }
    /// ```
    ///
    /// Only a prepare context resolves one:
    ///
    /// ```compile_fail,E0277
    /// # use yanet_sys::dp::{Cx, Module, VSlice};
    /// fn late<'id, M: Module<Config = VSlice<u64>>>(cx: &Cx<'id, M>) {
    ///     let _ = cx.config().resolve(cx);
    /// }
    /// ```
    #[inline]
    pub fn resolve<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<&'p [T], Refusal>
    where
        T: AddressFree + Sync,
    {
        // The table of blocks lies outside the descriptor the reference
        // covers, so the reads go through the mapping's root.
        let record = cx.graph().root().ptr::<Self>((&raw const *self).addr());
        // SAFETY: a configuration's descriptor, aligned, frozen and built by
        // the control plane for the generation the context prepares (attach:
        // frozen, reclaim).
        let (first, len) = unsafe { Self::lend(record) }?;
        // SAFETY: as many aligned values as the length, written by the
        // control plane before publication and frozen with the configuration
        // for `'p`, except through a shared reference, which `Sync` values
        // allow from every worker. They work at the range's address as in
        // their blocks (`AddressFree`). No handle lends them, as a
        // configuration's descriptor is no worker's record. An empty run is a
        // dangling, aligned address.
        Ok(unsafe { core::slice::from_raw_parts(first.as_ptr(), len) })
    }

    /// The first value and the number of the values of the descriptor at the
    /// address.
    ///
    /// The values lie where the dataplane keeps them for as long as it holds
    /// the owner, with the provenance of its mapping, and fit the bytes the
    /// descriptor's blocks record.
    ///
    /// # Safety
    ///
    /// The address holds a descriptor, aligned, with the provenance of the
    /// context's mapping, which the control plane built for the generation
    /// being prepared and which does not change while the handle made from it
    /// lives.
    #[inline]
    unsafe fn lend(record: *const Self) -> Result<(NonNull<T>, usize), Refusal> {
        // SAFETY: the descriptor's words, aligned and frozen (caller
        // contract).
        let (len, first) = unsafe {
            (
                (&raw const (*record).elem_len).read(),
                (&raw const (*record).abs_view).read(),
            )
        };
        if len == 0 {
            return Ok((NonNull::dangling(), 0));
        }
        let bytes = len
            .checked_mul(size_of::<T>() as u64)
            .filter(|&bytes| isize::try_from(bytes).is_ok())
            .ok_or(Refusal::INVALID)?;
        let first = NonNull::new(first).ok_or(Refusal::INVALID)?;
        let mut spanned = 0;
        // SAFETY: the dataplane gave the descriptor an address, which it does
        // only after it checked the table of blocks (caller contract).
        unsafe { Self::blocks(record, &mut |_, size| spanned += size as u64) };
        if bytes > spanned || !first.is_aligned() {
            return Err(Refusal::INVALID);
        }
        Ok((first, len as usize))
    }

    /// Reports each block of the descriptor, by its linear address and size
    /// in bytes.
    ///
    /// # Safety
    ///
    /// The address holds a descriptor of values, aligned and with the
    /// provenance of the mapping, which the dataplane gave an address, with
    /// its table of blocks, frozen for as long as the call lasts.
    #[inline]
    unsafe fn blocks(descriptor: *const Self, report: &mut dyn FnMut(usize, usize)) {
        // SAFETY: the descriptor's words and its table, aligned and frozen,
        // which the dataplane checked to hold that many blocks before it gave
        // the values an address (caller contract).
        unsafe {
            let field = &raw const (*descriptor).extents;
            let table = field
                .cast::<VMapExtent>()
                .wrapping_byte_offset(field.cast::<isize>().read());
            let count = (&raw const (*table).extent_count).read();
            for idx in 0..count as usize {
                let extent = table.wrapping_add(idx);
                let block = &raw const (*extent).block;
                let offset = block.cast::<isize>().read();
                report(
                    block.addr().wrapping_add_signed(offset),
                    (&raw const (*extent).bytes).read() as usize,
                );
            }
        }
    }
}

// SAFETY: frozen relative pointers, an unsigned count and a raw pointer, which
// accept every bit pattern, with word alignment and no drop. The blocks belong
// to the descriptor, and its values cannot own further storage.
unsafe impl<T> ShmLayout for VSlice<T> where T: AddressFree {}

// SAFETY: the descriptor is frozen. A worker's record opens to that worker
// alone, and a call cannot leave the worker's thread. A configuration's values
// are shared only with `Sync` values. The values can move from the
// initializing thread to the worker.
unsafe impl<T> Sync for VSlice<T> where T: AddressFree + Send {}

// SAFETY: the descriptor is addresses and a length and touches nothing by
// itself. Its values move to the worker that opens them, so it moves only when
// they can.
unsafe impl<T> Send for VSlice<T> where T: AddressFree + Send {}

// SAFETY: preparation reads the frozen words of the descriptor and of its
// table of blocks through raw pointers and touches nothing else. The handle
// claims every block it lends.
unsafe impl<T> Record for VSlice<T>
where
    T: Copy + AddressFree,
{
    type Prepared<'p> = WorkerSlice<'p, T>;

    #[inline(always)]
    unsafe fn prepare<'p>(record: *const Self, _: &impl PrepareCx<'p>) -> Result<WorkerSlice<'p, T>, Refusal> {
        // SAFETY: the caller's contract, for the record's descriptor.
        let (region, len) = unsafe { Self::lend(record) }?;
        Ok(WorkerSlice {
            region,
            len,
            descriptor: record,
            _brand: PhantomData,
        })
    }
}

impl<T> Storage for &mut [T] {
    type Record = VSlice<T>;
}

// The control plane and the dataplane write the words in this order, as C lays
// them out. Preparation reads each relative pointer as the signed word it is.
const _: () = {
    use core::mem::offset_of;

    assert!(size_of::<VMapExtent>() == 16);
    assert!(align_of::<VMapExtent>() == 8);
    assert!(offset_of!(VMapExtent, block) == offset_of!(bindings::shm_vmap_extent, block));
    assert!(offset_of!(VMapExtent, bytes) == offset_of!(bindings::shm_vmap_extent, bytes));
    assert!(offset_of!(VMapExtent, extent_count) == offset_of!(bindings::shm_vmap_extent, extent_count));
    assert!(size_of::<VMapExtent>() == size_of::<bindings::shm_vmap_extent>());
    assert!(size_of::<VSlice<u64>>() == 40);
    assert!(align_of::<VSlice<u64>>() == 8);
    assert!(offset_of!(VSlice<u64>, next) == offset_of!(bindings::shm_vmap_desc, next));
    assert!(offset_of!(VSlice<u64>, back) == offset_of!(bindings::shm_vmap_desc, back));
    assert!(offset_of!(VSlice<u64>, extents) == offset_of!(bindings::shm_vmap_desc, extents));
    assert!(offset_of!(VSlice<u64>, elem_len) == offset_of!(bindings::shm_vmap_desc, elem_len));
    assert!(offset_of!(VSlice<u64>, abs_view) == offset_of!(bindings::shm_vmap_desc, abs_view));
    assert!(size_of::<VSlice<u64>>() == size_of::<bindings::shm_vmap_desc>());
    assert!(size_of::<RelPtr<u8>>() == size_of::<isize>());
};

/// The values of one worker, made by that worker's prepare step and kept in
/// its prepared value: a [`VSlice`] record placed for the worker, or the
/// worker's region of a `PerWorker<[T]>`. The handler's call opens it to the
/// values themselves, `&mut [T]`, with [`Cx::split`](crate::dp::Cx::split),
/// and changes them in place. There is no copy of the values in or out.
///
/// A prepare step makes and stores the handle but cannot open it, as for a
/// [`WorkerSlot`](crate::dp::WorkerSlot):
///
/// ```compile_fail,E0133
/// # use yanet_sys::dp::{CommitCx, Module, Open, PerWorker};
/// fn early<'p, M: Module<Config = PerWorker<[u64]>>>(cx: &CommitCx<'p, M>) {
///     cx.config().handle(cx).open()[0] = 1;
/// }
/// ```
///
/// Neither `Copy` nor `Clone`, as the one way to its values:
///
/// ```compile_fail,E0382
/// # use yanet_sys::dp::WorkerSlice;
/// fn twice(table: WorkerSlice<'_, u64>) -> [WorkerSlice<'_, u64>; 2] {
///     [table, table]
/// }
/// ```
///
/// Moved once, it is accepted:
///
/// ```
/// # use yanet_sys::dp::WorkerSlice;
/// fn once(table: WorkerSlice<'_, u64>) -> [WorkerSlice<'_, u64>; 1] {
///     [table]
/// }
/// ```
///
/// It claims the blocks behind its values: each block of a descriptor, or the
/// worker's region itself. A prepared value two of whose handles lend one
/// block refuses the generation with `EINVAL`, which the publisher reports
/// with the module or object and the worker.
///
/// The handle is `Send` for `Send` values, as the prepared value travels from
/// the assigner thread to its worker, and not `Sync`:
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::WorkerSlice;
/// fn shared<T: Sync>() {}
/// shared::<WorkerSlice<'static, u64>>();
/// ```
///
/// The handle of a value tied to its thread is not `Send`, so that value never
/// moves to the worker:
///
/// ```compile_fail,E0277
/// # use core::marker::PhantomData;
/// # use yanet_shm::shm::ShmLayout;
/// # use yanet_sys::dp::WorkerSlice;
/// #[derive(Clone, Copy)]
/// #[repr(C)]
/// struct Local(u64, PhantomData<*const ()>);
/// // SAFETY: a plain word with no padding and no drop.
/// unsafe impl ShmLayout for Local {}
/// fn moves<T: Send>() {}
/// moves::<WorkerSlice<'static, Local>>();
/// ```
///
/// It has no shared-memory layout, so it is never a configuration field,
/// which would outlive the block it points into:
///
/// ```compile_fail,E0277
/// # use yanet_shm::shm::ShmLayout;
/// # use yanet_sys::dp::WorkerSlice;
/// fn layout<T: ShmLayout>() {}
/// layout::<WorkerSlice<'static, u64>>();
/// ```
///
/// The fields it comes from have one:
///
/// ```
/// # use yanet_shm::shm::ShmLayout;
/// # use yanet_sys::dp::{PerWorker, VSlice};
/// fn layout<T: ShmLayout>() {}
/// layout::<PerWorker<[u64]>>();
/// layout::<PerWorker<VSlice<u64>>>();
/// ```
pub struct WorkerSlice<'p, T> {
    region: NonNull<T>,
    len: usize,
    // The descriptor of the values, whose blocks the handle claims, and null
    // for a region.
    descriptor: *const VSlice<T>,
    // Invariant brand of the context that made the handle.
    _brand: PhantomData<fn(&'p ()) -> &'p ()>,
}

impl<T> WorkerSlice<'_, T> {
    /// The handle on a worker's region of the values at the address, which
    /// claims the region itself.
    ///
    /// # Safety
    ///
    /// A prepare step of the brand's context makes it for the context's
    /// worker: as many values as the length from the address, aligned,
    /// written whole by the build, in a block the generation holds for the
    /// brand and that no other worker reaches. A region of no values is at a
    /// dangling, aligned address.
    #[doc(hidden)]
    #[inline(always)]
    pub unsafe fn region(region: NonNull<T>, len: usize) -> Self {
        Self {
            region,
            len,
            descriptor: core::ptr::null(),
            _brand: PhantomData,
        }
    }
}

impl<T> WorkerSlice<'_, T>
where
    T: Copy + ShmLayout,
{
    /// Number of values.
    #[inline(always)]
    pub fn len(&self) -> usize {
        self.len
    }

    /// Whether the run holds no values.
    #[inline(always)]
    pub fn is_empty(&self) -> bool {
        self.len == 0
    }
}

// SAFETY: the handle is addresses and a length and touches nothing by itself.
// Only the call opens it, on the handle's worker. The values it reaches are
// `Send`, as they move to that worker's thread.
unsafe impl<T: Copy + ShmLayout + Send> Send for WorkerSlice<'_, T> {}

// SAFETY: it claims every block behind its values, the only memory it lends:
// each block of its descriptor, whose range it opens, or its region.
unsafe impl<T: Copy + ShmLayout> Open for WorkerSlice<'_, T> {
    type Opened<'a>
        = &'a mut [T]
    where
        Self: 'a;

    #[inline(always)]
    unsafe fn open(&mut self) -> &mut [T] {
        // SAFETY: a prepare step made the handle for its context's worker, so
        // the values are the call's worker's: as many as the handle's length,
        // aligned for `T`, written whole by the build, in blocks the
        // configuration or object holds at least as long as the call's
        // generation (attach: reclaim), and touched by no other thread
        // (attach: frozen). An empty run is a dangling, aligned address of no
        // values. The borrow is unique while it lives, as for a slot: the
        // handle claims the blocks, which the caller's contract gives the
        // borrow alone. The borrow ends within the call.
        unsafe { core::slice::from_raw_parts_mut(self.region.as_ptr(), self.len) }
    }

    #[inline(always)]
    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        if self.len == 0 {
            return;
        }
        if self.descriptor.is_null() {
            claim(self.region.addr().get(), self.len.saturating_mul(size_of::<T>()));
            return;
        }
        // SAFETY: the handle's prepare step found values with an address
        // behind the descriptor, which is frozen with its table in the
        // generation, which the brand outlives.
        unsafe { VSlice::blocks(self.descriptor, claim) }
    }
}
