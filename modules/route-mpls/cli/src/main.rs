//! CLI for YANET "route-mpls" module.

use std::path::PathBuf;

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use flatbuffers::FlatBufferBuilder;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
    yaml,
};

mod config;
mod wire {
    include!(concat!(env!("OUT_DIR"), "/routempls_client.rs"));
}

use self::{
    config::RulesConfig,
    wire::{
        common::commonfb::v_1 as net, modules::route_mpls::controlplane::routemplsfb::v_1 as fb,
        route_mpls_service_client::RouteMplsServiceClient, route_mpls_service_server::SERVICE_NAME,
    },
};

/// Manages route-mpls module configs.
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
    /// List configs.
    List,
    /// Show the MPLS routes of a config.
    Show(RouteShowCmd),
    /// Replace the rules of a config with those of a YAML file, creating the
    /// config when it is missing.
    Create(RouteCreateCmd),
    /// Delete a config.
    Delete(RouteDeleteCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::List => "list",
            Self::Show(..) => "show",
            Self::Create(..) => "create",
            Self::Delete(..) => "delete",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct RouteShowCmd {
    /// Show only rules of IPv4 prefixes.
    #[arg(long, short = '4', conflicts_with = "ipv6")]
    pub ipv4: bool,
    /// Show only rules of IPv6 prefixes.
    #[arg(long, short = '6')]
    pub ipv6: bool,
    /// Route config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteCreateCmd {
    /// Route config name.
    #[arg(long = "name", short = 'n')]
    pub config_name: String,
    /// Path to the rules YAML file, in the shape `show` prints.
    #[arg(value_name = "PATH")]
    pub file: PathBuf,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteDeleteCmd {
    /// Route config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

fn client(channel: LayeredChannel) -> RouteMplsServiceClient<LayeredChannel> {
    const MESSAGE_LIMIT: usize = 256 * 1024 * 1024;
    RouteMplsServiceClient::new(channel)
        .max_decoding_message_size(MESSAGE_LIMIT)
        .max_encoding_message_size(MESSAGE_LIMIT)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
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

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::List => list_configs(&mut service).await,
        ModeCmd::Show(cmd) => show_config(&mut service, cmd).await,
        ModeCmd::Create(cmd) => create_config(&mut service, cmd).await,
        ModeCmd::Delete(cmd) => delete_config(&mut service, cmd).await,
    }
}

type RouteMplsService = Service<RouteMplsServiceClient<LayeredChannel>>;

fn list_request() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
}

async fn list_configs(service: &mut RouteMplsService) -> Result<(), Error> {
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
                format_args!("No route-mpls configurations found."),
                format_args!("create one with 'yanet-cli-route-mpls create --name <name> <path>'"),
            )
        },
    );

    Ok(())
}

async fn show_config(service: &mut RouteMplsService, cmd: RouteShowCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let args = fb::ShowConfigRequestArgs {
        name: Some(builder.create_string(&cmd.config_name)),
        ipv4_only: cmd.ipv4,
        ipv6_only: cmd.ipv6,
    };
    let root = fb::ShowConfigRequest::create(&mut builder, &args);
    let response = service
        .unary_with(
            "show",
            FlatRequest::finish(builder, root),
            service.not_found("show", &format!("config '{}'", cmd.config_name)),
            async |client, request| client.show_config(request).await,
        )
        .await?;

    let response = response.root();
    output::data(
        || response,
        || {
            print!(
                "{}",
                serde_yaml::to_string(&response).expect("route-mpls config YAML serialization must not fail")
            );

            if response.rules().unwrap_or_default().is_empty() {
                output::empty(format_args!("No route-mpls rules found for '{}'.", cmd.config_name));
            }
        },
    );

    Ok(())
}

async fn create_config(service: &mut RouteMplsService, cmd: RouteCreateCmd) -> Result<(), Error> {
    let config: RulesConfig = yaml::load(&cmd.file).map_err(|err| service.invalid("create", err.to_string()))?;
    let rule_count = config.len();
    let request = config.pack(&cmd.config_name);
    service
        .unary("create", request, async |client, request| {
            client.create_config(request).await
        })
        .await?;

    output::success(
        "create",
        format_args!("Replaced config '{}' ({} rules).", cmd.config_name, rule_count),
    );

    Ok(())
}

async fn delete_config(service: &mut RouteMplsService, cmd: RouteDeleteCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.config_name));
    let root = fb::DeleteConfigRequest::create(&mut builder, &fb::DeleteConfigRequestArgs { name });
    service
        .unary_with(
            "delete",
            FlatRequest::finish(builder, root),
            service.not_found("delete", &format!("config '{}'", cmd.config_name)),
            async |client, request| client.delete_config(request).await,
        )
        .await?;

    output::success("delete", format_args!("Deleted config '{}'.", cmd.config_name));

    Ok(())
}
