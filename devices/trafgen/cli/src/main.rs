use std::path::PathBuf;

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use device_client::{
    bindings::Bindings,
    trafgen::{SERVICE_NAME, TrafgenServiceClient, fb},
};
use flatbuffers::FlatBufferBuilder;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

/// Manages trafgen devices.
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
    /// Bind the input/output pipelines of a generator.
    Update(UpdateCmd),
    /// List all generator configurations.
    List,
    /// Show a generator configuration.
    Show(ShowConfigCmd),
    /// Upload a pcap whose packets are replayed.
    Upload(UploadPcapCmd),
    /// Set the target aggregate packet rate.
    Rate(SetRateCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::Update(..) => "update",
            Self::List => "list",
            Self::Show(..) => "show",
            Self::Upload(..) => "upload",
            Self::Rate(..) => "rate",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateCmd {
    /// Generator device name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    #[command(flatten)]
    pub bindings: Bindings,
}

#[derive(Debug, Clone, Parser)]
pub struct ShowConfigCmd {
    /// Generator device name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct UploadPcapCmd {
    /// Generator device name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Path to the pcap file whose packets are replayed.
    #[arg(value_name = "PATH")]
    pub pcap: PathBuf,
}

#[derive(Debug, Clone, Parser)]
pub struct SetRateCmd {
    /// Generator device name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Target aggregate packet rate in packets per second.
    #[arg(long, short = 'r')]
    pub rate: u64,
}

fn client(channel: LayeredChannel) -> TrafgenServiceClient<LayeredChannel> {
    TrafgenServiceClient::new(channel)
        .max_decoding_message_size(256 * 1024 * 1024)
        .max_encoding_message_size(256 * 1024 * 1024)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

type TrafgenService = Service<TrafgenServiceClient<LayeredChannel>>;

async fn update_device(service: &mut TrafgenService, cmd: UpdateCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let args = fb::UpdateDeviceRequestArgs {
        name: Some(builder.create_string(&cmd.config_name)),
        device: Some(cmd.bindings.pack(&mut builder)),
    };
    let root = fb::UpdateDeviceRequest::create(&mut builder, &args);
    service
        .unary("update", FlatRequest::finish(builder, root), async |client, request| {
            client.update_device(request).await
        })
        .await?;

    output::success("update", format_args!("Updated device '{}'.", cmd.config_name));

    Ok(())
}

fn list_request() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
}

async fn list_configs(service: &mut TrafgenService) -> Result<(), Error> {
    let response = service
        .unary("list", list_request(), async |client, request| {
            client.list_configs(request).await
        })
        .await?;

    let configs = response.root().configs().unwrap_or_default();
    output::data(
        || configs.iter().collect::<Vec<_>>(),
        || {
            display::print_names_with_hint(
                configs.iter(),
                format_args!("No trafgen configurations found."),
                format_args!(
                    "create one with 'yanet-cli-device-trafgen update --name <name> --input <pipeline:weight> --output <pipeline:weight>'"
                ),
            )
        },
    );

    Ok(())
}

async fn show_config(service: &mut TrafgenService, cmd: ShowConfigCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.config_name));
    let root = fb::ShowConfigRequest::create(&mut builder, &fb::ShowConfigRequestArgs { name });
    let response = service
        .unary_with(
            "show",
            FlatRequest::finish(builder, root),
            service.not_found("show", &format!("device '{}'", cmd.config_name)),
            async |client, request| client.show_config(request).await,
        )
        .await?;

    let response = response.root();
    output::data(
        || response,
        || {
            display::KeyValue::new()
                .row("rate (pps)", response.rate_pps())
                .row("frame count", response.frame_count())
                .row("total bytes", response.total_bytes())
                .print()
        },
    );

    Ok(())
}

async fn upload_pcap(service: &mut TrafgenService, cmd: UploadPcapCmd) -> Result<(), Error> {
    let pcap = std::fs::read(&cmd.pcap)
        .map_err(|err| service.invalid("upload", format!("failed to read pcap {}: {err}", cmd.pcap.display())))?;

    // The capture itself must never reach the log, so the upload
    // bypasses the logged call path.
    let mut builder = FlatBufferBuilder::with_capacity(pcap.len() + cmd.config_name.len() + 64);
    let args = fb::UploadPcapRequestArgs {
        name: Some(builder.create_string(&cmd.config_name)),
        pcap: Some(builder.create_vector(&pcap)),
    };
    drop(pcap);
    let root = fb::UploadPcapRequest::create(&mut builder, &args);
    service
        .client()
        .upload_pcap(FlatRequest::finish(builder, root))
        .await
        .map_err(service.status("upload"))?;

    output::success("upload", format_args!("Uploaded pcap to device '{}'.", cmd.config_name));

    Ok(())
}

async fn set_rate(service: &mut TrafgenService, cmd: SetRateCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let args = fb::SetRateRequestArgs {
        name: Some(builder.create_string(&cmd.config_name)),
        rate_pps: cmd.rate,
    };
    let root = fb::SetRateRequest::create(&mut builder, &args);
    service
        .unary("rate", FlatRequest::finish(builder, root), async |client, request| {
            client.set_rate(request).await
        })
        .await?;

    output::success(
        "rate",
        format_args!("Set rate on device '{}' to {} pps.", cmd.config_name, cmd.rate),
    );

    Ok(())
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::Update(cmd) => update_device(&mut service, cmd).await,
        ModeCmd::List => list_configs(&mut service).await,
        ModeCmd::Show(cmd) => show_config(&mut service, cmd).await,
        ModeCmd::Upload(cmd) => upload_pcap(&mut service, cmd).await,
        ModeCmd::Rate(cmd) => set_rate(&mut service, cmd).await,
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
