//! A classifier as one tree: each joint, rule table and rule map holds the
//! classifiers whose classes it reads.
//!
//! C joins two stages into a table sized by their class counts, and its
//! queries pass the table only the classes of those stages
//! (`lib/classify/query.h`). The tree keeps that promise by construction: the
//! control plane writes a node together with the very nodes it was joined or
//! decoded from, a prepare step follows those edges into a prepared tree of
//! the same shape, and the fields of both are private, so no lookup takes a
//! class from module code. Private table access checks indices in debug
//! builds.

use core::{
    array,
    mem::{offset_of, size_of},
};

use yanet_shm::{rel::ShmBox, resolve::Resolve, shm::ShmLayout};

use super::{Joint, LineAttr, Net4Attr, Net4Ref, Net6Attr, Net6Ref, PortAttr, Rule, RuleMap, RuleTable, lpm_value};
use crate::dp::{PrepareCx, Refusal};

/// A classifier of a tree: an attribute, or a joint of two classifiers.
///
/// Sealed: every node is one of this module's, so each class it reports is a
/// class of the stage it was compiled or joined with.
///
/// ```compile_fail,E0277
/// use yanet_shm::shm::ShmLayout;
/// use yanet_sys::{
///     classify::{Net4Ref, Node},
///     dp::{PrepareCx, Refusal},
/// };
/// #[repr(C)]
/// struct Mine(u32);
/// // SAFETY: an integer accepts every bit pattern and needs no drop.
/// unsafe impl ShmLayout for Mine {}
/// impl Node for Mine {
///     type Prepared<'p> = Net4Ref<'p>;
///     fn prepare<'p>(&'p self, _: &impl PrepareCx<'p>) -> Result<Net4Ref<'p>, Refusal> {
///         unimplemented!()
///     }
/// }
/// ```
pub trait Node: ShmLayout + sealed::Sealed {
    /// The node as the handler's calls read it.
    type Prepared<'p>: NodeRef<'p>
    where
        Self: 'p;

    /// The node as the handler's calls read it, made once a generation by
    /// the context's prepare step: the pages of its prefix tables resolved
    /// and its inputs prepared in turn.
    ///
    /// Refuses the generation with `EINVAL` for a prefix table whose blocks
    /// do not hold its pages or which the dataplane does not map.
    fn prepare<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<Self::Prepared<'p>, Refusal>;
}

/// A classifier of a prepared tree, which [`Node::prepare`] makes: what the
/// handler's lookups classify a stage with.
///
/// Sealed, as [`Node`] is.
pub trait NodeRef<'p>: sealed::SealedRef {
    /// What the node classifies: an attribute's value, or the pair of keys
    /// of a joint.
    type Key: Copy + Default;

    /// The class of a key.
    #[doc(hidden)]
    fn class(&self, cx: &impl Resolve<'p>, key: Self::Key) -> u32;

    /// The class of the key of each item of a burst of at most [`BURST`].
    #[doc(hidden)]
    #[inline(always)]
    fn classes<T>(&self, cx: &impl Resolve<'p>, items: &[T], key: impl Fn(&T) -> Self::Key, classes: &mut [u32]) {
        for (class, item) in classes.iter_mut().zip(items) {
            *class = self.class(cx, key(item));
        }
    }
}

/// The most items a burst lookup classifies a stage at a time: the burst a
/// dataplane worker hands a module.
pub const BURST: usize = 32;

impl Node for Net4Attr {
    type Prepared<'p> = Net4Ref<'p>;

    #[inline]
    fn prepare<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<Net4Ref<'p>, Refusal> {
        Ok(Net4Ref { lpm: self.lpm.resolve(cx)? })
    }
}

impl<'p> NodeRef<'p> for Net4Ref<'p> {
    type Key = [u8; 4];

    #[inline(always)]
    fn class(&self, _: &impl Resolve<'p>, addr: [u8; 4]) -> u32 {
        lpm_value(&self.lpm, &addr)
    }
}

impl Node for Net6Attr {
    type Prepared<'p> = Net6Ref<'p>;

    #[inline]
    fn prepare<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<Net6Ref<'p>, Refusal> {
        Ok(Net6Ref {
            hi: self.hi.resolve(cx)?,
            lo: self.lo.resolve(cx)?,
            comb: &self.comb,
        })
    }
}

impl<'p> NodeRef<'p> for Net6Ref<'p> {
    type Key = [u8; 16];

    #[inline(always)]
    fn class(&self, cx: &impl Resolve<'p>, addr: [u8; 16]) -> u32 {
        Net6Ref::class(self, cx, &addr)
    }
}

impl Node for PortAttr {
    type Prepared<'p> = &'p PortAttr;

    #[inline]
    fn prepare<'p>(&'p self, _: &impl PrepareCx<'p>) -> Result<&'p PortAttr, Refusal> {
        Ok(self)
    }
}

impl<'p> NodeRef<'p> for &'p PortAttr {
    type Key = u16;

    #[inline(always)]
    fn class(&self, cx: &impl Resolve<'p>, port: u16) -> u32 {
        let attr: &'p PortAttr = self;
        attr.line.get(cx, u32::from(port))
    }
}

impl Node for LineAttr {
    type Prepared<'p> = &'p LineAttr;

    #[inline]
    fn prepare<'p>(&'p self, _: &impl PrepareCx<'p>) -> Result<&'p LineAttr, Refusal> {
        Ok(self)
    }
}

impl<'p> NodeRef<'p> for &'p LineAttr {
    type Key = u8;

    #[inline(always)]
    fn class(&self, cx: &impl Resolve<'p>, value: u8) -> u32 {
        let attr: &'p LineAttr = self;
        attr.line.get(cx, u32::from(value))
    }
}

/// The joint of two classifiers: the class of each pair of their classes.
#[repr(C)]
pub struct Join<L, R> {
    table: Joint,
    left: ShmBox<L>,
    right: ShmBox<R>,
}

impl<L, R> Node for Join<L, R>
where
    L: Node,
    R: Node,
{
    type Prepared<'p>
        = JoinRef<'p, L::Prepared<'p>, R::Prepared<'p>>
    where
        Self: 'p;

    #[inline]
    fn prepare<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(JoinRef {
            table: &self.table,
            left: self.left.resolve(cx).prepare(cx)?,
            right: self.right.resolve(cx).prepare(cx)?,
        })
    }
}

/// The joint of two classifiers of a prepared tree: the joint's table and its
/// prepared inputs.
pub struct JoinRef<'p, L, R> {
    table: &'p Joint,
    left: L,
    right: R,
}

impl<'p, L, R> JoinRef<'p, L, R> {
    /// The class of a pair of classes of the inputs.
    #[inline(always)]
    fn pair(&self, cx: &impl Resolve<'p>, left: u32, right: u32) -> u32 {
        let Joint { table } = self.table;
        table.get(cx, left, right)
    }
}

impl<'p, L, R> NodeRef<'p> for JoinRef<'p, L, R>
where
    L: NodeRef<'p>,
    R: NodeRef<'p>,
{
    type Key = (L::Key, R::Key);

    #[inline(always)]
    fn class(&self, cx: &impl Resolve<'p>, (left, right): Self::Key) -> u32 {
        let (left, right) = (self.left.class(cx, left), self.right.class(cx, right));
        self.pair(cx, left, right)
    }

    #[inline(always)]
    fn classes<T>(&self, cx: &impl Resolve<'p>, items: &[T], key: impl Fn(&T) -> Self::Key, classes: &mut [u32]) {
        let (mut left, mut right) = ([0; BURST], [0; BURST]);
        sides(&self.left, &self.right, cx, items, &key, &mut left, &mut right);
        for ((class, &left), &right) in classes.iter_mut().zip(&left).zip(&right) {
            *class = self.pair(cx, left, right);
        }
    }
}

/// The first rule each pair of classes of two classifiers matches.
#[repr(C)]
pub struct Rules<L, R> {
    table: RuleTable,
    left: ShmBox<L>,
    right: ShmBox<R>,
}

impl<L, R> Rules<L, R>
where
    L: Node,
    R: Node,
{
    /// The tree as the handler's calls read it, made once a generation by
    /// the context's prepare step: every node of it prepared, the pages of
    /// its prefix tables resolved.
    ///
    /// Refuses the generation with `EINVAL` for a prefix table whose blocks
    /// do not hold its pages or which the dataplane does not map.
    #[inline]
    pub fn prepare<'p>(
        &'p self,
        cx: &impl PrepareCx<'p>,
    ) -> Result<RulesRef<'p, L::Prepared<'p>, R::Prepared<'p>>, Refusal> {
        Ok(RulesRef {
            table: &self.table,
            left: self.left.resolve(cx).prepare(cx)?,
            right: self.right.resolve(cx).prepare(cx)?,
        })
    }
}

/// The first rule each pair of classes of two classifiers matches, as the
/// handler's calls read it: the rule table and its prepared inputs, which
/// [`Rules::prepare`] makes.
pub struct RulesRef<'p, L, R> {
    table: &'p RuleTable,
    left: L,
    right: R,
}

impl<'p, L, R> RulesRef<'p, L, R>
where
    L: NodeRef<'p>,
    R: NodeRef<'p>,
{
    /// The first rule a key matches, [`Rule::NONE`] for none.
    #[inline(always)]
    pub fn lookup(&self, cx: &impl Resolve<'p>, (left, right): (L::Key, R::Key)) -> Rule {
        let (left, right) = (self.left.class(cx, left), self.right.class(cx, right));
        self.pair(cx, left, right)
    }

    /// The first rule the key of each item matches, [`Rule::NONE`] for none.
    ///
    /// Classifies the items a burst of [`BURST`] at a time, each stage over
    /// the whole burst before the next: the lookups of a stage are
    /// independent, so their reads of the tables overlap. The key of each
    /// item is taken once.
    ///
    /// # Panics
    ///
    /// The rules are fewer than the items.
    #[inline]
    pub fn lookup_burst<T>(
        &self,
        cx: &impl Resolve<'p>,
        items: &[T],
        key: impl Fn(&T) -> (L::Key, R::Key),
        rules: &mut [Rule],
    ) {
        let rules = &mut rules[..items.len()];
        for (items, rules) in items.chunks(BURST).zip(rules.chunks_mut(BURST)) {
            let keys = burst_keys(items, &key);
            let keys = &keys[..items.len()];
            let (mut left, mut right) = ([0; BURST], [0; BURST]);
            sides(&self.left, &self.right, cx, keys, &|&key| key, &mut left, &mut right);
            for ((rule, &left), &right) in rules.iter_mut().zip(&left).zip(&right) {
                *rule = self.pair(cx, left, right);
            }
        }
    }
}

impl<'p, L, R> RulesRef<'p, L, R> {
    /// The first rule of a pair of classes of the inputs.
    #[inline(always)]
    fn pair(&self, cx: &impl Resolve<'p>, left: u32, right: u32) -> Rule {
        self.table.rule(cx, left, right)
    }
}

impl<'p, A, B, C, D> RulesRef<'p, JoinRef<'p, A, B>, JoinRef<'p, C, D>>
where
    A: NodeRef<'p>,
    B: NodeRef<'p>,
    C: NodeRef<'p>,
    D: NodeRef<'p>,
{
    /// Emits each item with its first matching rule, or [`Rule::NONE`],
    /// in input order.
    ///
    /// For each chunk of up to [`BURST`] items, the first pass classifies
    /// the left pair so independent table reads can overlap. The second
    /// takes the right pair and combines the results. Each pair is read
    /// once per item, without buffering full keys or rules.
    #[inline(always)]
    pub fn lookup_pairs<T>(
        &self,
        cx: &impl Resolve<'p>,
        items: &[T],
        left_key: impl Fn(&T) -> (A::Key, B::Key),
        right_key: impl Fn(&T) -> (C::Key, D::Key),
        mut write: impl FnMut(&T, Rule),
    ) {
        let (left, right) = (&self.left, &self.right);
        let mut classes = [(0, 0); BURST];
        for chunk in items.chunks(BURST) {
            for (pair, item) in classes.iter_mut().zip(chunk) {
                let (x, y) = left_key(item);
                *pair = (left.left.class(cx, x), left.right.class(cx, y));
            }
            for (&(x, y), item) in classes.iter().zip(chunk) {
                let (u, v) = right_key(item);
                let first = left.pair(cx, x, y);
                let second = right.pair(cx, right.left.class(cx, u), right.right.class(cx, v));
                write(item, self.pair(cx, first, second));
            }
        }
    }
}

impl RuleTable {
    #[inline(always)]
    fn rule<'g>(&'g self, cx: &impl Resolve<'g>, left: u32, right: u32) -> Rule {
        // Keep the map lookup in the row argument to preserve optimized
        // evaluation order.
        Rule(self.rows.get(
            cx,
            {
                let row = self.class_map.get(cx, left);
                debug_assert!(
                    row < self.class_count,
                    "index {row} outside a table of {}",
                    self.class_count
                );
                debug_assert!(right < self.h_dim, "index {right} outside a table of {}", self.h_dim);
                row
            },
            right,
        ))
    }
}

impl RuleMap {
    #[inline(always)]
    fn rule<'g>(&'g self, cx: &impl Resolve<'g>, class: u32) -> Rule {
        Rule(self.line.get(cx, class))
    }
}

/// The first rule each class of a classifier matches.
#[repr(C)]
pub struct Decode<N> {
    map: RuleMap,
    input: ShmBox<N>,
}

impl<N> Decode<N>
where
    N: Node,
{
    /// The tree as the handler's calls read it, made once a generation by
    /// the context's prepare step, as [`Rules::prepare`] makes one.
    ///
    /// Refuses the generation with `EINVAL` for a prefix table whose blocks
    /// do not hold its pages or which the dataplane does not map.
    #[inline]
    pub fn prepare<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<DecodeRef<'p, N::Prepared<'p>>, Refusal> {
        Ok(DecodeRef {
            map: &self.map,
            input: self.input.resolve(cx).prepare(cx)?,
        })
    }
}

/// The first rule each class of a classifier matches, as the handler's calls
/// read it: the rule map and its prepared input, which [`Decode::prepare`]
/// makes.
pub struct DecodeRef<'p, N> {
    map: &'p RuleMap,
    input: N,
}

impl<'p, N> DecodeRef<'p, N>
where
    N: NodeRef<'p>,
{
    /// The first rule a key matches, [`Rule::NONE`] for none.
    #[inline(always)]
    pub fn lookup(&self, cx: &impl Resolve<'p>, key: N::Key) -> Rule {
        let class = self.input.class(cx, key);
        self.rule(cx, class)
    }

    /// The first rule the key of each item matches, [`Rule::NONE`] for none,
    /// a burst at a time as [`RulesRef::lookup_burst`] does.
    ///
    /// # Panics
    ///
    /// The rules are fewer than the items.
    #[inline]
    pub fn lookup_burst<T>(&self, cx: &impl Resolve<'p>, items: &[T], key: impl Fn(&T) -> N::Key, rules: &mut [Rule]) {
        let rules = &mut rules[..items.len()];
        for (items, rules) in items.chunks(BURST).zip(rules.chunks_mut(BURST)) {
            let keys = burst_keys(items, &key);
            let mut classes = [0; BURST];
            let classes = &mut classes[..items.len()];
            self.input.classes(cx, &keys[..items.len()], |&key| key, classes);
            for (rule, &class) in rules.iter_mut().zip(&*classes) {
                *rule = self.rule(cx, class);
            }
        }
    }
}

impl<'p, N> DecodeRef<'p, N> {
    /// The first rule of a class of the input.
    #[inline(always)]
    fn rule(&self, cx: &impl Resolve<'p>, class: u32) -> Rule {
        self.map.rule(cx, class)
    }
}

/// The key of each item of a burst of at most [`BURST`], each taken once,
/// and the default key past them.
///
/// Each slot is written once: a slot past the items gets the default key, a
/// slot of an item only its key.
#[inline(always)]
fn burst_keys<T, K>(items: &[T], key: impl Fn(&T) -> K) -> [K; BURST]
where
    K: Copy + Default,
{
    array::from_fn(|index| items.get(index).map_or_else(K::default, &key))
}

/// The classes of both inputs of a node over a burst of items.
///
/// Written into the caller's array of each side, the whole burst through the
/// left input, then through the right.
#[inline(always)]
fn sides<'p, L, R, T>(
    left: &L,
    right: &R,
    cx: &impl Resolve<'p>,
    items: &[T],
    key: &impl Fn(&T) -> (L::Key, R::Key),
    lefts: &mut [u32; BURST],
    rights: &mut [u32; BURST],
) where
    L: NodeRef<'p>,
    R: NodeRef<'p>,
{
    debug_assert!(items.len() <= BURST, "a burst of {} items", items.len());
    left.classes(cx, items, |item| key(item).0, &mut lefts[..items.len()]);
    right.classes(cx, items, |item| key(item).1, &mut rights[..items.len()]);
}

// The nodes leave no padding: a C table, then the offset words of the boxes.
const _: () = {
    type Edge = ShmBox<u8>;
    assert!(size_of::<Join<u8, u8>>() == size_of::<Joint>() + 2 * size_of::<Edge>());
    assert!(size_of::<Rules<u8, u8>>() == size_of::<RuleTable>() + 2 * size_of::<Edge>());
    assert!(size_of::<Decode<u8>>() == size_of::<RuleMap>() + size_of::<Edge>());
    assert!(offset_of!(Join<u8, u8>, table) == 0);
    assert!(offset_of!(Rules<u8, u8>, table) == 0);
    assert!(offset_of!(Decode<u8>, map) == 0);
};

/// The shared-memory impls of the nodes that hold their inputs.
macro_rules! holders {
    ($($name:ident<$($param:ident),*>;)*) => {$(
        // SAFETY: a `#[repr(C)]` struct of an opaque C object, which accepts
        // every pattern, and offset words, without padding (asserted above);
        // the C object leads, so the node has its alignment, and dropping is
        // a no-op.
        unsafe impl<$($param: ShmLayout),*> ShmLayout for $name<$($param),*> {}
    )*};
}

holders! {
    Join<L, R>;
    Rules<L, R>;
    Decode<N>;
}

mod sealed {
    pub trait Sealed {}

    impl Sealed for super::Net4Attr {}

    impl Sealed for super::Net6Attr {}

    impl Sealed for super::PortAttr {}

    impl Sealed for super::LineAttr {}

    impl<L, R> Sealed for super::Join<L, R> {}

    pub trait SealedRef {}

    impl SealedRef for super::Net4Ref<'_> {}

    impl SealedRef for super::Net6Ref<'_> {}

    impl SealedRef for &super::PortAttr {}

    impl SealedRef for &super::LineAttr {}

    impl<L, R> SealedRef for super::JoinRef<'_, L, R> {}
}

#[cfg(test)]
mod tests {
    use core::{
        array,
        mem::{offset_of, size_of},
    };

    use yanet_sdk_testing::{BlockArena, View};

    use super::{DecodeRef, JoinRef, RulesRef};
    use crate::{
        bindings,
        classify::{
            Joint, LineAttr, Rule, RuleMap, RuleTable,
            tests::{block, lay_line, lay_rows, put},
        },
    };

    /// The keys of the tests: pairs of bytes over both domains, more than a
    /// burst and not a whole number of bursts.
    fn keys() -> [(u8, u8); 40] {
        array::from_fn(|idx| ((idx * 7) as u8, (idx * 13 + 1) as u8))
    }

    /// The address of a byte attribute laid out in the arena, of the class
    /// of each byte.
    fn line_attr(arena: &'static BlockArena, class: impl Fn(u8) -> u32) -> usize {
        let attr = block(arena, size_of::<LineAttr>());
        let classes: [u32; 256] = array::from_fn(|byte| class(byte as u8));
        lay_line(arena, attr + offset_of!(bindings::classify_attr_line, line), &classes);
        attr
    }

    /// The node laid out at an address of the arena.
    fn node<T>(arena: &'static BlockArena, addr: usize) -> &'static T {
        // SAFETY: the tests lay a node out, aligned, as the C struct its
        // type mirrors before they read it, and write it no more.
        unsafe { &*arena.root().ptr::<T>(addr) }
    }

    /// verifies that a decode reads, one key at a time and a burst at a time,
    /// the rule of the joint class of the classes of both bytes of a key.
    #[test]
    fn test_decode_tree_reads_the_rule_of_the_joint_class() {
        let arena = BlockArena::new();
        let (left, right) = (
            line_attr(arena, |byte| u32::from(byte) % 3),
            line_attr(arena, |byte| u32::from(byte) % 2),
        );
        // The joint class of a pair is its row times two plus its column.
        let joint = block(arena, size_of::<Joint>());
        put(arena, joint + offset_of!(bindings::value_table, v_dim), 3u32);
        put(arena, joint + offset_of!(bindings::value_table, h_dim), 2u32);
        lay_rows(
            arena,
            joint + offset_of!(bindings::value_table, values),
            &[&[0, 1], &[2, 3], &[4, 5]],
        );
        // The last joint class matches no rule.
        let map = block(arena, size_of::<RuleMap>());
        lay_line(arena, map, &[10, 11, 12, 13, 14, Rule::NONE.0]);

        // SAFETY: laid out as the control plane builds it, and frozen for
        // the test.
        let view = unsafe { View::new(arena.root()) };
        let tree = DecodeRef {
            map: node(arena, map),
            input: JoinRef {
                table: node(arena, joint),
                left: node::<LineAttr>(arena, left),
                right: node::<LineAttr>(arena, right),
            },
        };
        let expected = keys().map(|(left, right)| match left % 3 * 2 + right % 2 {
            5 => Rule::NONE,
            class => Rule(10 + u32::from(class)),
        });
        assert_eq!(expected, keys().map(|key| tree.lookup(&view, key)));
        let mut burst = [Rule(7); 40];
        tree.lookup_burst(&view, &keys(), |&key| key, &mut burst);
        assert_eq!(expected, burst);
    }

    /// verifies that a rule table reads, one key at a time and a burst at a
    /// time, the rule of the class of the right byte in the row the class of
    /// the left byte maps to.
    #[test]
    fn test_rules_tree_reads_the_row_of_the_left_class() {
        type C = bindings::rule_table;
        let arena = BlockArena::new();
        let (left, right) = (
            line_attr(arena, |byte| u32::from(byte) % 3),
            line_attr(arena, |byte| u32::from(byte) % 2),
        );
        let table = block(arena, size_of::<RuleTable>());
        put(arena, table + offset_of!(C, v_dim), 3u32);
        put(arena, table + offset_of!(C, h_dim), 2u32);
        lay_line(arena, table + offset_of!(C, class_map), &[1, 0, 1]);
        lay_rows(arena, table + offset_of!(C, rows), &[&[5, Rule::NONE.0], &[2, 4]]);
        put(arena, table + offset_of!(C, class_count), 2u32);

        // SAFETY: laid out as the control plane builds it, and frozen for
        // the test.
        let view = unsafe { View::new(arena.root()) };
        let tree = RulesRef {
            table: node(arena, table),
            left: node::<LineAttr>(arena, left),
            right: node::<LineAttr>(arena, right),
        };
        let rows = [[Rule(5), Rule::NONE], [Rule(2), Rule(4)]];
        let expected = keys().map(|(left, right)| rows[[1, 0, 1][usize::from(left % 3)]][usize::from(right % 2)]);
        assert_eq!(expected, keys().map(|key| tree.lookup(&view, key)));
        let mut burst = [Rule(7); 40];
        tree.lookup_burst(&view, &keys(), |&key| key, &mut burst);
        assert_eq!(expected, burst);
    }

    #[test]
    #[cfg(debug_assertions)]
    #[should_panic(expected = "index 2 outside a table of 2")]
    fn test_rule_table_rejects_column_at_width() {
        type C = bindings::rule_table;
        let arena = BlockArena::new();
        let addr = block(arena, size_of::<RuleTable>());
        put(arena, addr + offset_of!(C, v_dim), 3u32);
        put(arena, addr + offset_of!(C, h_dim), 2u32);
        lay_line(arena, addr + offset_of!(C, class_map), &[1, 0, 1]);
        lay_rows(arena, addr + offset_of!(C, rows), &[&[7, 8], &[9, 10]]);
        put(arena, addr + offset_of!(C, class_count), 2u32);
        // SAFETY: this initialized rule table has consistent compact geometry
        // and remains frozen. Only the private accessor's column is invalid.
        let view = unsafe { View::new(arena.root()) };
        // SAFETY: the aligned block holds the initialized mirrored rule table.
        let table = unsafe { &*arena.root().ptr::<RuleTable>(addr) };
        table.rule(&view, 0, 2);
    }
}
