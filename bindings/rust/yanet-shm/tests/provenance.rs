//! The provenance and ownership model under Miri.
//!
//! The cases hold under Stacked and Tree Borrows with strict provenance.

use core::mem::{offset_of, size_of};

use yanet_sdk_testing::{BlockArena, View};
use yanet_shm::{
    opaque::Opaque,
    rel::ShmBox,
    resolve::{Graph as Token, Resolve},
};

/// A C-like object header: bytes C updates while Rust holds a reference to
/// the block around them.
///
/// Stands in for the C object that precedes a configuration body in a block
/// (a registry reference count, a memory-context sibling link).
#[repr(C)]
struct CHeader {
    /// Sibling link, rewritten by C.
    _link: u64,
    /// Counter, updated by C.
    counter: u64,
}

/// Offset of a counter C updates in its object header.
const COUNTER: usize = offset_of!(CHeader, counter);

/// A block as the control plane lays it out: a C object, then the body.
#[repr(C)]
struct Block<B> {
    header: Opaque<CHeader>,
    body: B,
}

/// Offset of the body inside a block of the graph.
const BODY_OFFSET: usize = offset_of!(Block<Graph>, body);

#[repr(C)]
struct Item {
    value: u64,
}

#[repr(C)]
struct Graph {
    boxed: ShmBox<Item>,
    items: ShmBox<[Item]>,
}

struct Delegated<'g>(Token<'g>);

impl<'g> Resolve<'g> for Delegated<'g> {
    fn graph(&self) -> Token<'g> {
        self.0
    }
}

/// Writes a word at `addr`.
///
/// # Safety
///
/// `addr` must be an aligned word of a live block of `arena` that nothing
/// references.
unsafe fn write(arena: &'static BlockArena, addr: usize, value: u64) {
    // SAFETY: the caller states that the word is in a live block.
    unsafe { arena.root().ptr::<u64>(addr).write(value) }
}

/// Points the relative slot at `slot` to `target`.
///
/// # Safety
///
/// As for `write`, at `slot`.
unsafe fn point(arena: &'static BlockArena, slot: usize, target: usize) {
    // SAFETY: guaranteed by the caller.
    unsafe { write(arena, slot, target.wrapping_sub(slot) as u64) };
}

/// A graph laid out as the control plane lays it out, in blocks of the arena:
/// the configuration block (the C object, then the body) with the supplied
/// boxed value and the items 0..4. Returns the header.
fn build(arena: &'static BlockArena, boxed_value: u64) -> usize {
    let header = arena.alloc(size_of::<Block<Graph>>()).as_ptr().addr();
    let body = header + BODY_OFFSET;
    let boxed = arena.alloc(size_of::<Item>()).as_ptr().addr();
    let items = arena.alloc(4 * size_of::<Item>()).as_ptr().addr();
    // SAFETY: words of the blocks just allocated.
    unsafe {
        write(arena, boxed, boxed_value);
        for idx in 0..4 {
            write(arena, items + idx * size_of::<Item>(), idx as u64);
        }
    }
    // SAFETY: both slots are words of the configuration block just allocated.
    unsafe {
        point(arena, body + offset_of!(Graph, boxed), boxed);
        point(arena, body + offset_of!(Graph, items), items);
    }
    // SAFETY: the length word of the slice slot in the configuration block.
    unsafe { write(arena, body + offset_of!(Graph, items) + ShmBox::<[Item]>::LEN_OFFSET, 4) };
    header
}

/// The graph's body, as a resolving context hands it out.
fn body(arena: &'static BlockArena, header: usize) -> &'static Graph {
    // SAFETY: a configuration block of the arena, valid by construction;
    // only the body is referenced, the C object stays opaque.
    unsafe { &(*arena.root().ptr::<Block<Graph>>(header)).body }
}

#[test]
fn test_provenance_resolution_through_the_root() {
    let arena = BlockArena::new();
    let header = build(arena, 7);
    let sibling = build(arena, 11);
    // SAFETY: the graph is valid and stays frozen for the test.
    let view = unsafe { View::new(arena.root()) };
    let delegated = Delegated(view.graph());

    let config = body(arena, header);

    assert_eq!(7, config.boxed.resolve(&delegated).value);
    assert_eq!(11, body(arena, sibling).boxed.resolve(&delegated.graph()).value);
    assert_eq!(
        vec![0, 1, 2, 3],
        config
            .items
            .resolve(&delegated)
            .iter()
            .map(|item| item.value)
            .collect::<Vec<_>>()
    );
}

#[test]
fn test_provenance_fixed_array_of_nested_slices() {
    fn fixed<'g, T, const N: usize>(edge: &'g ShmBox<[T; N]>, cx: &impl Resolve<'g>) -> &'g [T; N] {
        ShmBox::resolve(edge, cx)
    }

    fn slice<'g, T>(edge: &'g ShmBox<[T]>, cx: &impl Resolve<'g>) -> &'g [T] {
        edge.resolve(cx)
    }

    type Row = ShmBox<[[u64; 2]]>;
    type Table = ShmBox<[Row]>;
    type Tables = ShmBox<[Table; 2]>;

    let arena = BlockArena::new();
    let pairs = arena.alloc(size_of::<[[u64; 2]; 2]>()).as_ptr().addr();
    let rows = arena.alloc(size_of::<[Row; 2]>()).as_ptr().addr();
    let last = rows + size_of::<Row>();
    let edge = arena.alloc(size_of::<Tables>()).as_ptr().addr();
    let tables = arena.alloc(size_of::<[Table; 2]>()).as_ptr().addr();

    // SAFETY: all writes are to aligned words of the fresh blocks. The
    // first row and second table stay zeroed, representing empty slices.
    unsafe {
        write(arena, pairs + 3 * size_of::<u64>(), 42);
        point(arena, last, pairs);
        write(arena, last + Row::LEN_OFFSET, 2);
        point(arena, tables, rows);
        write(arena, tables + Table::LEN_OFFSET, 2);
        point(arena, edge, tables);
    }
    // SAFETY: the initialized graph belongs to the arena and stays frozen.
    let (config, view) = unsafe { (&*arena.root().ptr::<Tables>(edge), View::new(arena.root())) };

    let outer = fixed(config, &view);
    assert_eq!(tables, outer.as_ptr().addr());
    assert!(outer[1].is_empty());
    assert!(outer[1].resolve(&view).is_empty());

    let inner = slice(&outer[0], &view);
    assert_eq!(rows, inner.as_ptr().addr());
    assert!(inner[0].resolve(&view).is_empty());
    assert_eq!(2, inner[1].len());
    assert_eq!(pairs, last.wrapping_add_signed(inner[1].offset()));
    let values = ShmBox::resolve(&inner[1], &view);
    assert_eq!(pairs, values.as_ptr().addr());
    assert_eq!(Some(&[0, 42]), values.get(1));
}

/// verifies that a null slice does not use its descriptor as an element
/// pointer.
#[test]
fn test_provenance_empty_slice_of_cache_aligned_elements() {
    #[repr(C, align(64))]
    struct Line([u8; 64]);
    type Chunk = ShmBox<[Line]>;

    let arena = BlockArena::new();
    let chunks = arena.alloc(size_of::<[Chunk; 2]>());
    // SAFETY: the two zeroed descriptors are frozen empty slices. Only the
    // first slot is aligned for Line, just as in an array of worker chunks.
    let (slots, view) = unsafe { (&*chunks.cast::<[Chunk; 2]>().as_ptr(), View::new(arena.root())) };
    let empty = slots[1].resolve(&view);
    assert!(empty.is_empty());
    assert!(empty.as_ptr().is_aligned());
}

/// Reads a block's body while C writes into its object.
///
/// The reference is a function argument, so it is protected and covers the
/// whole block, header included, for the call.
#[inline(never)]
fn read_while_c_writes<'g>(block: &'g Block<Graph>, view: &View<'g>, write_c: impl FnOnce()) -> u64 {
    write_c();
    block.body.boxed.resolve(view).value
}

/// verifies that a C write to the opaque C object while Rust holds a
/// protected reference to the configuration block is not a conflict.
///
/// With a plain header type instead of `Opaque` Miri reports the write as UB.
#[test]
fn test_provenance_opaque_object_tolerates_c_writes() {
    let arena = BlockArena::new();
    let header = build(arena, 7);
    let root = arena.root();
    // SAFETY: a configuration block valid by construction; the object bytes
    // are opaque.
    let block = unsafe { &*root.ptr::<Block<Graph>>(header) };
    // SAFETY: the graph is valid and stays frozen apart from the object.
    let view = unsafe { View::new(root) };

    let value = read_while_c_writes(block, &view, || {
        // SAFETY: the write models C updating a counter of the C object.
        unsafe { root.ptr::<u64>(header + COUNTER).write(1) }
    });

    assert_eq!(7, value);
}
