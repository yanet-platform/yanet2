//! CLI for YANET "route-mpls" module.

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod routemplspb {
    tonic::include_proto!("modules.route_mpls.controlplane.routemplspb.v1");
}

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use routemplspb::{
    CreateConfigRequest, DeleteConfigRequest, ListConfigsRequest, Rule, ShowConfigRequest,
    route_mpls_service_client::RouteMplsServiceClient, route_mpls_service_server::SERVICE_NAME,
};
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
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
    /// Create a config.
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
    /// Route config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteCreateCmd {
    /// Route config name.
    #[arg(long = "name", short = 'n')]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteDeleteCmd {
    /// Route config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

fn client(channel: LayeredChannel) -> RouteMplsServiceClient<LayeredChannel> {
    RouteMplsServiceClient::new(channel)
        .max_decoding_message_size(256 * 1024 * 1024)
        .max_encoding_message_size(256 * 1024 * 1024)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn config_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        Ok(client.list_configs(ListConfigsRequest {}).await?.into_inner().configs)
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

async fn list_configs(service: &mut RouteMplsService) -> Result<(), Error> {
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
                format_args!("No route-mpls configurations found."),
                format_args!("create one with 'yanet-cli-route-mpls create --name <name>'"),
            )
        },
    );

    Ok(())
}

async fn show_config(service: &mut RouteMplsService, cmd: RouteShowCmd) -> Result<(), Error> {
    let request = ShowConfigRequest { name: cmd.config_name.clone() };
    let response = service
        .unary_with(
            "show",
            request,
            service.not_found("show", &format!("config '{}'", cmd.config_name)),
            async |client, request| client.show_config(request).await,
        )
        .await?;

    output::data(
        || &response,
        || {
            print!(
                "{}",
                serde_yaml::to_string(&response).expect("route-mpls config YAML serialization must not fail")
            );

            if response.rules.is_empty() {
                output::empty(format_args!("No route-mpls rules found for '{}'.", cmd.config_name));
            }
        },
    );

    Ok(())
}

async fn create_config(service: &mut RouteMplsService, cmd: RouteCreateCmd) -> Result<(), Error> {
    let request = CreateConfigRequest {
        name: cmd.config_name.clone(),
        rules: Vec::<Rule>::new(),
    };
    service
        .unary("create", request, async |client, request| {
            client.create_config(request).await
        })
        .await?;

    output::success("create", format_args!("Created config '{}'.", cmd.config_name));

    Ok(())
}

async fn delete_config(service: &mut RouteMplsService, cmd: RouteDeleteCmd) -> Result<(), Error> {
    let request = DeleteConfigRequest { name: cmd.config_name.clone() };
    service
        .unary_with(
            "delete",
            request,
            service.not_found("delete", &format!("config '{}'", cmd.config_name)),
            async |client, request| client.delete_config(request).await,
        )
        .await?;

    output::success("delete", format_args!("Deleted config '{}'.", cmd.config_name));

    Ok(())
}
