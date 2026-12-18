//! [`Replica`], a module whose worker state and configuration table are runs
//! of cells that may span several blocks.

use yanet_sdk::{Batch, CommitCx, Cx, Module, Open, PerWorker, Refusal, ShmLayout, Storage, VSlice, Verdict};

/// A cell of 152 bytes, a size that leaves cells across the boundaries
/// between the blocks of a run.
#[derive(Clone, Copy, ShmLayout)]
#[repr(C)]
pub struct Cell {
    pub words: [u64; 19],
}

/// A worker's run of cells.
#[derive(Storage)]
pub struct Cells<'a> {
    pub cells: &'a mut [Cell],
}

/// The configuration of [`Replica`]: each worker's cells and the table every
/// worker reads.
#[derive(ShmLayout)]
#[repr(C)]
pub struct ReplicaConfig {
    pub cells: PerWorker<CellsStorage>,
    pub table: VSlice<Cell>,
}

/// What [`Replica`] works with in a call: the worker's cells and the table.
#[derive(Open)]
pub struct ReplicaView<'cx> {
    pub cells: Cells<'cx>,
    pub table: &'cx [Cell],
}

/// Adds the table's cell a packet names to the worker's cell of that index,
/// word by word, wrapping.
///
/// The packet's first two bytes name the index, big-endian. Passes a packet
/// whose index both runs hold and drops any other.
pub struct Replica;

impl Module for Replica {
    const NAME: &'static str = "replica";
    type Config = ReplicaConfig;
    type Prepared<'p> = ReplicaViewPrepared<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, ReplicaView { cells: Cells { cells }, table }, ..) = cx.split();
        batch.dispatch(|packet| {
            let index = packet
                .data()
                .first_chunk::<2>()
                .map(|bytes| usize::from(u16::from_be_bytes(*bytes)));
            let Some((cell, source)) = index.and_then(|index| Some((cells.get_mut(index)?, table.get(index)?))) else {
                return Verdict::Drop;
            };
            for (word, add) in cell.words.iter_mut().zip(source.words) {
                *word = word.wrapping_add(add);
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<ReplicaViewPrepared<'p>, Refusal> {
        let config = cx.config();
        Ok(ReplicaViewPrepared {
            cells: config.cells.handle(cx)?,
            table: config.table.resolve(cx)?,
        })
    }
}
