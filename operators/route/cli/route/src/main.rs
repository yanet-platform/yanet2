//! CLI for YANET route operator (route-side commands).
//!
//! Connects to a gRPC endpoint exposing the operator's `RouteService`
//! (the operator process directly, or the gateway once registration
//! has propagated) and drives the operator-owned RIB.

use core::net::IpAddr;

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use commonpb::pb::IpPrefix;
use netip::{Contiguous, IpNetwork};
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
};

use crate::operatorpb::{
    CountMplsRoutesRequest, DeleteMplsRouteRequest, DeleteRouteRequest, FlushRoutesRequest, InsertMplsRouteRequest,
    InsertRouteRequest, ListConfigsRequest, LookupMplsRouteRequest, LookupRouteRequest, RouteSourceId,
    ShowRoutesRequest, route_service_client::RouteServiceClient, route_service_server::SERVICE_NAME,
};

mod render;

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod operatorpb {
    tonic::include_proto!("operators.route.operatorpb.v1");
}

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
    /// Manage the MPLS RIB.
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
    /// Update a route in a config.
    Update(MplsUpdateCmd),
    /// Withdraw a route from a config.
    Withdraw(MplsWithdrawCmd),
}

impl MplsCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::Count(..) => "mpls-count",
            Self::Lookup(..) => "mpls-lookup",
            Self::Update(..) => "mpls-update",
            Self::Withdraw(..) => "mpls-withdraw",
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
pub struct MplsUpdateCmd {
    /// Route config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Route prefix.
    #[arg(long = "prefix", short = 'p')]
    pub prefix: Contiguous<IpNetwork>,
    /// The IP address of the tunnel destination.
    #[arg(long = "dst")]
    pub dst_addr: IpAddr,
    /// The MPLS Label to encapsulate packets into.
    #[arg(long = "label", value_parser = clap::value_parser!(u32).range(0..=1_048_575))]
    pub mpls_label: u32,
    /// The IP address of the tunnel source.
    #[arg(long = "src")]
    pub src_addr: IpAddr,
    /// The ECMP weight, at least 1.
    #[arg(long = "weight", value_parser = clap::value_parser!(u64).range(1..))]
    pub weight: u64,
    /// Nexthop counter name.
    #[arg(long = "counter")]
    pub counter: String,
}

#[derive(Debug, Clone, Parser)]
pub struct MplsWithdrawCmd {
    /// Route config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Route prefix.
    #[arg(long = "prefix", short = 'p')]
    pub prefix: Contiguous<IpNetwork>,
    /// The IP address of the tunnel destination.
    #[arg(long = "dst")]
    pub dst_addr: IpAddr,
    /// The MPLS Label to encapsulate packets into.
    #[arg(long = "label", value_parser = clap::value_parser!(u32).range(0..=1_048_575))]
    pub mpls_label: u32,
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

#[derive(Debug, Clone, clap::ValueEnum)]
pub enum RouteSource {
    Static,
    Bird,
}

impl RouteSource {
    fn to_proto(&self) -> RouteSourceId {
        match self {
            Self::Static => RouteSourceId::Static,
            Self::Bird => RouteSourceId::Bird,
        }
    }

    fn as_str(&self) -> &'static str {
        match self {
            Self::Static => "static",
            Self::Bird => "bird",
        }
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn config_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        Ok(client.list_configs(ListConfigsRequest {}).await?.into_inner().configs)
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
        ModeCmd::Mpls(MplsCmd::Update(c)) => update_mpls_route(&mut service, c).await,
        ModeCmd::Mpls(MplsCmd::Withdraw(c)) => withdraw_mpls_route(&mut service, c).await,
    }
}

type RouteService = Service<RouteServiceClient<LayeredChannel>>;

async fn list_configs(service: &mut RouteService) -> Result<(), Error> {
    let response = service
        .unary("list", ListConfigsRequest {}, async |client, request| {
            client.list_configs(request).await
        })
        .await?;

    output::data(
        || &response.configs,
        || {
            display::print_names_with_hint(
                &response.configs,
                format_args!("No route configurations found."),
                format_args!("create one with 'yanet-cli-operator-route insert <prefix> --name <name> --via <addr>'"),
            )
        },
    );

    Ok(())
}

async fn show_routes(service: &mut RouteService, cmd: RouteShowCmd) -> Result<(), Error> {
    let request = ShowRoutesRequest {
        name: cmd.name.clone(),
        ipv4_only: cmd.ipv4,
        ipv6_only: cmd.ipv6,
    };

    let response = service
        .unary_with(
            "show",
            request,
            service.not_found("show", &format!("config '{}'", cmd.name)),
            async |client, request| client.show_routes(request).await,
        )
        .await?;

    output::data(|| &response.routes, || render::show_routes(&response.routes, &cmd.name));

    Ok(())
}

async fn lookup_route(service: &mut RouteService, cmd: RouteLookupCmd) -> Result<(), Error> {
    let request = LookupRouteRequest {
        name: cmd.name.clone(),
        ip_addr: Some(cmd.addr.into()),
    };

    let response = service
        .unary_with(
            "lookup",
            request,
            service.not_found("lookup", &format!("config '{}'", cmd.name)),
            async |client, request| client.lookup_route(request).await,
        )
        .await?;

    output::data(|| &response.routes, || render::lookup_route(&response.routes, cmd.addr));

    Ok(())
}

async fn insert_route(service: &mut RouteService, cmd: RouteInsertCmd) -> Result<(), Error> {
    let nexthop_addrs = cmd.nexthop_addrs.iter().copied().map(Into::into).collect();

    let request = InsertRouteRequest {
        name: cmd.name.clone(),
        prefix: Some(IpPrefix::from(cmd.prefix)),
        nexthop_addrs,
        do_flush: true,
        source_id: cmd.source.to_proto().into(),
    };

    service
        .unary("insert", request, async |client, request| {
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
            cmd.source.as_str()
        ),
    );

    Ok(())
}

async fn remove_route(service: &mut RouteService, cmd: RouteRemoveCmd) -> Result<(), Error> {
    let nexthop_addrs = cmd.nexthop_addrs.iter().copied().map(Into::into).collect();

    let request = DeleteRouteRequest {
        name: cmd.name.clone(),
        prefix: Some(IpPrefix::from(cmd.prefix)),
        nexthop_addrs,
        do_flush: true,
        source_id: cmd.source.to_proto().into(),
    };

    service
        .unary_with(
            "remove",
            request,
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
            cmd.source.as_str()
        ),
    );

    Ok(())
}

async fn flush_routes(service: &mut RouteService, cmd: RouteFlushCmd) -> Result<(), Error> {
    let request = FlushRoutesRequest { name: cmd.name.clone() };

    service
        .unary_with(
            "flush",
            request,
            service.not_found("flush", &format!("config '{}'", cmd.name)),
            async |client, request| client.flush_routes(request).await,
        )
        .await?;

    output::success("flush", format_args!("Flushed config '{}'.", cmd.name));

    Ok(())
}

async fn count_mpls_routes(service: &mut RouteService, cmd: MplsCountCmd) -> Result<(), Error> {
    let request = CountMplsRoutesRequest {
        name: cmd.name.clone(),
        ipv4_only: cmd.ipv4,
        ipv6_only: cmd.ipv6,
    };

    let response = service
        .unary_with(
            "mpls-count",
            request,
            service.not_found("mpls-count", &format!("config '{}'", cmd.name)),
            async |client, request| client.count_mpls_routes(request).await,
        )
        .await?;

    output::data(|| &response, || render::count_mpls_routes(&response));

    Ok(())
}

async fn lookup_mpls_route(service: &mut RouteService, cmd: MplsLookupCmd) -> Result<(), Error> {
    let request = LookupMplsRouteRequest {
        name: cmd.name.clone(),
        ip_addr: Some(cmd.addr.into()),
    };

    let response = service
        .unary_with(
            "mpls-lookup",
            request,
            service.not_found("mpls-lookup", &format!("config '{}'", cmd.name)),
            async |client, request| client.lookup_mpls_route(request).await,
        )
        .await?;

    output::data(
        || &response.routes,
        || render::lookup_mpls_route(&response.routes, cmd.addr),
    );

    Ok(())
}

async fn update_mpls_route(service: &mut RouteService, cmd: MplsUpdateCmd) -> Result<(), Error> {
    let request = InsertMplsRouteRequest {
        name: cmd.config_name.clone(),
        prefix: Some(IpPrefix::from(cmd.prefix)),
        destination: Some(cmd.dst_addr.into()),
        label: cmd.mpls_label,
        source: Some(cmd.src_addr.into()),
        weight: cmd.weight,
        counter: cmd.counter,
        do_flush: true,
    };

    service
        .unary("mpls-update", request, async |client, request| {
            client.insert_mpls_route(request).await
        })
        .await?;

    output::success(
        "mpls-update",
        format_args!("Updated route in config '{}'.", cmd.config_name),
    );

    Ok(())
}

async fn withdraw_mpls_route(service: &mut RouteService, cmd: MplsWithdrawCmd) -> Result<(), Error> {
    let request = DeleteMplsRouteRequest {
        name: cmd.config_name.clone(),
        prefix: Some(IpPrefix::from(cmd.prefix)),
        destination: Some(cmd.dst_addr.into()),
        label: cmd.mpls_label,
        do_flush: true,
    };

    // NotFound names either the config or the rule, so the server's message
    // is kept.
    service
        .unary("mpls-withdraw", request, async |client, request| {
            client.delete_mpls_route(request).await
        })
        .await?;

    output::success(
        "mpls-withdraw",
        format_args!("Withdrew route from config '{}'.", cmd.config_name),
    );

    Ok(())
}

/// Serializes the `source` field of `Route` as a lowercase string name
/// (e.g. `"static"`, `"bird"`) instead of the raw `i32` enum discriminant.
pub fn serialize_route_source<S>(value: &i32, serializer: S) -> Result<S::Ok, S::Error>
where
    S: serde::Serializer,
{
    serializer.serialize_str(&render::route_source_name(*value))
}
