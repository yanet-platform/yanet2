use core::net::IpAddr;
use std::path::PathBuf;

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use config::{Config, Identity};
use flatbuffers::FlatBufferBuilder;
use serde::Serialize;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{self, LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

mod config;
mod wire {
    include!(concat!(env!("OUT_DIR"), "/unrdup_client.rs"));
}

use self::wire::{
    common::commonfb::v_1 as net, modules::unrdup::controlplane::unrdupfb::v_1 as fb,
    unrdup_service_client::UnrdupServiceClient, unrdup_service_server::SERVICE_NAME,
};

fn client(channel: LayeredChannel) -> UnrdupServiceClient<LayeredChannel> {
    UnrdupServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// Manages unrdup module configs.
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
    /// Show a config.
    Show(ShowConfigCmd),
    /// Create or replace a config.
    Update(UpdateConfigCmd),
    /// Delete a config.
    Delete(DeleteConfigCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::List => "list",
            Self::Show(..) => "show",
            Self::Update(..) => "update",
            Self::Delete(..) => "delete",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct ShowConfigCmd {
    /// Unrdup module name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Print only the configuration for reuse as update input.
    #[arg(long)]
    pub config_only: bool,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateConfigCmd {
    /// Unrdup module name to create or replace.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Revision from show (64 hex digits). Omit only for creation.
    #[arg(long, value_name = "HEX")]
    pub expected_revision: Option<Identity>,
    /// Path to the YAML file describing the whole configuration.
    #[arg(value_name = "PATH")]
    pub file: PathBuf,
}

#[derive(Debug, Clone, Parser)]
pub struct DeleteConfigCmd {
    /// Unrdup module name to delete.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Revision from show (64 hex digits).
    #[arg(long, value_name = "HEX")]
    pub expected_revision: Identity,
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();

    // Bad local input fails before opening a connection.
    let update = match &cmd.mode {
        ModeCmd::Update(update) => {
            let endpoint = client::resolve_label(&cmd.globals.connection, action)?;
            let request = config::load(&update.file, &update.config_name, update.expected_revision)
                .map_err(|err| Error::invalid_argument("update", endpoint, err.to_string()))?;
            Some(request)
        }
        _ => None,
    };

    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::List => list_configs(&mut service).await,
        ModeCmd::Show(cmd) => show_config(&mut service, cmd).await,
        ModeCmd::Update(_) => {
            let request = update.expect("prepared for the update mode");
            update_config(&mut service, request).await
        }
        ModeCmd::Delete(cmd) => delete_config(&mut service, cmd).await,
    }
}

type UnrdupService = Service<UnrdupServiceClient<LayeredChannel>>;

fn list_request() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
}

async fn list_configs(service: &mut UnrdupService) -> Result<(), Error> {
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
                format_args!("No unrdup configurations found."),
                format_args!("create one with 'yanet-cli-unrdup update --name <name> <path>'"),
            )
        },
    );

    Ok(())
}

async fn show_config(service: &mut UnrdupService, cmd: ShowConfigCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.config_name));
    let root = fb::ShowConfigRequest::create(
        &mut builder,
        &fb::ShowConfigRequestArgs { name, config_only: cmd.config_only },
    );
    let response = service
        .unary_with(
            "show",
            FlatRequest::finish(builder, root),
            service.not_found("show", &format!("config '{}'", cmd.config_name)),
            async |client, request| client.show_config(request).await,
        )
        .await?;

    let config = response
        .root()
        .config()
        .ok_or_else(|| service.invalid("show", "response carries no config"))?;
    let root = response.root();
    let config = Config::try_from(config).map_err(|e| service.invalid("show", e))?;
    let revision =
        Identity::try_from(root.revision().unwrap_or_default().bytes()).map_err(|e| service.invalid("show", e))?;
    if cmd.config_only {
        print_yaml(&config);
    } else {
        let observed = root
            .observed()
            .map(ObservationView::try_from)
            .transpose()
            .map_err(|e| service.invalid("show", e))?;
        print_yaml(&ShowView {
            name: cmd.config_name,
            config,
            revision,
            observed,
        });
    }
    Ok(())
}
fn print_yaml(value: &impl Serialize) {
    output::data(
        || value,
        || {
            print!(
                "{}",
                serde_yaml::to_string(value).expect("unrdup YAML serialization must not fail")
            )
        },
    );
}

#[derive(Debug, Serialize)]
struct BudgetView {
    vip: IpAddr,
    available: bool,
    fanout_ready: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    credit_milli: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    last_ms: Option<u64>,
}

#[derive(Serialize)]
struct ObservationView<'a> {
    generation: u64,
    adopted: bool,
    budgets: Vec<BudgetView>,
    counters: flatbuffers::Vector<'a, flatbuffers::ForwardsUOffset<fb::Counter<'a>>>,
}
impl<'a> TryFrom<fb::Observation<'a>> for ObservationView<'a> {
    type Error = &'static str;
    fn try_from(value: fb::Observation<'a>) -> Result<Self, Self::Error> {
        let mut budgets = Vec::new();
        for b in value.budgets().unwrap_or_default() {
            budgets.push(BudgetView {
                vip: IpAddr::try_from(b.vip().ok_or("budget carries no vip")?)?,
                available: b.available(),
                fanout_ready: b.fanout_ready(),
                credit_milli: b.credit_milli(),
                last_ms: b.last_ms(),
            });
        }
        Ok(Self {
            generation: value.generation(),
            adopted: value.adopted(),
            budgets,
            counters: value.counters().unwrap_or_default(),
        })
    }
}
#[derive(Serialize)]
struct ShowView<'a> {
    name: String,
    config: Config,
    revision: Identity,
    observed: Option<ObservationView<'a>>,
}
#[derive(Serialize)]
struct UpdateView {
    revision: Identity,
}

async fn update_config(
    service: &mut UnrdupService,
    request: FlatRequest<fb::UpdateConfigRequest<'static>>,
) -> Result<(), Error> {
    let response = service
        .unary("update", request, async |client, request| {
            client.update_config(request).await
        })
        .await?;

    let revision = Identity::try_from(response.root().revision().unwrap_or_default().bytes())
        .map_err(|e| service.invalid("update", e))?;
    print_yaml(&UpdateView { revision });

    Ok(())
}

async fn delete_config(service: &mut UnrdupService, cmd: DeleteConfigCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.config_name));
    let expected_revision = Some(builder.create_vector(&cmd.expected_revision.bytes()));
    let root = fb::DeleteConfigRequest::create(&mut builder, &fb::DeleteConfigRequestArgs { name, expected_revision });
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
