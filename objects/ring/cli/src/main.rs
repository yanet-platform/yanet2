use std::borrow::Cow;

use bytesize::ByteSize;
use clap::{CommandFactory, Parser};
use clap_complete::engine::CompletionCandidate;
use flatbuffers::FlatBufferBuilder;
use tabled::Tabled;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::{Error, ErrorKind},
    output,
    rpc::FlatRequest,
};

mod args;
mod dump_mode;
mod printer;
mod read;
mod writer;

mod wire {
    include!(concat!(env!("OUT_DIR"), "/ring_client.rs"));
}

use self::{
    args::{CreateCmd, DeleteCmd, ModeCmd, ReadCmd, ShowCmd},
    wire::{
        objects::ring::controlplane::ringfb::v_1 as fb, ring_service_client::RingServiceClient,
        ring_service_server::SERVICE_NAME,
    },
};

fn client(channel: LayeredChannel) -> RingServiceClient<LayeredChannel> {
    RingServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// A connected ring service with the endpoint it reached.
type RingService = Service<RingServiceClient<LayeredChannel>>;

/// Manages standalone ring objects that module configs can link by name.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    #[clap(subcommand)]
    pub mode: ModeCmd,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

impl Tabled for fb::RingInfo<'_> {
    const LENGTH: usize = 3;

    fn fields(&self) -> Vec<Cow<'_, str>> {
        vec![
            Cow::Borrowed(self.name().unwrap_or_default()),
            Cow::Owned(ByteSize::b(self.capacity()).to_string()),
            Cow::Owned(self.publish_batch().to_string()),
        ]
    }

    fn headers() -> Vec<Cow<'static, str>> {
        vec![
            Cow::Borrowed("NAME"),
            Cow::Borrowed("CAPACITY"),
            Cow::Borrowed("PUBLISH BATCH"),
        ]
    }
}

async fn ring_create(service: &mut RingService, cmd: CreateCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.name));
    let root = fb::CreateRingRequest::create(
        &mut builder,
        &fb::CreateRingRequestArgs {
            name,
            capacity: cmd.capacity,
            publish_batch: cmd.publish_batch.unwrap_or_default(),
            allow_existing: false,
        },
    );
    let request = FlatRequest::finish(builder, root);

    service
        .unary("create", request, async |client, request| {
            client.create_ring(request).await
        })
        .await?;

    output::success("create", format_args!("Created ring '{}'.", cmd.name));

    Ok(())
}

fn list_request() -> FlatRequest<fb::ListRingsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListRingsRequest::create(&mut builder, &fb::ListRingsRequestArgs {});
    FlatRequest::finish(builder, root)
}

async fn ring_list(service: &mut RingService) -> Result<(), Error> {
    let response = service
        .unary("list", list_request(), async |client, request| {
            client.list_rings(request).await
        })
        .await?;

    let rings = response.root().rings().unwrap_or_default();
    output::data(
        || rings,
        || {
            if rings.is_empty() {
                output::empty_with_hint(
                    format_args!("No ring objects found."),
                    format_args!("create one with 'yanet-cli-ring create --name <name> --capacity <size>'"),
                );
                return;
            }

            display::print_table_from_entries(rings.iter());
        },
    );

    Ok(())
}

async fn ring_show(service: &mut RingService, cmd: ShowCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.name));
    let root = fb::ShowRingRequest::create(&mut builder, &fb::ShowRingRequestArgs { name });
    let request = FlatRequest::finish(builder, root);

    let response = service
        .unary_with(
            "show",
            request,
            service.not_found("show", &format!("ring '{}'", cmd.name)),
            async |client, request| client.show_ring(request).await,
        )
        .await?;

    let response = response.root();
    let Some(ring) = response.ring() else {
        return Err(Error::new(
            ErrorKind::Rpc,
            "show",
            service.endpoint(),
            format!("the service answered without ring '{}'", cmd.name),
        ));
    };

    output::data(
        || &response,
        || {
            display::KeyValue::new()
                .row("name", ring.name().unwrap_or_default())
                .row("capacity", ByteSize::b(ring.capacity()))
                .row("publish batch", ring.publish_batch())
                .print();
        },
    );

    Ok(())
}

async fn ring_delete(service: &mut RingService, cmd: DeleteCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.name));
    let root = fb::DeleteRingRequest::create(&mut builder, &fb::DeleteRingRequestArgs { name });
    let request = FlatRequest::finish(builder, root);

    service
        .unary_with(
            "delete",
            request,
            service.not_found("delete", &format!("ring '{}'", cmd.name)),
            async |client, request| client.delete_ring(request).await,
        )
        .await?;

    output::success("delete", format_args!("Deleted ring '{}'.", cmd.name));

    Ok(())
}

async fn ring_read(service: &mut RingService, cmd: ReadCmd) -> Result<(), Error> {
    read::read(service, &cmd.name, cmd.capture).await
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::Create(args) => ring_create(&mut service, args).await,
        ModeCmd::List => ring_list(&mut service).await,
        ModeCmd::Show(args) => ring_show(&mut service, args).await,
        ModeCmd::Delete(args) => ring_delete(&mut service, args).await,
        ModeCmd::Read(args) => ring_read(&mut service, args).await,
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn ring_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        Ok(client
            .list_rings(list_request())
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
