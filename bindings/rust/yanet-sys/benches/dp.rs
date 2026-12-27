//! The cost per packet of the dataplane's counters and per-worker handles,
//! each opened by a split of the call before the packet loop and inside it,
//! and of an object of a slice of links opened by index per packet; and the
//! cost of the commit's check of a prepared value's claims.
//!
//! A figure is one handler call over 32 packets through the runtime's entry.
//! Packet allocation and linking are outside the timed interval. The harness
//! group gives the cost of the entry and packet traversal. Code placement can
//! still move small handlers: compare repeated interleaved runs in the default
//! build and with `--profile plugin`, which adds the plugins' thin LTO.
//!
//! A split opens the whole prepared value: the per-packet figures build every
//! opened handle of [`Handles`] and copy its plain field at each packet, not
//! the one handle they use, so they are not comparable with the figures of an
//! API that binds a single handle per packet. Those opened before the loop
//! pay the split once per call.

extern crate alloc;

#[path = "../tests/runtime/common.rs"]
#[allow(dead_code, reason = "the bench uses only part of the runtime tests' fixture")]
mod common;

use core::{
    mem::{offset_of, size_of, size_of_val},
    time::Duration,
};
use std::time::Instant;

use criterion::{BenchmarkGroup, Criterion, Throughput, criterion_group, criterion_main, measurement::WallTime};
use yanet_sdk_testing::BlockArena;
use yanet_shm::{
    rel::{RelPtr, ShmBox},
    shm::ShmLayout,
};
use yanet_sys::{
    bindings,
    dp::{
        __private::check_claims_with, Batch, BoundCounter, BoundTaggedCounters, CommitCx, Counter, CounterLayout,
        CounterRef, Cx, Gauge, Module, Object, ObjectCommitCx, ObjectConfig, ObjectCounter, ObjectLink, ObjectRef,
        ObjectSlice, Open, PerWorker, Refusal, TaggedCounter, TaggedCounters, TaggedCountersRef, Traffic, Verdict,
        WorkerSlice, WorkerSlot,
    },
};

use crate::common::{Ectx, Input, commit_object, numbered, write};

/// Packets of the batch each call handles.
const BATCH: usize = 32;

/// Workers the state object's slots and regions are laid out for.
const WORKERS: usize = 4;

/// The worker every call runs on, whose slot and region are not the first.
const WORKER: u64 = 1;

/// Values in each worker's region.
const LEN: usize = 8;

/// Counters picked by id, which the second tagged registry holds: the modulo
/// of every id a first byte selects.
const BY_ID: u64 = 4;

/// The configuration's words, in the order of its fields.
///
/// The word is 7, whose stamp of 14 passes the packets. The three counters
/// picked by value, the held one, the traffic, the counter by parity and the
/// running sum are counters 0 to 6. The two tagged counters by parity and the
/// held one are counters 0 to 2 of the first tagged registry, and the counters
/// picked by id are all of the second. The state object is the module's one
/// link, and the counters of what its slot and region saw are counters 7
/// and 8.
const WORDS: [u64; 19] = [7, 0, 1, 2, 3, 4, 5, 6, 0, 0, 0, 1, 0, 2, 1, BY_ID, 0, 7, 8];

// The words fill the whole configuration: a field added without its word
// fails to compile.
const _: () = assert!(size_of::<Config>() == size_of_val(&WORDS));

/// The word at the offset of a field of the configuration.
const fn word(offset: usize) -> u64 {
    WORDS[offset / size_of::<u64>()]
}

// Every counter id the words name is below the counters of its storage, so no
// handle or add reaches past the storage's table.
const _: () = {
    let by_value = offset_of!(Config, by_value);
    let counters = [
        by_value,
        by_value + size_of::<Counter>(),
        by_value + 2 * size_of::<Counter>(),
        offset_of!(Config, held),
        offset_of!(Config, traffic),
        offset_of!(Config, parity),
        offset_of!(Config, running),
        offset_of!(Config, seen),
        offset_of!(Config, filled),
    ];
    let mut idx = 0;
    while idx < counters.len() {
        assert!(
            word(counters[idx]) < COUNTERS.len() as u64,
            "a counter id past the module's storage"
        );
        idx += 1;
    }
    let by_parity = offset_of!(Config, by_parity);
    let tagged = [
        by_parity,
        by_parity + size_of::<TaggedCounter<Traffic>>(),
        offset_of!(Config, tagged_held),
    ];
    let mut idx = 0;
    while idx < tagged.len() {
        // A tagged counter is its registry's index, then its id there.
        let registry = word(tagged[idx]) as usize;
        assert!(
            registry < REGISTRIES.len() && word(tagged[idx] + size_of::<u64>()) < REGISTRIES[registry].len() as u64,
            "a tagged counter id past its registry"
        );
        idx += 1;
    }
};

/// Values of each of the module's counters, in the order of their ids.
const COUNTERS: [usize; 9] = [
    u64::VALUES,
    u64::VALUES,
    u64::VALUES,
    u64::VALUES,
    Traffic::VALUES,
    <[Traffic; 2]>::VALUES,
    u64::VALUES,
    u64::VALUES,
    u64::VALUES,
];

/// Values of each counter of each tagged registry, in the order of their ids:
/// the two by parity and the held one, then the counters picked by id.
const REGISTRIES: [&[usize]; 2] = [
    &[Traffic::VALUES, Traffic::VALUES, u64::VALUES],
    &[Traffic::VALUES; BY_ID as usize],
];

/// Configuration of every module here: the fields of both module shapes.
///
/// A word the commit doubles into a stamp, three counters picked by value, a
/// counter held by a handle, the traffic, the traffic of packets of an even
/// and an odd first byte and the running sum of the worker's packets. Then, in
/// tagged registries, the traffic by parity picked by value, a counter held by
/// a handle and counters picked by id. Last, the state object and the counters
/// of what its slot and region saw.
#[repr(C)]
struct Config {
    word: u64,
    by_value: [Counter; 3],
    held: Counter,
    traffic: Counter<Traffic>,
    parity: Counter<[Traffic; 2]>,
    running: Counter,
    by_parity: [TaggedCounter<Traffic>; 2],
    tagged_held: TaggedCounter,
    by_id: TaggedCounters<Traffic>,
    state: ObjectLink<State>,
    seen: Counter,
    filled: Counter,
}

// SAFETY: a word, registry, counter and link indices and a number of counters,
// each of eight bytes, which accept every bit pattern, with no padding and no
// drop.
unsafe impl ShmLayout for Config {}

/// Configuration of the state object: a slot and a region of `u64`s per
/// worker, and a gauge of its own.
#[repr(C)]
struct StateConfig {
    workers: PerWorker<u64>,
    regions: PerWorker<[u64]>,
    gauge: ObjectCounter<Gauge>,
}

// SAFETY: a per-worker field, a per-worker slice field and a counter index,
// offsets and counts of eight bytes, which accept every bit pattern, with no
// padding and no drop.
unsafe impl ShmLayout for StateConfig {}

/// An object of per-worker state, which prepares the handles of its context's
/// worker.
struct State;

impl Object for State {
    const TYPE: &'static str = "state";
    type Config = StateConfig;
    type Prepared<'p> = StatePrepared<'p>;

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Result<StatePrepared<'p>, Refusal> {
        let config = cx.config();
        Ok(StatePrepared {
            slot: config.workers.handle(cx)?,
            region: config.regions.handle(cx),
            gauge: config.gauge.resolve(cx),
        })
    }
}

/// What the state object prepares for its context's worker: the handles of
/// the worker's slot, region and values of the gauge.
struct StatePrepared<'p> {
    slot: WorkerSlot<'p, u64>,
    region: WorkerSlice<'p, u64>,
    gauge: CounterRef<'p, Gauge>,
}

/// [`StatePrepared`] opened for a call.
struct StateOpened<'a> {
    slot: &'a mut u64,
    region: &'a mut [u64],
    gauge: BoundCounter<'a, Gauge>,
}

// SAFETY: opens and claims each field, as `#[derive(Open)]` does.
unsafe impl Open for StatePrepared<'_> {
    type Opened<'a>
        = StateOpened<'a>
    where
        Self: 'a;

    unsafe fn open<'a>(&'a mut self) -> StateOpened<'a> {
        let Self { slot, region, gauge } = self;
        // SAFETY: the caller's contract, for each field.
        unsafe {
            StateOpened {
                slot: slot.open(),
                region: region.open(),
                gauge: gauge.open(),
            }
        }
    }

    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        self.slot.claims(claim);
        self.region.claims(claim);
        self.gauge.claims(claim);
    }
}

/// What every module here prepares: the handles of the counters it holds and
/// of the state object, whose prepared value holds the worker's slot and
/// region, and twice the configuration's word.
struct Handles<'p> {
    traffic: CounterRef<'p, Traffic>,
    held: CounterRef<'p>,
    parity: CounterRef<'p, [Traffic; 2]>,
    stamp: u64,
    state: ObjectRef<'p, State>,
    tagged_held: CounterRef<'p>,
    by_id: TaggedCountersRef<'p, Traffic>,
}

/// [`Handles`] opened for a call.
struct HandlesOpened<'a> {
    traffic: BoundCounter<'a, Traffic>,
    held: BoundCounter<'a>,
    parity: BoundCounter<'a, [Traffic; 2]>,
    stamp: u64,
    state: StateOpened<'a>,
    tagged_held: BoundCounter<'a>,
    by_id: BoundTaggedCounters<'a, Traffic>,
}

// SAFETY: opens and claims each handle, as `#[derive(Open)]` does.
unsafe impl<'p> Open for Handles<'p> {
    type Opened<'a>
        = HandlesOpened<'a>
    where
        Self: 'a;

    unsafe fn open<'a>(&'a mut self) -> HandlesOpened<'a> {
        let Self {
            traffic,
            held,
            parity,
            stamp,
            state,
            tagged_held,
            by_id,
        } = self;
        // SAFETY: the caller's contract, for each handle.
        unsafe {
            HandlesOpened {
                traffic: traffic.open(),
                held: held.open(),
                parity: parity.open(),
                stamp: *stamp,
                state: state.open(),
                tagged_held: tagged_held.open(),
                by_id: by_id.open(),
            }
        }
    }

    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        self.state.claims(claim);
    }
}

impl<'p> Handles<'p> {
    /// Resolves the counters and makes the handle of the state object.
    fn new<M>(cx: &CommitCx<'p, M>) -> Self
    where
        M: Module<Config = Config>,
    {
        let config = cx.config();
        Self {
            traffic: config.traffic.resolve(cx),
            held: config.held.resolve(cx),
            parity: config.parity.resolve(cx),
            stamp: config.word * 2,
            state: config.state.handle(cx),
            tagged_held: config.tagged_held.resolve(cx),
            by_id: config.by_id.resolve(cx),
        }
    }
}

/// Passes every packet and touches no handle: the floor of the harness under
/// every other figure.
struct PassOnly;

impl Module for PassOnly {
    const NAME: &'static str = "pass_only";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Passes the complete front without visiting individual packet descriptors.
struct PassAll;

impl Module for PassAll {
    const NAME: &'static str = "pass_all";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.pass_all();
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Reads the call's stable worker fields while dispatching every packet.
struct WorkerRead;

impl Module for WorkerRead {
    const NAME: &'static str = "worker_read";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| {
            core::hint::black_box((cx.worker(), cx.now()));
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Adds each packet to the traffic through the handle, opened before the
/// loop.
struct TrafficOpenedBefore;

impl Module for TrafficOpenedBefore {
    const NAME: &'static str = "traffic_opened_before";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, HandlesOpened { traffic, .. }, _) = cx.split();
        batch.dispatch(|packet| {
            traffic.add(Traffic::packet(packet.data().len() as u64));
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Adds each packet to the traffic through the handle, opened by a split per
/// packet.
struct TrafficSplitPerPacket;

impl Module for TrafficSplitPerPacket {
    const NAME: &'static str = "traffic_split_per_packet";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|packet| {
            cx.split().1.traffic.add(Traffic::packet(packet.data().len() as u64));
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Adds each packet to the traffic by value, which resolves the counter per
/// packet.
struct TrafficByValue;

impl Module for TrafficByValue {
    const NAME: &'static str = "traffic_by_value";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let traffic = &cx.config().traffic;
        batch.dispatch(|packet| {
            traffic.add(cx, Traffic::packet(packet.data().len() as u64));
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Adds each packet to the counter of the id its first byte selects through
/// the handle of the counters by id, opened before the loop.
struct ByIdOpenedBefore;

impl Module for ByIdOpenedBefore {
    const NAME: &'static str = "by_id_opened_before";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, HandlesOpened { by_id, .. }, _) = cx.split();
        batch.dispatch(|packet| {
            let id = packet.data().first().map_or(0, |&byte| u64::from(byte) % BY_ID);
            by_id.add(id, Traffic::packet(packet.data().len() as u64));
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Adds each packet to the counter of the id its first byte selects through
/// the handle of the counters by id, opened by a split per packet.
struct ByIdSplitPerPacket;

impl Module for ByIdSplitPerPacket {
    const NAME: &'static str = "by_id_split_per_packet";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|packet| {
            let id = packet.data().first().map_or(0, |&byte| u64::from(byte) % BY_ID);
            cx.split().1.by_id.add(id, Traffic::packet(packet.data().len() as u64));
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Counts each packet in the worker's slot through the handle, opened by a
/// split per packet.
struct SlotSplitPerPacket;

impl Module for SlotSplitPerPacket {
    const NAME: &'static str = "slot_split_per_packet";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| {
            *cx.split().1.state.slot += 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Counts each packet in the worker's slot through the handle, opened before
/// the loop.
struct SlotOpenedBefore;

impl Module for SlotOpenedBefore {
    const NAME: &'static str = "slot_opened_before";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, HandlesOpened { state, .. }, _) = cx.split();
        let slot = state.slot;
        batch.dispatch(|_| {
            *slot += 1;
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Counts each packet in the value of the worker's region its first byte
/// selects, through the handle, opened by a split per packet.
struct RegionSplitPerPacket;

impl Module for RegionSplitPerPacket {
    const NAME: &'static str = "region_split_per_packet";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|packet| {
            let region = cx.split().1.state.region;
            let idx = packet.data().first().map_or(0, |&byte| usize::from(byte) % LEN);
            if let Some(value) = region.get_mut(idx) {
                *value += 1;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// Counts each packet in the value of the worker's region its first byte
/// selects, through the handle, opened before the loop.
struct RegionOpenedBefore;

impl Module for RegionOpenedBefore {
    const NAME: &'static str = "region_opened_before";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, HandlesOpened { state, .. }, _) = cx.split();
        let region = state.region;
        batch.dispatch(|packet| {
            let idx = packet.data().first().map_or(0, |&byte| usize::from(byte) % LEN);
            if let Some(value) = region.get_mut(idx) {
                *value += 1;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

// The indices of the traffic of packets whose first byte is even and odd in
// the counter by parity.
const EVEN: usize = 0;
const ODD: usize = 1;

/// A module-shaped handler over counters of every kind and the worker's slot,
/// as the fixture plugin's module of the same name.
///
/// Per packet it counts one in the counter its first byte selects, and a
/// packet and its bytes in the traffic, in the side of the counter by parity
/// and in the tagged counter of that byte's parity and the counter of its id.
/// It adds 2 and 3 through its held handles, counts the packet in the worker's
/// slot and adds the new count to the running counter. It passes the packets
/// when the stamp is 14 and drops them otherwise. Its slot is the linked
/// object's, where the fixture's module has a per-worker field of its own.
struct Tally;

impl Module for Tally {
    const NAME: &'static str = "tally";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (
            config,
            HandlesOpened {
                held,
                parity,
                stamp,
                state,
                tagged_held,
                by_id,
                ..
            },
            cx,
        ) = cx.split();
        let slot = state.slot;
        let pass = stamp == 14;
        batch.dispatch(|packet| {
            if let Some(byte) = packet.data().first() {
                config.by_value[usize::from(byte % 3)].add(cx, 1);
                let side = if byte % 2 == 0 {
                    parity.at::<EVEN>()
                } else {
                    parity.at::<ODD>()
                };
                side.add(Traffic::packet(packet.data().len() as u64));
                config.by_parity[usize::from(byte % 2)].add(cx, Traffic::packet(packet.data().len() as u64));
                by_id.add(u64::from(*byte) % BY_ID, Traffic::packet(packet.data().len() as u64));
            }
            held.add(2);
            tagged_held.add(3);
            config.traffic.add(cx, Traffic::packet(packet.data().len() as u64));
            *slot += 1;
            config.running.add(cx, *slot);
            if pass { Verdict::Pass } else { Verdict::Drop }
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// A module-shaped handler over a linked object's per-worker state, as the
/// fixture plugin's module of the same name without its shared atomic slots.
///
/// Per packet it counts in the object's slot of the worker and adds the new
/// count to the seen counter, and adds one to every value of the worker's
/// region and their sum to the filled counter. It holds a packet of an even
/// first byte in the object's gauge of the worker and lets one go for a packet
/// of an odd first byte while the worker holds any. It passes every packet.
struct Stash;

impl Module for Stash {
    const NAME: &'static str = "stash";
    type Config = Config;
    type Prepared<'p> = Handles<'p>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (config, HandlesOpened { state, .. }, cx) = cx.split();
        let StateOpened { slot, region, gauge } = state;
        let seen = &config.seen;
        let filled = &config.filled;
        batch.dispatch(|packet| {
            *slot += 1;
            seen.add(cx, *slot);
            region.iter_mut().for_each(|value| *value = value.wrapping_add(1));
            filled.add(cx, region.iter().copied().fold(0, u64::wrapping_add));
            match packet.data().first() {
                Some(byte) if byte % 2 == 0 => gauge.add(1),
                Some(..) if gauge.get() != 0 => gauge.sub(1),
                _ => {}
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Handles<'p>, Refusal> {
        Ok(Handles::new(cx))
    }
}

/// State objects the slice figure links, one per packet of the batch.
const STATES: usize = BATCH;

/// Configuration of the slice figure: links to the state objects.
#[repr(C)]
struct SliceConfig {
    states: ShmBox<[ObjectLink<State>]>,
}

// SAFETY: a slice field, an offset and a count, which accept every bit
// pattern, with no padding and no drop.
unsafe impl ShmLayout for SliceConfig {}

/// Counts each packet in the worker's slot of the state object its first
/// byte selects, opened by index from a slice of links per packet: the entry,
/// the link table, the object's context and its prepared value.
struct GetMutPerPacket;

impl Module for GetMutPerPacket {
    const NAME: &'static str = "get_mut_per_packet";
    type Config = SliceConfig;
    type Prepared<'p> = ObjectSlice<'p, State>;

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, mut states, _) = cx.split();
        batch.dispatch(|packet| {
            let idx = packet.data().first().map_or(0, |&byte| usize::from(byte) % STATES);
            if let Some((_, state)) = states.get_mut(idx) {
                *state.slot += 1;
            }
            Verdict::Pass
        });
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<ObjectSlice<'p, State>, Refusal> {
        Ok(ObjectSlice::new(&cx.config().states, cx))
    }
}

/// Lays out a counter storage of counters of the given numbers of values, and
/// returns the storage's address.
///
/// The values of all the counters lie next to each other in one zeroed block.
fn storage(arena: &'static BlockArena, sizes: &[usize]) -> usize {
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let (storage, table, values) = (
        alloc(size_of::<bindings::counter_storage>()),
        alloc(sizes.len() * size_of::<RelPtr<u64>>()),
        alloc(sizes.iter().sum::<usize>() * size_of::<u64>()),
    );
    let mut value = values;
    for (id, size) in sizes.iter().enumerate() {
        let entry = table + id * size_of::<RelPtr<u64>>();
        // SAFETY: an entry of the table just allocated, one per counter. A
        // self-relative slot stores the offset to its target.
        unsafe { write(arena, entry, value as isize - entry as isize) };
        value += size * size_of::<u64>();
    }
    let field = storage + offset_of!(bindings::counter_storage, counter_value_handles);
    // SAFETY: a field of the storage just allocated.
    unsafe { write(arena, field, table as isize - field as isize) };
    storage
}

/// Lays out the state object as the one link of the module context, committed
/// for the worker every call runs on.
///
/// The object has zeroed slots and regions of all workers, and its gauge in a
/// counter storage of its own. Returns the object's slot block.
fn link_state(arena: &'static BlockArena, context: &mut bindings::module_ectx) -> usize {
    let root = arena.root();
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let (slot_block, region_table, object, object_ectx, object_prepared, links) = (
        alloc(PerWorker::<u64>::block_size(WORKERS).expect("slot block size")),
        alloc(WORKERS * size_of::<isize>()),
        alloc(size_of::<ObjectConfig<StateConfig>>()),
        alloc(size_of::<bindings::object_ectx>()),
        alloc(size_of::<StatePrepared<'static>>()),
        alloc(size_of::<bindings::module_object_link_ectx>()),
    );
    let region_blocks: [usize; WORKERS] =
        core::array::from_fn(|_| alloc(PerWorker::<[u64]>::region_block(LEN).expect("region block size")));
    let storage = storage(arena, &[Gauge::VALUES]);
    let body = object + ObjectConfig::<StateConfig>::BODY_OFFSET;
    let (workers, regions, gauge) = (
        body + offset_of!(StateConfig, workers),
        body + offset_of!(StateConfig, regions),
        body + offset_of!(StateConfig, gauge),
    );
    let object_context = bindings::object_ectx {
        abs_cp_object: root.ptr(object),
        abs_object_prepared: root.ptr(object_prepared),
        worker_idx: WORKER,
        ..Default::default()
    };
    let link = bindings::module_object_link_ectx {
        abs_object_ectx: root.ptr(object_ectx),
        ..Default::default()
    };
    // SAFETY: every write lands in a block just allocated for its value, and
    // the object's commit entry runs over the context laid out for it. A
    // self-relative slot stores the offset to its target.
    unsafe {
        write(
            arena,
            workers,
            [slot_block as isize - workers as isize, WORKERS as isize],
        );
        for (worker, block) in region_blocks.iter().enumerate() {
            let entry = region_table + worker * size_of::<isize>();
            write(arena, entry, *block as isize - entry as isize);
        }
        write(
            arena,
            regions,
            [region_table as isize - regions as isize, WORKERS as isize, LEN as isize],
        );
        write(arena, gauge, 0u64);
        write(arena, object_ectx, object_context);
        let field = object_ectx + offset_of!(bindings::object_ectx, counter_storage);
        write(arena, field, storage as isize - field as isize);
        commit_object::<State>(arena, object_ectx, object);
        write(arena, links, link);
    }
    // SAFETY: the object's commit entry wrote its prepared value, which
    // nothing borrows until a call opens it.
    let prepared = unsafe { &*root.ptr::<StatePrepared<'static>>(object_prepared) };
    assert_eq!(
        LEN,
        prepared.region.len(),
        "the layout gives the worker no region of all its values"
    );
    context.object_link_count = 1;
    context.abs_object_links = root.ptr(links);
    slot_block
}

/// Lays out `count` state objects, each as [`link_state`] lays out one, as the
/// links of the module context, in order, and returns their slot blocks.
fn link_states(arena: &'static BlockArena, context: &mut bindings::module_ectx, count: usize) -> Vec<usize> {
    let root = arena.root();
    let links = arena
        .alloc(count * size_of::<bindings::module_object_link_ectx>())
        .as_ptr()
        .addr();
    let mut blocks = Vec::with_capacity(count);
    for idx in 0..count {
        let mut own = bindings::module_ectx::default();
        blocks.push(link_state(arena, &mut own));
        // SAFETY: the one link the layout just wrote, and an entry of the
        // link table just allocated, one per object.
        unsafe {
            let link = root
                .ptr::<bindings::module_object_link_ectx>(own.abs_object_links.addr())
                .read();
            write(
                arena,
                links + idx * size_of::<bindings::module_object_link_ectx>(),
                link,
            );
        }
    }
    context.object_link_count = count as u64;
    context.abs_object_links = root.ptr(links);
    blocks
}

/// Lays out what the configuration names into the module context.
///
/// That is the module's counter storage, the storages of its tagged registries
/// and the state object.
fn lay_out(arena: &'static BlockArena, context: &mut bindings::module_ectx) {
    let root = arena.root();
    context.abs_counter_storage = root.ptr(storage(arena, &COUNTERS));
    let registries = REGISTRIES.map(|sizes| root.ptr::<bindings::counter_storage>(storage(arena, sizes)));
    let storages = arena.alloc(size_of_val(&registries)).as_ptr().addr();
    // SAFETY: the array of the registries' storages, just allocated.
    unsafe { write(arena, storages, registries) };
    context.runtime_counter_storage_count = registries.len() as u64;
    context.abs_runtime_counter_storages_base = root.ptr(storages);
    link_state(arena, context);
}

/// The committed context of a module over the layout every module here
/// shares, called on the worker the state object was committed for.
///
/// Panics when the words name counters by id the layout gives no registry
/// for, or when it gives the worker no slot or no region of all its values, so
/// that no figure is of a handler that skips a handle.
fn committed<M>() -> Ectx<M>
where
    M: Module<Config = Config, Prepared<'static> = Handles<'static>>,
{
    let by_id = offset_of!(Config, by_id) / size_of::<u64>();
    let (registry, count) = (WORDS[by_id] as usize, WORDS[by_id + 1]);
    assert_eq!(
        BY_ID, count,
        "the words name other counters by id than the handlers pick"
    );
    assert!(
        REGISTRIES
            .get(registry)
            .is_some_and(|sizes| count as usize <= sizes.len()),
        "the layout gives the counters by id no registry"
    );
    // SAFETY: the words form the configuration, whose counter ids are below
    // the counters the setup lays out in the module's storage and in its two
    // tagged registries, and whose link is the one the setup lays out. No
    // module redirects a packet.
    let mut ectx = unsafe { Ectx::<M>::on_worker(WORKER, &WORDS, |arena, _, context| lay_out(arena, context)) };
    ectx.set_time(1_234_567);
    ectx
}

/// The committed context of a module over a slice of links to `count` state
/// objects, called on the worker the objects were committed for, and the
/// objects' slot blocks.
fn sliced<M: Module<Config = SliceConfig>>(count: usize) -> (Ectx<M>, Vec<usize>) {
    let mut blocks = Vec::new();
    // SAFETY: the setup points the slice at the links of the state objects it
    // lays out, committed for the worker; the module redirects no packet.
    let ectx = unsafe {
        Ectx::<M>::on_worker(WORKER, &[0, 0], |arena, body, context| {
            let entries = arena.alloc(count * size_of::<u64>()).as_ptr().addr();
            for idx in 0..count {
                write(arena, entries + idx * size_of::<u64>(), idx as u64);
            }
            // A self-relative slice stores the offset to its elements.
            write(arena, body, [entries as isize - body as isize, count as isize]);
            blocks = link_states(arena, context, count);
        })
    };
    (ectx, blocks)
}

/// Opens a group of figures per packet.
fn per_packet<'c>(c: &'c mut Criterion, name: &str) -> BenchmarkGroup<'c, WallTime> {
    let mut group = c.benchmark_group(name);
    group.throughput(Throughput::Elements(BATCH as u64));
    group
}

/// Times only the handler calls, sharing one clock interval across several
/// independent input lists.
///
/// Each call consumes its list. Rebuild the links before starting the clock
/// and keep the context opaque so the entry stays an indirect call.
fn measure<M: Module>(group: &mut BenchmarkGroup<'_, WallTime>, mut ectx: Ectx<M>) {
    const CALLS: usize = 8;
    let mut packets = [(); CALLS].map(|_| numbered(BATCH));
    group.bench_function(M::NAME, |b| {
        b.iter_custom(|mut remaining| {
            let mut elapsed = Duration::ZERO;
            while remaining != 0 {
                let count = remaining.min(CALLS as u64);
                let mut inputs = packets.each_mut().map(|batch| Input::new(batch));
                let inputs = core::hint::black_box(&mut inputs[..count as usize]);
                let start = Instant::now();
                for input in inputs {
                    core::hint::black_box(&mut ectx).handle(input);
                }
                elapsed += start.elapsed();
                remaining -= count;
            }
            elapsed
        })
    });
}

fn handler<M>(group: &mut BenchmarkGroup<'_, WallTime>)
where
    M: Module<Config = Config, Prepared<'static> = Handles<'static>>,
{
    measure(group, committed::<M>());
}

fn harness(c: &mut Criterion) {
    let mut group = per_packet(c, "harness");
    handler::<PassOnly>(&mut group);
    handler::<PassAll>(&mut group);
    handler::<WorkerRead>(&mut group);
    group.finish();
}

fn counters(c: &mut Criterion) {
    let mut group = per_packet(c, "counter");
    handler::<TrafficOpenedBefore>(&mut group);
    handler::<TrafficSplitPerPacket>(&mut group);
    handler::<TrafficByValue>(&mut group);
    handler::<ByIdOpenedBefore>(&mut group);
    handler::<ByIdSplitPerPacket>(&mut group);
    group.finish();
}

fn per_worker(c: &mut Criterion) {
    let mut group = per_packet(c, "per_worker");
    handler::<SlotSplitPerPacket>(&mut group);
    handler::<SlotOpenedBefore>(&mut group);
    handler::<RegionSplitPerPacket>(&mut group);
    handler::<RegionOpenedBefore>(&mut group);
    group.finish();
}

fn modules(c: &mut Criterion) {
    let mut group = per_packet(c, "module");
    handler::<Tally>(&mut group);
    handler::<Stash>(&mut group);
    group.finish();
}

fn objects(c: &mut Criterion) {
    let mut group = per_packet(c, "objects");
    let (mut ectx, blocks) = sliced::<GetMutPerPacket>(STATES);
    ectx.run(&mut numbered(BATCH));
    // SAFETY: each slot lies in its object's block, written by a handler
    // that has returned.
    let counted = blocks.iter().map(|&block| unsafe {
        ectx.arena
            .root()
            .ptr::<u64>(PerWorker::<u64>::first_slot(block) + WORKER as usize * PerWorker::<u64>::STRIDE)
            .read()
    });
    assert!(
        counted.into_iter().all(|seen| seen == 1),
        "a packet of the batch counted in no object or in another's"
    );
    measure(&mut group, ectx);
    group.finish();
}

/// Claims of the figures of the check's algorithm over a list of blocks, as
/// many as a prepared value over 2048 objects of four claims each lends.
const CLAIMS: usize = 8192;

/// State objects of the figure of the check over a real slice, three claims
/// each: past the buffer of 512 claims, within the bench's arena.
const SLICED: usize = 256;

/// A value that claims the blocks, start and size, in their order.
struct Claims(Vec<(usize, usize)>);

// SAFETY: a bench value opens to nothing and lends nothing it does not
// report.
unsafe impl Open for Claims {
    type Opened<'a> = ();

    unsafe fn open(&mut self) {}

    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        let Self(blocks) = self;
        blocks.iter().for_each(|&(start, len)| claim(start, len));
    }
}

/// The check's algorithm over a list of [`CLAIMS`] disjoint blocks of 64
/// bytes in a scattered order, which it walks to the end, with buffers of 512
/// and 1024 claims; and the commit's check of a slice of [`SLICED`] state
/// objects, walking each object's prepared value.
fn commit(c: &mut Criterion) {
    let mut group = c.benchmark_group("commit");
    group.throughput(Throughput::Elements(CLAIMS as u64));
    // An odd step visits every block of the power-of-two count once.
    let claims = Claims(
        (0..CLAIMS)
            .map(|idx| (0x10_0000 + idx * 5003 % CLAIMS * 128, 64))
            .collect(),
    );
    assert!(
        check_claims_with::<512>(&claims).is_ok() && check_claims_with::<1024>(&claims).is_ok(),
        "the check refuses disjoint claims"
    );
    group.bench_function("check_claims_vec_8192_k512", |b| {
        b.iter(|| check_claims_with::<512>(core::hint::black_box(&claims)))
    });
    group.bench_function("check_claims_vec_8192_k1024", |b| {
        b.iter(|| check_claims_with::<1024>(core::hint::black_box(&claims)))
    });

    let (ectx, _) = sliced::<GetMutPerPacket>(SLICED);
    let slice = ectx.prepared();
    let mut count = 0;
    slice.claims(&mut |_, _| count += 1);
    assert_eq!(3 * SLICED, count, "a state object claims other than three blocks");
    assert!(check_claims_with::<512>(slice).is_ok(), "the check refuses the slice");
    group.throughput(Throughput::Elements(count as u64));
    group.bench_function("check_claims_slice_256_states_k512", |b| {
        b.iter(|| check_claims_with::<512>(core::hint::black_box(slice)))
    });
    group.finish();
}

/// Rounds of a second of warm-up and three of measurement per figure, with a
/// change within 2% taken as noise.
///
/// The verdict of one run against a saved baseline is a hint only: one build
/// moves by more than 2% between its own runs, so a comparison follows the
/// method the bench's doc gives.
fn config() -> Criterion {
    Criterion::default()
        .warm_up_time(Duration::from_secs(1))
        .measurement_time(Duration::from_secs(3))
        .noise_threshold(0.02)
}

criterion_group! {
    name = benches;
    config = config();
    targets = harness, counters, per_worker, modules, objects, commit
}
criterion_main!(benches);
