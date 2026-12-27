use core::{
    fmt::{self, Display, Formatter},
    net::IpAddr,
};
use std::{borrow::Cow, time::SystemTime};

use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::MacAddr;
use serde::{Serialize, Serializer};
use tabled::Tabled;
use ync::{display::print_table_from_entries, errors::Error, humanfmt, output, rpc::FlatRequest};

use crate::{AddCmd, NeighbourService, RemoveCmd, ShowCmd, fb, net};

const INVALID: &str = "invalid";

pub async fn show_neighbours(service: &mut NeighbourService, cmd: ShowCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let table_name = cmd.table.as_deref().map(|name| builder.create_string(name));
    let root = fb::ListNeighboursRequest::create(&mut builder, &fb::ListNeighboursRequestArgs { table_name });
    let resource = cmd.table.as_ref().map(|table| format!("table '{table}'"));
    let response = service
        .unary_with(
            "show",
            FlatRequest::finish(builder, root),
            service.not_found("show", resource.as_deref().unwrap_or("requested table")),
            async |client, request| client.list(request).await,
        )
        .await?;

    let neighbours = response.root().neighbours().unwrap_or_default();
    output::data(
        || neighbours,
        || {
            if neighbours.is_empty() {
                match &cmd.table {
                    Some(table) => output::empty(format_args!("No neighbours found for table '{table}'.")),
                    None => output::empty(format_args!("No neighbours found.")),
                }
                return;
            }

            let mut rows: Vec<_> = neighbours.iter().collect();
            rows.sort_by_key(|entry| (entry.state(), entry.canonical_next_hop()));
            print_table_from_entries(rows);
        },
    );
    Ok(())
}

pub async fn update_neighbour(service: &mut NeighbourService, cmd: AddCmd) -> Result<(), Error> {
    let table = cmd.table.as_deref().unwrap_or("static");
    let mut builder = FlatBufferBuilder::new();
    let next_hop = Some(pack_address(&mut builder, cmd.next_hop));
    let device = Some(builder.create_string(&cmd.device));
    let entry = fb::NeighbourEntry::create(
        &mut builder,
        &fb::NeighbourEntryArgs {
            next_hop,
            link_addr: Some(&net::MACAddress::new(cmd.link_addr.as_u64())),
            hardware_addr: Some(&net::MACAddress::new(cmd.hardware_addr.as_u64())),
            priority: cmd.priority.unwrap_or_default(),
            device,
            ..Default::default()
        },
    );
    let args = fb::UpdateNeighboursRequestArgs {
        table_name: cmd.table.as_deref().map(|name| builder.create_string(name)),
        entries: Some(builder.create_vector(&[entry])),
    };
    let root = fb::UpdateNeighboursRequest::create(&mut builder, &args);
    service
        .unary_with(
            "add",
            FlatRequest::finish(builder, root),
            service.not_found("add", &format!("table '{table}'")),
            async |client, request| client.update_neighbours(request).await,
        )
        .await?;

    output::success(
        "add",
        format_args!(
            "Added neighbour {} ({}) to table '{}'.",
            cmd.next_hop, cmd.link_addr, table
        ),
    );
    Ok(())
}

pub async fn remove_neighbours(service: &mut NeighbourService, cmd: RemoveCmd) -> Result<(), Error> {
    let table = cmd.table.as_deref().unwrap_or("static");
    let mut builder = FlatBufferBuilder::new();
    let addresses: Vec<_> = cmd
        .next_hops
        .iter()
        .map(|&address| pack_address(&mut builder, address))
        .collect();
    let args = fb::RemoveNeighboursRequestArgs {
        table_name: cmd.table.as_deref().map(|name| builder.create_string(name)),
        next_hops: Some(builder.create_vector(&addresses)),
    };
    let root = fb::RemoveNeighboursRequest::create(&mut builder, &args);
    service
        .unary_with(
            "remove",
            FlatRequest::finish(builder, root),
            service.not_found("remove", &format!("table '{table}'")),
            async |client, request| client.remove_neighbours(request).await,
        )
        .await?;

    let next_hops = cmd
        .next_hops
        .iter()
        .map(ToString::to_string)
        .collect::<Vec<_>>()
        .join(", ");
    output::success("remove", format_args!("Removed {next_hops} from table '{table}'."));
    Ok(())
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
        match IpAddr::try_from(*self) {
            Ok(address) => serializer.collect_str(&address),
            Err(_) => serializer.serialize_str(INVALID),
        }
    }
}

impl Display for net::MACAddress {
    fn fmt(&self, formatter: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        match MacAddr::from_u64(self.addr()) {
            Some(address) => address.fmt(formatter),
            None => formatter.write_str(INVALID),
        }
    }
}

impl Serialize for net::MACAddress {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(self)
    }
}

impl fb::NeighbourState {
    fn short_name(self) -> &'static str {
        self.variant_name()
            .and_then(|name| name.strip_prefix("NUD_"))
            .unwrap_or("UNKNOWN")
    }
}

impl Serialize for fb::NeighbourState {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(self.short_name())
    }
}

impl fb::NeighbourEntry<'_> {
    /// Only human-readable output folds mapped IPv6 addresses into IPv4.
    fn canonical_next_hop(self) -> Option<IpAddr> {
        self.next_hop()
            .and_then(|address| IpAddr::try_from(address).ok())
            .map(|address| address.to_canonical())
    }
}

impl Tabled for fb::NeighbourEntry<'_> {
    const LENGTH: usize = 8;

    fn fields(&self) -> Vec<Cow<'_, str>> {
        vec![
            Cow::Owned(
                self.canonical_next_hop()
                    .map_or_else(|| INVALID.to_owned(), |address| address.to_string()),
            ),
            Cow::Owned(
                self.link_addr()
                    .map_or_else(|| MacAddr::ZERO.to_string(), ToString::to_string),
            ),
            Cow::Owned(
                self.hardware_addr()
                    .map_or_else(|| MacAddr::ZERO.to_string(), ToString::to_string),
            ),
            Cow::Borrowed(self.device().unwrap_or_default()),
            Cow::Borrowed(self.state().short_name()),
            Cow::Owned(humanfmt::age_since(self.updated_at(), SystemTime::now())),
            Cow::Borrowed(self.source().unwrap_or_default()),
            Cow::Owned(self.priority().to_string()),
        ]
    }

    fn headers() -> Vec<Cow<'static, str>> {
        vec![
            Cow::Borrowed("NEXTHOP"),
            Cow::Borrowed("NEIGHBOUR MAC"),
            Cow::Borrowed("INTERFACE MAC"),
            Cow::Borrowed("DEVICE"),
            Cow::Borrowed("STATE"),
            Cow::Borrowed("AGE"),
            Cow::Borrowed("SOURCE"),
            Cow::Borrowed("PRIORITY"),
        ]
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_entry_json_preserves_mapped_family_and_names_the_state() {
        let mut builder = FlatBufferBuilder::new();
        let next_hop = Some(pack_address(&mut builder, "::ffff:192.0.2.1".parse().unwrap()));
        let link_addr = net::MACAddress::new(0xaabb_ccdd_eeff);
        let args = fb::NeighbourEntryArgs {
            next_hop,
            link_addr: Some(&link_addr),
            state: fb::NeighbourState::NUD_REACHABLE,
            ..Default::default()
        };
        let entry = fb::NeighbourEntry::create(&mut builder, &args);
        builder.finish_minimal(entry);
        let entry = flatbuffers::root::<fb::NeighbourEntry>(builder.finished_data()).unwrap();
        assert_eq!(
            r#"{"next_hop":"::ffff:192.0.2.1","link_addr":"aa:bb:cc:dd:ee:ff","hardware_addr":null,"state":"REACHABLE","updated_at":0,"source":"","priority":0,"device":""}"#,
            serde_json::to_string(&entry).unwrap()
        );
        assert_eq!("192.0.2.1", entry.fields()[0]);
    }

    #[test]
    fn test_undeclared_state_is_unknown() {
        assert_eq!("UNKNOWN", fb::NeighbourState(-1).short_name());
    }
}
