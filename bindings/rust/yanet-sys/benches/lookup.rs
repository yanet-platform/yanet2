//! Classifier lookups over trees the native Go control plane builds, with
//! oracle checks outside timing.
//!
//! A Go test lays the trees out in one block with the assign fixture's
//! builder and writes it to the file `YANET_CLASSIFY_LOOKUP_TREES` names; `make
//! bench-classify` runs both steps. The block holds relative pointers only,
//! so a copy at the same page alignment reads as the original. Its head
//! carries the keys of each tree and the first rule each key matches, which
//! the Go test computes by a first-match scan of the rules.
//!
//! No dataplane mounts the copy, so the bench gives each slice of the trees its
//! address there, which the mount of the owning item does otherwise.
//!
//! A module's commit prepares the trees before timing, as the dataplane
//! commits a module context: over a configuration of the copy's trees and a
//! context laid out after the copy, in the same allocation.

extern crate alloc;

use alloc::alloc::{alloc_zeroed, handle_alloc_error};
use core::{
    alloc::Layout,
    hint::black_box,
    mem::{offset_of, size_of},
    ptr::{self, NonNull},
    time::Duration,
};
use std::{env, fs};

use criterion::{Criterion, Throughput, criterion_group, criterion_main};
use yanet_sdk_testing::View;
use yanet_shm::{
    rel::{RelPtr, ShmBox},
    root::ShmRoot,
    shm::ShmLayout,
};
use yanet_sys::{
    bindings,
    classify::{
        Decode, DecodeRef, Join, JoinRef, LineAttr, Net4Attr, Net4Ref, Net6Attr, Net6Ref, NodeRef, PortAttr, Rule,
        Rules, RulesRef,
    },
    dp::{__private::try_commit_module, Batch, CommitCx, Cx, Lend, Module, ModuleConfig, Refusal, Verdict},
};

/// The environment variable that names the file of the trees.
const TREES: &str = "YANET_CLASSIFY_LOOKUP_TREES";

/// The alignment of the copy of the block: the Go test maps the block at the
/// start of a page, so a copy at the start of a page keeps every block's
/// alignment, up to a page.
const PAGE: usize = 4096;

/// The keys each tree is looked up at: one burst.
const KEYS: usize = 32;

/// The alignment of each part laid out after the copy: a cache line, which
/// bounds the alignment of every part.
const LINE: usize = 64;

/// The protocol and the destination port joined.
type Transport = Join<LineAttr, PortAttr>;

/// The tree of the IPv4 rules: the networks joined, against the transport.
type Tree4 = Rules<Join<Net4Attr, Net4Attr>, Transport>;

/// The tree of the IPv6 rules, shaped as the IPv4 one.
type Tree6 = Rules<Join<Net6Attr, Net6Attr>, Transport>;

/// The tree of the rules of either family, by protocol and port only.
type TreeAny = Decode<Transport>;

/// The transport as the lookups read it.
type TransportRef<'p> = JoinRef<'p, &'p LineAttr, &'p PortAttr>;

/// A family's tree as the lookups read it, of the classifiers of its
/// networks.
type FamilyRef<'p, N> = RulesRef<'p, JoinRef<'p, N, N>, TransportRef<'p>>;

/// Source and destination addresses paired with protocol and port.
type RuleKey<A> = ((A, A), (u8, u16));

/// An IPv4 key: the addresses, the protocol and the destination port.
#[repr(C)]
struct Key4 {
    src: [u8; 4],
    dst: [u8; 4],
    proto: u8,
    port: u16,
}

/// An IPv6 key.
#[repr(C)]
struct Key6 {
    src: [u8; 16],
    dst: [u8; 16],
    proto: u8,
    port: u16,
}

/// A key of the tree of either family.
#[repr(C)]
struct Key {
    proto: u8,
    port: u16,
}

/// The head of the block, as the Go test writes it: its own size, the
/// trees, the first of their slices, and the keys of each tree with the index
/// of the first rule each matches, -1 for none.
#[repr(C)]
struct Head {
    size: u64,
    v4: ShmBox<Tree4>,
    v6: ShmBox<Tree6>,
    any: ShmBox<TreeAny>,
    /// The actions of the assign configuration the trees are built for, which
    /// the block leaves empty.
    _actions: ShmBox<[u8]>,
    slices: RelPtr<bindings::shm_vmap_desc>,
    keys4: [Key4; KEYS],
    want4: [i32; KEYS],
    keys6: [Key6; KEYS],
    want6: [i32; KEYS],
    transport: [Key; KEYS],
    want_any: [i32; KEYS],
}

/// The configuration of the bench's module: the trees of the copy.
#[repr(C)]
struct Trees {
    v4: ShmBox<Tree4>,
    v6: ShmBox<Tree6>,
    any: ShmBox<TreeAny>,
}

// SAFETY: a `#[repr(C)]` struct of three offset words without padding, which
// accept every pattern and need no drop, aligned to 8.
unsafe impl ShmLayout for Trees {}

/// The trees as the lookups read them, which the module's commit prepares.
struct Prepared<'p> {
    v4: FamilyRef<'p, Net4Ref<'p>>,
    v6: FamilyRef<'p, Net6Ref<'p>>,
    any: DecodeRef<'p, TransportRef<'p>>,
}

/// The module whose commit prepares the trees, as a module's prepare step
/// does.
struct Lookup;

impl Module for Lookup {
    const NAME: &'static str = "lookup";
    type Config = Trees;
    type Prepared<'p> = Lend<Prepared<'p>>;

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Lend<Prepared<'p>>, Refusal> {
        let trees = cx.config();
        Ok(Lend(Prepared {
            v4: trees.v4.resolve(cx).prepare(cx)?,
            v6: trees.v6.resolve(cx).prepare(cx)?,
            any: trees.any.resolve(cx).prepare(cx)?,
        }))
    }
}

/// Gives each slice on the list that starts at the link its address, as the
/// dataplane's mount does before a commit.
///
/// # Panics
///
/// When a slice takes several blocks, which only the dataplane can map into one
/// range.
///
/// # Safety
///
/// The link is a relative pointer in the root's mapping, to the first of the
/// descriptors the control plane listed there, which nothing references.
unsafe fn mount(root: ShmRoot, mut link: *const isize) {
    // SAFETY: every link, descriptor and table of blocks lies in the mapping as
    // the control plane wrote it, referenced by nothing (caller contract).
    unsafe {
        while link.read() != 0 {
            let desc = root.rel::<bindings::shm_vmap_desc>(link.addr(), link.read());
            let table = (&raw const (*desc).extents).cast::<isize>();
            let extent = root.rel::<bindings::shm_vmap_extent>(table.addr(), table.read());
            assert_eq!(1, (*extent).extent_count, "a slice of the trees takes several blocks");
            let block = (&raw const (*extent).block).cast::<isize>();
            (&raw mut (*desc).abs_view).write(root.rel(block.addr(), block.read()));
            link = (&raw const (*desc).next).cast();
        }
    }
}

/// A page-aligned copy of the block the file holds, leaked: its root, its
/// head and its trees as the module's commit prepared them.
///
/// The configuration, the context and its prepared buffer lie after the copy,
/// in the same allocation, so the commit resolves the trees through the root
/// of the whole of it.
///
/// # Panics
///
/// When the file cannot be read, holds no head of this layout or the commit
/// refuses the trees.
fn load() -> (ShmRoot, &'static Head, &'static Prepared<'static>) {
    let path = env::var_os(TREES)
        .unwrap_or_else(|| panic!("{TREES} names no file of trees; run `make bench-classify` at the repository root"));
    let bytes = fs::read(&path).unwrap_or_else(|err| panic!("{}: {err}", path.display()));
    assert!(
        bytes.len() >= size_of::<Head>(),
        "{}: {} bytes hold no head",
        path.display(),
        bytes.len()
    );
    let config = bytes.len().next_multiple_of(LINE);
    let ectx = (config + size_of::<ModuleConfig<Trees>>()).next_multiple_of(LINE);
    let prepared = (ectx + size_of::<bindings::module_ectx>()).next_multiple_of(LINE);
    let layout = Layout::from_size_align(prepared + size_of::<Lend<Prepared<'static>>>(), PAGE).expect("block layout");
    // SAFETY: the layout has a non-zero size, at least that of the head.
    let base = NonNull::new(unsafe { alloc_zeroed(layout) }).unwrap_or_else(|| handle_alloc_error(layout));
    // SAFETY: the copy fills the start of the fresh allocation, which is
    // never freed.
    unsafe { base.copy_from_nonoverlapping(NonNull::from(bytes.as_slice()).cast(), bytes.len()) };
    let root = ShmRoot::from_mapping(base);
    // SAFETY: the allocation is aligned for the head, holds its bytes, every
    // pattern of which its fields accept, and its head is never written
    // again.
    let head = unsafe { base.cast::<Head>().as_ref() };
    assert_eq!(
        size_of::<Head>() as u64,
        head.size,
        "{}: the head is of another layout; rebuild it with `make bench-classify`",
        path.display()
    );
    // SAFETY: the head's link to the slices the Go builder listed, which lie
    // in the copy outside the head.
    unsafe { mount(root, root.ptr(base.as_ptr().addr() + offset_of!(Head, slices))) };
    // SAFETY: the root covers the whole allocation, whose trees the Go
    // builder completed and nothing writes again.
    let view = unsafe { View::new(root) };
    let body = config + ModuleConfig::<Trees>::BODY_OFFSET;
    let edges = [
        (offset_of!(Trees, v4), ptr::from_ref(head.v4.resolve(&view)).addr()),
        (offset_of!(Trees, v6), ptr::from_ref(head.v6.resolve(&view)).addr()),
        (offset_of!(Trees, any), ptr::from_ref(head.any.resolve(&view)).addr()),
    ];
    // SAFETY: each box of the zeroed configuration body after the copy takes
    // the offset of the tree the head's box holds, and the context, written
    // after it, names the configuration and its prepared buffer.
    unsafe {
        for (field, tree) in edges {
            let slot = root.ptr::<isize>(base.as_ptr().addr() + body + field);
            slot.write(tree as isize - slot.addr() as isize);
        }
        root.ptr::<bindings::module_ectx>(base.as_ptr().addr() + ectx)
            .write(bindings::module_ectx {
                abs_cp_module: root.ptr(base.as_ptr().addr() + config),
                abs_module_prepared: root.ptr(base.as_ptr().addr() + prepared),
                ..Default::default()
            });
    }
    // SAFETY: the context and its configuration lie in the allocation, whose
    // root the context's address carries, frozen for the rest of the run,
    // and the prepared buffer is the context's own.
    unsafe {
        try_commit_module::<Lookup>(
            root.ptr(base.as_ptr().addr() + ectx),
            root.ptr(base.as_ptr().addr() + config),
        )
    }
    .unwrap_or_else(|refusal| panic!("the commit refuses the trees: {refusal:?}"));
    // SAFETY: the commit wrote the prepared trees into the buffer, which
    // nothing writes again.
    let Lend(trees) = unsafe { &*root.ptr::<Lend<Prepared<'static>>>(base.as_ptr().addr() + prepared) };
    (root, head, trees)
}

/// The indices of the first rules the Go test's first-match scan found,
/// `None` for none.
fn indices(want: &[i32]) -> Vec<Option<usize>> {
    want.iter().map(|&rule| usize::try_from(rule).ok()).collect()
}

/// Measures the same key batch in scalar and burst form after checking both.
fn measure<K: Copy>(
    criterion: &mut Criterion,
    name: &str,
    keys: &[K],
    expected: &[Option<usize>],
    lookup: impl Fn(K) -> Rule,
    burst: impl Fn(&[K], &mut [Rule]),
) {
    let single = keys.iter().map(|&key| lookup(key).index()).collect::<Vec<_>>();
    assert_eq!(expected, single);
    let mut output = vec![Rule::NONE; keys.len()];
    burst(keys, &mut output);
    let actual = output.iter().map(|rule| rule.index()).collect::<Vec<_>>();
    assert_eq!(expected, actual);

    let mut group = criterion.benchmark_group(name);
    group.throughput(Throughput::Elements(keys.len() as u64));
    group.bench_function("scalar", |bench| {
        bench.iter(|| {
            for &key in black_box(keys) {
                black_box(lookup(black_box(key)));
            }
        });
    });
    group.bench_function("burst", |bench| {
        bench.iter(|| {
            burst(black_box(keys), black_box(&mut output));
            black_box(&output);
        });
    });
    group.finish();
}

/// Checks the order and rule of each item across a burst boundary, then
/// times a single burst with results written by packet position.
fn measure_pairs<'g, N>(
    criterion: &mut Criterion,
    name: &str,
    view: &View<'g>,
    tree: &FamilyRef<'g, N>,
    keys: &[RuleKey<N::Key>],
    want: &[i32],
) where
    N: NodeRef<'g>,
{
    let positions = (0..keys.len()).rev().collect::<Vec<_>>();
    let addresses = |&i: &usize| keys[i].0;
    let transport = |&i: &usize| keys[i].1;
    let mut items = positions.clone();
    items.extend([2, 0, 1]);
    let expected = indices(want);
    let mut actual = Vec::new();
    tree.lookup_pairs(view, &items, addresses, transport, |&i, rule| {
        actual.push((i, rule.index()))
    });
    assert_eq!(items.iter().map(|&i| (i, expected[i])).collect::<Vec<_>>(), actual);

    let mut output = vec![Rule::NONE; keys.len()];
    let mut rules = [Rule::NONE; KEYS];
    let mut group = criterion.benchmark_group(format!("{name}/positions"));
    group.throughput(Throughput::Elements(keys.len() as u64));
    group.bench_function("burst", |bench| {
        bench.iter(|| {
            let items = black_box(&positions);
            tree.lookup_burst(view, items, |&i| keys[i], &mut rules);
            for (&i, &rule) in items.iter().zip(&rules) {
                output[i] = rule;
            }
            black_box(&output);
        });
    });
    group.bench_function("pairs", |bench| {
        bench.iter(|| {
            tree.lookup_pairs(view, black_box(&positions), addresses, transport, |&i, rule| {
                output[i] = rule
            });
            black_box(&output);
        });
    });
    group.finish();
}

fn lookup(criterion: &mut Criterion) {
    let (root, head, trees) = load();
    // SAFETY: the root covers the whole leaked copy of the block, whose
    // trees the Go builder completed and nothing writes again.
    let view = unsafe { View::new(root) };
    let (tree4, tree6, decode) = (&trees.v4, &trees.v6, &trees.any);
    let keys4 = head
        .keys4
        .iter()
        .map(|key| ((key.src, key.dst), (key.proto, key.port)))
        .collect::<Vec<_>>();
    let keys6 = head
        .keys6
        .iter()
        .map(|key| ((key.src, key.dst), (key.proto, key.port)))
        .collect::<Vec<_>>();
    let transport = head
        .transport
        .iter()
        .map(|key| (key.proto, key.port))
        .collect::<Vec<_>>();

    measure(
        criterion,
        "rules4",
        &keys4,
        &indices(&head.want4),
        |key| tree4.lookup(&view, key),
        |keys, output| tree4.lookup_burst(&view, keys, |&key| key, output),
    );
    measure_pairs(criterion, "rules4", &view, tree4, &keys4, &head.want4);
    measure(
        criterion,
        "rules6",
        &keys6,
        &indices(&head.want6),
        |key| tree6.lookup(&view, key),
        |keys, output| tree6.lookup_burst(&view, keys, |&key| key, output),
    );
    measure_pairs(criterion, "rules6", &view, tree6, &keys6, &head.want6);
    measure(
        criterion,
        "decode",
        &transport,
        &indices(&head.want_any),
        |key| decode.lookup(&view, key),
        |keys, output| decode.lookup_burst(&view, keys, |&key| key, output),
    );
}

criterion_group! {
    name = benches;
    config = Criterion::default().sample_size(100).warm_up_time(Duration::from_millis(500)).measurement_time(Duration::from_millis(1500));
    targets = lookup
}
criterion_main!(benches);
