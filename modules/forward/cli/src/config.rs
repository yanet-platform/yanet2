//! Rule documents for the CLI and generic operator.

use core::net::{Ipv4Addr, Ipv6Addr};

use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::{Ipv4Network, Ipv6Network};
use serde::{Deserialize, Deserializer, Serialize, Serializer, de, ser::SerializeStruct};
use ync::rpc::FlatRequest;

use crate::{fb, filter, net};

fn null_as_default<'de, T, D>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Debug, Default, PartialEq, Deserialize)]
#[serde(default)]
pub struct Config {
    #[serde(deserialize_with = "null_as_default")]
    pub name: String,
    #[serde(deserialize_with = "null_as_default")]
    rules: Vec<Rule>,
}

impl Config {
    pub fn pack(&self) -> FlatRequest<fb::UpdateConfigRequest<'static>> {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string(&self.name));
        let mut devices = Vec::new();
        let rules: Vec<_> = self
            .rules
            .iter()
            .map(|rule| rule.pack(&mut builder, &mut devices))
            .collect();
        let rules = Some(builder.create_vector(&rules));
        let root = fb::UpdateConfigRequest::create(&mut builder, &fb::UpdateConfigRequestArgs { name, rules });
        FlatRequest::finish(builder, root)
    }
}

#[derive(Debug, Default, PartialEq, Deserialize)]
#[serde(default)]
struct Rule {
    action: Option<Action>,
    #[serde(deserialize_with = "null_as_default")]
    devices: Vec<Device>,
    #[serde(deserialize_with = "null_as_default")]
    vlan_ranges: Vec<filter::VlanRange>,
    #[serde(deserialize_with = "null_as_default")]
    sources4: Vec<net::IPv4Network>,
    #[serde(deserialize_with = "null_as_default")]
    sources6: Vec<net::IPv6Network>,
    #[serde(deserialize_with = "null_as_default")]
    destinations4: Vec<net::IPv4Network>,
    #[serde(deserialize_with = "null_as_default")]
    destinations6: Vec<net::IPv6Network>,
}

impl Rule {
    fn pack<'a>(
        &self,
        builder: &mut FlatBufferBuilder<'a>,
        devices: &mut Vec<WIPOffset<filter::Device<'a>>>,
    ) -> WIPOffset<fb::Rule<'a>> {
        let action = self.action.as_ref().map(|action| {
            let args = fb::ActionArgs {
                target: Some(builder.create_shared_string(&action.target)),
                mode: action.mode,
                counter: (!action.counter.is_empty()).then(|| builder.create_string(&action.counter)),
            };
            fb::Action::create(builder, &args)
        });
        devices.clear();
        devices.extend(self.devices.iter().map(|device| {
            let name = Some(builder.create_shared_string(&device.name));
            filter::Device::create(builder, &filter::DeviceArgs { name })
        }));
        let args = fb::RuleArgs {
            action,
            devices: (!devices.is_empty()).then(|| builder.create_vector(devices)),
            vlan_ranges: (!self.vlan_ranges.is_empty()).then(|| builder.create_vector(&self.vlan_ranges)),
            sources4: (!self.sources4.is_empty()).then(|| builder.create_vector(&self.sources4)),
            sources6: (!self.sources6.is_empty()).then(|| builder.create_vector(&self.sources6)),
            destinations4: (!self.destinations4.is_empty()).then(|| builder.create_vector(&self.destinations4)),
            destinations6: (!self.destinations6.is_empty()).then(|| builder.create_vector(&self.destinations6)),
        };
        fb::Rule::create(builder, &args)
    }
}

#[derive(Debug, Default, PartialEq, Deserialize)]
#[serde(default)]
struct Action {
    #[serde(deserialize_with = "null_as_default")]
    target: String,
    #[serde(deserialize_with = "null_as_default")]
    mode: fb::ForwardMode,
    #[serde(deserialize_with = "null_as_default")]
    counter: String,
}

impl<'de> Deserialize<'de> for fb::ForwardMode {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum Mode {
            Number(i32),
            Name(String),
        }
        match Mode::deserialize(deserializer)? {
            Mode::Number(value) if Self(value).variant_name().is_some() => Ok(Self(value)),
            Mode::Number(value) => Err(de::Error::custom(format!("unknown mode {value}"))),
            Mode::Name(name) => Self::ENUM_VALUES
                .iter()
                .copied()
                .find(|mode| {
                    mode.variant_name()
                        .is_some_and(|value| value.eq_ignore_ascii_case(&name))
                })
                .ok_or_else(|| de::Error::custom(format!("unknown mode {name:?}"))),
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

#[derive(Debug, Default, PartialEq, Deserialize)]
#[serde(default)]
struct Device {
    #[serde(deserialize_with = "null_as_default")]
    name: String,
}

impl<'de> Deserialize<'de> for filter::VlanRange {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        #[derive(Deserialize)]
        struct Range {
            from: Option<u32>,
            to: Option<u32>,
        }
        let range = Range::deserialize(deserializer)?;
        Ok(Self::new(range.from.unwrap_or_default(), range.to.unwrap_or_default()))
    }
}

impl From<Ipv4Network> for net::IPv4Network {
    fn from(network: Ipv4Network) -> Self {
        Self::new(
            &net::IPv4Address::new(network.addr().to_bits()),
            &net::IPv4Address::new(network.mask().to_bits()),
        )
    }
}

impl<'de> Deserialize<'de> for net::IPv4Network {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        String::deserialize(deserializer)?
            .parse::<Ipv4Network>()
            .map(Self::from)
            .map_err(de::Error::custom)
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

impl From<Ipv6Network> for net::IPv6Network {
    fn from(network: Ipv6Network) -> Self {
        Self::new(&network.addr().into(), &network.mask().into())
    }
}

impl<'de> Deserialize<'de> for net::IPv6Network {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        String::deserialize(deserializer)?
            .parse::<Ipv6Network>()
            .map(Self::from)
            .map_err(de::Error::custom)
    }
}

impl Serialize for net::IPv6Network {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(&Ipv6Network::new(self.addr().into(), self.mask().into()))
    }
}

impl Serialize for fb::ShowConfigResponse<'_> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let mut config = serializer.serialize_struct("ShowConfigResponse", 2)?;
        config.serialize_field("name", self.name().unwrap_or_default())?;
        config.serialize_field("rules", &self.rules().unwrap_or_default())?;
        config.end()
    }
}

impl Serialize for fb::Rule<'_> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let mut rule = serializer.serialize_struct("Rule", 7)?;
        rule.serialize_field("action", &self.action())?;
        rule.serialize_field("devices", &self.devices().unwrap_or_default())?;
        rule.serialize_field("vlan_ranges", &self.vlan_ranges().unwrap_or_default())?;
        rule.serialize_field("sources4", &self.sources4().unwrap_or_default())?;
        rule.serialize_field("sources6", &self.sources6().unwrap_or_default())?;
        rule.serialize_field("destinations4", &self.destinations4().unwrap_or_default())?;
        rule.serialize_field("destinations6", &self.destinations6().unwrap_or_default())?;
        rule.end()
    }
}

#[cfg(test)]
mod tests {
    use core::assert_matches;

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
"#,
        )
        .unwrap();
        let bytes = FlatRequest::encode_request(Request::new(config.pack())).into_inner();
        let shown = flatbuffers::root::<fb::ShowConfigResponse>(&bytes).unwrap();
        let yaml = serde_yaml::to_string(&shown).unwrap();
        assert_eq!(config, serde_yaml::from_str::<Config>(&yaml).unwrap());
        let value = serde_json::to_value(shown).unwrap();
        assert_eq!(json!("OUT"), value["rules"][0]["action"]["mode"]);
        assert_eq!(json!("IN"), value["rules"][1]["action"]["mode"]);
        assert_eq!(json!("NONE"), value["rules"][2]["action"]["mode"]);
        assert_eq!(json!([]), value["rules"][1]["devices"]);
        assert_eq!(config, serde_json::from_value::<Config>(value).unwrap());
    }

    #[test]
    fn test_undeclared_mode_is_visible_on_output_and_rejected_on_input() {
        assert_eq!(json!(99), serde_json::to_value(fb::ForwardMode(99)).unwrap());
        for value in ["BOGUS", "99", "-1", "4294967296"] {
            let input = format!("mode: {value}");
            assert_matches!(serde_yaml::from_str::<Action>(&input), Err(_));
        }
    }

    #[test]
    fn test_null_fields_default_and_unknown_keys_are_ignored() {
        let config: Config = serde_yaml::from_str(
            r#"
name: null
future: null
rules:
  - action: {target: null, mode: null, counter: null}
    devices: [{name: null}]
    vlan_ranges: [{from: null, to: null}]
    sources4: null
    srcs: [future]
"#,
        )
        .unwrap();
        let rule = &config.rules[0];
        assert_eq!("", config.name);
        assert_eq!(Some(Action::default()), rule.action);
        assert_eq!(vec![Device::default()], rule.devices);
        assert_eq!(vec![filter::VlanRange::new(0, 0)], rule.vlan_ranges);
        assert!(rule.sources4.is_empty());
    }
}
