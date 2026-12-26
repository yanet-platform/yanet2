//! Parse module documents and render borrowed services in the CLI's YAML form.

use core::net::{IpAddr, Ipv4Addr, Ipv6Addr};
use std::path::Path;

use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::{Ipv4Network, Ipv6Network};
use serde::{
    Deserialize, Deserializer, Serialize, Serializer, de,
    ser::{self, SerializeSeq},
};
use ync::{rpc::FlatRequest, yaml};

use crate::{fb, net};

pub fn load(path: &Path, name: &str) -> Result<FlatRequest<fb::UpdateConfigRequest<'static>>, yaml::Error> {
    let config: Config = yaml::load(path)?;
    Ok(config.pack(name))
}

#[derive(Debug, PartialEq, Deserialize, Serialize)]
struct Config<Services = Vec<Service>> {
    source_v4: Option<net::IPv4Network>,
    source_v6: Option<net::IPv6Network>,
    #[serde(default)]
    services: Services,
}

impl Config {
    fn pack(&self, name: &str) -> FlatRequest<fb::UpdateConfigRequest<'static>> {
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
        let root = fb::UpdateConfigRequest::create(&mut builder, &fb::UpdateConfigRequestArgs { name, config });
        FlatRequest::finish(builder, root)
    }
}

#[derive(Debug, PartialEq, Deserialize, Serialize)]
struct Service<Peers = Vec<IpAddr>, Endpoints = Vec<Endpoint>> {
    vip: IpAddr,
    peers: Peers,
    endpoints: Endpoints,
}

impl Service {
    fn pack<'a>(
        &self,
        builder: &mut FlatBufferBuilder<'a>,
        peers: &mut Vec<WIPOffset<net::IPAddress<'a>>>,
    ) -> WIPOffset<fb::Service<'a>> {
        peers.clear();
        peers.extend(self.peers.iter().map(|&address| pack_address(builder, address)));
        let args = fb::ServiceArgs {
            vip: Some(pack_address(builder, self.vip)),
            peers: Some(builder.create_vector(peers)),
            endpoints: Some(builder.create_vector_from_iter(self.endpoints.iter().copied().map(fb::Endpoint::from))),
        };
        fb::Service::create(builder, &args)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Deserialize, Serialize)]
struct Endpoint {
    port: u16,
    proto: Transport,
}

impl From<Endpoint> for fb::Endpoint {
    fn from(endpoint: Endpoint) -> Self {
        let protocol = match endpoint.proto {
            Transport::Tcp => fb::Protocol::PROTOCOL_TCP,
            Transport::Udp => fb::Protocol::PROTOCOL_UDP,
        };
        Self::new(u32::from(endpoint.port), protocol)
    }
}

impl TryFrom<&fb::Endpoint> for Endpoint {
    type Error = &'static str;

    fn try_from(endpoint: &fb::Endpoint) -> Result<Self, Self::Error> {
        Ok(Self {
            port: u16::try_from(endpoint.port()).map_err(|_| "endpoint port exceeds 65535")?,
            proto: Transport::try_from(endpoint.protocol())?,
        })
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Deserialize, Serialize)]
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

/// Check the sizes and discriminants the wire verifier leaves to the
/// application before handing the result to the infallible output backend.
pub fn validate(config: fb::Config<'_>) -> Result<(), &'static str> {
    for service in config.services().unwrap_or_default() {
        let vip = service.vip().ok_or("service carries no vip")?;
        for address in core::iter::once(vip).chain(service.peers().unwrap_or_default()) {
            if !matches!(address.addr().unwrap_or_default().len(), 4 | 16) {
                return Err("expected four or sixteen IP address octets");
            }
        }
        for endpoint in service.endpoints().unwrap_or_default() {
            Endpoint::try_from(endpoint)?;
        }
    }
    Ok(())
}

// The YAML document names transports while JSON keeps their wire numbers.
// Serialize both nested lists lazily from the verified response.
pub fn yaml(config: fb::Config<'_>) -> impl Serialize {
    Config {
        source_v4: config.source_v4().copied(),
        source_v6: config.source_v6().copied(),
        services: Sequence(config.services().unwrap_or_default().iter().map(|service| {
            Ok(Service {
                vip: IpAddr::try_from(service.vip().ok_or("service carries no vip")?)?,
                peers: service.peers().unwrap_or_default(),
                endpoints: Sequence(service.endpoints().unwrap_or_default().iter().map(Endpoint::try_from)),
            })
        })),
    }
}

struct Sequence<I>(I);

impl<I, T> Serialize for Sequence<I>
where
    I: ExactSizeIterator<Item = Result<T, &'static str>> + Clone,
    T: Serialize,
{
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let Self(items) = self;
        let mut sequence = serializer.serialize_seq(Some(items.len()))?;
        for item in items.clone() {
            sequence.serialize_element(&item.map_err(ser::Error::custom)?)?;
        }
        sequence.end()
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
    peers: [10.0.0.10, "2001:db8:b::11"]
    endpoints: [{port: 443, proto: tcp}, {port: 53, proto: udp}]
  - vip: "2001:db8::1"
    peers: ["::ffff:10.0.0.10"]
    endpoints: [{port: 65535, proto: udp}]
"#,
        )
        .unwrap();
        let bytes = FlatRequest::encode_request(Request::new(config.pack("edge"))).into_inner();
        let response = flatbuffers::root::<fb::ShowConfigResponse>(&bytes).unwrap();
        assert_eq!(Some("edge"), response.name());
        let shown = response.config().unwrap();
        validate(shown).unwrap();
        let text = serde_yaml::to_string(&yaml(shown)).unwrap();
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
            json!([{"port":443,"protocol":1},{"port":53,"protocol":2}]),
            value["services"][0]["endpoints"]
        );
    }

    #[test]
    fn test_empty_config_keeps_both_sources_absent() {
        let config: Config = serde_yaml::from_str("{}").unwrap();
        let bytes = FlatRequest::encode_request(Request::new(config.pack("clear"))).into_inner();
        let shown = flatbuffers::root::<fb::ShowConfigResponse>(&bytes)
            .unwrap()
            .config()
            .unwrap();
        let text = serde_yaml::to_string(&yaml(shown)).unwrap();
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
            assert_matches!(serde_yaml::from_str::<Endpoint>(text), Err(_));
        }
    }

    #[test]
    fn test_invalid_response_values_cannot_be_rendered_as_valid_endpoints() {
        for protocol in [fb::Protocol::PROTOCOL_UNSPECIFIED, fb::Protocol(-1)] {
            assert_matches!(Endpoint::try_from(&fb::Endpoint::new(443, protocol)), Err(_));
        }
        let mut builder = FlatBufferBuilder::new();
        let addr = Some(builder.create_vector(&[1_u8, 2, 3]));
        let root = net::IPAddress::create(&mut builder, &net::IPAddressArgs { addr });
        builder.finish_minimal(root);
        let invalid = flatbuffers::root::<net::IPAddress>(builder.finished_data()).unwrap();
        assert_matches!(IpAddr::try_from(invalid), Err(_));
    }
}
