//! A module that assigns each packet to the first rule it matches, by its
//! networks, its protocol and its destination port: the classify bindings
//! wired through as a module composes them.
//!
//! Each family composes its own classifier tree over the rules of the
//! family: the source and the destination networks join, the protocol and the
//! port join, and the two joints meet in the rule table. The rules of any
//! family, which have no networks, compose apart: the protocol and the port
//! join and are decoded into a rule map, and a packet takes the earlier of the
//! rules of both trees.

use yanet_sdk::{
    Batch, CommitCx, Counter, Cx, Decode, IpHeader, Join, LineAttr, Module, Net4Attr, Net6Attr, PortAttr, Refusal,
    Rules, ShmBox, ShmLayout, Traffic, Verdict, results_min,
};

/// The protocol and the destination port of a packet, joined.
pub type Transport = Join<LineAttr, PortAttr>;

/// The classifier of the IPv4 rules: the source and the destination
/// networks joined, against the transport.
pub type Assign4 = Rules<Join<Net4Attr, Net4Attr>, Transport>;

/// The classifier of the IPv6 rules, shaped as the IPv4 one.
pub type Assign6 = Rules<Join<Net6Attr, Net6Attr>, Transport>;

/// The classifier of the rules of any family, by protocol and port only.
pub type AssignAny = Decode<Transport>;

/// What a rule does with the packets it is the first match of: passes them
/// when `pass` is not zero, drops them otherwise, and counts them.
#[derive(ShmLayout)]
#[repr(C)]
pub struct Action {
    pub pass: u64,
    pub counter: Counter<Traffic>,
}

/// The configuration of [`Assign`]: a classifier per family, one of the rules
/// of any family and an action per rule, by the rule's index.
#[derive(ShmLayout)]
#[repr(C)]
pub struct AssignConfig {
    pub v4: ShmBox<Assign4>,
    pub v6: ShmBox<Assign6>,
    pub any: ShmBox<AssignAny>,
    pub actions: ShmBox<[Action]>,
}

/// Passes or drops each IP packet by the action of the first rule it
/// matches, and drops a packet no rule matches and one that is not IP.
///
/// A packet without a usable transport header, a fragment after the first
/// among them, classifies as of port zero.
pub struct Assign;

impl Module for Assign {
    const NAME: &'static str = "assign";
    type Config = AssignConfig;
    type Prepared<'p> = ();

    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        let config = cx.config();
        let actions = config.actions.resolve(cx);
        batch.dispatch(|packet| {
            let port = packet.ports().map_or(0, |p| p.dst_port());
            let transport = (packet.transport_protocol(), port);
            let family = match packet.ip_header() {
                Some(IpHeader::V4(header)) => {
                    let addresses = (*header.src_octets(), *header.dst_octets());
                    config.v4.resolve(cx).lookup(cx, (addresses, transport))
                }
                Some(IpHeader::V6(header)) => {
                    let addresses = (*header.src_octets(), *header.dst_octets());
                    config.v6.resolve(cx).lookup(cx, (addresses, transport))
                }
                None => return Verdict::Drop,
            };
            let mut rule = [family];
            results_min(&mut rule, &[config.any.resolve(cx).lookup(cx, transport)]);
            let [rule] = rule;
            let Some(action) = rule.index().and_then(|rule| actions.get(rule)) else {
                return Verdict::Drop;
            };
            action.counter.add(cx, Traffic::packet(packet.data().len() as u64));
            if action.pass != 0 { Verdict::Pass } else { Verdict::Drop }
        });
    }

    fn prepare(_: &CommitCx<'_, Self>) -> Result<(), Refusal> {
        Ok(())
    }
}
