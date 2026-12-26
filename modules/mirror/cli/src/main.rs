use std::path::PathBuf;

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use flatbuffers::FlatBufferBuilder;
use rules::Config;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{self, LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
    yaml,
};

mod config;
mod wire {
    include!(concat!(env!("OUT_DIR"), "/mirror_client.rs"));
}

use self::wire::{
    common::{commonfb::v_1 as net, filterfb::v_1 as filter},
    mirror_service_client::MirrorServiceClient,
    mirror_service_server::SERVICE_NAME,
    modules::mirror::controlplane::mirrorfb::v_1 as fb,
};

/// Manages mirror module configs.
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
    /// Delete a config.
    Delete(DeleteCmd),
    /// Create or replace a config.
    Update(UpdateCmd),
    /// Show a config.
    Show(ShowCmd),
    /// List configs.
    List,
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::Delete(..) => "delete",
            Self::Update(..) => "update",
            Self::Show(..) => "show",
            Self::List => "list",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct ShowCmd {
    /// The name of the module config to show.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct DeleteCmd {
    /// The name of the module config to delete.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config: String,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateCmd {
    /// The name of the module config to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config: String,
    /// Path to the module configuration in YAML.
    ///
    /// The file uses the document that `show` prints and the generic
    /// operator reads. Each rule has an `action`, `devices` as
    /// named objects, family-typed `sources4/6` and `destinations4/6`
    /// networks, a mode by its declared name or number. An undeclared mode
    /// number, which `show` still prints raw, is refused. The `name` may
    /// be omitted, it is then taken from `--name`, and a file naming
    /// another config is refused.
    #[arg(value_name = "PATH")]
    pub file: PathBuf,
}

fn client(channel: LayeredChannel) -> MirrorServiceClient<LayeredChannel> {
    MirrorServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

type MirrorService = Service<MirrorServiceClient<LayeredChannel>>;

async fn show_config(service: &mut MirrorService, cmd: ShowCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.config_name));
    let root = fb::ShowConfigRequest::create(&mut builder, &fb::ShowConfigRequestArgs { name });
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
                serde_yaml::to_string(&response).expect("mirror config YAML serialization must not fail")
            );

            if response.rules().unwrap_or_default().is_empty() {
                output::empty_with_hint(
                    format_args!("No mirror rules found for '{}'.", cmd.config_name),
                    format_args!("create one with 'yanet-cli-mirror update --name <name> <path>'"),
                );
            }
        },
    );

    Ok(())
}

fn list_request() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
}

async fn list_configs(service: &mut MirrorService) -> Result<(), Error> {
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
                format_args!("No mirror configurations found."),
                format_args!("create one with 'yanet-cli-mirror update --name <name> <path>'"),
            )
        },
    );

    Ok(())
}

async fn delete_config(service: &mut MirrorService, cmd: DeleteCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.config));
    let root = fb::DeleteConfigRequest::create(&mut builder, &fb::DeleteConfigRequestArgs { name });
    service
        .unary_with(
            "delete",
            FlatRequest::finish(builder, root),
            service.not_found("delete", &format!("config '{}'", cmd.config)),
            async |client, request| client.delete_config(request).await,
        )
        .await?;

    output::success("delete", format_args!("Deleted config '{}'.", cmd.config));

    Ok(())
}

async fn update_config(
    service: &mut MirrorService,
    cmd: UpdateCmd,
    request: FlatRequest<fb::UpdateConfigRequest<'static>>,
) -> Result<(), Error> {
    service
        .unary("update", request, async |client, request| {
            client.update_config(request).await
        })
        .await?;

    output::success("update", format_args!("Updated config '{}'.", cmd.config));

    Ok(())
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();

    // The update file is read and bound before the connection, so bad
    // local input fails deterministically with or without a reachable
    // gateway.
    let update = match &cmd.mode {
        ModeCmd::Update(update) => {
            let endpoint = client::resolve_label(&cmd.globals.connection, action)?;
            let mut request: Config = yaml::load_document(&update.file)
                .map_err(|err| Error::invalid_argument("update", endpoint.clone(), err.to_string()))?;
            yaml::bind_name(&mut request.name, &update.config)
                .map_err(|err| Error::invalid_argument("update", endpoint, err))?;
            Some(config::pack(&request))
        }
        _ => None,
    };

    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::Delete(cmd) => delete_config(&mut service, cmd).await,
        ModeCmd::Update(cmd) => {
            let request = update.expect("prepared for the update mode");
            update_config(&mut service, cmd, request).await
        }
        ModeCmd::Show(cmd) => show_config(&mut service, cmd).await,
        ModeCmd::List => list_configs(&mut service).await,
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
