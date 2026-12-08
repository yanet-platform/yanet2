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
/// A struct may take type and const parameters, but no lifetime. The generated
/// implementation requires `ShmLayout` for every type parameter and field.
/// Field requirements constrain the implementation, not the struct declaration.
///
/// ```
/// use yanet_sdk::{ShmLayout, ShmSlice};
///
/// #[derive(ShmLayout)]
/// #[repr(C)]
/// struct Table<T, const N: usize> {
///     slots: ShmSlice<T>,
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
/// as the worker's slot, `&'cx mut [T]` as its region, `ChunksMut<'cx, T>` as
/// the handle of its chunks, a bound counter as the counter's handle,
/// `ObjectsMut<'cx, O, E>` as the `ObjectSlice` of the objects a slice of links
/// names, `&'cx T` as itself, and `Option`, an array or another view part by
/// part; a field `&'cx T` marked `#[owned]` as the `T` itself, lent at each
/// call; a field marked `#[object(O)]` as a handle on the linked object `O`,
/// whose own view it opens to, or, for an `Option` of that view, as an optional
/// handle; any other field as it is, copied at each call. A view of copied
/// values only names the call's lifetime in a `PhantomData<&'cx ()>` field. The
/// view lends each handle's memory once: a value two of whose handles lend one
/// block makes the commit hook log it and panic, which aborts the dataplane.
///
/// ```
/// use yanet_sdk::{
///     Batch, BoundCounter, CommitCx, Counter, Cx, Module, Open, PerWorker, ShmLayout, Verdict,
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
///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
///         let config = cx.config();
///         ViewPrepared {
///             limit: config.limit,
///             seen: config.seen.handle(cx),
///             hits: config.hits.resolve(cx),
///         }
///     }
/// }
/// ```
///
/// A domain type of the module's own, generic or not, mixing values and
/// worker state, is a view of its own, nested in another. The view and its
/// prepared type need no added trait bounds on their declarations. Mutable
/// reference, slice and chunk payloads require `Copy + ShmLayout`, inferred
/// recursively through `Option`, arrays and tuples. Shared references impose no
/// `Copy` requirement on their referents. Copied fields require `Copy`. These
/// bounds apply only to the generated `Open` implementation.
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
///
/// A value a prepare step resolves once a generation, such as a view of an
/// object's tables, is kept by a field marked `#[owned]`, spelled as the call's
/// shared reference to it. The prepared value holds the value, and each call
/// lends it without copying it and claims nothing. A value with a lifetime is
/// kept at the prepared value's and lent at the call's, so it must be
/// covariant in that lifetime: the compiler refuses one that is not. Unmarked,
/// `&'cx T` stays a reference to a value kept elsewhere.
///
/// ```
/// use core::ptr;
///
/// use yanet_sdk::Open;
///
/// pub struct Tables<'p, F> {
///     routes: &'p [u32],
///     family: F,
/// }
///
/// pub struct Limits {
///     max: [u64; 32],
/// }
///
/// #[derive(Open)]
/// pub struct View<'cx, F> {
///     #[owned]
///     tables: &'cx Tables<'cx, F>,
///     #[owned]
///     limits: &'cx Limits,
/// }
///
/// let routes = [10, 20, 30];
/// let mut prepared = ViewPrepared {
///     tables: Tables { routes: &routes, family: 4_u8 },
///     limits: Limits { max: [7; 32] },
/// };
/// let mut claimed = 0;
/// prepared.claims(&mut |_, _| claimed += 1);
/// assert_eq!(0, claimed);
///
/// let kept: *const Tables<'_, u8> = &prepared.tables;
/// // SAFETY: nothing else reaches the value, which lends no worker memory.
/// let view = unsafe { prepared.open() };
/// assert!(ptr::eq(kept, view.tables));
/// assert_eq!(
///     (&[10, 20, 30][..], 4),
///     (view.tables.routes, view.tables.family)
/// );
/// assert_eq!(7, view.limits.max[31]);
/// ```
#[proc_macro_derive(Open, attributes(object, open, owned))]
pub fn derive_open(input: TokenStream) -> TokenStream {
    let input = parse_macro_input!(input as DeriveInput);
    open::expand(&input)
        .unwrap_or_else(syn::Error::into_compile_error)
        .into()
}

/// Doc tests that pin what the derive refuses, with the compile error each
/// refusal produces, and the accepted twin of each.
#[cfg(doctest)]
mod doctests {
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

    /// An owned value is kept, and a shared reference unmarked stays one to a
    /// value kept elsewhere.
    ///
    /// ```
    /// struct Tables<'p>(&'p u64);
    ///
    /// #[derive(yanet_sdk::Open)]
    /// struct View<'cx> {
    ///     #[owned]
    ///     tables: &'cx Tables<'cx>,
    ///     shared: &'cx u64,
    /// }
    ///
    /// let value = 7;
    /// let _ = ViewPrepared {
    ///     tables: Tables(&value),
    ///     shared: &value,
    /// };
    /// ```
    struct OwnedAndSharedAccepted;

    /// An owned value whose lifetime cannot shorten to the call's is refused.
    ///
    /// ```compile_fail
    /// struct Tables<'p>(core::cell::Cell<&'p u64>);
    ///
    /// #[derive(yanet_sdk::Open)]
    /// struct View<'cx> {
    ///     #[owned]
    ///     tables: &'cx Tables<'cx>,
    /// }
    /// ```
    struct InvariantOwnedRefused;

    /// Only a shared reference of the call keeps an owned value.
    ///
    /// ```compile_fail
    /// #[derive(yanet_sdk::Open)]
    /// struct View<'cx> {
    ///     #[owned]
    ///     tables: &'cx mut u64,
    /// }
    /// ```
    struct OwnedOfMutableRefused;

    /// A field is either an owned value or a linked object.
    ///
    /// ```compile_fail
    /// #[derive(yanet_sdk::Open)]
    /// struct View<'cx> {
    ///     #[owned]
    ///     #[object(u64)]
    ///     tables: &'cx u64,
    /// }
    /// ```
    struct OwnedObjectRefused;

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
    /// use yanet_sdk::{Batch, CommitCx, Cx, Module, Open, Verdict};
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
    ///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> ViewPrepared<'p> {
    ///         ViewPrepared {
    ///             limit: *cx.config(),
    ///             _call: PhantomData,
    ///         }
    ///     }
    /// }
    /// ```
    struct CopiedValuesViewAccepted;

    /// Mutable payload requirements belong to `Open`, not to either generic
    /// declaration. Safe preparation works for a slot and a slice together.
    ///
    /// ```
    /// use yanet_sdk::{Open, PerWorker, PerWorkerSlice, PrepareCx, ShmLayout};
    ///
    /// #[derive(Open)]
    /// struct View<'cx, T> {
    ///     slot: &'cx mut T,
    ///     slice: &'cx mut [T],
    /// }
    ///
    /// fn declarations<T>() {
    ///     let _: Option<View<'_, T>> = None;
    ///     let _: Option<ViewPrepared<'_, T>> = None;
    /// }
    ///
    /// fn prepare<'p, T: Copy + ShmLayout>(
    ///     slot: &'p PerWorker<T>,
    ///     slice: &'p PerWorkerSlice<T>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> ViewPrepared<'p, T> {
    ///     ViewPrepared {
    ///         slot: slot.handle(cx),
    ///         slice: slice.handle(cx),
    ///     }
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
    /// use yanet_sdk::{Open, ShmLayout};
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
    /// #[open(bound(T: Copy + ShmLayout))]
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
    /// fn supported<'p, T: Copy + ShmLayout, U>(_: &'p U) {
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
    /// use yanet_sdk::{Open, PerWorker, PerWorkerSlice, PrepareCx, ShmLayout};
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
    ///     slice: &'p PerWorkerSlice<T>,
    ///     cx: &impl PrepareCx<'p>,
    /// ) -> ViewPrepared<'p, T> {
    ///     ViewPrepared(slot.handle(cx), slice.handle(cx))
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
    /// use yanet_sdk::{PerWorkerSlice, ShmLayout};
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// enum Config<T> {
    ///     Off,
    ///     Values { slots: PerWorkerSlice<T> },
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

    /// A generic struct instantiated with a type that is not shared-memory
    /// data is refused.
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
    /// use yanet_sdk::{PerWorkerSlice, ShmLayout};
    ///
    /// #[derive(ShmLayout)]
    /// #[repr(C)]
    /// struct Config<T> {
    ///     slots: PerWorkerSlice<T>,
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
    /// use yanet_sdk::{PerWorkerSlice, ShmLayout};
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
    ///     slots: PerWorkerSlice<T>,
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
