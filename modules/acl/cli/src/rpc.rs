//! Conversion between CLI documents and the ACL service's FlatBuffers.

use core::net::{Ipv4Addr, Ipv6Addr};
use std::collections::HashMap;

use flatbuffers::{FlatBufferBuilder, Vector, WIPOffset};
use netip::{Ipv4Network, Ipv6Network};
use serde::Serialize;
use ync::{metrics, rpc::FlatRequest};

use crate::{
    config::{ACLConfig, Action, Device, Fragment, Icmp, IcmpTypes, Network, Rule, Span, Tcp, Transport, Udp},
    fb, filter,
    metric_wire::{common::metricsfb::v_1 as metric, modules::acl::controlplane::aclfb::v_1 as rules},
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

pub fn rule_metric(series: metric::Metric<'_>) -> Result<metrics::Metric<'_>, tonic::Status> {
    let counter = series
        .value_as_counter()
        .ok_or_else(|| tonic::Status::internal("expected a rule counter"))?;
    Ok(metrics::Metric {
        name: series.name().unwrap_or_default(),
        labels: series
            .labels()
            .unwrap_or_default()
            .iter()
            .map(|label| metrics::Label {
                name: label.name().unwrap_or_default(),
                value: label.value().unwrap_or_default(),
            })
            .collect(),
        value: metrics::Value::Counter(counter.value()),
    })
}

pub fn list() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
}

pub fn names(response: fb::ListConfigsResponse<'_>) -> Vec<String> {
    response
        .configs()
        .unwrap_or_default()
        .iter()
        .map(str::to_owned)
        .collect()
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

impl From<fb::ShowConfigResponse<'_>> for ACLConfig {
    fn from(response: fb::ShowConfigResponse<'_>) -> Self {
        Self {
            name: response.name().unwrap_or_default().to_owned(),
            rules: response.rules().unwrap_or_default().iter().map(Rule::from).collect(),
            fwtable_name_v4: Some(response.fwtable_name_v4().unwrap_or_default().to_owned()),
            fwtable_name_v6: Some(response.fwtable_name_v6().unwrap_or_default().to_owned()),
        }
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

#[derive(Serialize)]
pub struct RuleCounter<'a> {
    pub config: &'a str,
    pub device: &'a str,
    pub pipeline: &'a str,
    pub function: &'a str,
    pub chain: &'a str,
    pub counter: &'a str,
    pub packets: u64,
    pub bytes: u64,
}

pub fn read_counters(response: fb::GetRulesCountersResponse<'_>) -> Vec<RuleCounter<'_>> {
    response
        .counters()
        .unwrap_or_default()
        .iter()
        .map(|entry| RuleCounter {
            config: entry.config().unwrap_or_default(),
            device: entry.device().unwrap_or_default(),
            pipeline: entry.pipeline().unwrap_or_default(),
            function: entry.function().unwrap_or_default(),
            chain: entry.chain().unwrap_or_default(),
            counter: entry.counter().unwrap_or_default(),
            packets: entry.packets(),
            bytes: entry.bytes(),
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use core::assert_matches;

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
        let shown = ACLConfig::from(response);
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
