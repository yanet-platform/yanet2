//! Values in many blocks: the chunks a component borrows, opened together in
//! a call, and the descriptor a record stores them by.

use core::{marker::PhantomData, ptr::NonNull, slice::GetDisjointMutError};

use yanet_shm::{rel::RelPtr, root::ShmRoot, shm::ShmLayout};

use crate::dp::{
    PerWorker,
    cx::PrepareCx,
    open::{Open, View},
    record::{Record, Storage},
};

/// A sequence in independent blocks, the record of a [`ChunksMut`] field: a
/// table of the blocks, the number of values and the nominal number of a
/// block. The control plane chooses both at runtime.
///
/// The table holds a relative offset per block, each based at its own entry.
/// A value never straddles two blocks. The last block holds only the
/// remaining elements, even when it is the only one. A null table holds no
/// values, whatever the counts say. A non-null table needs a positive chunk
/// length and one entry for each of the `len.div_ceil(chunk_len)` blocks.
///
/// A record placed for a worker, as by [`PerWorker`], holds its own
/// descriptor, so each worker's chunks are its own. Its handle is a
/// [`WorkerChunks`].
#[repr(C)]
pub struct Chunks<T> {
    table: RelPtr<isize>,
    len: u64,
    chunk_len: u64,
    // The values' type, which the table does not hold. Values move to the
    // worker that opens them, so the descriptor is `Send` only when they are.
    _element: PhantomData<T>,
}

impl<T> Chunks<T>
where
    T: Copy + ShmLayout,
{
    /// Bytes of the block of one chunk of the given number of values, zero
    /// when the values take no bytes, `None` when the size overflows.
    ///
    /// The values are rounded up to whole 128-byte lines, as a region's are.
    #[doc(hidden)]
    pub const fn chunk_block(len: usize) -> Option<usize> {
        PerWorker::<[T]>::region_block(len)
    }

    /// Address of the first value of the chunk block at the given address:
    /// the block's start.
    #[doc(hidden)]
    #[inline(always)]
    pub const fn first_element(block: usize) -> usize {
        PerWorker::<[T]>::first_element(block)
    }
}

// SAFETY: a frozen relative pointer and two unsigned counts, which accept
// every bit pattern, with word alignment and no drop. The table and the
// blocks belong to the record, and the values cannot own further storage.
unsafe impl<T> ShmLayout for Chunks<T> where T: Copy + ShmLayout {}

// SAFETY: the descriptor is frozen. Only the worker its record is placed for
// opens its chunks, and a call cannot leave that worker's thread. The values
// can move from the initializing thread to the worker.
unsafe impl<T> Sync for Chunks<T> where T: Copy + ShmLayout + Send {}

// SAFETY: preparation reads the three frozen words of the descriptor through
// raw pointers and nothing else. The handle claims every chunk it lends, the
// short last chunk included, and borrows nothing else.
unsafe impl<T> Record for Chunks<T>
where
    T: Copy + ShmLayout,
{
    type Prepared<'p> = WorkerChunks<'p, T>;

    #[inline(always)]
    unsafe fn prepare<'p>(record: *const Self, cx: &impl PrepareCx<'p>) -> WorkerChunks<'p, T> {
        let root = cx.graph().root();
        // SAFETY: the record is aligned and frozen, with the mapping's
        // provenance (caller contract). The relative pointer is a single
        // signed word, the size of which `yanet_shm` asserts.
        let (field, offset, len, chunk_len) = unsafe {
            let field = &raw const (*record).table;
            (
                field.addr(),
                field.cast::<isize>().read(),
                (&raw const (*record).len).read() as usize,
                (&raw const (*record).chunk_len).read() as usize,
            )
        };
        let len = if offset == 0 { 0 } else { len };
        WorkerChunks {
            chunks: ChunkRow {
                root,
                table: root,
                row: field.wrapping_add_signed(offset),
                count: if len == 0 { 0 } else { len.div_ceil(chunk_len) },
                chunk_len,
                len,
                split: Split::new(chunk_len, len),
                _element: PhantomData,
            },
            _brand: PhantomData,
        }
    }
}

// The control plane writes the words in this order. Preparation reads the
// relative pointer as the signed word it is.
const _: () = {
    use core::mem::offset_of;

    assert!(size_of::<Chunks<u64>>() == 24);
    assert!(align_of::<Chunks<u64>>() == 8);
    assert!(offset_of!(Chunks<u64>, table) == 0);
    assert!(offset_of!(Chunks<u64>, len) == 8);
    assert!(offset_of!(Chunks<u64>, chunk_len) == 16);
    assert!(size_of::<RelPtr<isize>>() == size_of::<isize>());
};

/// The chunks of a worker's [`Chunks`], made by that worker's prepare step and
/// kept in its prepared value; the handler's call opens it to a [`ChunksMut`]
/// with [`Cx::split`](crate::dp::Cx::split), which changes the values in
/// place.
///
/// A prepare step makes and stores the handle but cannot open it, as for a
/// [`WorkerSlice`](crate::dp::WorkerSlice):
///
/// ```compile_fail,E0133
/// # use yanet_sys::dp::{Chunks, CommitCx, Module, Open, PerWorker};
/// fn early<'p, M: Module<Config = PerWorker<Chunks<u64>>>>(cx: &CommitCx<'p, M>) {
///     let _ = cx.config().handle(cx).open().get_mut(0);
/// }
/// ```
///
/// Neither `Copy` nor `Clone`, as the one way to its chunks:
///
/// ```compile_fail,E0382
/// # use yanet_sys::dp::WorkerChunks;
/// fn twice(table: WorkerChunks<'_, u64>) -> [WorkerChunks<'_, u64>; 2] {
///     [table, table]
/// }
/// ```
///
/// Moved once, it is accepted:
///
/// ```
/// # use yanet_sys::dp::WorkerChunks;
/// fn once(table: WorkerChunks<'_, u64>) -> [WorkerChunks<'_, u64>; 1] {
///     [table]
/// }
/// ```
///
/// The handle is `Send` for `Send` values, as the prepared value travels from
/// the assigner thread to its worker. It claims every chunk, so a prepared
/// value of two handles lending one chunk refuses the generation with
/// `EINVAL`, which the publisher reports with the module or object and the
/// worker.
///
/// It has no shared-memory layout, so it is never a configuration field,
/// which would outlive the blocks it points into:
///
/// ```compile_fail,E0277
/// # use yanet_shm::shm::ShmLayout;
/// # use yanet_sys::dp::WorkerChunks;
/// fn layout<T: ShmLayout>() {}
/// layout::<WorkerChunks<'static, u64>>();
/// ```
pub struct WorkerChunks<'p, T> {
    chunks: ChunkRow<T>,
    // Invariant brand of the context that made the handle.
    _brand: PhantomData<fn(&'p ()) -> &'p ()>,
}

// SAFETY: the handle is addresses and counts and touches nothing by itself;
// only the call opens it, on the handle's worker; the values it reaches are
// `Send`, as they move to that worker's thread.
unsafe impl<T: Copy + ShmLayout + Send> Send for WorkerChunks<'_, T> {}

// SAFETY: it claims each of its chunks, the only memory it lends, reading the
// frozen table at the same entries on every walk.
unsafe impl<T: Copy + ShmLayout> Open for WorkerChunks<'_, T> {
    type Opened<'a>
        = ChunksMut<'a, T>
    where
        Self: 'a;

    #[inline(always)]
    unsafe fn open(&mut self) -> ChunksMut<'_, T> {
        ChunksMut {
            chunks: self.chunks,
            _values: PhantomData,
        }
    }

    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        let Self { chunks, .. } = self;
        for chunk in 0..chunks.count {
            let len = chunks.chunk_len.min(chunks.len - chunk * chunks.chunk_len);
            // SAFETY: a chunk of the handle's worker, below the record's count.
            let first = unsafe { chunks.first(chunk) };
            debug_assert!(
                size_of::<T>() == 0 || first.is_multiple_of(128),
                "per-worker chunk off a 128-byte line"
            );
            claim(first, len * size_of::<T>());
        }
    }
}

/// The chunks of a worker opened for the handler's call, addressed by one
/// index and changed in place. Padding after the last value is inaccessible.
///
/// What it gives borrows it, mutably for [`Self::get_mut`], so a value is not
/// given twice at once. [`Self::get_disjoint_mut`] gives several distinct
/// values at once. Each lookup reads one table entry. A power-of-two
/// nominal width selects a shift, even for a short final chunk. Other
/// widths use reciprocal multiplication for up to 2^32 values per worker
/// and division for larger runs.
///
/// Host tests and benchmarks build the same view over memory of their own with
/// [`Self::new`], [`Self::with_chunk_len`] or, with unused values between
/// the chunks, [`Self::with_gaps`]. Its chunks are then aligned for `T` only.
///
/// A value it gives lives no longer than the view:
///
/// ```compile_fail,E0499
/// # use yanet_sys::dp::ChunksMut;
/// fn both(values: &mut ChunksMut<'_, u64>) {
///     let first = values.get_mut(0);
///     let second = values.get_mut(1);
///     drop((first, second));
/// }
/// ```
pub struct ChunksMut<'a, T> {
    chunks: ChunkRow<T>,
    // The worker's chunks, lent to the view for the call, or the caller's
    // values and table, lent for the view's life.
    _values: PhantomData<&'a mut [T]>,
}

// SAFETY: the view lends its values as `&mut [T]` would. The table it reads
// is frozen configuration, or the caller's table, which the view borrows
// mutably and only reads.
unsafe impl<T: Send> Send for ChunksMut<'_, T> {}

// SAFETY: as above, shared access gives shared values only and reads the
// table only.
unsafe impl<T: Sync> Sync for ChunksMut<'_, T> {}

impl<'a, T> ChunksMut<'a, T> {
    /// A view over the caller's values, split evenly into as many chunks as
    /// the table has entries, `None` when they do not split evenly.
    ///
    /// The view borrows both for its life. It fills the table with what it
    /// needs to find each chunk and reads it at each access, and the table's
    /// contents are unspecified. An empty table gives an empty view for no
    /// values and none for any other.
    ///
    /// ```
    /// #![forbid(unsafe_code)]
    /// use yanet_sys::dp::ChunksMut;
    ///
    /// let mut values = [0u64; 12];
    /// let mut table = [0isize; 3];
    /// let mut view = ChunksMut::new(&mut values, &mut table).expect("three chunks of four");
    /// *view.get_mut(5).expect("a value of the second chunk") += 1;
    /// assert_eq!(None, view.get(12));
    /// assert_eq!(1, values[5]);
    ///
    /// assert!(ChunksMut::new(&mut [0u64; 10], &mut [0isize; 3]).is_none());
    /// ```
    ///
    /// The table stays borrowed while the view lives:
    ///
    /// ```compile_fail,E0506
    /// # use yanet_sys::dp::ChunksMut;
    /// let mut values = [0u64; 4];
    /// let mut table = [0isize; 2];
    /// let view = ChunksMut::new(&mut values, &mut table).expect("two chunks of two");
    /// table[0] = 0;
    /// drop(view);
    /// ```
    ///
    /// So do the values:
    ///
    /// ```compile_fail,E0503
    /// # use yanet_sys::dp::ChunksMut;
    /// let mut values = [0u64; 4];
    /// let mut table = [0isize; 2];
    /// let view = ChunksMut::new(&mut values, &mut table).expect("two chunks of two");
    /// let first = values[0];
    /// drop((view, first));
    /// ```
    pub fn new(values: &'a mut [T], table: &'a mut [isize]) -> Option<Self> {
        let count = table.len();
        let len = values.len();
        if !len.is_multiple_of(count) {
            return None;
        }
        let chunk_len = len.checked_div(count).unwrap_or(0);
        Some(Self::from_parts(values, table, len, chunk_len, chunk_len))
    }

    /// Borrows the caller's storage with a chosen full chunk length and a
    /// possibly shorter final chunk. Requires a positive length and exactly
    /// one table entry per chunk, none for empty storage.
    pub fn with_chunk_len(values: &'a mut [T], table: &'a mut [isize], chunk_len: usize) -> Option<Self> {
        if chunk_len == 0 || table.len() != values.len().div_ceil(chunk_len) {
            return None;
        }
        Some(Self::from_parts(values, table, values.len(), chunk_len, chunk_len))
    }

    /// Borrows the caller's storage as chunks of a chosen full length with
    /// `gap` unused values after each but the last, as blocks of their own lie
    /// apart in shared memory: one chunk per table entry, each full but the
    /// last, which holds the values past the last gap.
    ///
    /// Returns `None` for a zero chunk length and for values that end before
    /// the last chunk starts or past its full length. An empty table takes
    /// no values. The view reads the values of the chunks only, and the
    /// values in the gaps stay as they are.
    ///
    /// ```
    /// #![forbid(unsafe_code)]
    /// use yanet_sys::dp::ChunksMut;
    ///
    /// // Chunks of three, three and two values, with one unused value after
    /// // each of the first two.
    /// let mut values = [1u64, 2, 3, 0, 4, 5, 6, 0, 7, 8];
    /// let mut table = [0isize; 3];
    /// let mut view = ChunksMut::with_gaps(&mut values, &mut table, 3, 1).expect("three chunks");
    /// assert_eq!(8, view.len());
    /// *view
    ///     .get_mut(3)
    ///     .expect("the first value of the second chunk") += 10;
    /// assert_eq!(Some(&8), view.get(7));
    /// assert_eq!(None, view.get(8));
    /// assert_eq!([1, 2, 3, 0, 14, 5, 6, 0, 7, 8], values);
    ///
    /// // The last chunk would start in the gap, or hold more than three.
    /// assert!(ChunksMut::with_gaps(&mut [0u64; 7], &mut [0isize; 3], 3, 1).is_none());
    /// assert!(ChunksMut::with_gaps(&mut [0u64; 12], &mut [0isize; 3], 3, 1).is_none());
    /// ```
    pub fn with_gaps(values: &'a mut [T], table: &'a mut [isize], chunk_len: usize, gap: usize) -> Option<Self> {
        if chunk_len == 0 {
            return None;
        }
        let Some(full) = table.len().checked_sub(1) else {
            return values
                .is_empty()
                .then(|| Self::from_parts(values, table, 0, chunk_len, chunk_len));
        };
        let stride = chunk_len.checked_add(gap)?;
        let last = values.len().checked_sub(full.checked_mul(stride)?)?;
        if last == 0 || last > chunk_len {
            return None;
        }
        Some(Self::from_parts(
            values,
            table,
            full * chunk_len + last,
            chunk_len,
            stride,
        ))
    }

    /// The view of `len` values in chunks of `chunk_len`, the first value of
    /// each `stride` values after the previous one's.
    fn from_parts(values: &'a mut [T], table: &'a mut [isize], len: usize, chunk_len: usize, stride: usize) -> Self {
        let count = table.len();
        let values = NonNull::from(values).cast::<u8>();
        for (chunk, entry) in table.iter_mut().enumerate() {
            let first = values.addr().get() + chunk * stride * size_of::<T>();
            *entry = first.wrapping_sub(core::ptr::from_ref(entry).addr()).cast_signed();
        }
        let table = NonNull::from(table).cast::<u8>();
        Self {
            chunks: ChunkRow {
                root: ShmRoot::from_mapping(values),
                table: ShmRoot::from_mapping(table),
                row: table.addr().get(),
                count,
                chunk_len,
                len,
                split: Split::new(chunk_len, len),
                _element: PhantomData,
            },
            _values: PhantomData,
        }
    }

    /// Number of values in all chunks.
    #[inline(always)]
    pub fn len(&self) -> usize {
        self.chunks.len
    }

    /// Whether the chunks hold no value.
    #[inline(always)]
    pub fn is_empty(&self) -> bool {
        self.chunks.len == 0
    }

    /// The value at the index, `None` past the values.
    #[inline(always)]
    pub fn get(&self, idx: usize) -> Option<&T> {
        let value = self.chunks.value(idx)?;
        // SAFETY: the view's value, under its shared borrow. The handle that
        // opened the view claimed its chunk, which the commit gave this call
        // alone, written whole by the build and aligned for `T` (attach:
        // per-worker, frozen, reclaim). A view over caller memory borrows the
        // caller's initialized values mutably for its life instead.
        Some(unsafe { &*value })
    }

    /// The value at the index, mutably, `None` past the values.
    #[inline(always)]
    pub fn get_mut(&mut self, idx: usize) -> Option<&mut T> {
        let value = self.chunks.value(idx)?;
        // SAFETY: as for `get`, under the view's mutable borrow, so the value
        // is given once at a time.
        Some(unsafe { &mut *value })
    }

    /// The values at the indices, mutably and all at once, in the order of
    /// the indices, as [`slice::get_disjoint_mut`] gives them.
    ///
    /// It refuses an index past the values or one equal to an earlier index,
    /// checking each index in turn as a slice does. It compares each index
    /// with every earlier one, which suits a few indices.
    ///
    /// ```
    /// #![forbid(unsafe_code)]
    /// use core::slice::GetDisjointMutError;
    ///
    /// use yanet_sys::dp::ChunksMut;
    ///
    /// let mut values = [1u64, 2, 3, 4, 5, 6];
    /// let mut table = [0isize; 2];
    /// let mut view = ChunksMut::new(&mut values, &mut table).expect("two chunks of three");
    /// let [last, first] = view
    ///     .get_disjoint_mut([5, 0])
    ///     .expect("values of both chunks");
    /// *first += *last;
    /// assert_eq!(
    ///     Err(GetDisjointMutError::OverlappingIndices),
    ///     view.get_disjoint_mut([1, 1]).map(drop)
    /// );
    /// assert_eq!(
    ///     Err(GetDisjointMutError::IndexOutOfBounds),
    ///     view.get_disjoint_mut([1, 6]).map(drop)
    /// );
    /// assert_eq!([7, 2, 3, 4, 5, 6], values);
    /// ```
    ///
    /// The values it gives borrow the view as one value does:
    ///
    /// ```compile_fail,E0499
    /// # use yanet_sys::dp::ChunksMut;
    /// fn three(values: &mut ChunksMut<'_, u64>) {
    ///     let pair = values.get_disjoint_mut([0, 1]);
    ///     let third = values.get_mut(2);
    ///     drop((pair, third));
    /// }
    /// ```
    #[inline(always)]
    pub fn get_disjoint_mut<const N: usize>(
        &mut self,
        indices: [usize; N],
    ) -> Result<[&mut T; N], GetDisjointMutError> {
        let mut values = [core::ptr::null_mut(); N];
        for (at, (&idx, value)) in indices.iter().zip(&mut values).enumerate() {
            *value = self.chunks.value(idx).ok_or(GetDisjointMutError::IndexOutOfBounds)?;
            if indices[..at].contains(&idx) {
                return Err(GetDisjointMutError::OverlappingIndices);
            }
        }
        // SAFETY: as for `get_mut`, each a value of the view under its mutable
        // borrow. Distinct indices give distinct values. A value never
        // straddles two chunks, and the commit refuses a handle two of whose
        // chunks overlap, as the handle claims each. A caller's chunks are
        // disjoint runs of one borrowed slice. Values that take no bytes
        // overlap none.
        Ok(values.map(|value| unsafe { &mut *value }))
    }
}

impl<T> View for ChunksMut<'_, T> {
    type Prepared<'p>
        = WorkerChunks<'p, T>
    where
        Self: 'p;
}

impl<T> Storage for ChunksMut<'_, T> {
    type Record = Chunks<T>;
}

/// The addresses of a worker's chunks, or of a caller's: its row of the table
/// and how an index splits into a chunk and a place in it.
struct ChunkRow<T> {
    // Provenance of the values.
    root: ShmRoot,
    // Provenance of the table, the values' own for a field's chunks.
    table: ShmRoot,
    // The first entry of the worker's table, or of a caller's table.
    row: usize,
    count: usize,
    chunk_len: usize,
    // Exact bound, excluding any padding after the final value.
    len: usize,
    split: Split,
    _element: PhantomData<fn() -> T>,
}

impl<T> Clone for ChunkRow<T> {
    #[inline(always)]
    fn clone(&self) -> Self {
        *self
    }
}

impl<T> Copy for ChunkRow<T> {}

impl<T> ChunkRow<T> {
    /// Address of the first value of the chunk.
    ///
    /// # Safety
    ///
    /// The chunk is below the count, of a field with a table or of a caller's
    /// table.
    #[inline(always)]
    unsafe fn first(&self, chunk: usize) -> usize {
        let entry = self.row.wrapping_add(chunk.wrapping_mul(size_of::<isize>()));
        // SAFETY: attach: per-worker, frozen. The table of the record placed
        // for the handle's worker holds an entry per chunk, written whole by
        // the build, aligned, and frozen with the configuration (caller
        // contract for the chunk). A caller's table holds an entry per chunk,
        // written by the view's constructor and borrowed by the view for its
        // life.
        let offset = unsafe { self.table.ptr::<isize>(entry).read() };
        entry.wrapping_add_signed(offset)
    }

    /// Pointer to the value at the index, `None` past the values.
    #[inline(always)]
    fn value(&self, idx: usize) -> Option<*mut T> {
        if idx >= self.len {
            return None;
        }
        let (chunk, place) = self.split.locate(idx, self.chunk_len);
        debug_assert!(
            chunk < self.count && place < self.chunk_len,
            "an index split off its chunk"
        );
        // SAFETY: an index below the total lies in a chunk below the count.
        let first = unsafe { self.first(chunk) };
        let value = self
            .root
            .ptr::<T>(first.wrapping_add(place.wrapping_mul(size_of::<T>())));
        debug_assert!(value.is_aligned(), "misaligned per-worker chunk value");
        // A value of the chunk, not at address zero (attach: per-worker), or
        // of the caller's values.
        Some(value)
    }
}

/// How an index of a value splits into its chunk and its place there,
/// chosen once for the chunks' length.
#[derive(Clone, Copy, Debug)]
enum Split {
    /// A power-of-two length: the chunk is the index shifted right by the
    /// length's bits.
    Shift(u32),
    /// Another length, with every index below `2^32`: the chunk is the high
    /// word of the index times `⌈2^64 / len⌉`, which is exact for 32-bit
    /// indices and lengths.
    Reciprocal(u64),
    /// Any other length: a division.
    Divide,
}

impl Split {
    /// The split of the indices below `total` into chunks of `len` values.
    #[inline(always)]
    fn new(len: usize, total: usize) -> Self {
        if len.is_power_of_two() {
            Self::Shift(len.trailing_zeros())
        } else if len != 0 && (total as u64) <= 1 << 32 {
            Self::Reciprocal((u64::MAX / len as u64).wrapping_add(1))
        } else {
            Self::Divide
        }
    }

    /// The chunk and the place in it of an index below the split's total.
    #[inline(always)]
    fn locate(self, idx: usize, len: usize) -> (usize, usize) {
        match self {
            Self::Shift(bits) => (idx >> bits, idx & len.wrapping_sub(1)),
            Self::Reciprocal(magic) => {
                let chunk = ((u128::from(magic) * idx as u128) >> 64) as usize;
                (chunk, idx.wrapping_sub(chunk.wrapping_mul(len)))
            }
            Self::Divide => (idx / len, idx % len),
        }
    }
}

#[cfg(test)]
mod tests {
    use core::{assert_matches, slice::GetDisjointMutError};

    use super::{ChunksMut, Split};

    /// Chunk lengths of every kind: powers of two, small odd and even ones,
    /// the counts of 104- and 152-byte values in a 64 MiB block, and the
    /// largest 32-bit ones.
    const LENGTHS: [usize; 12] = [
        1,
        2,
        3,
        7,
        12,
        100,
        1 << 20,
        645_277,
        441_505,
        (1 << 31) - 1,
        (1 << 31) + 1,
        u32::MAX as usize,
    ];

    /// Indices below `2^32` that reach the ends of chunks and of the range.
    fn indices(len: usize) -> impl Iterator<Item = usize> {
        let edges = [0, 1, len - 1, len, len + 1, 2 * len - 1, 2 * len];
        let spread = (0..4096u64).map(|step| (step * 1_048_573 + step * step * 977) as usize);
        let top = [u32::MAX as usize - 1, u32::MAX as usize];
        edges
            .into_iter()
            .chain(spread)
            .chain(top)
            .filter(|&idx| idx <= u32::MAX as usize)
    }

    #[test]
    fn test_split_locate_matches_division_for_32_bit_indices() {
        for len in LENGTHS {
            let split = Split::new(len, 1 << 32);
            if len.is_power_of_two() {
                assert_matches!(split, Split::Shift(_));
            } else {
                assert_matches!(split, Split::Reciprocal(_));
            }
            for idx in indices(len) {
                assert_eq!((idx / len, idx % len), split.locate(idx, len), "{idx} / {len}");
            }
        }
    }

    #[test]
    fn test_split_locate_matches_division_past_32_bit_totals() {
        for len in [3, 100, 645_277] {
            let split = Split::new(len, (1 << 32) + 1);
            assert_matches!(split, Split::Divide);
            for idx in [0, len, u32::MAX as usize + 7, 1 << 40] {
                assert_eq!((idx / len, idx % len), split.locate(idx, len));
            }
        }
    }

    /// Asserts that each index of a view over `len` values at `base` reaches
    /// the value of that index, and that the index past them reaches none.
    fn assert_reaches(view: &mut ChunksMut<'_, u64>, base: usize, len: usize) {
        assert_eq!(len, view.len());
        for idx in 0..len {
            let value = view.get_mut(idx).map(|value| core::ptr::from_mut(value).addr());
            assert_eq!(Some(base + idx * size_of::<u64>()), value, "index {idx}");
        }
        assert_eq!(None, view.get_mut(len));
    }

    #[test]
    fn test_chunks_mut_new_splits_twelve_values_into_three_chunks_by_shift() {
        let mut values = [0u64; 12];
        let base = values.as_ptr().addr();
        let mut table = [0; 3];
        let mut view = ChunksMut::new(&mut values, &mut table).expect("an even split");
        assert_matches!(
            (view.chunks.count, view.chunks.chunk_len, view.chunks.split),
            (3, 4, Split::Shift(2))
        );
        assert_reaches(&mut view, base, 12);
    }

    #[test]
    fn test_chunks_mut_new_splits_nine_values_into_three_chunks_by_reciprocal() {
        let mut values = [0u64; 9];
        let base = values.as_ptr().addr();
        let mut table = [0; 3];
        let mut view = ChunksMut::new(&mut values, &mut table).expect("an even split");
        assert_matches!(
            (view.chunks.count, view.chunks.chunk_len, view.chunks.split),
            (3, 3, Split::Reciprocal(_))
        );
        assert_reaches(&mut view, base, 9);
    }

    #[test]
    fn test_chunks_mut_new_one_entry_holds_every_value_in_one_chunk() {
        let mut values = [0u64; 5];
        let base = values.as_ptr().addr();
        let mut table = [0; 1];
        let mut view = ChunksMut::new(&mut values, &mut table).expect("an even split");
        assert_matches!((view.chunks.count, view.chunks.chunk_len), (1, 5));
        assert_reaches(&mut view, base, 5);
    }

    #[test]
    fn test_chunks_mut_new_no_values_and_no_entries_give_an_empty_view() {
        let view = ChunksMut::<u64>::new(&mut [], &mut []).expect("an empty split");
        assert_eq!(0, view.len());
        assert_eq!(None, view.get(0));
    }

    #[test]
    fn test_chunks_mut_new_refuses_values_that_do_not_split_evenly() {
        assert_matches!(ChunksMut::new(&mut [0u64; 10], &mut [0; 3]).map(drop), None);
    }

    #[test]
    fn test_chunks_mut_new_refuses_values_without_table_entries() {
        assert_matches!(ChunksMut::new(&mut [0u64; 2], &mut []).map(drop), None);
    }

    #[test]
    fn test_chunks_mut_explicit_width_addresses_only_the_logical_run() {
        for (len, width, count) in [
            (3, 8, 1),
            (8, 4, 2),
            (11, 4, 3),
            (8, 3, 3),
            (9, 4, 3),
            (1, usize::MAX, 1),
        ] {
            let mut values = [0u64; 11];
            let base = values.as_ptr().addr();
            let mut table = [0; 3];
            let mut view = ChunksMut::with_chunk_len(&mut values[..len], &mut table[..count], width).unwrap();
            assert_reaches(&mut view, base, len);
            assert_eq!(None, view.get(len));
            assert_matches!(
                view.get_disjoint_mut([len - 1, len]),
                Err(GetDisjointMutError::IndexOutOfBounds)
            );
            assert_matches!(
                view.get_disjoint_mut([len - 1, len - 1]),
                Err(GetDisjointMutError::OverlappingIndices)
            );
            if width < len {
                let [left, right] = view.get_disjoint_mut([width - 1, len - 1]).unwrap();
                *left = 7;
                *right = 19;
                assert_eq!(Some(&7), view.get(width - 1));
                assert_eq!(Some(&19), view.get(len - 1));
            }
        }
    }

    #[test]
    fn test_chunks_mut_explicit_width_requires_one_entry_per_chunk() {
        let mut values = [0u64; 8];
        assert_matches!(ChunksMut::with_chunk_len(&mut values, &mut [0; 3], 0).map(drop), None);
        assert_matches!(ChunksMut::with_chunk_len(&mut values, &mut [0; 2], 3).map(drop), None);
        assert_matches!(ChunksMut::with_chunk_len(&mut values, &mut [0; 4], 3).map(drop), None);
        assert!(
            ChunksMut::<u64>::with_chunk_len(&mut [], &mut [], 3)
                .unwrap()
                .is_empty()
        );
    }

    #[test]
    fn test_chunks_mut_with_gaps_requires_a_last_chunk_after_the_last_gap() {
        let mut values = [0u64; 8];
        assert_matches!(ChunksMut::with_gaps(&mut values, &mut [0; 2], 0, 1).map(drop), None);
        // Two chunks of three and their gaps take all eight values.
        assert_matches!(ChunksMut::with_gaps(&mut values, &mut [0; 3], 3, 1).map(drop), None);
        assert_matches!(ChunksMut::with_gaps(&mut values, &mut [], 3, 1).map(drop), None);
        assert!(ChunksMut::<u64>::with_gaps(&mut [], &mut [], 3, 1).unwrap().is_empty());
    }

    #[test]
    fn test_chunks_mut_with_gaps_without_a_gap_matches_explicit_width() {
        for (len, width, count) in [
            (3, 8, 1),
            (8, 4, 2),
            (11, 4, 3),
            (8, 3, 3),
            (9, 4, 3),
            (8, 3, 2),
            (8, 3, 4),
        ] {
            let mut values = [0u64; 11];
            let base = values.as_ptr().addr();
            let mut table = [0; 4];
            let gaps = ChunksMut::with_gaps(&mut values[..len], &mut table[..count], width, 0);
            let explicit = ChunksMut::with_chunk_len(&mut [0u64; 11][..len], &mut [0; 4][..count], width).is_some();
            assert_eq!(explicit, gaps.is_some(), "{len} values in {count} chunks of {width}");
            if let Some(mut view) = gaps {
                assert_reaches(&mut view, base, len);
            }
        }
    }

    #[test]
    fn test_chunks_mut_with_gaps_get_disjoint_mut_skips_the_gaps() {
        let mut values = [0u64; 10];
        let mut table = [0; 3];
        let mut view = ChunksMut::with_gaps(&mut values, &mut table, 3, 1).expect("three chunks");
        let [first, second, third] = view.get_disjoint_mut([2, 3, 7]).expect("three values");
        *first = 1;
        *second = 2;
        *third = 3;
        assert_matches!(
            view.get_disjoint_mut([7, 8]),
            Err(GetDisjointMutError::IndexOutOfBounds)
        );
        assert_eq!([0, 0, 1, 0, 2, 0, 0, 0, 0, 3], values);
    }

    #[test]
    fn test_chunks_mut_writes_reach_the_caller_values() {
        let mut values = [0u64; 9];
        let mut table = [0; 3];
        let mut view = ChunksMut::new(&mut values, &mut table).expect("an even split");
        for idx in 0..9 {
            *view.get_mut(idx).expect("a value") = 10 * idx as u64 + 1;
        }
        assert_eq!([1, 11, 21, 31, 41, 51, 61, 71, 81], values);
    }

    /// Verifies that for every pair and triple of indices up to past the
    /// values, a view of three chunks gives the values at the places a slice
    /// of as many values gives, or refuses the indices as the slice does.
    #[test]
    fn test_chunks_mut_get_disjoint_mut_matches_a_slice() {
        let mut values = [0u64; 9];
        let base = values.as_ptr().addr();
        let mut table = [0; 3];
        let mut view = ChunksMut::new(&mut values, &mut table).expect("an even split");
        let mut slice = [0u64; 9];
        let slice_base = slice.as_ptr().addr();
        /// The place of each value among values starting at the base.
        fn places<const N: usize>(values: [&mut u64; N], base: usize) -> [usize; N] {
            values.map(|value| (core::ptr::from_mut(value).addr() - base) / size_of::<u64>())
        }
        for first in 0..=10 {
            for second in 0..=10 {
                let indices = [first, second];
                assert_eq!(
                    slice.get_disjoint_mut(indices).map(|values| places(values, slice_base)),
                    view.get_disjoint_mut(indices).map(|values| places(values, base)),
                    "{indices:?}"
                );
                for third in 0..=9 {
                    let indices = [first, second, third];
                    assert_eq!(
                        slice.get_disjoint_mut(indices).map(|values| places(values, slice_base)),
                        view.get_disjoint_mut(indices).map(|values| places(values, base)),
                        "{indices:?}"
                    );
                }
            }
        }
    }

    #[test]
    fn test_chunks_mut_get_disjoint_mut_writes_reach_values_of_two_chunks() {
        let mut values = [0u64; 9];
        let mut table = [0; 3];
        let mut view = ChunksMut::new(&mut values, &mut table).expect("an even split");
        let [start, end] = view.get_disjoint_mut([3, 2]).expect("two values");
        *start = 1;
        *end = 2;
        assert_eq!([0, 0, 2, 1, 0, 0, 0, 0, 0], values);
    }

    #[test]
    fn test_chunks_mut_get_disjoint_mut_of_an_empty_view_gives_only_no_values() {
        let mut view = ChunksMut::<u64>::new(&mut [], &mut []).expect("an empty split");
        assert_matches!(view.get_disjoint_mut([]), Ok([]));
        assert_matches!(view.get_disjoint_mut([0]), Err(GetDisjointMutError::IndexOutOfBounds));
    }
}
