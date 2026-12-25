//! Derive macros of the Rust module SDK.
//!
//! The derive is the only implementation of the `unsafe` layout trait a module
//! crate has; its expansion is audited by review, since `forbid(unsafe_code)`
//! in a module crate does not see macro output. SDK and core paths bind
//! explicitly to external crates so caller aliases cannot replace trusted
//! checks or helpers. Use it through the `yanet-sdk` crate.

#![forbid(unsafe_code)]

mod open;
mod shm_layout;

use proc_macro::TokenStream;
use syn::{DeriveInput, parse_macro_input};

/// Derives `ShmLayout` for a shared-memory struct or enum.
///
/// Accepts a `#[repr(C)]` struct with named fields (an alignment up to 64
/// may be added), every field of which is `ShmLayout`, with no drop glue.
/// Padding is never read as data.
///
/// Accepts a `#[repr(C)]` enum too, its tag's integer optionally named, as
/// `#[repr(C, u8)]`: each variant with named fields or none, every field
/// `ShmLayout`, with no drop glue. One variant's tag must be 0, so
/// zeroed memory holds a value. Its tag is the one part of a shared-memory
/// type not valid for every bit pattern: its producers write only the
/// variants' tags, as the methods of its Go view do.
///
/// A fieldless enum may instead name its tag's integer alone, as
/// `#[repr(u8)]`, which makes the enum that integer: the compiler refuses `C`
/// beside an integer on a fieldless enum, and `#[repr(C)]` alone gives it the
/// size of a C `int`.
///
/// ```
/// use yanet_sdk::ShmLayout;
///
/// #[derive(ShmLayout)]
/// #[repr(u8)]
/// enum Fin {
///     NotReceived,
///     Received,
/// }
///
/// assert_eq!(size_of::<Fin>(), 1);
/// ```
///
/// Enums may take type parameters, but no const parameters or lifetimes.
///
/// ```
/// use yanet_sdk::ShmLayout;
///
/// #[derive(ShmLayout)]
/// #[repr(C, u8)]
/// enum Limit {
///     Off,
///     Rate { pps: u64, burst: u32 },
/// }
/// ```
///
/// A struct may take type and const parameters, but no lifetime.
///
/// For both structs and enums, the complete type must be `'static` and each
/// field must implement `ShmLayout`. These bounds apply to the generated
/// implementation, not the declaration. A type argument used only to identify
/// an external key needs no shared representation of its own.
///
/// The type is `AddressFree` too when every field is, so a `VSlice` of it
/// resolves to a shared slice. A field that holds a relative pointer, such as a
/// `ShmBox`, leaves the type without that trait.
///
/// ```
/// use yanet_sdk::{ShmBox, ShmLayout};
///
/// #[derive(ShmLayout)]
/// #[repr(C)]
/// struct Table<T, const N: usize> {
///     slots: ShmBox<[T]>,
///     heads: [u32; N],
/// }
///
/// fn is_layout<T: ShmLayout>() {}
/// is_layout::<Table<u64, 4>>();
/// ```
///
/// ```
/// #![forbid(unsafe_code)]
///
/// use yanet_sdk::{ShmBox, ShmLayout};
///
/// #[derive(ShmLayout)]
/// #[repr(C)]
/// struct Item {
///     value: u64,
/// }
///
/// #[derive(ShmLayout)]
/// #[repr(C)]
/// struct Config {
///     first: ShmBox<Item>,
///     flags: u32,
///     // Reserved bytes remain explicit when they are part of an ABI.
///     pad: u32,
/// }
/// ```
#[proc_macro_derive(ShmLayout)]
pub fn derive_shm_layout(input: TokenStream) -> TokenStream {
    let input = parse_macro_input!(input as DeriveInput);
    shm_layout::expand(&input)
        .unwrap_or_else(syn::Error::into_compile_error)
        .into()
}

/// Derives `Open` for a view: the struct a module's handler, or an object's
/// linking modules, work with for one call, with one lifetime, that of the
/// call.
///
/// Generates `<Name>Prepared`, which the prepare step makes and the context
/// keeps, and what `Cx::split` opens it to. Each field is kept as its type
/// says: a field naming the call's lifetime by what opens to it, `&'cx mut T`
/// as the worker's slot, `&'cx mut [T]` as the handle of its values, a bound
/// counter as the counter's handle,
/// `ObjectsMut<'cx, O, E>` as the `ObjectSlice` of the objects a slice of links
/// names, `Lend<&'cx T>` as the `Lend<T>` that keeps the value, `&'cx T` as
/// itself, and `Option`, an array or another view part by part; a field marked
/// `#[object(O)]` as a handle on the linked object `O`, whose own view it opens
/// to, or, for an `Option` of that view, as an optional handle; any other field
/// as it is, copied at each call. A view of copied values only names the call's
/// lifetime in a `PhantomData<&'cx ()>` field. The view lends each handle's
/// memory once: a value two of whose handles lend one block refuses the
/// generation with `EINVAL`, which the publisher reports with the module or
/// object and the worker.
///
/// ```
/// use yanet_sdk::{
///     Batch, BoundCounter, CommitCx, Counter, Cx, Module, Open, PerWorker, Refusal, ShmLayout,
///     Verdict,
/// };
///
/// #[derive(ShmLayout)]
/// #[repr(C)]
/// pub struct Config {
///     pub limit: u64,
///     pub seen: PerWorker<u64>,
///     pub hits: Counter,
/// }
///
/// #[derive(Open)]
/// pub struct View<'cx> {
///     limit: u64,
///     seen: &'cx mut u64,
///     hits: BoundCounter<'cx>,
/// }
///
/// pub struct Mine;
///
/// impl Module for Mine {
///     const NAME: &'static str = "mine";
///     type Config = Config;
///     type Prepared<'p> = ViewPrepared<'p>;
///
///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
///         let (_, view, _) = cx.split();
///         batch.dispatch(|_| {
///             view.hits.add(1);
///             if *view.seen < view.limit {
///                 *view.seen += 1;
///                 Verdict::Pass
///             } else {
///                 Verdict::Drop
///             }
///         });
///     }
///
///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
///         let config = cx.config();
///         Ok(ViewPrepared {
///             limit: config.limit,
///             seen: config.seen.handle(cx)?,
///             hits: config.hits.resolve(cx),
///         })
///     }
/// }
/// ```
///
/// A domain type of the module's own, generic or not, mixing values and
/// worker state, is a view of its own, nested in another. The view and its
/// prepared type need no added trait bounds on their declarations. Mutable
/// reference and slice payloads require `Copy + ShmLayout`, inferred
/// recursively through `Option`, arrays and tuples. The record that
/// `derive(Storage)` generates requires `Copy + AddressFree` of a slice's
/// values, since the dataplane may map them at a second address. Shared
/// references impose no `Copy` requirement on their referents. Copied fields
/// require `Copy`. These bounds apply only to the generated `Open`
/// implementation.
///
/// For nested generic views or type aliases, add a struct attribute such as
/// `#[open(bound(T: Copy + ShmLayout, U: Copy))]`. Its predicates extend only
/// the generated `Open` implementation, not either declaration or the view's
/// mapping to its prepared type. Bounds on the original declaration remain
/// unchanged. Requirements are not inferred through unknown nested types or
/// `PhantomData`.
///
/// For a slice alias, alias the whole reference, such as
/// `type Cells<'cx, T> = &'cx mut [T]`, and supply its element bounds
/// explicitly. An alias of the slice alone, `type Cells<T> = [T]`, used as
/// `&'cx mut Cells<T>`, is not recognized as a slice by the derive. It instead
/// infers `Cells<T>: Copy + ShmLayout`, which a slice cannot satisfy.
/// `#[open(bound(...))]` adds predicates rather than replacing inferred ones.
/// Spell out `&'cx mut [T]` or alias the whole reference in this case.
///
/// ```
/// use yanet_sdk::{Open, ShmLayout};
///
/// #[derive(Open)]
/// pub struct Slab<'cx, T> {
///     capacity: u32,
///     free: &'cx mut u32,
///     items: &'cx mut [T],
/// }
///
/// impl<T: Copy + ShmLayout> Slab<'_, T> {
///     pub fn take(&mut self) -> Option<&mut T> {
///         if *self.free >= self.capacity {
///             return None;
///         }
///         let item = self.items.get_mut(*self.free as usize)?;
///         *self.free += 1;
///         Some(item)
///     }
/// }
///
/// #[derive(Open)]
/// pub struct View<'cx> {
///     sessions: Slab<'cx, u64>,
/// }
/// ```
#[proc_macro_derive(Open, attributes(object, open))]
pub fn derive_open(input: TokenStream) -> TokenStream {
    let input = parse_macro_input!(input as DeriveInput);
    open::expand(&input, open::Derive::Open)
        .unwrap_or_else(syn::Error::into_compile_error)
        .into()
}

/// Derives the record of a component, what each of its fields borrows
/// without placement, and the component's preparation and opening.
///
/// For `Pool<'a, T>` this generates the record `PoolStorage<T>` and the same
/// `PoolPrepared<'p, T>` as `#[derive(Open)]`. The record stores each field by
/// what it borrows for the loan `'a`: `&'a mut T` a `T` and `&'a mut [T]` a
/// `VSlice<T>` descriptor, whose values lie in one block or in several the
/// dataplane maps into one range. A field that
/// is a component stores the component's record, `RecordOf<C<'static, ..>>`,
/// named through the `Storage` trait, so components nest and aliases work. A
/// field without the loan, such as a limit, stores its value, which
/// preparation copies: it must be `Copy + ShmLayout`, and each opening gets
/// its own copy, whose changes do not persist.
///
/// A record has no placement. A parent places it, as a configuration places
/// `PerWorker<PoolStorage<T>>`, one whole record per worker, whose `handle`
/// prepares the worker's record to `PoolPrepared<'p, T>`. Preparation reads
/// only the record's descriptors and copied values, so a later generation
/// prepares it while an earlier one writes the values it borrows. It refuses
/// the generation with `EINVAL` when a descriptor's blocks do not hold its
/// values or the values have no address. A record
/// placed without such a wrapper has no safe handle. Use `Open` alone for
/// views with inputs supplied separately, such as links, counters or call
/// parameters.
///
/// The struct must have named fields and one lifetime, the loan, and must be
/// covariant in it. Its declaration takes no bounds but `?Sized`. Bounds go on
/// impls: the algorithm's on its own, and those of the generated ones in
/// `#[open(bound(..))]`, as for `Open`, which a component nesting generic
/// components needs. A field must not name `Self`, and the component must not
/// implement `Drop`. Component code needs no `unsafe`, and its methods run
/// over host borrows as they do in a worker.
///
/// ```
/// #![forbid(unsafe_code)]
/// use yanet_sdk::{
///     AddressFree, Batch, CommitCx, Cx, Module, PerWorker, Refusal, ShmLayout, Storage, Verdict,
/// };
///
/// #[derive(Clone, Copy, Default, ShmLayout)]
/// #[repr(C)]
/// pub struct Header {
///     len: u64,
/// }
///
/// #[derive(Storage)]
/// pub struct Slab<'a, T> {
///     header: &'a mut Header,
///     slots: &'a mut [T],
/// }
///
/// impl<T> Slab<'_, T> {
///     pub fn push(&mut self, value: T) -> Result<(), T> {
///         let Some(slot) = self.slots.get_mut(self.header.len as usize) else {
///             return Err(value);
///         };
///         *slot = value;
///         self.header.len += 1;
///         Ok(())
///     }
/// }
///
/// #[derive(Storage)]
/// #[open(bound(T: Copy + AddressFree))]
/// pub struct Pair<'a, T> {
///     left: Slab<'a, T>,
///     right: Slab<'a, T>,
///     limit: u32,
/// }
///
/// #[derive(ShmLayout)]
/// #[repr(C)]
/// pub struct Config {
///     pairs: PerWorker<PairStorage<u64>>,
/// }
///
/// struct Mine;
///
/// impl Module for Mine {
///     const NAME: &'static str = "mine";
///     type Config = Config;
///     type Prepared<'p> = PairPrepared<'p, u64>;
///
///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
///         let (_, mut pair, _) = cx.split();
///         batch.dispatch(|packet| {
///             let value = u64::from(packet.data()[0]);
///             let slab = if value < u64::from(pair.limit) {
///                 &mut pair.left
///             } else {
///                 &mut pair.right
///             };
///             let _ = slab.push(value);
///             Verdict::Pass
///         });
///     }
///
///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<PairPrepared<'p, u64>, Refusal> {
///         cx.config().pairs.handle(cx)
///     }
/// }
///
/// // The same component over host memory, with values of the host.
/// let mut header = Header::default();
/// let mut values = [String::new(), String::new()];
/// let mut slab = Slab {
///     header: &mut header,
///     slots: &mut values,
/// };
/// slab.push(String::from("first")).unwrap();
/// assert_eq!(1, header.len);
/// assert_eq!("first", values[0]);
/// ```
#[proc_macro_derive(Storage, attributes(object, open))]
pub fn derive_storage(input: TokenStream) -> TokenStream {
    let input = parse_macro_input!(input as DeriveInput);
    open::expand(&input, open::Derive::Storage)
        .unwrap_or_else(syn::Error::into_compile_error)
        .into()
}

/// Doc tests that pin what the derive refuses, with the compile error each
/// refusal produces, and the accepted twin of each.
#[cfg(doctest)]
mod doctests {
    /// A borrowed fixed array is stored whole, and a borrowed slice by a
    /// descriptor of its values.
    ///
    /// ```
    /// use yanet_sdk::prelude::*;
    /// #[derive(Storage)]
    /// pub struct Buffer<'a, T, const N: usize> {
    ///     pub fixed: &'a mut [T; N],
    ///     pub region: &'a mut [T],
    /// }
    /// fn fields<T, const N: usize>(b: &BufferStorage<T, N>) {
    ///     let _: &[T; N] = &b.fixed;
    ///     let _: &VSlice<T> = &b.region;
    /// }
    /// assert_eq!(56, size_of::<BufferStorage<u32, 4>>());
    /// ```
    struct WorkerArrayAndRegion;

    /// The limit is copied. The marker identifies an external key without
    /// requiring its representation in shared memory. `?Sized` and defaults
    /// pass through to the record.
    ///
    /// ```
    /// #![forbid(unsafe_code)]
    /// use core::marker::PhantomData;
    ///
    /// use yanet_sdk::{Open, PerWorker, PrepareCx, Refusal, ShmLayout, Storage};
    ///
    /// type Identity<K> = PhantomData<fn() -> K>;
    /// #[derive(Storage)]
    /// struct Budget<'a, K: ?Sized, L = u64> {
    ///     limit: L,
    ///     used: &'a mut u64,
    ///     key: Identity<K>,
    /// }
    /// fn limits<L>(b: &BudgetStorage<str, L>, p: &BudgetPrepared<'_, str, L>) {
    ///     let _: (&L, &L) = (&b.limit, &p.limit);
    /// }
    /// fn prepare<'p>(
    ///     b: &'p PerWorker<BudgetStorage<str>>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<BudgetPrepared<'p, str, u64>, Refusal> {
    ///     b.handle(cx)
    /// }
    /// assert_eq!(0, core::mem::offset_of!(BudgetStorage<str>, limit));
    /// fn shared<T: ShmLayout + Sync>() {}
    /// shared::<BudgetStorage<[u8]>>();
    /// shared::<BudgetStorage<*mut ()>>();
    /// fn opens<T: Open + Send>() {}
    /// opens::<BudgetPrepared<'_, *mut (), bool>>();
    /// ```
    struct InlineLimitAndKey;

    /// A copyable host-only value cannot be copied from a record, so a
    /// configuration placing one does not build.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{PerWorker, ShmLayout, Storage};
    /// #[derive(Storage)]
    /// struct Budget<'a, L> {
    ///     used: &'a mut u64,
    ///     limit: L,
    /// }
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     budgets: PerWorker<BudgetStorage<bool>>,
    /// }
    /// ```
    struct InlineHostValueRefused;

    /// A shared layout alone does not permit copying an address-relative edge.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{PerWorker, ShmBox, ShmLayout, Storage};
    /// #[derive(Storage)]
    /// struct Table<'a, T> {
    ///     used: &'a mut u64,
    ///     data: T,
    /// }
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     tables: PerWorker<TableStorage<ShmBox<u64>>>,
    /// }
    /// ```
    struct InlineOwnerRefused;

    /// Copied values of a shared layout are accepted, the twin of the two
    /// refusals above.
    ///
    /// ```
    /// use yanet_sdk::{PerWorker, ShmLayout, Storage};
    /// #[derive(Storage)]
    /// struct Table<'a, T> {
    ///     used: &'a mut u64,
    ///     data: T,
    /// }
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     tables: PerWorker<TableStorage<u32>>,
    /// }
    /// ```
    struct InlineValueAccepted;

    /// A shared borrow stores nothing a worker owns.
    ///
    /// ```compile_fail
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Secret<'a> {
    ///     key: &'a u64,
    /// }
    /// ```
    struct SharedBorrowRefused;

    /// A mutable borrow is accepted, the twin of the refusal above.
    ///
    /// ```
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Secret<'a> {
    ///     key: &'a mut u64,
    /// }
    /// let _: SecretStorage = SecretStorage { key: 7 };
    /// ```
    struct MutableBorrowAccepted;

    /// A slice cannot contain owning edges, even if they have a shared layout.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{ShmBox, ShmLayout, Storage};
    /// #[derive(Storage)]
    /// struct Pool<'a, T> {
    ///     items: &'a mut [T],
    /// }
    /// fn publish<T: ShmLayout>() {}
    /// publish::<PoolStorage<ShmBox<u64>>>();
    /// ```
    struct WorkerOwnerRefused;

    /// A copyable host value need not have a shared layout, and a record of
    /// it has no handle.
    ///
    /// ```compile_fail,E0599
    /// use yanet_sdk::{PerWorker, PrepareCx, Storage};
    /// #[derive(Storage)]
    /// struct Flag<'a, T> {
    ///     value: &'a mut T,
    /// }
    /// fn prepare<'p>(flags: &'p PerWorker<FlagStorage<bool>>, cx: &impl PrepareCx<'p>) {
    ///     let _ = flags.handle(cx);
    /// }
    /// ```
    struct HostOnlyPreparationRefused;

    /// A caller can name the context explicitly and borrow the placement of
    /// a non-generic record for exactly the preparation lifetime.
    ///
    /// ```
    /// use yanet_sdk::{PerWorker, PrepareCx, Refusal, Storage};
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn prepare<'p, P: PrepareCx<'p>>(
    ///     counts: &'p PerWorker<CountsStorage>,
    ///     cx: &P,
    /// ) -> Result<CountsPrepared<'p>, Refusal> {
    ///     counts.handle(cx)
    /// }
    /// ```
    struct StorageLoanAccepted;

    /// The borrow of the placement must cover the prepared handles.
    ///
    /// ```compile_fail,E0621
    /// use yanet_sdk::{PerWorker, PrepareCx, Refusal, Storage};
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn escape<'p>(
    ///     counts: &PerWorker<CountsStorage>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<CountsPrepared<'p>, Refusal> {
    ///     counts.handle(cx)
    /// }
    /// ```
    struct ShortStorageLoanRefused;

    /// Components nest: a parent stores its children's records, prepares
    /// them at their own addresses and opens them with it, generic or not,
    /// without `unsafe`. A record over borrowed host values is a type, though
    /// no shared memory holds one.
    ///
    /// ```
    /// #![forbid(unsafe_code)]
    /// use yanet_sdk::{
    ///     AddressFree, Open, PerWorker, PrepareCx, RecordOf, Refusal, ShmLayout, Storage, VSlice,
    /// };
    ///
    /// #[derive(Storage)]
    /// struct Child<'a, T> {
    ///     slot: &'a mut T,
    ///     values: &'a mut [T],
    /// }
    ///
    /// type Alias<'a, T> = Child<'a, T>;
    ///
    /// #[derive(Storage)]
    /// #[open(bound(T: Copy + AddressFree))]
    /// struct Parent<'a, T> {
    ///     first: Child<'a, T>,
    ///     second: Alias<'a, T>,
    ///     tail: &'a mut [T],
    ///     limit: u32,
    /// }
    ///
    /// #[derive(Storage)]
    /// struct Root<'a> {
    ///     parent: Parent<'a, u64>,
    /// }
    ///
    /// fn fields<T>(parent: &ParentStorage<T>) {
    ///     let _: &ChildStorage<T> = &parent.first;
    ///     let _: &ChildStorage<T> = &parent.second;
    ///     let _: &VSlice<T> = &parent.tail;
    ///     let _: &u32 = &parent.limit;
    /// }
    ///
    /// fn named(parent: &ParentStorage<u64>) -> &RecordOf<Child<'static, u64>> {
    ///     &parent.second
    /// }
    ///
    /// fn prepare<'p, T: Copy + AddressFree>(
    ///     parents: &'p PerWorker<ParentStorage<T>>,
    ///     roots: &'p PerWorker<RootStorage>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<(ParentPrepared<'p, T>, RootPrepared<'p>), Refusal> {
    ///     Ok((parents.handle(cx)?, roots.handle(cx)?))
    /// }
    ///
    /// fn host<'s>(text: &'s str) -> usize {
    ///     let record: Option<ParentStorage<&'s str>> = None;
    ///     record.map_or(text.len(), |record| record.limit as usize)
    /// }
    ///
    /// fn shared<T: ShmLayout + Sync>() {}
    /// fn opens<T: Open + Send>() {}
    /// shared::<RootStorage>();
    /// opens::<RootPrepared<'static>>();
    /// assert_eq!(2, host("ok"));
    /// ```
    struct NestedComponentsAccepted;

    /// A generic parent states the bounds its generic children's records
    /// need in its own `#[open(bound(..))]`. Without them, the first error
    /// points at the child's field, the twin of the parent above.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{ShmLayout, Storage};
    ///
    /// #[derive(Storage)]
    /// #[open(bound(T: Copy + ShmLayout))]
    /// struct Child<'a, T> {
    ///     slot: &'a mut T,
    /// }
    ///
    /// #[derive(Storage)]
    /// struct Parent<'a, T> {
    ///     child: Child<'a, T>,
    /// }
    /// ```
    struct UnboundedChildRefused;

    /// A field the record cannot store, neither a borrow of the loan, a
    /// component nor a value without the loan, is refused at the field with
    /// the SDK's message.
    ///
    /// ```compile_fail,E0277
    /// use core::cell::Cell;
    ///
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: Cell<&'a mut u64>,
    /// }
    /// ```
    struct UnstorableFieldRefused;

    /// The borrow itself is stored, the twin of the refusal above.
    ///
    /// ```
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// ```
    struct StorableFieldAccepted;

    /// A borrow of a component stores nothing: a parent holds the component
    /// itself.
    ///
    /// ```compile_fail
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Child<'a> {
    ///     slot: &'a mut u64,
    /// }
    /// #[derive(Storage)]
    /// struct Parent<'a> {
    ///     child: &'a mut Child<'a>,
    /// }
    /// ```
    struct ComponentBorrowRefused;

    /// The component held by value is accepted, the twin of the refusal
    /// above.
    ///
    /// ```
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Child<'a> {
    ///     slot: &'a mut u64,
    /// }
    /// #[derive(Storage)]
    /// struct Parent<'a> {
    ///     child: Child<'a>,
    /// }
    /// ```
    struct ComponentByValueAccepted;

    /// A component links no object: a view linking one derives `Open`.
    ///
    /// ```compile_fail
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    ///     #[object(u64)]
    ///     linked: &'a u64,
    /// }
    /// ```
    struct ObjectFieldRefused;

    /// A bound in a where clause of the declaration is refused.
    ///
    /// ```compile_fail
    /// use yanet_sdk::{AddressFree, Storage};
    /// #[derive(Storage)]
    /// struct Pool<'a, T>
    /// where
    ///     T: Copy + AddressFree,
    /// {
    ///     items: &'a mut [T],
    /// }
    /// ```
    struct WhereBoundRefused;

    /// A bound on a parameter of the declaration is refused.
    ///
    /// ```compile_fail
    /// use yanet_sdk::{AddressFree, Storage};
    /// #[derive(Storage)]
    /// struct Pool<'a, T: Copy + AddressFree> {
    ///     items: &'a mut [T],
    /// }
    /// ```
    struct ParamBoundRefused;

    /// An outlives bound is refused too, even one a macro provides with its
    /// fields.
    ///
    /// ```compile_fail
    /// use yanet_sdk::Storage;
    /// macro_rules! component {
    ///     ($slot:ty, $region:ty) => {
    ///         #[derive(Storage)]
    ///         struct Pair<'a, T: 'a, U> {
    ///             first: $slot,
    ///             rest: &'a mut $region,
    ///         }
    ///     };
    /// }
    /// component!(&'a mut T, [U]);
    /// ```
    struct OutlivesBoundRefused;

    /// The same component without declaration bounds is accepted, with the
    /// bounds of its generated impls in `#[open(bound(..))]` and the fields a
    /// macro provides: the twin of the three refusals above.
    ///
    /// ```
    /// use yanet_sdk::{PerWorker, PrepareCx, Refusal, ShmLayout, Storage};
    /// macro_rules! component {
    ///     ($slot:ty, $region:ty) => {
    ///         #[derive(Storage)]
    ///         #[open(bound(T: Copy + ShmLayout, U: Copy + ShmLayout))]
    ///         struct Pair<'a, T, U> {
    ///             first: $slot,
    ///             rest: &'a mut $region,
    ///         }
    ///     };
    /// }
    /// component!(&'a mut T, [U]);
    /// fn fields<T, U>(p: &PairStorage<T, U>) {
    ///     let _: (&T, &yanet_sdk::VSlice<U>) = (&p.first, &p.rest);
    /// }
    /// fn prepare<'p>(
    ///     p: &'p PerWorker<PairStorage<u32, u64>>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<PairPrepared<'p, u32, u64>, Refusal> {
    ///     p.handle(cx)
    /// }
    /// ```
    struct OpenBoundAccepted;

    /// A where clause relaxing `Sized` alone is accepted, as `?Sized` on the
    /// parameter is.
    ///
    /// ```
    /// use core::marker::PhantomData;
    ///
    /// use yanet_sdk::{PerWorker, PrepareCx, Refusal, Storage};
    /// #[derive(Storage)]
    /// struct Budget<'a, K>
    /// where
    ///     K: ?Sized,
    /// {
    ///     used: &'a mut u64,
    ///     key: PhantomData<fn() -> K>,
    /// }
    /// fn prepare<'p>(
    ///     b: &'p PerWorker<BudgetStorage<str>>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<BudgetPrepared<'p, str>, Refusal> {
    ///     b.handle(cx)
    /// }
    /// ```
    struct RelaxedWhereAccepted;

    /// Fields of aliases store what the aliased borrows store. A bound of
    /// `#[open(bound(..))]` naming the loan holds for every loan in the
    /// record's implementation.
    ///
    /// ```
    /// #![forbid(unsafe_code)]
    /// use yanet_sdk::{AddressFree, PerWorker, PrepareCx, Refusal, Storage, VSlice};
    ///
    /// type Slot<'a, T> = &'a mut T;
    /// type Cells<'a, T> = &'a mut [T];
    ///
    /// #[derive(Storage)]
    /// #[open(bound(T: Copy + AddressFree, Cells<'a, T>: Send))]
    /// struct Pool<'a, T> {
    ///     slot: Slot<'a, T>,
    ///     cells: Cells<'a, T>,
    /// }
    ///
    /// fn fields<T>(pool: &PoolStorage<T>) {
    ///     let _: (&T, &VSlice<T>) = (&pool.slot, &pool.cells);
    /// }
    ///
    /// fn prepare<'p, T: Copy + AddressFree + Send>(
    ///     pools: &'p PerWorker<PoolStorage<T>>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<PoolPrepared<'p, T>, Refusal> {
    ///     pools.handle(cx)
    /// }
    /// ```
    struct LoanBoundAccepted;

    /// A bound naming the loan quantifies no lifetimes of its own: the
    /// record's implementation states it for every loan, the twin of the
    /// component above.
    ///
    /// ```compile_fail
    /// use yanet_sdk::{AddressFree, Storage};
    ///
    /// type Cells<'a, T> = &'a mut [T];
    ///
    /// #[derive(Storage)]
    /// #[open(bound(T: Copy + AddressFree, for<'x> Cells<'a, T>: Send))]
    /// struct Pool<'a, T> {
    ///     cells: Cells<'a, T>,
    /// }
    /// ```
    struct QuantifiedLoanBoundRefused;

    /// A second lifetime is refused: a record has one loan.
    ///
    /// ```compile_fail
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Pair<'a, 'b> {
    ///     first: &'a mut u64,
    ///     second: &'b mut u64,
    /// }
    /// ```
    struct SecondLifetimeRefused;

    /// Both borrows of the one loan are accepted, the twin of the refusal
    /// above.
    ///
    /// ```
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Pair<'a> {
    ///     first: &'a mut u64,
    ///     second: &'a mut u64,
    /// }
    /// ```
    struct OneLifetimeAccepted;

    /// `Self` in a field type is refused: in the record it would name the
    /// record.
    ///
    /// ```compile_fail
    /// use core::marker::PhantomData;
    ///
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Marked<'a> {
    ///     total: &'a mut u64,
    ///     marker: PhantomData<fn() -> Self>,
    /// }
    /// ```
    struct SelfFieldRefused;

    /// An explicit type is accepted, the twin of the refusal above.
    ///
    /// ```
    /// use core::marker::PhantomData;
    ///
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Marked<'a> {
    ///     total: &'a mut u64,
    ///     marker: PhantomData<fn() -> Marked<'static>>,
    /// }
    /// ```
    struct ExplicitFieldAccepted;

    /// A component implementing `Drop` is refused: a view of an older
    /// generation never runs code past its call.
    ///
    /// ```compile_fail,E0119
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// impl Drop for Counts<'_> {
    ///     fn drop(&mut self) {
    ///         *self.total = 0;
    ///     }
    /// }
    /// ```
    struct ComponentDropRefused;

    /// A method doing the same is accepted, the twin of the refusal above.
    ///
    /// ```
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// impl Counts<'_> {
    ///     fn reset(&mut self) {
    ///         *self.total = 0;
    ///     }
    /// }
    /// ```
    struct ResetMethodAccepted;

    /// A live component is not `Clone`, as it borrows its values mutably.
    ///
    /// ```compile_fail,E0599
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn twice<'a>(counts: Counts<'a>) -> [Counts<'a>; 2] {
    ///     [counts.clone(), counts]
    /// }
    /// ```
    struct LiveCloneRefused;

    /// Nor is it `Copy`.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn copied<T: Copy>(_: T) {}
    /// fn copy(counts: Counts<'_>) {
    ///     copied(counts);
    /// }
    /// ```
    struct LiveCopyRefused;

    /// Moved once, or reborrowed, it is accepted: the twin of the two
    /// refusals above.
    ///
    /// ```
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn once(counts: Counts<'_>) -> [Counts<'_>; 1] {
    ///     [counts]
    /// }
    /// fn reborrow<'s>(counts: &'s mut Counts<'_>) -> Counts<'s> {
    ///     Counts { total: &mut *counts.total }
    /// }
    /// ```
    struct LiveMoveAccepted;

    /// A prepare step makes and keeps a component's handles but cannot open
    /// them.
    ///
    /// ```compile_fail,E0133
    /// use yanet_sdk::{Open, PerWorker, PrepareCx, Storage};
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn early<'p>(counts: &'p PerWorker<CountsStorage>, cx: &impl PrepareCx<'p>) {
    ///     let Ok(mut prepared) = counts.handle(cx) else {
    ///         return;
    ///     };
    ///     *prepared.open().total += 1;
    /// }
    /// ```
    struct OpenDuringPreparationRefused;

    /// It keeps them unopened, the twin of the refusal above.
    ///
    /// ```
    /// use yanet_sdk::{PerWorker, PrepareCx, Refusal, Storage};
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn early<'p>(
    ///     counts: &'p PerWorker<CountsStorage>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<CountsPrepared<'p>, Refusal> {
    ///     counts.handle(cx)
    /// }
    /// ```
    struct HandleDuringPreparationAccepted;

    /// A record is not the component: the algorithm takes the live value.
    ///
    /// ```compile_fail,E0308
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn bump(counts: &mut Counts<'_>) {
    ///     *counts.total += 1;
    /// }
    /// fn misplaced(record: &mut CountsStorage) {
    ///     bump(record);
    /// }
    /// ```
    struct RecordAsComponentRefused;

    /// The component borrowing the record's value is accepted, the twin of
    /// the refusal above.
    ///
    /// ```
    /// use yanet_sdk::Storage;
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn bump(counts: &mut Counts<'_>) {
    ///     *counts.total += 1;
    /// }
    /// let mut record = CountsStorage { total: 1 };
    /// bump(&mut Counts { total: &mut record.total });
    /// assert_eq!(2, record.total);
    /// ```
    struct ComponentOverRecordAccepted;

    /// A record placed without a wrapper has no handle a worker can make.
    ///
    /// ```compile_fail,E0599
    /// use yanet_sdk::{PrepareCx, Storage};
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn unplaced<'p>(counts: &'p CountsStorage, cx: &impl PrepareCx<'p>) {
    ///     let _ = counts.prepare(cx);
    /// }
    /// ```
    struct UnplacedRecordRefused;

    /// Nor does calling the trait's function without `unsafe`.
    ///
    /// ```compile_fail,E0133
    /// use yanet_sdk::{PrepareCx, Record, Storage};
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn unplaced<'p>(counts: &'p CountsStorage, cx: &impl PrepareCx<'p>) {
    ///     let _ = Record::prepare(counts, cx);
    /// }
    /// ```
    struct UnplacedRecordPrepareRefused;

    /// A record placed per worker has a handle, the twin of the two refusals
    /// above.
    ///
    /// ```
    /// use yanet_sdk::{PerWorker, PrepareCx, Refusal, Storage};
    /// #[derive(Storage)]
    /// struct Counts<'a> {
    ///     total: &'a mut u64,
    /// }
    /// fn placed<'p>(
    ///     counts: &'p PerWorker<CountsStorage>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<CountsPrepared<'p>, Refusal> {
    ///     counts.handle(cx)
    /// }
    /// ```
    struct PlacedRecordAccepted;

    /// A field that is not shared-memory data, such as `bool`, is refused.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     enabled: bool,
    /// }
    /// ```
    struct BoolFieldRefused;

    /// A number of the width the flag needs is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     enabled: u8,
    /// }
    /// ```
    struct U8FlagAccepted;

    /// A field kept as it is must copy out at each call: a value that does
    /// not is refused.
    ///
    /// ```compile_fail,E0277
    /// #[derive(yanet_sdk::Open)]
    /// struct View<'cx> {
    ///     hits: yanet_sdk::BoundCounter<'cx>,
    ///     total: core::sync::atomic::AtomicU64,
    /// }
    /// ```
    struct MovedFieldRefused;

    /// A reference to it is accepted, as is a value that copies, and the
    /// prepared value is `Send`, as a module's is.
    ///
    /// ```
    /// #[derive(yanet_sdk::Open)]
    /// struct View<'cx> {
    ///     hits: yanet_sdk::BoundCounter<'cx>,
    ///     total: &'cx core::sync::atomic::AtomicU64,
    ///     peer: core::net::Ipv4Addr,
    /// }
    /// fn prepared<T: Send>() {}
    /// prepared::<ViewPrepared<'static>>();
    /// ```
    struct ReferenceAndCopyAccepted;

    /// A lent value is accepted in an `Option` and an array, which keep it
    /// part by part, and opens to a reference to the value kept.
    ///
    /// ```
    /// use yanet_sdk::{Lend, Open};
    ///
    /// #[derive(Open)]
    /// struct View<'cx> {
    ///     maybe: Option<Lend<&'cx u64>>,
    ///     each: [Lend<&'cx u64>; 2],
    /// }
    ///
    /// let mut prepared = ViewPrepared {
    ///     maybe: Some(Lend(7)),
    ///     each: [Lend(8), Lend(9)],
    /// };
    /// // SAFETY: nothing else reaches the value, which lends no worker memory.
    /// let View { maybe, each: [first, second] } = unsafe { prepared.open() };
    /// assert_eq!((Some(7), 8, 9), (maybe.map(|lent| *lent), *first, *second));
    /// ```
    struct NestedLendAccepted;

    /// A view without the call's lifetime is refused.
    ///
    /// ```compile_fail
    /// #[derive(yanet_sdk::Open)]
    /// struct View {
    ///     limit: u64,
    /// }
    /// ```
    struct ViewWithoutLifetimeRefused;

    /// A view of copied values only, which names the call's lifetime in a
    /// marker, is accepted as a module's prepared value and opens to the
    /// values.
    ///
    /// ```
    /// use core::marker::PhantomData;
    ///
    /// use yanet_sdk::{Batch, CommitCx, Cx, Module, Open, Refusal, Verdict};
    ///
    /// #[derive(Open)]
    /// struct View<'cx> {
    ///     limit: u64,
    ///     _call: PhantomData<&'cx ()>,
    /// }
    ///
    /// struct Mine;
    ///
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = u64;
    ///     type Prepared<'p> = ViewPrepared<'p>;
    ///
    ///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
    ///         let (_, view, _) = cx.split();
    ///         batch.dispatch(|packet| {
    ///             if (packet.data().len() as u64) < view.limit {
    ///                 Verdict::Pass
    ///             } else {
    ///                 Verdict::Drop
    ///             }
    ///         });
    ///     }
    ///
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<ViewPrepared<'p>, Refusal> {
    ///         Ok(ViewPrepared {
    ///             limit: *cx.config(),
    ///             _call: PhantomData,
    ///         })
    ///     }
    /// }
    /// ```
    struct CopiedValuesViewAccepted;

    /// Mutable payload requirements belong to `Open`, not to either generic
    /// declaration. Fixed arrays remain slots alongside slices, of a region
    /// or of a run of values in any number of blocks.
    ///
    /// ```
    /// use yanet_sdk::{AddressFree, Open, PerWorker, PrepareCx, Refusal, ShmLayout, VSlice};
    ///
    /// #[derive(Open)]
    /// struct View<'cx, T> {
    ///     slot: &'cx mut T,
    ///     fixed: &'cx mut [T; 8],
    ///     slice: &'cx mut [T],
    ///     run: &'cx mut [T],
    /// }
    ///
    /// fn declarations<T>() {
    ///     let _: Option<View<'_, T>> = None;
    ///     let _: Option<ViewPrepared<'_, T>> = None;
    /// }
    ///
    /// fn prepare<'p, T: Copy + AddressFree>(
    ///     slot: &'p PerWorker<T>,
    ///     fixed: &'p PerWorker<[T; 8]>,
    ///     slice: &'p PerWorker<[T]>,
    ///     run: &'p PerWorker<VSlice<T>>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<ViewPrepared<'p, T>, Refusal> {
    ///     Ok(ViewPrepared {
    ///         slot: slot.handle(cx)?,
    ///         fixed: fixed.handle(cx)?,
    ///         slice: slice.handle(cx),
    ///         run: run.handle(cx)?,
    ///     })
    /// }
    ///
    /// fn is_open<P: Open>() {}
    /// fn supported<'p, T: Copy + ShmLayout + 'p>() {
    ///     is_open::<ViewPrepared<'p, T>>();
    /// }
    ///
    /// declarations::<String>();
    /// declarations::<bool>();
    /// supported::<u64>();
    /// ```
    struct GenericMutableViewAccepted;

    /// A copied generic field only needs `Copy` when opening it.
    /// A shared generic reference must not impose `Copy` on its referent.
    ///
    /// ```
    /// use core::marker::PhantomData;
    ///
    /// use yanet_sdk::Open;
    ///
    /// #[derive(Open)]
    /// struct View<'cx, T, U> {
    ///     value: T,
    ///     shared: &'cx U,
    ///     call: PhantomData<&'cx ()>,
    /// }
    ///
    /// fn declarations<T, U>() {
    ///     let _: Option<View<'_, T, U>> = None;
    ///     let _: Option<ViewPrepared<'_, T, U>> = None;
    /// }
    ///
    /// fn prepare<'p, T: Copy, U>(value: T, shared: &'p U) -> ViewPrepared<'p, T, U> {
    ///     ViewPrepared { value, shared, call: PhantomData }
    /// }
    ///
    /// fn is_open<P: Open>(_: &P) {}
    /// fn supported<T: Copy, U>(value: T, shared: &U) {
    ///     is_open(&prepare(value, shared));
    /// }
    ///
    /// declarations::<String, String>();
    /// supported(7_u64, &String::from("shared, not copied"));
    /// let text = String::from("non-static referent");
    /// let borrowed = &text;
    /// supported(7_u64, &borrowed);
    /// ```
    struct GenericCopyAndSharedViewAccepted;

    /// Nested views preserve generic and const parameters through `Option`,
    /// arrays and tuples, without constraining their declarations.
    ///
    /// ```
    /// use yanet_sdk::{Open, ShmLayout};
    ///
    /// #[derive(Open)]
    /// struct Child<'cx, T> {
    ///     slot: &'cx mut T,
    /// }
    ///
    /// #[derive(Open)]
    /// #[open(bound(T: Copy + ShmLayout))]
    /// struct Root<'cx, T, U, const N: usize> {
    ///     children: Option<[(Child<'cx, T>, &'cx U); N]>,
    /// }
    ///
    /// fn declarations<T, U, const N: usize>() {
    ///     let _: Option<Root<'_, T, U, N>> = None;
    ///     let _: Option<RootPrepared<'_, T, U, N>> = None;
    /// }
    ///
    /// fn prepare<'p, T: Copy + ShmLayout, U, const N: usize>(
    ///     children: Option<[(ChildPrepared<'p, T>, &'p U); N]>,
    /// ) -> RootPrepared<'p, T, U, N> {
    ///     RootPrepared { children }
    /// }
    ///
    /// fn is_open<P: Open>(_: &P) {}
    /// fn supported<'p, T: Copy + ShmLayout, U, const N: usize>(
    ///     children: Option<[(ChildPrepared<'p, T>, &'p U); N]>,
    /// ) {
    ///     is_open(&prepare(children));
    /// }
    ///
    /// declarations::<String, String, 3>();
    /// supported::<u64, String, 3>(None);
    /// ```
    struct GenericNestedViewAccepted;

    /// A concrete header and a generic cell slice need no declaration bounds.
    /// Nested views and slice aliases use explicit opening bounds, without
    /// imposing `'static` on a shared referent.
    ///
    /// ```
    /// use yanet_sdk::{AddressFree, Open, ShmLayout};
    ///
    /// #[derive(Clone, Copy, ShmLayout)]
    /// #[repr(C)]
    /// struct Cell<T> {
    ///     value: T,
    /// }
    ///
    /// #[derive(Open)]
    /// struct View<'cx, T> {
    ///     header: &'cx mut u32,
    ///     cells: &'cx mut [Cell<T>],
    /// }
    ///
    /// #[derive(Open)]
    /// struct Wrapped<'cx, T, const N: usize> {
    ///     values: Option<[(&'cx mut T, &'cx mut [T]); N]>,
    /// }
    ///
    /// type Cells<'cx, T> = &'cx mut [Cell<T>];
    ///
    /// #[derive(Open)]
    /// #[open(bound(T: Copy + AddressFree))]
    /// struct Parent<'cx, T, U> {
    ///     storage: View<'cx, T>,
    ///     extra: Cells<'cx, T>,
    ///     shared: &'cx U,
    /// }
    ///
    /// fn declarations<T, U>() {
    ///     let _: Option<View<'_, T>> = None;
    ///     let _: Option<ViewPrepared<'_, T>> = None;
    ///     let _: Option<Parent<'_, T, U>> = None;
    ///     let _: Option<ParentPrepared<'_, T, U>> = None;
    ///     let _: Option<Wrapped<'_, T, 2>> = None;
    ///     let _: Option<WrappedPrepared<'_, T, 2>> = None;
    /// }
    ///
    /// fn is_open<P: Open>() {}
    /// fn supported<'p, T: Copy + AddressFree, U>(_: &'p U) {
    ///     is_open::<ViewPrepared<'p, T>>();
    ///     is_open::<ParentPrepared<'p, T, U>>();
    ///     is_open::<WrappedPrepared<'p, T, 2>>();
    /// }
    ///
    /// declarations::<String, String>();
    /// declarations::<bool, String>();
    /// let text = String::from("borrowed locally");
    /// let borrowed = &text;
    /// supported::<u64, _>(&borrowed);
    /// ```
    struct GenericCellStorageAccepted;

    /// Tuple views keep their prepared tuple constructor available to safe
    /// preparation, with payload bounds only on the preparing function.
    ///
    /// ```
    /// use yanet_sdk::{Open, PerWorker, PrepareCx, Refusal, ShmLayout};
    ///
    /// #[derive(Open)]
    /// struct View<'cx, T>(&'cx mut T, &'cx mut [T]);
    ///
    /// fn declarations<T>() {
    ///     let _: Option<View<'_, T>> = None;
    ///     let _: Option<ViewPrepared<'_, T>> = None;
    /// }
    ///
    /// fn prepare<'p, T: Copy + ShmLayout>(
    ///     slot: &'p PerWorker<T>,
    ///     slice: &'p PerWorker<[T]>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> Result<ViewPrepared<'p, T>, Refusal> {
    ///     Ok(ViewPrepared(slot.handle(cx)?, slice.handle(cx)))
    /// }
    ///
    /// fn is_open<P: Open>() {}
    /// fn supported<'p, T: Copy + ShmLayout + 'p>() {
    ///     is_open::<ViewPrepared<'p, T>>();
    /// }
    ///
    /// declarations::<String>();
    /// supported::<u64>();
    /// ```
    struct GenericTupleViewAccepted;

    /// A non-`Copy` shared-memory payload may name a mutable generic view, but
    /// its prepared value must not implement `Open`.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{Open, ShmLayout};
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Value { word: u64 }
    ///
    /// #[derive(Open)]
    /// struct View<'cx, T> { slot: &'cx mut T }
    ///
    /// fn declarations<T>() {
    ///     let _: Option<View<'_, T>> = None;
    ///     let _: Option<ViewPrepared<'_, T>> = None;
    /// }
    ///
    /// fn is_open<P: Open>() {}
    /// declarations::<Value>();
    /// is_open::<ViewPrepared<'static, Value>>();
    /// ```
    struct GenericMutableNonCopyRefused;

    /// `Copy` alone is not enough for mutable slices: `bool` is not
    /// `ShmLayout`. Rejection occurs when requiring `Open`.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::Open;
    ///
    /// #[derive(Open)]
    /// struct View<'cx, T> { slice: &'cx mut [T] }
    ///
    /// fn declarations<T>() {
    ///     let _: Option<View<'_, T>> = None;
    ///     let _: Option<ViewPrepared<'_, T>> = None;
    /// }
    ///
    /// fn is_open<P: Open>() {}
    /// declarations::<bool>();
    /// is_open::<ViewPrepared<'static, bool>>();
    /// ```
    struct GenericMutableNonLayoutRefused;

    /// A generic copied value may be declared for a non-`Copy` argument, but
    /// cannot be opened for that argument.
    ///
    /// ```compile_fail,E0277
    /// use core::marker::PhantomData;
    /// use yanet_sdk::Open;
    ///
    /// #[derive(Open)]
    /// struct View<'cx, T> {
    ///     value: T,
    ///     call: PhantomData<&'cx ()>,
    /// }
    ///
    /// fn declarations<T>() {
    ///     let _: Option<View<'_, T>> = None;
    ///     let _: Option<ViewPrepared<'_, T>> = None;
    /// }
    ///
    /// fn is_open<P: Open>() {}
    /// declarations::<String>();
    /// is_open::<ViewPrepared<'static, String>>();
    /// ```
    struct GenericCopiedNonCopyRefused;

    /// An enum whose layout only the compiler knows, without `C` in its
    /// representation, is refused.
    ///
    /// ```compile_fail
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(u8)]
    /// enum Config {
    ///     Off,
    ///     Rate { pps: u64 },
    /// }
    /// ```
    struct EnumWithoutReprCRefused;

    /// A fieldless enum without a representation is refused: only `C` or
    /// its tag's integer fixes its size.
    ///
    /// ```compile_fail
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// enum State {
    ///     Off,
    ///     On,
    /// }
    /// ```
    struct FieldlessEnumWithoutReprRefused;

    /// A fieldless enum with its tag's integer alone is accepted, and is that
    /// integer.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(u8)]
    /// enum State {
    ///     Off,
    ///     On,
    /// }
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(i16)]
    /// enum Level {
    ///     Low = -1,
    ///     Zero = 0,
    /// }
    ///
    /// assert_eq!((size_of::<State>(), align_of::<State>()), (1, 1));
    /// assert_eq!((size_of::<Level>(), align_of::<Level>()), (2, 2));
    /// ```
    struct FieldlessPrimitiveEnumAccepted;

    /// A fieldless enum with its tag's integer alone still needs a variant
    /// whose tag is 0.
    ///
    /// ```compile_fail,E0080
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(u8)]
    /// enum State {
    ///     Off = 1,
    ///     On = 2,
    /// }
    /// ```
    struct FieldlessPrimitiveEnumWithoutZeroTagRefused;

    /// A `#[repr(C)]` enum, with its tag's integer or without, is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C, u8)]
    /// enum Config {
    ///     Off,
    ///     Rate { pps: u64 },
    /// }
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum State {
    ///     Off,
    ///     On,
    /// }
    /// ```
    struct ReprCEnumAccepted;

    /// An enum none of whose variants has the tag 0 is refused: zeroed
    /// memory would hold no value of it.
    ///
    /// ```compile_fail,E0080
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Config {
    ///     Off = 1,
    ///     On = 2,
    /// }
    /// ```
    struct EnumWithoutZeroTagRefused;

    /// An enum whose explicit tags include 0 is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Config {
    ///     On = 2,
    ///     Off = 0,
    /// }
    /// ```
    struct EnumWithZeroTagAccepted;

    /// A variant of unnamed fields is refused: its fields have no names for
    /// the Go view.
    ///
    /// ```compile_fail
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Config {
    ///     Off,
    ///     Rate(u64),
    /// }
    /// ```
    struct TupleVariantRefused;

    /// A variant field that is not shared-memory data is refused.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Config {
    ///     Off,
    ///     Rate { strict: bool },
    /// }
    /// ```
    struct BoolVariantFieldRefused;

    /// An index stores a position, not the key it identifies.
    ///
    /// ```
    /// use core::marker::PhantomData;
    ///
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Index<T, K: ?Sized = str> {
    ///     position: T,
    ///     key: PhantomData<K>,
    /// }
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Lookup<K: ?Sized> {
    ///     Empty,
    ///     Found { index: Index<u32, K> },
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// is_layout::<Index<u32>>();
    /// is_layout::<Lookup<[u8]>>();
    /// is_layout::<Lookup<String>>();
    /// ```
    struct ExternalKeyAccepted;

    /// A selector need not have a shared layout if its stored value does.
    ///
    /// ```
    /// use core::{iter::Copied, slice::Iter};
    ///
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Slot<I>
    /// where
    ///     I: Iterator,
    /// {
    ///     Empty,
    ///     Full { value: I::Item },
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// is_layout::<Slot<core::iter::Once<u64>>>();
    /// is_layout::<Slot<Copied<Iter<'static, u64>>>>();
    /// let _: Slot<core::iter::Once<bool>> = Slot::Full { value: false };
    /// ```
    struct ProjectedFieldAccepted;

    /// The stored value must be valid even when it is an associated type.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Slot<I>
    /// where
    ///     I: Iterator,
    /// {
    ///     Empty,
    ///     Full { value: I::Item },
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// is_layout::<Slot<core::iter::Once<bool>>>();
    /// ```
    struct ProjectedFieldRefused;

    /// Copying the item removes the borrow from the field, not the selector.
    ///
    /// ```compile_fail
    /// use core::{iter::Copied, slice::Iter};
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Slot<I>
    /// where
    ///     I: Iterator,
    /// {
    ///     Empty,
    ///     Full { value: I::Item },
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// fn check<'a>(_: &'a [u64]) {
    ///     is_layout::<Slot<Copied<Iter<'a, u64>>>>();
    /// }
    /// ```
    struct BorrowedSelectorRefused;

    /// Different variants may use different type arguments, or neither.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C, u8)]
    /// enum Config<T, U> {
    ///     Off,
    ///     First { value: T },
    ///     Second { value: U },
    ///     Fixed { value: u32 },
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// is_layout::<Config<u8, u64>>();
    /// is_layout::<Config<u32, u8>>();
    /// ```
    struct GenericEnumAccepted;

    /// A generic enum cannot supply its own destructor, even before a
    /// concrete layout is requested.
    ///
    /// ```compile_fail,E0119
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Config<T> {
    ///     Off,
    ///     Value { value: T },
    /// }
    ///
    /// impl<T> Drop for Config<T> {
    ///     fn drop(&mut self) {}
    /// }
    /// ```
    struct GenericEnumDropRefused;

    /// Generic enum fields must remain shared-memory data.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Config<T> {
    ///     Off,
    ///     Value { value: T },
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// is_layout::<Config<bool>>();
    /// ```
    struct GenericEnumNonLayoutRefused;

    /// Worker fields constrain the implementation without adding bounds
    /// to the enum declaration.
    ///
    /// ```
    /// use yanet_sdk::{PerWorker, ShmLayout};
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Config<T> {
    ///     Off,
    ///     Values { slots: PerWorker<[T]> },
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// is_layout::<Config<u64>>();
    /// ```
    struct GenericEnumWorkerFieldsAccepted;

    /// A generic enum still needs a zero tag for zero-initialized storage.
    ///
    /// ```compile_fail,E0080
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C, u8)]
    /// enum Config<T> {
    ///     Off = 1,
    ///     Value { value: T } = 2,
    /// }
    /// ```
    struct GenericEnumWithoutZeroTagRefused;

    /// A union is refused.
    ///
    /// ```compile_fail
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// union Config {
    ///     rate: u64,
    ///     state: u32,
    /// }
    /// ```
    struct UnionRefused;

    /// A struct is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     state: u32,
    /// }
    /// ```
    struct StructAccepted;

    /// A struct without fields is refused; an empty configuration is `()`.
    ///
    /// ```compile_fail
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {}
    /// ```
    struct EmptyStructRefused;

    /// A struct with a lifetime is refused, as shared memory holds only
    /// `'static` data.
    ///
    /// ```compile_fail
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config<'a> {
    ///     value: &'a u64,
    /// }
    /// ```
    struct LifetimeRefused;

    /// A struct generic over its field type is accepted, and each instance is
    /// shared-memory data.
    ///
    /// ```
    /// use yanet_sdk::{ShmBox, ShmLayout};
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config<T> {
    ///     value: T,
    ///     boxed: ShmBox<T>,
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// is_layout::<Config<u64>>();
    /// is_layout::<Config<Config<u32>>>();
    /// ```
    struct GenericAccepted;

    /// A field that stores the argument itself requires a shared layout.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config<T> {
    ///     value: T,
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// is_layout::<Config<bool>>();
    /// ```
    struct GenericBoolArgumentRefused;

    /// A field type whose declaration itself requires bounds, such as `Mutex`,
    /// still requires the containing struct to satisfy those bounds.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{Mutex, ShmLayout};
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config<T> {
    ///     locked: Mutex<T>,
    /// }
    /// ```
    struct GenericFieldUnboundRefused;

    /// With the bounds the field needs, it is accepted.
    ///
    /// ```
    /// use yanet_sdk::{Mutex, ShmLayout};
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config<T: Copy + ShmLayout> {
    ///     locked: Mutex<T>,
    /// }
    /// ```
    struct GenericFieldBoundAccepted;

    /// Worker fields constrain the layout implementation without restricting
    /// the generic declaration, including through another derived container.
    ///
    /// ```
    /// use yanet_sdk::{PerWorker, ShmLayout};
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config<T> {
    ///     slots: PerWorker<[T]>,
    /// }
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Root<T> {
    ///     config: Config<T>,
    /// }
    ///
    /// fn declaration<T>() {
    ///     let _: Option<Root<T>> = None;
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    ///
    /// declaration::<bool>();
    /// is_layout::<Config<u64>>();
    /// is_layout::<Root<u64>>();
    /// ```
    struct GenericWorkerFieldsAccepted;

    /// Worker fields must still reject a shared-memory value that is not
    /// `Copy` when its containing type is used as shared-memory data.
    ///
    /// ```compile_fail,E0277
    /// use yanet_sdk::{PerWorker, ShmLayout};
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Value {
    ///     word: u64,
    /// }
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config<T> {
    ///     slots: PerWorker<[T]>,
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// is_layout::<Config<Value>>();
    /// ```
    struct GenericWorkerNonCopyRefused;

    /// A const parameter is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config<const N: usize> {
    ///     values: [u64; N],
    /// }
    ///
    /// fn is_layout<T: ShmLayout>() {}
    /// is_layout::<Config<4>>();
    /// ```
    struct ConstGenericAccepted;

    /// A generic struct that needs drop is refused where it is declared.
    ///
    /// ```compile_fail,E0119
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config<T> {
    ///     value: T,
    /// }
    ///
    /// impl<T> Drop for Config<T> {
    ///     fn drop(&mut self) {}
    /// }
    /// ```
    struct GenericDropRefused;

    /// A generic struct aligned beyond 64 is refused where it is declared.
    ///
    /// ```compile_fail,E0080
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C, align(128))]
    /// struct Config<T> {
    ///     value: T,
    /// }
    /// ```
    struct GenericAlign128Refused;

    /// A generic struct with a hint beyond 64 among several is refused, as
    /// the compiler takes the largest.
    ///
    /// ```compile_fail,E0080
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C, align(256), align(8))]
    /// struct Config<T> {
    ///     value: T,
    /// }
    /// ```
    struct GenericAlignHintsRefused;

    /// A generic struct aligned to 64 is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C, align(64))]
    /// struct Config<T> {
    ///     value: T,
    /// }
    /// ```
    struct GenericAlign64Accepted;

    /// A struct of a concrete type is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     value: u64,
    /// }
    /// ```
    struct ConcreteAccepted;

    /// Implicit padding is accepted for typed shared-memory access.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     narrow: u32,
    ///     wide: u64,
    /// }
    /// ```
    struct PaddingAccepted;

    /// Naming the padding as a field is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     narrow: u32,
    ///     pad: u32,
    ///     wide: u64,
    /// }
    /// ```
    struct PaddingNamedAccepted;

    /// A packed struct is refused, since its fields could be misaligned.
    ///
    /// ```compile_fail
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C, packed)]
    /// struct Config {
    ///     narrow: u8,
    ///     wide: u64,
    /// }
    /// ```
    struct PackedRefused;

    /// The same fields in C order, padded, are accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     narrow: u8,
    ///     pad: [u8; 7],
    ///     wide: u64,
    /// }
    /// ```
    struct CLayoutAccepted;

    /// A struct whose layout is not C's is refused.
    ///
    /// ```compile_fail
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// struct Config {
    ///     value: u64,
    /// }
    /// ```
    struct NonCReprRefused;

    /// With `repr(C)` it is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     value: u64,
    /// }
    /// ```
    struct ReprCAccepted;

    /// A struct that needs drop is refused, as nothing drops shared memory.
    ///
    /// ```compile_fail,E0080
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     value: u64,
    /// }
    ///
    /// impl Drop for Config {
    ///     fn drop(&mut self) {}
    /// }
    /// ```
    struct DropRefused;

    /// Without the `Drop` impl it is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config {
    ///     value: u64,
    /// }
    /// ```
    struct NoDropAccepted;

    /// An alignment beyond the block allocator's 64 is refused.
    ///
    /// ```compile_fail,E0080
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C, align(128))]
    /// struct Config {
    ///     value: [u64; 16],
    /// }
    /// ```
    struct Align128Refused;

    /// An alignment of 64 is accepted.
    ///
    /// ```
    /// use yanet_sdk::ShmLayout;
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C, align(64))]
    /// struct Config {
    ///     value: [u64; 8],
    /// }
    /// ```
    struct Align64Accepted;
}
