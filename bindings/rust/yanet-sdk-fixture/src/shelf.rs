//! [`Shelf`], an object type of cells and sums that may span several blocks,
//! and [`Peek`], a module that reads the cells and adds to the sums through its
//! link.

use core::sync::atomic::{AtomicU64, Ordering};

use yanet_sdk::{
    Batch, CommitCx, Cx, Module, Object, ObjectCommitCx, ObjectLink, ObjectRef, Open, Refusal, ShmLayout, VSlice,
    Verdict,
};

use crate::replica::Cell;

/// The sums of a cell's words, which every worker adds to.
#[derive(ShmLayout)]
#[repr(C)]
pub struct Sums {
    pub words: [AtomicU64; 19],
}

/// The configuration of [`Shelf`]: its cells and the sums of each.
#[derive(ShmLayout)]
#[repr(C)]
pub struct ShelfConfig {
    pub cells: VSlice<Cell>,
    pub sums: VSlice<Sums>,
}

/// An object of cells and their sums, which its prepare step resolves for the
/// modules linking it.
pub struct Shelf;

impl Object for Shelf {
    const TYPE: &'static str = "shelf";
    type Config = ShelfConfig;
    type Prepared<'p> = ShelfViewPrepared<'p>;

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<ShelfViewPrepared<'p>, Refusal> {
        Ok(ShelfViewPrepared {
            cells: cx.config().cells.resolve(cx)?,
            sums: cx.config().sums.resolve(cx)?,
        })
    }
}

/// What a module linking [`Shelf`] works with in a call: its cells and sums.
#[derive(Open)]
pub struct ShelfView<'cx> {
    pub cells: &'cx [Cell],
    pub sums: &'cx [Sums],
}

/// The configuration of [`Peek`]: the shelf it reads, linked by name.
#[derive(ShmLayout)]
#[repr(C)]
pub struct PeekConfig {
    pub shelf: ObjectLink<Shelf>,
}

/// Passes a packet whose last 152 bytes hold the shelf's cell that its first
/// two bytes name, big-endian, with the cell's words little-endian, and adds
/// the cell's words to its sums. Drops any other packet.
pub struct Peek;

impl Module for Peek {
    const NAME: &'static str = "peek";
    type Config = PeekConfig;
    type Prepared<'p> = ObjectRef<'p, Shelf>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, ShelfView { cells, sums }, ..) = cx.split();
        batch.dispatch(|packet| {
            let data = packet.data();
            let named = data.first_chunk::<2>().and_then(|index| {
                let index = usize::from(u16::from_be_bytes(*index));
                Some((cells.get(index)?, sums.get(index)?))
            });
            let held = data.last_chunk::<{ size_of::<Cell>() }>();
            let (Some((cell, sums)), Some(held)) = (named, held) else {
                return Verdict::Drop;
            };
            let (words, ..) = held.as_chunks::<{ size_of::<u64>() }>();
            if cell
                .words
                .iter()
                .zip(words)
                .all(|(word, bytes)| word.to_le_bytes() == *bytes)
            {
                for (sum, word) in sums.words.iter().zip(cell.words) {
                    sum.fetch_add(word, Ordering::Relaxed);
                }
                Verdict::Pass
            } else {
                Verdict::Drop
            }
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<ObjectRef<'p, Shelf>, Refusal> {
        Ok(cx.config().shelf.handle(cx))
    }
}
