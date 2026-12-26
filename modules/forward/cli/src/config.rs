//! Build ordered rules directly in the request and print borrowed responses.

use core::net::{Ipv4Addr, Ipv6Addr};

use flatbuffers::{FlatBufferBuilder, Push, Vector, WIPOffset};
use netip::{Ipv4Network, Ipv6Network};
use rules::{Config, Mode, Network, Rule, VlanRange};
use serde::{Serialize, Serializer};
use ync::rpc::FlatRequest;

use crate::{fb, filter, net};

pub fn pack(config: &Config) -> FlatRequest<fb::UpdateConfigRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&config.name));
    let mut devices = Vec::new();
    let rules: Vec<_> = config
        .rules
        .iter()
        .map(|rule| pack_rule(&mut builder, rule, &mut devices))
        .collect();
    let rules = Some(builder.create_vector(&rules));
    let root = fb::UpdateConfigRequest::create(&mut builder, &fb::UpdateConfigRequestArgs { name, rules });
    FlatRequest::finish(builder, root)
}

fn pack_rule<'a>(
    builder: &mut FlatBufferBuilder<'a>,
    rule: &Rule,
    devices: &mut Vec<WIPOffset<filter::Device<'a>>>,
) -> WIPOffset<fb::Rule<'a>> {
    let action = rule.action.as_ref().map(|action| {
        let args = fb::ActionArgs {
            target: Some(builder.create_shared_string(&action.target)),
            mode: action.mode.into(),
            counter: (!action.counter.is_empty()).then(|| builder.create_string(&action.counter)),
        };
        fb::Action::create(builder, &args)
    });
    devices.clear();
    devices.extend(rule.devices.iter().map(|device| {
        let name = Some(builder.create_shared_string(&device.name));
        filter::Device::create(builder, &filter::DeviceArgs { name })
    }));
    let args = fb::RuleArgs {
        action,
        devices: (!devices.is_empty()).then(|| builder.create_vector(devices)),
        vlan_ranges: vector(builder, &rule.vlan_ranges),
        sources4: vector(builder, &rule.sources4),
        sources6: vector(builder, &rule.sources6),
        destinations4: vector(builder, &rule.destinations4),
        destinations6: vector(builder, &rule.destinations6),
    };
    fb::Rule::create(builder, &args)
}

fn vector<'a, T, U>(builder: &mut FlatBufferBuilder<'a>, values: &[T]) -> Option<WIPOffset<Vector<'a, U>>>
where
    T: Copy,
    U: From<T> + Push<Output = U>,
{
    (!values.is_empty()).then(|| builder.create_vector_from_iter(values.iter().copied().map(U::from)))
}

impl From<Mode> for fb::ForwardMode {
    fn from(mode: Mode) -> Self {
        match mode {
            Mode::None => Self::NONE,
            Mode::In => Self::IN,
            Mode::Out => Self::OUT,
        }
    }
}

impl Serialize for fb::ForwardMode {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        match self.variant_name() {
            Some(name) => serializer.serialize_str(name),
            None => serializer.serialize_i32(self.0),
        }
    }
}

impl From<VlanRange> for filter::VlanRange {
    fn from(range: VlanRange) -> Self {
        Self::new(range.from, range.to)
    }
}

impl From<Network<Ipv4Network>> for net::IPv4Network {
    fn from(Network(network): Network<Ipv4Network>) -> Self {
        Self::new(
            &net::IPv4Address::new(network.addr().to_bits()),
            &net::IPv4Address::new(network.mask().to_bits()),
        )
    }
}

impl Serialize for net::IPv4Network {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let address = Ipv4Addr::from_bits(self.addr().addr());
        let mask = Ipv4Addr::from_bits(self.mask().addr());
        serializer.collect_str(&Ipv4Network::new(address, mask))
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

impl From<Network<Ipv6Network>> for net::IPv6Network {
    fn from(Network(network): Network<Ipv6Network>) -> Self {
        Self::new(&network.addr().into(), &network.mask().into())
    }
}

impl Serialize for net::IPv6Network {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(&Ipv6Network::new(self.addr().into(), self.mask().into()))
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;
    use tonic::Request;
    use ync::rpc::Encode;

    use super::*;

    #[test]
    fn test_shown_config_round_trips_as_yaml_and_json() {
        let config: Config = serde_yaml::from_str(
            r#"
name: edge
rules:
  - action: {target: port1, mode: oUt, counter: rule1}
    devices: [{name: port0, future: true}, {name: port1}]
    vlan_ranges: [{to: 100}, {from: 200, to: 300}]
    sources4: [192.0.2.0/24, 10.1.1.1, 192.0.2.0/24]
    sources6: ["2001:db8::/32", "2001:db8::/ffff:ffff:ffff:0:ffff::"]
    destinations4: [203.0.113.0/255.255.255.0]
    destinations6: ["2001:db8:1::/48"]
  - action: {mode: 1}
  - action: {}
  - {}
"#,
        )
        .unwrap();
        let bytes = FlatRequest::encode_request(Request::new(pack(&config))).into_inner();
        let shown = flatbuffers::root::<fb::ShowConfigResponse>(&bytes).unwrap();
        let yaml = serde_yaml::to_string(&shown).unwrap();
        assert_eq!(config, serde_yaml::from_str::<Config>(&yaml).unwrap());
        let value = serde_json::to_value(shown).unwrap();
        assert_eq!(json!("OUT"), value["rules"][0]["action"]["mode"]);
        assert_eq!(json!("IN"), value["rules"][1]["action"]["mode"]);
        assert_eq!(json!("NONE"), value["rules"][2]["action"]["mode"]);
        assert_eq!(json!("192.0.2.0/24"), value["rules"][0]["sources4"][0]);
        assert_eq!(json!(["2001:db8:1::/48"]), value["rules"][0]["destinations6"]);
        assert_eq!(Some(&json!(null)), value["rules"][3].get("action"));
        assert_eq!(json!([]), value["rules"][3]["devices"]);
        assert_eq!(json!([]), value["rules"][3]["vlan_ranges"]);
        assert_eq!(json!([]), value["rules"][3]["sources4"]);
        assert_eq!(config, serde_json::from_value::<Config>(value).unwrap());
    }

    #[test]
    fn test_undeclared_mode_is_visible_on_output() {
        assert_eq!(json!(99), serde_json::to_value(fb::ForwardMode(99)).unwrap());
    }
}
