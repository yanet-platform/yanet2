//! Records of nested components: a parent component nests two components and
//! a copied value, and `derive(Storage)` gives it a record without placement.
//! Host tests run the components' methods over host borrows. Runtime tests
//! place one record per worker with `PerWorker`, prepare it by projection, and
//! open it in a handler: next to another worker's record, while a later
//! generation prepares it, and after one, when the later generation finds what
//! the earlier one wrote.

use alloc::{boxed::Box, rc::Rc, string::String, vec, vec::Vec};
use core::{
    assert_matches,
    cell::{Cell, RefCell},
    mem::offset_of,
};

use yanet_sdk::{Open, ShmLayout, Storage};
use yanet_sdk_testing::BlockArena;
use yanet_sys::dp::{
    __private::CommitRefusal, Batch, Chunks, ChunksMut, CommitCx, Cx, Module, PerWorker, Refusal, Verdict,
};

use crate::common::{Ectx, numbered, write};

/// What a log keeps of its values: how many it holds, at its front, and how
/// many it was offered.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, ShmLayout)]
#[repr(C)]
struct Header {
    len: u64,
    offered: u64,
}

/// An append-only run of values in chunks, whose header counts them.
#[derive(Storage)]
struct Log<'a, T> {
    header: &'a mut Header,
    values: ChunksMut<'a, T>,
}

impl<T> Log<'_, T> {
    /// Appends the value, or gives it back when the log is full.
    fn push(&mut self, value: T) -> Result<(), T> {
        self.header.offered += 1;
        let Some(slot) = self.values.get_mut(self.header.len as usize) else {
            return Err(value);
        };
        *slot = value;
        self.header.len += 1;
        Ok(())
    }

    /// The value at the index, one the log holds.
    fn get(&self, idx: usize) -> Option<&T> {
        if idx as u64 >= self.header.len {
            return None;
        }
        self.values.get(idx)
    }
}

/// The latest values, in a ring its caller indexes by a running count.
#[derive(Storage)]
struct Ring<'a, T> {
    values: &'a mut [T],
}

impl<T> Ring<'_, T> {
    /// Puts the value of the running count in its place.
    fn put(&mut self, count: u64, value: T) {
        if let Some(idx) = (count as usize).checked_rem(self.values.len()) {
            self.values[idx] = value;
        }
    }
}

/// A log of at most `limit` values and a ring of the latest ones.
#[derive(Storage)]
#[open(bound(T: Copy + ShmLayout))]
struct Parent<'a, T> {
    log: Log<'a, T>,
    ring: Ring<'a, T>,
    limit: u64,
}

impl<T> Parent<'_, T>
where
    T: Clone,
{
    /// Logs the value and puts it in the ring, unless the log holds its
    /// limit or is full.
    fn insert(&mut self, value: T) -> bool {
        if self.log.header.len >= self.limit {
            return false;
        }
        let count = self.log.header.len;
        if self.log.push(value.clone()).is_err() {
            return false;
        }
        self.ring.put(count, value);
        true
    }
}

/// Chunks of three values with one unused value after each but the last:
/// eight values in three chunks, the last of two.
const GAPPED: usize = 3 + 1 + 3 + 1 + 2;

/// verifies that the methods of a component nesting two components run over
/// host borrows of owned values, in gapped chunks.
#[test]
fn test_record_host_nesting_runs_over_owned_strings() {
    let mut header = Header::default();
    let mut values = vec![String::from("-"); GAPPED];
    let mut table = [0; 3];
    let mut latest = vec![String::new(); 2];
    let mut parent = Parent {
        log: Log {
            header: &mut header,
            values: ChunksMut::with_gaps(&mut values, &mut table, 3, 1).expect("three gapped chunks"),
        },
        ring: Ring { values: &mut latest },
        limit: 7,
    };

    let inserted: Vec<bool> = (0..9).map(|idx| parent.insert(format!("v{idx}"))).collect();

    assert_eq!(Some(&String::from("v6")), parent.log.get(6));
    assert_eq!(None, parent.log.get(7));
    assert_eq!([true, true, true, true, true, true, true, false, false], *inserted);
    assert_eq!(Header { len: 7, offered: 7 }, header);
    assert_eq!(["v0", "v1", "v2", "-", "v3", "v4", "v5", "-", "v6", "-"], *values);
    assert_eq!(["v6", "v5"], *latest);
}

/// verifies that the methods of a component nesting two components run over
/// host borrows of values that borrow a shorter-lived string, and fill all
/// eight values of its gapped chunks.
#[test]
fn test_record_host_nesting_runs_over_short_lived_strs() {
    let text = String::from("a b c d e f g h i");
    let mut header = Header::default();
    let mut values = [""; GAPPED];
    let mut table = [0; 3];
    let mut latest = [""; 3];
    let mut parent = Parent {
        log: Log {
            header: &mut header,
            values: ChunksMut::with_gaps(&mut values, &mut table, 3, 1).expect("three gapped chunks"),
        },
        ring: Ring { values: &mut latest },
        limit: 9,
    };

    let inserted = text.split(' ').filter(|&word| parent.insert(word)).count();

    assert_eq!(8, inserted);
    assert_eq!(Header { len: 8, offered: 9 }, header);
    assert_eq!(["a", "b", "c", "", "d", "e", "f", "", "g", "h"], values);
    assert_eq!(["g", "h", "f"], latest);
}

/// verifies that the record of a component over borrowed strings is a type
/// a host names, which nothing lays out in shared memory.
#[test]
fn test_record_of_borrowed_payloads_is_nameable() {
    fn size<'s>(_: &'s str) -> usize {
        size_of::<ParentStorage<&'s str>>()
    }

    let text = String::from("short");
    assert_eq!(size_of::<ParentStorage<u64>>(), size(&text));
}

/// Workers the records are laid out for.
const WORKERS: usize = 2;

/// Values of each worker's ring.
const RING: usize = 4;

/// The lengths of each worker's chunks: two full chunks and a short one.
const CHUNKS: [usize; 3] = [3, 3, 2];

/// The configuration of the modules: a record of the parent per worker.
type Config = PerWorker<ParentStorage<u64>>;

/// The blocks of one worker's record: the record, its ring's region and its
/// log's chunks.
#[derive(Clone, Debug, Default)]
struct Blocks {
    record: usize,
    ring: usize,
    chunks: Vec<usize>,
}

impl Blocks {
    /// The claims of the record's prepared value: its log's header and chunks
    /// and its ring's values, in the order of the fields.
    fn claims(&self) -> Vec<(usize, usize)> {
        let header = self.record + offset_of!(ParentStorage<u64>, log) + offset_of!(LogStorage<u64>, header);
        let chunks = self
            .chunks
            .iter()
            .zip(CHUNKS)
            .map(|(&block, len)| (Chunks::<u64>::first_element(block), len * size_of::<u64>()));
        [(header, size_of::<Header>())]
            .into_iter()
            .chain(chunks)
            .chain([(self.ring, RING * size_of::<u64>())])
            .collect()
    }

    /// The values of the record's log, by chunk.
    fn log(&self, arena: &'static BlockArena) -> Vec<Vec<u64>> {
        self.chunks
            .iter()
            .zip(CHUNKS)
            .map(|(&block, len)| {
                let first = Chunks::<u64>::first_element(block);
                // SAFETY: each value lies in its chunk, aligned, and was
                // zeroed by the arena or written by a handler that has
                // returned.
                (0..len)
                    .map(|idx| unsafe { arena.root().ptr::<u64>(first + idx * size_of::<u64>()).read() })
                    .collect()
            })
            .collect()
    }

    /// The values of the record's ring.
    fn ring(&self, arena: &'static BlockArena) -> Vec<u64> {
        // SAFETY: each value lies in the ring's block, aligned, and was
        // zeroed by the arena or written by a handler that has returned.
        (0..RING)
            .map(|idx| unsafe { arena.root().ptr::<u64>(self.ring + idx * size_of::<u64>()).read() })
            .collect()
    }

    /// The header of the record's log.
    fn header(&self, arena: &'static BlockArena) -> Header {
        let header = self.record + offset_of!(ParentStorage<u64>, log) + offset_of!(LogStorage<u64>, header);
        // SAFETY: the header lies in the record, aligned, and was written by
        // the layout or by a handler that has returned.
        unsafe { arena.root().ptr::<Header>(header).read() }
    }
}

/// Lays out the per-worker field of parent records at the address: for each
/// worker a record of a zeroed header, chunks of [`CHUNKS`] values in blocks
/// of their own, a ring of [`RING`] values and the limit, and returns each
/// worker's blocks. `point` may change the descriptors of each worker's
/// record before the limit is written, given the arena, the record and its
/// blocks.
///
/// # Safety
///
/// The address is a per-worker field of parent records in a block of the
/// arena that nothing references. What `point` writes keeps each record a
/// valid one.
unsafe fn lay_out_parents(
    arena: &'static BlockArena,
    field: usize,
    limit: u64,
    point: impl Fn(&'static BlockArena, usize, &Blocks),
) -> Vec<Blocks> {
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let slots = alloc(Config::block_size(WORKERS).expect("block size"));
    // SAFETY: the field holds its two words, and each record lies in the slot
    // block, each table and region in its own block, all just allocated
    // (caller contract).
    unsafe {
        write(arena, field, [slots as isize - field as isize, WORKERS as isize]);
        (0..WORKERS)
            .map(|worker| {
                let record = Config::first_slot(slots) + worker * Config::STRIDE;
                let table = alloc(CHUNKS.len() * size_of::<isize>());
                let chunks: Vec<usize> = CHUNKS
                    .iter()
                    .map(|&len| alloc(Chunks::<u64>::chunk_block(len).expect("chunk size")))
                    .collect();
                for (idx, block) in chunks.iter().enumerate() {
                    let entry = table + idx * size_of::<isize>();
                    write(arena, entry, *block as isize - entry as isize);
                }
                let ring = alloc(RING * size_of::<u64>());
                let log = record + offset_of!(ParentStorage<u64>, log) + offset_of!(LogStorage<u64>, values);
                let total = CHUNKS.iter().sum::<usize>();
                write(arena, log, [table as isize - log as isize, total as isize, 3]);
                let values = record + offset_of!(ParentStorage<u64>, ring) + offset_of!(RingStorage<u64>, values);
                write(arena, values, [ring as isize - values as isize, RING as isize]);
                let blocks = Blocks { record, ring, chunks };
                point(arena, record, &blocks);
                write(arena, record + offset_of!(ParentStorage<u64>, limit), limit);
                blocks
            })
            .collect()
    }
}

/// Inserts the first byte of each packet into its worker's parent, and passes
/// the packets.
struct Keeper;

impl Module for Keeper {
    const NAME: &'static str = "keeper";
    type Config = Config;
    type Prepared<'p> = ParentPrepared<'p, u64>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, mut parent, _) = cx.split();
        batch.dispatch(|packet| {
            parent.insert(u64::from(packet.data()[0]) + 1);
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().handle(cx))
    }
}

/// The committed contexts of the keeper, one per worker, over records of the
/// limit laid out by [`lay_out_parents`], and each worker's blocks.
fn keepers(
    limit: u64,
    point: impl Fn(&'static BlockArena, usize, &Blocks),
) -> Result<(Vec<Ectx<Keeper>>, Vec<Blocks>), CommitRefusal> {
    let mut blocks = Vec::new();
    // SAFETY: the setup lays out the field the configuration starts with, a
    // record for every worker, which `point` keeps valid. The module needs no
    // counters, devices or links and redirects no packet.
    let ectxs = unsafe {
        Ectx::<Keeper>::try_on_workers(WORKERS as u64, &[], |arena, body| {
            blocks = lay_out_parents(arena, body, limit, point);
        })
    }?;
    Ok((ectxs, blocks))
}

/// verifies that each worker's prepared value claims the header of its own
/// record, its three chunks, the last one short, and its ring, and that the
/// two workers' claims are disjoint.
#[test]
fn test_record_per_worker_claims_its_header_chunks_and_slice_alone() {
    let (ectxs, blocks) = keepers(8, |_, _, _| {}).expect("disjoint records");

    let claims: Vec<Vec<(usize, usize)>> = ectxs
        .iter()
        .map(|ectx| {
            let mut claims = Vec::new();
            ectx.prepared().claims(&mut |first, bytes| claims.push((first, bytes)));
            claims
        })
        .collect();

    assert_eq!(blocks.iter().map(Blocks::claims).collect::<Vec<_>>(), claims);
    for &(first, bytes) in &claims[0] {
        assert!(
            claims[1]
                .iter()
                .all(|&(other, len)| first + bytes <= other || other + len <= first),
            "worker 0's claim at {first:#x} overlaps one of worker 1"
        );
    }
}

/// verifies that each worker's handler opens its own record, nested
/// components and copied limit included, and that no other record changes.
#[test]
fn test_record_per_worker_handler_inserts_into_its_own_record() {
    let (mut ectxs, blocks) = keepers(5, |_, _, _| {}).expect("disjoint records");

    ectxs[1].run(&mut numbered(7));
    let arena = ectxs[1].arena;

    assert_eq!(Header::default(), blocks[0].header(arena));
    assert_eq!(vec![vec![0; 3], vec![0; 3], vec![0; 2]], blocks[0].log(arena));
    assert_eq!(Header { len: 5, offered: 5 }, blocks[1].header(arena));
    assert_eq!(vec![vec![1, 2, 3], vec![4, 5, 0], vec![0, 0]], blocks[1].log(arena));
}

/// verifies that a commit refuses a record whose ring lends its first chunk
/// too, as a faulty control plane could lay it out.
#[test]
fn test_record_per_worker_overlap_of_a_slice_and_a_chunk_is_refused() {
    let committed = keepers(8, |arena, record, blocks| {
        let values = record + offset_of!(ParentStorage<u64>, ring) + offset_of!(RingStorage<u64>, values);
        let first = Chunks::<u64>::first_element(blocks.chunks[0]);
        // SAFETY: the ring's descriptor in the record, which now names the
        // first chunk's values, as many as the ring's.
        unsafe { write(arena, values, [first as isize - values as isize, 3]) };
    });

    assert_matches!(committed.map(drop), Err(CommitRefusal::Overlap(..)));
}

/// verifies that a record of a null table and a null slice, one of no counts
/// and the other of some, prepares to a log and a ring of no values, which
/// claim nothing, and that its handler opens them without touching memory.
#[test]
fn test_record_per_worker_of_null_descriptors_is_empty() {
    let (mut ectxs, blocks) = keepers(8, |arena, record, _| {
        let log = record + offset_of!(ParentStorage<u64>, log) + offset_of!(LogStorage<u64>, values);
        let ring = record + offset_of!(ParentStorage<u64>, ring) + offset_of!(RingStorage<u64>, values);
        // SAFETY: the descriptors in the record, a null table of no values
        // and a null slice whose count says five.
        unsafe {
            write(arena, log, [0u64; 3]);
            write(arena, ring, [0u64, 5]);
        }
    })
    .expect("disjoint records");

    let mut claims = Vec::new();
    ectxs[0]
        .prepared()
        .claims(&mut |first, bytes| claims.push((first, bytes)));
    assert_eq!(blocks[0].claims()[..1], claims);

    ectxs[0].run(&mut numbered(3));

    let arena = ectxs[0].arena;
    assert_eq!(Header { len: 0, offered: 3 }, blocks[0].header(arena));
    assert_eq!(vec![vec![0; 3], vec![0; 3], vec![0; 2]], blocks[0].log(arena));
}

thread_local! {
    /// What a handler of the [`Midcall`] module runs between its packets,
    /// once, while its view is open.
    static MIDCALL: RefCell<Option<Box<dyn FnOnce()>>> = const { RefCell::new(None) };
}

/// Inserts as the keeper does and, after the first packet, runs what
/// [`MIDCALL`] holds while its view stays open, which it writes through for
/// the packets after.
struct Midcall;

impl Module for Midcall {
    const NAME: &'static str = "midcall";
    type Config = Config;
    type Prepared<'p> = ParentPrepared<'p, u64>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, mut parent, _) = cx.split();
        batch.dispatch(|packet| {
            parent.insert(u64::from(packet.data()[0]) + 1);
            if let Some(midcall) = MIDCALL.with_borrow_mut(Option::take) {
                midcall();
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().handle(cx))
    }
}

/// verifies that a later generation prepares a record whose view an earlier
/// generation's handler holds open and writes through, before and after, and
/// that the later generation's handler finds what the earlier one wrote.
#[test]
fn test_record_next_generation_prepares_while_a_view_is_open_and_rebinds() {
    let mut blocks = Vec::new();
    // SAFETY: as for the keeper, with the same layout.
    let mut ectxs = unsafe {
        Ectx::<Midcall>::try_on_workers(WORKERS as u64, &[], |arena, body| {
            blocks = lay_out_parents(arena, body, 8, |_, _, _| {});
        })
    }
    .expect("disjoint records");
    let pending = ectxs[0].next_generation();
    let next = Rc::new(Cell::new(None));
    let committed = Rc::clone(&next);
    MIDCALL.set(Some(Box::new(move || committed.set(Some(pending.try_commit())))));

    ectxs[0].run(&mut numbered(3));

    let mut next = next.take().expect("the call ran the commit").expect("the same claims");
    let arena = next.arena;
    assert_eq!(Header { len: 3, offered: 3 }, blocks[0].header(arena));
    assert_eq!(vec![vec![1, 2, 3], vec![0; 3], vec![0; 2]], blocks[0].log(arena));
    assert_eq!(vec![1, 2, 3, 0], blocks[0].ring(arena));

    next.run(&mut numbered(2));

    assert_eq!(Header { len: 5, offered: 5 }, blocks[0].header(arena));
    assert_eq!(vec![vec![1, 2, 3], vec![1, 2, 0], vec![0, 0]], blocks[0].log(arena));
    assert_eq!(vec![2, 2, 3, 1], blocks[0].ring(arena));
}
