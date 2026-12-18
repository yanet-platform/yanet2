//! Per-invocation contexts of a module.

use core::{
    marker::PhantomData,
    ops::{AddAssign, SubAssign},
    panic::{RefUnwindSafe, UnwindSafe},
    ptr::NonNull,
};

use yanet_shm::resolve::{Graph, Resolve};

use crate::{
    bindings,
    counters::counter_handle_value,
    dp::{
        attach::{
            DeviceTarget, ModuleCall, ModuleCommit, ModuleEctx, ObjectCommit, ObjectEctx, ObjectLinks, PhysicalPort,
            WorkerRef, counter_cells,
        },
        batch::DeviceRef,
        fields::{Counter, CounterLayout, Device, Gauge, ObjectCounter, ObjectLink, TaggedCounter, TaggedCounters},
        module::Module,
        object::Object,
        open::Open,
    },
};

/// Context of one handler call on one worker.
///
/// Created only by the runtime, one per call; neither `Send` nor `Sync`.
/// It gives the configuration, the worker index and the round time, resolves
/// counters and devices, and opens the prepared value with [`Cx::split`].
/// References into the configuration carry the invocation brand, not a borrow
/// of the context, so they outlive uses of the context itself.
///
/// A slot of one call's configuration is not resolved through the context of
/// another call (a lifetime error, which has no code):
///
/// ```compile_fail
/// # use yanet_shm::rel::ShmBox;
/// # use yanet_sys::dp::{Cx, Module};
/// fn cross<'a, 'b, M: Module<Config = ShmBox<u64>>>(a: &mut Cx<'a, M>, b: &mut Cx<'b, M>) -> u64 {
///     *a.config().resolve(b)
/// }
/// ```
///
/// Through its own context it is:
///
/// ```
/// # use yanet_shm::rel::ShmBox;
/// # use yanet_sys::dp::{Cx, Module};
/// fn own<'a, M: Module<Config = ShmBox<u64>>>(a: &mut Cx<'a, M>) -> u64 {
///     *a.config().resolve(a)
/// }
/// ```
///
/// The context is not shared with another thread:
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{Cx, Module};
/// fn share<M: Module>(cx: &Cx<M>) {
///     std::thread::scope(|scope| {
///         scope.spawn(move || cx.now());
///     });
/// }
/// ```
///
/// Nor is it sent to another thread:
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{Cx, Module};
/// fn send<M: Module>(cx: Cx<'_, M>) {
///     std::thread::scope(|scope| {
///         scope.spawn(move || cx.now());
///     });
/// }
/// ```
///
/// Only a value read from the context crosses the thread:
///
/// ```
/// # use yanet_sys::dp::{Cx, Module};
/// fn share<M: Module>(cx: &Cx<M>) {
///     let now = cx.now();
///     std::thread::scope(|scope| {
///         scope.spawn(move || now);
///     });
/// }
/// ```
pub struct Cx<'id, M: Module> {
    graph: Graph<'id>,
    ectx: &'id ModuleEctx,
    worker: WorkerRef<'id>,
    config: &'id M::Config,
    // The context's prepared buffer, which only `split` borrows.
    prepared: NonNull<M::Prepared<'id>>,
    // Neither Send nor Sync on purpose, independent of the pointer fields.
    _local: PhantomData<*mut ()>,
}

/// A counter's values of the context's worker, resolved once at commit, of a
/// counter of the layout `T`: a module's [`Counter`] or [`TaggedCounter`], or
/// an [`ObjectCounter`] the object's prepare step resolves.
///
/// Holds the address of the first value, as a C module holds the pointer
/// `counter_get_address` returned. `Send`, so a prepared value holding it can
/// travel from the assigner thread to its worker, but it does not write: the
/// handler's call opens it, with [`Cx::split`], to the bound view it reads and
/// adds through, which stays on the worker. Opening is free: the view is the
/// same address. Handles of one counter may be several, as counter values are
/// cells only their worker writes.
///
/// A handle does not outlive the prepare context that made it (a lifetime
/// error, which has no code):
///
/// ```compile_fail
/// # use yanet_sys::dp::{CommitCx, Counter, CounterRef, Module};
/// fn keep<'p, M: Module<Config = Counter>>(
///     cx: &CommitCx<'p, M>,
///     kept: &mut Option<CounterRef<'static>>,
/// ) {
///     *kept = Some(cx.config().resolve(cx));
/// }
/// ```
///
/// Kept for the context's lifetime, it is accepted:
///
/// ```
/// # use yanet_sys::dp::{CommitCx, Counter, CounterRef, Module};
/// fn keep<'p, M: Module<Config = Counter>>(
///     cx: &CommitCx<'p, M>,
///     kept: &mut Option<CounterRef<'p>>,
/// ) {
///     *kept = Some(cx.config().resolve(cx));
/// }
/// ```
///
/// Prepared handles retain their non-sharing contract for every layout:
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{CounterRef, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<CounterRef<'static, u64>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{CounterRef, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<CounterRef<'static, Traffic>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{CounterRef, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<CounterRef<'static, Gauge>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{CounterRef, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<CounterRef<'static, [[Traffic; 3]; 2]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{CounterRef, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<CounterRef<'static, [u64; 0]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{CounterRef, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<CounterRef<'static, [Traffic; 0]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{CounterRef, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<CounterRef<'static, [[Gauge; 0]; 3]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{CounterRef, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<CounterRef<'static, [[Traffic; 3]; 0]>>();
/// ```
pub struct CounterRef<'p, T = u64> {
    value: NonNull<u64>,
    // Invariant brand: values of two different contexts never unify, so they cannot be mixed.
    _brand: PhantomData<fn(&'p ()) -> &'p ()>,
    // The counter's layout, which sets the values it adds to.
    _layout: PhantomData<fn() -> T>,
}

impl<T> Clone for CounterRef<'_, T> {
    fn clone(&self) -> Self {
        *self
    }
}

impl<T> Copy for CounterRef<'_, T> {}

// SAFETY: the handle is an address and writes nothing; only its opened view
// writes. Every call of the unsafe `open` descends from a `Cx::split`, on the
// worker running the call whose prepared value holds the handle, directly or
// in the prepared value of a linked object, which C made for the object's
// context of the same worker. The view is neither `Send` nor `Sync` and lives
// no longer than the split's borrow of the call context, so every write happens
// on that worker in its call.
unsafe impl<T> Send for CounterRef<'_, T> {}

// SAFETY: a counter lends no exclusive memory: its values are cells only the
// call's worker writes, so it claims nothing.
unsafe impl<T: CounterLayout> Open for CounterRef<'_, T> {
    type Opened<'a>
        = BoundCounter<'a, T>
    where
        Self: 'a;

    /// Only the call opens the handle: the prepare step does not, so a
    /// handle never writes on the assigner thread:
    ///
    /// ```compile_fail,E0133
    /// # use yanet_sys::dp::{CommitCx, Counter, Module, Open};
    /// fn early<'p, M: Module<Config = Counter>>(cx: &CommitCx<'p, M>) {
    ///     cx.config().resolve(cx).open().add(1);
    /// }
    /// ```
    ///
    /// The handler opens the handle of its prepared value:
    ///
    /// ```
    /// use yanet_sys::dp::{Batch, CommitCx, Counter, CounterRef, Cx, Module, Refusal, Verdict};
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = Counter;
    ///     type Prepared<'p> = CounterRef<'p>;
    ///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         let (_, mut hits, _) = cx.split();
    ///         hits += 1;
    ///         batch.dispatch(|_| Verdict::Pass);
    ///     }
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<CounterRef<'p>, Refusal> {
    ///         Ok(cx.config().resolve(cx))
    ///     }
    /// }
    /// ```
    #[inline(always)]
    unsafe fn open<'a>(&'a mut self) -> BoundCounter<'a, T> {
        // SAFETY: TCB counter binding. The prepared pointer retains the mapping
        // provenance and names initialized, aligned values of this worker,
        // live for the call, which the caller runs on the worker. All
        // overlapping accesses use cells.
        let cells = unsafe { counter_cells::<T>(self.value.as_ptr()) };
        BoundCounter {
            cells,
            _brand: PhantomData,
            _local: PhantomData,
            _layout: PhantomData,
        }
    }

    #[inline(always)]
    fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
}

/// A counter handle bound to the worker's call: reads the worker's values of
/// the counter and adds to them, and takes from a [`Gauge`].
///
/// Host tests and benchmarks bind one to cells of their own with
/// [`Self::new`].
///
/// Neither `Send` nor `Sync`: the values are this worker's.
///
/// A bound handle is not sent to another thread:
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::BoundCounter;
/// fn send(hits: BoundCounter<'_>) {
///     std::thread::scope(|scope| {
///         scope.spawn(move || hits.add(1));
///     });
/// }
/// ```
///
/// The unbound handle travels:
///
/// ```
/// # use yanet_sys::dp::CounterRef;
/// fn send(hits: CounterRef<'_>) {
///     std::thread::scope(|scope| {
///         scope.spawn(move || hits);
///     });
/// }
/// ```
///
/// Copies share worker-local cells. Arithmetic wraps and multi-value updates
/// are not transactional. Both unwind markers describe plain-word state,
/// not rollback on panic.
///
/// Every layout stays local, including empty arrays:
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Send>() {}
/// requires::<BoundCounter<'static, u64>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<BoundCounter<'static, u64>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Send>() {}
/// requires::<BoundCounter<'static, Traffic>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<BoundCounter<'static, Traffic>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Send>() {}
/// requires::<BoundCounter<'static, Gauge>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<BoundCounter<'static, Gauge>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Send>() {}
/// requires::<BoundCounter<'static, [[Traffic; 3]; 2]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<BoundCounter<'static, [[Traffic; 3]; 2]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Send>() {}
/// requires::<BoundCounter<'static, [u64; 0]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<BoundCounter<'static, [u64; 0]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Send>() {}
/// requires::<BoundCounter<'static, [Traffic; 0]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<BoundCounter<'static, [Traffic; 0]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Send>() {}
/// requires::<BoundCounter<'static, [[Gauge; 0]; 3]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<BoundCounter<'static, [[Gauge; 0]; 3]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Send>() {}
/// requires::<BoundCounter<'static, [[Traffic; 3]; 0]>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<BoundCounter<'static, [[Traffic; 3]; 0]>>();
/// ```
///
/// The view's lifetime, the split's borrow of the call context or the borrow
/// of the caller's cells, is invariant and cannot be shortened:
///
/// ```compile_fail
/// # use yanet_sys::dp::BoundCounter;
/// fn shorten<'a>(view: BoundCounter<'static>) -> BoundCounter<'a> {
///     view
/// }
/// ```
///
/// A bound view cannot escape a call:
///
/// ```compile_fail
/// # use yanet_sys::dp::{BoundCounter, CounterRef, Cx, Module};
/// fn escape<'id, M>(cx: &mut Cx<'id, M>) -> BoundCounter<'id>
/// where
///     M: Module<Prepared<'id> = CounterRef<'id>>,
/// {
///     cx.split().1
/// }
/// ```
pub struct BoundCounter<'id, T: CounterLayout = u64> {
    cells: &'id T::Storage,
    // Invariant lifetime of the split's borrow of the call context, or of the
    // caller's cells, which the view does not outlive.
    _brand: PhantomData<fn(&'id ()) -> &'id ()>,
    // Neither Send nor Sync on purpose, independent of the pointer fields.
    _local: PhantomData<*mut ()>,
    // The counter's layout, which sets the values it adds to.
    _layout: PhantomData<fn() -> T>,
}

impl<T: CounterLayout> Clone for BoundCounter<'_, T> {
    fn clone(&self) -> Self {
        *self
    }
}

impl<T: CounterLayout> Copy for BoundCounter<'_, T> {}

// Unwinding exposes only plain wrapping words, not borrow guards or poisoned
// invariants. Multi-value updates do not promise transactional snapshots.
impl<T: CounterLayout> UnwindSafe for BoundCounter<'_, T> {}
impl<T: CounterLayout> RefUnwindSafe for BoundCounter<'_, T> {}

impl<'id, T: CounterLayout> BoundCounter<'id, T> {
    /// A view bound to the caller's cells, as a call binds one to its worker's
    /// values, for host tests and benchmarks.
    ///
    /// The cells follow the layout: one for a count or a gauge, the packets
    /// then the bytes of a traffic count, and an array of the value's cells
    /// for `[T; N]`.
    ///
    /// ```
    /// #![forbid(unsafe_code)]
    /// use core::cell::Cell;
    ///
    /// use yanet_sys::dp::{BoundCounter, Gauge, Traffic};
    ///
    /// let level = Cell::new(0);
    /// let held = BoundCounter::<Gauge>::new(&level);
    /// held.add(2);
    /// held.sub(1);
    /// assert_eq!(1, level.get());
    ///
    /// let cells = [[Cell::new(0), Cell::new(0)], [Cell::new(0), Cell::new(0)]];
    /// let sizes = BoundCounter::<[Traffic; 2]>::new(&cells);
    /// sizes.at::<1>().add(Traffic::packet(64));
    /// assert_eq!([Traffic::default(), Traffic::packet(64)], sizes.get());
    /// ```
    #[inline(always)]
    pub fn new(cells: &'id T::Storage) -> Self {
        Self {
            cells,
            _brand: PhantomData,
            _local: PhantomData,
            _layout: PhantomData,
        }
    }

    /// Adds the value to the worker's copy of the counter.
    ///
    /// A plain add, as the `+=` of a C module: only this worker writes its
    /// copy.
    #[inline(always)]
    pub fn add(&self, value: T::Value) {
        T::add(self.cells, value);
    }

    /// The worker's copy of the counter, which only this worker writes.
    #[inline(always)]
    pub fn get(&self) -> T::Value {
        T::read(self.cells)
    }
}

impl<T> AddAssign<T::Value> for BoundCounter<'_, T>
where
    T: CounterLayout,
{
    #[inline(always)]
    fn add_assign(&mut self, value: T::Value) {
        self.add(value);
    }
}

impl BoundCounter<'_, Gauge> {
    /// Takes the value from the worker's copy of the gauge.
    ///
    /// The plain `-=` of a C module, as an add is its `+=`: only this worker
    /// writes its copy. A worker that takes more than it gave wraps its copy
    /// below zero, and the sum of the workers' copies stays the level.
    ///
    /// A counter of what happened only adds, and takes nothing:
    ///
    /// ```compile_fail,E0599
    /// # use yanet_sys::dp::BoundCounter;
    /// fn undo(hits: BoundCounter<'_>) {
    ///     hits.sub(1);
    /// }
    /// ```
    #[inline(always)]
    pub fn sub(&self, value: u64) {
        self.cells.set(self.cells.get().wrapping_sub(value));
    }
}

impl SubAssign<u64> for BoundCounter<'_, Gauge> {
    #[inline(always)]
    fn sub_assign(&mut self, value: u64) {
        self.sub(value);
    }
}

impl<'id, T, const N: usize> BoundCounter<'id, [T; N]>
where
    T: CounterLayout,
{
    /// The counter's value at the index, bound as a counter of its own
    /// layout.
    ///
    /// The index is a constant, which the build checks: one past the values
    /// fails it.
    ///
    /// ```compile_fail,E0080
    /// # use yanet_sys::dp::{BoundCounter, Gauge};
    /// fn past(levels: BoundCounter<'_, [Gauge; 4]>) {
    ///     levels.at::<4>().add(1);
    /// }
    /// # // The build checks the index only in a function it emits.
    /// # let _: fn(BoundCounter<'_, [Gauge; 4]>) = past;
    /// ```
    ///
    /// The handler picks a value of a counter of several by its index:
    ///
    /// ```
    /// use yanet_sys::dp::{
    ///     Batch, CommitCx, Counter, CounterRef, Cx, Module, Refusal, Traffic, Verdict,
    /// };
    /// const SHORT: usize = 0;
    /// const LONG: usize = 1;
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = Counter<[Traffic; 2]>;
    ///     type Prepared<'p> = CounterRef<'p, [Traffic; 2]>;
    ///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         let (_, sizes, _) = cx.split();
    ///         batch.dispatch(|packet| {
    ///             let len = packet.data().len() as u64;
    ///             let size = if len < 128 {
    ///                 sizes.at::<SHORT>()
    ///             } else {
    ///                 sizes.at::<LONG>()
    ///             };
    ///             size.add(Traffic::packet(len));
    ///             Verdict::Pass
    ///         });
    ///     }
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<CounterRef<'p, [Traffic; 2]>, Refusal> {
    ///         Ok(cx.config().resolve(cx))
    ///     }
    /// }
    /// ```
    #[inline(always)]
    pub fn at<const I: usize>(&self) -> BoundCounter<'id, T> {
        const { assert!(I < N, "an index past the counter's values") };
        BoundCounter::new(&self.cells[I])
    }
}

/// Handle of the context's worker's values of the counters of a
/// [`TaggedCounters`] field, resolved once per generation for the prepared
/// value: the handle table of the registry's storage and the number of
/// counters the configuration registered.
///
/// Like a [`CounterRef`], it is `Send` and does not write: the handler's call
/// opens it to the bound view it adds through by id. Opening is free.
///
/// Only the call opens it: the prepare step does not, so a handle never writes
/// on the assigner thread:
///
/// ```compile_fail,E0133
/// # use yanet_sys::dp::{CommitCx, Module, Open, TaggedCounters};
/// fn early<'p, M: Module<Config = TaggedCounters>>(cx: &CommitCx<'p, M>) {
///     cx.config().resolve(cx).open().add(0, 1);
/// }
/// ```
///
/// The handler opens the handle of its prepared value and adds by id:
///
/// ```
/// use yanet_sys::dp::{
///     Batch, CommitCx, Cx, Module, Refusal, TaggedCounters, TaggedCountersRef, Traffic, Verdict,
/// };
/// struct Mine;
/// impl Module for Mine {
///     const NAME: &'static str = "mine";
///     type Config = TaggedCounters<Traffic>;
///     type Prepared<'p> = TaggedCountersRef<'p, Traffic>;
///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
///         let (_, counters, _) = cx.split();
///         batch.dispatch(|packet| {
///             let id = packet.data().first().copied().unwrap_or_default();
///             counters.add(u64::from(id), Traffic::packet(packet.data().len() as u64));
///             Verdict::Pass
///         });
///     }
///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<TaggedCountersRef<'p, Traffic>, Refusal> {
///         Ok(cx.config().resolve(cx))
///     }
/// }
/// ```
///
/// Prepared tagged handles cannot be shared, even for an empty layout:
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::TaggedCountersRef;
/// fn requires<T: Sync>() {}
/// requires::<TaggedCountersRef<'static>>();
/// ```
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::{TaggedCountersRef, Traffic};
/// fn requires<T: Sync>() {}
/// requires::<TaggedCountersRef<'static, [Traffic; 0]>>();
/// ```
pub struct TaggedCountersRef<'p, T = u64> {
    table: NonNull<isize>,
    len: u64,
    // Invariant brand: values of two different contexts never unify, so they cannot be mixed.
    _brand: PhantomData<fn(&'p ()) -> &'p ()>,
    // The counters' layout, which sets the values each adds to.
    _layout: PhantomData<fn() -> T>,
}

impl<T> Clone for TaggedCountersRef<'_, T> {
    fn clone(&self) -> Self {
        *self
    }
}

impl<T> Copy for TaggedCountersRef<'_, T> {}

// SAFETY: the handle is an address and a number and writes nothing; only its
// opened view writes. Every call of the unsafe `open` descends from a
// `Cx::split`, on the worker running the call whose prepared value holds the
// handle. The view is neither `Send` nor `Sync` and lives no longer than the
// split's borrow of the call context, so every write happens on that worker in
// its call.
unsafe impl<T> Send for TaggedCountersRef<'_, T> {}

// SAFETY: counters lend no exclusive memory: their values are cells only the
// call's worker writes, so the handle claims nothing.
unsafe impl<T> Open for TaggedCountersRef<'_, T> {
    type Opened<'a>
        = BoundTaggedCounters<'a, T>
    where
        Self: 'a;

    #[inline(always)]
    unsafe fn open<'a>(&'a mut self) -> BoundTaggedCounters<'a, T> {
        BoundTaggedCounters {
            table: self.table,
            len: self.len,
            _brand: PhantomData,
            _local: PhantomData,
            _layout: PhantomData,
        }
    }

    #[inline(always)]
    fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
}

/// A [`TaggedCountersRef`] bound to the worker's call: adds to the worker's
/// copies of the counters by id.
///
/// Neither `Send` nor `Sync`: the values are this worker's.
///
/// A bound handle is not sent to another thread:
///
/// ```compile_fail,E0277
/// # use yanet_sys::dp::BoundTaggedCounters;
/// fn send(rules: BoundTaggedCounters<'_>) {
///     std::thread::scope(|scope| {
///         scope.spawn(move || rules.add(0, 1));
///     });
/// }
/// ```
pub struct BoundTaggedCounters<'id, T = u64> {
    table: NonNull<isize>,
    len: u64,
    // Invariant lifetime of the split's borrow of the call context, which the
    // view does not outlive.
    _brand: PhantomData<fn(&'id ()) -> &'id ()>,
    // Neither Send nor Sync on purpose, independent of the pointer fields.
    _local: PhantomData<*mut ()>,
    // The counters' layout, which sets the values each adds to.
    _layout: PhantomData<fn() -> T>,
}

impl<T> Clone for BoundTaggedCounters<'_, T> {
    fn clone(&self) -> Self {
        *self
    }
}

impl<T> Copy for BoundTaggedCounters<'_, T> {}

impl<T> BoundTaggedCounters<'_, T>
where
    T: CounterLayout,
{
    /// Adds the value to the worker's copy of the counter of the given id; an
    /// id past the counters the configuration registered counts nowhere.
    ///
    /// A plain add, as the `+=` of a C module: only this worker writes its
    /// copy.
    #[inline(always)]
    pub fn add(&self, id: u64, value: T::Value) {
        if id >= self.len {
            return;
        }
        // SAFETY: the table is the handle table of the registry's storage for
        // the generation the call runs, which the prepare step resolved into
        // the handle `Cx::split` opened to this view, which lives no longer
        // than the split's borrow of the call, with the root's provenance; the
        // id is below the counters the configuration registered, which C keeps
        // first in the registry, each of the layout `T`, so the handle names
        // this worker's aligned values of the counter, as many as the layout's.
        let slot = unsafe { counter_handle_value(self.table.as_ptr(), id) };
        // SAFETY: TCB tagged cells. The resolved values are initialized and
        // worker-local, live for this call, and aliased only through cells.
        T::add(unsafe { counter_cells::<T>(slot) }, value);
    }
}

impl<'id, M: Module> Cx<'id, M> {
    /// Physical port backing the current pipeline's device, not necessarily
    /// the original ingress. A device without direct backing has no port.
    #[inline]
    pub fn current_port(&self) -> Option<PhysicalPort<'id>> {
        self.physical_port(self.ectx.current_device())
    }

    /// Physical port directly backing a registry device in this generation.
    #[inline]
    pub fn physical_port(&self, device: u16) -> Option<PhysicalPort<'id>> {
        self.ectx.physical_port(self.graph, self.worker, device)
    }

    /// Assembles the context from a type-bound attachment of one call.
    #[inline(always)]
    pub(super) fn new(call: &ModuleCall<'id, M>) -> Self {
        Self {
            graph: call.graph,
            ectx: call.ectx,
            worker: call.worker,
            config: call.config,
            prepared: call.prepared,
            _local: PhantomData,
        }
    }

    /// The module's configuration for this generation.
    #[inline(always)]
    pub fn config(&self) -> &'id M::Config {
        self.config
    }

    /// Splits the call into the module's configuration, the worker's
    /// prepared value for this placement and generation opened for the call,
    /// and the context, which still gives the worker, the time, devices,
    /// links and relative fields.
    ///
    /// The handles in the prepared value open without the context: a slot to
    /// `&mut T`, a region to `&mut [T]`, a counter to its bound view and a
    /// linked object to its own opened value; what `#[derive(Open)]` makes
    /// for a view opens to the view.
    ///
    /// No lookup: the prepared value's address is the one the call was
    /// attached with, and a handle opens to the address it holds. A view still
    /// costs its building at each split: the struct is made anew and its
    /// plain fields are copied out of the prepared value, so a split per
    /// packet pays that per packet.
    ///
    /// What it opens lives no longer than the borrow of the context, so a
    /// second split waits for the first one's last use:
    ///
    /// ```compile_fail,E0499
    /// # use yanet_sys::dp::{Cx, Module, WorkerSlot};
    /// fn twice<'id, M>(cx: &mut Cx<'id, M>)
    /// where
    ///     M: Module<Prepared<'id> = WorkerSlot<'id, u64>>,
    /// {
    ///     let (_, first, _) = cx.split();
    ///     let (_, second, _) = cx.split();
    ///     *first += *second;
    /// }
    /// ```
    ///
    /// Once the first is last used, the context splits again:
    ///
    /// ```
    /// # use yanet_sys::dp::{Cx, Module, WorkerSlot};
    /// fn twice<'id, M>(cx: &mut Cx<'id, M>)
    /// where
    ///     M: Module<Prepared<'id> = WorkerSlot<'id, u64>>,
    /// {
    ///     let (_, first, _) = cx.split();
    ///     *first += 1;
    ///     let (_, second, _) = cx.split();
    ///     *second += 1;
    /// }
    /// ```
    ///
    /// An opened slot does not outlive the call:
    ///
    /// ```compile_fail
    /// # use yanet_sys::dp::{Cx, Module, WorkerSlot};
    /// fn keep<'id, M>(cx: &mut Cx<'id, M>) -> &'id mut u64
    /// where
    ///     M: Module<Prepared<'id> = WorkerSlot<'id, u64>>,
    /// {
    ///     cx.split().1
    /// }
    /// ```
    ///
    /// The context it leaves reads the rest of the call next to the opened
    /// value:
    ///
    /// ```
    /// # use yanet_sys::dp::{Counter, Cx, Module, WorkerSlot};
    /// fn count<'id, M>(cx: &mut Cx<'id, M>)
    /// where
    ///     M: Module<Config = Counter, Prepared<'id> = WorkerSlot<'id, u64>>,
    /// {
    ///     let (config, seen, cx) = cx.split();
    ///     *seen += 1;
    ///     config.add(cx, *seen);
    ///     *seen = cx.now();
    /// }
    /// ```
    #[inline(always)]
    pub fn split(&mut self) -> (&'id M::Config, <M::Prepared<'id> as Open>::Opened<'_>, &Self) {
        // SAFETY: the buffer is this context's prepared value, which its commit
        // wrote, finding no two of its claims overlapping, frozen since
        // (attach: publish, frozen) and reached by nothing else: the context
        // is this call's, on the call's worker, whose handles the value holds,
        // and lends the buffer only here, for as long as it stays mutably
        // borrowed. The worker's other contexts open the blocks they share
        // with it only in their own calls, one at a time, and the generation
        // outlives the call (attach: per-worker, reclaim).
        let prepared = unsafe { (&mut *self.prepared.as_ptr()).open() };
        (self.config, prepared, self)
    }

    /// Index of the worker running the call.
    #[inline(always)]
    pub fn worker(&self) -> u64 {
        self.worker.idx()
    }

    /// Time of the worker's current round, in nanoseconds; the only time
    /// source of a module.
    #[inline(always)]
    pub fn now(&self) -> u64 {
        self.worker.now()
    }

    /// Arms the device entry running this call to run again in the first
    /// round at or after `deadline`, in nanoseconds of [`Cx::now`].
    ///
    /// Arming only lowers the entry's deadline: a later deadline leaves an
    /// earlier one in place, and a deadline already reached makes the entry
    /// due in the next round. Every run of the entry clears its deadline
    /// before its handlers execute, whatever caused the run, so a module
    /// that needs another wakeup arms on every call. A packet, another
    /// module's deadline or a newly applied configuration can run the entry
    /// earlier, so any call may be a spurious wakeup.
    #[inline]
    pub fn arm(&self, deadline: u64) {
        self.ectx.arm(deadline);
    }
}

impl<'id, M: Module> Resolve<'id> for Cx<'id, M> {
    #[inline(always)]
    fn graph(&self) -> Graph<'id> {
        self.graph
    }
}

/// Context of the prepare pass for one worker context.
///
/// Makes the handles a module's prepared value holds: each resolves once,
/// at commit, what a handler would otherwise resolve on every call, as a C
/// module's commit handler stores resolved pointers in its prepared buffer.
/// Neither `Send` nor `Sync`.
pub struct CommitCx<'c, M: Module> {
    graph: Graph<'c>,
    ectx: &'c ModuleEctx,
    config: &'c M::Config,
    // Neither Send nor Sync on purpose, independent of the pointer fields.
    _local: PhantomData<*mut ()>,
}

impl<'c, M: Module> CommitCx<'c, M> {
    /// Assembles the context from this module's attached commit pass.
    #[inline(always)]
    pub(super) fn new(call: &ModuleCommit<'c, M>) -> Self {
        Self {
            graph: call.graph,
            ectx: call.ectx,
            config: call.config,
            _local: PhantomData,
        }
    }

    /// The module's configuration for the generation being committed.
    #[inline(always)]
    pub fn config(&self) -> &'c M::Config {
        self.config
    }

    /// The context's table of the objects it links, for a handle that finds
    /// a linked object at the call.
    #[inline(always)]
    pub(super) fn object_links(&self) -> ObjectLinks {
        self.ectx.object_links(self.graph)
    }

    /// Index of the worker whose context is being committed.
    ///
    /// C does not tell a module's commit its worker; the generation keeps one
    /// context per worker at the worker's index, so the index is where the
    /// module's context appears, as C modules find it. C commits only its
    /// generation's worker contexts (attach: per-worker), so the context is
    /// one of them.
    #[inline(always)]
    fn worker(&self) -> u64 {
        // SAFETY: the context is the one being committed, frozen with its
        // absolute fields derived, and its generation's contexts with it
        // (constructor contract, attach: call, frozen).
        let idx = unsafe { bindings::yanet_sys_dp_module_worker_idx(self.ectx.as_ptr()) };
        debug_assert_ne!(
            bindings::YANET_SYS_DP_WORKER_IDX_NONE,
            idx,
            "a module context committed outside its generation's workers"
        );
        idx
    }
}

impl<'c, M: Module> Resolve<'c> for CommitCx<'c, M> {
    #[inline(always)]
    fn graph(&self) -> Graph<'c> {
        self.graph
    }
}

/// Context of the prepare pass for one worker context of an object.
///
/// Gives the object's configuration, whose edges resolve through it, and the
/// context's worker to the object's prepare step, and resolves the object's
/// counters. Neither `Send` nor `Sync`.
pub struct ObjectCommitCx<'c, O: Object> {
    graph: Graph<'c>,
    ectx: &'c ObjectEctx,
    config: &'c O::Config,
    // Neither Send nor Sync on purpose, independent of the pointer fields.
    _local: PhantomData<*mut ()>,
}

impl<'c, O: Object> ObjectCommitCx<'c, O> {
    /// Assembles the context from this object's attached commit pass.
    #[inline(always)]
    pub(super) fn new(call: &ObjectCommit<'c, O>) -> Self {
        Self {
            graph: call.graph,
            ectx: call.ectx,
            config: call.config,
            _local: PhantomData,
        }
    }

    /// The object's configuration in the generation being committed.
    #[inline(always)]
    pub fn config(&self) -> &'c O::Config {
        self.config
    }

    /// Index of the worker whose context is being committed, which C records
    /// in the object's context when it builds it, one of the dataplane's
    /// workers (attach: per-worker).
    #[inline(always)]
    fn worker(&self) -> u64 {
        self.ectx.worker()
    }
}

impl<'c, O: Object> Resolve<'c> for ObjectCommitCx<'c, O> {
    #[inline(always)]
    fn graph(&self) -> Graph<'c> {
        self.graph
    }
}

/// A context of a prepare pass, of a module or of an object, which makes the
/// handles of its worker's per-worker slots and regions.
///
/// Sealed: the contexts are [`CommitCx`] and [`ObjectCommitCx`].
pub trait PrepareCx<'p>: Resolve<'p> + sealed::Prepare {}

impl<'p, M: Module> PrepareCx<'p> for CommitCx<'p, M> {}

impl<'p, O: Object> PrepareCx<'p> for ObjectCommitCx<'p, O> {}

/// A context of a module's call or of its prepare pass, either of which
/// resolves the module's [`ObjectLink`]s.
///
/// Sealed: the contexts are [`Cx`] and [`CommitCx`].
///
/// Graph-only consumers can keep using a trait object:
///
/// ```
/// fn graph<'id>(cx: &dyn yanet_sys::dp::ModuleCx<'id>) -> yanet_shm::resolve::Graph<'id> {
///     cx.graph()
/// }
/// ```
pub trait ModuleCx<'id>: Resolve<'id> + sealed::Sealed<'id> {}

impl<'id, M: Module> ModuleCx<'id> for Cx<'id, M> {}

impl<'c, M: Module> ModuleCx<'c> for CommitCx<'c, M> {}

mod sealed {
    use core::{ffi::c_void, ptr::NonNull};

    use crate::{
        bindings,
        dp::{Module, Object, ObjectLink, Refusal},
    };

    /// Typed links resolved through this module's attached graph.
    pub trait Sealed<'id> {
        fn linked_config<O: Object>(&self, link: &'id ObjectLink<O>) -> &'id O::Config
        where
            Self: Sized;
    }

    impl<'id, M: Module> Sealed<'id> for super::Cx<'id, M> {
        #[inline(always)]
        fn linked_config<O: Object>(&self, link: &'id ObjectLink<O>) -> &'id O::Config {
            self.ectx.linked(self.graph, link).config()
        }
    }

    impl<'id, M: Module> Sealed<'id> for super::CommitCx<'id, M> {
        #[inline(always)]
        fn linked_config<O: Object>(&self, link: &'id ObjectLink<O>) -> &'id O::Config {
            self.ectx.linked(self.graph, link).config()
        }
    }

    /// What a prepare context holds for the slot and region handles, out of
    /// the public surface.
    pub trait Prepare {
        /// The worker of the context being committed.
        fn prepare_worker(&self) -> u64;

        /// Where the context's dataplane maps the values of a descriptor of
        /// several blocks, and the bytes that view spans, or the refusal of
        /// the generation when it maps none for it.
        ///
        /// # Safety
        ///
        /// The address holds a descriptor in the mapping, aligned, which the
        /// control plane built for the context's generation and which does
        /// not change during the call.
        unsafe fn vmap_view(&self, desc: *const bindings::shm_vmap_desc) -> Result<(NonNull<c_void>, u64), Refusal>;
    }

    impl<M: Module> Prepare for super::CommitCx<'_, M> {
        #[inline(always)]
        fn prepare_worker(&self) -> u64 {
            self.worker()
        }

        #[inline]
        unsafe fn vmap_view(&self, desc: *const bindings::shm_vmap_desc) -> Result<(NonNull<c_void>, u64), Refusal> {
            // SAFETY: the caller's contract.
            unsafe { self.ectx.vmap_view(desc) }
        }
    }

    impl<O: Object> Prepare for super::ObjectCommitCx<'_, O> {
        #[inline(always)]
        fn prepare_worker(&self) -> u64 {
            self.worker()
        }

        #[inline]
        unsafe fn vmap_view(&self, desc: *const bindings::shm_vmap_desc) -> Result<(NonNull<c_void>, u64), Refusal> {
            // SAFETY: the caller's contract.
            unsafe { self.ectx.vmap_view(desc) }
        }
    }
}

impl<T: CounterLayout> Counter<T> {
    /// Adds the value to the current worker's copy of the counter, one of a
    /// data-indexed set the handler picks by value; a counter named by a
    /// single field is added to through a handle in the prepared value.
    ///
    /// The same plain add as the handle's.
    #[inline(always)]
    pub fn add<'id, M: Module>(&'id self, cx: &Cx<'id, M>, value: T::Value) {
        let cells = cx.ectx.counter(cx.graph, self);
        T::add(cells, value);
    }

    /// The context's worker's values of the counter, for the prepared value.
    ///
    /// The handle holds the address C's `counter_get_address` returns.
    ///
    /// The handle is made with the prepare context, not the invocation context:
    ///
    /// ```compile_fail,E0308
    /// # use yanet_sys::dp::{Counter, Cx, Module};
    /// fn wrong<'id, M: Module<Config = Counter>>(cx: &Cx<'id, M>) {
    ///     let _ = cx.config().resolve(cx);
    /// }
    /// ```
    ///
    /// With the prepare context it is accepted:
    ///
    /// ```
    /// # use yanet_sys::dp::{CommitCx, Counter, Module};
    /// fn right<'p, M: Module<Config = Counter>>(cx: &CommitCx<'p, M>) {
    ///     let _ = cx.config().resolve(cx);
    /// }
    /// ```
    #[doc(alias = "counter_get_address")]
    #[inline(always)]
    pub fn resolve<'c, M: Module>(&'c self, cx: &CommitCx<'c, M>) -> CounterRef<'c, T> {
        let cells = cx.ectx.counter(cx.graph, self);
        CounterRef {
            value: NonNull::from(cells).cast(),
            _brand: PhantomData,
            _layout: PhantomData,
        }
    }
}

impl<T> TaggedCounter<T>
where
    T: CounterLayout,
{
    /// Adds the value to the current worker's copy of the counter, one of a
    /// data-indexed set the handler picks by value, as a [`Counter`] adds.
    ///
    /// The same plain add as the handle's.
    #[doc(alias = "module_ectx_counter_storage")]
    #[inline(always)]
    pub fn add<'id, M>(&'id self, cx: &Cx<'id, M>, value: T::Value)
    where
        M: Module,
    {
        let cells = cx.ectx.tagged_counter(cx.graph, self);
        T::add(cells, value);
    }

    /// The context's worker's values of the counter, for the prepared value,
    /// as a [`Counter`] resolves.
    ///
    /// The handle holds the address C's `counter_get_address` returns in the
    /// storage `module_ectx_counter_storage` finds.
    #[doc(alias = "module_ectx_counter_storage")]
    #[inline(always)]
    pub fn resolve<'c, M>(&'c self, cx: &CommitCx<'c, M>) -> CounterRef<'c, T>
    where
        M: Module,
    {
        let cells = cx.ectx.tagged_counter(cx.graph, self);
        CounterRef {
            value: NonNull::from(cells).cast(),
            _brand: PhantomData,
            _layout: PhantomData,
        }
    }
}

impl<T> TaggedCounters<T>
where
    T: CounterLayout,
{
    /// The context's worker's values of the counters, for the prepared value:
    /// the handle table of the registry's storage, which the handler adds
    /// through by id, a single hop per packet.
    ///
    /// The table is the one in the storage C's `module_ectx_counter_storage`
    /// finds, which a C module hoists into its prepared state, as acl's
    /// `rules_handles`. A registry the context holds no storage for, which that
    /// lookup refuses too, gives an empty handle, through which every add
    /// counts nowhere.
    #[doc(alias = "module_ectx_counter_storage")]
    #[inline(always)]
    pub fn resolve<'c, M>(&'c self, cx: &CommitCx<'c, M>) -> TaggedCountersRef<'c, T>
    where
        M: Module,
    {
        let (table, len) = if self.is_empty() {
            (NonNull::dangling(), 0)
        } else if let Some(storage) = cx.ectx.tagged(cx.graph, self.registry()) {
            (storage.handles(), self.len())
        } else {
            (NonNull::dangling(), 0)
        };
        TaggedCountersRef {
            table,
            len,
            _brand: PhantomData,
            _layout: PhantomData,
        }
    }
}

impl<T> ObjectCounter<T>
where
    T: CounterLayout,
{
    /// The context's worker's values of the object's counter, for the
    /// object's prepared value.
    ///
    /// The handle holds the address C's `counter_get_address` returns in the
    /// counter storage of the object's context.
    ///
    /// Only the object's prepare context resolves it, not a module's:
    ///
    /// ```compile_fail,E0308
    /// # use yanet_sys::dp::{CommitCx, Module, ObjectCounter};
    /// fn wrong<'p, M: Module<Config = ObjectCounter>>(cx: &CommitCx<'p, M>) {
    ///     let _ = cx.config().resolve(cx);
    /// }
    /// ```
    ///
    /// With the object's prepare context it is accepted:
    ///
    /// ```
    /// # use yanet_sys::dp::{Object, ObjectCommitCx, ObjectCounter};
    /// fn right<'p, O: Object<Config = ObjectCounter>>(cx: &ObjectCommitCx<'p, O>) {
    ///     let _ = cx.config().resolve(cx);
    /// }
    /// ```
    #[doc(alias = "counter_get_address")]
    #[inline(always)]
    pub fn resolve<'c, O>(&'c self, cx: &ObjectCommitCx<'c, O>) -> CounterRef<'c, T>
    where
        O: Object,
    {
        let cells = cx.ectx.counter(cx.graph, self);
        CounterRef {
            value: NonNull::from(cells).cast(),
            _brand: PhantomData,
            _layout: PhantomData,
        }
    }
}

impl Device {
    /// Routing target that transmits through the device, `None` when the
    /// device is not part of the running generation.
    ///
    /// The target is the one C's `module_ectx_device_target` finds.
    #[doc(alias = "module_ectx_device_target")]
    #[inline(always)]
    pub fn resolve<'id, M: Module>(&'id self, cx: &Cx<'id, M>) -> Option<DeviceRef<'id>> {
        device_target(cx, self, false)
    }

    /// Routing target that re-enters the input of the device, `None` when
    /// the device is not part of the running generation.
    ///
    /// The target is the one C's `module_ectx_device_target` finds.
    #[doc(alias = "module_ectx_device_target")]
    #[inline(always)]
    pub fn resolve_input<'id, M: Module>(&'id self, cx: &Cx<'id, M>) -> Option<DeviceRef<'id>> {
        device_target(cx, self, true)
    }
}

/// The routing target of a device, as C's `module_ectx_device_target`
/// (`lib/dataplane/pipeline/econtext.h`) finds it.
#[inline(always)]
fn device_target<'id, M: Module>(cx: &Cx<'id, M>, device: &'id Device, input: bool) -> Option<DeviceRef<'id>> {
    let target: &DeviceTarget = cx.ectx.device_targets(cx.graph).get(device.index() as usize)?;
    DeviceRef::new(target, input)
}

impl<O: Object> ObjectLink<O> {
    /// The linked object's configuration in the running generation, as C's
    /// `object_link_get_address(...)->abs_object_ectx->abs_cp_object` finds
    /// it.
    ///
    /// Always there: the link was recorded by the build of this configuration,
    /// and C installs no configuration whose link the generation does not
    /// resolve to an object of the type and name.
    ///
    /// A graph token alone cannot select the module's link table:
    ///
    /// ```compile_fail,E0277
    /// use yanet_shm::resolve::Graph;
    /// use yanet_sys::dp::{Object, ObjectLink};
    /// fn read<'g, O: Object>(link: &'g ObjectLink<O>, graph: &Graph<'g>) -> &'g O::Config {
    ///     link.resolve(graph)
    /// }
    /// ```
    #[doc(alias = "object_link_get_address")]
    #[inline(always)]
    pub fn resolve<'id>(&'id self, cx: &impl ModuleCx<'id>) -> &'id O::Config {
        cx.linked_config(self)
    }

    /// The linked object's prepared value for the context's worker in the
    /// generation being committed, as the object's prepare step made it, for
    /// the module's prepare step to read.
    ///
    /// The reference lives no longer than the step's borrow of its context:
    /// the step reads the value, or copies out what it holds, but keeps no
    /// reference into it. Each module linking the object opens the value
    /// mutably in its calls, through the [`ObjectRef`] that [`Self::handle`]
    /// makes, and a shared reference kept in any module's prepared value would
    /// overlap that exclusive borrow. A prepared value that keeps the
    /// reference is refused:
    ///
    /// ```compile_fail
    /// use yanet_sys::dp::{Batch, CommitCx, Cx, Module, Object, ObjectCommitCx, ObjectLink, Refusal, Verdict};
    /// struct Seed;
    /// impl Object for Seed {
    ///     const TYPE: &'static str = "seed";
    ///     type Config = u64;
    ///     type Prepared<'p> = &'p u64;
    ///     fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<&'p u64, Refusal> {
    ///         Ok(cx.config())
    ///     }
    /// }
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = ObjectLink<Seed>;
    ///     type Prepared<'p> = &'p &'p u64;
    ///     fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         batch.dispatch(|_| Verdict::Pass);
    ///     }
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<&'p &'p u64, Refusal> {
    ///         Ok(cx.config().prepared(cx))
    ///     }
    /// }
    /// ```
    ///
    /// What the value holds, copied out, is kept:
    ///
    /// ```
    /// use yanet_sys::dp::{
    ///     Batch, CommitCx, Cx, Module, Object, ObjectCommitCx, ObjectLink, Refusal, Verdict,
    /// };
    /// struct Seed;
    /// impl Object for Seed {
    ///     const TYPE: &'static str = "seed";
    ///     type Config = u64;
    ///     type Prepared<'p> = &'p u64;
    ///     fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<&'p u64, Refusal> {
    ///         Ok(cx.config())
    ///     }
    /// }
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = ObjectLink<Seed>;
    ///     type Prepared<'p> = &'p u64;
    ///     fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         batch.dispatch(|_| Verdict::Pass);
    ///     }
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<&'p u64, Refusal> {
    ///         Ok(*cx.config().prepared(cx))
    ///     }
    /// }
    /// ```
    ///
    /// The call does not read it, it opens its handle:
    ///
    /// ```compile_fail,E0308
    /// # use yanet_sys::dp::{Cx, Module, Object, ObjectLink};
    /// fn late<'id, M: Module<Config = ObjectLink<O>>, O: Object>(cx: &Cx<'id, M>) {
    ///     let _ = cx.config().prepared(cx);
    /// }
    /// ```
    #[inline(always)]
    pub fn prepared<'a, 'p, M: Module>(&'p self, cx: &'a CommitCx<'p, M>) -> &'a O::Prepared<'p> {
        // SAFETY: attach: binding, call, publish, align. The linked object's
        // commit wrote the value before this module's, and no worker reaches it
        // before the generation is published, so nothing borrows it mutably
        // while the step reads it. The borrow ends with the step's borrow of
        // its context, before any call opens the value. A zero-sized value
        // needs only an aligned address.
        unsafe { cx.ectx.linked(cx.graph, self).prepared_ptr().as_ref() }
    }

    /// A handle on the linked object's prepared value for the context's
    /// worker, for the module's prepared value: the handler's call opens it to
    /// the object's opened value, with [`Cx::split`].
    ///
    /// The object's prepared value is one per worker, which every module
    /// context of the worker linking the object reaches, one call at a time.
    /// The handle claims the object's prepared value and every block that
    /// value lends. A module's prepared value whose claims overlap, two
    /// handles of one object, through one link or two naming it, or a handle
    /// of a slot or region the object's value lends, is not committed: the
    /// commit hook refuses the generation with `EINVAL`, which the publisher
    /// reports with the module and the worker. The handle claims every byte
    /// of a prepared value that has any, so two handles of one object refuse
    /// even when its value lends no worker memory. A zero-sized prepared value
    /// lends no memory and claims nothing, so any number of handles of an
    /// object without one are accepted.
    ///
    /// The objects a slice of links names are opened by one
    /// [`ObjectSlice`](crate::dp::ObjectSlice) instead.
    ///
    /// Two `ObjectLink` fields naming one object share one link
    /// [`index`](Self::index), as the control plane links an object once per
    /// type and name. A module that keeps a handle per field keeps the second
    /// only when its index differs from the first's, in an optional field of
    /// its view, or the commit refuses the generation:
    ///
    /// ```
    /// use yanet_sdk::{
    ///     Batch, CommitCx, Cx, Module, Object, ObjectCommitCx, ObjectLink, Open, PerWorker, Refusal,
    ///     ShmLayout, Verdict, WorkerSlot,
    /// };
    ///
    /// struct Table;
    ///
    /// impl Object for Table {
    ///     const TYPE: &'static str = "table";
    ///     type Config = PerWorker<u64>;
    ///     type Prepared<'p> = WorkerSlot<'p, u64>;
    ///
    ///     fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
    ///         cx.config().handle(cx)
    ///     }
    /// }
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     active: ObjectLink<Table>,
    ///     draining: ObjectLink<Table>,
    /// }
    ///
    /// #[derive(Open)]
    /// struct View<'cx> {
    ///     #[object(Table)]
    ///     active: &'cx mut u64,
    ///     #[object(Table)]
    ///     draining: Option<&'cx mut u64>,
    /// }
    ///
    /// struct Mine;
    ///
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = Config;
    ///     type Prepared<'p> = ViewPrepared<'p>;
    ///
    ///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         let (_, mut view, _) = cx.split();
    ///         batch.dispatch(|_| {
    ///             *view.active += 1;
    ///             if let Some(draining) = view.draining.as_deref_mut() {
    ///                 *draining += 1;
    ///             }
    ///             Verdict::Pass
    ///         });
    ///     }
    ///
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<ViewPrepared<'p>, Refusal> {
    ///         let config = cx.config();
    ///         let distinct = config.draining.index() != config.active.index();
    ///         Ok(ViewPrepared {
    ///             active: config.active.handle(cx),
    ///             draining: distinct.then(|| config.draining.handle(cx)),
    ///         })
    ///     }
    /// }
    /// ```
    #[inline(always)]
    pub fn handle<'p, M: Module>(&'p self, cx: &CommitCx<'p, M>) -> ObjectRef<'p, O> {
        ObjectRef {
            prepared: cx.ectx.linked(cx.graph, self).prepared_ptr(),
        }
    }
}

/// A module's handle on a linked object's prepared value for the context's
/// worker, made by [`ObjectLink::handle`] and opened by the handler's call to
/// the object's opened value.
///
/// Like a slot handle, it is the one way to what it opens, so it is neither
/// `Copy` nor `Clone`:
///
/// ```compile_fail,E0382
/// # use yanet_sys::dp::{Object, ObjectRef};
/// fn twice<O: Object>(state: ObjectRef<'_, O>) -> [ObjectRef<'_, O>; 2] {
///     [state, state]
/// }
/// ```
///
/// Moved once, it is accepted:
///
/// ```
/// # use yanet_sys::dp::{Object, ObjectRef};
/// fn once<O: Object>(state: ObjectRef<'_, O>) -> [ObjectRef<'_, O>; 1] {
///     [state]
/// }
/// ```
pub struct ObjectRef<'p, O: Object> {
    prepared: NonNull<O::Prepared<'p>>,
}

// SAFETY: the handle is an address and touches nothing by itself; only the
// call opens it, on the handle's worker, whose object context the address
// names; the object's prepared value is `Send`.
unsafe impl<O: Object> Send for ObjectRef<'_, O> {}

// SAFETY: it claims the object's prepared value, which it lends, and every
// block that value lends.
unsafe impl<'p, O: Object> Open for ObjectRef<'p, O> {
    type Opened<'a>
        = <O::Prepared<'p> as Open>::Opened<'a>
    where
        Self: 'a;

    #[inline(always)]
    unsafe fn open<'a>(&'a mut self) -> Self::Opened<'a> {
        // SAFETY: the object's prepared value of the call's worker, committed
        // before the module's (attach: call, publish) and frozen since. The
        // value and every block it claims are among this handle's claims, so
        // the caller's contract gives `'a` them alone, without overlap: no
        // prepare step keeps a reference into the value, as
        // `ObjectLink::prepared` lends it for the step's borrow of its context
        // only. Its handles were made for the worker of its context, the
        // call's, in the call's generation.
        unsafe { (&mut *self.prepared.as_ptr()).open() }
    }

    #[inline(always)]
    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        claim(self.prepared.addr().get(), size_of::<O::Prepared<'p>>());
        // SAFETY: the module's prepare step made the handle, and its commit
        // reads it: the object's value of the generation being committed,
        // written by the object's commit before the module's and reached by
        // no worker before the generation is published (attach: call,
        // publish).
        unsafe { self.prepared.as_ref() }.claims(claim);
    }
}

#[cfg(test)]
mod tests {
    extern crate std;

    use core::{
        assert_matches,
        cell::Cell,
        panic::{RefUnwindSafe, UnwindSafe},
        ptr::NonNull,
    };

    use super::{BoundCounter, BoundTaggedCounters, CounterRef, TaggedCountersRef, counter_cells};
    use crate::dp::{CounterLayout, Gauge, Traffic};

    /// Pins the positive traits and pointer niches independently of cell Copy.
    fn assert_traits<T: CounterLayout>() {
        fn copy_unwind<T: Copy + Clone + UnwindSafe + RefUnwindSafe>() {}
        fn moves<T: Send>() {}
        copy_unwind::<BoundCounter<'_, T>>();
        copy_unwind::<BoundTaggedCounters<'_, T>>();
        copy_unwind::<CounterRef<'_, T>>();
        copy_unwind::<TaggedCountersRef<'_, T>>();
        moves::<CounterRef<'_, T>>();
        moves::<TaggedCountersRef<'_, T>>();
        assert_eq!(size_of::<usize>(), size_of::<BoundCounter<'_, T>>());
        assert_eq!(size_of::<usize>(), size_of::<Option<BoundCounter<'_, T>>>());
        assert_eq!(align_of::<usize>(), align_of::<BoundCounter<'_, T>>());
        assert_eq!(size_of::<usize>(), size_of::<CounterRef<'_, T>>());
        assert_eq!(size_of::<usize>(), size_of::<Option<CounterRef<'_, T>>>());
    }

    #[test]
    fn test_bound_counter_traits_and_niches_for_all_layouts() {
        struct NotLayout;
        fn moves_copy<T: Copy + Send>() {}
        moves_copy::<CounterRef<'_, NotLayout>>();
        moves_copy::<TaggedCountersRef<'_, NotLayout>>();
        assert_traits::<u64>();
        assert_traits::<Traffic>();
        assert_traits::<Gauge>();
        assert_traits::<[[Traffic; 3]; 2]>();
        assert_traits::<[u64; 0]>();
        assert_traits::<[Traffic; 0]>();
        assert_traits::<[[Gauge; 0]; 3]>();
        assert_traits::<[[Traffic; 3]; 0]>();
    }

    #[test]
    fn test_bound_counter_copied_gauge_wrap_and_unwind_captures() {
        let cells = Cell::new(0);
        let gauge = BoundCounter::<Gauge>::new(&cells);
        let copy = gauge;
        copy.sub(1);
        assert_eq!(u64::MAX, gauge.get());
        assert_matches!(std::panic::catch_unwind(|| gauge.add(2)), Ok(()));
        assert_matches!(std::panic::catch_unwind(move || copy.sub(3)), Ok(()));
        assert_eq!(u64::MAX - 1, gauge.get());
        assert_matches!(
            std::panic::catch_unwind(move || {
                copy.add(5);
                panic!("after the completed counter update");
            }),
            Err(_),
        );
        assert_eq!(3, gauge.get());
        gauge.sub(4);
        assert_eq!(u64::MAX, gauge.get());
    }

    #[test]
    fn test_bound_counter_nested_copied_views_overlap() {
        let cells = core::array::from_fn(|_| core::array::from_fn(|_| [Cell::new(0), Cell::new(0)]));
        let pairs = BoundCounter::<[[Traffic; 2]; 3]>::new(&cells);
        let copy = pairs;
        pairs.at::<2>().at::<1>().add(Traffic::packet(7));
        copy.at::<2>()
            .at::<1>()
            .add(Traffic { packets: u64::MAX, bytes: u64::MAX });
        assert_eq!(Traffic { packets: 0, bytes: 6 }, pairs.get()[2][1]);
        assert_eq!(Traffic::default(), pairs.at::<0>().at::<0>().get());
    }

    #[test]
    fn test_counter_cells_nested_views_match_flat_word_offsets() {
        let flat = Cell::new([11u64, 12, 21, 22, 31, 32, 41, 42]);
        let slot = flat.as_ptr().cast::<u64>();
        // SAFETY: the flat buffer holds eight initialized, aligned words,
        // local and live for the nested view, with only compatible cell access.
        let cells = unsafe { counter_cells::<[[Traffic; 2]; 2]>(slot) };
        let pairs = BoundCounter::<[[Traffic; 2]; 2]>::new(cells);
        assert_eq!(
            [
                [Traffic { packets: 11, bytes: 12 }, Traffic { packets: 21, bytes: 22 }],
                [Traffic { packets: 31, bytes: 32 }, Traffic { packets: 41, bytes: 42 }],
            ],
            pairs.get(),
        );
        pairs.at::<1>().at::<0>().add(Traffic { packets: 5, bytes: 7 });
        assert_eq!([11, 12, 21, 22, 36, 39, 41, 42], flat.get());
        pairs.at::<0>().at::<1>().add(Traffic { packets: 3, bytes: 9 });
        assert_eq!([11, 12, 24, 31, 36, 39, 41, 42], flat.get());
        assert_eq!(Traffic { packets: 36, bytes: 39 }, pairs.get()[1][0]);
    }

    #[test]
    fn test_counter_cells_raw_and_bound_aliases_overlap() {
        let cell = Cell::new(0);
        let slot = cell.as_ptr();
        // SAFETY: the initialized cell is aligned and local for both views.
        let first = unsafe { counter_cells::<Gauge>(slot) };
        let view = BoundCounter::<Gauge>::new(first);
        // SAFETY: the same live storage permits shared cells and raw word
        // accesses, without ordinary shared or exclusive references.
        let second = unsafe { counter_cells::<Gauge>(slot) };
        view.sub(1);
        // SAFETY: the original pointer reads the live initialized word locally.
        assert_eq!(u64::MAX, unsafe { slot.read() });
        // SAFETY: a raw write to the cell payload is compatible with the views.
        unsafe { slot.write(7) };
        assert_eq!(7, view.get());
        Gauge::add(second, 2);
        // SAFETY: the original pointer observes the completed cell update.
        assert_eq!(9, unsafe { slot.read() });
        // SAFETY: the live cell payload permits another raw write.
        unsafe { slot.write(u64::MAX) };
        view.add(2);
        assert_eq!(1, Gauge::read(second));
        assert_eq!(1, view.get());
    }

    #[test]
    fn test_counter_cells_empty_dangling_views_access_no_storage() {
        let slot = NonNull::<u64>::dangling().as_ptr();
        // SAFETY: a zero-sized layout needs no storage, only word alignment.
        let scalar = unsafe { counter_cells::<[u64; 0]>(slot) };
        BoundCounter::<[u64; 0]>::new(scalar).add([]);
        // SAFETY: the same aligned dangling pointer suffices for empty traffic.
        let traffic = unsafe { counter_cells::<[Traffic; 0]>(slot) };
        assert_eq!(
            [Traffic { packets: 0, bytes: 0 }; 0],
            BoundCounter::<[Traffic; 0]>::new(traffic).get()
        );
        // SAFETY: every row is empty, so there are no words to access.
        let nested = unsafe { counter_cells::<[[Gauge; 0]; 3]>(slot) };
        let nested = BoundCounter::<[[Gauge; 0]; 3]>::new(nested);
        nested.at::<2>().add([]);
        assert_eq!([[0u64; 0]; 3], nested.get());
        // SAFETY: an empty outer array has no storage either.
        let outer = unsafe { counter_cells::<[[Traffic; 3]; 0]>(slot) };
        assert_eq!(
            [[Traffic { packets: 0, bytes: 0 }; 3]; 0],
            BoundCounter::<[[Traffic; 3]; 0]>::new(outer).get()
        );
    }
}
