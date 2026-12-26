use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use device_client::{
    bindings::{Bindings, binding_rows},
    plain::{DevicePlainServiceClient, SERVICE_NAME, fb},
};
use flatbuffers::{FlatBufferBuilder, WIPOffset};
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

/// Manages plain devices.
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
    /// Show the pipeline bindings of a device.
    Show(ShowCmd),
    /// Create or replace a device.
    Update(UpdateCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::Show(..) => "show",
            Self::Update(..) => "update",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct ShowCmd {
    /// Name of the device to show.
    #[arg(add = ArgValueCandidates::new(device_candidates))]
    pub name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateCmd {
    /// The name of the device.
    #[arg(long, short = 'n')]
    pub name: String,
    #[command(flatten)]
    pub bindings: Bindings,
}

impl UpdateCmd {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::UpdateDevicePlainRequest<'a>> {
        let device = self.bindings.pack(builder);
        let name = builder.create_string(&self.name);
        fb::UpdateDevicePlainRequest::create(
            builder,
            &fb::UpdateDevicePlainRequestArgs {
                name: Some(name),
                device: Some(device),
            },
        )
    }
}

type DevicePlainService = Service<DevicePlainServiceClient<LayeredChannel>>;

async fn show_device(service: &mut DevicePlainService, cmd: ShowCmd) -> Result<(), Error> {
    let name = cmd.name;
    let mut builder = FlatBufferBuilder::new();
    let offset = builder.create_string(&name);
    let request =
        fb::ShowDevicePlainRequest::create(&mut builder, &fb::ShowDevicePlainRequestArgs { name: Some(offset) });

    let response = service
        .unary_with(
            "show",
            FlatRequest::finish(builder, request),
            service.not_found("show", &format!("plain device '{name}'")),
            async |client, request| client.show_device(request).await,
        )
        .await?;

    let response = response.root();
    output::data(
        || response,
        || {
            let rows = response.device().map(binding_rows).unwrap_or_default();

            if rows.is_empty() {
                output::empty_with_hint(
                    format_args!("No pipeline bindings found for '{name}'."),
                    format_args!(
                        "bind one with 'yanet-cli device plain update -n <name> -i <pipeline:weight> -o <pipeline:weight>'"
                    ),
                );
                return;
            }

            display::print_table_from_entries(rows);
        },
    );

    Ok(())
}

async fn update_config(service: &mut DevicePlainService, cmd: UpdateCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let root = cmd.pack(&mut builder);
    let request = FlatRequest::finish(builder, root);

    service
        .unary("update", request, async |client, request| {
            client.update_device(request).await
        })
        .await?;

    output::success("update", format_args!("Updated device '{}'.", cmd.name));

    Ok(())
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, |channel| {
        DevicePlainServiceClient::new(channel)
            .send_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Gzip)
    })
    .await?;

    match cmd.mode {
        ModeCmd::Show(cmd) => show_device(&mut service, cmd).await,
        ModeCmd::Update(cmd) => update_config(&mut service, cmd).await,
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn device_candidates() -> Vec<CompletionCandidate> {
    device_client::candidates(Cmd::command, Some("plain"))
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Verifies that CLI arguments reach the wire without changing binding
    /// order.
    #[test]
    fn test_update_device_request() {
        let cmd = UpdateCmd::parse_from(["update", "-n", "port", "-i", "b:2", "-i", "a:1", "-o", "out:3"]);
        let mut builder = FlatBufferBuilder::new();
        let root = cmd.pack(&mut builder);
        builder.finish(root, None);
        let request = flatbuffers::root::<fb::UpdateDevicePlainRequest>(builder.finished_data()).unwrap();
        assert_eq!(Some("port"), request.name());
        let device = request.device().unwrap();
        assert_eq!(Some("b"), device.input().unwrap().get(0).name());
        assert_eq!(3, device.output().unwrap().get(0).weight());
    }
}
