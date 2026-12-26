//! Module-crate surface of the Rust module SDK.
//!
//! A module is one `impl Module` in a `#![no_std]`, `#![forbid(unsafe_code)]`
//! crate: shared-memory types derive [`ShmLayout`], the handler receives the
//! invocation context [`Cx`] and the packet [`Batch`], and edges of the
//! configuration resolve through the context. The control plane, in Go,
//! builds a configuration in place through the views shmgen generates from the
//! DWARF of the module's types. A device is registered once and every entry
//! that uses it holds its index:
//!
//! ```
//! use yanet_sdk::{Device, Lpm4, ShmBox, ShmLayout};
//!
//! #[derive(ShmLayout)]
//! #[repr(C)]
//! struct Entry {
//!     device: Device,
//!     weight: u64,
//! }
//!
//! #[derive(ShmLayout)]
//! #[repr(C)]
//! struct Config {
//!     default: ShmBox<Entry>,
//!     entries: ShmBox<[Entry]>,
//!     routes: Lpm4,
//! }
//! ```
//!
//! A prefix table, an [`Lpm4`] or [`Lpm6`] field, resolves once a generation
//! in the module's prepare step to the [`LpmRef`] its handler looks keys up
//! through, as a classifier tree prepares to its [`RulesRef`] or
//! [`DecodeRef`].
//!
//! An exact-match table is a [`HashIndex`] field: the position each key names
//! in an array of the author's. The handler looks keys up through the
//! [`HashIndexRef`] it resolves for its batch:
//!
//! ```
//! use core::net::Ipv4Addr;
//!
//! use yanet_sdk::{Cx, HashIndex, Module, ShmBox, ShmLayout};
//!
//! #[derive(ShmLayout)]
//! #[repr(C)]
//! struct Config {
//!     hosts: HashIndex<Ipv4Addr>,
//!     weights: ShmBox<[u64]>,
//! }
//!
//! fn weight<'id, M: Module<Config = Config>>(cx: &Cx<'id, M>, host: Ipv4Addr) -> Option<u64> {
//!     let config = cx.config();
//!     let position = config.hosts.resolve(cx).get(host)?;
//!     config.weights.resolve(cx).get(position as usize).copied()
//! }
//! ```
//!
//! State a worker keeps for itself across batches is a [`PerWorker`] field: a
//! slot per worker, built from one value, which
//! the handler reads and writes for its own worker only, through the
//! [`WorkerSlot`] handle its prepare step keeps: a [`PrepareCx`], of a module
//! or an object, makes the handle of its worker's slot, and only the handler's
//! call opens it, with [`Cx::split`], which opens the whole prepared value to
//! the module's view: a struct of the call's lifetime, `#[derive(Open)]`,
//! whose `&'cx mut` fields are the worker's memory and whose other fields are
//! read or copied. A prepared value two of whose handles lend one block
//! refuses the generation with `EINVAL`, which the publisher reports with the
//! module or object and the worker. The
//! slots live as long as the configuration: one rebuilt on an update starts
//! them again from that value; an object's slots outlive the modules linking
//! it. State too large for one block of [`PerWorker`] slots, which all workers
//! share, such as a flow table, is a `PerWorker<[T]>` field: a region of
//! values per worker, each its own block, built from one value repeated over a
//! length chosen at build time, which the handler opens in place through the
//! [`WorkerSlice`] handle its prepare step keeps. State of a length each
//! worker's build chooses, of any size, such as a session table, is a
//! `PerWorker<VSlice<T>>` field: a [`VSlice`] descriptor per worker, whose
//! values lie in one block or in several the dataplane maps into one range,
//! which the handler opens through the same [`WorkerSlice`] handle, one
//! address and a length either way.
//!
//! [`macro@Storage`] derives a component's record, what each of its fields
//! borrows without placement, and its preparation and opening. A borrowed
//! value is stored as it is, a slice by a [`VSlice`] descriptor and a nested
//! component by its own record, named through the [`trait@Storage`] trait. A
//! parent places the record, as `PerWorker<R>` places one whole record per
//! worker, which stays private to that worker, and its handle prepares the
//! record to the component's prepared value. Values without the loan live in
//! the record and are copied at preparation and on each [`Cx::split`]. A larger
//! `#[derive(Open)]` view can include that component alongside counters, links
//! or separately supplied values.
//!
//! State that outlives the configurations, rebuilt whole on every update, is
//! an [`Object`]: built the same way, with counters of the object's own,
//! [`ObjectCounter`] fields its prepare step resolves, published by name
//! before a module links it and released once no generation holds it. A
//! module configuration links it by type and name in an [`ObjectLink`] field,
//! which the handler resolves to the object's configuration, and which the
//! module's prepare step makes an [`ObjectRef`] of, which the call opens to
//! the value the object's prepare step made for the worker:
//!
//! ```
//! use core::sync::atomic::{AtomicU64, Ordering};
//!
//! use yanet_sdk::{
//!     Cx, Module, Object, ObjectCommitCx, ObjectLink, ObjectRef, Open, Refusal, ShmBox, ShmLayout,
//! };
//!
//! #[derive(ShmLayout)]
//! #[repr(C)]
//! struct StateConfig {
//!     slots: ShmBox<[AtomicU64]>,
//! }
//!
//! struct State;
//!
//! #[derive(Open)]
//! struct StateView<'cx> {
//!     slots: &'cx [AtomicU64],
//! }
//!
//! impl Object for State {
//!     const TYPE: &'static str = "state";
//!     type Config = StateConfig;
//!     type Prepared<'p> = StateViewPrepared<'p>;
//!
//!     fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<StateViewPrepared<'p>, Refusal> {
//!         Ok(StateViewPrepared { slots: cx.config().slots.resolve(cx) })
//!     }
//! }
//!
//! #[derive(ShmLayout)]
//! #[repr(C)]
//! struct Config {
//!     state: ObjectLink<State>,
//! }
//!
//! fn touch<'id, M>(cx: &mut Cx<'id, M>)
//! where
//!     M: Module<Config = Config, Prepared<'id> = ObjectRef<'id, State>>,
//! {
//!     let (_, state, _) = cx.split();
//!     if let Some(slot) = state.slots.first() {
//!         slot.fetch_add(state.slots.len() as u64, Ordering::Relaxed);
//!     }
//! }
//! ```
//!
//! A slice of entries that each link an object, by an [`ObjectLink`] or a
//! field [`AsObjectLink`] names, is one [`ObjectSlice`] the prepare step
//! makes, which the call opens to [`ObjectsMut`]: each object's configuration
//! and opened value, by index, in turn or in two parts.

#![no_std]
#![forbid(unsafe_code)]

pub mod layout;

/// Packet header views, the `yanet-packet` crate.
pub use yanet_packet as packet;
pub use yanet_packet::IpHeader;
pub use yanet_sdk_derive::{Open, ShmLayout, Storage};
pub use yanet_shm::{
    index::{HashIndexKey, HashIndexRef},
    mutex::{Mutex, MutexGuard},
    rel::ShmBox,
    resolve::{Graph, Resolve},
    shm::{AddressFree, ShmLayout},
};
pub use yanet_sys::{
    classify::{
        BURST, Decode, DecodeRef, DeviceAttr, Join, JoinRef, LineAttr, Net4Attr, Net4Ref, Net6Attr, Net6Ref, Node,
        NodeRef, PortAttr, Rule, Rules, RulesRef, results_min,
    },
    common::{
        index::HashIndex,
        lpm::{Lpm4, Lpm6, LpmKey, LpmRef},
    },
    dp::{
        AsObjectLink, Batch, BoundCounter, BoundTaggedCounters, CommitCx, Counter, CounterLayout, CounterRef, Cx,
        Device, DeviceRef, Gauge, Lend, Module, ModuleConfig, ModuleCx, Object, ObjectCommitCx, ObjectConfig,
        ObjectCounter, ObjectLink, ObjectRef, ObjectSlice, ObjectsMut, Open, OuterDscp, Packet, PacketMeta, PacketView,
        ParseError, PerWorker, PhysicalPort, PrepareCx, Record, RecordOf, Refusal, ResizeError, Rss, Storage,
        TaggedCounter, TaggedCounters, TaggedCountersRef, Traffic, TunnelError, VSlice, Verdict, WorkerSlice,
        WorkerSlot,
    },
};

/// Everything a module crate usually imports.
pub mod prelude {
    pub use crate::{
        Batch, BoundCounter, Counter, CounterRef, Cx, Device, Module, Open, Packet, PerWorker, PrepareCx, Refusal,
        ShmBox, ShmLayout, Storage, Traffic, VSlice, Verdict, WorkerSlice, WorkerSlot,
    };
}

/// Paths the derive expands to; not part of the API.
#[doc(hidden)]
pub mod __private {
    pub use yanet_shm::shm::{AddressFree, MAX_ALIGN, ShmLayout};
    pub use yanet_sys::dp::{ObjectRef, Open, Record, View};
}

/// Doc tests that pin what a configuration refuses, with the compile error
/// each refusal produces, and the accepted twin of each.
#[cfg(doctest)]
mod doctests {
    /// A per-worker slot holds plain values only: a slot owning a block is
    /// not `Copy`, so a configuration with one does not build.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{PerWorker, ShmBox, ShmLayout};
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     edges: PerWorker<ShmBox<[u64]>>,
    /// }
    /// ```
    struct PerWorkerEdgeRefused;

    /// A per-worker slot of plain values builds, the accepted twin of the
    /// refusal above.
    ///
    /// ```
    /// use yanet_sdk::{PerWorker, ShmLayout};
    /// #[derive(Clone, Copy, ShmLayout)]
    /// #[repr(C)]
    /// struct Budget {
    ///     tokens: u64,
    ///     last: u64,
    /// }
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     budgets: PerWorker<Budget>,
    /// }
    /// ```
    struct PerWorkerPlainAccepted;

    /// A per-worker region holds plain values only, as a slot does.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{PerWorker, ShmBox, ShmLayout};
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     edges: PerWorker<[ShmBox<[u64]>]>,
    /// }
    /// ```
    struct PerWorkerRegionEdgeRefused;

    /// A per-worker run of values must reject owned edges too, even though
    /// its descriptor stores only offsets.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{PerWorker, ShmBox, ShmLayout, VSlice};
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     edges: PerWorker<VSlice<ShmBox<[u64]>>>,
    /// }
    /// ```
    struct PerWorkerVSliceEdgeRefused;

    /// A shared run of values refuses owned edges, also those inside a struct:
    /// an edge names its block relative to its own address, which the range
    /// changes.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{ShmBox, ShmLayout, VSlice};
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Row {
    ///     cells: ShmBox<[u64]>,
    /// }
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     rows: VSlice<Row>,
    /// }
    /// ```
    struct SharedVSliceEdgeRefused;

    /// A shared run accepts state that workers change together, atomics and
    /// mutexes, inside structs, enums and generic types too.
    ///
    /// ```
    /// #![forbid(unsafe_code)]
    /// use core::sync::atomic::AtomicU32;
    ///
    /// use yanet_sdk::{AddressFree, Mutex, PrepareCx, Refusal, ShmLayout, VSlice};
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Owner {
    ///     Free,
    ///     Worker { index: AtomicU32 },
    /// }
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Row<T> {
    ///     lock: AtomicU32,
    ///     owner: Owner,
    ///     words: [T; 4],
    /// }
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     rows: VSlice<Row<AtomicU32>>,
    ///     totals: VSlice<Mutex<[u64; 2]>>,
    /// }
    /// fn open<'p>(config: &'p Config, cx: &impl PrepareCx<'p>) -> Result<(), Refusal> {
    ///     let _: &'p [Row<AtomicU32>] = config.rows.resolve(cx)?;
    ///     let _: &'p [Mutex<[u64; 2]>] = config.totals.resolve(cx)?;
    ///     Ok(())
    /// }
    /// fn generic<'p, T>(
    ///     rows: &'p VSlice<Row<T>>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<&'p [Row<T>], Refusal>
    /// where
    ///     T: AddressFree + Sync,
    /// {
    ///     rows.resolve(cx)
    /// }
    /// ```
    struct SharedVSliceAtomicsAccepted;

    /// A per-worker region accepts plain values.
    ///
    /// ```
    /// use yanet_sdk::{PerWorker, ShmLayout};
    /// #[derive(Clone, Copy, ShmLayout)]
    /// #[repr(C)]
    /// struct Bucket {
    ///     key: u64,
    ///     seen: u64,
    /// }
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     buckets: PerWorker<[Bucket]>,
    /// }
    /// ```
    struct PerWorkerRegionPlainAccepted;

    /// A helper can infer the payload from a single field, without bounds
    /// on the enclosing type or an expected return type at the call site.
    ///
    /// ```
    /// use yanet_sdk::prelude::*;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct State<T> {
    ///     slot: PerWorker<T>,
    ///     fixed: PerWorker<[T; 17]>,
    ///     region: PerWorker<[T]>,
    ///     run: PerWorker<VSlice<T>>,
    /// }
    ///
    /// fn stride<T: Copy + ShmLayout>(_: &PerWorker<T>) -> usize {
    ///     PerWorker::<T>::STRIDE
    /// }
    ///
    /// fn prepare<'p>(state: &'p State<u64>, cx: &impl PrepareCx<'p>) {
    ///     let _ = stride(&state.slot);
    ///     let _ = stride(&state.fixed);
    ///     let _: Result<WorkerSlot<'p, u64>, Refusal> = state.slot.handle(cx);
    ///     let _: Result<WorkerSlot<'p, [u64; 17]>, Refusal> = state.fixed.handle(cx);
    ///     let _: WorkerSlice<'p, u64> = state.region.handle(cx);
    ///     let _: Result<WorkerSlice<'p, u64>, Refusal> = state.run.handle(cx);
    /// }
    ///
    /// assert_eq!(128, PerWorker::<u64>::STRIDE);
    /// assert_eq!(256, PerWorker::<[u64; 17]>::STRIDE);
    ///
    /// fn publish<T: ShmLayout + Sync>() {}
    /// let _: Option<State<String>> = None;
    /// publish::<State<u64>>();
    /// ```
    struct PerWorkerInferred;

    /// A caller's replacement alignment limit cannot admit over-aligned
    /// storage.
    ///
    /// ```compile_fail,E0080
    /// #![forbid(unsafe_code)]
    /// extern crate self as yanet_sdk;
    /// extern crate yanet_sdk as sdk_real;
    /// pub mod __private {
    ///     pub use sdk_real::__private::*;
    ///     pub const MAX_ALIGN: usize = 128;
    /// }
    /// #[derive(sdk_real::ShmLayout)]
    /// #[repr(C, align(128))]
    /// struct Wide {
    ///     words: [u64; 16],
    /// }
    /// fn main() {}
    /// ```
    struct CallerAlignmentLimitRefused;

    /// Caller aliases cannot replace the checks applied to valid storage.
    ///
    /// ```
    /// #![forbid(unsafe_code)]
    /// extern crate core as core_real;
    /// extern crate self as core;
    /// extern crate self as yanet_sdk;
    /// extern crate yanet_sdk as sdk_real;
    /// pub use core_real::*;
    /// pub mod mem {
    ///     pub use core_real::mem::*;
    ///     pub const fn align_of<T>() -> usize {
    ///         128
    ///     }
    /// }
    /// pub mod __private {
    ///     pub use sdk_real::__private::*;
    ///     pub const MAX_ALIGN: usize = 0;
    /// }
    /// #[derive(sdk_real::ShmLayout)]
    /// #[repr(C, align(64))]
    /// struct Wide {
    ///     words: [u64; 8],
    /// }
    /// fn main() {}
    /// ```
    struct CallerAliasesKeepValidAlignment;
}
