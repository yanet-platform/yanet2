//! Opening a module's prepared value for one handler call.

use core::fmt::{self, Display, Formatter};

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
/// `#[derive(Open)]` implements it for a struct whose fields marked `#[rw]`
/// open, the other fields being read through shared references; the SDK
/// implements it for the handles, `()`, the plain integers and `bool`, `&T`,
/// `Option`, arrays and tuples.
///
/// # Safety
///
/// [`Open::claims`] reports every block of worker memory that
/// [`Open::open`] lends exclusively, so the runtime can refuse a prepared value
/// that would lend one block twice; and what `open` returns borrows nothing
/// beyond the worker memory it reports, its counters and `self`.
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

/// Implements `Open` for plain values, which open to a shared reference and
/// lend nothing.
macro_rules! open_shared {
    ($($ty:ty),+) => {$(
        // SAFETY: a plain value lends no memory; it opens shared.
        unsafe impl Open for $ty {
            type Opened<'a> = &'a $ty;

            #[inline(always)]
            unsafe fn open(&mut self) -> &$ty {
                self
            }

            #[inline(always)]
            fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
        }
    )+};
}

open_shared!(bool, u8, u16, u32, u64, u128, usize, i8, i16, i32, i64, i128, isize);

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

/// Refuses a prepared value that lends one block of worker memory twice: two
/// handles of one slot or of overlapping regions, whether one field resolved
/// twice, two links naming one object or two fields naming one block.
///
/// Runs once per commit, on the assigner thread, over the handles the value
/// claims, each against every other one; blocks of no bytes never overlap.
pub fn check_claims<T: Open + ?Sized>(value: &T) -> Result<(), ClaimOverlap> {
    let mut overlap = false;
    let mut first = 0;
    value.claims(&mut |start, len| {
        let end = start.saturating_add(len);
        let mut second = 0;
        value.claims(&mut |other, other_len| {
            let other_end = other.saturating_add(other_len);
            if second != first && len != 0 && other_len != 0 && start < other_end && other < end {
                overlap = true;
            }
            second += 1;
        });
        first += 1;
    });
    if overlap { Err(ClaimOverlap) } else { Ok(()) }
}

/// A prepared value two of whose handles lend one block of worker memory,
/// which the commit refuses.
#[derive(Debug)]
pub struct ClaimOverlap;

impl Display for ClaimOverlap {
    fn fmt(&self, f: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        f.write_str("a prepared value lends one block of worker memory twice")
    }
}
