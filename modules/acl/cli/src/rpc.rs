//! Conversion between CLI documents and the ACL service's FlatBuffers.

use core::net::{Ipv4Addr, Ipv6Addr};
use std::collections::HashMap;

use flatbuffers::{FlatBufferBuilder, Vector, WIPOffset};
use netip::{Ipv4Network, Ipv6Network};
use serde::{Serialize, Serializer, ser::SerializeStruct};
use ync::rpc::FlatRequest;

use crate::{
    config::{ACLConfig, Action, Device, Fragment, Icmp, IcmpTypes, Network, Rule, Span, Tcp, Transport, Udp},
    fb, filter,
    metric_wire::modules::acl::controlplane::aclfb::v_1 as rules,
    net,
};

pub fn metrics_rules(cmd: &crate::args::MetricsRulesCmd) -> FlatRequest<rules::GetMetricsRulesRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let mut selector = |value: &Option<String>| value.as_deref().map(|value| builder.create_string(value));
    let args = rules::GetMetricsRulesRequestArgs {
        config: selector(&cmd.config_name),
        device: selector(&cmd.device),
        pipeline: selector(&cmd.pipeline),
        function: selector(&cmd.function),
        chain: selector(&cmd.chain),
    };
    let root = rules::GetMetricsRulesRequest::create(&mut builder, &args);
    FlatRequest::finish(builder, root)
}

pub fn list() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
}

pub fn show(name: &str) -> FlatRequest<fb::ShowConfigRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let name = builder.create_string(name);
    let root = fb::ShowConfigRequest::create(&mut builder, &fb::ShowConfigRequestArgs { name: Some(name) });
    FlatRequest::finish(builder, root)
}

pub fn delete(name: &str) -> FlatRequest<fb::DeleteConfigRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let name = builder.create_string(name);
    let root = fb::DeleteConfigRequest::create(&mut builder, &fb::DeleteConfigRequestArgs { name: Some(name) });
    FlatRequest::finish(builder, root)
}

pub fn counters(name: &str) -> FlatRequest<fb::GetRulesCountersRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let name = builder.create_string(name);
    let root = fb::GetRulesCountersRequest::create(&mut builder, &fb::GetRulesCountersRequestArgs { name: Some(name) });
    FlatRequest::finish(builder, root)
}

pub fn update(config: &ACLConfig, map4: &str, map6: &str) -> FlatRequest<fb::UpdateConfigRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let mut networks = Networks::default();
    let rules: Vec<_> = config
        .rules
        .iter()
        .map(|rule| networks.write_rule(&mut builder, rule))
        .collect();
    let args = fb::UpdateConfigRequestArgs {
        name: Some(builder.create_string(&config.name)),
        rules: Some(builder.create_vector(&rules)),
        fwtable_name_v4: Some(builder.create_string(map4)),
        fwtable_name_v6: Some(builder.create_string(map6)),
    };
    let root = fb::UpdateConfigRequest::create(&mut builder, &args);
    FlatRequest::finish(builder, root)
}

// Both sides of every rule share complete ordered lists. Keys borrow the
// input document only while writing this one buffer.
#[derive(Default)]
struct Networks<'a> {
    ipv4: HashMap<&'a [Network<Ipv4Network>], WIPOffset<Vector<'static, net::IPv4Network>>>,
    ipv6: HashMap<&'a [Network<Ipv6Network>], WIPOffset<Vector<'static, net::IPv6Network>>>,
}

impl<'a> Networks<'a> {
    fn write_rule(&mut self, builder: &mut FlatBufferBuilder<'static>, rule: &'a Rule) -> WIPOffset<fb::Rule<'static>> {
        let devices = (!rule.devices.is_empty()).then(|| {
            let offsets: Vec<_> = rule
                .devices
                .iter()
                .map(|device| {
                    let name = builder.create_shared_string(&device.name);
                    filter::Device::create(builder, &filter::DeviceArgs { name: Some(name) })
                })
                .collect();
            builder.create_vector(&offsets)
        });
        let transports = (!rule.transports.is_empty()).then(|| {
            let offsets: Vec<_> = rule.transports.iter().map(|value| value.write(builder)).collect();
            builder.create_vector(&offsets)
        });
        let fragment = rule
            .fragment
            .as_ref()
            .map(|value| filter::Fragment::new(filter::FragmentKind(value.kind)));
        let args = fb::RuleArgs {
            actions: (!rule.actions.is_empty()).then(|| {
                builder.create_vector_from_iter(rule.actions.iter().map(|action| fb::Action::new(action.kind)))
            }),
            counter: (!rule.counter.is_empty()).then(|| builder.create_string(&rule.counter)),
            devices,
            sources4: self.ipv4(builder, &rule.sources4),
            sources6: self.ipv6(builder, &rule.sources6),
            destinations4: self.ipv4(builder, &rule.destinations4),
            destinations6: self.ipv6(builder, &rule.destinations6),
            proto_ranges: (!rule.proto_ranges.is_empty()).then(|| {
                builder.create_vector_from_iter(
                    rule.proto_ranges
                        .iter()
                        .map(|range| filter::ProtoRange::new(range.from, range.to)),
                )
            }),
            transports,
            src_port_ranges: ports(builder, &rule.src_port_ranges),
            dst_port_ranges: ports(builder, &rule.dst_port_ranges),
            fragment: fragment.as_ref(),
            kind: rule.kind,
        };
        fb::Rule::create(builder, &args)
    }

    fn ipv4(
        &mut self,
        builder: &mut FlatBufferBuilder<'static>,
        values: &'a [Network<Ipv4Network>],
    ) -> Option<WIPOffset<Vector<'static, net::IPv4Network>>> {
        (!values.is_empty()).then(|| {
            *self.ipv4.entry(values).or_insert_with(|| {
                builder.create_vector_from_iter(values.iter().map(|Network(n)| {
                    net::IPv4Network::new(
                        &net::IPv4Address::new(n.addr().to_bits()),
                        &net::IPv4Address::new(n.mask().to_bits()),
                    )
                }))
            })
        })
    }

    fn ipv6(
        &mut self,
        builder: &mut FlatBufferBuilder<'static>,
        values: &'a [Network<Ipv6Network>],
    ) -> Option<WIPOffset<Vector<'static, net::IPv6Network>>> {
        (!values.is_empty()).then(|| {
            *self.ipv6.entry(values).or_insert_with(|| {
                builder.create_vector_from_iter(
                    values
                        .iter()
                        .map(|Network(n)| net::IPv6Network::new(&n.addr().into(), &n.mask().into())),
                )
            })
        })
    }
}

impl From<Ipv6Addr> for net::IPv6Address {
    fn from(value: Ipv6Addr) -> Self {
        let bits = value.to_bits();
        Self::new((bits >> 64) as u64, bits as u64)
    }
}

impl From<&net::IPv6Address> for Ipv6Addr {
    fn from(value: &net::IPv6Address) -> Self {
        Self::from_bits(u128::from(value.hi()) << 64 | u128::from(value.lo()))
    }
}

fn ports(
    builder: &mut FlatBufferBuilder<'static>,
    ranges: &[Span],
) -> Option<WIPOffset<Vector<'static, filter::PortRange>>> {
    (!ranges.is_empty()).then(|| {
        builder.create_vector_from_iter(ranges.iter().map(|range| filter::PortRange::new(range.from, range.to)))
    })
}

impl Transport {
    fn write(&self, builder: &mut FlatBufferBuilder<'static>) -> WIPOffset<fb::Transport<'static>> {
        let (protocol_type, protocol) = match self {
            Self::Tcp { tcp } => {
                let args = fb::TcpArgs {
                    fin: tcp.fin,
                    syn: tcp.syn,
                    rst: tcp.rst,
                    psh: tcp.psh,
                    ack: tcp.ack,
                    urg: tcp.urg,
                    ece: tcp.ece,
                    cwr: tcp.cwr,
                };
                (fb::Protocol::Tcp, fb::Tcp::create(builder, &args).as_union_value())
            }
            Self::Udp { .. } => (
                fb::Protocol::Udp,
                fb::Udp::create(builder, &fb::UdpArgs {}).as_union_value(),
            ),
            Self::Icmp { icmp } | Self::Icmpv6 { icmpv6: icmp } => {
                let types = icmp.types.as_ref().map(|types| {
                    let values = builder.create_vector(&types.values);
                    fb::IcmpTypes::create(builder, &fb::IcmpTypesArgs { values: Some(values) })
                });
                let tag = if matches!(self, Self::Icmp { .. }) {
                    fb::Protocol::Icmp
                } else {
                    fb::Protocol::Icmpv6
                };
                (tag, fb::Icmp::create(builder, &fb::IcmpArgs { types }).as_union_value())
            }
        };
        fb::Transport::create(
            builder,
            &fb::TransportArgs {
                protocol_type,
                protocol: Some(protocol),
            },
        )
    }
}

impl Serialize for fb::ShowConfigResponse<'_> {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        let mut config = serializer.serialize_struct("ACLConfig", 4)?;
        config.serialize_field("name", self.name().unwrap_or_default())?;
        config.serialize_field("rules", &self.rules().unwrap_or_default())?;
        config.serialize_field("fwtable_name_v4", self.fwtable_name_v4().unwrap_or_default())?;
        config.serialize_field("fwtable_name_v6", self.fwtable_name_v6().unwrap_or_default())?;
        config.end()
    }
}

impl Serialize for fb::Rule<'_> {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        Rule::from(*self).serialize(serializer)
    }
}

impl From<fb::Rule<'_>> for Rule {
    fn from(rule: fb::Rule<'_>) -> Self {
        Self {
            actions: rule
                .actions()
                .unwrap_or_default()
                .iter()
                .map(|action| Action { kind: action.kind() })
                .collect(),
            counter: rule.counter().unwrap_or_default().to_owned(),
            devices: rule
                .devices()
                .unwrap_or_default()
                .iter()
                .map(|d| Device {
                    name: d.name().unwrap_or_default().to_owned(),
                })
                .collect(),
            sources4: rule.sources4().unwrap_or_default().iter().map(Network::from).collect(),
            sources6: rule.sources6().unwrap_or_default().iter().map(Network::from).collect(),
            destinations4: rule
                .destinations4()
                .unwrap_or_default()
                .iter()
                .map(Network::from)
                .collect(),
            destinations6: rule
                .destinations6()
                .unwrap_or_default()
                .iter()
                .map(Network::from)
                .collect(),
            proto_ranges: rule
                .proto_ranges()
                .unwrap_or_default()
                .iter()
                .map(|r| Span { from: r.from(), to: r.to() })
                .collect(),
            transports: rule
                .transports()
                .unwrap_or_default()
                .iter()
                .map(Transport::from)
                .collect(),
            src_port_ranges: rule
                .src_port_ranges()
                .unwrap_or_default()
                .iter()
                .map(Span::from)
                .collect(),
            dst_port_ranges: rule
                .dst_port_ranges()
                .unwrap_or_default()
                .iter()
                .map(Span::from)
                .collect(),
            fragment: rule.fragment().map(|f| Fragment { kind: f.kind().0 }),
            kind: rule.kind(),
        }
    }
}

impl From<&filter::PortRange> for Span {
    fn from(value: &filter::PortRange) -> Self {
        Self { from: value.from(), to: value.to() }
    }
}

impl From<&net::IPv4Network> for Network<Ipv4Network> {
    fn from(value: &net::IPv4Network) -> Self {
        Self(Ipv4Network::new(
            Ipv4Addr::from_bits(value.addr().addr()),
            Ipv4Addr::from_bits(value.mask().addr()),
        ))
    }
}

impl From<&net::IPv6Network> for Network<Ipv6Network> {
    fn from(value: &net::IPv6Network) -> Self {
        Self(Ipv6Network::new(value.addr().into(), value.mask().into()))
    }
}

impl From<fb::Transport<'_>> for Transport {
    fn from(value: fb::Transport<'_>) -> Self {
        if let Some(tcp) = value.protocol_as_tcp() {
            return Self::Tcp {
                tcp: Tcp {
                    fin: tcp.fin(),
                    syn: tcp.syn(),
                    rst: tcp.rst(),
                    psh: tcp.psh(),
                    ack: tcp.ack(),
                    urg: tcp.urg(),
                    ece: tcp.ece(),
                    cwr: tcp.cwr(),
                },
            };
        }
        if value.protocol_as_udp().is_some() {
            return Self::Udp { udp: Udp {} };
        }
        if let Some(icmp) = value.protocol_as_icmp() {
            return Self::Icmp { icmp: icmp.into() };
        }
        let icmp = value
            .protocol_as_icmpv_6()
            .expect("the codec verifies the required protocol union");
        Self::Icmpv6 { icmpv6: icmp.into() }
    }
}

impl From<fb::Icmp<'_>> for Icmp {
    fn from(value: fb::Icmp<'_>) -> Self {
        Self {
            types: value.types().map(|types| IcmpTypes {
                values: types.values().unwrap_or_default().iter().collect(),
            }),
        }
    }
}

#[cfg(test)]
mod tests {
    use core::assert_matches;

    use serde_json::json;
    use tonic::Request;
    use ync::rpc::{Decode, Encode, FlatResponse};

    use super::*;

    // A million entries plus the root exceed the library's fixed table limit.
    // Reusing the rule keeps the fixture small while exercising every offset.
    #[test]
    fn test_show_decodes_a_million_rules() {
        let mut builder = FlatBufferBuilder::new();
        let rule = fb::Rule::create(
            &mut builder,
            &fb::RuleArgs {
                kind: fb::RuleKind::L2,
                ..Default::default()
            },
        );
        let rules = builder.create_vector_from_iter(core::iter::repeat_n(rule, 1_000_000));
        let name = builder.create_string("edge");
        let root = fb::ShowConfigResponse::create(
            &mut builder,
            &fb::ShowConfigResponseArgs {
                name: Some(name),
                rules: Some(rules),
                ..Default::default()
            },
        );
        builder.finish_minimal(root);
        let data = builder.finished_data().to_vec();
        let response = FlatResponse::<fb::ShowConfigResponse<'static>>::decode_message(data.into()).unwrap();
        assert_eq!(1_000_000, response.root().rules().unwrap().len());
    }

    #[test]
    fn test_rule_counter_json_preserves_position_defaults_and_full_width_totals() {
        let mut builder = FlatBufferBuilder::new();
        let config = builder.create_string("edge");
        let counter = builder.create_string("accepted");
        let entry = fb::RuleCounter::create(
            &mut builder,
            &fb::RuleCounterArgs {
                config: Some(config),
                counter: Some(counter),
                packets: u64::MAX,
                bytes: 1 << 60,
                ..Default::default()
            },
        );
        let counters = builder.create_vector(&[entry]);
        let response = fb::GetRulesCountersResponse::create(
            &mut builder,
            &fb::GetRulesCountersResponseArgs { counters: Some(counters) },
        );
        builder.finish_minimal(response);
        let response = flatbuffers::root::<fb::GetRulesCountersResponse<'_>>(builder.finished_data()).unwrap();

        assert_eq!(
            json!([{
                "config": "edge", "device": "", "pipeline": "", "function": "", "chain": "",
                "counter": "accepted", "packets": u64::MAX, "bytes": 1u64 << 60,
            }]),
            serde_json::to_value(response.counters().unwrap()).unwrap(),
        );
    }

    #[test]
    fn test_update_round_trips_as_show_with_shared_network_lists() {
        let config: ACLConfig = serde_yaml::from_str(
            r#"
name: edge
rules:
  - kind: RULE_KIND_L4
    actions: [{kind: ACTION_KIND_COUNT}, {kind: ACTION_KIND_PASS}]
    counter: edge-http
    devices: [{name: port0}]
    sources4: [192.0.2.0/24, 198.51.100.0/24, 192.0.2.0/24]
    sources6: ["f001:db8:0:0:abcd::/ffff:ffff:0:0:ffff::"]
    destinations4: [0.0.0.0/0]
    destinations6: ["::/0"]
    transports:
      - tcp: {fin: false, syn: true, ack: false, cwr: true}
      - udp: {}
      - icmp: {types: {values: []}}
      - icmpv6: {}
    src_port_ranges: [{from: 0, to: 65535}]
    dst_port_ranges: [{from: 443, to: 443}]
  - kind: RULE_KIND_L3
    actions: [{kind: ACTION_KIND_DENY}]
    sources4: [192.0.2.0/24, 198.51.100.0/24]
    destinations4: [192.0.2.0/24, 198.51.100.0/24, 192.0.2.0/24]
    destinations6: ["f001:db8:0:0:abcd::/ffff:ffff:0:0:ffff::"]
    fragment: {kind: 0}
    proto_ranges: [{from: 6, to: 17}]
"#,
        )
        .unwrap();
        let data = FlatRequest::encode_request(Request::new(update(&config, "four", "six"))).into_inner();
        let response = flatbuffers::root::<fb::ShowConfigResponse>(&data).unwrap();
        let rules = response.rules().unwrap();
        let first = rules.get(0);
        let second = rules.get(1);
        assert_eq!(
            first.sources4().unwrap().bytes().as_ptr(),
            second.destinations4().unwrap().bytes().as_ptr()
        );
        assert_eq!(
            first.sources6().unwrap().bytes().as_ptr(),
            second.destinations6().unwrap().bytes().as_ptr()
        );
        assert_ne!(
            first.sources4().unwrap().bytes().as_ptr(),
            second.sources4().unwrap().bytes().as_ptr()
        );
        let shown: ACLConfig = serde_json::from_value(serde_json::to_value(response).unwrap()).unwrap();
        assert_eq!(config.name, shown.name);
        assert_eq!(config.rules, shown.rules);
        assert_eq!(Some("four"), shown.fwtable_name_v4.as_deref());
        assert_eq!(Some("six"), shown.fwtable_name_v6.as_deref());
    }

    #[test]
    fn test_update_rejects_missing_or_undeclared_action_instead_of_passing() {
        for action in ["{}", "{kind: null}", "{kind: 0}", "{kind: unknown}"] {
            let input = format!("rules: [{{kind: RULE_KIND_L2, actions: [{action}]}}]");
            assert_matches!(serde_yaml::from_str::<ACLConfig>(&input), Err(_));
        }
    }
}
