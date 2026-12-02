//! A module on the prepared-value API: the configuration the control plane
//! builds, the prepared value a prepare step makes from it once per worker
//! context, and the handler, whose call opens that value.
//!
//! The limiter passes IPv4 packets to the configured networks, up to a budget
//! per worker, and drops the rest; it counts both. A session object, which
//! outlives configuration updates, keeps each network's last use per worker
//! and counts the sessions that start after an idle time to live.

#![no_std]
#![forbid(unsafe_code)]

use core::net::Ipv4Addr;

use yanet_sdk::{
    Batch, CommitCx, Counter, CounterRef, Cx, Module, Object, ObjectCommitCx, ObjectCounter, ObjectLink, ObjectRef,
    Open, PerWorker, PerWorkerSlice, ShmLayout, ShmSlice, Traffic, Verdict, WorkerSlice, WorkerSlot,
};

/// A destination network, as the control plane writes it.
#[derive(ShmLayout)]
#[repr(C)]
pub struct Network {
    /// The network's address.
    pub address: [u8; 4],
    /// The network's mask; all zeros matches every address.
    pub mask: [u8; 4],
}

impl Network {
    /// Whether the address lies in the network.
    fn contains(&self, address: Ipv4Addr) -> bool {
        let mask = u32::from_be_bytes(self.mask);
        u32::from(address) & mask == u32::from_be_bytes(self.address) & mask
    }
}

/// The session object's configuration.
#[derive(ShmLayout)]
#[repr(C)]
pub struct SessionsConfig {
    /// Nanoseconds a network stays in one session without use.
    pub ttl: u64,
    /// Each worker's time of last use, per network.
    pub last_used: PerWorkerSlice<u64>,
    /// Sessions started.
    pub started: ObjectCounter,
}

/// What the session object prepares for a worker: its time to live, the
/// worker's times of last use and its counter.
#[derive(Open)]
pub struct Sessions<'p> {
    ttl: u64,
    #[rw]
    last_used: WorkerSlice<'p, u64>,
    #[rw]
    started: CounterRef<'p>,
}

impl SessionsOpened<'_, '_> {
    /// Marks the network used at the time, counting a new session when it was
    /// idle past the time to live.
    fn touch(&mut self, network: usize, now: u64) {
        let Some(last_used) = self.last_used.get_mut(network) else {
            return;
        };
        if now.saturating_sub(*last_used) > *self.ttl {
            self.started.add(1);
        }
        *last_used = now;
    }
}

/// State kept across configuration updates.
pub struct SessionTable;

impl Object for SessionTable {
    const TYPE: &'static str = "limiter_sessions";
    type Config = SessionsConfig;
    type Prepared<'p> = Sessions<'p>;

    fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Sessions<'p> {
        let config = cx.config();
        Sessions {
            ttl: config.ttl,
            last_used: config.last_used.handle(cx),
            started: config.started.resolve(cx),
        }
    }
}

/// The module's configuration, as the control plane builds it.
#[derive(ShmLayout)]
#[repr(C)]
pub struct Config {
    /// Networks packets may go to.
    pub networks: ShmSlice<Network>,
    /// Packets each worker passes.
    pub budget: u64,
    /// Packets each worker has passed.
    pub used: PerWorker<u64>,
    /// Packets and bytes passed.
    pub passed: Counter<Traffic>,
    /// Packets dropped.
    pub dropped: Counter,
    /// The session object.
    pub sessions: ObjectLink<SessionTable>,
}

/// What the prepare step makes for a worker: a value and a reference from the
/// configuration, and the handles of the worker's state, counters and linked
/// object, which the handler's call opens.
#[derive(Open)]
pub struct Limits<'p> {
    networks: &'p [Network],
    budget: u64,
    #[rw]
    used: WorkerSlot<'p, u64>,
    #[rw]
    passed: CounterRef<'p, Traffic>,
    #[rw]
    dropped: CounterRef<'p>,
    #[rw]
    sessions: ObjectRef<'p, SessionTable>,
}

impl LimitsOpened<'_, '_> {
    /// The verdict on a packet to the address at the time, counted.
    fn pass(&mut self, address: Option<Ipv4Addr>, len: u64, now: u64) -> bool {
        let network = address.and_then(|address| self.networks.iter().position(|network| network.contains(address)));
        let Some(network) = network.filter(|_| *self.used < *self.budget) else {
            self.dropped.add(1);
            return false;
        };
        *self.used += 1;
        self.sessions.touch(network, now);
        self.passed.add(Traffic::packet(len));
        true
    }
}

/// Passes IPv4 packets to the configured networks within the worker's budget.
pub struct Limiter;

impl Module for Limiter {
    const NAME: &'static str = "limiter";
    type Config = Config;
    type Prepared<'p> = Limits<'p>;

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Limits<'p> {
        let config = cx.config();
        Limits {
            networks: config.networks.as_slice(cx),
            budget: config.budget,
            used: config.used.handle(cx),
            passed: config.passed.resolve(cx),
            dropped: config.dropped.resolve(cx),
            sessions: config.sessions.handle(cx),
        }
    }

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let (_, mut limits, cx) = cx.split();
        let now = cx.now();
        batch.dispatch(|packet| {
            let address = destination(packet.network_type(), packet.network_offset(), packet.data());
            if limits.pass(address, packet.data().len() as u64, now) {
                Verdict::Pass
            } else {
                Verdict::Drop
            }
        });
    }
}

/// The destination address of an IPv4 packet.
fn destination(network_type: u16, network_offset: u16, frame: &[u8]) -> Option<Ipv4Addr> {
    if network_type != 0x0800 {
        return None;
    }
    let at = usize::from(network_offset) + 16;
    let address: &[u8; 4] = frame.get(at..)?.first_chunk()?;
    Some(Ipv4Addr::from(*address))
}
