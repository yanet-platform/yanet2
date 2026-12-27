//! Bindings of `lib/classify`, the classification library of the C modules.
//!
//! A module composes its classifier as a C module does, as one tree ([`Join`],
//! [`Rules`], [`Decode`]). The control plane compiles a classifier of each
//! attribute of the rules, joins the classes of two classifiers into the
//! classes of the next, and ends in a rule table or a rule map that maps the
//! last classes to the first rule they match. Every classifier, joint, rule
//! table and rule map is a C object the control plane writes, its type here a
//! mirror of its C struct, and each node of the tree holds the classifiers
//! whose classes it reads.
//!
//! A module's prepare step makes the tree ready once a generation
//! ([`Rules::prepare`], [`Decode::prepare`]): it resolves the pages of every
//! prefix table and the cells of every value table and rule table, and follows
//! every edge of the tree once, into a prepared tree of the same shape
//! ([`RulesRef`], [`DecodeRef`]). The handler looks a packet's fields up
//! through it, for one packet or a burst of them, with Rust ports of the C
//! lookups over those layouts, as the LPM's is: no call into C. Table indices
//! are checked in debug builds.
//!
//! The device is fixed for a module placement. Outside the packet tree,
//! [`crate::dp::DeviceAttr`] selects a class once during preparation.
//!
//! A rule is known by its index in the ruleset. The first match is the rule
//! of the lowest index, so the order of the ruleset is the precedence.

use core::mem::{align_of, offset_of, size_of};

use yanet_shm::{
    resolve::Resolve,
    shm::{MAX_ALIGN, ShmLayout},
};

pub use self::tree::{BURST, Decode, DecodeRef, Join, JoinRef, Node, NodeRef, Rules, RulesRef};
use crate::{
    bindings,
    common::lpm::{Lpm, LpmRef},
    dp::{PrepareCx, Refusal, VSlice},
    prefix::lookup_batch,
    value::{ContextSlot, Line},
};

mod tree;

/// The first rule a packet matches, by its index in the ruleset, or none.
///
/// The word C writes, so a lookup fills a slice of them in place; no match is
/// C's invalid rule, which [`Rule::index`] reads as `None`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(transparent)]
pub struct Rule(u32);

impl Rule {
    /// No rule: what a lookup reports for a packet no rule matches, all ones
    /// as the control plane writes it.
    pub const NONE: Self = Self(u32::MAX);

    /// Index of the rule in the ruleset, `None` for no rule.
    #[inline(always)]
    pub fn index(self) -> Option<usize> {
        (self != Self::NONE).then_some(self.0 as usize)
    }
}

impl Default for Rule {
    fn default() -> Self {
        Self::NONE
    }
}

/// The cells of a table, the `struct shm_vmap_desc` of C's `value_table`
/// and `rule_table`: one after another in one block or in several, which the
/// dataplane maps into one range.
///
/// A type of its own, because the generated Go view of a record that holds a
/// slice directly takes a type argument, and the C views of the tables take
/// none.
#[repr(transparent)]
struct Cells(VSlice<u32>);

impl Cells {
    /// The cells as the handler's calls read them, at the address the dataplane
    /// maps them to.
    ///
    /// A zeroed slice resolves to no cells. Refuses the generation with
    /// `EINVAL` for cells whose blocks do not hold them or which have no
    /// address.
    #[inline]
    fn resolve<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<&'p [u32], Refusal> {
        match self {
            Self(slice) => slice.resolve(cx),
        }
    }
}

/// C's `struct value_table`: a value for each pair of one of its rows and one
/// of its columns.
#[repr(C)]
struct Table {
    _memory_context: ContextSlot,
    v_dim: u32,
    h_dim: u32,
    values: Cells,
}

impl Table {
    /// The table as the handler's calls read it: its cells at the address
    /// the dataplane maps them to, and the length of its rows.
    ///
    /// A zeroed table resolves to one of no cells. Refuses the generation
    /// with `EINVAL` for cells whose blocks do not hold them, which have no
    /// address or which are not the table's dimensions'.
    #[inline]
    fn resolve<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<TableRef<'p>, Refusal> {
        TableRef::new(self.values.resolve(cx)?, self.v_dim, self.h_dim)
    }
}

/// A table of cells as the handler's calls read it: its cells row after row
/// and its dimensions.
#[derive(Clone, Copy)]
struct TableRef<'p> {
    cells: &'p [u32],
    v_dim: u32,
    h_dim: u32,
}

impl<'p> TableRef<'p> {
    /// The table of the cells, row after row, of the given dimensions.
    ///
    /// Refuses the generation with `EINVAL` for cells of another count.
    #[inline]
    fn new(cells: &'p [u32], v_dim: u32, h_dim: u32) -> Result<Self, Refusal> {
        if cells.len() as u64 != u64::from(v_dim) * u64::from(h_dim) {
            return Err(Refusal::INVALID);
        }
        Ok(Self { cells, v_dim, h_dim })
    }

    /// The cell of a row and a column, as C's `value_rows_get` reads it.
    ///
    /// A cell past the cells, which the control plane never builds, reads
    /// all ones.
    #[inline(always)]
    fn get(&self, row: u32, column: u32) -> u32 {
        debug_assert!(row < self.v_dim, "index {row} outside a table of {}", self.v_dim);
        debug_assert!(column < self.h_dim, "index {column} outside a table of {}", self.h_dim);
        let index = row as usize * self.h_dim as usize + column as usize;
        let Some(&cell) = self.cells.get(index) else {
            core::hint::cold_path();
            return u32::MAX;
        };
        cell
    }
}

const _: () = {
    type C = bindings::value_table;
    assert!(size_of::<Table>() == size_of::<C>());
    assert!(align_of::<Table>() == align_of::<C>());
    assert!(offset_of!(Table, _memory_context) == offset_of!(C, memory_context));
    assert!(offset_of!(Table, v_dim) == offset_of!(C, v_dim));
    assert!(offset_of!(Table, h_dim) == offset_of!(C, h_dim));
    assert!(offset_of!(Table, values) == offset_of!(C, values));
    // The fields leave no padding.
    assert!(size_of::<Table>() == size_of::<ContextSlot>() + 2 * size_of::<u32>() + size_of::<Cells>());
};

const _: fn(&bindings::value_table) -> (*mut bindings::memory_context, u32, u32, &bindings::shm_vmap_desc) =
    |table| (table.memory_context, table.v_dim, table.h_dim, &table.values);

impl Line {
    #[inline(always)]
    fn get<'g>(&'g self, cx: &impl Resolve<'g>, index: u32) -> u32 {
        debug_assert!(index < self.len(), "index {index} outside a table of {}", self.len());
        // SAFETY: only the sealed packet tree calls here. The control plane
        // fills a word for every key or class the corresponding node emits.
        unsafe { self.get_unchecked(cx, index) }
    }
}

/// The classifier of an IPv4 address: the longest-prefix match of the
/// address, whose value is its class.
#[repr(C)]
pub struct Net4Attr {
    lpm: Lpm<4>,
}

/// The classifier of an IPv4 address as the handler's calls read it, which
/// [`Node::prepare`] makes: its table resolved.
pub struct Net4Ref<'p> {
    lpm: LpmRef<'p, 4>,
}

/// The classifier of an IPv6 address: a longest-prefix match of each half,
/// and a table of the regions the low half splits.
///
/// The high half's value is the class of the address or, marked, a row of the
/// table, read at the low half's class.
#[repr(C)]
pub struct Net6Attr {
    hi: Lpm<8>,
    lo: Lpm<8>,
    comb: Table,
}

/// The classifier of an IPv6 address as the handler's calls read it, which
/// [`Node::prepare`] makes: the tables of both halves and the cells of the
/// table of regions resolved.
pub struct Net6Ref<'p> {
    hi: LpmRef<'p, 8>,
    lo: LpmRef<'p, 8>,
    comb: TableRef<'p>,
}

impl Net6Ref<'_> {
    // Independent walks overlap the latency of a page miss. The width
    // bounds scratch space, not the size of the caller's burst.
    const LANES: usize = 8;

    fn window<const N: usize>(&self, keys: &[[u8; 16]; N], len: usize) -> [u32; N] {
        let active = core::array::from_fn(|i| i < len);
        let mut rows = lookup_batch(&self.hi, keys.each_ref().map(|addr| halves(addr).0), active);
        let split = rows.map(|row| row & ROW_MARK != 0);
        if split.contains(&true) {
            let columns = lookup_batch(&self.lo, keys.each_ref().map(|addr| halves(addr).1), split);
            for (row, column) in rows.iter_mut().zip(columns) {
                if *row & ROW_MARK != 0 {
                    *row = self.comb.get(*row & !ROW_MARK, column);
                }
            }
        }
        rows
    }

    /// The class of an address: the value of its high half, or for a marked
    /// one the table's value at that row and at the class of the low half.
    fn class(&self, addr: &[u8; 16]) -> u32 {
        let (hi, lo) = halves(addr);
        let value = lpm_value(&self.hi, hi);
        if value & ROW_MARK == 0 {
            return value;
        }
        let column = lpm_value(&self.lo, lo);
        self.comb.get(value & !ROW_MARK, column)
    }
}

/// The classifier of a port.
#[repr(C)]
pub struct PortAttr {
    line: Line,
}

/// The classifier of a byte of a packet: its protocol number, its TCP flags
/// or its ICMP type.
#[repr(C)]
pub struct LineAttr {
    line: Line,
}

/// The joint of the classes of two stages, C's `struct value_table`: the
/// table of a [`Join`], which the join writes.
#[doc(alias = "value_table")]
#[repr(C)]
pub struct Joint {
    table: Table,
}

/// The first rule each pair of classes of two stages matches, C's
/// `struct rule_table`: the table of a [`Rules`], which the join writes.
#[doc(alias = "rule_table")]
#[repr(C)]
pub struct RuleTable {
    _memory_context: ContextSlot,
    v_dim: u32,
    h_dim: u32,
    class_count: u32,
    /// The padding of the C layout before the descriptor of the cells.
    _pad: u32,
    /// The class map, then the rows.
    ///
    /// The map has a cell for each left class: its row of rules, which the
    /// left classes of one first-match row share. The rows follow one after
    /// another, each with a rule for every right class.
    cells: Cells,
}

impl RuleTable {
    /// The table as the handler's calls read it: its class map and its rows
    /// at the address the dataplane maps them to.
    ///
    /// Refuses the generation with `EINVAL` for cells whose blocks do not hold
    /// them, which have no address or which are not the table's dimensions'.
    #[inline]
    fn resolve<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<RuleTableRef<'p>, Refusal> {
        RuleTableRef::new(self.cells.resolve(cx)?, self.v_dim, self.class_count, self.h_dim)
    }
}

/// A rule table as the handler's calls read it, which [`RuleTable::resolve`]
/// makes: its class map and its rows, a row for each class the map yields.
#[derive(Clone, Copy)]
struct RuleTableRef<'p> {
    class_map: &'p [u32],
    rows: TableRef<'p>,
}

impl<'p> RuleTableRef<'p> {
    /// The table of the cells of a class map and, after it, of the rows, of
    /// the given dimensions.
    ///
    /// Refuses the generation with `EINVAL` for cells of another count.
    #[inline]
    fn new(cells: &'p [u32], v_dim: u32, class_count: u32, h_dim: u32) -> Result<Self, Refusal> {
        let (class_map, rows) = cells.split_at_checked(v_dim as usize).ok_or(Refusal::INVALID)?;
        Ok(Self {
            class_map,
            rows: TableRef::new(rows, class_count, h_dim)?,
        })
    }

    /// The first rule of a left class and a right class, as C's
    /// `rule_rows_get` reads it: the right class's cell of the row the class
    /// map yields for the left class.
    ///
    /// A left class past the map, which the control plane never builds, reads
    /// no rule.
    #[inline(always)]
    fn rule(&self, left: u32, right: u32) -> Rule {
        let index = left as usize;
        debug_assert!(
            index < self.class_map.len(),
            "index {index} outside a table of {}",
            self.class_map.len()
        );
        let Some(&row) = self.class_map.get(index) else {
            core::hint::cold_path();
            return Rule::NONE;
        };
        Rule(self.rows.get(row, right))
    }
}

/// The first rule each class of a stage matches, C's `struct vline`: the map
/// of a [`Decode`], which the decode writes.
#[doc(alias = "vline")]
#[repr(C)]
pub struct RuleMap {
    line: Line,
}

const _: () = {
    assert!(offset_of!(Net4Attr, lpm) == offset_of!(bindings::classify_attr_net4, lpm));
    assert!(offset_of!(Net6Attr, hi) == offset_of!(bindings::classify_attr_net6, hi));
    assert!(offset_of!(Net6Attr, lo) == offset_of!(bindings::classify_attr_net6, lo));
    assert!(offset_of!(Net6Attr, comb) == offset_of!(bindings::classify_attr_net6, comb));
    assert!(offset_of!(PortAttr, line) == offset_of!(bindings::classify_attr_port, line));
    assert!(offset_of!(LineAttr, line) == offset_of!(bindings::classify_attr_line, line));
    type C = bindings::rule_table;
    assert!(offset_of!(RuleTable, _memory_context) == offset_of!(C, memory_context));
    assert!(offset_of!(RuleTable, v_dim) == offset_of!(C, v_dim));
    assert!(offset_of!(RuleTable, h_dim) == offset_of!(C, h_dim));
    assert!(offset_of!(RuleTable, class_count) == offset_of!(C, class_count));
    assert!(offset_of!(RuleTable, cells) == offset_of!(C, cells));
    // The fields leave no padding.
    assert!(size_of::<Net6Attr>() == 2 * size_of::<Lpm<8>>() + size_of::<Table>());
    assert!(size_of::<RuleTable>() == size_of::<ContextSlot>() + 4 * size_of::<u32>() + size_of::<Cells>());
};

// The mirrored fields keep the C types, not only their places.
const _: fn(&bindings::classify_attr_net4) -> &bindings::lpm = |attr| &attr.lpm;
const _: fn(&bindings::classify_attr_net6) -> (&bindings::lpm, &bindings::lpm, &bindings::value_table) =
    |attr| (&attr.hi, &attr.lo, &attr.comb);
const _: fn(&bindings::classify_attr_port) -> &bindings::vline = |attr| &attr.line;
const _: fn(&bindings::classify_attr_line) -> &bindings::vline = |attr| &attr.line;
const _: fn(&bindings::rule_table) -> (*mut bindings::memory_context, u32, u32, u32, &bindings::shm_vmap_desc) =
    |table| {
        (
            table.memory_context,
            table.v_dim,
            table.h_dim,
            table.class_count,
            &table.cells,
        )
    };

/// The shared-memory impls of the C objects of a classification.
///
/// Each mirrors its C struct and is written only by its compile, join or
/// decode.
macro_rules! classifiers {
    ($($name:ident: $raw:ident;)*) => {$(
        const _: () = {
            assert!(size_of::<$name>() == size_of::<bindings::$raw>());
            assert!(align_of::<$name>() == align_of::<bindings::$raw>());
            assert!(align_of::<$name>() <= MAX_ALIGN);
        };

        // SAFETY: a `#[repr(C)]` mirror of the C struct, of its size and
        // alignment, the alignment within the shared-memory bound, whose
        // fields lie at the C offsets and leave no padding (asserted with the
        // types). Every field is an integer, an offset slot, an LPM, a slice
        // descriptor or a mirror of those, so every pattern is valid. Once
        // the configuration is published C rewrites only the memory contexts
        // the LPMs embed, which are opaque. Dropping is a no-op.
        unsafe impl ShmLayout for $name {}
    )*};
}

classifiers! {
    Net4Attr: classify_attr_net4;
    Net6Attr: classify_attr_net6;
    PortAttr: classify_attr_port;
    LineAttr: classify_attr_line;
    Joint: value_table;
    RuleTable: rule_table;
    RuleMap: vline;
}

/// The mark of a value of the high half of an IPv6 classifier that is a row
/// of its table.
const ROW_MARK: u32 = bindings::FILTER_NET6_ROW_MARK;

/// The value an LPM of a classifier holds for a key, as C reads it: the
/// invalid value where no range covers the key, which a compile never leaves.
#[inline(always)]
fn lpm_value<const K: usize>(lpm: &LpmRef<'_, K>, key: &[u8; K]) -> u32 {
    lpm.lookup(key).unwrap_or(bindings::LPM_VALUE_INVALID)
}

/// The high and the low half of an IPv6 address.
#[inline(always)]
fn halves(addr: &[u8; 16]) -> (&[u8; 8], &[u8; 8]) {
    let (hi, lo) = addr.split_at(8);
    // Each half is eight bytes long.
    (hi.try_into().unwrap(), lo.try_into().unwrap())
}

/// Keeps in each rule the first match of it and the rule of another decoding
/// of the same packet, as `classify_results_min` does.
///
/// # Panics
///
/// The other rules are fewer than the rules.
#[doc(alias = "classify_results_min")]
#[inline(always)]
pub fn results_min(rules: &mut [Rule], extra: &[Rule]) {
    let extra = &extra[..rules.len()];
    for (Rule(rule), &Rule(extra)) in rules.iter_mut().zip(extra) {
        // No rule is the largest word, so the first match is the smaller.
        *rule = (*rule).min(extra);
    }
}

#[cfg(test)]
mod tests {
    use core::mem::{offset_of, size_of, size_of_val};

    use yanet_sdk_testing::{BlockArena, View};

    use super::{BURST, Line, Net6Ref, NodeRef, ROW_MARK, Rule, RuleTableRef, TableRef};
    use crate::{bindings, common::lpm::tests::leaves, dp::Refusal, prefix::view as lpm};

    /// Writes a value at an address of a block of the arena.
    pub fn put<T>(arena: &'static BlockArena, addr: usize, value: T) {
        // SAFETY: the tests write aligned values inside blocks of the arena
        // they allocated, which nothing references yet.
        unsafe { arena.root().ptr::<T>(addr).write(value) }
    }

    /// The address of a zeroed block of the arena.
    pub fn block(arena: &'static BlockArena, size: usize) -> usize {
        arena.alloc(size).as_ptr().addr()
    }

    /// Points the offset slot at an address to the target, as C sets an
    /// offset pointer.
    pub fn point(arena: &'static BlockArena, slot: usize, target: usize) {
        put(arena, slot, target.wrapping_sub(slot) as isize);
    }

    /// Lays a line of the values out at an address as C does: its size, and
    /// the slot of a block of the values.
    pub fn lay_line(arena: &'static BlockArena, line: usize, values: &[u32]) {
        let values_at = block(arena, size_of_val(values));
        for (idx, &value) in values.iter().enumerate() {
            put(arena, values_at + idx * size_of::<u32>(), value);
        }
        put(arena, line + offset_of!(bindings::vline, size), values.len() as u32);
        point(arena, line + offset_of!(bindings::vline, values), values_at);
    }

    /// verifies that an IPv6 classifier takes the class of an address from
    /// its high half, and for a marked high half from its table, at the row
    /// the mark names and the column of the low half's class.
    #[test]
    fn test_net6_ref_class_takes_a_marked_row_from_the_table() {
        // High halves from 0x20 are of the second row, the others of class 7.
        let hi = [leaves(|byte| if byte == 0x20 { ROW_MARK | 1 } else { 7 })];
        // Low halves from 0 are of column 0, from 1 of column 2, the others
        // of column 1.
        let lo = [leaves(|byte| match byte {
            0 => 0,
            1 => 2,
            _ => 1,
        })];

        let attr = Net6Ref {
            hi: lpm(&hi),
            lo: lpm(&lo),
            comb: TableRef {
                cells: &[30, 31, 32, 40, 41, 42],
                v_dim: 2,
                h_dim: 3,
            },
        };
        let addr = |hi: u8, lo: u8| {
            let mut addr = [0; 16];
            (addr[0], addr[8]) = (hi, lo);
            addr
        };
        let classes = [addr(0x21, 1), addr(0x20, 0), addr(0x20, 5), addr(0x20, 1)].map(|addr| attr.class(&addr));
        assert_eq!([7, 40, 41, 42], classes);
    }

    /// verifies that a split at the root survives while the other addresses
    /// read the same byte from two different child pages.
    #[test]
    fn test_net6_classes_keep_distinct_pages_and_one_split() {
        let (view, _) = line(&[0]);
        let mut hi = [leaves(|_| ROW_MARK | 1), leaves(|_| 0), leaves(|_| 5)];
        hi[0][1] = 1 << 1;
        hi[0][2] = 2 << 1;
        let lo = [leaves(|_| 2)];
        let attr = Net6Ref {
            hi: lpm(&hi),
            lo: lpm(&lo),
            comb: TABLE,
        };

        let keys = [1, 2, 1, 0, 2, 1, 2, 1].map(|first| {
            let mut addr = [0; 16];
            addr[0] = first;
            addr
        });
        let mut classes = [u32::MAX; 8];
        attr.classes(&view, &keys, |&key| key, &mut classes);
        assert_eq!([0, 5, 0, 12, 5, 0, 5, 0], classes);
    }

    /// verifies that short and deep prefixes can finish at different
    /// levels in the same window, including rows split by the low half.
    #[test]
    fn test_net6_classes_mixed_depths_and_tails() {
        let (view, _) = line(&[0]);
        let mut hi = core::array::from_fn::<_, 8, _>(|level| leaves(|_| 20 + level as u32));
        let mut lo = core::array::from_fn::<_, 8, _>(|level| leaves(|_| (level % 3) as u32));
        for depth in 0..7 {
            let child = ((depth + 1) as u32) << 1;
            hi[depth][0x20] = child;
            lo[depth][0x30] = child;
        }
        hi[7] = leaves(|byte| ROW_MARK | u32::from(byte & 1));
        lo[7] = leaves(|byte| u32::from(byte % 3));
        let attr = Net6Ref {
            hi: lpm(&hi),
            lo: lpm(&lo),
            comb: TABLE,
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
        let expected = keys.map(|key| attr.class(&key));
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

    /// verifies that no rule has no index and any other rule its own.
    #[test]
    fn test_rule_index_is_none_for_no_rule_only() {
        assert_eq!(None, Rule::NONE.index());
        assert_eq!(None, Rule::default().index());
        assert_eq!(Some(3), Rule(3).index());
    }

    /// A frozen line of the supplied words in one leaked arena.
    fn line<'p>(values: &[u32]) -> (View<'p>, &'p Line) {
        let arena = BlockArena::new();
        let addr = block(arena, size_of::<Line>());
        lay_line(arena, addr, values);
        // SAFETY: the initialized line and its words are frozen in the arena.
        let view = unsafe { View::new(arena.root()) };
        // SAFETY: the aligned block holds the initialized mirrored line.
        let line = unsafe { &*arena.root().ptr::<Line>(addr) };
        (view, line)
    }

    /// A rectangular table, two rows of three words each.
    const TABLE: TableRef<'static> = TableRef {
        cells: &[7, 8, 9, 10, 11, 12],
        v_dim: 2,
        h_dim: 3,
    };

    #[test]
    fn test_line_reads_first_and_last_word() {
        let (view, line) = line(&[17, 23, 31]);
        assert_eq!(17, line.get(&view, 0));
        assert_eq!(31, line.get(&view, 2));
    }

    #[test]
    fn test_table_reads_rows_and_last_column() {
        assert_eq!(7, TABLE.get(0, 0));
        assert_eq!(10, TABLE.get(1, 0));
        assert_eq!(12, TABLE.get(1, 2));
    }

    #[test]
    #[cfg(debug_assertions)]
    #[should_panic(expected = "index 3 outside a table of 3")]
    fn test_line_rejects_index_at_length() {
        let (view, line) = line(&[17, 23, 31]);
        line.get(&view, 3);
    }

    #[test]
    #[cfg(debug_assertions)]
    #[should_panic(expected = "index 0 outside a table of 0")]
    fn test_empty_line_rejects_index_without_storage_access() {
        let arena = BlockArena::new();
        let addr = block(arena, size_of::<Line>());
        // SAFETY: the zeroed line is an empty frozen graph in the arena.
        let view = unsafe { View::new(arena.root()) };
        // SAFETY: every bit pattern is a line, and the block is initialized.
        let line = unsafe { &*arena.root().ptr::<Line>(addr) };
        line.get(&view, 0);
    }

    #[test]
    #[cfg(debug_assertions)]
    #[should_panic(expected = "index 2 outside a table of 2")]
    fn test_table_rejects_row_at_height() {
        TABLE.get(2, 0);
    }

    #[test]
    #[cfg(debug_assertions)]
    #[should_panic(expected = "index 3 outside a table of 3")]
    fn test_table_rejects_column_at_width() {
        TABLE.get(1, 3);
    }

    /// verifies that a rule table takes exactly the cells of its class map and
    /// of its rows, a zeroed one none.
    #[test]
    fn test_rule_table_refuses_cells_of_another_length() {
        // A map of three classes and two rows of two rules.
        for cells in [&[0; 2][..], &[0; 6], &[0; 8]] {
            assert_eq!(Some(Refusal::INVALID), RuleTableRef::new(cells, 3, 2, 2).err());
        }
        assert_eq!(None, RuleTableRef::new(&[0; 7], 3, 2, 2).err());
        assert_eq!(None, RuleTableRef::new(&[], 0, 0, 0).err());
    }

    /// verifies that an unmarked class of an IPv6 classifier does not read
    /// its table, which a classifier that splits no high half leaves zeroed.
    #[test]
    fn test_net6_unmarked_class_does_not_read_a_zeroed_table() {
        let (hi, lo) = ([leaves(|_| 7)], [leaves(|_| 0)]);
        // A zeroed table resolves to no cells and rows of no length.
        let comb = TableRef { cells: &[], v_dim: 0, h_dim: 0 };
        let attr = Net6Ref { hi: lpm(&hi), lo: lpm(&lo), comb };
        assert_eq!(7, attr.class(&[0; 16]));
        let (view, _) = line(&[0]);
        let mut classes = [0; BURST];
        attr.classes(&view, &[[0; 16]; BURST], |&key| key, &mut classes);
        assert_eq!([7; BURST], classes);
    }
}
