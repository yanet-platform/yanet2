//! Modules that count each packet in a value of its worker's big array, held
//! by the module's configuration or by a linked object: the per-worker big
//! array wired through as a module or an object composes it.

use yanet_sdk::{
    Batch, CommitCx, Counter, Cx, Module, Object, ObjectCommitCx, ObjectLink, PerWorkerBigArray, ShmLayout, Verdict,
    WorkerBigArray,
};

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
        count(cx, batch, values, config.stride, &config.counted, &config.missed);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Self::Prepared<'p> {
        cx.config().values.handle(cx)
    }
}

/// The configuration of [`Array`]: a big array of counts per worker, which
/// outlives the configurations of the modules linking it.
#[derive(ShmLayout)]
#[repr(C)]
pub struct ArrayConfig {
    pub values: PerWorkerBigArray<u64>,
}

/// An object of a big array per worker; prepares the handle of its context's
/// worker, which a module linking it counts through.
pub struct Array;

impl Object for Array {
    const TYPE: &'static str = "fixture_array";
    type Config = ArrayConfig;
    type Prepared<'p> = Option<WorkerBigArray<'p, u64>>;

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Self::Prepared<'p> {
        cx.config().values.handle(cx)
    }
}

/// The configuration of [`LinkedScatter`]: the array object it counts in,
/// linked by name, and the stride and counters of [`ScatterConfig`].
#[derive(ShmLayout)]
#[repr(C)]
pub struct LinkedScatterConfig {
    pub array: ObjectLink<Array>,
    pub stride: u64,
    pub counted: Counter,
    pub missed: Counter,
}

/// Counts as [`Scatter`] does, in the big array of the linked [`Array`]
/// object.
pub struct LinkedScatter;

impl Module for LinkedScatter {
    const NAME: &'static str = "linked_scatter";
    type Config = LinkedScatterConfig;
    type Prepared<'p> = ();

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let config = cx.config();
        let values = *config.array.prepared(cx);
        count(cx, batch, values, config.stride, &config.counted, &config.missed);
    }

    fn prepare(_: &CommitCx<'_, Self>) {}
}

/// Counts each packet of the batch in the value at the index of its first byte
/// times the stride, as [`Scatter`] describes, and passes it.
fn count<'id, M: Module>(
    cx: &mut Cx<'id, M>,
    batch: &mut Batch<'id>,
    values: Option<WorkerBigArray<'id, u64>>,
    stride: u64,
    counted: &'id Counter,
    missed: &'id Counter,
) {
    batch.dispatch(|packet| {
        let idx = packet
            .data()
            .first()
            .and_then(|&byte| usize::from(byte).checked_mul(usize::try_from(stride).ok()?));
        let count = values.zip(idx).and_then(|(values, idx)| {
            let value = values.get_mut(cx, idx)?;
            *value += 1;
            Some(*value)
        });
        match count {
            Some(count) => counted.add(cx, count),
            None => missed.add(cx, 1),
        }
        Verdict::Pass
    });
}
