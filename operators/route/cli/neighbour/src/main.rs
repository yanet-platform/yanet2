//! CLI for YANET route operator (neighbour-side commands).
//!
//! Connects to a gRPC endpoint exposing the operator's NeighbourService
//! (the operator process directly, or the gateway once registration
//! has propagated) and drives the operator-owned neighbour tables.

use core::net::IpAddr;
use std::{borrow::Cow, time::SystemTime};

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use commonpb::{
    pb::{IpAddress, MacAddress},
    serde_with,
};
use netip::MacAddr;
use tabled::Tabled;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion,
    display::print_table_from_entries,
    errors::Error,
    humanfmt, output,
};

use crate::operatorpb::{
    CreateNeighbourTableRequest, ListNeighbourTablesRequest, ListNeighboursRequest,
    NeighbourEntry as ProtoNeighbourEntry, NeighbourKey, NeighbourState, NeighbourTableInfo, RemoveNeighbourTableRequest,
    RemoveNeighboursRequest, UpdateNeighbourTableRequest, UpdateNeighboursRequest,
    neighbour_service_client::NeighbourServiceClient, neighbour_service_server::SERVICE_NAME,
};

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod operatorpb {
    tonic::include_proto!("operators.route.operatorpb.v1");
}

fn client(channel: LayeredChannel) -> NeighbourServiceClient<LayeredChannel> {
    NeighbourServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// Manages the neighbour tables of the route operator.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    #[clap(subcommand)]
    pub mode: ModeCmd,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

#[derive(Debug, Clone, Parser)]
pub enum ModeCmd {
    /// Show current neighbours.
    Show(ShowCmd),
    /// Add one or more static neighbour entries.
    Add(AddCmd),
    /// Remove one or more neighbour entries.
    Remove(RemoveCmd),
    /// Manage neighbour tables.
    Table(TableCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::Show(..) => "show",
            Self::Add(..) => "add",
            Self::Remove(..) => "remove",
            Self::Table(cmd) => match &cmd.action {
                TableAction::Show => "list tables",
                TableAction::Create(..) => "create table",
                TableAction::Update(..) => "update table",
                TableAction::Remove(..) => "remove table",
            },
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct TableCmd {
    #[clap(subcommand)]
    pub action: TableAction,
}

#[derive(Debug, Clone, Parser)]
pub enum TableAction {
    /// List neighbour tables.
    Show,
    /// Create a new neighbour table.
    Create(CreateTableCmd),
    /// Update an existing neighbour table.
    Update(UpdateTableCmd),
    /// Remove a neighbour table.
    Remove(RemoveTableCmd),
}

#[derive(Debug, Clone, Parser)]
pub struct ShowCmd {
    /// Show entries from a specific table only. If omitted, shows the
    /// merged view.
    #[arg(long, add = ArgValueCandidates::new(table_candidates))]
    pub table: Option<String>,
}

#[derive(Debug, Clone, Parser)]
pub struct AddCmd {
    /// Next-hop IP address.
    pub next_hop: IpAddr,
    /// Linux interface index in the route exporter's namespace.
    #[arg(long, default_value_t = 0)]
    pub ifindex: u32,
    /// MAC address of the next-hop device (neighbour MAC).
    #[arg(long)]
    pub link_addr: MacAddr,
    /// MAC address of the local interface.
    #[arg(long)]
    pub hardware_addr: MacAddr,
    /// Network interface name.
    #[arg(long, short = 'd')]
    pub device: String,
    /// Neighbour table name. Defaults to "static".
    #[arg(long, add = ArgValueCandidates::new(table_candidates))]
    pub table: Option<String>,
    /// Priority for this entry (lower wins). Defaults to the table's
    /// default priority.
    #[arg(long)]
    pub priority: Option<u32>,
}

#[derive(Debug, Clone, Parser)]
pub struct RemoveCmd {
    /// Next-hop IP address(es) to remove.
    #[arg(required = true)]
    pub next_hops: Vec<IpAddr>,
    /// Remove exact keys at this index, including zero for unscoped entries.
    #[arg(long)]
    pub ifindex: Option<u32>,
    /// Neighbour table name. Defaults to "static".
    #[arg(long, add = ArgValueCandidates::new(table_candidates))]
    pub table: Option<String>,
}

#[derive(Debug, Clone, Parser)]
pub struct CreateTableCmd {
    /// Neighbour table name.
    pub name: String,
    /// Default priority for entries in this table.
    #[arg(long)]
    pub default_priority: u32,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateTableCmd {
    /// Neighbour table name.
    #[arg(add = ArgValueCandidates::new(table_candidates))]
    pub name: String,
    /// New default priority for entries in this table.
    #[arg(long)]
    pub default_priority: u32,
}

#[derive(Debug, Clone, Parser)]
pub struct RemoveTableCmd {
    /// Table name.
    #[arg(add = ArgValueCandidates::new(table_candidates))]
    pub name: String,
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::Show(args) => show_neighbours(&mut service, args).await,
        ModeCmd::Add(args) => update_neighbour(&mut service, args).await,
        ModeCmd::Remove(args) => remove_neighbours(&mut service, args).await,
        ModeCmd::Table(cmd) => match cmd.action {
            TableAction::Show => list_tables(&mut service).await,
            TableAction::Create(args) => create_table(&mut service, args).await,
            TableAction::Update(args) => update_table(&mut service, args).await,
            TableAction::Remove(args) => remove_table(&mut service, args).await,
        },
    }
}

type NeighbourService = Service<NeighbourServiceClient<LayeredChannel>>;

async fn show_neighbours(service: &mut NeighbourService, cmd: ShowCmd) -> Result<(), Error> {
    let request = ListNeighboursRequest {
        table: cmd.table.clone().unwrap_or_default(),
    };
    let resource = cmd.table.as_ref().map(|table| format!("table '{table}'"));

    let response = service
        .unary_with(
            "show",
            request,
            service.not_found("show", resource.as_deref().unwrap_or("requested table")),
            async |client, request| client.list(request).await,
        )
        .await?;

    output::data(
        || &response.neighbours,
        || {
            if response.neighbours.is_empty() {
                match &cmd.table {
                    Some(table) => output::empty(format_args!("No neighbours found for table '{table}'.")),
                    None => output::empty(format_args!("No neighbours found.")),
                }
                return;
            }

            let mut entries: Vec<&ProtoNeighbourEntry> = response.neighbours.iter().collect();
            entries.sort_by_key(|entry| {
                let next_hop = entry
                    .next_hop
                    .as_ref()
                    .and_then(|addr| IpAddr::try_from(addr).ok())
                    .map(|addr| addr.to_canonical());
                (entry.state, next_hop, entry.ifindex)
            });
            print_table_from_entries(entries);
        },
    );

    Ok(())
}

async fn update_neighbour(service: &mut NeighbourService, cmd: AddCmd) -> Result<(), Error> {
    let table = cmd.table.clone().unwrap_or_else(|| "static".to_owned());

    let request = UpdateNeighboursRequest {
        table: cmd.table.clone().unwrap_or_default(),
        entries: vec![ProtoNeighbourEntry {
            next_hop: Some(IpAddress::from(cmd.next_hop)),
            link_addr: Some(MacAddress::from(cmd.link_addr)),
            hardware_addr: Some(MacAddress::from(cmd.hardware_addr)),
            priority: cmd.priority.unwrap_or_default(),
            device: cmd.device.clone(),
            ifindex: cmd.ifindex,
            ..Default::default()
        }],
    };

    service
        .unary_with(
            "add",
            request,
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

fn removal_request(cmd: &RemoveCmd) -> RemoveNeighboursRequest {
    let mut request = RemoveNeighboursRequest {
        table: cmd.table.clone().unwrap_or_default(),
        ..Default::default()
    };
    for next_hop in cmd.next_hops.iter().copied().map(IpAddress::from) {
        match cmd.ifindex {
            Some(ifindex) => request.keys.push(NeighbourKey {
                next_hop: Some(next_hop),
                ifindex,
            }),
            None => request.next_hops.push(next_hop),
        }
    }

    request
}

async fn remove_neighbours(service: &mut NeighbourService, cmd: RemoveCmd) -> Result<(), Error> {
    let table = cmd.table.as_deref().unwrap_or("static");
    let request = removal_request(&cmd);
    service
        .unary_with(
            "remove",
            request,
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

async fn list_tables(service: &mut NeighbourService) -> Result<(), Error> {
    let response = service
        .unary("list tables", ListNeighbourTablesRequest {}, async |client, request| {
            client.list_tables(request).await
        })
        .await?;

    output::data(
        || &response.tables,
        || {
            if response.tables.is_empty() {
                output::empty_with_hint(
                    format_args!("No neighbour tables found."),
                    format_args!(
                        "create one with 'yanet-cli-operator-neighbour table create <name> --default-priority <n>'"
                    ),
                );
                return;
            }

            let entries: Vec<&NeighbourTableInfo> = response.tables.iter().collect();
            print_table_from_entries(entries);
        },
    );

    Ok(())
}

async fn create_table(service: &mut NeighbourService, cmd: CreateTableCmd) -> Result<(), Error> {
    let request = CreateNeighbourTableRequest {
        name: cmd.name.clone(),
        default_priority: cmd.default_priority,
    };

    service
        .unary("create table", request, async |client, request| {
            client.create_table(request).await
        })
        .await?;

    output::success("create table", format_args!("Created table '{}'.", cmd.name));

    Ok(())
}

async fn update_table(service: &mut NeighbourService, cmd: UpdateTableCmd) -> Result<(), Error> {
    let request = UpdateNeighbourTableRequest {
        name: cmd.name.clone(),
        default_priority: cmd.default_priority,
    };

    service
        .unary_with(
            "update table",
            request,
            service.not_found("update table", &format!("table '{}'", cmd.name)),
            async |client, request| client.update_table(request).await,
        )
        .await?;

    output::success(
        "update table",
        format_args!(
            "Updated table '{}' (default priority {}).",
            cmd.name, cmd.default_priority
        ),
    );

    Ok(())
}

async fn remove_table(service: &mut NeighbourService, cmd: RemoveTableCmd) -> Result<(), Error> {
    let request = RemoveNeighbourTableRequest { name: cmd.name.clone() };

    service
        .unary_with(
            "remove table",
            request,
            service.not_found("remove table", &format!("table '{}'", cmd.name)),
            async |client, request| client.remove_table(request).await,
        )
        .await?;

    output::success("remove table", format_args!("Removed table '{}'.", cmd.name));

    Ok(())
}

/// Returns the proto-defined name for a `NeighbourState` discriminant,
/// stripped of its `NUD_` prefix (e.g. `"REACHABLE"`).
///
/// An unrecognized discriminant falls back to `NeighbourState::NudUnknown`.
fn state_name(value: i32) -> &'static str {
    let state = NeighbourState::try_from(value).unwrap_or(NeighbourState::NudUnknown);

    serde_with::short_name(state.as_str_name(), "NUD_")
}

/// Serializes the `state` field of `NeighbourEntry` as its proto-defined
/// name (e.g. `"REACHABLE"`) instead of the raw `i32` enum discriminant.
pub fn serialize_neighbour_state<S>(value: &i32, serializer: S) -> Result<S::Ok, S::Error>
where
    S: serde::Serializer,
{
    serializer.serialize_str(state_name(*value))
}

fn age(updated_at: i64) -> String {
    humanfmt::age_since(updated_at, SystemTime::now())
}

impl Tabled for ProtoNeighbourEntry {
    const LENGTH: usize = 9;

    fn fields(&self) -> Vec<Cow<'_, str>> {
        vec![
            Cow::Owned(self.next_hop.clone().unwrap_or_default().to_string()),
            Cow::Owned(self.ifindex.to_string()),
            Cow::Owned(self.link_addr.unwrap_or_default().to_string()),
            Cow::Owned(self.hardware_addr.unwrap_or_default().to_string()),
            Cow::Borrowed(self.device.as_str()),
            Cow::Borrowed(state_name(self.state)),
            Cow::Owned(age(self.updated_at)),
            Cow::Borrowed(self.source.as_str()),
            Cow::Owned(self.priority.to_string()),
        ]
    }

    fn headers() -> Vec<Cow<'static, str>> {
        vec![
            Cow::Borrowed("NEXTHOP"),
            Cow::Borrowed("IFINDEX"),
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

impl Tabled for NeighbourTableInfo {
    const LENGTH: usize = 4;

    fn fields(&self) -> Vec<Cow<'_, str>> {
        vec![
            Cow::Borrowed(self.name.as_str()),
            Cow::Owned(self.default_priority.to_string()),
            Cow::Owned(self.entry_count.to_string()),
            Cow::Owned(self.built_in.to_string()),
        ]
    }

    fn headers() -> Vec<Cow<'static, str>> {
        vec![
            Cow::Borrowed("NAME"),
            Cow::Borrowed("DEFAULT PRIORITY"),
            Cow::Borrowed("ENTRIES"),
            Cow::Borrowed("BUILT-IN"),
        ]
    }
}

fn table_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        Ok(client
            .list_tables(ListNeighbourTablesRequest {})
            .await?
            .into_inner()
            .tables
            .into_iter()
            .map(|table| table.name)
            .collect())
    })
}

#[cfg(test)]
mod test {
    use super::*;

    /// Verifies that an explicit zero removes only the unscoped key.
    #[test]
    fn removal_distinguishes_omitted_and_explicit_indices() {
        let address = "fe80::2".parse::<IpAddr>().unwrap();
        let legacy = RemoveCmd::parse_from(["remove", "fe80::2"]);
        let request = removal_request(&legacy);
        assert_eq!(request.next_hops, [IpAddress::from(address)]);
        assert!(request.keys.is_empty());
        for ifindex in [0, 101] {
            let cmd = RemoveCmd::parse_from(["remove", "fe80::2", "--ifindex", &ifindex.to_string()]);
            let request = removal_request(&cmd);
            assert!(request.next_hops.is_empty());
            assert_eq!(request.keys, [NeighbourKey {
                next_hop: Some(IpAddress::from(address)),
                ifindex,
            }]);
        }
    }

    /// Pins the JSON shape of a serialized `NeighbourEntry`.
    ///
    /// `next_hop`/`link_addr` need no `serialize_with` override, since
    /// commonpb's own `Serialize` impl already renders them as plain address
    /// strings. `state` does need one, via `serialize_neighbour_state`.
    #[test]
    fn neighbour_entry_serializes_addresses_as_strings_and_state_as_its_name() {
        let entry = ProtoNeighbourEntry {
            next_hop: Some(IpAddress::from(IpAddr::V4(core::net::Ipv4Addr::new(192, 0, 2, 1)))),
            link_addr: Some("aa:bb:cc:dd:ee:ff".parse::<MacAddress>().unwrap()),
            state: NeighbourState::NudReachable as i32,
            ..Default::default()
        };

        let json = serde_json::to_string(&entry).unwrap();

        assert_eq!(
            r#"{"next_hop":"192.0.2.1","link_addr":"aa:bb:cc:dd:ee:ff","hardware_addr":null,"state":"REACHABLE","updated_at":0,"source":"","priority":0,"device":"","ifindex":0}"#,
            json
        );
    }
}
