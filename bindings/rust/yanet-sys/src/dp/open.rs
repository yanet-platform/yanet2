//! Opening a module's prepared value for one handler call.

use core::fmt::{self, Display, Formatter};

use yanet_shm::shm::ShmLayout;

use crate::dp::{
    cx::{BoundCounter, BoundTaggedCounters, CounterRef, TaggedCountersRef},
    fields::{CounterLayout, WorkerSlice, WorkerSlot},
};

/// A prepared value, or a part of one, that the handler opens for its call
/// with [`Cx::split`](crate::dp::Cx::split): each handle in it opens to the
/// worker's memory it names, a slot or region to an exclusive reference and a
/// counter to its bound view, without the call context.
///
/// The prepare step only makes handles: nothing opens them before the call, so
/// the step never touches memory the worker may still use through the
/// previous generation. What a call opens lives as long as the call borrows
/// the prepared value, so no reference outlives the call.
///
/// The SDK implements it for its handles, which open to the worker's memory,
/// for shared references, and for `()`, `Option`, arrays and tuples of them,
/// part by part. `#[derive(Open)]` on a module's view, the struct its handler
/// works with, generates the prepared value the view opens from.
///
/// # Safety
///
/// [`Open::claims`] reports every block of worker memory that
/// [`Open::open`] lends exclusively, the same blocks in the same order on
/// every call over an unchanged value, so the commit can find a prepared value
/// that would lend one block twice, on which the commit hook aborts the
/// dataplane; and what `open` returns borrows nothing beyond the worker memory
/// it reports, its counters and `self`.
pub unsafe trait Open {
    /// What the value opens to for a call that borrows it for `'a`.
    type Opened<'a>
    where
        Self: 'a;

    /// Opens the value for the handler's call.
    ///
    /// # Safety
    ///
    /// Called by the runtime only, on the worker's thread within the handler
    /// call, for the prepared value of the call's context, whose claims were
    /// found disjoint when it was committed.
    #[doc(hidden)]
    unsafe fn open<'a>(&'a mut self) -> Self::Opened<'a>;

    /// Reports each block of worker memory the value lends exclusively, by
    /// address and size in bytes.
    #[doc(hidden)]
    fn claims(&self, claim: &mut dyn FnMut(usize, usize));
}

// SAFETY: nothing to open and nothing to claim.
unsafe impl Open for () {
    type Opened<'a> = ();

    #[inline(always)]
    unsafe fn open<'a>(&'a mut self) -> Self::Opened<'a> {}

    #[inline(always)]
    fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
}

// SAFETY: opens and claims what the value holds, if any.
unsafe impl<T: Open> Open for Option<T> {
    type Opened<'a>
        = Option<T::Opened<'a>>
    where
        T: 'a;

    #[inline(always)]
    unsafe fn open<'a>(&'a mut self) -> Self::Opened<'a> {
        // SAFETY: the caller's contract, for the held value.
        self.as_mut().map(|value| unsafe { value.open() })
    }

    #[inline(always)]
    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        if let Some(value) = self {
            value.claims(claim);
        }
    }
}

// SAFETY: opens and claims each element; the elements are disjoint values,
// each lent once.
unsafe impl<T: Open, const N: usize> Open for [T; N] {
    type Opened<'a>
        = [T::Opened<'a>; N]
    where
        T: 'a;

    #[inline(always)]
    unsafe fn open<'a>(&'a mut self) -> Self::Opened<'a> {
        // SAFETY: the caller's contract, for each element.
        self.each_mut().map(|value| unsafe { value.open() })
    }

    #[inline(always)]
    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        self.iter().for_each(|value| value.claims(claim));
    }
}

// SAFETY: a shared reference lends nothing exclusively; it opens to itself.
unsafe impl<T: ?Sized> Open for &T {
    type Opened<'a>
        = &'a T
    where
        Self: 'a;

    #[inline(always)]
    unsafe fn open(&mut self) -> &T {
        self
    }

    #[inline(always)]
    fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
}

/// A type a handler's call works with, which names the prepared value that
/// opens to it: what `#[derive(Open)]` stores for a field of a view.
///
/// A worker's slot, `&mut T`, is stored as a [`WorkerSlot`], its region,
/// `&mut [T]`, as a [`WorkerSlice`], a bound counter as its handle, a shared
/// reference as itself, and `Option` and arrays part by part.
pub trait View {
    /// The prepared value that opens to the type.
    type Prepared<'p>: Open
    where
        Self: 'p;
}

impl<T: Copy + ShmLayout> View for &mut T {
    type Prepared<'p>
        = WorkerSlot<'p, T>
    where
        Self: 'p;
}

impl<T: Copy + ShmLayout> View for &mut [T] {
    type Prepared<'p>
        = WorkerSlice<'p, T>
    where
        Self: 'p;
}

impl<T: ?Sized> View for &T {
    type Prepared<'p>
        = &'p T
    where
        Self: 'p;
}

impl<T: CounterLayout> View for BoundCounter<'_, T> {
    type Prepared<'p>
        = CounterRef<'p, T>
    where
        Self: 'p;
}

impl<T: CounterLayout> View for BoundTaggedCounters<'_, T> {
    type Prepared<'p>
        = TaggedCountersRef<'p, T>
    where
        Self: 'p;
}

impl<V: View> View for Option<V> {
    type Prepared<'p>
        = Option<V::Prepared<'p>>
    where
        Self: 'p;
}

impl<V: View, const N: usize> View for [V; N] {
    type Prepared<'p>
        = [V::Prepared<'p>; N]
    where
        Self: 'p;
}

/// Implements `Open` for a tuple of the given element types, opened and
/// claimed element by element.
macro_rules! open_tuple {
    ($($name:ident),+) => {
        // SAFETY: opens and claims each element; the elements are disjoint
        // values, each lent once.
        unsafe impl<$($name: Open),+> Open for ($($name,)+) {
            type Opened<'a>
                = ($($name::Opened<'a>,)+)
            where
                Self: 'a;

            #[inline(always)]
            #[allow(non_snake_case)]
            unsafe fn open<'a>(&'a mut self) -> Self::Opened<'a> {
                let ($($name,)+) = self;
                // SAFETY: the caller's contract, for each element.
                unsafe { ($($name.open(),)+) }
            }

            #[inline(always)]
            #[allow(non_snake_case)]
            fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
                let ($($name,)+) = self;
                $($name.claims(claim);)+
            }
        }
    };
}

open_tuple!(A);
open_tuple!(A, B);
open_tuple!(A, B, C);
open_tuple!(A, B, C, D);
open_tuple!(A, B, C, D, E);
open_tuple!(A, B, C, D, E, F);

/// Finds a prepared value that lends one block of worker memory twice: two
/// handles of one slot or of overlapping regions, whether one field resolved
/// twice, two links naming one object or two fields naming one block.
///
/// Runs once per commit, on the assigner thread, over the handles the value
/// claims, each against every other; blocks of no bytes never overlap. Each
/// pair is compared once, by its order of report, which the [`Open`] contract
/// keeps the same between the two walks.
pub fn check_claims<T: Open + ?Sized>(value: &T) -> Result<(), ClaimOverlap> {
    let mut overlap = false;
    let mut first = 0;
    value.claims(&mut |start, len| {
        let end = start.saturating_add(len);
        let mut second = 0;
        value.claims(&mut |other, other_len| {
            let other_end = other.saturating_add(other_len);
            if second > first && len != 0 && other_len != 0 && start < other_end && other < end {
                overlap = true;
            }
            second += 1;
        });
        first += 1;
    });
    if overlap { Err(ClaimOverlap) } else { Ok(()) }
}

/// A prepared value two of whose handles lend one block of worker memory,
/// which the commit does not write: its hook panics, and the dataplane
/// aborts.
#[derive(Debug)]
pub struct ClaimOverlap;

impl Display for ClaimOverlap {
    fn fmt(&self, f: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        f.write_str("a prepared value lends one block of worker memory twice")
    }
}
