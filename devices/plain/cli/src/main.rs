use core::str::FromStr;
use std::borrow::Cow;

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use flatbuffers::{FlatBufferBuilder, WIPOffset};
use tabled::Tabled;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/plain_client.rs"));
}

use self::wire::{
    common::commonfb::v_1 as common, device_plain_service_client::DevicePlainServiceClient,
    device_plain_service_server::SERVICE_NAME, devices::plain::controlplane::plainfb::v_1 as fb,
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

#[derive(Debug, Clone)]
pub struct Binding {
    name: String,
    weight: u64,
}

impl FromStr for Binding {
    type Err = String;

    fn from_str(value: &str) -> Result<Self, Self::Err> {
        let (name, weight) = value
            .split_once(':')
            .ok_or_else(|| format!("invalid pipeline format '{value}': expected 'name:weight'"))?;
        let weight = weight
            .parse()
            .map_err(|err| format!("invalid weight in '{value}': {err}"))?;
        Ok(Self { name: name.to_owned(), weight })
    }
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateCmd {
    /// The name of the device.
    #[arg(long, short = 'n')]
    pub name: String,
    /// Pipeline assignments in format "pipeline_name:weight".
    #[arg(long, short = 'i')]
    pub input: Vec<Binding>,
    /// Pipeline assignments in format "pipeline_name:weight".
    #[arg(long, short = 'o')]
    pub output: Vec<Binding>,
}

impl UpdateCmd {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::UpdateDevicePlainRequest<'a>> {
        let mut bindings = |entries: &[Binding]| {
            let offsets: Vec<_> = entries
                .iter()
                .map(|binding| {
                    let name = builder.create_string(&binding.name);
                    common::DevicePipeline::create(
                        builder,
                        &common::DevicePipelineArgs {
                            name: Some(name),
                            weight: binding.weight,
                        },
                    )
                })
                .collect();
            builder.create_vector(&offsets)
        };
        let input = Some(bindings(&self.input));
        let output = Some(bindings(&self.output));
        let device = common::Device::create(builder, &common::DeviceArgs { input, output });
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

/// One row of a device's pipeline bindings table.
struct BindingRow<'a> {
    direction: &'static str,
    pipeline: &'a str,
    weight: u64,
}

impl Tabled for BindingRow<'_> {
    const LENGTH: usize = 3;

    fn fields(&self) -> Vec<Cow<'_, str>> {
        vec![
            Cow::Borrowed(self.direction),
            Cow::Borrowed(self.pipeline),
            Cow::Owned(self.weight.to_string()),
        ]
    }

    fn headers() -> Vec<Cow<'static, str>> {
        vec![
            Cow::Borrowed("DIRECTION"),
            Cow::Borrowed("PIPELINE"),
            Cow::Borrowed("WEIGHT"),
        ]
    }
}

/// Flattens a device's input and output pipeline bindings into rows sorted
/// by direction, then pipeline name.
fn binding_rows(device: common::Device<'_>) -> Vec<BindingRow<'_>> {
    let mut rows = Vec::new();
    for (direction, bindings) in [("input", device.input()), ("output", device.output())] {
        rows.extend(bindings.unwrap_or_default().iter().map(|binding| BindingRow {
            direction,
            pipeline: binding.name().unwrap_or_default(),
            weight: binding.weight(),
        }));
    }
    rows.sort_by_key(|row| (row.direction, row.pipeline));
    rows
}

fn device_candidates() -> Vec<CompletionCandidate> {
    device_client::candidates(Cmd::command, Some("plain"))
}

#[cfg(test)]
mod test {
    use super::*;

    #[test]
    fn test_binding_rows_sorts_by_direction_then_pipeline() {
        let update = UpdateCmd {
            name: "port".into(),
            input: vec!["b:2".parse().unwrap(), "a:1".parse().unwrap()],
            output: vec!["a:3".parse().unwrap()],
        };
        let mut builder = FlatBufferBuilder::new();
        let request = update.pack(&mut builder);
        builder.finish(request, None);
        let request = flatbuffers::root::<fb::UpdateDevicePlainRequest>(builder.finished_data()).unwrap();
        assert_eq!(request.name(), Some("port"));
        let rows = binding_rows(request.device().unwrap());
        let got: Vec<_> = rows
            .iter()
            .map(|row| (row.direction, row.pipeline, row.weight))
            .collect();
        assert_eq!(vec![("input", "a", 1), ("input", "b", 2), ("output", "a", 3)], got);
    }

    #[test]
    fn test_show_json_keeps_empty_directions() {
        let mut builder = FlatBufferBuilder::new();
        let device = common::Device::create(&mut builder, &common::DeviceArgs::default());
        let root = fb::ShowDevicePlainResponse::create(
            &mut builder,
            &fb::ShowDevicePlainResponseArgs { device: Some(device) },
        );
        builder.finish(root, None);
        let response = flatbuffers::root::<fb::ShowDevicePlainResponse>(builder.finished_data()).unwrap();
        assert_eq!(
            serde_json::to_value(response).unwrap(),
            serde_json::json!({"device":{"input":[],"output":[]}})
        );
    }
}
