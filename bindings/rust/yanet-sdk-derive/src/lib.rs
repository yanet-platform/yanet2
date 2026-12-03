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
/// as the worker's slot, `&'cx mut [T]` as its region, a bound counter as the
/// counter's handle, `ObjectsMut<'cx, O, E>` as the `ObjectSlice` of the
/// objects a slice of links names, `&'cx T` as itself, and `Option`, an array
/// or another view part by part; a field marked `#[object(O)]` as a handle on
/// the linked object `O`, whose own view it opens to, or, for an `Option` of
/// that view, as an optional handle; any other field as it is, copied at each
/// call. A view of copied values only names the call's lifetime in a
/// `PhantomData<&'cx ()>` field. The view lends each handle's memory once: a
/// value two of whose handles lend one block makes the commit hook log it and
/// panic, which aborts the dataplane.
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
/// worker state, is a view of its own, nested in another:
///
/// ```
/// use yanet_sdk::{Open, ShmLayout};
///
/// #[derive(Open)]
/// pub struct Slab<'cx, T: Copy + ShmLayout> {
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
#[proc_macro_derive(Open, attributes(object))]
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
    /// ```compile_fail,E0507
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
