//! Parse module documents and render services in the CLI's YAML form.

use core::{
    fmt::{self, Display, Formatter},
    net::{IpAddr, Ipv4Addr, Ipv6Addr},
    num::{NonZeroU16, NonZeroU32},
    str::FromStr,
};
use std::{collections::HashSet, path::Path};

use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::{Ipv4Network, Ipv6Network};
use serde::{Deserialize, Deserializer, Serialize, Serializer, de, ser};
use ync::{rpc::FlatRequest, yaml};

use crate::{fb, net};

/// A nonzero revision or incarnation, printed as 64 hexadecimal digits.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct Identity([u8; 32]);

impl TryFrom<&[u8]> for Identity {
    type Error = &'static str;

    fn try_from(value: &[u8]) -> Result<Self, Self::Error> {
        let bytes: [u8; 32] = value.try_into().map_err(|_| "expected exactly 32 bytes")?;
        if bytes == [0; 32] {
            return Err("expected a nonzero 32-byte value");
        }
        Ok(Self(bytes))
    }
}

impl Identity {
    pub fn bytes(self) -> [u8; 32] {
        self.0
    }
}
impl FromStr for Identity {
    type Err = &'static str;

    fn from_str(text: &str) -> Result<Self, Self::Err> {
        const INVALID: &str = "expected exactly 64 hexadecimal digits";
        if text.len() != 64 || !text.bytes().all(|byte| byte.is_ascii_hexdigit()) {
            return Err(INVALID);
        }
        let mut bytes = [0; 32];
        for (index, byte) in bytes.iter_mut().enumerate() {
            *byte = u8::from_str_radix(&text[index * 2..index * 2 + 2], 16).map_err(|_| INVALID)?;
        }
        Self::try_from(bytes.as_slice())
    }
}

impl Display for Identity {
    fn fmt(&self, formatter: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        let Self(bytes) = self;
        for byte in bytes {
            write!(formatter, "{byte:02x}")?;
        }
        Ok(())
    }
}

impl Serialize for Identity {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        serializer.collect_str(self)
    }
}

impl<'de> Deserialize<'de> for Identity {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: Deserializer<'de>,
    {
        String::deserialize(deserializer)?.parse().map_err(de::Error::custom)
    }
}

pub fn load(
    path: &Path,
    name: &str,
    revision: Option<Identity>,
) -> Result<FlatRequest<fb::UpdateConfigRequest<'static>>, String> {
    let config: Config = yaml::load(path).map_err(|e| e.to_string())?;
    config.validate()?;
    Ok(config.pack(name, revision))
}

#[derive(Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct Config {
    source_v4: Option<net::IPv4Network>,
    source_v6: Option<net::IPv6Network>,
    #[serde(default)]
    services: Vec<Service>,
}

impl Config {
    pub fn validate(&self) -> Result<(), String> {
        for (index, service) in self.services.iter().enumerate() {
            if service.ingress.is_empty() || service.endpoints.is_empty() {
                return Err(format!(
                    "services[{index}]: ingress and at least one endpoint are required"
                ));
            }
            let mut seen = HashSet::new();
            for endpoint in &service.endpoints {
                if !seen.insert((endpoint.port, endpoint.proto)) {
                    return Err(format!("services[{index}]: duplicate port and protocol"));
                }
            }
        }
        Ok(())
    }
    fn pack(&self, name: &str, revision: Option<Identity>) -> FlatRequest<fb::UpdateConfigRequest<'static>> {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string(name));
        let mut peers = Vec::new();
        let services: Vec<_> = self
            .services
            .iter()
            .map(|service| service.pack(&mut builder, &mut peers))
            .collect();
        let args = fb::ConfigArgs {
            source_v4: self.source_v4.as_ref(),
            source_v6: self.source_v6.as_ref(),
            services: Some(builder.create_vector(&services)),
        };
        let config = Some(fb::Config::create(&mut builder, &args));
        let expected_revision = revision.map(|id| builder.create_vector(&id.0));
        let root = fb::UpdateConfigRequest::create(
            &mut builder,
            &fb::UpdateConfigRequestArgs { name, config, expected_revision },
        );
        FlatRequest::finish(builder, root)
    }
}

#[derive(Debug, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Service {
    vip: IpAddr,
    module_incarnation: Identity,
    ingress: String,
    #[serde(deserialize_with = "membership")]
    peers: Vec<IpAddr>,
    #[serde(deserialize_with = "membership")]
    locals: Vec<IpAddr>,
    fanout_rate: NonZeroU32,
    fanout_burst: NonZeroU32,
    endpoints: Vec<Endpoint>,
}
// serde_yaml otherwise accepts a null sequence as an empty membership.
fn membership<'de, D: Deserializer<'de>>(input: D) -> Result<Vec<IpAddr>, D::Error> {
    Option::<Vec<IpAddr>>::deserialize(input)?.ok_or_else(|| serde::de::Error::custom("expected an address list"))
}

impl Service {
    fn pack<'a>(
        &self,
        builder: &mut FlatBufferBuilder<'a>,
        peers: &mut Vec<WIPOffset<net::IPAddress<'a>>>,
    ) -> WIPOffset<fb::Service<'a>> {
        peers.clear();
        peers.extend(self.peers.iter().map(|&address| pack_address(builder, address)));
        let peers_offset = builder.create_vector(peers);
        peers.clear();
        peers.extend(self.locals.iter().map(|&address| pack_address(builder, address)));
        let endpoints: Vec<_> = self.endpoints.iter().map(|e| e.pack(builder)).collect();
        let args = fb::ServiceArgs {
            module_incarnation: Some(builder.create_vector(&self.module_incarnation.0)),
            ingress: Some(builder.create_string(&self.ingress)),
            fanout_rate: self.fanout_rate.get(),
            fanout_burst: self.fanout_burst.get(),
            peers: Some(peers_offset),
            vip: Some(pack_address(builder, self.vip)),
            locals: Some(builder.create_vector(peers)),
            endpoints: Some(builder.create_vector(&endpoints)),
        };
        fb::Service::create(builder, &args)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Endpoint {
    port: NonZeroU16,
    vs_incarnation: Identity,
    proto: Transport,
}

impl Endpoint {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::Endpoint<'a>> {
        let protocol = match self.proto {
            Transport::Tcp => fb::Protocol::PROTOCOL_TCP,
            Transport::Udp => fb::Protocol::PROTOCOL_UDP,
        };
        let vs_incarnation = Some(builder.create_vector(&self.vs_incarnation.0));
        fb::Endpoint::create(
            builder,
            &fb::EndpointArgs {
                port: self.port.get().into(),
                protocol,
                vs_incarnation,
            },
        )
    }
}

impl TryFrom<fb::Endpoint<'_>> for Endpoint {
    type Error = &'static str;

    fn try_from(endpoint: fb::Endpoint<'_>) -> Result<Self, Self::Error> {
        Ok(Self {
            port: u16::try_from(endpoint.port())
                .ok()
                .and_then(NonZeroU16::new)
                .ok_or("invalid port")?,
            vs_incarnation: Identity::try_from(endpoint.vs_incarnation().unwrap_or_default().bytes())?,
            proto: Transport::try_from(endpoint.protocol())?,
        })
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Deserialize, Serialize)]
#[serde(rename_all = "lowercase")]
enum Transport {
    Tcp,
    Udp,
}

impl TryFrom<fb::Protocol> for Transport {
    type Error = &'static str;

    fn try_from(protocol: fb::Protocol) -> Result<Self, Self::Error> {
        match protocol {
            fb::Protocol::PROTOCOL_TCP => Ok(Self::Tcp),
            fb::Protocol::PROTOCOL_UDP => Ok(Self::Udp),
            _ => Err("unsupported endpoint protocol"),
        }
    }
}

impl Serialize for fb::Protocol {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let Self(number) = self;
        serializer.serialize_i32(*number)
    }
}

fn pack_address<'a>(builder: &mut FlatBufferBuilder<'a>, address: IpAddr) -> WIPOffset<net::IPAddress<'a>> {
    let addr = Some(match address {
        IpAddr::V4(address) => builder.create_vector(&address.octets()),
        IpAddr::V6(address) => builder.create_vector(&address.octets()),
    });
    net::IPAddress::create(builder, &net::IPAddressArgs { addr })
}

impl TryFrom<net::IPAddress<'_>> for IpAddr {
    type Error = &'static str;

    fn try_from(address: net::IPAddress<'_>) -> Result<Self, Self::Error> {
        let bytes = address.addr().unwrap_or_default().bytes();
        if let Ok(octets) = <[u8; 4]>::try_from(bytes) {
            return Ok(Self::from(octets));
        }
        if let Ok(octets) = <[u8; 16]>::try_from(bytes) {
            return Ok(Self::from(octets));
        }
        Err("expected four or sixteen IP address octets")
    }
}

impl Serialize for net::IPAddress<'_> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(&IpAddr::try_from(*self).map_err(ser::Error::custom)?)
    }
}

impl<'de> Deserialize<'de> for net::IPv4Network {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let text = String::deserialize(deserializer)?;
        let network = Ipv4Network::parse(&text).map_err(de::Error::custom)?;
        Ok(Self::new(
            &net::IPv4Address::new(network.addr().to_bits()),
            &net::IPv4Address::new(network.mask().to_bits()),
        ))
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

impl<'de> Deserialize<'de> for net::IPv6Network {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let text = String::deserialize(deserializer)?;
        let network = Ipv6Network::parse(&text).map_err(de::Error::custom)?;
        Ok(Self::new(&network.addr().into(), &network.mask().into()))
    }
}

impl Serialize for net::IPv6Network {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(&Ipv6Network::new(self.addr().into(), self.mask().into()))
    }
}

impl TryFrom<fb::Config<'_>> for Config {
    type Error = &'static str;
    fn try_from(config: fb::Config<'_>) -> Result<Self, Self::Error> {
        let mut services = Vec::new();
        for service in config.services().unwrap_or_default() {
            services.push(Service {
                vip: IpAddr::try_from(service.vip().ok_or("missing vip")?)?,
                module_incarnation: Identity::try_from(service.module_incarnation().unwrap_or_default().bytes())?,
                ingress: service.ingress().ok_or("missing ingress")?.into(),
                fanout_rate: NonZeroU32::new(service.fanout_rate()).ok_or("invalid rate")?,
                fanout_burst: NonZeroU32::new(service.fanout_burst()).ok_or("invalid burst")?,
                peers: service
                    .peers()
                    .ok_or("missing peers")?
                    .iter()
                    .map(IpAddr::try_from)
                    .collect::<Result<_, _>>()?,
                locals: service
                    .locals()
                    .ok_or("missing locals")?
                    .iter()
                    .map(IpAddr::try_from)
                    .collect::<Result<_, _>>()?,
                endpoints: service
                    .endpoints()
                    .unwrap_or_default()
                    .iter()
                    .map(Endpoint::try_from)
                    .collect::<Result<_, _>>()?,
            });
        }
        Ok(Self {
            source_v4: config.source_v4().copied(),
            source_v6: config.source_v6().copied(),
            services,
        })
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
    fn test_shown_config_round_trips_as_yaml_and_uses_numeric_protocols_in_json() {
        let config: Config = serde_yaml::from_str(
            r#"
source_v4: 10.0.0.1/30
source_v6: "2001:db8:a::1/96"
services:
  - vip: 192.0.2.1
    module_incarnation: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
    ingress: port0
    locals: []
    fanout_rate: 3
    fanout_burst: 2
    peers: [10.0.0.10, "2001:db8:b::11"]
    endpoints: [{port: 443, proto: tcp, vs_incarnation: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}, {port: 53, proto: udp, vs_incarnation: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}]
  - vip: "2001:db8::1"
    module_incarnation: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
    ingress: port0
    locals: []
    fanout_rate: 3
    fanout_burst: 2
    peers: ["::ffff:10.0.0.10"]
    endpoints: [{port: 65535, proto: udp, vs_incarnation: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}]
"#,
        )
        .unwrap();
        let bytes = FlatRequest::encode_request(Request::new(config.pack("edge", None))).into_inner();
        let response = flatbuffers::root::<fb::UpdateConfigRequest>(&bytes).unwrap();
        assert_eq!(Some("edge"), response.name());
        let shown = response.config().unwrap();
        assert!(response.expected_revision().is_none());
        let text = serde_yaml::to_string(&Config::try_from(shown).unwrap()).unwrap();
        assert_eq!(config, serde_yaml::from_str::<Config>(&text).unwrap());
        let document: serde_yaml::Value = serde_yaml::from_str(&text).unwrap();
        assert_eq!(Some("tcp"), document["services"][0]["endpoints"][0]["proto"].as_str());
        assert_eq!(Some("udp"), document["services"][0]["endpoints"][1]["proto"].as_str());
        let value = serde_json::to_value(shown).unwrap();
        assert_eq!(json!("10.0.0.0/30"), value["source_v4"]);
        assert_eq!(json!("2001:db8:a::/96"), value["source_v6"]);
        assert_eq!(json!("192.0.2.1"), value["services"][0]["vip"]);
        assert_eq!(json!(["10.0.0.10", "2001:db8:b::11"]), value["services"][0]["peers"]);
        assert_eq!(
            json!([{"port":443,"protocol":1,"vs_incarnation":vec![204;32]},{"port":53,"protocol":2,"vs_incarnation":vec![204;32]}]),
            value["services"][0]["endpoints"]
        );
    }

    #[test]
    fn test_empty_config_keeps_both_sources_absent() {
        let config: Config = serde_yaml::from_str("{}").unwrap();
        let bytes = FlatRequest::encode_request(Request::new(config.pack("clear", None))).into_inner();
        let shown = flatbuffers::root::<fb::UpdateConfigRequest>(&bytes)
            .unwrap()
            .config()
            .unwrap();
        let text = serde_yaml::to_string(&Config::try_from(shown).unwrap()).unwrap();
        assert_eq!(config, serde_yaml::from_str::<Config>(&text).unwrap());
        assert_eq!(
            json!({"source_v4":null,"source_v6":null,"services":[]}),
            serde_json::to_value(shown).unwrap()
        );
    }

    #[test]
    fn test_invalid_network_or_endpoint_fails_before_packing() {
        for text in ["source_v4: 10.0.0.1/33", "source_v6: 10.0.0.1/32"] {
            assert_matches!(serde_yaml::from_str::<Config>(text), Err(_));
        }
        for text in [
            "port: 65536\nproto: tcp",
            "port: 53\nproto: icmp",
            "port: 53\nprotocol: 2",
            "port: 53\nproto: 2",
        ] {
            let text = format!("{text}\nvs_incarnation: '{}'", "aa".repeat(32));
            assert_matches!(serde_yaml::from_str::<Endpoint>(&text), Err(_));
        }
    }

    #[test]
    fn test_invalid_response_values_cannot_be_rendered_as_valid_endpoints() {
        for protocol in [fb::Protocol::PROTOCOL_UNSPECIFIED, fb::Protocol(-1)] {
            assert_matches!(Transport::try_from(protocol), Err(_));
        }
        let mut builder = FlatBufferBuilder::new();
        let addr = Some(builder.create_vector(&[1_u8, 2, 3]));
        let root = net::IPAddress::create(&mut builder, &net::IPAddressArgs { addr });
        builder.finish_minimal(root);
        let invalid = flatbuffers::root::<net::IPAddress>(builder.finished_data()).unwrap();
        assert_matches!(IpAddr::try_from(invalid), Err(_));
    }
}
