//! Records: what a component stores of what it borrows, placed by its
//! parent.

use yanet_shm::shm::ShmLayout;

use crate::dp::{cx::PrepareCx, open::Open, refusal::Refusal};

/// A type a component's field holds, which names the record that stores
/// what it borrows.
///
/// `#[derive(Storage)]` implements it for a component, as `#[derive(Debug)]`
/// implements `Debug`, and generates the record beside it. The SDK implements
/// it for the borrows a component field may hold: `&mut T` stores `T` and
/// `&mut [T]` a [`VSlice`] descriptor, of any size. A parent's record names
/// the record of each field through it, so renamed imports and type aliases
/// work as field types.
///
/// It only names a layout and has no bounds. What opens the record is
/// [`Record`].
///
/// [`VSlice`]: crate::dp::VSlice
#[diagnostic::on_unimplemented(
    message = "`{Self}` is not a field a record can store",
    label = "neither a borrow of the loan nor a component",
    note = "a component field borrows `&'a mut T` or `&'a mut [T]`, is a component that derives `Storage`, or holds a value without the loan, copied at preparation"
)]
pub trait Storage {
    /// The record that stores what the type borrows.
    type Record;
}

/// The record that stores what a component, or another field type of one,
/// borrows: `RecordOf<Slab<'static, T>>` is `SlabStorage<T>`.
pub type RecordOf<L> = <L as Storage>::Record;

/// A record a worker's prepare step makes the handles of, as placed by an SDK
/// wrapper such as [`PerWorker`]: a plain value, which opens to the value
/// itself, a [`VSlice`] descriptor, which opens to its values, or the record
/// of a component, which opens to the component.
///
/// The SDK implements it for every `Copy + ShmLayout` value, which prepares a
/// [`WorkerSlot`] on it, and for its descriptor. `#[derive(Storage)]`
/// implements it for the records it generates, which prepare each field at
/// its own address. A module crate implements it in no other way.
///
/// Preparing a record is `unsafe`, and the only safe way to it is the handle
/// of an SDK wrapper, so a record placed without one has no handle a worker
/// can open:
///
/// ```compile_fail,E0599
/// # use yanet_sys::dp::{CommitCx, Module, VSlice};
/// fn unwrapped<'p, M: Module<Config = VSlice<u64>>>(cx: &CommitCx<'p, M>) {
///     let _ = cx.config().prepare(cx);
/// }
/// ```
///
/// Nor does a call of the trait's function without `unsafe`:
///
/// ```compile_fail,E0133
/// # use yanet_sys::dp::{CommitCx, Module, Record, VSlice};
/// fn unwrapped<'p, M: Module<Config = VSlice<u64>>>(cx: &CommitCx<'p, M>) {
///     let _ = Record::prepare(cx.config(), cx);
/// }
/// ```
///
/// The wrapper makes it:
///
/// ```
/// # use yanet_sys::dp::{CommitCx, Module, PerWorker, Refusal, VSlice, WorkerSlice};
/// fn wrapped<'p, M: Module<Config = PerWorker<VSlice<u64>>>>(
///     cx: &CommitCx<'p, M>,
/// ) -> Result<WorkerSlice<'p, u64>, Refusal> {
///     cx.config().handle(cx)
/// }
/// ```
///
/// # Safety
///
/// [`Record::prepare`] reads only the record's descriptors and copied
/// values, through raw pointers, and never forms a reference to the record or
/// to a value it borrows. What it returns claims every block of worker memory
/// its [`Open::open`] lends, the record's borrowed values included, by the
/// block's linear address even when it opens a range the dataplane maps the
/// block into. It borrows nothing beyond them, its counters and itself.
///
/// [`PerWorker`]: crate::dp::PerWorker
/// [`VSlice`]: crate::dp::VSlice
/// [`WorkerSlot`]: crate::dp::WorkerSlot
pub unsafe trait Record: ShmLayout {
    /// What a worker's prepare step makes of the record and the call opens.
    type Prepared<'p>: Open;

    /// Makes the handles of the record at the address for the context's
    /// worker, or refuses the generation when a descriptor of the record
    /// does not hold its values or the dataplane does not map them.
    ///
    /// # Safety
    ///
    /// The address holds a record of this type, aligned and with the
    /// provenance of the context's mapping, in a block the context's
    /// generation holds at least for `'p`. The record is the context's
    /// worker's alone: no other worker reaches the values it borrows or the
    /// blocks its descriptors name. Its descriptors and copied values were
    /// written by its producer before publication and do not change while
    /// `'p` lasts.
    unsafe fn prepare<'p>(record: *const Self, cx: &impl PrepareCx<'p>) -> Result<Self::Prepared<'p>, Refusal>;
}
