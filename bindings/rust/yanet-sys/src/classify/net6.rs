//! IPv6 interval indexes and their paged join table.

use core::mem::{align_of, offset_of, size_of};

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

    #[inline(always)]
    fn lookup(&self, key: u64) -> Option<u32> {
        let mut shift = self.shift;
        let mut slot = *self.words.get((key >> shift) as usize)?;
        while slot >= CHILD {
            shift = shift.checked_sub(8)?;
            let byte = (key >> shift) as u8;
            slot = *self.words.get((slot & OFFSET) as usize + usize::from(byte))?;
        }
        if slot < LEAF {
            return Some(slot);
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
    #[inline(always)]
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

    #[inline(always)]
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
    #[inline(always)]
    fn lookup(&self, addr: &[u8; 16]) -> Option<u32> {
        let (hi, lo) = addr.split_at(8);
        let value = self.hi.lookup(u64::from_be_bytes(hi.try_into().unwrap()))?;
        if value & ROW_MARK == 0 {
            return Some(value);
        }
        let column = self.lo.lookup(u64::from_be_bytes(lo.try_into().unwrap()))?;
        self.comb.get(value & OFFSET, column)
    }
}

impl<'p> NodeRef<'p> for Net6Ref<'p> {
    type Key = [u8; 16];

    #[inline(always)]
    fn class(&self, _: &impl Resolve<'p>, addr: [u8; 16]) -> u32 {
        self.lookup(&addr).unwrap_or(u32::MAX)
    }
}

#[cfg(test)]
mod tests {
    extern crate std;

    use super::{CHILD, Index, LEAF, Net6Ref, ROW_MARK, Shape, Table};
    use crate::dp::Refusal;

    /// verifies that only marked intervals read the page directory.
    #[test]
    fn test_net6_split_row() {
        let mut hi = [7; 256];
        hi[0x20] = ROW_MARK | 1;
        let mut lo = [1; 256];
        lo[0] = 0;
        lo[1] = 2;
        let shape = Shape {
            rows: 2,
            columns: 3,
            page_count: 2,
            ..Shape::default()
        };
        let mut words = [0; 129];
        words[0] = 40 | 41 << 16;
        words[1] = 42;
        words[128] = 1 << 16;
        let mut attr = Net6Ref {
            hi: Index::new(&hi, 56).unwrap(),
            lo: Index::new(&lo, 56).unwrap(),
            comb: Table::new(&words, shape).unwrap(),
        };
        let addr = |hi: u8, lo: u8| {
            let mut addr = [0; 16];
            (addr[0], addr[8]) = (hi, lo);
            addr
        };
        let classes = [addr(0x20, 0), addr(0x20, 5), addr(0x20, 1)].map(|addr| attr.lookup(&addr));
        assert_eq!([Some(40), Some(41), Some(42)], classes);
        attr.comb = Table::new(&[], Shape::default()).unwrap();
        assert_eq!(Some(7), attr.lookup(&addr(0x21, 1)));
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
        assert_eq!(Some(7), index.lookup(u64::MAX - 3));
        assert_eq!(Some(8), index.lookup(u64::MAX - 2));
        assert_eq!(Some(8), index.lookup(u64::MAX - 1));
        assert_eq!(Some(9), index.lookup(u64::MAX));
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
