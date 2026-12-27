//! JSON preserves the address family from the wire. The human view
//! displays mapped IPv6 addresses as IPv4.

pub mod config;
pub mod render;

use core::{
    fmt::{self, Display, Formatter},
    net::IpAddr,
};

use netip::{MacAddr, ipv4_range_to_networks, ipv6_range_to_networks};
use serde::{Serialize, Serializer};

use crate::net;

const INVALID: &str = "invalid";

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
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        match IpAddr::try_from(*self) {
            Ok(address) => serializer.collect_str(&address),
            Err(_) => serializer.serialize_str(INVALID),
        }
    }
}

impl Display for net::MACAddress {
    fn fmt(&self, formatter: &mut Formatter<'_>) -> fmt::Result {
        match MacAddr::from_u64(self.addr()) {
            Some(address) => address.fmt(formatter),
            None => formatter.write_str(INVALID),
        }
    }
}

impl Serialize for net::MACAddress {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        serializer.collect_str(self)
    }
}

fn range_endpoints(range: Option<net::IPRange<'_>>) -> (String, String) {
    let start = range.and_then(|range| range.start());
    let end = range.and_then(|range| range.end());
    (format_endpoint(start), format_endpoint(end))
}

fn format_endpoint(address: Option<net::IPAddress<'_>>) -> String {
    match address.and_then(|address| IpAddr::try_from(address).ok()) {
        Some(address) => address.to_canonical().to_string(),
        None => INVALID.to_owned(),
    }
}

/// Show a single placeholder for a malformed or inverted range so its
/// nexthops never disappear from the listing.
fn range_prefixes(range: Option<net::IPRange<'_>>) -> Vec<String> {
    let start = range.and_then(|range| IpAddr::try_from(range.start()?).ok());
    let end = range.and_then(|range| IpAddr::try_from(range.end()?).ok());
    let prefixes: Vec<_> = match (start, end) {
        (Some(IpAddr::V4(start)), Some(IpAddr::V4(end))) => ipv4_range_to_networks(start, end)
            .map(|prefix| prefix.to_string())
            .collect(),
        (Some(IpAddr::V6(start)), Some(IpAddr::V6(end))) => ipv6_range_to_networks(start, end)
            .map(|prefix| prefix.to_string())
            .collect(),
        _ => Vec::new(),
    };
    if prefixes.is_empty() {
        return vec![INVALID.to_owned()];
    }
    prefixes
}

#[cfg(test)]
mod test {
    use super::*;
    use crate::{fb, fib::config::fixture};

    #[test]
    fn missing_or_inverted_endpoints_keep_a_placeholder() {
        let bytes = fixture(
            r#"
entries:
  - {}
  - range: {start: "::ffff:10.0.0.1"}
  - range: {start: 10.0.0.2, end: 10.0.0.1}
  - range: {start: 10.0.0.2, end: "::1"}
"#,
        );
        let entries = flatbuffers::root::<fb::ShowFIBResponse>(bytes.as_ref())
            .unwrap()
            .entries()
            .unwrap();
        assert_eq!(
            (INVALID.to_owned(), INVALID.to_owned()),
            range_endpoints(entries.get(0).range())
        );
        assert_eq!(
            ("10.0.0.1".to_owned(), INVALID.to_owned()),
            range_endpoints(entries.get(1).range())
        );
        for entry in entries {
            assert_eq!(vec![INVALID], range_prefixes(entry.range()));
        }
    }

    #[test]
    fn high_mac_bits_are_invalid() {
        let mac = net::MACAddress::new(1 << 48);
        assert_eq!(INVALID, mac.to_string());
        assert_eq!(INVALID, serde_json::to_value(mac).unwrap());
    }
}
