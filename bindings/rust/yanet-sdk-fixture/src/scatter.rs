//! A module that counts each packet in a value of its worker's big array: the
//! per-worker big array wired through as a module composes it.

use yanet_sdk::{Batch, CommitCx, Counter, Cx, Module, PerWorkerBigArray, ShmLayout, Verdict, WorkerBigArray};

/// The configuration of [`Scatter`]: a big array of counts per worker, the
/// stride from one packet's first byte to the next one's index, and the
/// counters of the counts and of the packets past the array.
#[derive(ShmLayout)]
#[repr(C)]
pub struct ScatterConfig {
    pub values: PerWorkerBigArray<u64>,
    pub stride: u64,
    pub counted: Counter,
    pub missed: Counter,
}

/// Adds one to the value of its worker's big array at the index of the
/// packet's first byte times the stride and adds the new value to the counted
/// counter; counts a packet whose index is past the array, or that is empty,
/// as missed. Passes every packet.
pub struct Scatter;

impl Module for Scatter {
    const NAME: &'static str = "scatter";
    type Config = ScatterConfig;
    type Prepared<'p> = Option<WorkerBigArray<'p, u64>>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let values = *cx.prepared();
        let config = cx.config();
        batch.dispatch(|packet| {
            let idx = packet
                .data()
                .first()
                .and_then(|&byte| usize::from(byte).checked_mul(usize::try_from(config.stride).ok()?));
            let count = values.zip(idx).and_then(|(values, idx)| {
                let value = values.get_mut(cx, idx)?;
                *value += 1;
                Some(*value)
            });
            match count {
                Some(count) => config.counted.add(cx, count),
                None => config.missed.add(cx, 1),
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
        cx.config().values.handle(cx)
    }
}
