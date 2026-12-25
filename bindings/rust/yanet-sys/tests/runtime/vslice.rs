//! A run of atomics a configuration holds, which a prepare step resolves to
//! one slice for every worker.

use core::{
    cell::Cell,
    sync::atomic::{AtomicU64, Ordering},
};

use yanet_sys::dp::{Batch, CommitCx, Cx, Module, Refusal, VSlice, Verdict};

use crate::common::{Ectx, mount, numbered, write_vslice};

/// Values of the run, half of them in each of its two blocks.
const LEN: usize = 4;

/// Adds one to every value of its run per packet.
struct Shared;

impl Module for Shared {
    const NAME: &'static str = "shared";
    type Config = VSlice<AtomicU64>;
    type Prepared<'p> = &'p [AtomicU64];

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, values, _) = cx.split();
        batch.dispatch(|_| {
            for value in values {
                value.fetch_add(1, Ordering::Relaxed);
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<&'p [AtomicU64], Refusal> {
        cx.config().resolve(cx)
    }
}

/// verifies that the handlers of two workers change the same values of one
/// run, each while the other's prepared value still holds the slice.
#[test]
fn test_shared_atomics_take_the_writes_of_every_worker() {
    let range = Cell::new(0);
    // SAFETY: the setup writes the descriptor of the run, of two blocks just
    // allocated, and mounts it. The module redirects no packet.
    let mut ectxs = unsafe {
        Ectx::<Shared>::try_on_workers(2, &[], |arena, body| {
            let half = LEN / 2 * size_of::<u64>();
            let blocks = [arena.alloc(half), arena.alloc(half)].map(|block| (block.as_ptr().addr(), half));
            write_vslice(arena, body, &blocks, LEN);
            range.set(mount(arena, body, 2 * half));
        })
    }
    .expect("the blocks hold the run");

    ectxs[0].run(&mut numbered(3));
    ectxs[1].run(&mut numbered(2));
    ectxs[0].run(&mut numbered(1));

    // SAFETY: the range lies in the arena, and no handler runs.
    let values = unsafe { ectxs[0].arena.root().ptr::<[u64; LEN]>(range.get()).read() };
    assert_eq!([6; LEN], values);
}
