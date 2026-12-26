//! CLI for YANET "inspect" module.

mod memory;
mod report;

use clap::Parser;
use flatbuffers::FlatBufferBuilder;
use tonic::codec::CompressionEncoding;
use ync::{GlobalArgs, client::Service, errors::Error, output, rpc::FlatRequest};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/inspect_client.rs"));
}

use self::wire::{
    controlplane::ynfb::v_1 as fb, inspect_service_client::InspectServiceClient,
    inspect_service_server::SERVICE_NAME as INSPECT_SERVICE,
};

/// Displays the dataplane introspection report.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    /// Include memory contexts and allocator size classes in human output.
    #[arg(long)]
    pub memory: bool,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let mut service = Service::connect_for(&cmd.globals.connection, "inspect", INSPECT_SERVICE, |channel| {
        InspectServiceClient::new(channel)
            .send_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Gzip)
    })
    .await?;
    let response = service
        .unary("inspect", (), async |client, ()| {
            let mut builder = FlatBufferBuilder::new();
            let root = fb::InspectRequest::create(&mut builder, &fb::InspectRequestArgs {});
            client.inspect(FlatRequest::finish(builder, root)).await
        })
        .await?;

    let response = response.root();
    output::data(|| response, || report::render(response, cmd.memory));

    Ok(())
}

#[cfg(test)]
mod tests {
    use flatbuffers::FlatBufferBuilder;
    use serde_json::json;
    use ync::rpc::{Decode, FlatResponse};

    use super::fb;

    #[test]
    fn test_inspection_json_preserves_type_empty_collections_and_full_width_memory() {
        let mut builder = FlatBufferBuilder::new();
        let kind = builder.create_string("route");
        let config = fb::CPConfigInfo::create(
            &mut builder,
            &fb::CPConfigInfoArgs {
                type_: Some(kind),
                name: None,
                generation: u64::MAX,
            },
        );
        let configs = builder.create_vector(&[config]);
        let pools = builder.create_vector(&[fb::AllocatorPoolInfo::new(8, 0)]);
        let allocator = fb::AllocatorInfo::create(
            &mut builder,
            &fb::AllocatorInfoArgs {
                free_bytes: 0,
                largest_free_block_bytes: 0,
                pools: Some(pools),
            },
        );
        let info = fb::InstanceInfo::create(
            &mut builder,
            &fb::InstanceInfoArgs {
                cp_configs: Some(configs),
                cp_allocator: Some(allocator),
                ..Default::default()
            },
        );
        let root = fb::InspectResponse::create(&mut builder, &fb::InspectResponseArgs { instance_info: Some(info) });
        builder.finish_minimal(root);
        let response =
            FlatResponse::<fb::InspectResponse<'static>>::decode_message(builder.finished_data().to_vec().into())
                .unwrap();

        assert_eq!(
            json!({"instance_info": {
                "instance_idx": 0, "numa_idx": 0, "dp_modules": [],
                "cp_configs": [{"type": "route", "name": "", "generation": u64::MAX}],
                "functions": [], "pipelines": [], "agents": [], "devices": [],
                "cp_memory": null,
                "cp_allocator": {
                    "free_bytes": 0, "largest_free_block_bytes": 0,
                    "pools": [{"block_size_bytes": 8, "free_blocks": 0}]
                }
            }}),
            serde_json::to_value(response.root()).unwrap(),
        );
    }
}
