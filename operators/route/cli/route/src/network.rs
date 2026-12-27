use core::{
    fmt::{self, Display, Formatter},
    net::{IpAddr, Ipv4Addr, Ipv6Addr},
};

use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::{Contiguous, IpNetwork};
use serde::{Serialize, Serializer};

use crate::net;

pub fn pack_address<'a>(builder: &mut FlatBufferBuilder<'a>, address: IpAddr) -> WIPOffset<net::IPAddress<'a>> {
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
        match IpAddr::try_from(*self) {
            Ok(address) => serializer.collect_str(&address),
            Err(_) => serializer.serialize_str("invalid"),
        }
    }
}

impl Display for net::IPAddress<'_> {
    fn fmt(&self, formatter: &mut Formatter<'_>) -> fmt::Result {
        match IpAddr::try_from(*self) {
            Ok(address) => address.to_canonical().fmt(formatter),
            Err(_) => formatter.write_str("invalid"),
        }
    }
}

pub fn pack_prefix<'a>(
    builder: &mut FlatBufferBuilder<'a>,
    prefix: Contiguous<IpNetwork>,
) -> WIPOffset<net::IPPrefix<'a>> {
    let length = u32::from(prefix.prefix());
    match prefix.addr() {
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
    }
}

impl TryFrom<net::IPPrefix<'_>> for Contiguous<IpNetwork> {
    type Error = &'static str;

    fn try_from(prefix: net::IPPrefix<'_>) -> Result<Self, Self::Error> {
        let (address, length) = match (prefix.v4(), prefix.v6()) {
            (Some(network), None) => (
                IpAddr::from(Ipv4Addr::from_bits(network.addr().addr())),
                network.prefix_len(),
            ),
            (None, Some(network)) => {
                let bits = (u128::from(network.addr().hi()) << 64) | u128::from(network.addr().lo());
                (IpAddr::from(Ipv6Addr::from_bits(bits)), network.prefix_len())
            }
            _ => return Err("expected exactly one IP prefix family"),
        };
        let length = u8::try_from(length).map_err(|_| "invalid prefix length")?;
        Self::from_prefix(address, length).ok_or("invalid prefix length")
    }
}

impl Serialize for net::IPPrefix<'_> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        match Contiguous::<IpNetwork>::try_from(*self) {
            Ok(network) => serializer.collect_str(&network),
            Err(_) => serializer.serialize_str("invalid"),
        }
    }
}
