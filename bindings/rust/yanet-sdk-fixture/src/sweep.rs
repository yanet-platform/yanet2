//! [`Sweep`], a module over a slice of linked [`State`] objects.

use yanet_sdk::{
    Batch, CommitCx, Counter, Cx, Module, ObjectLink, ObjectSlice, ObjectsMut, Open, Refusal, ShmBox, ShmLayout,
    Verdict,
};

use crate::{State, StateView};

/// The configuration of [`Sweep`]: the state objects it links, by name, and
/// its counters.
#[derive(ShmLayout)]
#[repr(C)]
pub struct SweepConfig {
    pub states: ShmBox<[ObjectLink<State>]>,
    pub picked: Counter,
    pub swept: Counter,
}

/// What [`Sweep`] works with in a call: every state object it links.
#[derive(Open)]
pub struct SweepView<'cx> {
    pub states: ObjectsMut<'cx, State>,
}

/// Counts in the state objects it links, through one handle on all of them,
/// and passes every packet; a slice of no objects counts nothing.
///
/// Per packet, adds one to the worker's slot of the object the first byte
/// selects, modulo the objects, and the slot's new value to the picked
/// counter. Then adds one to the first value of every object's region of the
/// worker, and the sum of those values, each less its object's seed, to the
/// swept counter.
pub struct Sweep;

impl Module for Sweep {
    const NAME: &'static str = "sweep";
    type Config = SweepConfig;
    type Prepared<'p> = SweepViewPrepared<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (config, SweepView { mut states }, cx) = cx.split();
        let picked = &config.picked;
        let swept = &config.swept;
        batch.dispatch(|packet| {
            let pick = packet
                .data()
                .first()
                .and_then(|&byte| usize::from(byte).checked_rem(states.len()));
            if let Some((_, StateView { worker, .. })) = pick.and_then(|idx| states.get_mut(idx)) {
                *worker += 1;
                picked.add(cx, *worker);
            }
            let mut sum = 0u64;
            for (state, StateView { region, .. }) in states.iter_mut() {
                if let Some(first) = region.first_mut() {
                    *first = first.wrapping_add(1);
                    sum = sum.wrapping_add(first.wrapping_sub(state.seed));
                }
            }
            swept.add(cx, sum);
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<SweepViewPrepared<'p>, Refusal> {
        Ok(SweepViewPrepared {
            states: ObjectSlice::new(&cx.config().states, cx),
        })
    }
}
