//! CLI for YANET "route" module.

mod fib;

use std::path::PathBuf;

use clap::{CommandFactory, Parser, error::ErrorKind};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use flatbuffers::FlatBufferBuilder;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output::{self, CommonFormat},
    rpc::FlatRequest,
    yaml,
};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/route_client.rs"));
}

use self::{
    fib::{
        config::Config,
        render::{print_fib, print_hosts},
    },
    wire::{
        common::commonfb::v_1 as net, modules::route::controlplane::routefb::v_1 as fb,
        route_service_client::RouteServiceClient, route_service_server::SERVICE_NAME,
    },
};

/// Manages route module configs.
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
    /// FIB (Forwarding Information Base) operations.
    Fib(FibCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::Fib(cmd) => match &cmd.action {
                FibAction::List => "list",
                FibAction::Show(..) => "show",
                FibAction::Update(..) => "update",
                FibAction::Delete(..) => "delete",
            },
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct FibCmd {
    #[clap(subcommand)]
    pub action: FibAction,
}

#[derive(Debug, Clone, Parser)]
pub enum FibAction {
    /// List route module config names known to the route module shim.
    List,
    /// Show forwarding ranges or directly connected hosts.
    Show(FibShowCmd),
    /// Replace the FIB from YAML. Omitted entries or hosts are cleared.
    Update(FibUpdateCmd),
    /// Delete a config.
    Delete(FibDeleteCmd),
}

#[derive(Debug, Clone, Parser)]
pub struct FibUpdateCmd {
    /// Route module config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Path to the FIB YAML file.
    #[arg(value_name = "PATH")]
    pub file: PathBuf,
}

#[derive(Debug, Clone, Parser)]
pub struct FibDeleteCmd {
    /// Route module config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct FibShowCmd {
    /// Show only IPv4 FIB entries.
    #[arg(long, short = '4', conflicts_with = "ipv6")]
    pub ipv4: bool,
    /// Show only IPv6 FIB entries.
    #[arg(long, short = '6')]
    pub ipv6: bool,
    /// Route config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Show each range as the CIDR prefixes that cover it.
    #[arg(long)]
    pub cidr: bool,
    /// Show the directly connected hosts instead of the entries.
    #[arg(long, conflicts_with = "cidr")]
    pub hosts: bool,
}

fn client(channel: LayeredChannel) -> RouteServiceClient<LayeredChannel> {
    RouteServiceClient::new(channel)
        .max_decoding_message_size(256 * 1024 * 1024)
        .max_encoding_message_size(256 * 1024 * 1024)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn list_request() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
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

    // Only the human view decomposes address ranges into prefixes.
    if let ModeCmd::Fib(FibCmd { action: FibAction::Show(show) }) = &cmd.mode
        && show.cidr
        && cmd.globals.format == CommonFormat::Json
    {
        Cmd::command()
            .error(
                ErrorKind::ArgumentConflict,
                "--cidr cannot be used with '--format json'",
            )
            .exit();
    }

    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::Fib(cmd) => match cmd.action {
            FibAction::List => list_fibs(&mut service).await,
            FibAction::Show(cmd) => show_fib(&mut service, cmd).await,
            FibAction::Update(cmd) => update_fib(&mut service, cmd).await,
            FibAction::Delete(cmd) => delete_fib(&mut service, cmd).await,
        },
    }
}

type RouteService = Service<RouteServiceClient<LayeredChannel>>;

async fn update_fib(service: &mut RouteService, cmd: FibUpdateCmd) -> Result<(), Error> {
    let config: Config = yaml::load(&cmd.file).map_err(|err| service.invalid("update", err.to_string()))?;
    let (entry_count, host_count) = config.counts();
    let request = config.pack(&cmd.config_name);
    service
        .unary("update", request, async |client, request| {
            client.update_fib(request).await
        })
        .await?;

    output::success(
        "update",
        format_args!(
            "Updated config '{}' ({} entries, {} hosts).",
            cmd.config_name, entry_count, host_count
        ),
    );
    Ok(())
}

async fn delete_fib(service: &mut RouteService, cmd: FibDeleteCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.config_name));
    let root = fb::DeleteConfigRequest::create(&mut builder, &fb::DeleteConfigRequestArgs { name });
    let request = FlatRequest::finish(builder, root);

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

async fn list_fibs(service: &mut RouteService) -> Result<(), Error> {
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
                format_args!("No FIB configurations found."),
                format_args!("create one with 'yanet-cli-route fib update --name <name> <path>'"),
            )
        },
    );
    Ok(())
}

async fn show_fib(service: &mut RouteService, cmd: FibShowCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let args = fb::ShowFIBRequestArgs {
        name: Some(builder.create_string(&cmd.config_name)),
        ipv4_only: cmd.ipv4,
        ipv6_only: cmd.ipv6,
    };
    let root = fb::ShowFIBRequest::create(&mut builder, &args);
    let request = FlatRequest::finish(builder, root);

    let response = service
        .unary_with(
            "show",
            request,
            service.not_found("show", &format!("config '{}'", cmd.config_name)),
            async |client, request| client.show_fib(request).await,
        )
        .await?;
    if cmd.hosts {
        let hosts = response.root().hosts().unwrap_or_default();
        output::paged(
            || hosts,
            || {
                if hosts.is_empty() {
                    output::empty(format_args!("No hosts found for '{}'.", cmd.config_name));
                    return;
                }

                print_hosts(hosts.iter());
            },
        );
        return Ok(());
    }

    let entries = response.root().entries().unwrap_or_default();
    output::paged(
        || entries,
        || {
            if entries.is_empty() {
                output::empty(format_args!("No FIB entries found for '{}'.", cmd.config_name));
                return;
            }

            print_fib(entries.iter(), cmd.cidr);
        },
    );

    Ok(())
}
