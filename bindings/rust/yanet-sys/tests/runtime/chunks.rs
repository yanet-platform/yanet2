//! Miri reach of per-worker chunks: a handler opens its worker's chunks
//! through the handle its prepare step made on its worker's record and changes
//! values on both sides of a chunk boundary, one at a time and two at once,
//! next to other workers' chunks, and a commit refuses a prepared value whose
//! handles lend one chunk twice.

use alloc::vec::Vec;
use core::{assert_matches, mem::offset_of};

use yanet_sdk::{Open, Storage};
use yanet_sdk_testing::BlockArena;
use yanet_sys::dp::{
    __private::CommitRefusal, Batch, Chunks, ChunksMut, CommitCx, Cx, Module, PerWorker, Refusal, Verdict,
};

use crate::common::{Ectx, numbered, write};

/// Workers the chunks are laid out for.
const WORKERS: usize = 3;

/// A nonbinary width and a short final chunk in each row.
const ROW: [usize; 3] = [3, 3, 2];

/// Each worker updates its own counts with the same initial bias.
#[derive(Storage)]
struct Counts<'cx, T> {
    values: ChunksMut<'cx, T>,
    bias: u64,
}

/// The configuration of the modules: a record of counts per worker.
type Config = PerWorker<CountsStorage<u64>>;

/// Lays out a record of counts per worker, each with its own table of
/// independent zeroed blocks of the requested lengths and the bias, and
/// returns each worker's blocks.
///
/// # Safety
///
/// The address is a per-worker field of count records in an unreferenced
/// arena block. Each row must have at least one block. All but the last must
/// contain the full positive width, and the last must hold one to that many
/// values.
unsafe fn lay_out_chunks(
    arena: &'static BlockArena,
    field: usize,
    width: usize,
    lengths: &[usize],
    bias: u64,
) -> Vec<Vec<usize>> {
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let slots = alloc(Config::block_size(WORKERS).expect("block size"));
    let blocks: Vec<Vec<usize>> = (0..WORKERS)
        .map(|_| {
            lengths
                .iter()
                .map(|&len| alloc(Chunks::<u64>::chunk_block(len).expect("chunk size")))
                .collect()
        })
        .collect();
    // SAFETY: the field holds its two words, each record lies in the slot
    // block, and each table holds a word per chunk, all just allocated
    // (caller contract).
    unsafe {
        write(arena, field, [slots as isize - field as isize, WORKERS as isize]);
        for (worker, row) in blocks.iter().enumerate() {
            let record = Config::first_slot(slots) + worker * Config::STRIDE;
            let table = alloc(row.len() * size_of::<isize>());
            for (chunk, block) in row.iter().enumerate() {
                let entry = table + chunk * size_of::<isize>();
                write(arena, entry, *block as isize - entry as isize);
            }
            let values = record + offset_of!(CountsStorage<u64>, values);
            let len = lengths.iter().sum::<usize>();
            write(
                arena,
                values,
                [table as isize - values as isize, len as isize, width as isize],
            );
            write(arena, record + offset_of!(CountsStorage<u64>, bias), bias);
        }
    }
    blocks
}

/// The values in each chunk of each worker's blocks.
fn values<M: Module>(ectx: &Ectx<M>, blocks: &[Vec<usize>], lengths: &[usize]) -> Vec<Vec<Vec<u64>>> {
    blocks
        .iter()
        .map(|row| {
            row.iter()
                .zip(lengths)
                .map(|(&block, &len)| {
                    let first = Chunks::<u64>::first_element(block);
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

/// Counts packets by their first byte, ignoring indices past the last chunk.
/// Only the counts, not the adjusted bias, persist across calls.
struct Tally;

impl Module for Tally {
    const NAME: &'static str = "tally";
    type Config = Config;
    type Prepared<'p> = CountsPrepared<'p, u64>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, mut counts, _) = cx.split();
        counts.bias += 1;
        batch.dispatch(|packet| {
            if let Some(value) = counts.values.get_mut(usize::from(packet.data()[0])) {
                *value += counts.bias;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().handle(cx))
    }
}

#[test]
fn test_per_worker_chunks_opened_values_change_in_place_across_calls() {
    let mut blocks = Vec::new();
    // SAFETY: the configuration holds a record for every worker, its table
    // and its bias. The module needs no counters or redirects.
    let mut ectx = unsafe {
        Ectx::<Tally>::on_worker(1, &[], |arena, body, _| {
            blocks = lay_out_chunks(arena, body, 3, &ROW, 4);
        })
    };

    // Include both the first padding index and the start of a missing block.
    ectx.run(&mut numbered(10));
    ectx.run(&mut numbered(4));

    assert_eq!(4, ectx.prepared().bias);
    let zero = vec![vec![0; 3], vec![0; 3], vec![0; 2]];
    assert_eq!(
        vec![zero.clone(), vec![vec![10, 10, 10], vec![10, 5, 5], vec![5, 5]], zero],
        values(&ectx, &blocks, &ROW)
    );
}

#[test]
fn test_per_worker_chunks_handle_claims_each_chunk_of_its_worker() {
    let mut blocks = Vec::new();
    // SAFETY: as above.
    let ectx = unsafe {
        Ectx::<Tally>::on_worker(1, &[], |arena, body, _| {
            blocks = lay_out_chunks(arena, body, 3, &ROW, 0);
        })
    };

    let mut claims = Vec::new();
    ectx.prepared().claims(&mut |first, bytes| claims.push((first, bytes)));
    assert_eq!(
        blocks[1]
            .iter()
            .zip(ROW)
            .map(|(&block, len)| (Chunks::<u64>::first_element(block), len * size_of::<u64>()))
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
            blocks = lay_out_chunks(arena, body, 4, &[4, 4], 0);
        })
    };

    ectx.run(&mut numbered(9));

    let zero = vec![vec![0; 4]; 2];
    assert_eq!(
        vec![zero.clone(), zero, vec![vec![1, 1, 1, 1], vec![1, 1, 1, 1]]],
        values(&ectx, &blocks, &[4, 4])
    );
}

#[test]
fn test_per_worker_chunks_of_no_table_claim_and_give_nothing() {
    // SAFETY: each worker's record holds a null table, which exposes no
    // blocks, even with nonzero length and width. The module needs no
    // counters or redirects.
    let mut ectx = unsafe {
        Ectx::<Tally>::on_worker(2, &[], |arena, body, _| {
            let slots = arena
                .alloc(Config::block_size(WORKERS).expect("block size"))
                .as_ptr()
                .addr();
            write(arena, body, [slots as isize - body as isize, WORKERS as isize]);
            for worker in 0..WORKERS {
                write(arena, Config::first_slot(slots) + worker * Config::STRIDE, [0u64, 9, 3]);
            }
        })
    };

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
    type Config = Config;
    type Prepared<'p> = CountsPrepared<'p, u64>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, Counts { mut values, .. }, _) = cx.split();
        batch.dispatch(|packet| {
            let idx = usize::from(packet.data()[0]);
            if let Ok([value, next]) = values.get_disjoint_mut([idx, idx + 1]) {
                *value += 1;
                *next += 2;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok(cx.config().handle(cx))
    }
}

#[test]
fn test_per_worker_chunks_only_block_can_be_short() {
    let mut blocks = Vec::new();
    // SAFETY: the single block contains the three values the record declares.
    let mut ectx = unsafe {
        Ectx::<Carry>::on_worker(1, &[], |arena, body, _| {
            blocks = lay_out_chunks(arena, body, 8, &[3], 0);
        })
    };

    let mut claims = Vec::new();
    ectx.prepared().claims(&mut |first, bytes| claims.push((first, bytes)));
    let first = Chunks::<u64>::first_element(blocks[1][0]);
    assert_eq!(vec![(first, 3 * size_of::<u64>())], claims);

    // Pairs (0, 1) and (1, 2) succeed. Accepting (2, 3) would increment
    // the final real value once more, even though its neighbour is padding.
    ectx.run(&mut numbered(3));
    assert_eq!(vec![1, 3, 2], values(&ectx, &blocks, &[3])[1][0]);
}

#[test]
fn test_per_worker_chunks_disjoint_values_change_together_within_and_across_chunks() {
    let mut blocks = Vec::new();
    // SAFETY: each worker's record has two full blocks of three and a tail
    // of two, in the field at the start of the configuration.
    let mut ectx = unsafe {
        Ectx::<Carry>::on_worker(1, &[], |arena, body, _| {
            blocks = lay_out_chunks(arena, body, 3, &ROW, 0);
        })
    };

    // Include pairs straddling a boundary and the end of the short tail.
    ectx.run(&mut numbered(9));

    let zero = vec![vec![0; 3], vec![0; 3], vec![0; 2]];
    assert_eq!(
        vec![zero.clone(), vec![vec![1, 3, 3], vec![3, 3, 3], vec![3, 2]], zero],
        values(&ectx, &blocks, &ROW)
    );
}

/// Keeps two handles on its worker's chunks, made by preparing its worker's
/// record twice, and passes every packet.
struct Twice;

impl Module for Twice {
    const NAME: &'static str = "twice";
    type Config = Config;
    type Prepared<'p> = (CountsPrepared<'p, u64>, CountsPrepared<'p, u64>);

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal> {
        Ok((cx.config().handle(cx), cx.config().handle(cx)))
    }
}

#[test]
fn test_per_worker_chunks_handles_of_one_field_resolved_twice_are_refused() {
    // SAFETY: the setup lays out the field the configuration starts with, a
    // record of chunks for every worker. The module redirects no packet.
    let committed = unsafe {
        Ectx::<Twice>::try_on_worker(0, &[], |arena, body, _| {
            lay_out_chunks(arena, body, 3, &ROW, 0);
        })
    };

    assert_matches!(committed.map(drop), Err(CommitRefusal::Overlap(..)));
}
