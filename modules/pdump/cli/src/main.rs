use args::{DeleteCmd, ModeCmd, SetConfigCmd, ShowConfigCmd};
use clap::{CommandFactory, Parser};
use clap_complete::engine::CompletionCandidate;
use flatbuffers::FlatBufferBuilder;
use pdumppb::{
    DeleteConfigRequest, ListConfigsRequest, ShowConfigRequest, ShowConfigResponse,
    pdump_service_client::PdumpServiceClient, pdump_service_server::SERVICE_NAME,
};
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

use crate::pdumppb::SetConfigRequest;

mod args;
mod dump_mode;

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod pdumppb {
    tonic::include_proto!("modules.pdump.controlplane.pdumppb.v1");
}

mod wire {
    include!(concat!(env!("OUT_DIR"), "/ring_client.rs"));
}

use self::wire::{objects::ring::controlplane::ringfb::v_1 as ringfb, ring_service_client::RingServiceClient};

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

async fn get_config(service: &mut PdumpService, name: &str, action: &'static str) -> Result<ShowConfigResponse, Error> {
    let request = ShowConfigRequest { name: name.to_owned() };
    service
        .unary_with(
            action,
            request,
            service.not_found(action, &format!("config '{name}'")),
            async |client, request| client.show_config(request).await,
        )
        .await
}

async fn list_configs(service: &mut PdumpService) -> Result<(), Error> {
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
                format_args!("No pdump configurations found."),
                format_args!("{CREATE_CONFIG_HINT}"),
            )
        },
    );

    Ok(())
}

async fn show_config(service: &mut PdumpService, cmd: ShowConfigCmd) -> Result<(), Error> {
    let response = get_config(service, &cmd.config_name, "show").await?;

    output::data(
        || &response,
        || {
            let Some(config) = &response.config else {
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

async fn set_config(service: &mut PdumpService, cmd: SetConfigCmd) -> Result<(), Error> {
    let request = SetConfigRequest {
        name: cmd.config_name.clone(),
        config: Some(pdumppb::Config {
            filter: cmd.filter,
            mode: cmd.mode.map(Into::into),
            snaplen: cmd.snaplen,
            ring_name: cmd.ring_name,
            rate_pps: cmd.rate_pps,
        }),
    };
    service
        .unary("set", request, async |client, request| client.set_config(request).await)
        .await?;

    output::success("set", format_args!("Updated config '{}'.", cmd.config_name));

    Ok(())
}

async fn delete_config(service: &mut PdumpService, cmd: DeleteCmd) -> Result<(), Error> {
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

fn config_block(config: &pdumppb::Config) -> display::KeyValue {
    display::KeyValue::new()
        .row("filter", config.filter.as_deref().unwrap_or_default())
        .row("mode", dump_mode::to_str(config.mode.unwrap_or_default()))
        .row("snaplen", config.snaplen.unwrap_or_default())
        .row("ring name", config.ring_name.as_deref().unwrap_or_default())
        .row("rate pps", config.rate_pps.unwrap_or_default())
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn config_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        Ok(client.list_configs(ListConfigsRequest {}).await?.into_inner().configs)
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
