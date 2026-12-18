//! Configuration field types backed by C registries of the module or the
//! object, and the per-worker state of a configuration.

use core::{cell::Cell, marker::PhantomData, ptr::NonNull};

use yanet_shm::{rel::RelPtr, root::ShmRoot, shm::ShmLayout};

use crate::dp::{
    PerWorker,
    cx::PrepareCx,
    object::Object,
    open::Open,
    record::{Record, Storage},
};

/// Per-worker counter of the module, registered by the control plane as a C
/// counter of as many values as its layout `T` holds.
///
/// Holds the counter's index in the module's C counter registry; the
/// dataplane adds to the current worker's values without atomic
/// read-modify-write, as C modules do. `T` is a single `u64` by default, one
/// of the layouts [`CounterLayout`] names otherwise, such as [`Traffic`] for
/// the packets and bytes every module counts its traffic with.
///
/// An add takes a value of the layout, so a counter of traffic is not added a
/// bare number:
///
/// ```compile_fail,E0308
/// # use yanet_sys::dp::{Counter, Cx, Module, Traffic};
/// fn count<'id, M: Module<Config = Counter<Traffic>>>(cx: &Cx<'id, M>) {
///     cx.config().add(cx, 1);
/// }
/// ```
///
/// It takes the packets and bytes:
///
/// ```
/// # use yanet_sys::dp::{Counter, Cx, Module, Traffic};
/// fn count<'id, M: Module<Config = Counter<Traffic>>>(cx: &Cx<'id, M>, len: u64) {
///     cx.config().add(cx, Traffic::packet(len));
/// }
/// ```
#[repr(C)]
pub struct Counter<T = u64> {
    id: u64,
    // What one worker's values are; the configuration stores the index only.
    _layout: PhantomData<fn() -> T>,
}

impl<T> Counter<T> {
    /// Index in the module's counter registry.
    #[inline(always)]
    pub fn id(&self) -> u64 {
        self.id
    }
}

/// Per-worker counter of the module in one of its tagged registries, apart
/// from the module's own counters: one the configuration's data defines, such
/// as a counter per rule.
///
/// Holds the registry's index among the module's tagged registries and the
/// counter's index in that registry. Readers find the counters of a registry
/// as the module's runtime counters under its tag, and C carries their values
/// by tag and name over to a configuration that replaces this one. The values
/// and their adds are those of a [`Counter`] of the same layout.
#[repr(C)]
pub struct TaggedCounter<T = u64> {
    registry: u64,
    id: u64,
    // What one worker's values are; the configuration stores the indices only.
    _layout: PhantomData<fn() -> T>,
}

impl<T> TaggedCounter<T> {
    /// Index of the counter's registry among the module's tagged registries.
    #[inline(always)]
    pub fn registry(&self) -> u64 {
        self.registry
    }

    /// Index in the counter's registry.
    #[inline(always)]
    pub fn id(&self) -> u64 {
        self.id
    }
}

// The control plane writes the two indices as the two words of the value, in
// the order of the fields.
const _: () = assert!(size_of::<TaggedCounter>() == 2 * size_of::<u64>());

/// Per-worker counters of the module in one of its tagged registries, picked
/// by id: those the configuration's data names by index, such as a counter
/// per rule that a record of a flow keeps.
///
/// Holds the registry's index among the module's tagged registries and the
/// number of counters the configuration registered in it, whose ids run from
/// zero, each of layout `T`. Readers find them as the counters of a
/// [`TaggedCounter`], and C carries their values over alike. The dataplane
/// resolves the registry once per generation, as a C module hoists the handle
/// array of a registry into its prepared state, and adds by id through the
/// handle, a single hop per packet.
///
/// A C registry may hold more counters than the configuration registered: C
/// follows them with those it carries over by name from the configuration this
/// one replaces, of the sizes they had there. Their ids are past the
/// configuration's and out of the handle's reach.
#[repr(C)]
pub struct TaggedCounters<T = u64> {
    registry: u64,
    len: u64,
    // What one worker's values of each counter are; the configuration stores
    // the registry and the number of counters only.
    _layout: PhantomData<fn() -> T>,
}

impl<T> TaggedCounters<T> {
    /// Index of the registry among the module's tagged registries, zero when
    /// the configuration registered no counter in it: the first counter makes
    /// the registry.
    #[inline(always)]
    pub fn registry(&self) -> u64 {
        self.registry
    }

    /// Number of counters the configuration registered, the bound of the ids
    /// it counts under.
    #[inline(always)]
    pub fn len(&self) -> u64 {
        self.len
    }

    /// Whether the configuration registered no counter.
    #[inline(always)]
    pub fn is_empty(&self) -> bool {
        self.len == 0
    }
}

// The control plane writes the registry index and the number of counters as
// the two words of the value, in the order of the fields.
const _: () = assert!(size_of::<TaggedCounters>() == 2 * size_of::<u64>());

/// Per-worker counter of an object, registered by the control plane in the
/// object's own C counter registry as a counter of as many values as its
/// layout `T` holds.
///
/// Holds the counter's index in the object's registry. Readers find the
/// counters of an object by its type and name, apart from those of the modules
/// linking it, and C carries their values by name over to an object of the
/// same type and name that replaces this one. Only the object's prepare step
/// resolves the counter, into a [`CounterRef`] its prepared value keeps: the
/// handler of a module linking the object opens that handle to add, and to
/// take from a [`Gauge`], but adds to no object's counter by id:
///
/// ```compile_fail,E0599
/// # use yanet_sys::dp::{Cx, Module, ObjectCounter};
/// fn count<'id, M: Module<Config = ObjectCounter>>(cx: &Cx<'id, M>) {
///     cx.config().add(cx, 1);
/// }
/// ```
///
/// [`CounterRef`]: crate::dp::CounterRef
#[repr(C)]
pub struct ObjectCounter<T = u64> {
    id: u64,
    // What one worker's values are; the object stores the index only.
    _layout: PhantomData<fn() -> T>,
}

impl<T> ObjectCounter<T> {
    /// Index in the object's counter registry.
    #[inline(always)]
    pub fn id(&self) -> u64 {
        self.id
    }
}

/// What one worker's values of a counter are: how many, what an add takes and
/// a read gives, and whether the counter counts what happened or holds a
/// level.
///
/// The layout is the module's contract with the counter's readers, as one C
/// mechanism serves counts and levels alike: each worker's values are `u64`s,
/// which readers sum.
///
/// - `u64`: a count, which only adds.
/// - [`Traffic`]: the packets and bytes of a traffic count, which only adds.
/// - [`Gauge`]: a level, which also takes.
/// - `[T; N]`: N values of the layout `T` under one name, each picked by its
///   index; C registers a counter of up to 64 values.
///
/// Worker storage is represented by typed cells with wrapping arithmetic.
/// Traffic puts packets before bytes, and recursive arrays use row-major
/// order, including empty arrays with word alignment and no storage access.
///
/// Sealed: a module adds no layout of its own:
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::CounterLayout;
/// struct Mine;
/// impl CounterLayout for Mine {
///     const VALUES: usize = 1;
///     type Value = u64;
///     type Storage = core::cell::Cell<u64>;
///     fn add(_: &Self::Storage, _: u64) {}
///     fn read(_: &Self::Storage) -> u64 {
///         0
///     }
/// }
/// ```
pub trait CounterLayout: 'static + sealed::Sealed {
    /// Number of values, the size C registers the counter with.
    const VALUES: usize;

    /// What an add takes and a read gives.
    type Value: Copy;

    /// This worker's values, with the same size and alignment as its words.
    #[doc(hidden)]
    type Storage: 'static;

    /// Adds each value to the corresponding worker-local cell, wrapping.
    #[doc(hidden)]
    fn add(cells: &Self::Storage, value: Self::Value);

    /// Reads the worker-local cells in layout order.
    #[doc(hidden)]
    fn read(cells: &Self::Storage) -> Self::Value;
}

/// The packets and bytes of the traffic a counter counts, as the counters
/// C keeps of every module, device and pipeline: the packets first.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
#[repr(C)]
pub struct Traffic {
    /// Packets, one per packet added.
    pub packets: u64,
    /// Bytes of those packets.
    pub bytes: u64,
}

impl Traffic {
    /// One packet of the given length in bytes.
    #[inline(always)]
    pub fn packet(bytes: u64) -> Self {
        Self { packets: 1, bytes }
    }
}

impl CounterLayout for u64 {
    const VALUES: usize = 1;
    type Value = u64;
    type Storage = Cell<u64>;

    #[inline(always)]
    fn add(cells: &Self::Storage, value: u64) {
        cells.set(cells.get().wrapping_add(value));
    }

    #[inline(always)]
    fn read(cells: &Self::Storage) -> u64 {
        cells.get()
    }
}

impl CounterLayout for Traffic {
    const VALUES: usize = 2;
    type Value = Traffic;
    type Storage = [Cell<u64>; 2];

    #[inline(always)]
    fn add([packets, bytes]: &Self::Storage, value: Traffic) {
        u64::add(packets, value.packets);
        u64::add(bytes, value.bytes);
    }

    #[inline(always)]
    fn read([packets, bytes]: &Self::Storage) -> Traffic {
        Traffic {
            packets: packets.get(),
            bytes: bytes.get(),
        }
    }
}

/// A level the worker raises and lowers, such as the records it keeps in a
/// table, rather than a count of what happened: one `u64`, which a bound
/// handle also takes from.
///
/// Readers sum the workers' values, as for every counter, and the sum is the
/// level. A worker may take what another gave: its own value then wraps below
/// zero, as C's unsigned `-=` does, and the sum stays exact. One worker's value
/// is a level of its own only when the module takes on each worker what that
/// worker gave.
///
/// A module raises the level of its worker and lowers it:
///
/// ```
/// use yanet_sys::dp::{
///     Batch, CommitCx, Counter, CounterRef, Cx, Gauge, Module, Refusal, Verdict,
/// };
/// struct Mine;
/// impl Module for Mine {
///     const NAME: &'static str = "mine";
///     type Config = Counter<Gauge>;
///     type Prepared<'p> = CounterRef<'p, Gauge>;
///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
///         let (_, held, _) = cx.split();
///         batch.dispatch(|packet| {
///             if !packet.data().is_empty() {
///                 held.add(1);
///             } else if held.get() != 0 {
///                 held.sub(1);
///             }
///             Verdict::Pass
///         });
///     }
///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<CounterRef<'p, Gauge>, Refusal> {
///         Ok(cx.config().resolve(cx))
///     }
/// }
/// ```
pub enum Gauge {}

impl CounterLayout for Gauge {
    const VALUES: usize = 1;
    type Value = u64;
    type Storage = Cell<u64>;

    #[inline(always)]
    fn add(cells: &Self::Storage, value: u64) {
        u64::add(cells, value);
    }

    #[inline(always)]
    fn read(cells: &Self::Storage) -> u64 {
        cells.get()
    }
}

impl<T, const N: usize> CounterLayout for [T; N]
where
    T: CounterLayout,
{
    const VALUES: usize = N * T::VALUES;
    type Value = [T::Value; N];
    type Storage = [T::Storage; N];

    #[inline(always)]
    fn add(cells: &Self::Storage, value: [T::Value; N]) {
        for (cells, value) in cells.iter().zip(value) {
            T::add(cells, value);
        }
    }

    #[inline(always)]
    fn read(cells: &Self::Storage) -> [T::Value; N] {
        core::array::from_fn(|idx| T::read(&cells[idx]))
    }
}

// The traffic layout is the C values it adds to: `u64`s with nothing between.
const _: () = {
    assert!(size_of::<Traffic>() == <Traffic as CounterLayout>::VALUES * size_of::<u64>());
    assert!(align_of::<Traffic>() == align_of::<u64>());
};

mod sealed {
    pub trait Sealed {}

    impl Sealed for u64 {}

    impl Sealed for super::Traffic {}

    impl Sealed for super::Gauge {}

    impl<T, const N: usize> Sealed for [T; N] where T: super::CounterLayout {}
}

/// A device linked to the module configuration, by its index in the
/// module's device list.
///
/// The dataplane resolves it to the device's routing target of the running
/// generation, which is absent when the device is not part of it.
#[repr(C)]
pub struct Device {
    index: u64,
}

impl Device {
    /// Index in the module's device list.
    #[inline(always)]
    pub fn index(&self) -> u64 {
        self.index
    }
}

/// An object of type `O` linked to the module configuration by name, by its
/// index in the module's object links.
///
/// The dataplane resolves it to the object of that type and name the running
/// generation holds, which is always there: C installs no configuration whose
/// link it cannot resolve.
#[repr(C)]
pub struct ObjectLink<O> {
    index: u64,
    // What the link resolves to; the configuration stores the index only.
    _object: PhantomData<fn() -> O>,
}

impl<O> ObjectLink<O> {
    /// Index in the module's object links.
    #[inline(always)]
    pub fn index(&self) -> u64 {
        self.index
    }
}

// SAFETY: a registry index accepts every bit pattern, and the layout is a
// zero-sized marker; the control plane writes the id the module's counter
// registry assigned.
unsafe impl<T: CounterLayout> ShmLayout for Counter<T> {}

// SAFETY: a registry index and a counter index accept every bit pattern, and
// the layout is a zero-sized marker; the control plane writes the indices the
// module's tagged registry assigned.
unsafe impl<T> ShmLayout for TaggedCounter<T> where T: CounterLayout {}

// SAFETY: a registry index and a number of counters accept every bit pattern,
// and the layout is a zero-sized marker; the control plane writes the index the
// module's tagged registry assigned and the number of counters it registered.
unsafe impl<T> ShmLayout for TaggedCounters<T> where T: CounterLayout {}

// SAFETY: a registry index accepts every bit pattern, and the layout is a
// zero-sized marker; the control plane writes the id the object's counter
// registry assigned.
unsafe impl<T> ShmLayout for ObjectCounter<T> where T: CounterLayout {}

// SAFETY: a device index accepts every bit pattern; the control plane writes
// the index the module's device list assigned.
unsafe impl ShmLayout for Device {}

// SAFETY: a link index accepts every bit pattern, and the object type is a
// zero-sized marker; the control plane writes the index the module's object
// links assigned.
unsafe impl<O: Object> ShmLayout for ObjectLink<O> {}

/// Bytes of the widest cache line a slot or region keeps to itself.
///
/// The C block allocator aligns a block of a line or more to the line, so a
/// block of whole lines holds them from its start.
const SLOT_LINE: usize = 128;

/// The start of a slot or region block of `T` at the given address, which
/// starts on a line since the block holds whole lines.
///
/// A zero-sized `T` takes no block, so its address need not be on a line.
#[inline(always)]
const fn line_start<T>(block: usize) -> usize {
    debug_assert!(
        size_of::<T>() == 0 || block.is_multiple_of(SLOT_LINE),
        "per-worker block off a 128-byte line"
    );
    block
}

/// A single value or record per worker. All slots share one block, with each
/// slot on its own cache lines. The control plane seeds every slot with the
/// same value, or builds each worker's record with descriptors of its own.
///
/// Use a linked object for state that survives configuration changes. A
/// replacement configuration starts its own slots from the seed again.
impl<R> PerWorker<R>
where
    R: Record,
{
    /// Bytes from one worker's slot to the next: the value rounded up to
    /// whole 128-byte lines.
    pub const STRIDE: usize = size_of::<R>().next_multiple_of(SLOT_LINE);

    /// Bytes of the slot block of the given number of workers, `None` when
    /// the size overflows.
    #[doc(hidden)]
    pub const fn block_size(workers: usize) -> Option<usize> {
        workers.checked_mul(Self::STRIDE)
    }

    /// Address of the first slot of the slot block at the given address:
    /// the block's start.
    #[doc(hidden)]
    #[inline(always)]
    pub const fn first_slot(block: usize) -> usize {
        line_start::<R>(block)
    }

    /// Number of slots, one per worker.
    #[doc(hidden)]
    #[inline(always)]
    pub fn worker_count(&self) -> u64 {
        self.layout.workers
    }

    /// Stored offset of the slot block, zero when there is none.
    #[doc(hidden)]
    #[inline(always)]
    pub fn offset(&self) -> isize {
        self.layout.slots.offset()
    }

    /// The handles on the slot of the prepare context's worker, for its
    /// prepared value: the only way to a slot, which the handler's call opens.
    /// A plain value's handle is a [`WorkerSlot`], and a component's record
    /// prepares to the component's prepared value, made at the slot's address
    /// without reading the values it lends.
    ///
    /// ```
    /// use yanet_sys::dp::{Batch, CommitCx, Cx, Module, PerWorker, Refusal, Verdict, WorkerSlot};
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = PerWorker<u64>;
    ///     type Prepared<'p> = WorkerSlot<'p, u64>;
    ///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         let (_, seen, _) = cx.split();
    ///         *seen += 1;
    ///         batch.dispatch(|_| Verdict::Pass);
    ///     }
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<WorkerSlot<'p, u64>, Refusal> {
    ///         Ok(cx.config().handle(cx))
    ///     }
    /// }
    /// ```
    ///
    /// A worker's chunks are a record of their own:
    ///
    /// ```
    /// use yanet_sys::dp::{
    ///     Batch, Chunks, CommitCx, Cx, Module, PerWorker, Refusal, Verdict, WorkerChunks,
    /// };
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = PerWorker<Chunks<u64>>;
    ///     type Prepared<'p> = WorkerChunks<'p, u64>;
    ///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         let (_, mut buckets, _) = cx.split();
    ///         batch.dispatch(|packet| {
    ///             let hash = usize::from(packet.data()[0]);
    ///             if let Some(bucket) = hash
    ///                 .checked_rem(buckets.len())
    ///                 .and_then(|idx| buckets.get_mut(idx))
    ///             {
    ///                 *bucket += 1;
    ///             }
    ///             Verdict::Pass
    ///         });
    ///     }
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<WorkerChunks<'p, u64>, Refusal> {
    ///         Ok(cx.config().handle(cx))
    ///     }
    /// }
    /// ```
    ///
    /// Only a prepare context makes one:
    ///
    /// ```compile_fail,E0277
    /// # use yanet_sys::dp::{Cx, Module, PerWorker};
    /// fn late<'id, M: Module<Config = PerWorker<u64>>>(cx: &Cx<'id, M>) {
    ///     let _ = cx.config().handle(cx);
    /// }
    /// ```
    #[inline(always)]
    pub fn handle<'p>(&'p self, cx: &impl PrepareCx<'p>) -> R::Prepared<'p> {
        let slot = self.slot_at(cx.graph().root(), cx.prepare_worker());
        // SAFETY: attach: per-worker, frozen, reclaim. The slot is the
        // context's worker's, aligned, with the mapping's provenance, in the
        // slot block, which the configuration or object holds at least as long
        // as the context's generation. No other worker reaches it. The build
        // wrote it whole, its descriptors naming blocks of this record alone,
        // and froze its descriptors and copied values with the configuration.
        unsafe { R::prepare(slot.as_ptr(), cx) }
    }

    /// The slot of the worker of the given index, one of the dataplane's
    /// workers.
    #[inline(always)]
    fn slot_at(&self, root: ShmRoot, worker: u64) -> NonNull<R> {
        debug_assert!(
            worker < self.layout.workers,
            "a per-worker field without a slot for the worker"
        );
        let field = core::ptr::from_ref(self).addr();
        let first = Self::first_slot(field.wrapping_add_signed(self.layout.slots.offset()));
        let slot = root.ptr::<R>(first.wrapping_add((worker as usize).wrapping_mul(Self::STRIDE)));
        debug_assert!(slot.is_aligned(), "misaligned per-worker slot");
        // SAFETY: attach: per-worker. The field holds a slot for every worker
        // of the dataplane, the prepare step's included, which lies in the
        // slot block, not at address zero.
        unsafe { NonNull::new_unchecked(slot) }
    }
}

impl<T> Storage for &mut T {
    type Record = T;
}

// SAFETY: preparation makes the handle from the address alone and reads
// nothing. The handle claims the value, the only memory it lends.
unsafe impl<T> Record for T
where
    T: Copy + ShmLayout,
{
    type Prepared<'p> = WorkerSlot<'p, T>;

    #[inline(always)]
    unsafe fn prepare<'p>(record: *const T, _: &impl PrepareCx<'p>) -> WorkerSlot<'p, T> {
        WorkerSlot {
            // SAFETY: a record in the mapping, not at address zero (caller
            // contract).
            slot: unsafe { NonNull::new_unchecked(record.cast_mut()) },
            _brand: PhantomData,
        }
    }
}

/// The slot of one worker of a [`PerWorker`], made by that worker's prepare
/// step and kept in its prepared value; the handler's call opens it to the
/// slot itself, `&mut T`, with [`Cx::split`](crate::dp::Cx::split).
///
/// A prepare step makes and stores the handle but cannot open it, since it
/// runs while the worker may still run the previous generation, which shares
/// the slot; only the call opens it:
///
/// ```compile_fail,E0133
/// # use yanet_sys::dp::{CommitCx, Module, Open, PerWorker};
/// fn early<'p, M: Module<Config = PerWorker<u64>>>(cx: &CommitCx<'p, M>) {
///     *cx.config().handle(cx).open() += 1;
/// }
/// ```
///
/// The handler opens the handle of its prepared value:
///
/// ```
/// use yanet_sys::dp::{Batch, CommitCx, Cx, Module, PerWorker, Refusal, Verdict, WorkerSlot};
/// struct Mine;
/// impl Module for Mine {
///     const NAME: &'static str = "mine";
///     type Config = PerWorker<u64>;
///     type Prepared<'p> = WorkerSlot<'p, u64>;
///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
///         let (_, seen, _) = cx.split();
///         batch.dispatch(|_| {
///             *seen += 1;
///             Verdict::Pass
///         });
///     }
///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<WorkerSlot<'p, u64>, Refusal> {
///         Ok(cx.config().handle(cx))
///     }
/// }
/// ```
///
/// A handle is the one way to its slot, so it is neither `Copy` nor `Clone`:
///
/// ```compile_fail,E0382
/// # use yanet_sys::dp::WorkerSlot;
/// fn twice(seen: WorkerSlot<'_, u64>) -> [WorkerSlot<'_, u64>; 2] {
///     [seen, seen]
/// }
/// ```
///
/// Moved once, it is accepted:
///
/// ```
/// # use yanet_sys::dp::WorkerSlot;
/// fn once(seen: WorkerSlot<'_, u64>) -> [WorkerSlot<'_, u64>; 1] {
///     [seen]
/// }
/// ```
///
/// Two handles of one slot, which a prepare step makes by resolving one field
/// twice or one object's field through two links, refuse the generation with
/// `EINVAL`, which the publisher reports with the module or object and the
/// worker.
///
/// The handle is `Send` for a `Send` value, as the prepared value travels from
/// the assigner thread to its worker. It has no `Debug`: it holds only an
/// address, and its value is read only in the call.
///
/// The handle of a value tied to its thread is not `Send`, so that value never
/// moves to the worker:
///
/// ```compile_fail,E0277
/// # use core::marker::PhantomData;
/// # use yanet_shm::shm::ShmLayout;
/// # use yanet_sys::dp::WorkerSlot;
/// #[derive(Clone, Copy)]
/// #[repr(C)]
/// struct Local(u64, PhantomData<*const ()>);
/// // SAFETY: a plain word with no padding and no drop.
/// unsafe impl ShmLayout for Local {}
/// fn moves<T: Send>() {}
/// moves::<WorkerSlot<'static, Local>>();
/// ```
///
/// It has no shared-memory layout, so it is never a slot or a configuration
/// field, which would outlive the block it points into:
///
/// ```compile_fail,E0277
/// # use yanet_shm::shm::ShmLayout;
/// # use yanet_sys::dp::WorkerSlot;
/// fn layout<T: ShmLayout>() {}
/// layout::<WorkerSlot<'static, u64>>();
/// ```
///
/// The field it comes from has one:
///
/// ```
/// # use yanet_shm::shm::ShmLayout;
/// # use yanet_sys::dp::PerWorker;
/// fn layout<T: ShmLayout>() {}
/// layout::<PerWorker<u64>>();
/// ```
pub struct WorkerSlot<'p, T> {
    slot: NonNull<T>,
    // Invariant brand of the context that made the handle.
    _brand: PhantomData<fn(&'p ()) -> &'p ()>,
}

// SAFETY: the handle is an address and touches nothing by itself; only the
// call opens it, on the handle's worker; the value it reaches is `Send`, as it
// moves to that worker's thread.
unsafe impl<T: Copy + ShmLayout + Send> Send for WorkerSlot<'_, T> {}

// SAFETY: it claims its slot, the only memory it lends.
unsafe impl<T: Copy + ShmLayout> Open for WorkerSlot<'_, T> {
    type Opened<'a>
        = &'a mut T
    where
        Self: 'a;

    #[inline(always)]
    unsafe fn open(&mut self) -> &mut T {
        // SAFETY: a prepare step made the handle for its context's worker, so
        // the slot is the call's worker's: aligned, written whole by the
        // build, in a block the configuration or object holds at least as long
        // as the call's generation (attach: reclaim) and touched by no other
        // thread (attach: frozen). The borrow is unique while it lives: the
        // handle claims the slot, which the caller's contract gives the borrow
        // alone. The borrow ends within the call, before the slot's generation
        // can be freed.
        unsafe { &mut *self.slot.as_ptr() }
    }

    #[inline(always)]
    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        claim(self.slot.addr().get(), size_of::<T>());
    }
}

/// A runtime-length slice per worker. Each slice occupies one contiguous
/// block, reached through the worker's entry in a frozen offset table.
///
/// The block starts and ends on cache-line boundaries. Its tail padding
/// is not part of the slice.
impl<T> PerWorker<[T]>
where
    T: Copy + ShmLayout,
{
    /// Bytes of the block of one region of the given number of values, zero
    /// when the values take no bytes, `None` when the size overflows.
    ///
    /// The values are rounded up to whole 128-byte lines, so a power-of-two
    /// array takes a block of its own size.
    #[doc(hidden)]
    pub const fn region_block(len: usize) -> Option<usize> {
        match len.checked_mul(size_of::<T>()) {
            Some(bytes) => bytes.checked_next_multiple_of(SLOT_LINE),
            None => None,
        }
    }

    /// Address of the first value of the region block at the given address:
    /// the block's start.
    #[doc(hidden)]
    #[inline(always)]
    pub const fn first_element(block: usize) -> usize {
        line_start::<T>(block)
    }

    /// Number of regions, one per worker.
    #[doc(hidden)]
    #[inline(always)]
    pub fn worker_count(&self) -> u64 {
        self.layout.workers
    }

    /// Stored offset of the region table, zero when there is none.
    #[doc(hidden)]
    #[inline(always)]
    pub fn offset(&self) -> isize {
        self.layout.regions.offset()
    }

    /// Number of values in each worker's region; zero when the field holds no
    /// table, as for an owner without workers.
    #[inline(always)]
    pub fn len(&self) -> usize {
        self.layout.len as usize
    }

    /// Whether each worker's region is empty.
    #[inline(always)]
    pub fn is_empty(&self) -> bool {
        self.layout.len == 0
    }

    /// A handle on the region of the prepare context's worker, for its
    /// prepared value: the only way to a region, which the handler's call
    /// opens.
    ///
    /// ```
    /// use yanet_sys::dp::{Batch, CommitCx, Cx, Module, PerWorker, Refusal, Verdict, WorkerSlice};
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = PerWorker<[u64]>;
    ///     type Prepared<'p> = WorkerSlice<'p, u64>;
    ///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         let (_, buckets, _) = cx.split();
    ///         batch.dispatch(|packet| {
    ///             let hash = usize::from(packet.data()[0]);
    ///             if let Some(bucket) = hash.checked_rem(buckets.len()).map(|idx| &mut buckets[idx]) {
    ///                 *bucket += 1;
    ///             }
    ///             Verdict::Pass
    ///         });
    ///     }
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<WorkerSlice<'p, u64>, Refusal> {
    ///         Ok(cx.config().handle(cx))
    ///     }
    /// }
    /// ```
    ///
    /// Only a prepare context makes one:
    ///
    /// ```compile_fail,E0277
    /// # use yanet_sys::dp::{Cx, Module, PerWorker};
    /// fn late<'id, M: Module<Config = PerWorker<[u64]>>>(cx: &Cx<'id, M>) {
    ///     let _ = cx.config().handle(cx);
    /// }
    /// ```
    #[inline(always)]
    pub fn handle<'p>(&'p self, cx: &impl PrepareCx<'p>) -> WorkerSlice<'p, T> {
        WorkerSlice {
            region: self.region_at(cx.graph().root(), cx.prepare_worker()),
            len: self.len(),
            _brand: PhantomData,
        }
    }

    /// The first value of the region of the worker of the given index, one
    /// of the dataplane's workers, dangling when the field holds no table.
    #[inline(always)]
    fn region_at(&self, root: ShmRoot, worker: u64) -> NonNull<T> {
        debug_assert!(
            worker < self.layout.workers,
            "a per-worker field without a region for the worker"
        );
        if self.layout.regions.offset() == 0 {
            return NonNull::dangling();
        }
        let field = core::ptr::from_ref(self).addr();
        let entry = field
            .wrapping_add_signed(self.layout.regions.offset())
            .wrapping_add((worker as usize).wrapping_mul(size_of::<isize>()));
        // SAFETY: attach: per-worker, frozen. The table holds an offset per
        // worker of the dataplane, the prepare step's included, written whole
        // by the build, aligned, and frozen with the configuration.
        let offset = unsafe { root.ptr::<isize>(entry).read() };
        let region = root.ptr::<T>(Self::first_element(entry.wrapping_add_signed(offset)));
        debug_assert!(region.is_aligned(), "misaligned per-worker region");
        // SAFETY: attach: per-worker. The worker's region lies in its block,
        // not at address zero.
        unsafe { NonNull::new_unchecked(region) }
    }
}

/// The region of one worker of a `PerWorker<[T]>`, made by that worker's
/// prepare step and kept in its prepared value; the handler's call opens it to
/// the region itself, `&mut [T]`, with [`Cx::split`](crate::dp::Cx::split), and
/// changes it in place. There is no copy of the whole region in or out.
///
/// A prepare step makes and stores the handle but cannot open it, as for a
/// [`WorkerSlot`]:
///
/// ```compile_fail,E0133
/// # use yanet_sys::dp::{CommitCx, Module, Open, PerWorker};
/// fn early<'p, M: Module<Config = PerWorker<[u64]>>>(cx: &CommitCx<'p, M>) {
///     cx.config().handle(cx).open()[0] = 1;
/// }
/// ```
///
/// Neither `Copy` nor `Clone`, as the one way to its region:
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
/// The field it comes from has one:
///
/// ```
/// # use yanet_shm::shm::ShmLayout;
/// # use yanet_sys::dp::PerWorker;
/// fn layout<T: ShmLayout>() {}
/// layout::<PerWorker<[u64]>>();
/// ```
pub struct WorkerSlice<'p, T> {
    region: NonNull<T>,
    len: usize,
    // Invariant brand of the context that made the handle.
    _brand: PhantomData<fn(&'p ()) -> &'p ()>,
}

// SAFETY: the handle is an address and a length and touches nothing by
// itself; only the call opens it, on the handle's worker; the values it
// reaches are `Send`, as they move to that worker's thread.
unsafe impl<T: Copy + ShmLayout + Send> Send for WorkerSlice<'_, T> {}

impl<T: Copy + ShmLayout> WorkerSlice<'_, T> {
    /// Number of values in the region.
    #[inline(always)]
    pub fn len(&self) -> usize {
        self.len
    }

    /// Whether the region is empty.
    #[inline(always)]
    pub fn is_empty(&self) -> bool {
        self.len == 0
    }
}

// SAFETY: it claims its region, the only memory it lends.
unsafe impl<T: Copy + ShmLayout> Open for WorkerSlice<'_, T> {
    type Opened<'a>
        = &'a mut [T]
    where
        Self: 'a;

    #[inline(always)]
    unsafe fn open(&mut self) -> &mut [T] {
        // SAFETY: a prepare step made the handle for its context's worker, so
        // the region is the call's worker's: as many values as the handle's
        // length, aligned for `T`, written whole by the build, in a block the
        // configuration or object holds at least as long as the call's
        // generation (attach: reclaim), and touched by no other thread
        // (attach: frozen); an empty region is a dangling, aligned address of
        // no values. The borrow is unique while it lives, as for a slot: the
        // handle claims the region, which the caller's contract gives the
        // borrow alone. The borrow ends within the call.
        unsafe { core::slice::from_raw_parts_mut(self.region.as_ptr(), self.len) }
    }

    #[inline(always)]
    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        if self.len != 0 {
            claim(self.region.addr().get(), self.len.saturating_mul(size_of::<T>()));
        }
    }
}

/// A run of values in one block of their own, the record of a `&mut [T]`
/// field: a relative pointer to the first value and their number. A null
/// pointer holds no values, whatever the number says.
///
/// A record placed for a worker, as by [`PerWorker`], holds its own
/// descriptor, so each worker's values are its own. Its handle is a
/// [`WorkerSlice`], which opens to `&mut [T]`.
#[repr(C)]
pub struct Slice<T> {
    ptr: RelPtr<T>,
    len: u64,
}

// SAFETY: a frozen relative pointer and an unsigned count, which accept every
// bit pattern, with word alignment and no drop. The block belongs to the
// record, and its values cannot own further storage.
unsafe impl<T> ShmLayout for Slice<T> where T: Copy + ShmLayout {}

// SAFETY: the descriptor is frozen. Only the worker its record is placed for
// opens its values, and a call cannot leave that worker's thread. The values
// can move from the initializing thread to the worker.
unsafe impl<T> Sync for Slice<T> where T: Copy + ShmLayout + Send {}

// SAFETY: preparation reads the two frozen words of the descriptor through raw
// pointers and nothing else. The handle claims the values, the only memory it
// lends.
unsafe impl<T> Record for Slice<T>
where
    T: Copy + ShmLayout,
{
    type Prepared<'p> = WorkerSlice<'p, T>;

    #[inline(always)]
    unsafe fn prepare<'p>(record: *const Self, cx: &impl PrepareCx<'p>) -> WorkerSlice<'p, T> {
        // SAFETY: the record is aligned and frozen, with the mapping's
        // provenance (caller contract). The relative pointer is a single
        // signed word, the size of which `yanet_shm` asserts.
        let (field, offset, len) = unsafe {
            let field = &raw const (*record).ptr;
            (
                field.addr(),
                field.cast::<isize>().read(),
                (&raw const (*record).len).read() as usize,
            )
        };
        if offset == 0 {
            return WorkerSlice {
                region: NonNull::dangling(),
                len: 0,
                _brand: PhantomData,
            };
        }
        let region = cx.graph().root().ptr::<T>(field.wrapping_add_signed(offset));
        debug_assert!(region.is_aligned(), "misaligned record slice");
        WorkerSlice {
            // SAFETY: a non-null pointer of a published record names its
            // block, not address zero (attach: per-worker).
            region: unsafe { NonNull::new_unchecked(region) },
            len,
            _brand: PhantomData,
        }
    }
}

impl<T> Storage for &mut [T] {
    type Record = Slice<T>;
}

// The control plane writes the words in this order, as for an owned slice.
// Preparation reads the relative pointer as the signed word it is.
const _: () = {
    use core::mem::offset_of;

    assert!(size_of::<Slice<u64>>() == 16);
    assert!(align_of::<Slice<u64>>() == 8);
    assert!(offset_of!(Slice<u64>, ptr) == 0);
    assert!(offset_of!(Slice<u64>, len) == 8);
    assert!(size_of::<RelPtr<u64>>() == size_of::<isize>());
};

#[cfg(test)]
mod tests {
    use core::cell::Cell;

    use super::{CounterLayout, Gauge, Traffic};

    const fn assert_cell_layout<T: CounterLayout>() {
        assert!(size_of::<T::Storage>() == T::VALUES * size_of::<u64>());
        assert!(align_of::<T::Storage>() == align_of::<u64>());
    }

    const _: () = {
        assert_cell_layout::<u64>();
        assert_cell_layout::<Traffic>();
        assert_cell_layout::<Gauge>();
        assert_cell_layout::<[[Traffic; 3]; 2]>();
        assert_cell_layout::<[u64; 0]>();
        assert_cell_layout::<[Traffic; 0]>();
        assert_cell_layout::<[[Gauge; 0]; 3]>();
        assert_cell_layout::<[[Traffic; 3]; 0]>();
    };

    #[test]
    fn test_counter_layout_scalar_and_gauge_wrap() {
        let scalar = Cell::new(u64::MAX);
        u64::add(&scalar, 2);
        assert_eq!(1, u64::read(&scalar));
        let gauge = Cell::new(0);
        Gauge::add(&gauge, u64::MAX);
        Gauge::add(&gauge, 2);
        assert_eq!(1, Gauge::read(&gauge));
    }

    #[test]
    fn test_counter_layout_traffic_packets_before_bytes_wrap() {
        let cells = [Cell::new(u64::MAX), Cell::new(u64::MAX - 1)];
        Traffic::add(&cells, Traffic { packets: 2, bytes: 4 });
        assert_eq!([1, 2], cells.each_ref().map(Cell::get));
        assert_eq!(Traffic { packets: 1, bytes: 2 }, Traffic::read(&cells));
    }

    #[test]
    fn test_counter_layout_recursive_arrays_row_major() {
        let cells = core::array::from_fn(|_| core::array::from_fn(|_| [Cell::new(0), Cell::new(0)]));
        let values = core::array::from_fn(|row| {
            core::array::from_fn(|column| Traffic {
                packets: (row * 6 + column * 2 + 1) as u64,
                bytes: (row * 6 + column * 2 + 2) as u64,
            })
        });
        <[[Traffic; 3]; 2]>::add(&cells, values);
        assert_eq!(values, <[[Traffic; 3]; 2]>::read(&cells));
        assert_eq!(
            [[[1, 2], [3, 4], [5, 6]], [[7, 8], [9, 10], [11, 12]]],
            cells
                .each_ref()
                .map(|row| row.each_ref().map(|pair| pair.each_ref().map(Cell::get))),
        );
    }

    #[test]
    fn test_counter_layout_empty_arrays_are_noops() {
        <[u64; 0]>::add(&[], []);
        assert_eq!([0u64; 0], <[u64; 0]>::read(&[]));
        <[Traffic; 0]>::add(&[], []);
        assert_eq!([Traffic { packets: 0, bytes: 0 }; 0], <[Traffic; 0]>::read(&[]));
        <[[Gauge; 0]; 3]>::add(&[[], [], []], [[], [], []]);
        assert_eq!([[0u64; 0]; 3], <[[Gauge; 0]; 3]>::read(&[[], [], []]));
        <[[Traffic; 3]; 0]>::add(&[], []);
        assert_eq!(
            [[Traffic { packets: 0, bytes: 0 }; 3]; 0],
            <[[Traffic; 3]; 0]>::read(&[])
        );
    }
}
