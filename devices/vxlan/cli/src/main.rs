use core::net::Ipv4Addr;

use clap::{CommandFactory, Parser, value_parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use device_client::{
    bindings::{Bindings, binding_rows},
    vxlan::{DeviceVxlanServiceClient, SERVICE_NAME, fb},
};
use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::MacAddr;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

/// Manages vxlan tunnel devices.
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
    /// Show the tunnel parameters and pipeline bindings of a device.
    Get(GetCmd),
    /// Create or replace a device.
    Update(UpdateCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::Get(..) => "get",
            Self::Update(..) => "update",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct GetCmd {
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
    /// VXLAN network identifier in 0..=16777215.
    #[arg(long, value_parser = value_parser!(u32).range(0..=0xFFFFFF))]
    pub vni: u32,
    /// Outer UDP destination port in 1..=65535.
    #[arg(long, value_parser = value_parser!(u16).range(1..=65535))]
    pub dst_port: u16,
    /// Outer source MAC address in aa:bb:cc:dd:ee:ff notation.
    #[arg(long)]
    pub src_mac: MacAddr,
    /// Outer destination MAC address in aa:bb:cc:dd:ee:ff notation.
    #[arg(long)]
    pub dst_mac: MacAddr,
    /// Outer source IPv4 underlay address.
    #[arg(long)]
    pub src_ip: Ipv4Addr,
    /// Outer destination IPv4 underlay address.
    #[arg(long)]
    pub dst_ip: Ipv4Addr,
}

impl UpdateCmd {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::UpdateDeviceVxlanRequest<'a>> {
        let args = fb::UpdateDeviceVxlanRequestArgs {
            name: Some(builder.create_string(&self.name)),
            device: Some(self.bindings.pack(builder)),
            vni: self.vni,
            dst_port: u32::from(self.dst_port),
            src_mac: Some(builder.create_string(&self.src_mac.to_string())),
            dst_mac: Some(builder.create_string(&self.dst_mac.to_string())),
            src_ip: Some(builder.create_string(&self.src_ip.to_string())),
            dst_ip: Some(builder.create_string(&self.dst_ip.to_string())),
        };
        fb::UpdateDeviceVxlanRequest::create(builder, &args)
    }
}

type DeviceVxlanService = Service<DeviceVxlanServiceClient<LayeredChannel>>;

async fn get_device(service: &mut DeviceVxlanService, cmd: GetCmd) -> Result<(), Error> {
    let name = cmd.name;
    let mut builder = FlatBufferBuilder::new();
    let offset = builder.create_string(&name);
    let request =
        fb::GetDeviceVxlanRequest::create(&mut builder, &fb::GetDeviceVxlanRequestArgs { name: Some(offset) });

    let response = service
        .unary_with(
            "get",
            FlatRequest::finish(builder, request),
            service.not_found("get", &format!("vxlan device '{name}'")),
            async |client, request| client.get_device(request).await,
        )
        .await?;

    let response = response.root();
    output::data(
        || response,
        || {
            display::KeyValue::new()
                .row("vni", response.vni())
                .row("dst port", response.dst_port())
                .row("src mac", response.src_mac().unwrap_or_default())
                .row("dst mac", response.dst_mac().unwrap_or_default())
                .row("src ip", response.src_ip().unwrap_or_default())
                .row("dst ip", response.dst_ip().unwrap_or_default())
                .print();

            let rows = response.device().map(binding_rows).unwrap_or_default();

            if rows.is_empty() {
                output::empty_with_hint(
                    format_args!("No pipeline bindings found for '{name}'."),
                    format_args!(
                        "bind one with 'yanet-cli device vxlan update -n <name> -i <pipeline:weight> -o <pipeline:weight> --vni <id>'"
                    ),
                );
                return;
            }

            display::print_table_from_entries(rows);
        },
    );

    Ok(())
}

async fn update_device(service: &mut DeviceVxlanService, cmd: UpdateCmd) -> Result<(), Error> {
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
        DeviceVxlanServiceClient::new(channel)
            .send_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Gzip)
    })
    .await?;

    match cmd.mode {
        ModeCmd::Get(cmd) => get_device(&mut service, cmd).await,
        ModeCmd::Update(cmd) => update_device(&mut service, cmd).await,
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn device_candidates() -> Vec<CompletionCandidate> {
    device_client::candidates(Cmd::command, Some("vxlan"))
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Verifies that the largest tunnel values and both pipeline directions
    /// reach a single request in wire order.
    #[test]
    fn test_update_device_request() {
        let cmd = UpdateCmd::parse_from([
            "update",
            "-n",
            "tun0",
            "-i",
            "b:2",
            "-i",
            "a:1",
            "-o",
            "out:3",
            "--vni",
            "16777215",
            "--dst-port",
            "65535",
            "--src-mac",
            "02:00:00:00:00:01",
            "--dst-mac",
            "02:00:00:00:00:02",
            "--src-ip",
            "10.0.0.1",
            "--dst-ip",
            "10.0.0.2",
        ]);
        let mut builder = FlatBufferBuilder::new();
        let root = cmd.pack(&mut builder);
        builder.finish_minimal(root);
        let request = flatbuffers::root::<fb::UpdateDeviceVxlanRequest>(builder.finished_data()).unwrap();
        assert_eq!(Some("tun0"), request.name());
        assert_eq!(0xFFFFFF, request.vni());
        assert_eq!(65535, request.dst_port());
        assert_eq!(Some("02:00:00:00:00:01"), request.src_mac());
        assert_eq!(Some("02:00:00:00:00:02"), request.dst_mac());
        assert_eq!(Some("10.0.0.1"), request.src_ip());
        assert_eq!(Some("10.0.0.2"), request.dst_ip());
        let device = request.device().unwrap();
        assert_eq!(Some("b"), device.input().unwrap().get(0).name());
        assert_eq!(3, device.output().unwrap().get(0).weight());
    }
}
