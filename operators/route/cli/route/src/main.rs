//! CLI for YANET route operator (route-side commands).
//!
//! Connects to a gRPC endpoint exposing the operator's `RouteService`
//! (the operator process directly, or the gateway once registration
//! has propagated) and drives the operator-owned RIB.

use core::net::IpAddr;

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use flatbuffers::FlatBufferBuilder;
use netip::{Contiguous, IpNetwork};
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

mod network;
mod render;
#[expect(
    clippy::unnecessary_cast,
    reason = "flatc 26.12.11 emits identity pointer casts for one-byte fields in inline route updates"
)]
mod wire {
    include!(concat!(env!("OUT_DIR"), "/route_client.rs"));
}

use self::{
    network::{pack_address, pack_prefix},
    wire::{
        common::commonfb::v_1 as net, operators::route::operatorfb::v_1 as fb,
        route_service_client::RouteServiceClient, route_service_server::SERVICE_NAME,
    },
};

fn client(channel: LayeredChannel) -> RouteServiceClient<LayeredChannel> {
    RouteServiceClient::new(channel)
        .max_decoding_message_size(256 * 1024 * 1024)
        .max_encoding_message_size(256 * 1024 * 1024)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// Manages the RIB of the route operator.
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
    /// List all RIB configurations known to the operator.
    List,
    /// Show routes currently stored in RIB.
    Show(RouteShowCmd),
    /// Perform RIB route lookup.
    Lookup(RouteLookupCmd),
    /// Insert a unicast static route.
    Insert(RouteInsertCmd),
    /// Remove a unicast static route.
    Remove(RouteRemoveCmd),
    /// Flush RIB to FIB for a configuration.
    Flush(RouteFlushCmd),
    /// Read the MPLS RIB.
    #[command(subcommand, flatten_help = true)]
    Mpls(MplsCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::List => "list",
            Self::Show(..) => "show",
            Self::Lookup(..) => "lookup",
            Self::Insert(..) => "insert",
            Self::Remove(..) => "remove",
            Self::Flush(..) => "flush",
            Self::Mpls(cmd) => cmd.action(),
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub enum MplsCmd {
    /// Count the prefixes, published tunnels and routes per source of the
    /// MPLS RIB.
    Count(MplsCountCmd),
    /// Perform MPLS RIB route lookup.
    Lookup(MplsLookupCmd),
}

impl MplsCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::Count(..) => "mpls-count",
            Self::Lookup(..) => "mpls-lookup",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct MplsCountCmd {
    /// Count only routes to IPv4 prefixes.
    #[arg(long, short = '4', conflicts_with = "ipv6")]
    pub ipv4: bool,
    /// Count only routes to IPv6 prefixes.
    #[arg(long, short = '6')]
    pub ipv6: bool,
    /// Configuration name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct MplsLookupCmd {
    /// IP address to look up.
    pub addr: IpAddr,
    /// Configuration name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteShowCmd {
    /// Show only IPv4 routes.
    #[arg(long, short = '4', conflicts_with = "ipv6")]
    pub ipv4: bool,
    /// Show only IPv6 routes.
    #[arg(long, short = '6')]
    pub ipv6: bool,
    /// Configuration name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteLookupCmd {
    /// IP address to look up.
    pub addr: IpAddr,
    /// Configuration name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteInsertCmd {
    /// Destination prefix in CIDR notation.
    pub prefix: Contiguous<IpNetwork>,
    /// Configuration name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub name: String,
    /// Next-hop IP address(es); repeat `--via` to specify multiple nexthops for
    /// ECMP.
    #[arg(long = "via", required = true)]
    pub nexthop_addrs: Vec<IpAddr>,
    /// Route source type (static or bird). Defaults to static.
    #[arg(long = "source", default_value = "static")]
    pub source: RouteSource,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteRemoveCmd {
    /// Destination prefix in CIDR notation.
    pub prefix: Contiguous<IpNetwork>,
    /// Configuration name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub name: String,
    /// Next-hop IP address(es); repeat `--via` to specify multiple nexthops for
    /// ECMP.
    #[arg(long = "via", required = true)]
    pub nexthop_addrs: Vec<IpAddr>,
    /// Route source type (static or bird). Defaults to static.
    #[arg(long = "source", default_value = "static")]
    pub source: RouteSource,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteFlushCmd {
    /// Configuration name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub name: String,
}

#[derive(Debug, Clone, Copy, clap::ValueEnum)]
pub enum RouteSource {
    Static,
    Bird,
}

impl From<RouteSource> for fb::RouteSourceID {
    fn from(source: RouteSource) -> Self {
        match source {
            RouteSource::Static => Self::ROUTE_SOURCE_ID_STATIC,
            RouteSource::Bird => Self::ROUTE_SOURCE_ID_BIRD,
        }
    }
}

impl fb::RouteSourceID {
    fn as_str(self) -> &'static str {
        match self {
            Self::ROUTE_SOURCE_ID_STATIC => "static",
            Self::ROUTE_SOURCE_ID_BIRD => "bird",
            _ => "unknown",
        }
    }
}

impl serde::Serialize for fb::RouteSourceID {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(self.as_str())
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn config_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        let response = client.list_configs(list_request()).await?.into_inner();
        Ok(response
            .root()
            .configs()
            .unwrap_or_default()
            .iter()
            .map(str::to_owned)
            .collect())
    })
}

/// Run the requested subcommand.
///
/// Returns `Ok(())` when the RPC succeeded, `Err(_)` on transport or RPC
/// failure.
async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::List => list_configs(&mut service).await,
        ModeCmd::Show(c) => show_routes(&mut service, c).await,
        ModeCmd::Lookup(c) => lookup_route(&mut service, c).await,
        ModeCmd::Insert(c) => insert_route(&mut service, c).await,
        ModeCmd::Remove(c) => remove_route(&mut service, c).await,
        ModeCmd::Flush(c) => flush_routes(&mut service, c).await,
        ModeCmd::Mpls(MplsCmd::Count(c)) => count_mpls_routes(&mut service, c).await,
        ModeCmd::Mpls(MplsCmd::Lookup(c)) => lookup_mpls_route(&mut service, c).await,
    }
}

type RouteService = Service<RouteServiceClient<LayeredChannel>>;

fn list_request() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
}

async fn list_configs(service: &mut RouteService) -> Result<(), Error> {
    let response = service
        .unary("list", list_request(), async |client, request| {
            client.list_configs(request).await
        })
        .await?;

    let configs = response.root().configs().unwrap_or_default();
    output::data(
        || configs,
        || {
            display::print_names_with_hint(
                configs.iter(),
                format_args!("No route configurations found."),
                format_args!("create one with 'yanet-cli-operator-route insert <prefix> --name <name> --via <addr>'"),
            )
        },
    );

    Ok(())
}

async fn show_routes(service: &mut RouteService, cmd: RouteShowCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let args = fb::ShowRoutesRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        ipv4_only: cmd.ipv4,
        ipv6_only: cmd.ipv6,
    };
    let root = fb::ShowRoutesRequest::create(&mut builder, &args);
    let response = service
        .unary_with(
            "show",
            FlatRequest::finish(builder, root),
            service.not_found("show", &format!("config '{}'", cmd.name)),
            async |client, request| client.show_routes(request).await,
        )
        .await?;

    let routes = response.root().routes().unwrap_or_default();
    output::data(|| routes, || render::show_routes(routes, &cmd.name));

    Ok(())
}

async fn lookup_route(service: &mut RouteService, cmd: RouteLookupCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let args = fb::LookupRouteRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        ip_addr: Some(pack_address(&mut builder, cmd.addr)),
    };
    let root = fb::LookupRouteRequest::create(&mut builder, &args);
    let response = service
        .unary_with(
            "lookup",
            FlatRequest::finish(builder, root),
            service.not_found("lookup", &format!("config '{}'", cmd.name)),
            async |client, request| client.lookup_route(request).await,
        )
        .await?;

    let routes = response.root().routes().unwrap_or_default();
    output::data(|| routes, || render::lookup_route(routes, cmd.addr));

    Ok(())
}

async fn insert_route(service: &mut RouteService, cmd: RouteInsertCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let hops: Vec<_> = cmd
        .nexthop_addrs
        .iter()
        .map(|&hop| pack_address(&mut builder, hop))
        .collect();
    let args = fb::InsertRouteRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        prefix: Some(pack_prefix(&mut builder, cmd.prefix)),
        nexthop_addrs: Some(builder.create_vector(&hops)),
        do_flush: true,
        source_id: cmd.source.into(),
    };
    let root = fb::InsertRouteRequest::create(&mut builder, &args);
    service
        .unary("insert", FlatRequest::finish(builder, root), async |client, request| {
            client.insert_route(request).await
        })
        .await?;

    let via = cmd
        .nexthop_addrs
        .iter()
        .map(|a| a.to_string())
        .collect::<Vec<_>>()
        .join(", ");

    output::success(
        "insert",
        format_args!(
            "Inserted {} via {} in config '{}' (source: {}).",
            cmd.prefix,
            via,
            cmd.name,
            fb::RouteSourceID::from(cmd.source).as_str()
        ),
    );

    Ok(())
}

async fn remove_route(service: &mut RouteService, cmd: RouteRemoveCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let hops: Vec<_> = cmd
        .nexthop_addrs
        .iter()
        .map(|&hop| pack_address(&mut builder, hop))
        .collect();
    let args = fb::DeleteRouteRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        prefix: Some(pack_prefix(&mut builder, cmd.prefix)),
        nexthop_addrs: Some(builder.create_vector(&hops)),
        do_flush: true,
        source_id: cmd.source.into(),
    };
    let root = fb::DeleteRouteRequest::create(&mut builder, &args);
    service
        .unary_with(
            "remove",
            FlatRequest::finish(builder, root),
            service.not_found("remove", &format!("config '{}'", cmd.name)),
            async |client, request| client.delete_route(request).await,
        )
        .await?;

    let via = cmd
        .nexthop_addrs
        .iter()
        .map(|a| a.to_string())
        .collect::<Vec<_>>()
        .join(", ");

    output::success(
        "remove",
        format_args!(
            "Removed {} via {} from config '{}' (source: {}).",
            cmd.prefix,
            via,
            cmd.name,
            fb::RouteSourceID::from(cmd.source).as_str()
        ),
    );

    Ok(())
}

async fn flush_routes(service: &mut RouteService, cmd: RouteFlushCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.name));
    let root = fb::FlushRoutesRequest::create(&mut builder, &fb::FlushRoutesRequestArgs { name });

    service
        .unary_with(
            "flush",
            FlatRequest::finish(builder, root),
            service.not_found("flush", &format!("config '{}'", cmd.name)),
            async |client, request| client.flush_routes(request).await,
        )
        .await?;

    output::success("flush", format_args!("Flushed config '{}'.", cmd.name));

    Ok(())
}

async fn count_mpls_routes(service: &mut RouteService, cmd: MplsCountCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let args = fb::CountMPLSRoutesRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        ipv4_only: cmd.ipv4,
        ipv6_only: cmd.ipv6,
    };
    let root = fb::CountMPLSRoutesRequest::create(&mut builder, &args);
    let response = service
        .unary_with(
            "mpls-count",
            FlatRequest::finish(builder, root),
            service.not_found("mpls-count", &format!("config '{}'", cmd.name)),
            async |client, request| client.count_mpls_routes(request).await,
        )
        .await?;

    let counts = response.root();
    output::data(|| counts, || render::count_mpls_routes(counts));

    Ok(())
}

async fn lookup_mpls_route(service: &mut RouteService, cmd: MplsLookupCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let args = fb::LookupMPLSRouteRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        ip_addr: Some(pack_address(&mut builder, cmd.addr)),
    };
    let root = fb::LookupMPLSRouteRequest::create(&mut builder, &args);
    let response = service
        .unary_with(
            "mpls-lookup",
            FlatRequest::finish(builder, root),
            service.not_found("mpls-lookup", &format!("config '{}'", cmd.name)),
            async |client, request| client.lookup_mpls_route(request).await,
        )
        .await?;

    let routes = response.root().routes().unwrap_or_default();
    output::data(|| routes, || render::lookup_mpls_route(routes, cmd.addr));

    Ok(())
}
