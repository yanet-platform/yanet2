//! CLI for YANET route operator (neighbour-side commands).
//!
//! Connects to a gRPC endpoint exposing the operator's NeighbourService
//! (the operator process directly, or the gateway once registration
//! has propagated) and drives the operator-owned neighbour tables.

use core::net::IpAddr;

use clap::Parser;
use clap_complete::engine::ArgValueCandidates;
use netip::MacAddr;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    errors::Error,
};

mod entry;
mod table;
mod wire {
    include!(concat!(env!("OUT_DIR"), "/neighbour_client.rs"));
}

use self::{
    table::table_candidates,
    wire::{
        common::commonfb::v_1 as net, neighbour_service_client::NeighbourServiceClient,
        neighbour_service_server::SERVICE_NAME, operators::route::operatorfb::v_1 as fb,
    },
};

type NeighbourService = Service<NeighbourServiceClient<LayeredChannel>>;

fn client(channel: LayeredChannel) -> NeighbourServiceClient<LayeredChannel> {
    NeighbourServiceClient::new(channel)
        .max_decoding_message_size(256 * 1024 * 1024)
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
        ModeCmd::Show(args) => entry::show_neighbours(&mut service, args).await,
        ModeCmd::Add(args) => entry::update_neighbour(&mut service, args).await,
        ModeCmd::Remove(args) => entry::remove_neighbours(&mut service, args).await,
        ModeCmd::Table(cmd) => match cmd.action {
            TableAction::Show => table::list_tables(&mut service).await,
            TableAction::Create(args) => table::create_table(&mut service, args).await,
            TableAction::Update(args) => table::update_table(&mut service, args).await,
            TableAction::Remove(args) => table::remove_table(&mut service, args).await,
        },
    }
}
