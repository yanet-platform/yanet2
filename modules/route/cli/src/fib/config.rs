//! YAML input for `fib update`. The command supplies the module name.
//! Keep missing ranges, endpoints and MACs visible to server validation.

use core::net::IpAddr;

use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::MacAddr;
use serde::{Deserialize, Deserializer, de};
use ync::rpc::FlatRequest;

use crate::{fb, net};

#[derive(Debug, Deserialize)]
pub struct Config {
    #[serde(default)]
    entries: Vec<Entry>,
    #[serde(default)]
    hosts: Vec<Host>,
}

#[derive(Debug, Deserialize)]
struct Entry {
    range: Option<Bounds>,
    #[serde(default)]
    nexthops: Vec<Nexthop>,
}

#[derive(Debug, Deserialize)]
struct Bounds {
    start: Option<IpAddr>,
    end: Option<IpAddr>,
}

#[derive(Debug, Deserialize)]
struct Host {
    address: Option<IpAddr>,
    nexthop: Option<Nexthop>,
}

#[derive(Debug, Deserialize)]
struct Nexthop {
    dst_mac: Option<net::MACAddress>,
    src_mac: Option<net::MACAddress>,
    device: String,
    #[serde(default)]
    counter: String,
}

impl Config {
    pub fn counts(&self) -> (usize, usize) {
        (self.entries.len(), self.hosts.len())
    }

    pub fn pack(self, name: &str) -> FlatRequest<fb::UpdateFIBRequest<'static>> {
        let mut builder = FlatBufferBuilder::new();
        let mut nexthops = Vec::new();
        let mut entries = Vec::with_capacity(self.entries.len());
        for entry in self.entries {
            nexthops.clear();
            nexthops.extend(entry.nexthops.iter().map(|hop| hop.pack(&mut builder)));
            let args = fb::FIBEntryArgs {
                range: entry.range.map(|range| range.pack(&mut builder)),
                nexthops: Some(builder.create_vector(&nexthops)),
            };
            entries.push(fb::FIBEntry::create(&mut builder, &args));
        }
        let mut hosts = Vec::with_capacity(self.hosts.len());
        for host in self.hosts {
            let args = fb::FIBHostArgs {
                address: host.address.map(|address| pack_address(&mut builder, address)),
                nexthop: host.nexthop.map(|hop| hop.pack(&mut builder)),
            };
            hosts.push(fb::FIBHost::create(&mut builder, &args));
        }
        let args = fb::UpdateFIBRequestArgs {
            module_name: Some(builder.create_string(name)),
            entries: Some(builder.create_vector(&entries)),
            hosts: Some(builder.create_vector(&hosts)),
        };
        let root = fb::UpdateFIBRequest::create(&mut builder, &args);
        FlatRequest::finish(builder, root)
    }
}

impl Bounds {
    fn pack<'a>(self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<net::IPRange<'a>> {
        let args = net::IPRangeArgs {
            start: self.start.map(|address| pack_address(builder, address)),
            end: self.end.map(|address| pack_address(builder, address)),
        };
        net::IPRange::create(builder, &args)
    }
}

fn pack_address<'a>(builder: &mut FlatBufferBuilder<'a>, address: IpAddr) -> WIPOffset<net::IPAddress<'a>> {
    let addr = Some(match address {
        IpAddr::V4(address) => builder.create_vector(&address.octets()),
        IpAddr::V6(address) => builder.create_vector(&address.octets()),
    });
    net::IPAddress::create(builder, &net::IPAddressArgs { addr })
}

impl Nexthop {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::FIBNexthop<'a>> {
        let args = fb::FIBNexthopArgs {
            dst_mac: self.dst_mac.as_ref(),
            src_mac: self.src_mac.as_ref(),
            device: Some(builder.create_shared_string(&self.device)),
            counter: (!self.counter.is_empty()).then(|| builder.create_shared_string(&self.counter)),
        };
        fb::FIBNexthop::create(builder, &args)
    }
}

impl<'de> Deserialize<'de> for net::MACAddress {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: Deserializer<'de>,
    {
        let text = String::deserialize(deserializer)?;
        let mac = text.parse::<MacAddr>().map_err(de::Error::custom)?;
        Ok(Self::new(mac.as_u64()))
    }
}

#[cfg(test)]
pub fn fixture(yaml: &str) -> impl AsRef<[u8]> {
    use tonic::Request;
    use ync::rpc::Encode;

    let config: Config = serde_yaml::from_str(yaml).unwrap();
    FlatRequest::encode_request(Request::new(config.pack("edge"))).into_inner()
}

#[cfg(test)]
mod test {
    use core::assert_matches;

    use serde_json::json;

    use super::*;

    #[test]
    fn yaml_update_preserves_ranges_hosts_and_optional_counters_in_json() {
        let bytes = fixture(
            r#"
module_name: ignored
entries:
  - range: {start: 10.0.0.0, end: 10.0.0.255}
    nexthops:
      - dst_mac: aa:bb:cc:dd:ee:ff
        src_mac: 11:22:33:44:55:66
        device: eth0
  - range: {start: "2001:db8::", end: "2001:db8::ff"}
    nexthops:
      - dst_mac: aa:bb:cc:dd:ee:ff
        src_mac: 11:22:33:44:55:66
        device: eth1
        counter: nexthop_my-counter
hosts:
  - address: "::ffff:192.0.2.1"
    nexthop:
      dst_mac: aa:bb:cc:dd:ee:ff
      src_mac: 11:22:33:44:55:66
      device: eth2
"#,
        );
        let response = flatbuffers::root::<fb::ShowFIBResponse>(bytes.as_ref()).unwrap();
        assert_eq!(Some("edge"), response.module_name());
        assert_eq!(
            json!([
                {"range": {"start": "10.0.0.0", "end":"10.0.0.255"},
                 "nexthops": [{"dst_mac":"aa:bb:cc:dd:ee:ff", "src_mac":"11:22:33:44:55:66", "device":"eth0"}]},
                {"range": {"start": "2001:db8::", "end":"2001:db8::ff"},
                 "nexthops": [{"dst_mac":"aa:bb:cc:dd:ee:ff", "src_mac":"11:22:33:44:55:66",
                               "device":"eth1", "counter":"nexthop_my-counter"}]}
            ]),
            serde_json::to_value(response.entries()).unwrap()
        );
        assert_eq!(
            json!([{"address":"::ffff:192.0.2.1",
                    "nexthop":{"dst_mac":"aa:bb:cc:dd:ee:ff", "src_mac":"11:22:33:44:55:66", "device":"eth2"}}]),
            serde_json::to_value(response.hosts()).unwrap()
        );
    }

    #[test]
    fn update_ignores_unknown_fields_and_defaults_missing_lists_to_empty() {
        let bytes = fixture("entries: [{prefix: 10.0.0.0/24}]");
        let request = flatbuffers::root::<fb::UpdateFIBRequest>(bytes.as_ref()).unwrap();
        let entry = request.entries().unwrap().get(0);
        assert!(entry.range().is_none());
        assert!(entry.nexthops().unwrap().is_empty());
        assert!(request.hosts().unwrap().is_empty());
        assert_eq!((0, 0), serde_yaml::from_str::<Config>("{}").unwrap().counts());
    }

    #[test]
    fn update_rejects_malformed_addresses() {
        for text in [
            "entries: [{range: {start: not-an-ip}}]",
            "hosts: [{address: not-an-ip}]",
            "hosts: [{nexthop: {device: eth0, src_mac: not-a-mac}}]",
        ] {
            assert_matches!(serde_yaml::from_str::<Config>(text), Err(_));
        }
    }
}
