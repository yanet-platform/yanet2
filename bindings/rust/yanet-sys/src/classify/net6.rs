//! IPv6 interval indexes and their paged join table.

use core::{
    array,
    mem::{align_of, offset_of, size_of},
};

use yanet_shm::resolve::Resolve;

use super::{Cells, ContextSlot, Net6Attr, Node, NodeRef};
use crate::{
    bindings::{
        self, FILTER_NET6_CHILD as CHILD, FILTER_NET6_LEAF as LEAF, FILTER_NET6_OFFSET as OFFSET,
        FILTER_NET6_ROW_MARK as ROW_MARK,
    },
    dp::{PrepareCx, Refusal},
};

const PAGE_SIZE: usize = bindings::FILTER_NET6_PAGE_SIZE as usize;

#[repr(C)]
pub(super) struct Array {
    _memory_context: ContextSlot,
    words: Cells,
}

#[derive(Clone, Copy, Default)]
#[repr(C)]
pub(super) struct Shape {
    rows: u32,
    columns: u32,
    page_count: u32,
    wide_pages: u8,
    wide_classes: u8,
    hi_shift: u8,
    lo_shift: u8,
}

const _: () = {
    type A = bindings::classify_net6_array;
    type C = bindings::classify_attr_net6;
    assert!(size_of::<Array>() == size_of::<A>());
    assert!(align_of::<Array>() == align_of::<A>());
    assert!(size_of::<Array>() == size_of::<ContextSlot>() + size_of::<Cells>());
    assert!(offset_of!(Array, _memory_context) == offset_of!(A, memory_context));
    assert!(offset_of!(Array, words) == offset_of!(A, words));
    assert!(offset_of!(Net6Attr, hi) == offset_of!(C, hi));
    assert!(offset_of!(Net6Attr, lo) == offset_of!(C, lo));
    assert!(offset_of!(Net6Attr, comb) == offset_of!(C, comb));
    assert!(offset_of!(Net6Attr, shape.rows) == offset_of!(C, rows));
    assert!(offset_of!(Net6Attr, shape.columns) == offset_of!(C, columns));
    assert!(offset_of!(Net6Attr, shape.page_count) == offset_of!(C, page_count));
    assert!(offset_of!(Net6Attr, shape.wide_pages) == offset_of!(C, wide_pages));
    assert!(offset_of!(Net6Attr, shape.wide_classes) == offset_of!(C, wide_classes));
    assert!(offset_of!(Net6Attr, shape.hi_shift) == offset_of!(C, hi_shift));
    assert!(offset_of!(Net6Attr, shape.lo_shift) == offset_of!(C, lo_shift));
    assert!(size_of::<Net6Attr>() == 3 * size_of::<Array>() + 3 * size_of::<u32>() + 4);
};

const _: fn(&bindings::classify_net6_array) -> (*mut bindings::memory_context, &bindings::shm_vmap_desc) =
    |array| (array.memory_context, &array.words);
const _: fn(
    &bindings::classify_attr_net6,
) -> (
    &bindings::classify_net6_array,
    &bindings::classify_net6_array,
    &bindings::classify_net6_array,
) = |attr| (&attr.hi, &attr.lo, &attr.comb);

/// The index of one address half. Each child consumes another byte, and a
/// leaf holds up to two boundaries and the three values they separate.
struct Index<'p> {
    words: &'p [u32],
    shift: u8,
}

impl<'p> Index<'p> {
    fn new(words: &'p [u32], shift: u8) -> Result<Self, Refusal> {
        if !matches!(shift, 48 | 56) || words.len() < 1 << (64 - shift) {
            return Err(Refusal::INVALID);
        }
        Ok(Self { words, shift })
    }

    // Load one level for all active keys before following any child.
    // Completed searches keep their slots while deeper ones advance.
    #[inline]
    fn lookup<const N: usize>(&self, keys: [u64; N], active: [bool; N]) -> [Option<u32>; N] {
        let mut shift = self.shift;
        let mut slots: [_; N] = array::from_fn(|i| {
            if active[i] {
                self.words.get((keys[i] >> shift) as usize).copied()
            } else {
                Some(0)
            }
        });
        while let Some(next) = shift.checked_sub(8) {
            shift = next;
            let mut advanced = false;
            for (slot, key) in slots.iter_mut().zip(keys) {
                if let Some(word) = *slot
                    && word >= CHILD
                {
                    let byte = (key >> shift) as u8;
                    *slot = self.words.get((word & OFFSET) as usize + usize::from(byte)).copied();
                    advanced = true;
                }
            }
            if !advanced {
                break;
            }
        }
        array::from_fn(|i| self.value(slots[i]?, keys[i]))
    }

    #[inline]
    fn value(&self, slot: u32, key: u64) -> Option<u32> {
        if slot < LEAF {
            return Some(slot);
        }
        if slot >= CHILD {
            return None;
        }
        let offset = (slot & OFFSET) as usize;
        let leaf = self.words.get(offset..offset + 8)?;
        let first = u64::from(leaf[0]) | u64::from(leaf[1]) << 32;
        let second = u64::from(leaf[2]) | u64::from(leaf[3]) << 32;
        Some(leaf[4 + usize::from(key >= first) + usize::from(key >= second)])
    }
}

struct Entries<'p> {
    words: &'p [u32],
    wide: bool,
}

impl Entries<'_> {
    #[inline]
    fn get(&self, idx: usize) -> Option<u32> {
        if self.wide {
            self.words.get(idx).copied()
        } else {
            Some((self.words.get(idx / 2)? >> (16 * (idx % 2))) & 0xffff)
        }
    }
}

impl Shape {
    fn stride(self) -> usize {
        (self.columns as usize).div_ceil(PAGE_SIZE)
    }

    fn directory_words(self) -> Result<usize, Refusal> {
        let entries = self.rows as usize * self.stride();
        if self.rows > ROW_MARK
            || self.columns > ROW_MARK
            || (self.rows == 0) != (self.columns == 0)
            || (entries == 0) != (self.page_count == 0)
            || self.page_count as usize > entries
            || self.wide_pages != u8::from(self.page_count > 1 << 16)
            || self.wide_classes > 1
            || (entries == 0 && self.wide_classes != 0)
        {
            return Err(Refusal::INVALID);
        }
        Ok(if self.wide_pages == 0 {
            entries.div_ceil(2)
        } else {
            entries
        })
    }
}

struct Table<'p> {
    directory: Entries<'p>,
    pool: Entries<'p>,
    stride: usize,
    pages: usize,
}

impl<'p> Table<'p> {
    fn new(words: &'p [u32], shape: Shape) -> Result<Self, Refusal> {
        let directory_words = shape.directory_words()?;
        let cells = shape.page_count as usize * PAGE_SIZE;
        let pool_words = if shape.wide_classes == 0 { cells / 2 } else { cells };
        if words.len() != pool_words + directory_words {
            return Err(Refusal::INVALID);
        }
        let (pool, directory) = words.split_at(pool_words);
        Ok(Self {
            directory: Entries {
                words: directory,
                wide: shape.wide_pages != 0,
            },
            pool: Entries {
                words: pool,
                wide: shape.wide_classes != 0,
            },
            stride: shape.stride(),
            pages: shape.page_count as usize,
        })
    }

    #[inline]
    fn get(&self, row: u32, column: u32) -> Option<u32> {
        let page = self
            .directory
            .get(row as usize * self.stride + column as usize / PAGE_SIZE)?;
        // Page zero is the last page before the directory.
        let index = self.pages.checked_sub(page as usize + 1)?;
        self.pool.get(index * PAGE_SIZE + column as usize % PAGE_SIZE)
    }
}

/// The interval indexes and join table resolved by [`Node::prepare`].
pub struct Net6Ref<'p> {
    hi: Index<'p>,
    lo: Index<'p>,
    comb: Table<'p>,
}

impl Node for Net6Attr {
    type Prepared<'p> = Net6Ref<'p>;

    fn prepare<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<Net6Ref<'p>, Refusal> {
        let hi = self.hi.words.resolve(cx)?;
        let lo = self.lo.words.resolve(cx)?;
        let cells = self.comb.words.resolve(cx)?;
        let shape = self.shape;
        let comb = Table::new(cells, shape)?;
        if hi.is_empty() && lo.is_empty() && cells.is_empty() && shape.hi_shift == 0 && shape.lo_shift == 0 {
            return Ok(Net6Ref {
                hi: Index { words: hi, shift: 0 },
                lo: Index { words: lo, shift: 0 },
                comb,
            });
        }
        Ok(Net6Ref {
            hi: Index::new(hi, shape.hi_shift)?,
            lo: Index::new(lo, shape.lo_shift)?,
            comb,
        })
    }
}

impl Net6Ref<'_> {
    // The window bounds scratch space independently of the caller's burst.
    const LANES: usize = 8;

    #[inline]
    fn window<const N: usize>(&self, keys: [[u8; 16]; N], len: usize) -> [u32; N] {
        let keys = keys.map(u128::from_be_bytes);
        let active = array::from_fn(|i| i < len);
        let mut rows = self.hi.lookup(keys.map(|key| (key >> 64) as u64), active);
        let split = rows.map(|row| row.is_some_and(|value| value & ROW_MARK != 0));
        if split.contains(&true) {
            let columns = self.lo.lookup(keys.map(|key| key as u64), split);
            for i in 0..N {
                if split[i] {
                    rows[i] = rows[i]
                        .zip(columns[i])
                        .and_then(|(row, col)| self.comb.get(row & OFFSET, col));
                }
            }
        }
        rows.map(|row| row.unwrap_or(u32::MAX))
    }
}

impl<'p> NodeRef<'p> for Net6Ref<'p> {
    type Key = [u8; 16];

    fn class(&self, _: &impl Resolve<'p>, addr: [u8; 16]) -> u32 {
        self.window([addr], 1)[0]
    }

    #[inline]
    fn classes<T>(&self, cx: &impl Resolve<'p>, items: &[T], key: impl Fn(&T) -> Self::Key, classes: &mut [u32]) {
        let len = items.len().min(classes.len());
        let (groups, tail) = items[..len].as_chunks::<{ Net6Ref::LANES }>();
        let (outputs, rest) = classes[..len].as_chunks_mut::<{ Net6Ref::LANES }>();
        for (group, output) in groups.iter().zip(outputs) {
            *output = self.window(group.each_ref().map(&key), group.len());
        }

        if tail.len() < 3 {
            for (class, item) in rest.iter_mut().zip(tail) {
                *class = self.class(cx, key(item));
            }
        } else {
            let keys: [_; Net6Ref::LANES] = array::from_fn(|i| tail.get(i).map_or([0; 16], &key));
            let values = self.window(keys, tail.len());
            rest.copy_from_slice(&values[..tail.len()]);
        }
    }
}

#[cfg(test)]
mod tests {
    extern crate std;

    use yanet_sdk_testing::{BlockArena, View};

    use super::{CHILD, Index, LEAF, Net6Ref, NodeRef, ROW_MARK, Shape, Table};
    use crate::{classify::BURST, dp::Refusal};

    /// An empty resolving context for already prepared indexes.
    fn view<'p>() -> View<'p> {
        // SAFETY: the empty arena outlives the view. Prepared indexes
        // borrow their words directly and resolve no pointers through it.
        unsafe { View::new(BlockArena::new().root()) }
    }

    /// Two rows of three classes starting at 30 and 40.
    fn table() -> Table<'static> {
        const WORDS: [u32; 129] = {
            let mut words = [0; 129];
            words[0] = 40 | 41 << 16;
            words[1] = 42;
            words[64] = 30 | 31 << 16;
            words[65] = 32;
            words[128] = 1 << 16;
            words
        };
        let shape = Shape {
            rows: 2,
            columns: 3,
            page_count: 2,
            ..Shape::default()
        };
        Table::new(&WORDS, shape).unwrap()
    }

    /// verifies that only marked intervals read the page directory.
    #[test]
    fn test_net6_split_row() {
        let mut hi = [7; 256];
        hi[0x20] = ROW_MARK | 1;
        let mut lo = [1; 256];
        lo[0] = 0;
        lo[1] = 2;
        let view = view();
        let mut attr = Net6Ref {
            hi: Index::new(&hi, 56).unwrap(),
            lo: Index::new(&lo, 56).unwrap(),
            comb: table(),
        };
        let addr = |hi: u8, lo: u8| {
            let mut addr = [0; 16];
            (addr[0], addr[8]) = (hi, lo);
            addr
        };
        let classes = [addr(0x20, 0), addr(0x20, 5), addr(0x20, 1)].map(|addr| attr.class(&view, addr));
        assert_eq!([40, 41, 42], classes);
        attr.comb = Table::new(&[], Shape::default()).unwrap();
        assert_eq!(7, attr.class(&view, addr(0x21, 1)));
        let mut classes = [0; BURST];
        attr.classes(&view, &[[0; 16]; BURST], |&key| key, &mut classes);
        assert_eq!([7; BURST], classes);
    }

    /// verifies that a split at the root survives while the other addresses
    /// read the same byte from two different child pages.
    #[test]
    fn test_net6_classes_keep_distinct_pages_and_one_split() {
        let view = view();
        let mut hi = [[ROW_MARK | 1; 256], [0; 256], [5; 256]];
        hi[0][1] = CHILD | 256;
        hi[0][2] = CHILD | 512;
        let lo = [2; 256];
        let attr = Net6Ref {
            hi: Index::new(hi.as_flattened(), 56).unwrap(),
            lo: Index::new(&lo, 56).unwrap(),
            comb: table(),
        };

        let keys = [1, 2, 1, 0, 2, 1, 2, 1].map(|first| {
            let mut addr = [0; 16];
            addr[0] = first;
            addr
        });
        let mut classes = [u32::MAX; 8];
        attr.classes(&view, &keys, |&key| key, &mut classes);
        assert_eq!([0, 5, 0, 42, 5, 0, 5, 0], classes);
    }

    /// verifies that short and deep prefixes can finish at different
    /// levels in the same window, including rows split by the low half.
    #[test]
    fn test_net6_classes_mixed_depths_and_tails() {
        let view = view();
        let mut hi = core::array::from_fn::<_, 8, _>(|level| [20 + level as u32; 256]);
        let mut lo = core::array::from_fn::<_, 8, _>(|level| [(level % 3) as u32; 256]);
        for depth in 0..7 {
            let child = CHILD | ((depth + 1) * 256) as u32;
            hi[depth][0x20] = child;
            lo[depth][0x30] = child;
        }
        hi[7] = core::array::from_fn(|byte| ROW_MARK | (byte % 2) as u32);
        lo[7] = core::array::from_fn(|byte| (byte % 3) as u32);
        let attr = Net6Ref {
            hi: Index::new(hi.as_flattened(), 56).unwrap(),
            lo: Index::new(lo.as_flattened(), 56).unwrap(),
            comb: table(),
        };
        let keys: [[u8; 16]; BURST] = core::array::from_fn(|i| {
            let mut addr = [0x20; 16];
            addr[7] = i as u8;
            addr[8..15].fill(0x30);
            addr[15] = (i / 2) as u8;
            if i < 16 {
                addr[i] = 0xff;
            } else if i % 3 == 0 {
                addr[0] = 0;
            }
            addr
        });
        let expected = keys.map(|key| attr.class(&view, key));
        for n in 0..=BURST {
            for (input, output) in [(BURST, n), (n, BURST)] {
                let calls = core::cell::Cell::new(0);
                let mut actual = [u32::MAX; BURST];
                attr.classes(
                    &view,
                    &keys[..input],
                    |key| {
                        let i = calls.get();
                        assert_eq!(&keys[i], key);
                        calls.set(i + 1);
                        *key
                    },
                    &mut actual[..output],
                );
                assert_eq!(n, calls.get());
                assert_eq!(&expected[..n], &actual[..n]);
                assert!(actual[n..].iter().all(|&value| value == u32::MAX));
            }
        }
    }

    /// verifies that missing children and overlong walks affect only
    /// the keys that reach them.
    #[test]
    fn test_net6_independent_misses() {
        let mut words = [5; 256];
        words[1] = CHILD | 256;
        words[2] = CHILD;
        let index = Index::new(&words, 56).unwrap();
        let keys = [0, 1 << 56, 0x0202_0202_0202_0202, 2 << 56];
        assert_eq!([Some(5), None, None, Some(5)], index.lookup(keys, [true; 4]));
        let active = [false, true, false, true];
        assert_eq!([Some(0), None, Some(0), Some(5)], index.lookup(keys, active));
        let empty = Index { words: &[], shift: 0 };
        assert_eq!([Some(0), None, Some(0), None], empty.lookup(keys, active));
    }

    /// verifies that both boundaries in a leaf include their start, even at
    /// the last key of the address half.
    #[test]
    fn test_net6_boundaries() {
        let mut words = [0; 520];
        words[255] = CHILD | 256;
        words[511] = LEAF | 512;
        words[512..519].copy_from_slice(&[u32::MAX - 2, u32::MAX, u32::MAX, u32::MAX, 7, 8, 9]);
        let index = Index::new(&words, 56).unwrap();
        let keys = [u64::MAX - 3, u64::MAX - 2, u64::MAX - 1, u64::MAX];
        assert_eq!([Some(7), Some(8), Some(8), Some(9)], index.lookup(keys, [true; 4]));
    }

    /// verifies that a page number and its classes widen independently.
    #[test]
    fn test_net6_page_widths() {
        for wide_pages in [0, 1] {
            for wide_classes in [0, 1] {
                let pages = if wide_pages == 0 { 2 } else { 65_537 };
                let shape = Shape {
                    rows: pages,
                    columns: 129,
                    page_count: pages,
                    wide_pages,
                    wide_classes,
                    ..Shape::default()
                };
                let directory = if wide_pages == 0 { 2 } else { 2 * 65_537 };
                let width = if wide_classes == 0 { 64 } else { 128 };
                let pool = pages as usize * width;
                let mut words = std::vec![0; pool + directory];
                if wide_pages == 0 {
                    words[pool + 1] = 1;
                } else {
                    words[pool + 2] = 65_536;
                }
                let class = if wide_classes == 0 { 0xffff } else { 0x100_0001 };
                words[width - 1] = if wide_classes == 0 { class << 16 } else { class };
                let table = Table::new(&words, shape).unwrap();
                assert_eq!(Some(0), table.get(0, 127));
                assert_eq!(Some(class), table.get(1, 127));
                assert_eq!(Some(Refusal::INVALID), Table::new(&words[1..], shape).err());
            }
        }
    }

    /// verifies that the directory may exceed the range of a single row ID.
    #[test]
    fn test_net6_large_directory() {
        let shape = Shape {
            rows: 400_000,
            columns: 400_001,
            page_count: 129,
            ..Shape::default()
        };
        assert_eq!(Ok(625_200_000), shape.directory_words());
    }

    /// verifies that a short root and inconsistent width flags refuse the
    /// generation.
    #[test]
    fn test_net6_invalid_shape() {
        assert_eq!(Some(Refusal::INVALID), Index::new(&[0; 255], 56).err());
        assert_eq!(Some(Refusal::INVALID), Index::new(&[0; 256], 48).err());
        assert_eq!(Some(Refusal::INVALID), Index::new(&[0; 256], 64).err());
        let shape = Shape {
            rows: 1,
            columns: 1,
            page_count: 1,
            wide_pages: 1,
            ..Shape::default()
        };
        assert_eq!(Some(Refusal::INVALID), Table::new(&[0; 65], shape).err());
        let no_pages = Shape {
            page_count: 0,
            wide_pages: 0,
            ..shape
        };
        assert_eq!(Some(Refusal::INVALID), Table::new(&[0], no_pages).err());
    }
}
