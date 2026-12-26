//! Parse the update document and serialize borrowed configurations for show.

use core::{
    fmt::{self, Display, Formatter},
    net::{Ipv4Addr, Ipv6Addr},
};

use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::{Contiguous, Ipv6Network};
use serde::{Deserialize, Deserializer, Serialize, Serializer, de};
use ync::rpc::FlatRequest;

use crate::{fb, net};

#[derive(Debug, Default, PartialEq, Deserialize)]
#[serde(default)]
pub struct Update {
    pub name: String,
    config: Option<Config>,
}

impl Update {
    pub fn pack(&self) -> FlatRequest<fb::UpdateConfigRequest<'static>> {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string(&self.name));
        let config = self.config.as_ref().map(|config| config.pack(&mut builder));
        let root = fb::UpdateConfigRequest::create(&mut builder, &fb::UpdateConfigRequestArgs { name, config });
        FlatRequest::finish(builder, root)
    }
}

#[derive(Debug, Default, PartialEq, Deserialize)]
#[serde(default)]
struct Config {
    prefixes: Vec<net::IPv6Prefix>,
    mappings: Vec<Mapping>,
    mtu: Option<Mtu>,
    drop_unknown_prefix: bool,
    drop_unknown_mapping: bool,
}

impl Config {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::Config<'a>> {
        let mtu = self.mtu.map(fb::MTUConfig::from);
        let args = fb::ConfigArgs {
            prefixes: Some(builder.create_vector(&self.prefixes)),
            mappings: Some(builder.create_vector_from_iter(self.mappings.iter().copied().map(fb::Mapping::from))),
            mtu: mtu.as_ref(),
            drop_unknown_prefix: self.drop_unknown_prefix,
            drop_unknown_mapping: self.drop_unknown_mapping,
        };
        fb::Config::create(builder, &args)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Deserialize)]
struct Mapping {
    ipv4: Ipv4Addr,
    ipv6: Ipv6Addr,
    #[serde(default)]
    prefix_index: u32,
}

impl From<Mapping> for fb::Mapping {
    fn from(mapping: Mapping) -> Self {
        Self::new(
            &net::IPv4Address::new(mapping.ipv4.to_bits()),
            &mapping.ipv6.into(),
            mapping.prefix_index,
        )
    }
}

#[derive(Debug, Default, Clone, Copy, PartialEq, Deserialize)]
#[serde(default)]
struct Mtu {
    ipv4_mtu: u32,
    ipv6_mtu: u32,
}

impl From<Mtu> for fb::MTUConfig {
    fn from(mtu: Mtu) -> Self {
        Self::new(mtu.ipv4_mtu, mtu.ipv6_mtu)
    }
}

impl Serialize for net::IPv4Address {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(&Ipv4Addr::from_bits(self.addr()))
    }
}

impl From<Ipv6Addr> for net::IPv6Address {
    fn from(address: Ipv6Addr) -> Self {
        let bits = address.to_bits();
        Self::new((bits >> 64) as u64, bits as u64)
    }
}

impl From<&net::IPv6Address> for Ipv6Addr {
    fn from(address: &net::IPv6Address) -> Self {
        Self::from_bits(u128::from(address.hi()) << 64 | u128::from(address.lo()))
    }
}

impl Serialize for net::IPv6Address {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(&Ipv6Addr::from(self))
    }
}

impl<'de> Deserialize<'de> for net::IPv6Prefix {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let text = String::deserialize(deserializer)?;
        let network = Contiguous::<Ipv6Network>::parse(&text).map_err(de::Error::custom)?;
        Ok(Self::new(&network.addr().into(), u32::from(network.prefix())))
    }
}

impl Display for net::IPv6Prefix {
    fn fmt(&self, formatter: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        match u8::try_from(self.prefix_len())
            .ok()
            .and_then(|prefix| Contiguous::<Ipv6Network>::from_prefix(self.addr().into(), prefix))
        {
            Some(network) => network.fmt(formatter),
            None => formatter.write_str("invalid"),
        }
    }
}

impl Serialize for net::IPv6Prefix {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(self)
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
        let update: Update = serde_yaml::from_str(
            r#"
config:
  prefixes: ["2001:db8:1::42/96", "::ffff:192.0.2.1/96"]
  mappings:
    - {ipv4: 192.0.2.1, ipv6: "2001:db8:1:2:3:4:5:6", prefix_index: 1}
    - {ipv4: 0.0.0.0, ipv6: "::"}
  mtu: {ipv4_mtu: 0, ipv6_mtu: 1280}
  drop_unknown_prefix: true
"#,
        )
        .unwrap();
        let mut builder = FlatBufferBuilder::new();
        let config = update.config.as_ref().map(|config| config.pack(&mut builder));
        let root = fb::ShowConfigResponse::create(&mut builder, &fb::ShowConfigResponseArgs { config });
        builder.finish_minimal(root);
        let shown = flatbuffers::root::<fb::ShowConfigResponse>(builder.finished_data()).unwrap();
        let yaml = serde_yaml::to_string(&shown).unwrap();
        assert_eq!(update, serde_yaml::from_str::<Update>(&yaml).unwrap());
        let value = serde_json::to_value(shown).unwrap();
        assert_eq!(
            json!(["2001:db8:1::/96", "::ffff:0.0.0.0/96"]),
            value["config"]["prefixes"]
        );
        assert_eq!(json!("192.0.2.1"), value["config"]["mappings"][0]["ipv4"]);
        assert_eq!(json!("2001:db8:1:2:3:4:5:6"), value["config"]["mappings"][0]["ipv6"]);
        assert_eq!(json!(1), value["config"]["mappings"][0]["prefix_index"]);
        assert_eq!(json!(0), value["config"]["mappings"][1]["prefix_index"]);
        assert_eq!(json!(false), value["config"]["drop_unknown_mapping"]);
        assert_eq!(update, serde_json::from_value::<Update>(value).unwrap());
    }

    #[test]
    fn test_absent_and_explicit_zero_mtu_remain_distinct() {
        for (yaml, expected) in [
            ("name: edge\nconfig: {future: [value]}", None),
            ("name: edge\nconfig: {mtu: {}}", Some((0, 0))),
            ("name: edge\nconfig: {mtu: {ipv4_mtu: 1450}}", Some((1450, 0))),
        ] {
            let update: Update = serde_yaml::from_str(yaml).unwrap();
            let bytes = FlatRequest::encode_request(Request::new(update.pack())).into_inner();
            let request = flatbuffers::root::<fb::UpdateConfigRequest>(&bytes).unwrap();
            assert_eq!(Some("edge"), request.name());
            let config = request.config().unwrap();
            assert_eq!(expected, config.mtu().map(|mtu| (mtu.ipv4_mtu(), mtu.ipv6_mtu())));
        }
    }

    #[test]
    fn test_missing_or_wrong_family_address_is_rejected_before_packing() {
        for mapping in [
            r#"ipv6: "::""#,
            "ipv4: 0.0.0.0",
            r#"ipv4: null, ipv6: "::""#,
            r#"ipv4: "::ffff:192.0.2.1", ipv6: "::""#,
            "ipv4: 192.0.2.1, ipv6: 192.0.2.2",
        ] {
            let yaml = format!("config: {{mappings: [{{{mapping}}}]}}");
            assert_matches!(serde_yaml::from_str::<Update>(&yaml), Err(_));
        }
    }
}
