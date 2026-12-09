//! Miri reach of per-worker chunks: a handler opens its worker's chunks
//! through the handle its prepare step made and changes values on both sides
//! of a chunk boundary, one at a time and two at once, next to other workers'
//! chunks, and a commit refuses a prepared value whose handles lend one chunk
//! twice.

use alloc::vec::Vec;
use core::assert_matches;

use yanet_sdk::Open;
use yanet_sdk_testing::BlockArena;
use yanet_shm::shm::ShmLayout;
use yanet_sys::dp::{
    __private::ClaimOverlap, Batch, ChunksMut, CommitCx, Cx, Module, PerWorkerChunks, Verdict, WorkerChunks,
};

use crate::common::{Ectx, numbered, write};

/// Workers the chunks are laid out for.
const WORKERS: usize = 3;

/// Chunks of each worker.
const CHUNKS: usize = 3;

/// Values in a chunk, not a power of two, so an index splits by its
/// reciprocal.
const LEN: usize = 3;

/// Configuration of a chunk-counting module: chunks of `u64`s per worker.
#[repr(C)]
struct Chunked {
    values: PerWorkerChunks<u64>,
}

// SAFETY: a per-worker chunks field, an offset and three counts, which accept
// every bit pattern, with no padding and no drop.
unsafe impl ShmLayout for Chunked {}

/// The chunks a module's view opens, generic so the derive infers what its
/// values need.
#[derive(Open)]
struct Counts<'cx, T> {
    values: ChunksMut<'cx, T>,
}

/// Lays out the table and the [`WORKERS`] rows of `chunks` zeroed chunks of
/// `len` values of a per-worker chunks field at an address, and returns each
/// worker's chunk blocks.
///
/// # Safety
///
/// The address is a per-worker chunks field in a block of the arena that
/// nothing references.
unsafe fn lay_out_chunks(arena: &'static BlockArena, field: usize, chunks: usize, len: usize) -> Vec<Vec<usize>> {
    let table = arena.alloc(WORKERS * chunks * size_of::<isize>()).as_ptr().addr();
    let size = PerWorkerChunks::<u64>::chunk_block(len).expect("chunk size");
    let blocks: Vec<Vec<usize>> = (0..WORKERS)
        .map(|_| (0..chunks).map(|_| arena.alloc(size).as_ptr().addr()).collect())
        .collect();
    // SAFETY: the table holds a word per chunk of every worker, just
    // allocated, and the field its four words (caller contract).
    unsafe {
        for (worker, row) in blocks.iter().enumerate() {
            for (chunk, block) in row.iter().enumerate() {
                let entry = table + (worker * chunks + chunk) * size_of::<isize>();
                write(arena, entry, *block as isize - entry as isize);
            }
        }
        write(
            arena,
            field,
            [
                table as isize - field as isize,
                WORKERS as isize,
                chunks as isize,
                len as isize,
            ],
        );
    }
    blocks
}

/// The values in each chunk of each worker's blocks.
fn values<M: Module>(ectx: &Ectx<M>, blocks: &[Vec<usize>], len: usize) -> Vec<Vec<Vec<u64>>> {
    blocks
        .iter()
        .map(|row| {
            row.iter()
                .map(|&block| {
                    let first = PerWorkerChunks::<u64>::first_element(block);
                    (0..len)
                        // SAFETY: each value lies in its chunk, aligned, and
                        // was zeroed by the arena or written by a handler that
                        // has returned.
                        .map(|idx| unsafe { ectx.arena.root().ptr::<u64>(first + idx * size_of::<u64>()).read() })
                        .collect()
                })
                .collect()
        })
        .collect()
}

/// Counts each packet of its worker in the value its first byte indexes
/// across the chunks, through the view its prepare step made, and passes the
/// packets; a byte past the values counts nothing.
struct Tally;

impl Module for Tally {
    const NAME: &'static str = "tally";
    type Config = Chunked;
    type Prepared<'p> = CountsPrepared<'p, u64>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, Counts { mut values }, _) = cx.split();
        batch.dispatch(|packet| {
            if let Some(value) = values.get_mut(usize::from(packet.data()[0])) {
                *value += 1;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
        CountsPrepared {
            values: cx.config().values.handle(cx),
        }
    }
}

#[test]
fn test_per_worker_chunks_opened_values_change_in_place_across_calls() {
    let mut blocks = Vec::new();
    // SAFETY: the setup lays out the field the configuration starts with,
    // chunks for every worker; the module counts no counter and redirects no
    // packet.
    let mut ectx = unsafe {
        Ectx::<Tally>::on_worker(1, &[], |arena, body, _| {
            blocks = lay_out_chunks(arena, body, CHUNKS, LEN);
        })
    };

    // First bytes 0 to 9, the last past the nine values, then 0 to 3.
    ectx.run(&mut numbered(10));
    ectx.run(&mut numbered(4));

    let zero = vec![vec![0; LEN]; CHUNKS];
    assert_eq!(
        vec![zero.clone(), vec![vec![2, 2, 2], vec![2, 1, 1], vec![1, 1, 1]], zero],
        values(&ectx, &blocks, LEN)
    );
}

#[test]
fn test_per_worker_chunks_handle_claims_each_chunk_of_its_worker() {
    let mut blocks = Vec::new();
    // SAFETY: as above.
    let ectx = unsafe {
        Ectx::<Tally>::on_worker(1, &[], |arena, body, _| {
            blocks = lay_out_chunks(arena, body, CHUNKS, LEN);
        })
    };

    let mut claims = Vec::new();
    ectx.prepared().claims(&mut |first, bytes| claims.push((first, bytes)));
    assert_eq!(
        blocks[1]
            .iter()
            .map(|&block| (PerWorkerChunks::<u64>::first_element(block), LEN * size_of::<u64>()))
            .collect::<Vec<_>>(),
        claims
    );
}

#[test]
fn test_per_worker_chunks_of_a_power_of_two_length_split_by_shift() {
    let mut blocks = Vec::new();
    // SAFETY: as above, with chunks of four values.
    let mut ectx = unsafe {
        Ectx::<Tally>::on_worker(2, &[], |arena, body, _| {
            blocks = lay_out_chunks(arena, body, 2, 4);
        })
    };

    ectx.run(&mut numbered(9));

    let zero = vec![vec![0; 4]; 2];
    assert_eq!(
        vec![zero.clone(), zero, vec![vec![1, 1, 1, 1], vec![1, 1, 1, 1]]],
        values(&ectx, &blocks, 4)
    );
}

#[test]
fn test_per_worker_chunks_of_no_table_claim_and_give_nothing() {
    // SAFETY: the words are a field of no table, three workers and three
    // chunks of three values; the module counts no counter and redirects no
    // packet.
    let mut ectx =
        unsafe { Ectx::<Tally>::on_worker(2, &[0, WORKERS as u64, CHUNKS as u64, LEN as u64], |_, _, _| {}) };

    ectx.run(&mut numbered(3));

    let mut claims = 0;
    ectx.prepared().claims(&mut |_, _| claims += 1);
    assert_eq!(0, claims);
}

/// Adds one to the value its first byte indexes and two to the next value,
/// both held at once, and passes the packets. A pair past the values changes
/// nothing.
struct Carry;

impl Module for Carry {
    const NAME: &'static str = "carry";
    type Config = Chunked;
    type Prepared<'p> = CountsPrepared<'p, u64>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, Counts { mut values }, _) = cx.split();
        batch.dispatch(|packet| {
            let idx = usize::from(packet.data()[0]);
            if let Ok([value, next]) = values.get_disjoint_mut([idx, idx + 1]) {
                *value += 1;
                *next += 2;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
        CountsPrepared {
            values: cx.config().values.handle(cx),
        }
    }
}

#[test]
fn test_per_worker_chunks_disjoint_values_change_together_within_and_across_chunks() {
    let mut blocks = Vec::new();
    // SAFETY: as above.
    let mut ectx = unsafe {
        Ectx::<Carry>::on_worker(1, &[], |arena, body, _| {
            blocks = lay_out_chunks(arena, body, CHUNKS, LEN);
        })
    };

    // First bytes 0 to 8: pairs within a chunk, pairs across each boundary
    // and the last value with one past the values.
    ectx.run(&mut numbered(9));

    let zero = vec![vec![0; LEN]; CHUNKS];
    assert_eq!(
        vec![zero.clone(), vec![vec![1, 3, 3], vec![3, 3, 3], vec![3, 3, 2]], zero],
        values(&ectx, &blocks, LEN)
    );
}

/// Keeps two handles on its worker's chunks, made by resolving one field
/// twice, and passes every packet.
struct Twice;

impl Module for Twice {
    const NAME: &'static str = "twice";
    type Config = Chunked;
    type Prepared<'p> = (WorkerChunks<'p, u64>, WorkerChunks<'p, u64>);

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
        (cx.config().values.handle(cx), cx.config().values.handle(cx))
    }
}

#[test]
fn test_per_worker_chunks_handles_of_one_field_resolved_twice_are_refused() {
    // SAFETY: the setup lays out the field the configuration starts with,
    // chunks for every worker; the module redirects no packet.
    let committed = unsafe {
        Ectx::<Twice>::try_on_worker(0, &[], |arena, body, _| {
            lay_out_chunks(arena, body, CHUNKS, LEN);
        })
    };

    assert_matches!(committed.map(drop), Err(ClaimOverlap));
}
