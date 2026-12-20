//! Miri reach of per-worker state: a handler opens its worker's slot or region
//! through the handle a module's or an object's prepare step made, across
//! calls and next to other workers' slots and regions, and a commit refuses a
//! prepared value whose handles lend one block twice. The handles are held
//! by hand-written prepared values and by those `#[derive(Open)]` generates,
//! one object each or a slice of linked objects.

use alloc::{vec, vec::Vec};
use core::{assert_matches, cell::Cell, ffi::c_int, marker::PhantomData, mem::offset_of};

use yanet_sdk::{Open, Storage};
use yanet_sdk_testing::BlockArena;
use yanet_shm::{
    rel::{RelPtr, ShmBox},
    shm::ShmLayout,
};
use yanet_sys::{
    bindings,
    dp::{
        __private::CommitRefusal, AsObjectLink, Batch, BoundCounter, CommitCx, Counter, Cx, Module, Object,
        ObjectCommitCx, ObjectConfig, ObjectLink, ObjectRef, ObjectSlice, ObjectsMut, PerWorker, Refusal, Verdict,
        WorkerSlice, WorkerSlot,
    },
};

use crate::common::{Ectx, commit_object, numbered, object_hook_status, try_commit_object_of, write};

/// Workers the slots are laid out for.
const WORKERS: usize = 3;

/// What a packet of an odd first byte adds to its worker's slot.
const ODD: u64 = 1 << 32;

/// Values in a slot of an array, wide enough that a copy of it costs.
#[cfg(miri)]
const VALUES: usize = 96;

/// Configuration of a counting module: a slot of `T` per worker.
#[repr(C)]
struct Config<T = u64> {
    seen: PerWorker<T>,
}

// SAFETY: a per-worker field, an offset and a count, which accept every bit
// pattern, with no padding and no drop.
unsafe impl<T: Copy + ShmLayout> ShmLayout for Config<T> {}

/// The context of a module of a counting configuration over a slot block of
/// [`WORKERS`] zeroed slots, committed on the given worker, and the block's
/// address.
fn seen<T: Copy + ShmLayout, M: Module<Config = Config<T>>>(worker: u64) -> (Ectx<M>, usize) {
    let mut slots = 0;
    // SAFETY: the words are a null per-worker field the setup points at the
    // slot block of every worker before the commit; the module counts no
    // counter and redirects no packet.
    let ectx = unsafe {
        Ectx::<M>::on_worker(worker, &[0, WORKERS as u64], |arena, body, _| {
            let size = PerWorker::<T>::block_size(WORKERS).expect("block size");
            slots = arena.alloc(size).as_ptr().addr();
            write(arena, body, slots as isize - body as isize);
        })
    };
    (ectx, slots)
}

/// The value in each slot of a block of slots of `T`.
fn slots<T: Copy + ShmLayout, M: Module>(ectx: &Ectx<M>, block: usize) -> [T; WORKERS] {
    // SAFETY: each slot lies in the block, aligned, and was zeroed by the
    // arena, which `T` accepts, or written by a handler that has returned.
    core::array::from_fn(|worker| unsafe {
        ectx.arena
            .root()
            .ptr::<T>(PerWorker::<T>::first_slot(block) + worker * PerWorker::<T>::STRIDE)
            .read()
    })
}

/// Counts the packets of its worker through the handle its prepare step made,
/// and passes them: one of an even first byte in place, in the low half, and
/// the others by a copy read out and written back, in the high half.
struct Held;

impl Module for Held {
    const NAME: &'static str = "held";
    type Config = Config;
    type Prepared<'p> = WorkerSlot<'p, u64>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, seen, _) = cx.split();
        batch.dispatch(|packet| {
            if packet.data()[0] % 2 == 0 {
                *seen += 1;
            } else {
                let count = *seen;
                *seen = count + ODD;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().seen.handle(cx))
    }
}

/// verifies that a module's prepare step finds its worker and makes the
/// handle of that worker's slot, in which the handler finds what its earlier
/// calls left, and that no other slot changes.
#[test]
fn test_per_worker_handle_of_a_module_carries_over_between_calls_of_its_worker() {
    let (mut ectx, block) = seen::<u64, Held>(1);

    ectx.run(&mut numbered(2));
    ectx.run(&mut numbered(3));

    // First bytes 0, 1, then 0, 1, 2: three even and two odd.
    assert_eq!([0, 3 + 2 * ODD, 0], slots::<u64, _>(&ectx, block));
}

/// Counts the packets of its worker in place, in the value of its worker's
/// array slot that the first byte selects, through the handle its prepare
/// step made, and passes them.
#[cfg(miri)]
struct InPlace;

#[cfg(miri)]
impl Module for InPlace {
    const NAME: &'static str = "in_place";
    type Config = Config<[u64; VALUES]>;
    type Prepared<'p> = WorkerSlot<'p, [u64; VALUES]>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, seen, _) = cx.split();
        batch.dispatch(|packet| {
            seen[usize::from(packet.data()[0])] += 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().seen.handle(cx))
    }
}

/// verifies that a handler changing its worker's opened array slot in place
/// finds what its earlier call left there, and that no other slot changes.
#[cfg(miri)]
#[test]
fn test_per_worker_opened_slot_changes_in_place_across_calls() {
    let (mut ectx, block) = seen::<[u64; VALUES], InPlace>(1);

    ectx.run(&mut numbered(2));
    ectx.run(&mut numbered(3));

    let mut counted = [0; VALUES];
    counted[..3].copy_from_slice(&[2, 2, 1]);
    assert_eq!(
        [[0; VALUES], counted, [0; VALUES]],
        slots::<[u64; VALUES], _>(&ectx, block)
    );
}

/// Per packet, counts in the first value of its worker's opened array slot,
/// sets the second to ten times the first as it reads it back, and the third
/// to one more than the second, then passes it.
#[cfg(miri)]
struct Mixed;

#[cfg(miri)]
impl Module for Mixed {
    const NAME: &'static str = "mixed";
    type Config = Config<[u64; VALUES]>;
    type Prepared<'p> = WorkerSlot<'p, [u64; VALUES]>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, seen, _) = cx.split();
        batch.dispatch(|_| {
            seen[0] += 1;
            let first = seen[0];
            seen[1] = first * 10;
            let second = seen[1];
            seen[2] = second + 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().seen.handle(cx))
    }
}

/// verifies that a handler reads back from its opened slot what it wrote
/// there.
#[cfg(miri)]
#[test]
fn test_per_worker_opened_slot_reads_back_what_it_wrote() {
    let (mut ectx, block) = seen::<[u64; VALUES], Mixed>(0);

    ectx.run(&mut numbered(3));

    let mut mixed = [0; VALUES];
    mixed[..3].copy_from_slice(&[3, 30, 31]);
    assert_eq!(
        [mixed, [0; VALUES], [0; VALUES]],
        slots::<[u64; VALUES], _>(&ectx, block)
    );
}

/// An object with a slot per worker, which prepares the handle of its
/// context's worker.
struct Budgets;

impl Object for Budgets {
    const TYPE: &'static str = "budgets";
    type Config = PerWorker<u64>;
    type Prepared<'p> = WorkerSlot<'p, u64>;

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().handle(cx))
    }
}

/// Counts the packets of its worker through the handle the linked object
/// prepared, opened through the module's handle on the object, and passes
/// them.
struct Linked;

impl Module for Linked {
    const NAME: &'static str = "linked";
    type Config = ObjectLink<Budgets>;
    type Prepared<'p> = ObjectRef<'p, Budgets>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, seen, _) = cx.split();
        batch.dispatch(|_| {
            *seen += 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().handle(cx))
    }
}

/// Lays out an object of type `O` of per-worker budgets and commits it for the
/// given worker through its commit hook; returns its context and its slot
/// block.
///
/// # Safety
///
/// Nothing references the arena's blocks the layout allocates.
unsafe fn budgets<O: Object<Config = PerWorker<u64>>>(arena: &'static BlockArena, worker: u64) -> (usize, usize) {
    // SAFETY: the object is laid out in blocks just allocated (caller
    // contract), and its commit entry runs over the context laid out for it.
    unsafe {
        let (object_ectx, object, slots) = lay_out_budgets::<O>(arena, worker);
        commit_object::<O>(arena, object_ectx, object);
        (object_ectx, slots)
    }
}

/// Lays out an object of type `O` of per-worker budgets for the given worker,
/// not yet committed; returns its context, its configuration and its slot
/// block.
///
/// # Safety
///
/// Nothing references the arena's blocks the layout allocates.
unsafe fn lay_out_budgets<O: Object<Config = PerWorker<u64>>>(
    arena: &'static BlockArena,
    worker: u64,
) -> (usize, usize, usize) {
    let root = arena.root();
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let (slots, object, object_ectx, prepared) = (
        alloc(PerWorker::<u64>::block_size(WORKERS).expect("block size")),
        alloc(size_of::<ObjectConfig<PerWorker<u64>>>()),
        alloc(size_of::<bindings::object_ectx>()),
        alloc(size_of::<O::Prepared<'static>>()),
    );
    let body = object + ObjectConfig::<PerWorker<u64>>::BODY_OFFSET;
    let object_context = bindings::object_ectx {
        abs_cp_object: root.ptr(object),
        abs_object_prepared: root.ptr(prepared),
        worker_idx: worker,
        ..Default::default()
    };
    // SAFETY: every write lands in a block just allocated for its value.
    unsafe {
        write(arena, body, [slots as isize - body as isize, WORKERS as isize]);
        write(arena, object_ectx, object_context);
    }
    (object_ectx, object, slots)
}

/// Links the module context to the object contexts, in order.
///
/// # Safety
///
/// Each object context lies in the arena, committed, of the type the module's
/// configuration names at its link index.
unsafe fn link_to(arena: &'static BlockArena, context: &mut bindings::module_ectx, objects: &[usize]) {
    let root = arena.root();
    let links = arena
        .alloc(objects.len() * size_of::<bindings::module_object_link_ectx>())
        .as_ptr()
        .addr();
    for (idx, object_ectx) in objects.iter().enumerate() {
        let link = bindings::module_object_link_ectx {
            abs_object_ectx: root.ptr(*object_ectx),
            ..Default::default()
        };
        // SAFETY: the link table was just allocated with an entry per object.
        unsafe {
            write(
                arena,
                links + idx * size_of::<bindings::module_object_link_ectx>(),
                link,
            )
        };
    }
    context.object_link_count = objects.len() as u64;
    context.abs_object_links = root.ptr(links);
}

/// Lays out an object of per-worker budgets, committed for the given worker,
/// as the one link of the module context, and returns its slot block.
///
/// # Safety
///
/// The context is the one of a module whose configuration names link 0 of
/// the budgets type.
unsafe fn link_budgets(arena: &'static BlockArena, context: &mut bindings::module_ectx, worker: u64) -> usize {
    // SAFETY: the object is laid out in blocks just allocated, and linked as
    // the configuration names it (caller contract).
    unsafe {
        let (object_ectx, slots) = budgets::<Budgets>(arena, worker);
        link_to(arena, context, &[object_ectx]);
        slots
    }
}

/// verifies that an object's prepare step makes the handle of the worker its
/// context records, and that a module linking the object counts in that slot
/// through its handle on the object.
#[test]
fn test_per_worker_handle_of_an_object_is_opened_through_a_link_handle() {
    let block = Cell::new(0);
    // SAFETY: the configuration names link 0, which the setup lays out; the
    // module redirects no packet.
    let mut ectx =
        unsafe { Ectx::<Linked>::on_worker(1, &[0], |arena, _, context| block.set(link_budgets(arena, context, 1))) };

    ectx.run(&mut numbered(2));
    ectx.run(&mut numbered(1));

    assert_eq!([0, 3, 0], slots::<u64, _>(&ectx, block.get()));
}

/// Counts the packets of its worker through the handle its prepare step made
/// on the linked object's slots, and passes them.
struct LinkHeld;

impl Module for LinkHeld {
    const NAME: &'static str = "link_held";
    type Config = ObjectLink<Budgets>;
    type Prepared<'p> = WorkerSlot<'p, u64>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, seen, _) = cx.split();
        batch.dispatch(|_| {
            *seen += 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().resolve(cx).handle(cx))
    }
}

/// verifies that a module's prepare step makes a handle on its worker's slot
/// of a linked object, which the handler counts through.
#[test]
fn test_per_worker_handle_of_a_module_on_a_linked_object_counts_in_its_workers_slot() {
    let block = Cell::new(0);
    // SAFETY: as above, and the object holds a slot for every worker.
    let mut ectx =
        unsafe { Ectx::<LinkHeld>::on_worker(2, &[0], |arena, _, context| block.set(link_budgets(arena, context, 2))) };

    ectx.run(&mut numbered(2));

    assert_eq!([0, 0, 2], slots::<u64, _>(&ectx, block.get()));
}

/// An object whose prepare step resolves its one per-worker field twice and
/// keeps both handles.
struct Twice;

impl Object for Twice {
    const TYPE: &'static str = "twice";
    type Config = PerWorker<u64>;
    type Prepared<'p> = (WorkerSlot<'p, u64>, WorkerSlot<'p, u64>);

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok((cx.config().handle(cx), cx.config().handle(cx)))
    }
}

/// verifies that a commit refuses a prepared value holding two handles of one
/// slot, made by resolving one field twice.
#[test]
fn test_per_worker_handles_of_one_field_resolved_twice_are_refused() {
    let arena = BlockArena::new();

    // SAFETY: the object is laid out in blocks just allocated, and its commit
    // runs over the context laid out for it.
    let committed = unsafe {
        let (object_ectx, object, _) = lay_out_budgets::<Twice>(arena, 1);
        try_commit_object_of::<Twice>(arena, object_ectx, object)
    };

    assert_matches!(committed, Err(CommitRefusal::Overlap(..)));
}

/// verifies that the commit hook refuses the generation with `EINVAL` over a
/// prepared value whose handles overlap.
#[test]
fn test_commit_hook_refuses_an_overlap_with_einval() {
    let arena = BlockArena::new();

    // SAFETY: as for the commit above, through the type's hook.
    let status = unsafe {
        let (object_ectx, object, _) = lay_out_budgets::<Twice>(arena, 1);
        object_hook_status::<Twice>(arena, object_ectx, object)
    };

    assert_eq!(-(bindings::EINVAL as c_int), status);
}

/// Configuration of a module linking two objects of per-worker budgets.
#[repr(C)]
struct Pair {
    first: ObjectLink<Budgets>,
    second: ObjectLink<Budgets>,
}

// SAFETY: two link indices, which accept every bit pattern, with no padding
// and no drop.
unsafe impl ShmLayout for Pair {}

/// Keeps a handle on each object it links, and passes every packet.
struct Pairing;

impl Module for Pairing {
    const NAME: &'static str = "pairing";
    type Config = Pair;
    type Prepared<'p> = (ObjectRef<'p, Budgets>, ObjectRef<'p, Budgets>);

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok((cx.config().first.handle(cx), cx.config().second.handle(cx)))
    }
}

/// The commit of a module's handles on the objects its two link fields name:
/// one object, through the one link index both fields share, as the control
/// plane links an object once per type and name, or two objects of their own.
fn commit_pairing(shared: bool) -> Result<(), CommitRefusal> {
    let config: &[u64] = if shared { &[0, 0] } else { &[0, 1] };
    // SAFETY: the configuration names links 0 and, unless shared, 1, which the
    // setup lays out to objects of the budgets type; the module redirects no
    // packet.
    unsafe {
        Ectx::<Pairing>::try_on_worker(1, config, |arena, _, context| {
            let (first, _) = budgets::<Budgets>(arena, 1);
            if shared {
                link_to(arena, context, &[first]);
            } else {
                let (second, _) = budgets::<Budgets>(arena, 1);
                link_to(arena, context, &[first, second]);
            }
        })
    }
    .map(drop)
}

/// verifies that a commit refuses a module's handles on one object through two
/// link fields naming it.
#[test]
fn test_per_worker_handles_of_one_object_through_two_link_fields_are_refused() {
    assert_matches!(commit_pairing(true), Err(CommitRefusal::Overlap(..)));
}

/// verifies that a commit accepts a module's handles on two objects of one
/// type, one through each link.
#[test]
fn test_per_worker_handles_of_two_objects_of_one_type_are_accepted() {
    assert_matches!(commit_pairing(false), Ok(()));
}

/// An object whose prepared value is plain, a reference to its configuration,
/// which lends no worker memory of its own.
struct Seed;

impl Object for Seed {
    const TYPE: &'static str = "seed";
    type Config = u64;
    type Prepared<'p> = &'p u64;

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config())
    }
}

/// Configuration of a module linking two objects of the plain type.
#[repr(C)]
struct SeedPair {
    first: ObjectLink<Seed>,
    second: ObjectLink<Seed>,
}

// SAFETY: two link indices, which accept every bit pattern, with no padding
// and no drop.
unsafe impl ShmLayout for SeedPair {}

/// Keeps a handle on each plain object it links, and passes every packet.
struct SeedPairing;

impl Module for SeedPairing {
    const NAME: &'static str = "seed_pairing";
    type Config = SeedPair;
    type Prepared<'p> = (ObjectRef<'p, Seed>, ObjectRef<'p, Seed>);

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok((cx.config().first.handle(cx), cx.config().second.handle(cx)))
    }
}

/// Lays out an object of the plain type and commits it through its commit
/// hook; returns its context.
///
/// # Safety
///
/// Nothing references the arena's blocks the layout allocates.
unsafe fn seed(arena: &'static BlockArena) -> usize {
    let root = arena.root();
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let (object, object_ectx, prepared) = (
        alloc(size_of::<ObjectConfig<u64>>()),
        alloc(size_of::<bindings::object_ectx>()),
        alloc(size_of::<<Seed as Object>::Prepared<'static>>()),
    );
    let object_context = bindings::object_ectx {
        abs_cp_object: root.ptr(object),
        abs_object_prepared: root.ptr(prepared),
        worker_idx: 1,
        ..Default::default()
    };
    // SAFETY: every write lands in a block just allocated for its value, and
    // the object's commit entry runs over the context laid out for it.
    unsafe {
        write(arena, object + ObjectConfig::<u64>::BODY_OFFSET, 7_u64);
        write(arena, object_ectx, object_context);
        commit_object::<Seed>(arena, object_ectx, object);
    }
    object_ectx
}

/// verifies that a commit refuses a module's two handles on one object whose
/// prepared value lends no worker memory, through two link fields naming it:
/// the handles claim the object's prepared value itself.
#[test]
fn test_per_worker_handles_of_one_plain_object_through_two_link_fields_are_refused() {
    // SAFETY: both link fields name link 0, as the control plane links one
    // object once, which the setup lays out to an object of the plain type;
    // the module redirects no packet.
    let committed = unsafe {
        Ectx::<SeedPairing>::try_on_worker(1, &[0, 0], |arena, _, context| {
            let object = seed(arena);
            link_to(arena, context, &[object]);
        })
    }
    .map(drop);

    assert_matches!(committed, Err(CommitRefusal::Overlap(..)));
}

/// Keeps a handle on its worker's slot of the linked object and one on the
/// object, whose prepared value holds a handle of the same slot, and passes
/// every packet.
struct Overlap;

impl Module for Overlap {
    const NAME: &'static str = "overlap";
    type Config = ObjectLink<Budgets>;
    type Prepared<'p> = (WorkerSlot<'p, u64>, ObjectRef<'p, Budgets>);

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok((cx.config().resolve(cx).handle(cx), cx.config().handle(cx)))
    }
}

/// verifies that a commit refuses a module's handle on a linked object's slot
/// next to its handle on the object, whose prepared value lends the same
/// slot.
#[test]
fn test_per_worker_handle_overlapping_a_linked_objects_handle_is_refused() {
    // SAFETY: the configuration names link 0, which the setup lays out; the
    // module redirects no packet.
    let committed = unsafe {
        Ectx::<Overlap>::try_on_worker(1, &[0], |arena, _, context| {
            link_budgets(arena, context, 1);
        })
    }
    .map(drop);

    assert_matches!(committed, Err(CommitRefusal::Overlap(..)));
}

/// Values in a worker's region.
const LEN: usize = 5;

/// Configuration of a region-counting module: a region of `u64`s per worker.
#[repr(C)]
struct Regions {
    table: PerWorker<[u64]>,
}

// SAFETY: a per-worker slice field, an offset and two counts, which accept
// every bit pattern, with no padding and no drop.
unsafe impl ShmLayout for Regions {}

/// Allocates [`WORKERS`] zeroed region blocks of `len` values.
fn region_blocks(arena: &'static BlockArena, len: usize) -> [usize; WORKERS] {
    let size = PerWorker::<[u64]>::region_block(len).expect("region size");
    core::array::from_fn(|_| arena.alloc(size).as_ptr().addr())
}

/// Lays out the table and the [`WORKERS`] zeroed regions of `len` values of a
/// per-worker slice field at an address, and returns the region blocks.
///
/// # Safety
///
/// The address is a per-worker slice field in a block of the arena that
/// nothing references.
unsafe fn lay_out_regions(arena: &'static BlockArena, field: usize, len: usize) -> [usize; WORKERS] {
    let blocks = region_blocks(arena, len);
    // SAFETY: the caller's contract, with blocks of `len` values.
    unsafe { point_regions(arena, field, len, blocks) };
    blocks
}

/// Lays out the table of a per-worker slice field at an address, whose
/// regions of `len` values are the given blocks.
///
/// # Safety
///
/// The address is a per-worker slice field in a block of the arena that
/// nothing references. Each block holds a region of `len` values.
unsafe fn point_regions(arena: &'static BlockArena, field: usize, len: usize, blocks: [usize; WORKERS]) {
    let table = arena.alloc(WORKERS * size_of::<isize>()).as_ptr().addr();
    // SAFETY: the table holds a word per worker, just allocated, and the
    // field its three words (caller contract).
    unsafe {
        for (worker, block) in blocks.iter().enumerate() {
            let entry = table + worker * size_of::<isize>();
            write(arena, entry, *block as isize - entry as isize);
        }
        write(
            arena,
            field,
            [table as isize - field as isize, WORKERS as isize, len as isize],
        );
    }
}

/// The values in each region of the blocks.
fn regions<M: Module>(ectx: &Ectx<M>, blocks: [usize; WORKERS], len: usize) -> [Vec<u64>; WORKERS] {
    blocks.map(|block| {
        let first = PerWorker::<[u64]>::first_element(block);
        (0..len)
            // SAFETY: each value lies in its region, aligned, and was zeroed
            // by the arena or written by a handler that has returned.
            .map(|idx| unsafe { ectx.arena.root().ptr::<u64>(first + idx * size_of::<u64>()).read() })
            .collect()
    })
}

/// Counts each packet of its worker in place, in the value of its worker's
/// region that the first byte selects modulo the number of values before the
/// last, and keeps in the last one more than the sum of those values it read
/// before the count, through the handle its prepare step made, and passes the
/// packets.
struct Spread;

impl Module for Spread {
    const NAME: &'static str = "spread";
    type Config = Regions;
    type Prepared<'p> = WorkerSlice<'p, u64>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, values, _) = cx.split();
        batch.dispatch(|packet| {
            let Some(last) = values.len().checked_sub(1) else {
                return Verdict::Pass;
            };
            if let Some(idx) = usize::from(packet.data()[0]).checked_rem(last) {
                let before: u64 = values[..last].iter().sum();
                values[idx] += 1;
                values[last] = before + 1;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().table.handle(cx))
    }
}

/// verifies that a handler changing its worker's opened region in place finds
/// what its earlier call left there, and that no other region changes.
#[test]
fn test_per_worker_slice_opened_region_changes_in_place_across_calls() {
    let mut blocks = [0; WORKERS];
    // SAFETY: the setup lays out the field the configuration starts with, a
    // region for every worker; the module counts no counter and redirects no
    // packet.
    let mut ectx =
        unsafe { Ectx::<Spread>::on_worker(1, &[], |arena, body, _| blocks = lay_out_regions(arena, body, LEN)) };

    ectx.run(&mut numbered(7));
    ectx.run(&mut numbered(3));

    // First bytes 0 to 6, then 0 to 2, modulo four: ten packets in all.
    assert_eq!(
        [vec![0; LEN], vec![3, 3, 3, 1, 10], vec![0; LEN]],
        regions(&ectx, blocks, LEN)
    );
}

/// verifies that a field of no values makes the handle of an empty region,
/// which the handler opens without touching memory.
#[test]
fn test_per_worker_slice_handle_of_no_values_opens_an_empty_region() {
    // SAFETY: the words are a field of no table, three workers and no values;
    // the module counts no counter and redirects no packet.
    let mut ectx = unsafe { Ectx::<Spread>::on_worker(2, &[0, WORKERS as u64, 0], |_, _, _| {}) };

    ectx.run(&mut numbered(3));

    assert_eq!(0, ectx.prepared().len());
}

/// An object with a region per worker, which prepares the handle of its
/// context's worker.
struct Flows;

impl Object for Flows {
    const TYPE: &'static str = "flows";
    type Config = Regions;
    type Prepared<'p> = WorkerSlice<'p, u64>;

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().table.handle(cx))
    }
}

/// Counts each packet of its worker in the first value of the region the
/// linked object prepared, opened through the module's handle on the object,
/// and passes them.
struct LinkedFlows;

impl Module for LinkedFlows {
    const NAME: &'static str = "linked_flows";
    type Config = ObjectLink<Flows>;
    type Prepared<'p> = ObjectRef<'p, Flows>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, values, _) = cx.split();
        batch.dispatch(|_| {
            values[0] += 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().handle(cx))
    }
}

/// verifies that an object's prepare step makes the handle of the region of
/// the worker its context records, and that a module linking the object
/// counts in that region through its handle on the object.
#[test]
fn test_per_worker_slice_handle_of_an_object_is_opened_through_a_link_handle() {
    let blocks = Cell::new([0; WORKERS]);
    // SAFETY: the configuration names link 0, which the setup lays out; the
    // module redirects no packet.
    let mut ectx = unsafe {
        Ectx::<LinkedFlows>::on_worker(1, &[0], |arena, _, context| {
            let root = arena.root();
            let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
            let (object, object_ectx, prepared, links) = (
                alloc(size_of::<ObjectConfig<Regions>>()),
                alloc(size_of::<bindings::object_ectx>()),
                alloc(size_of::<WorkerSlice<'static, u64>>()),
                alloc(size_of::<bindings::module_object_link_ectx>()),
            );
            blocks.set(lay_out_regions(
                arena,
                object + ObjectConfig::<Regions>::BODY_OFFSET,
                LEN,
            ));
            let object_context = bindings::object_ectx {
                abs_cp_object: root.ptr(object),
                abs_object_prepared: root.ptr(prepared),
                worker_idx: 1,
                ..Default::default()
            };
            let link = bindings::module_object_link_ectx {
                abs_object_ectx: root.ptr(object_ectx),
                ..Default::default()
            };
            write(arena, object_ectx, object_context);
            commit_object::<Flows>(arena, object_ectx, object);
            write(arena, links, link);
            context.object_link_count = 1;
            context.abs_object_links = root.ptr(links);
        })
    };

    ectx.run(&mut numbered(2));
    ectx.run(&mut numbered(1));

    let mut counted = vec![0; LEN];
    counted[0] = 3;
    assert_eq!([vec![0; LEN], counted, vec![0; LEN]], regions(&ectx, blocks.get(), LEN));
}

/// Configuration of a tracking module: a counter, a record of a slot and a
/// region per worker, and links to the object it counts in and to the one it
/// drains.
#[repr(C)]
struct Tracked {
    hits: Counter,
    own: PerWorker<OwnStorage<u64>>,
    active: ObjectLink<Budgets>,
    draining: ObjectLink<Budgets>,
}

// SAFETY: a counter id, a per-worker field of records and two link indices,
// words which accept every bit pattern, with no padding and no drop.
unsafe impl ShmLayout for Tracked {}

/// Generic worker state nested in a view, with opening bounds inferred by the
/// derive.
#[derive(Storage)]
struct Own<'cx, T> {
    seen: &'cx mut T,
    values: &'cx mut [T],
}

/// Lays out a record of a zeroed slot and a region of [`LEN`] values per
/// worker for the per-worker field at an address, and returns the slot
/// block, whose worker slots hold the records, and the region blocks.
///
/// # Safety
///
/// The address is a per-worker field of records in a block of the arena that
/// nothing references.
unsafe fn lay_out_own(arena: &'static BlockArena, field: usize) -> (usize, [usize; WORKERS]) {
    type Own = PerWorker<OwnStorage<u64>>;
    let slots = arena
        .alloc(Own::block_size(WORKERS).expect("block size"))
        .as_ptr()
        .addr();
    let regions = region_blocks(arena, LEN);
    // SAFETY: the field holds its two words, and each record lies in the slot
    // block just allocated (caller contract).
    unsafe {
        write(arena, field, [slots as isize - field as isize, WORKERS as isize]);
        for (worker, region) in regions.iter().enumerate() {
            let values = Own::first_slot(slots) + worker * Own::STRIDE + offset_of!(OwnStorage<u64>, values);
            write(arena, values, [*region as isize - values as isize, LEN as isize]);
        }
    }
    (slots, regions)
}

/// The value of each worker's slot of a block of records of the tracking
/// module.
fn own_seen<M>(ectx: &Ectx<M>, block: usize) -> [u64; WORKERS]
where
    M: Module,
{
    type Own = PerWorker<OwnStorage<u64>>;
    // SAFETY: each slot lies in its record, aligned, and was zeroed by the
    // arena or written by a handler that has returned.
    core::array::from_fn(|worker| unsafe {
        ectx.arena
            .root()
            .ptr::<u64>(Own::first_slot(block) + worker * Own::STRIDE + offset_of!(OwnStorage<u64>, seen))
            .read()
    })
}

/// The view of the tracking module: a copied step, its counter, its own
/// state, and the slot of each object it links, the drained one only when
/// its link names another object.
#[derive(Open)]
struct Tracking<'cx> {
    step: u64,
    hits: BoundCounter<'cx>,
    own: Own<'cx, u64>,
    #[object(Budgets)]
    active: &'cx mut u64,
    #[object(Budgets)]
    draining: Option<&'cx mut u64>,
}

/// Per packet, counts in its counter, adds the step to its slot and one to
/// the first value of its region, one to the active object's slot and ten to
/// the drained one's, and passes it.
struct Tracker;

impl Module for Tracker {
    const NAME: &'static str = "tracker";
    type Config = Tracked;
    type Prepared<'p> = TrackingPrepared<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, mut view, _) = cx.split();
        batch.dispatch(|_| {
            view.hits.add(1);
            *view.own.seen += view.step;
            view.own.values[0] += 1;
            *view.active += 1;
            if let Some(draining) = view.draining.as_deref_mut() {
                *draining += 10;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<TrackingPrepared<'p>, Refusal> {
        let config = cx.config();
        let distinct = config.draining.index() != config.active.index();
        Ok(TrackingPrepared {
            step: 2,
            hits: config.hits.resolve(cx),
            own: config.own.handle(cx),
            active: config.active.handle(cx),
            draining: distinct.then(|| config.draining.handle(cx)),
        })
    }
}

/// The blocks a tracking module counts in: its counter's value, its record
/// block and region blocks, and the slot block of each object it links.
#[derive(Clone, Copy, Default)]
struct TrackedBlocks {
    hits: usize,
    seen: usize,
    table: [usize; WORKERS],
    objects: [usize; 2],
}

/// Lays out counter slot 0 of a module context, its value a zeroed word, and
/// returns the word.
///
/// # Safety
///
/// Nothing references the arena's blocks the layout allocates.
unsafe fn lay_out_counter(arena: &'static BlockArena, context: &mut bindings::module_ectx) -> usize {
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let (storage, table, word) = (
        alloc(size_of::<bindings::counter_storage>()),
        alloc(size_of::<RelPtr<u64>>()),
        alloc(size_of::<u64>()),
    );
    let handles = storage + offset_of!(bindings::counter_storage, counter_value_handles);
    // SAFETY: every write lands in a block just allocated for its offset.
    unsafe {
        write(arena, table, word as isize - table as isize);
        write(arena, handles, table as isize - handles as isize);
    }
    context.abs_counter_storage = arena.root().ptr(storage);
    word
}

/// Lays out a module context over a tracking configuration whose two links
/// name one object or two, for worker 1, through `commit`, which commits the
/// context, and returns what it returns and the context's blocks.
fn lay_out_tracked<R>(
    shared: bool,
    commit: impl FnOnce(&[u64], &dyn Fn(&'static BlockArena, usize, &mut bindings::module_ectx)) -> R,
) -> (R, TrackedBlocks) {
    let blocks = Cell::new(TrackedBlocks::default());
    let config: &[u64] = &[0, 0, WORKERS as u64, 0, if shared { 0 } else { 1 }];
    let committed = commit(config, &|arena, body, context| {
        // SAFETY: the setup writes the fields of the body it is given and
        // lays out blocks just allocated; each object is committed and linked
        // at the index the configuration names.
        unsafe {
            let (seen, table) = lay_out_own(arena, body + offset_of!(Tracked, own));
            let hits = lay_out_counter(arena, context);
            let (active, active_slots) = budgets::<Budgets>(arena, 1);
            let objects = if shared {
                link_to(arena, context, &[active]);
                [active_slots, active_slots]
            } else {
                let (draining, draining_slots) = budgets::<Budgets>(arena, 1);
                link_to(arena, context, &[active, draining]);
                [active_slots, draining_slots]
            };
            blocks.set(TrackedBlocks { hits, seen, table, objects });
        }
    });
    (committed, blocks.get())
}

/// The committed context of a tracking module whose two links name one
/// object or two, and its blocks.
fn tracked(shared: bool) -> (Ectx<Tracker>, TrackedBlocks) {
    lay_out_tracked(shared, |config, setup| {
        // SAFETY: the words are the counter id 0 and the links the setup lays
        // out, and the setup points the per-worker field at records of every
        // worker; the module redirects no packet.
        unsafe { Ectx::<Tracker>::on_worker(1, config, setup) }
    })
}

/// verifies that a handler opens the derived view of its prepared value to
/// its counter, its nested view's slot and region and each linked object's
/// slot, counting in its worker's of each.
#[test]
fn test_derived_view_opens_its_counter_slot_region_and_linked_objects() {
    let (mut ectx, blocks) = tracked(false);

    ectx.run(&mut numbered(3));

    // SAFETY: the counter's value lies in its block, written by a handler
    // that has returned.
    let hits = unsafe { ectx.arena.root().ptr::<u64>(blocks.hits).read() };
    assert_eq!(3, hits);
    assert_eq!([0, 6, 0], own_seen(&ectx, blocks.seen));
    assert_eq!(
        [vec![0; LEN], vec![3, 0, 0, 0, 0], vec![0; LEN]],
        regions(&ectx, blocks.table, LEN)
    );
    assert_eq!([0, 3, 0], slots::<u64, _>(&ectx, blocks.objects[0]));
    assert_eq!([0, 30, 0], slots::<u64, _>(&ectx, blocks.objects[1]));
}

/// verifies that a module whose two links name one object, keeping the
/// second handle only for a link of its own, commits and counts in the
/// object once per packet.
#[test]
fn test_derived_view_of_two_links_naming_one_object_keeps_one_handle() {
    let (mut ectx, blocks) = tracked(true);

    ectx.run(&mut numbered(2));

    assert_eq!([0, 2, 0], slots::<u64, _>(&ectx, blocks.objects[0]));
}

/// Configuration of a module whose worker records' regions a per-worker slice
/// field lends too, as a faulty control plane could lay them out.
#[repr(C)]
struct Shadowed {
    own: PerWorker<OwnStorage<u64>>,
    values: PerWorker<[u64]>,
}

// SAFETY: a per-worker field of records and a per-worker slice field, words
// which accept every bit pattern, with no padding and no drop.
unsafe impl ShmLayout for Shadowed {}

/// Claims the whole worker component and, through the slice field, its
/// region a second time.
struct RepeatedRegion;

impl Module for RepeatedRegion {
    const NAME: &'static str = "repeated_region";
    type Config = Shadowed;
    type Prepared<'p> = (OwnPrepared<'p, u64>, WorkerSlice<'p, u64>);

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        let config = cx.config();
        Ok((config.own.handle(cx), config.values.handle(cx)))
    }
}

#[test]
fn test_derived_storage_rejects_overlap_of_only_the_region() {
    // SAFETY: the setup lays out both fields, a record and a region for
    // every worker. The module opens no handle and redirects no packet.
    let committed = unsafe {
        Ectx::<RepeatedRegion>::try_on_worker(1, &[], |arena, body, _| {
            let (.., regions) = lay_out_own(arena, body + offset_of!(Shadowed, own));
            point_regions(arena, body + offset_of!(Shadowed, values), LEN, regions);
        })
    };

    assert_matches!(committed.map(drop), Err(CommitRefusal::Overlap(..)));
}

/// The view of a module keeping a handle on each object its two links name.
#[derive(Open)]
struct Both<'cx> {
    #[object(Budgets)]
    active: &'cx mut u64,
    #[object(Budgets)]
    draining: &'cx mut u64,
}

/// Keeps a handle on each object it links, whichever they are, counts each
/// packet in both objects' slots, and passes it.
struct BothKept;

impl Module for BothKept {
    const NAME: &'static str = "both_kept";
    type Config = Tracked;
    type Prepared<'p> = BothPrepared<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, view, _) = cx.split();
        batch.dispatch(|_| {
            *view.active += 1;
            *view.draining += 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<BothPrepared<'p>, Refusal> {
        let config = cx.config();
        Ok(BothPrepared {
            active: config.active.handle(cx),
            draining: config.draining.handle(cx),
        })
    }
}

/// verifies that a commit refuses a derived view's two handles on one object,
/// through two links naming it.
#[test]
fn test_derived_view_of_two_handles_on_one_object_is_refused() {
    let (committed, _) = lay_out_tracked(true, |config, setup| {
        // SAFETY: as for the tracking module.
        unsafe { Ectx::<BothKept>::try_on_worker(1, config, setup) }.map(drop)
    });

    assert_matches!(committed, Err(CommitRefusal::Overlap(..)));
}

/// verifies that a commit accepts a derived view's handles on two objects of
/// one type, one through each link.
#[test]
fn test_derived_view_of_handles_on_two_objects_of_one_type_is_accepted() {
    let (committed, _) = lay_out_tracked(false, |config, setup| {
        // SAFETY: as for the tracking module.
        unsafe { Ectx::<BothKept>::try_on_worker(1, config, setup) }.map(drop)
    });

    assert_matches!(committed, Ok(()));
}

/// Configuration of a module linking a slice of objects of per-worker
/// budgets, by entries of type `E`.
#[repr(C)]
struct Fleet<E = ObjectLink<Budgets>> {
    budgets: ShmBox<[E]>,
}

// SAFETY: a slice field, an offset and a count, which accept every bit
// pattern, with no padding and no drop.
unsafe impl<E: ShmLayout> ShmLayout for Fleet<E> {}

/// An entry of a slice that names its link after a weight of its own.
#[repr(C)]
struct Weighted {
    weight: u64,
    budget: ObjectLink<Budgets>,
}

// SAFETY: a word and a link index, which accept every bit pattern, with no
// padding and no drop.
unsafe impl ShmLayout for Weighted {}

impl AsObjectLink<Budgets> for Weighted {
    fn object_link(&self) -> &ObjectLink<Budgets> {
        &self.budget
    }
}

/// Lays out `count` objects of per-worker budgets, committed for worker 1, as
/// the module context's links in order, and returns their slot blocks.
///
/// # Safety
///
/// Nothing references the arena's blocks the layout allocates.
unsafe fn link_fleet(arena: &'static BlockArena, context: &mut bindings::module_ectx, count: usize) -> Vec<usize> {
    // SAFETY: each object is laid out in blocks just allocated and linked
    // at its index (caller contract).
    unsafe {
        let objects: Vec<(usize, usize)> = (0..count).map(|_| budgets::<Budgets>(arena, 1)).collect();
        let contexts: Vec<usize> = objects.iter().map(|&(object_ectx, _)| object_ectx).collect();
        link_to(arena, context, &contexts);
        objects.into_iter().map(|(_, slots)| slots).collect()
    }
}

/// Lays out the words of `len` entries in a block of their own and points the
/// slice field at the address to them; no words leave the field empty.
///
/// # Safety
///
/// The address is a slice field in a block of the arena that nothing
/// references.
unsafe fn lay_out_entries(arena: &'static BlockArena, field: usize, words: &[u64], len: usize) {
    if words.is_empty() {
        return;
    }
    let entries = arena.alloc(size_of_val(words)).as_ptr().addr();
    // SAFETY: the entries' block was just allocated for the words, and the
    // field lies in the caller's block. A self-relative slot stores the
    // offset to its target.
    unsafe {
        for (idx, word) in words.iter().enumerate() {
            write(arena, entries + idx * size_of::<u64>(), *word);
        }
        write(arena, field, [entries as isize - field as isize, len as isize]);
    }
}

/// The commit, for worker 1, of a module of type `M` whose configuration
/// holds the words and starts with a slice field, which the setup points at
/// the entries' words, of `len` entries, over objects of per-worker budgets,
/// as many as `objects`, and their slot blocks.
fn commit_fleet<M: Module>(
    config: &[u64],
    words: &[u64],
    len: usize,
    objects: usize,
) -> Result<(Ectx<M>, Vec<usize>), CommitRefusal> {
    let blocks = Cell::new(Vec::new());
    // SAFETY: the setup points the slice at the entries, each of which names
    // a committed object it lays out, as any other link of the words does;
    // the module redirects no packet.
    let committed = unsafe {
        Ectx::<M>::try_on_worker(1, config, |arena, body, context| {
            lay_out_entries(arena, body, words, len);
            blocks.set(link_fleet(arena, context, objects));
        })
    };
    committed.map(|ectx| (ectx, blocks.take()))
}

/// The commit of a module of type `M` over a slice of the links, of as many
/// objects as the highest link names.
fn commit_links<M: Module>(links: &[u64]) -> Result<(Ectx<M>, Vec<usize>), CommitRefusal> {
    let objects = links.iter().max().map_or(0, |&max| max as usize + 1);
    commit_fleet::<M>(&[0, 0], links, links.len(), objects)
}

/// The values of each object's slot block, worker by worker.
fn fleet_slots<M: Module>(ectx: &Ectx<M>, blocks: &[usize]) -> Vec<[u64; WORKERS]> {
    blocks.iter().map(|&block| slots::<u64, _>(ectx, block)).collect()
}

/// The view of a module over a slice of linked budgets.
#[derive(Open)]
struct Picked<'cx> {
    budgets: ObjectsMut<'cx, Budgets>,
}

/// Counts each packet in the slot of the object the first byte selects,
/// modulo the objects, and passes it; a slice of no objects counts nothing.
struct Picker;

impl Module for Picker {
    const NAME: &'static str = "picker";
    type Config = Fleet;
    type Prepared<'p> = PickedPrepared<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, Picked { mut budgets }, _) = cx.split();
        batch.dispatch(|packet| {
            let picked = usize::from(packet.data()[0]).checked_rem(budgets.len());
            if let Some((_, seen)) = picked.and_then(|idx| budgets.get_mut(idx)) {
                *seen += 1;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<PickedPrepared<'p>, Refusal> {
        Ok(PickedPrepared {
            budgets: ObjectSlice::new(&cx.config().budgets, cx),
        })
    }
}

/// verifies that a handler opens, by index, the slot of the object each entry
/// of the slice links, counting in its worker's slot of each.
#[test]
fn test_object_slice_opens_the_object_of_each_entry_by_index() {
    let (mut ectx, blocks) = commit_links::<Picker>(&[2, 0, 1]).expect("distinct objects");

    // First bytes 0 to 4 pick entries 0, 1, 2, 0 and 1.
    ectx.run(&mut numbered(5));

    assert_eq!(vec![[0, 2, 0], [0, 1, 0], [0, 2, 0]], fleet_slots(&ectx, &blocks));
}

/// verifies that a commit refuses a slice whose entries link one object
/// twice.
#[test]
fn test_object_slice_of_one_object_linked_twice_is_refused() {
    assert_matches!(
        commit_links::<Picker>(&[0, 1, 0]).map(drop),
        Err(CommitRefusal::Overlap(..))
    );
}

/// verifies that a slice of no entries commits, claims nothing and opens to
/// no object.
#[test]
fn test_object_slice_of_no_entries_opens_no_object() {
    let (mut ectx, _) = commit_links::<Picker>(&[]).expect("no objects");

    ectx.run(&mut numbered(2));

    let mut claims = 0;
    ectx.prepared().budgets.claims(&mut |_, _| claims += 1);
    assert_eq!(0, claims);
}

/// Per call, adds to each object's slot the workers its configuration names
/// plus its position, holding every opened slot at once, then 100 to the
/// first object's and 1000 to the last's through the two parts of a split,
/// both held at once, and passes every packet.
struct Sweeper;

impl Module for Sweeper {
    const NAME: &'static str = "sweeper";
    type Config = Fleet;
    type Prepared<'p> = PickedPrepared<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, Picked { mut budgets }, _) = cx.split();
        let opened: Vec<_> = budgets.iter_mut().collect();
        for (idx, (config, seen)) in opened.into_iter().enumerate() {
            *seen += config.worker_count() + idx as u64;
        }
        let (mut first, mut rest) = budgets.split_at_mut(1);
        let last = rest.len().checked_sub(1);
        if let (Some((_, first)), Some((_, last))) = (first.get_mut(0), last.and_then(|idx| rest.get_mut(idx))) {
            *first += 100;
            *last += 1000;
        }
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<PickedPrepared<'p>, Refusal> {
        Ok(PickedPrepared {
            budgets: ObjectSlice::new(&cx.config().budgets, cx),
        })
    }
}

/// verifies that a handler holds the opened slots of every object of a slice
/// at once, and those of the two parts of its split.
#[test]
fn test_object_slice_opens_every_object_at_once_and_in_two_parts() {
    let (mut ectx, blocks) = commit_links::<Sweeper>(&[0, 1, 2]).expect("distinct objects");

    ectx.run(&mut numbered(1));
    ectx.run(&mut numbered(1));

    let counted = [2 * (3 + 100), 2 * 4, 2 * (5 + 1000)];
    let want: Vec<_> = counted.iter().map(|&seen| [0, seen, 0]).collect();
    assert_eq!(want, fleet_slots(&ectx, &blocks));
}

/// Configuration of a module linking a slice of objects of per-worker
/// budgets and one more such object.
#[repr(C)]
struct Mix {
    budgets: ShmBox<[ObjectLink<Budgets>]>,
    extra: ObjectLink<Budgets>,
}

// SAFETY: a slice field and a link index, words which accept every bit
// pattern, with no padding and no drop.
unsafe impl ShmLayout for Mix {}

/// Per packet, counts one in the slot of each object of the slice and ten
/// per object of the slice in the slot of the extra object, holding the
/// slice's and the extra one's at once, and passes it.
struct Mixer;

impl Module for Mixer {
    const NAME: &'static str = "mixer";
    type Config = Mix;
    type Prepared<'p> = (ObjectSlice<'p, Budgets>, ObjectRef<'p, Budgets>);

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, (mut budgets, extra), _) = cx.split();
        batch.dispatch(|_| {
            for (_, seen) in budgets.iter_mut() {
                *seen += 1;
                *extra += 10;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        let config = cx.config();
        Ok((ObjectSlice::new(&config.budgets, cx), config.extra.handle(cx)))
    }
}

/// The commit of a mixing module over a slice of links 0 and 1 and an extra
/// link, over objects 0 to 2, and their slot blocks.
fn commit_mixer(extra: u64) -> Result<(Ectx<Mixer>, Vec<usize>), CommitRefusal> {
    commit_fleet::<Mixer>(&[0, 0, extra], &[0, 1], 2, 3)
}

/// verifies that a handler holds the opened slot of each object of a slice
/// next to its handle on another object.
#[test]
fn test_object_slice_next_to_a_handle_on_another_object_is_accepted() {
    let (mut ectx, blocks) = commit_mixer(2).expect("distinct objects");

    ectx.run(&mut numbered(2));

    assert_eq!(vec![[0, 2, 0], [0, 2, 0], [0, 40, 0]], fleet_slots(&ectx, &blocks));
}

/// verifies that a commit refuses a slice next to a handle on one of its
/// objects.
#[test]
fn test_object_slice_sharing_an_object_with_another_handle_is_refused() {
    assert_matches!(commit_mixer(1).map(drop), Err(CommitRefusal::Overlap(..)));
}

/// Keeps a slice of objects and a handle of its own on the extra object's
/// slot, and passes every packet.
struct SlotMixer;

impl Module for SlotMixer {
    const NAME: &'static str = "slot_mixer";
    type Config = Mix;
    type Prepared<'p> = (ObjectSlice<'p, Budgets>, WorkerSlot<'p, u64>);

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        let config = cx.config();
        Ok((
            ObjectSlice::new(&config.budgets, cx),
            config.extra.resolve(cx).handle(cx),
        ))
    }
}

/// The commit of a module keeping a slice of links 0 and 1 and a slot handle
/// of the object of the extra link, over objects 0 to 2.
fn commit_slot_mixer(extra: u64) -> Result<(), CommitRefusal> {
    commit_fleet::<SlotMixer>(&[0, 0, extra], &[0, 1], 2, 3).map(drop)
}

/// verifies that a commit refuses a module's handle on the slot of an object
/// of its slice, which that object's prepared value lends.
#[test]
fn test_object_slice_next_to_a_handle_on_a_sliced_objects_slot_is_refused() {
    assert_matches!(commit_slot_mixer(1), Err(CommitRefusal::Overlap(..)));
}

/// verifies that a commit accepts a module's handle on the slot of an object
/// outside its slice.
#[test]
fn test_object_slice_next_to_a_handle_on_another_objects_slot_is_accepted() {
    assert_matches!(commit_slot_mixer(2), Ok(()));
}

/// Configuration of a module linking two slices of objects of per-worker
/// budgets, the second by weighted entries.
#[repr(C)]
struct Parted {
    all: ShmBox<[ObjectLink<Budgets>]>,
    weighted: ShmBox<[Weighted]>,
}

// SAFETY: two slice fields, offsets and counts, which accept every bit
// pattern, with no padding and no drop.
unsafe impl ShmLayout for Parted {}

/// The view of a module over two slices: the first kept only when it links
/// any object, the second in an array.
#[derive(Open)]
struct Parts<'cx> {
    all: Option<ObjectsMut<'cx, Budgets>>,
    weighted: [ObjectsMut<'cx, Budgets, Weighted>; 1],
}

/// Per packet, counts one in the slot of each object of the first slice and
/// each entry's weight in that of the object it links, and passes it.
struct Parting;

impl Module for Parting {
    const NAME: &'static str = "parting";
    type Config = Parted;
    type Prepared<'p> = PartsPrepared<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (config, Parts { mut all, weighted: [mut weighted] }, cx) = cx.split();
        let entries = config.weighted.resolve(cx);
        batch.dispatch(|_| {
            for (_, seen) in all.iter_mut().flat_map(ObjectsMut::iter_mut) {
                *seen += 1;
            }
            for (idx, entry) in entries.iter().enumerate() {
                if let Some((_, seen)) = weighted.get_mut(idx) {
                    *seen += entry.weight;
                }
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<PartsPrepared<'p>, Refusal> {
        let config = cx.config();
        Ok(PartsPrepared {
            all: (!config.all.is_empty()).then(|| ObjectSlice::new(&config.all, cx)),
            weighted: [ObjectSlice::new(&config.weighted, cx)],
        })
    }
}

/// The commit of a parting module whose first slice links objects 0 and 1
/// and whose second links, weighed 5 and 7, objects 2 and the given one, and
/// the slot blocks of objects 0 to 3.
fn commit_parting(last: u64) -> Result<(Ectx<Parting>, Vec<usize>), CommitRefusal> {
    let blocks = Cell::new(Vec::new());
    // SAFETY: the setup points both slices at entries naming the committed
    // objects it lays out; the module redirects no packet.
    let committed = unsafe {
        Ectx::<Parting>::try_on_worker(1, &[0; 4], |arena, body, context| {
            lay_out_entries(arena, body, &[0, 1], 2);
            lay_out_entries(arena, body + offset_of!(Parted, weighted), &[5, 2, 7, last], 2);
            blocks.set(link_fleet(arena, context, 4));
        })
    };
    committed.map(|ectx| (ectx, blocks.take()))
}

/// verifies that a derived view opens an optional slice and one in an array,
/// whose entries name their links after a weight, in one call.
#[test]
fn test_object_slice_in_an_option_and_an_array_of_a_derived_view() {
    let (mut ectx, blocks) = commit_parting(3).expect("distinct objects");

    ectx.run(&mut numbered(2));

    assert_eq!(
        vec![[0, 2, 0], [0, 2, 0], [0, 10, 0], [0, 14, 0]],
        fleet_slots(&ectx, &blocks)
    );
}

/// verifies that a commit refuses two slices of a derived view that link one
/// object.
#[test]
fn test_object_slices_sharing_an_object_are_refused() {
    assert_matches!(commit_parting(1).map(drop), Err(CommitRefusal::Overlap(..)));
}

/// An object of a seed, without a prepared value.
struct Seedless;

impl Object for Seedless {
    const TYPE: &'static str = "seedless";
    type Config = u64;
    type Prepared<'p> = ();

    fn prepare(_: &ObjectCommitCx<'_, Self>) -> Result<(), Refusal> {
        Ok(())
    }
}

/// Configuration of a module linking a slice of objects without a prepared
/// value, and a slot per worker.
#[repr(C)]
struct Seeded {
    seeds: ShmBox<[ObjectLink<Seedless>]>,
    total: PerWorker<u64>,
}

// SAFETY: a slice field and a per-worker field, offsets and counts, which
// accept every bit pattern, with no padding and no drop.
unsafe impl ShmLayout for Seeded {}

/// The view of a module over objects without a prepared value.
#[derive(Open)]
struct Seeds<'cx> {
    seeds: ObjectsMut<'cx, Seedless>,
    total: &'cx mut u64,
}

/// Per call, adds the seed of each object of the slice, and a hundred times
/// the first one's, to its slot, and passes every packet.
struct Seeding;

impl Module for Seeding {
    const NAME: &'static str = "seeding";
    type Config = Seeded;
    type Prepared<'p> = SeedsPrepared<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, Seeds { mut seeds, total }, _) = cx.split();
        for (seed, ()) in seeds.iter_mut() {
            *total += *seed;
        }
        if let Some((seed, ())) = seeds.get_mut(0) {
            *total += 100 * *seed;
        }
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<SeedsPrepared<'p>, Refusal> {
        let config = cx.config();
        Ok(SeedsPrepared {
            seeds: ObjectSlice::new(&config.seeds, cx),
            total: config.total.handle(cx),
        })
    }
}

/// Lays out an object without a prepared value of the seed, for worker 1,
/// with no buffer and no commit, as C does; returns its context.
///
/// # Safety
///
/// Nothing references the arena's blocks the layout allocates.
unsafe fn seedless(arena: &'static BlockArena, seed: u64) -> usize {
    let root = arena.root();
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let (object, object_ectx) = (
        alloc(size_of::<ObjectConfig<u64>>()),
        alloc(size_of::<bindings::object_ectx>()),
    );
    let object_context = bindings::object_ectx {
        abs_cp_object: root.ptr(object),
        worker_idx: 1,
        ..Default::default()
    };
    // SAFETY: every write lands in a block just allocated for its value.
    unsafe {
        write(arena, object + ObjectConfig::<u64>::BODY_OFFSET, seed);
        write(arena, object_ectx, object_context);
    }
    object_ectx
}

/// verifies that a slice over objects without a prepared value accepts one
/// object linked twice and gives each entry's object configuration.
#[test]
fn test_object_slice_of_objects_without_a_prepared_value_links_one_twice() {
    let block = Cell::new(0);
    // SAFETY: the setup points the slice at links 0, 1 and 0 of the objects
    // it lays out, and the slot field at a block of every worker; the module
    // redirects no packet.
    let mut ectx = unsafe {
        Ectx::<Seeding>::on_worker(1, &[0, 0, 0, WORKERS as u64], |arena, body, context| {
            lay_out_entries(arena, body, &[0, 1, 0], 3);
            let total = arena
                .alloc(PerWorker::<u64>::block_size(WORKERS).expect("block size"))
                .as_ptr()
                .addr();
            let field = body + offset_of!(Seeded, total);
            write(arena, field, total as isize - field as isize);
            let objects = [seedless(arena, 7), seedless(arena, 11)];
            link_to(arena, context, &objects);
            block.set(total);
        })
    };

    ectx.run(&mut numbered(1));

    assert_eq!([0, 7 + 11 + 7 + 700, 0], slots::<u64, _>(&ectx, block.get()));
}

/// An entry whose link is the first of its two when that names link 0, and
/// the second otherwise.
#[repr(C)]
struct Flipped {
    first: ObjectLink<Budgets>,
    second: ObjectLink<Budgets>,
}

// SAFETY: two link indices, which accept every bit pattern, with no padding
// and no drop.
unsafe impl ShmLayout for Flipped {}

impl AsObjectLink<Budgets> for Flipped {
    fn object_link(&self) -> &ObjectLink<Budgets> {
        if self.first.index() == 0 {
            &self.first
        } else {
            &self.second
        }
    }
}

/// A link index outside every entry.
static STRAY: u64 = 0;

/// An entry whose link is not its own.
#[repr(C)]
struct Stray {
    budget: ObjectLink<Budgets>,
}

// SAFETY: a link index, which accepts every bit pattern, with no padding and
// no drop.
unsafe impl ShmLayout for Stray {}

impl AsObjectLink<Budgets> for Stray {
    fn object_link(&self) -> &ObjectLink<Budgets> {
        // SAFETY: a link is its index and a type marker, which the static
        // word holds.
        unsafe { &*(&raw const STRAY).cast() }
    }
}

/// Keeps a slice of entries of type `E` and passes every packet.
struct Entries<E>(PhantomData<fn() -> E>);

impl<E: AsObjectLink<Budgets> + ShmLayout + Sync + 'static> Module for Entries<E> {
    const NAME: &'static str = "entries";
    type Config = Fleet<E>;
    type Prepared<'p> = ObjectSlice<'p, Budgets, E>;

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(ObjectSlice::new(&cx.config().budgets, cx))
    }
}

/// verifies that the prepare step of a slice panics when its entries hold
/// their links at different places.
#[test]
#[should_panic(expected = "entries hold their object links at different places")]
fn test_object_slice_of_entries_linking_at_different_places_panics() {
    drop(commit_fleet::<Entries<Flipped>>(&[0, 0], &[0, 1, 2, 1], 2, 3));
}

/// verifies that the prepare step of a slice panics when an entry's link
/// lies outside the entry.
#[test]
#[should_panic(expected = "an entry's object link outside the entry")]
fn test_object_slice_of_an_entry_linking_outside_itself_panics() {
    drop(commit_fleet::<Entries<Stray>>(&[0, 0], &[0], 1, 1));
}
