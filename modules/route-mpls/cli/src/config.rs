//! Strict YAML input and text representations of borrowed route fields.

use core::net::{IpAddr, Ipv4Addr, Ipv6Addr};

use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::{Contiguous, IpNetwork};
use serde::{Deserialize, Deserializer, Serialize, Serializer, de};
use ync::rpc::FlatRequest;

use crate::{fb, net};

/// An explicit empty list clears the configuration. The command line
/// selects the target even when the file comes from another configuration.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RulesConfig {
    #[serde(default, rename = "name")]
    _name: de::IgnoredAny,
    rules: Vec<Rule>,
}

impl RulesConfig {
    pub fn len(&self) -> usize {
        self.rules.len()
    }

    pub fn pack(self, name: &str) -> FlatRequest<fb::CreateConfigRequest<'static>> {
        let mut builder = FlatBufferBuilder::new();
        let rules: Vec<_> = self.rules.into_iter().map(|rule| rule.pack(&mut builder)).collect();
        let args = fb::CreateConfigRequestArgs {
            name: Some(builder.create_string(name)),
            rules: Some(builder.create_vector(&rules)),
        };
        let root = fb::CreateConfigRequest::create(&mut builder, &args);
        FlatRequest::finish(builder, root)
    }
}

#[derive(Debug, PartialEq, Deserialize)]
#[serde(deny_unknown_fields)]
struct Rule {
    #[serde(deserialize_with = "parse_prefix")]
    prefix: Contiguous<IpNetwork>,
    nexthop: NextHop,
}

impl Rule {
    fn pack<'a>(self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::Rule<'a>> {
        let length = u32::from(self.prefix.prefix());
        let prefix = match self.prefix.addr() {
            IpAddr::V4(address) => {
                let address = net::IPv4Address::new(address.to_bits());
                let network = net::IPv4Prefix::new(&address, length);
                net::IPPrefix::create(builder, &net::IPPrefixArgs { v4: Some(&network), v6: None })
            }
            IpAddr::V6(address) => {
                let bits = address.to_bits();
                let address = net::IPv6Address::new((bits >> 64) as u64, bits as u64);
                let network = net::IPv6Prefix::new(&address, length);
                net::IPPrefix::create(builder, &net::IPPrefixArgs { v4: None, v6: Some(&network) })
            }
        };
        let args = fb::RuleArgs {
            prefix: Some(prefix),
            nexthop: Some(self.nexthop.pack(builder)),
        };
        fb::Rule::create(builder, &args)
    }
}

fn parse_prefix<'de, D: Deserializer<'de>>(deserializer: D) -> Result<Contiguous<IpNetwork>, D::Error> {
    Contiguous::<IpNetwork>::parse(&String::deserialize(deserializer)?).map_err(de::Error::custom)
}

#[derive(Debug, PartialEq, Deserialize)]
#[serde(deny_unknown_fields)]
struct NextHop {
    #[serde(default)]
    kind: i32,
    #[serde(default)]
    label: u32,
    source_ip: IpAddr,
    destination_ip: IpAddr,
    // Zero disables the path, so the operator must state it explicitly.
    weight: u64,
    #[serde(default)]
    counter: String,
}

impl NextHop {
    fn pack<'a>(self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::NextHop<'a>> {
        let args = fb::NextHopArgs {
            kind: fb::ActionKind(self.kind),
            label: self.label,
            source_ip: Some(pack_address(builder, self.source_ip)),
            destination_ip: Some(pack_address(builder, self.destination_ip)),
            weight: self.weight,
            counter: (!self.counter.is_empty()).then(|| builder.create_string(&self.counter)),
        };
        fb::NextHop::create(builder, &args)
    }
}

fn pack_address<'a>(builder: &mut FlatBufferBuilder<'a>, address: IpAddr) -> WIPOffset<net::IPAddress<'a>> {
    let addr = Some(match address {
        IpAddr::V4(address) => builder.create_vector(&address.octets()),
        IpAddr::V6(address) => builder.create_vector(&address.octets()),
    });
    net::IPAddress::create(builder, &net::IPAddressArgs { addr })
}

impl Serialize for fb::ActionKind {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let Self(number) = self;
        serializer.serialize_i32(*number)
    }
}

impl Serialize for net::IPAddress<'_> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let bytes = self.addr().unwrap_or_default().bytes();
        if let Ok(octets) = <[u8; 4]>::try_from(bytes) {
            return serializer.collect_str(&Ipv4Addr::from(octets));
        }
        if let Ok(octets) = <[u8; 16]>::try_from(bytes) {
            return serializer.collect_str(&Ipv6Addr::from(octets));
        }
        serializer.serialize_str("invalid")
    }
}

impl Serialize for net::IPPrefix<'_> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let (address, length) = match (self.v4(), self.v6()) {
            (Some(prefix), None) => (
                IpAddr::from(Ipv4Addr::from_bits(prefix.addr().addr())),
                prefix.prefix_len(),
            ),
            (None, Some(prefix)) => {
                let bits = (u128::from(prefix.addr().hi()) << 64) | u128::from(prefix.addr().lo());
                (IpAddr::from(Ipv6Addr::from_bits(bits)), prefix.prefix_len())
            }
            _ => return serializer.serialize_str("invalid"),
        };
        match u8::try_from(length)
            .ok()
            .and_then(|length| Contiguous::<IpNetwork>::from_prefix(address, length))
        {
            Some(network) => serializer.collect_str(&network),
            None => serializer.serialize_str("invalid"),
        }
    }
}

#[cfg(test)]
mod tests {
    use core::assert_matches;

    use tonic::Request;
    use ync::rpc::Encode;

    use super::*;

    #[test]
    fn test_rules_config_reads_show_output_and_uses_command_line_name() {
        let yaml = r#"
name: source
rules:
  - prefix: 10.1.2.3/8
    nexthop:
      source_ip: 192.0.2.254
      destination_ip: 203.0.113.1
      weight: 0
  - prefix: 2001:db8:1::/48
    nexthop:
      kind: 1
      label: 1048575
      source_ip: 2001:db8::1
      destination_ip: 2001:db8::2
      weight: 18446744073709551615
      counter: tunnel
"#;
        let config: RulesConfig = serde_yaml::from_str(yaml).unwrap();
        let bytes = FlatRequest::encode_request(Request::new(config.pack("target"))).into_inner();
        let shown = flatbuffers::root::<fb::ShowConfigResponse>(&bytes).unwrap();
        assert_eq!(Some("target"), shown.name());
        let text = serde_yaml::to_string(&shown).unwrap();
        let document: serde_yaml::Value = serde_yaml::from_str(&text).unwrap();
        let first = &document["rules"][0];
        assert_eq!(Some("10.0.0.0/8"), first["prefix"].as_str());
        assert_eq!(Some(0), first["nexthop"]["kind"].as_i64());
        assert_eq!(Some(0), first["nexthop"]["label"].as_u64());
        assert_eq!(Some(""), first["nexthop"]["counter"].as_str());
        assert_eq!(
            serde_yaml::from_str::<RulesConfig>(yaml).unwrap().rules,
            serde_yaml::from_str::<RulesConfig>(&text).unwrap().rules
        );
    }

    #[test]
    fn test_rules_config_requires_rules_and_weight_and_refuses_unknown_fields() {
        for yaml in [
            "name: mpls0",
            "rules: []\nrule: []",
            "rules: [{prefix: 10.0.0.0/24, nexthop: {source_ip: 192.0.2.1, destination_ip: 192.0.2.2, weight: 1}, next_hop: {}}]",
            "rules: [{prefix: 10.0.0.0/24, nexthop: {source_ip: 192.0.2.1, destination_ip: 192.0.2.2}}]",
            "rules: [{prefix: 10.0.0.0/24, nexthop: {source_ip: 192.0.2.1, destination_ip: 192.0.2.2, weight: 1, lable: 1}}]",
        ] {
            assert_matches!(serde_yaml::from_str::<RulesConfig>(yaml), Err(_));
        }
    }

    #[test]
    fn test_rules_config_with_empty_rules_clears_the_table() {
        assert_eq!(0, serde_yaml::from_str::<RulesConfig>("rules: []").unwrap().len());
    }
}
