//! Miri reach of per-worker state: a handler reads and writes its worker's
//! slot or region, borrowed shared or exclusive, through the handle a
//! module's or an object's prepare step made, across calls and next to other
//! workers' slots and regions.

use core::cell::Cell;

use yanet_sdk_testing::BlockArena;
use yanet_shm::shm::ShmLayout;
use yanet_sys::{
    bindings,
    dp::{
        Batch, CommitCx, Cx, Module, Object, ObjectCommitCx, ObjectConfig, ObjectLink, PerWorker, PerWorkerSlice,
        Verdict, WorkerSlice, WorkerSlot,
    },
};

use crate::common::{Ectx, commit_object, numbered, write};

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
        let seen = *cx.prepared();
        batch.dispatch(|packet| {
            if packet.data()[0] % 2 == 0 {
                *seen.get_mut(cx) += 1;
            } else {
                let count = *seen.get(cx);
                *seen.get_mut(cx) = count + ODD;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
        cx.config().seen.handle(cx)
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
        let seen = *cx.prepared();
        batch.dispatch(|packet| {
            let byte = usize::from(packet.data()[0]);
            seen.get_mut(cx)[byte] += 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
        cx.config().seen.handle(cx)
    }
}

/// verifies that a handler changing its worker's array slot in place finds
/// what its earlier call left there, and that no other slot changes.
#[cfg(miri)]
#[test]
fn test_per_worker_get_mut_changes_a_slot_in_place_across_calls() {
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

/// Per packet, counts in the first value of its worker's array slot through an
/// exclusive borrow, sets the second to ten times the first as a shared borrow
/// reads it, and the third to one more than the second, then passes it.
#[cfg(miri)]
struct Mixed;

#[cfg(miri)]
impl Module for Mixed {
    const NAME: &'static str = "mixed";
    type Config = Config<[u64; VALUES]>;
    type Prepared<'p> = WorkerSlot<'p, [u64; VALUES]>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let seen = *cx.prepared();
        batch.dispatch(|_| {
            seen.get_mut(cx)[0] += 1;
            let first = seen.get(cx)[0];
            seen.get_mut(cx)[1] = first * 10;
            let second = seen.get(cx)[1];
            seen.get_mut(cx)[2] = second + 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
        cx.config().seen.handle(cx)
    }
}

#[cfg(miri)]
#[test]
fn test_per_worker_get_mut_and_get_see_the_same_value() {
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

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Self::Prepared<'p> {
        cx.config().handle(cx)
    }
}

/// Counts the packets of its worker through the handle the linked object
/// prepared, and passes them.
struct Linked;

impl Module for Linked {
    const NAME: &'static str = "linked";
    type Config = ObjectLink<Budgets>;
    type Prepared<'p> = ();

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let seen = *cx.config().prepared(cx);
        batch.dispatch(|_| {
            *seen.get_mut(cx) += 1;
            Verdict::Pass
        });
    }

    fn prepare(_: &CommitCx<'_, Self>) {}
}

/// Lays out an object of per-worker budgets, committed for the given worker,
/// as the one link of the module context, and returns its slot block.
///
/// # Safety
///
/// The context is the one of a module whose configuration names link 0 of
/// the budgets type.
unsafe fn link_budgets(arena: &'static BlockArena, context: &mut bindings::module_ectx, worker: u64) -> usize {
    let root = arena.root();
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let (slots, object, object_ectx, prepared, links) = (
        alloc(PerWorker::<u64>::block_size(WORKERS).expect("block size")),
        alloc(size_of::<ObjectConfig<PerWorker<u64>>>()),
        alloc(size_of::<bindings::object_ectx>()),
        alloc(size_of::<WorkerSlot<'static, u64>>()),
        alloc(size_of::<bindings::module_object_link_ectx>()),
    );
    let body = object + ObjectConfig::<PerWorker<u64>>::BODY_OFFSET;
    let object_context = bindings::object_ectx {
        abs_cp_object: root.ptr(object),
        abs_object_prepared: root.ptr(prepared),
        worker_idx: worker,
        ..Default::default()
    };
    let link = bindings::module_object_link_ectx {
        abs_object_ectx: root.ptr(object_ectx),
        ..Default::default()
    };
    // SAFETY: every write lands in a block just allocated for its value, and
    // the object's commit entry runs over the context laid out for it.
    unsafe {
        write(arena, body, [slots as isize - body as isize, WORKERS as isize]);
        write(arena, object_ectx, object_context);
        commit_object::<Budgets>(arena, object_ectx, object);
        write(arena, links, link);
    }
    context.object_link_count = 1;
    context.abs_object_links = root.ptr(links);
    slots
}

/// verifies that an object's prepare step makes the handle of the worker its
/// context records, and that a module linking the object counts in that slot
/// through the object's prepared value.
#[test]
fn test_per_worker_handle_of_an_object_is_read_through_a_link() {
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
        let seen = *cx.prepared();
        batch.dispatch(|_| {
            *seen.get_mut(cx) += 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
        cx.config().get(cx).handle(cx)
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

/// Values in a worker's region.
const LEN: usize = 5;

/// Configuration of a region-counting module: a region of `u64`s per worker.
#[repr(C)]
struct Regions {
    table: PerWorkerSlice<u64>,
}

// SAFETY: a per-worker slice field, an offset and two counts, which accept
// every bit pattern, with no padding and no drop.
unsafe impl ShmLayout for Regions {}

/// Lays out the table and the [`WORKERS`] zeroed regions of `len` values of a
/// per-worker slice field at an address, and returns the region blocks.
///
/// # Safety
///
/// The address is a per-worker slice field in a block of the arena that
/// nothing references.
unsafe fn lay_out_regions(arena: &'static BlockArena, field: usize, len: usize) -> [usize; WORKERS] {
    let table = arena.alloc(WORKERS * size_of::<isize>()).as_ptr().addr();
    let size = PerWorkerSlice::<u64>::region_block(len).expect("region size");
    let blocks = core::array::from_fn(|_| arena.alloc(size).as_ptr().addr());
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
    blocks
}

/// The values in each region of the blocks.
fn regions<M: Module>(ectx: &Ectx<M>, blocks: [usize; WORKERS], len: usize) -> [Vec<u64>; WORKERS] {
    blocks.map(|block| {
        let first = PerWorkerSlice::<u64>::first_element(block);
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
        let table = *cx.prepared();
        batch.dispatch(|packet| {
            let Some(last) = table.len().checked_sub(1) else {
                return Verdict::Pass;
            };
            if let Some(idx) = usize::from(packet.data()[0]).checked_rem(last) {
                let before: u64 = table.get(cx)[..last].iter().sum();
                let values = table.get_mut(cx);
                values[idx] += 1;
                values[last] = before + 1;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
        cx.config().table.handle(cx)
    }
}

/// verifies that a handler changing its worker's region in place finds what
/// its earlier call left there, shared and mutably, and that no other region
/// changes.
#[test]
fn test_per_worker_slice_get_mut_changes_a_region_in_place_across_calls() {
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
/// which the handler borrows without touching memory.
#[test]
fn test_per_worker_slice_handle_of_no_values_borrows_an_empty_region() {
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

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Self::Prepared<'p> {
        cx.config().table.handle(cx)
    }
}

/// Counts each packet of its worker in the first value of the region the
/// linked object prepared, and passes them.
struct LinkedFlows;

impl Module for LinkedFlows {
    const NAME: &'static str = "linked_flows";
    type Config = ObjectLink<Flows>;
    type Prepared<'p> = ();

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let table = *cx.config().prepared(cx);
        batch.dispatch(|_| {
            table.get_mut(cx)[0] += 1;
            Verdict::Pass
        });
    }

    fn prepare(_: &CommitCx<'_, Self>) {}
}

/// verifies that an object's prepare step makes the handle of the region of
/// the worker its context records, and that a module linking the object
/// counts in that region through the object's prepared value.
#[test]
fn test_per_worker_slice_handle_of_an_object_is_read_through_a_link() {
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
