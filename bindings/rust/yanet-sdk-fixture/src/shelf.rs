//! [`Shelf`], an object type of cells that may span several blocks, and
//! [`Peek`], a module that reads them through its link.

use yanet_sdk::{
    Batch, CommitCx, Cx, Module, Object, ObjectCommitCx, ObjectLink, ObjectRef, Open, Refusal, ShmLayout, VSlice,
    Verdict,
};

use crate::replica::Cell;

/// The configuration of [`Shelf`]: its cells.
#[derive(ShmLayout)]
#[repr(C)]
pub struct ShelfConfig {
    pub cells: VSlice<Cell>,
}

/// An object of cells, which its prepare step resolves for the modules
/// linking it.
pub struct Shelf;

impl Object for Shelf {
    const TYPE: &'static str = "shelf";
    type Config = ShelfConfig;
    type Prepared<'p> = ShelfViewPrepared<'p>;

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<ShelfViewPrepared<'p>, Refusal> {
        Ok(ShelfViewPrepared {
            cells: cx.config().cells.resolve(cx)?,
        })
    }
}

/// What a module linking [`Shelf`] works with in a call: its cells.
#[derive(Open)]
pub struct ShelfView<'cx> {
    pub cells: &'cx [Cell],
}

/// The configuration of [`Peek`]: the shelf it reads, linked by name.
#[derive(ShmLayout)]
#[repr(C)]
pub struct PeekConfig {
    pub shelf: ObjectLink<Shelf>,
}

/// Passes a packet whose last 152 bytes hold the shelf's cell that its first
/// two bytes name, big-endian, with the cell's words little-endian, and
/// drops any other.
pub struct Peek;

impl Module for Peek {
    const NAME: &'static str = "peek";
    type Config = PeekConfig;
    type Prepared<'p> = ObjectRef<'p, Shelf>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, ShelfView { cells }, ..) = cx.split();
        batch.dispatch(|packet| {
            let data = packet.data();
            let cell = data
                .first_chunk::<2>()
                .and_then(|index| cells.get(usize::from(u16::from_be_bytes(*index))));
            let held = data.last_chunk::<{ size_of::<Cell>() }>();
            let (Some(cell), Some(held)) = (cell, held) else {
                return Verdict::Drop;
            };
            let (words, ..) = held.as_chunks::<{ size_of::<u64>() }>();
            if cell
                .words
                .iter()
                .zip(words)
                .all(|(word, bytes)| word.to_le_bytes() == *bytes)
            {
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
