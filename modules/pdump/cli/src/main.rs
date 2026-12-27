use clap::{CommandFactory, Parser};
use clap_complete::engine::CompletionCandidate;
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

mod args;
mod dump_mode;

mod wire {
    include!(concat!(env!("OUT_DIR"), "/pdump_client.rs"));
}

mod ring_wire {
    include!(concat!(env!("OUT_DIR"), "/ring_client.rs"));
}

use self::{
    args::{DeleteCmd, ModeCmd, SetConfigCmd, ShowConfigCmd},
    ring_wire::{objects::ring::controlplane::ringfb::v_1 as ringfb, ring_service_client::RingServiceClient},
    wire::{
        modules::pdump::controlplane::pdumpfb::v_1 as fb, pdump_service_client::PdumpServiceClient,
        pdump_service_server::SERVICE_NAME,
    },
};

/// How to create a config: every config captures into a ring that must
/// already exist.
const CREATE_CONFIG_HINT: &str = "create one with 'yanet-cli-pdump set --name <name> --ring-name <ring>' over a ring made by 'yanet-cli-ring create --name <ring> --capacity 1MiB'";

/// Manages pdump module configs.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    #[clap(subcommand)]
    pub mode: ModeCmd,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::List => list_configs(&mut service).await,
        ModeCmd::Show(cmd) => show_config(&mut service, cmd).await,
        ModeCmd::Set(cmd) => set_config(&mut service, cmd).await,
        ModeCmd::Delete(cmd) => delete_config(&mut service, cmd).await,
    }
}

fn client(channel: LayeredChannel) -> PdumpServiceClient<LayeredChannel> {
    PdumpServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// Builds a client for the ring service served alongside the pdump service,
/// used only to complete `--ring-name` against the registered ring objects.
fn ring_client(channel: LayeredChannel) -> RingServiceClient<LayeredChannel> {
    RingServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

type PdumpService = Service<PdumpServiceClient<LayeredChannel>>;

fn list_request() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
}

async fn list_configs(service: &mut PdumpService) -> Result<(), Error> {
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
                format_args!("No pdump configurations found."),
                format_args!("{CREATE_CONFIG_HINT}"),
            )
        },
    );

    Ok(())
}

async fn show_config(service: &mut PdumpService, cmd: ShowConfigCmd) -> Result<(), Error> {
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
            let Some(config) = response.config() else {
                output::empty_with_hint(
                    format_args!("No pdump configuration found for '{}'.", cmd.config_name),
                    format_args!("{CREATE_CONFIG_HINT}"),
                );
                return;
            };

            config_block(config).print();
        },
    );

    Ok(())
}

fn set_request(cmd: &SetConfigCmd) -> FlatRequest<fb::SetConfigRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let settings = fb::ConfigArgs {
        filter: cmd.filter.as_deref().map(|filter| builder.create_string(filter)),
        mode: cmd.mode.map(Into::into),
        snaplen: cmd.snaplen,
        ring_name: cmd.ring_name.as_deref().map(|name| builder.create_string(name)),
        rate_pps: cmd.rate_pps,
    };
    let request = fb::SetConfigRequestArgs {
        name: Some(builder.create_string(&cmd.config_name)),
        config: Some(fb::Config::create(&mut builder, &settings)),
    };
    let root = fb::SetConfigRequest::create(&mut builder, &request);
    FlatRequest::finish(builder, root)
}

async fn set_config(service: &mut PdumpService, cmd: SetConfigCmd) -> Result<(), Error> {
    service
        .unary("set", set_request(&cmd), async |client, request| {
            client.set_config(request).await
        })
        .await?;

    output::success("set", format_args!("Updated config '{}'.", cmd.config_name));

    Ok(())
}

async fn delete_config(service: &mut PdumpService, cmd: DeleteCmd) -> Result<(), Error> {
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

fn config_block(config: fb::Config<'_>) -> display::KeyValue {
    display::KeyValue::new()
        .row("filter", config.filter().unwrap_or_default())
        .row("mode", dump_mode::to_str(config.mode().unwrap_or_default()))
        .row("snaplen", config.snaplen().unwrap_or_default())
        .row("ring name", config.ring_name().unwrap_or_default())
        .row("rate pps", config.rate_pps().unwrap_or_default())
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

fn ring_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, ring_client, async move |mut client| {
        let mut builder = FlatBufferBuilder::new();
        let root = ringfb::ListRingsRequest::create(&mut builder, &ringfb::ListRingsRequestArgs {});
        Ok(client
            .list_rings(FlatRequest::finish(builder, root))
            .await?
            .into_inner()
            .root()
            .rings()
            .unwrap_or_default()
            .iter()
            .filter_map(|ring| ring.name().map(str::to_owned))
            .collect())
    })
}

#[cfg(test)]
mod tests {
    use serde_json::json;
    use tonic::Request;
    use ync::rpc::Encode;

    use super::*;

    #[test]
    fn test_set_preserves_empty_filter_zero_rate_and_absent_binding() {
        let cmd = SetConfigCmd::try_parse_from(["set", "--name", "capture", "--filter", "", "--rate", "0"]).unwrap();
        let bytes = FlatRequest::encode_request(Request::new(set_request(&cmd))).into_inner();
        let request = flatbuffers::root::<fb::SetConfigRequest>(&bytes).unwrap();
        assert_eq!(Some("capture"), request.name());
        let config = request.config().unwrap();
        assert_eq!(Some(""), config.filter());
        assert_eq!(None, config.mode());
        assert_eq!(None, config.snaplen());
        assert_eq!(None, config.ring_name());
        assert_eq!(Some(0), config.rate_pps());
    }

    #[test]
    fn test_set_sends_an_empty_ring_name_for_validation() {
        let cmd = SetConfigCmd::try_parse_from(["set", "--name", "capture", "--ring-name", "", "--drops"]).unwrap();
        let bytes = FlatRequest::encode_request(Request::new(set_request(&cmd))).into_inner();
        let request = flatbuffers::root::<fb::SetConfigRequest>(&bytes).unwrap();
        let config = request.config().unwrap();
        assert_eq!(None, config.filter());
        assert_eq!(Some(dump_mode::DROPS), config.mode());
        assert_eq!(Some(""), config.ring_name());
        assert_eq!(None, config.rate_pps());
    }

    #[test]
    fn test_show_json_keeps_configuration_fields_and_zero_rate() {
        let mut builder = FlatBufferBuilder::new();
        let settings = fb::ConfigArgs {
            filter: Some(builder.create_string("")),
            mode: Some(dump_mode::INPUT),
            snaplen: Some(256),
            ring_name: Some(builder.create_string("ring")),
            rate_pps: Some(0),
        };
        let config = Some(fb::Config::create(&mut builder, &settings));
        let root = fb::ShowConfigResponse::create(&mut builder, &fb::ShowConfigResponseArgs { config });
        builder.finish_minimal(root);
        let response = flatbuffers::root::<fb::ShowConfigResponse>(builder.finished_data()).unwrap();
        assert_eq!(
            json!({"config": {"filter": "", "mode": 1, "snaplen": 256, "ring_name": "ring", "rate_pps": 0}}),
            serde_json::to_value(response).unwrap()
        );
    }
}
