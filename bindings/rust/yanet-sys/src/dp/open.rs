//! Opening a module's prepared value for one handler call.

use core::{
    fmt::{self, Display, Formatter},
    marker::PhantomData,
    ops::Deref,
};

use crate::dp::{
    cx::{BoundCounter, BoundTaggedCounters, CounterRef, TaggedCountersRef},
    fields::{CounterLayout, WorkerSlot},
    vslice::WorkerSlice,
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
/// for shared references, `PhantomData` and [`Lend`], and for `()`, `Option`,
/// arrays and tuples of them, part by part. `#[derive(Open)]` on a module's
/// view, the struct its handler works with, generates the prepared value the
/// view opens from.
///
/// # Safety
///
/// [`Open::claims`] reports every block of worker memory that
/// [`Open::open`] lends exclusively, and what `open` returns borrows nothing
/// beyond the worker memory it reports, its counters and `self`.
///
/// A value reaches the worker memory it lends only through `open`, never
/// through `&self`: a [`Lend`] lends the value it keeps, handles in it
/// included, shared and without a claim.
pub unsafe trait Open {
    /// What the value opens to for a call that borrows it for `'a`.
    type Opened<'a>
    where
        Self: 'a;

    /// Opens the value for the handler's call.
    ///
    /// # Safety
    ///
    /// For `'a`, nothing else reaches the value or any block its claims
    /// report, and no two of those blocks overlap. Its handles were made for
    /// the worker of the calling thread, in a generation that is not
    /// reclaimed while `'a` lasts.
    #[doc(hidden)]
    unsafe fn open<'a>(&'a mut self) -> Self::Opened<'a>;

    /// Reports each block of worker memory the value lends exclusively, by
    /// address and size in bytes.
    ///
    /// A block is reported at its address in the linear mapping, also when
    /// the value opens it through a range the dataplane maps it into, so two
    /// values that reach one block through distinct ranges still overlap.
    /// Every call reports the same blocks, in any order: the commit walks the
    /// claims of a value that lends many blocks more than once.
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

// SAFETY: a marker lends nothing; it opens to itself.
unsafe impl<T: ?Sized> Open for PhantomData<T> {
    type Opened<'a>
        = PhantomData<T>
    where
        Self: 'a;

    #[inline(always)]
    unsafe fn open<'a>(&'a mut self) -> Self::Opened<'a> {
        PhantomData
    }

    #[inline(always)]
    fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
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

/// A value the prepared value keeps and lends to each call without copying it.
///
/// The prepare step stores a `Lend<T>`, and a view's field of `Lend<&'cx T>`
/// opens to a reference to it. It keeps a value a prepare step resolves once a
/// generation, such as a view of an object's tables, which a field of the
/// value's own type would copy at each call; a field of `&'cx T` refers to a
/// value kept elsewhere. A value with a lifetime is kept at the prepared
/// value's and lent at the call's, so it must be covariant in that lifetime.
///
/// ```
/// use core::ptr;
///
/// use yanet_sdk::{Lend, Open};
///
/// pub struct Tables<'p, F> {
///     routes: &'p [u32],
///     family: F,
/// }
///
/// #[derive(Open)]
/// pub struct View<'cx, F> {
///     tables: Lend<&'cx Tables<'cx, F>>,
///     limits: Lend<&'cx [u64; 32]>,
/// }
///
/// let routes = [10, 20, 30];
/// let mut prepared = ViewPrepared {
///     tables: Lend(Tables { routes: &routes, family: 4_u8 }),
///     limits: Lend([7; 32]),
/// };
/// let mut claimed = 0;
/// prepared.claims(&mut |_, _| claimed += 1);
/// assert_eq!(0, claimed);
///
/// let Lend(kept) = &prepared.tables;
/// let kept: *const Tables<'_, u8> = kept;
/// // SAFETY: nothing else reaches the value, which lends no worker memory.
/// let view = unsafe { prepared.open() };
/// assert!(ptr::eq(kept, &*view.tables));
/// assert_eq!(
///     (&[10, 20, 30][..], 4),
///     (view.tables.routes, view.tables.family)
/// );
/// assert_eq!(7, view.limits[31]);
/// ```
///
/// A value not covariant in its lifetime is refused:
///
/// ```compile_fail
/// use core::cell::Cell;
///
/// use yanet_sdk::{Lend, Open};
///
/// pub struct Tables<'p>(Cell<&'p u64>);
///
/// #[derive(Open)]
/// pub struct View<'cx> {
///     tables: Lend<&'cx Tables<'cx>>,
/// }
/// ```
#[repr(transparent)]
pub struct Lend<T>(pub T);

impl<T> Deref for Lend<&T> {
    type Target = T;

    #[inline(always)]
    fn deref(&self) -> &T {
        let Self(value) = self;
        value
    }
}

impl<T> View for Lend<&T> {
    type Prepared<'p>
        = Lend<T>
    where
        Self: 'p;
}

// SAFETY: lends the kept value shared and claims nothing. A handle in it
// reaches its blocks only through `Open::open`, which is unsafe, never
// through `&self`, and the SDK opens only the prepared value's own fields,
// never a lent value, so the call reaches no block through the value.
unsafe impl<T> Open for Lend<T> {
    type Opened<'a>
        = Lend<&'a T>
    where
        Self: 'a;

    #[inline(always)]
    unsafe fn open(&mut self) -> Lend<&T> {
        let Self(value) = self;
        Lend(value)
    }

    #[inline(always)]
    fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
}

/// A type a handler's call works with, which names the prepared value that
/// opens to it: what `#[derive(Open)]` stores for a field of a view.
///
/// A worker's slot, `&mut T`, is stored as a [`WorkerSlot`], its values,
/// `&mut [T]`, as a [`WorkerSlice`], a bound counter as its handle,
/// the objects a slice of links names, [`ObjectsMut`](crate::dp::ObjectsMut),
/// as an [`ObjectSlice`](crate::dp::ObjectSlice), a lent value,
/// `Lend<&T>`, as the [`Lend`] that keeps it, a shared reference and
/// `PhantomData` as themselves, and `Option`, arrays and tuples part by part.
pub trait View {
    /// The stored representation, with opening bounds checked separately.
    type Prepared<'p>
    where
        Self: 'p;
}

impl<T> View for &mut T {
    type Prepared<'p>
        = WorkerSlot<'p, T>
    where
        Self: 'p;
}

impl<T> View for &mut [T] {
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

impl<T: ?Sized> View for PhantomData<T> {
    type Prepared<'p>
        = PhantomData<T>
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
/// claimed element by element, and `View` for a tuple of views.
macro_rules! open_tuple {
    ($($name:ident),+) => {
        impl<$($name: View),+> View for ($($name,)+) {
            type Prepared<'p>
                = ($($name::Prepared<'p>,)+)
            where
                Self: 'p;
        }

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
/// claims, as [`check_claims_with`] with a buffer of 512 claims, 8 KiB of the
/// thread's stack: in one walk and time `O(C log C)` for `C` claims up to the
/// buffer, and beyond in `⌈C / 512⌉` passes, each walking every claim.
/// Blocks of no bytes never overlap. Ends saturate at the end of the address
/// space, where two blocks of one start are refused; no shared-memory address
/// reaches it.
///
/// Only the handles of the one value are compared: the check does not prove
/// that no shared reference the configuration or the call's context reaches
/// covers a block a handle lends.
pub fn check_claims(value: &(impl Open + ?Sized)) -> Result<(), ClaimOverlap> {
    check_claims_with::<512>(value)
}

/// The commit's check of a prepared value's claims, with a buffer of `K`
/// claims on the stack and no other memory.
///
/// A pass walks every claim and keeps the blocks past the previous pass's in
/// the buffer, then sorts them by address and compares each with its
/// neighbour. Claims that fit the buffer take one pass. More take a pass per
/// `K` of them: once the buffer fills, it becomes a heap that keeps the `K`
/// lowest blocks. Disjoint blocks of some bytes start at distinct addresses,
/// so two claims at one address overlap, and a block of a pass overlaps the
/// previous pass's when it starts before that pass's last block ends.
pub fn check_claims_with<const K: usize>(value: &(impl Open + ?Sized)) -> Result<(), ClaimOverlap> {
    const { assert!(K > 0, "a buffer of no claims") };
    let mut blocks = [(0, 0); K];
    // The start and end of the last block of the previous pass.
    let mut last: Option<(usize, usize)> = None;
    loop {
        let mut len = 0;
        let mut overlap = false;
        let mut more = false;
        value.claims(&mut |start, size| {
            if size == 0 || overlap {
                return;
            }
            if let Some((last_start, last_end)) = last {
                if start <= last_start {
                    return;
                }
                if start < last_end {
                    overlap = true;
                    return;
                }
            }
            let block = (start, start.saturating_add(size));
            if len < K {
                blocks[len] = block;
                len += 1;
                return;
            }
            if !more {
                // The buffer is full: from here on it keeps the lowest
                // blocks, the highest start first.
                more = true;
                for index in (0..K / 2).rev() {
                    sift_down(&mut blocks, index);
                }
            }
            let highest = blocks[0].0;
            if start > highest {
                return;
            }
            blocks[0] = block;
            sift_down(&mut blocks, 0);
            // A second block at the evicted start, the new one or one kept,
            // which the next pass would skip.
            overlap = blocks[0].0 == highest;
        });
        if overlap {
            return Err(ClaimOverlap);
        }
        disjoint(&mut blocks[..len])?;
        if !more {
            return Ok(());
        }
        last = Some(blocks[len - 1]);
    }
}

/// Sorts the blocks, start and end, by start and refuses two at one start
/// or one starting before the previous ends.
fn disjoint(blocks: &mut [(usize, usize)]) -> Result<(), ClaimOverlap> {
    blocks.sort_unstable_by_key(|&(start, _)| start);
    let overlap = blocks
        .windows(2)
        .any(|pair| pair[1].0 <= pair[0].0 || pair[1].0 < pair[0].1);
    if overlap { Err(ClaimOverlap) } else { Ok(()) }
}

/// Restores a heap of blocks, highest start first, below the block at the
/// index, whose children are heaps.
fn sift_down(heap: &mut [(usize, usize)], mut index: usize) {
    loop {
        let mut highest = index;
        for child in [2 * index + 1, 2 * index + 2] {
            if child < heap.len() && heap[child].0 > heap[highest].0 {
                highest = child;
            }
        }
        if highest == index {
            return;
        }
        heap.swap(index, highest);
        index = highest;
    }
}

/// A prepared value two of whose handles lend one block of worker memory,
/// which the commit does not write.
///
/// The commit hook refuses the generation with `EINVAL`, which the publisher
/// reports with the module or object and the worker.
#[derive(Debug)]
pub struct ClaimOverlap;

impl Display for ClaimOverlap {
    fn fmt(&self, f: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        f.write_str("a prepared value lends one block of worker memory twice")
    }
}

#[cfg(test)]
mod tests {
    extern crate alloc;

    use alloc::{vec, vec::Vec};
    use core::assert_matches;

    use super::{ClaimOverlap, Open, check_claims_with};

    /// A value that claims the blocks, start and size, in their order.
    struct Claims(Vec<(usize, usize)>);

    // SAFETY: a test value opens to nothing and lends nothing it does not
    // report.
    unsafe impl Open for Claims {
        type Opened<'a> = ();

        unsafe fn open(&mut self) {}

        fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
            let Self(blocks) = self;
            blocks.iter().for_each(|&(start, len)| claim(start, len));
        }
    }

    /// A hundred blocks of 16 bytes, each starting where the previous ends.
    fn touching() -> Vec<(usize, usize)> {
        (0..100).map(|idx| (0x1000 + idx * 16, 16)).collect()
    }

    /// The check of the claims with a buffer of four, which takes 25 passes
    /// over a hundred claims.
    fn passes(blocks: Vec<(usize, usize)>) -> Result<(), ClaimOverlap> {
        check_claims_with::<4>(&Claims(blocks))
    }

    #[test]
    fn test_check_claims_with_touching_blocks_past_the_buffer_accepted() {
        assert_matches!(passes(touching()), Ok(()));
    }

    #[test]
    fn test_check_claims_with_first_and_last_claim_overlapping_refused() {
        let mut blocks = touching();
        blocks[99] = (0x1000 + 8, 16);

        assert_matches!(passes(blocks), Err(ClaimOverlap));
    }

    #[test]
    fn test_check_claims_with_last_block_of_a_pass_overlapped_by_the_next_refused() {
        let mut blocks = touching();
        // The fifth lowest block, first of the second pass, starts inside the
        // fourth, the last of the first pass.
        blocks[4] = (0x1000 + 3 * 16 + 8, 8);

        assert_matches!(passes(blocks), Err(ClaimOverlap));
    }

    #[test]
    fn test_check_claims_with_duplicate_start_of_the_highest_kept_refused() {
        let mut blocks = touching();
        // The fourth lowest start, the highest the first pass keeps, again
        // after the pass has kept it.
        blocks.push((0x1000 + 3 * 16, 8));

        assert_matches!(passes(blocks), Err(ClaimOverlap));
    }

    #[test]
    fn test_check_claims_with_duplicate_start_evicted_at_the_boundary_refused() {
        // Two blocks at one start fill the heap first, then lower blocks
        // evict the higher ones until one of the two is evicted while the
        // other stays the highest kept.
        let mut blocks = vec![(0x1030, 8), (0x1030, 16), (0x1040, 16), (0x1050, 16)];
        blocks.extend([(0x1000, 16), (0x1010, 16), (0x1020, 16)]);
        blocks.extend((0..93).map(|idx| (0x2000 + idx * 16, 16)));

        assert_matches!(passes(blocks), Err(ClaimOverlap));
    }

    #[test]
    fn test_check_claims_with_duplicate_of_the_last_start_of_a_pass_refused() {
        let mut blocks = touching();
        // The fourth lowest start once more, seen before the pass keeps any.
        blocks.insert(0, (0x1000 + 3 * 16, 16));

        assert_matches!(passes(blocks), Err(ClaimOverlap));
    }

    #[test]
    fn test_check_claims_with_lowest_block_first_past_the_buffer_accepted() {
        let mut blocks = touching()[1..5].to_vec();
        blocks.push(touching()[0]);

        assert_matches!(passes(blocks), Ok(()));
    }

    #[test]
    fn test_check_claims_with_first_claim_past_the_buffer_on_the_highest_refused() {
        let mut blocks = touching()[..4].to_vec();
        // Inside the fourth block, the highest of the full buffer.
        blocks.push((0x1000 + 3 * 16 + 8, 4));

        assert_matches!(passes(blocks), Err(ClaimOverlap));
    }

    #[test]
    fn test_check_claims_with_duplicate_starts_of_the_buffer_evicted_refused() {
        // The two highest of the full buffer start at one address, and a
        // lower block evicts one of them.
        let blocks = vec![(0x1030, 8), (0x1000, 16), (0x1030, 16), (0x1010, 16), (0x1020, 16)];

        assert_matches!(passes(blocks), Err(ClaimOverlap));
    }

    #[test]
    fn test_check_claims_with_duplicate_starts_of_the_buffer_kept_refused() {
        // The two lowest of the full buffer start at one address, and the
        // heap keeps both past a lower block evicting the highest.
        let blocks = vec![(0x1000, 8), (0x1000, 16), (0x1020, 16), (0x1030, 16), (0x1010, 16)];

        assert_matches!(passes(blocks), Err(ClaimOverlap));
    }

    #[test]
    fn test_check_claims_with_blocks_of_no_bytes_ignored() {
        let mut blocks = touching();
        // Inside and at the start of other blocks, and in the way of the heap.
        blocks.extend((0..100).map(|idx| (0x1000 + idx * 16 + idx % 16, 0)));
        blocks.rotate_right(50);

        assert_matches!(passes(blocks), Ok(()));
    }

    #[test]
    fn test_check_claims_with_order_and_buffer_change_no_verdict() {
        let mut overlapping = touching();
        overlapping[99] = (0x1000 + 8, 16);
        let mut duplicate = touching();
        duplicate.push((0x1000 + 50 * 16, 8));
        for (blocks, verdict) in [(touching(), true), (overlapping, false), (duplicate, false)] {
            let mut reversed = blocks.clone();
            reversed.reverse();
            // Every 37th of the blocks in turn, 37 being prime to their count.
            let shuffled = (0..blocks.len()).map(|idx| blocks[idx * 37 % blocks.len()]).collect();
            for order in [blocks.clone(), reversed, shuffled] {
                assert_eq!(verdict, passes(order.clone()).is_ok());
                assert_eq!(verdict, check_claims_with::<512>(&Claims(order)).is_ok());
            }
        }
    }
}
