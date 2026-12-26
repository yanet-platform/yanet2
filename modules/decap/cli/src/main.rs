use core::{
    fmt::{self, Display, Formatter},
    net::{IpAddr, Ipv4Addr, Ipv6Addr},
};

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::{Contiguous, IpNetwork};
use serde::{Serialize, Serializer, ser::SerializeStruct};
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/decap_client.rs"));
}

use self::wire::{
    common::commonfb::v_1 as net, decap_service_client::DecapServiceClient, decap_service_server::SERVICE_NAME,
    modules::decap::controlplane::decapfb::v_1 as fb,
};

/// Manages decap module configs.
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
    /// Decap module name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateConfigCmd {
    /// Decap module name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Prefixes in the full desired set, replacing the current one entirely.
    #[arg(long = "prefix", short = 'p', alias = "prefixes", required = true, num_args = 0..)]
    pub prefixes: Vec<Contiguous<IpNetwork>>,
}

impl UpdateConfigCmd {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::UpdateConfigRequest<'a>> {
        // Write the two vectors backwards, preserving order within each family
        // without staging a second copy of the input.
        let count4 = self.prefixes.iter().filter(|prefix| prefix.addr().is_ipv4()).count();
        let count6 = self.prefixes.len() - count4;
        builder.start_vector::<net::IPv4Prefix>(count4);
        for prefix in self.prefixes.iter().rev() {
            if let IpAddr::V4(address) = prefix.addr() {
                let address = net::IPv4Address::new(address.to_bits());
                builder.push(net::IPv4Prefix::new(&address, u32::from(prefix.prefix())));
            }
        }
        let prefixes4 = builder.end_vector(count4);

        builder.start_vector::<net::IPv6Prefix>(count6);
        for prefix in self.prefixes.iter().rev() {
            if let IpAddr::V6(address) = prefix.addr() {
                let bits = address.to_bits();
                let address = net::IPv6Address::new((bits >> 64) as u64, bits as u64);
                builder.push(net::IPv6Prefix::new(&address, u32::from(prefix.prefix())));
            }
        }
        let prefixes6 = builder.end_vector(count6);

        let args = fb::UpdateConfigRequestArgs {
            name: Some(builder.create_string(&self.config_name)),
            prefixes4: Some(prefixes4),
            prefixes6: Some(prefixes6),
        };
        fb::UpdateConfigRequest::create(builder, &args)
    }
}

#[derive(Debug, Clone, Parser)]
pub struct DeleteConfigCmd {
    /// Decap module name to delete.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

fn client(channel: LayeredChannel) -> DecapServiceClient<LayeredChannel> {
    DecapServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::List => list_configs(&mut service).await,
        ModeCmd::Show(cmd) => show_config(&mut service, cmd).await,
        ModeCmd::Update(cmd) => update_config(&mut service, cmd).await,
        ModeCmd::Delete(cmd) => delete_config(&mut service, cmd).await,
    }
}

type DecapService = Service<DecapServiceClient<LayeredChannel>>;

fn list_request() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
}

async fn list_configs(service: &mut DecapService) -> Result<(), Error> {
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
                format_args!("No decap configurations found."),
                format_args!("create one with 'yanet-cli-decap update --name <name> --prefix <cidr>'"),
            )
        },
    );

    Ok(())
}

async fn show_config(service: &mut DecapService, cmd: ShowConfigCmd) -> Result<(), Error> {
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
            let prefixes4 = response.prefixes4().unwrap_or_default();
            let prefixes6 = response.prefixes6().unwrap_or_default();
            if prefixes4.is_empty() && prefixes6.is_empty() {
                output::empty_with_hint(
                    format_args!("No decap prefixes found for '{}'.", cmd.config_name),
                    format_args!("create one with 'yanet-cli-decap update --name <name> --prefix <cidr>'"),
                );
                return;
            }
            let prefixes = prefixes4
                .iter()
                .map(ToString::to_string)
                .chain(prefixes6.iter().map(ToString::to_string));
            display::KeyValue::new().rows("prefixes", prefixes).print();
        },
    );
    Ok(())
}

async fn update_config(service: &mut DecapService, cmd: UpdateConfigCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let root = cmd.pack(&mut builder);
    service
        .unary("update", FlatRequest::finish(builder, root), async |client, request| {
            client.update_config(request).await
        })
        .await?;

    output::success("update", format_args!("Updated config '{}'.", cmd.config_name));

    Ok(())
}

async fn delete_config(service: &mut DecapService, cmd: DeleteConfigCmd) -> Result<(), Error> {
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

impl Serialize for fb::ShowConfigResponse<'_> {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        let mut config = serializer.serialize_struct("ShowConfigResponse", 2)?;
        config.serialize_field("prefixes4", &self.prefixes4().unwrap_or_default())?;
        config.serialize_field("prefixes6", &self.prefixes6().unwrap_or_default())?;
        config.end()
    }
}

fn display_prefix(f: &mut Formatter<'_>, address: IpAddr, length: u32) -> Result<(), fmt::Error> {
    match u8::try_from(length)
        .ok()
        .and_then(|length| Contiguous::<IpNetwork>::from_prefix(address, length))
    {
        Some(network) => network.fmt(f),
        None => f.write_str("invalid"),
    }
}

impl Display for net::IPv4Prefix {
    fn fmt(&self, f: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        display_prefix(f, Ipv4Addr::from_bits(self.addr().addr()).into(), self.prefix_len())
    }
}

impl Serialize for net::IPv4Prefix {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        serializer.collect_str(self)
    }
}

impl Display for net::IPv6Prefix {
    fn fmt(&self, f: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        let bits = (u128::from(self.addr().hi()) << 64) | u128::from(self.addr().lo());
        display_prefix(f, Ipv6Addr::from_bits(bits).into(), self.prefix_len())
    }
}

impl Serialize for net::IPv6Prefix {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        serializer.collect_str(self)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_update_preserves_order_and_mapped_ipv6() {
        let command = UpdateConfigCmd::parse_from([
            "update",
            "-n",
            "tunnel",
            "--prefixes",
            "2001:db8::1/32",
            "192.0.2.1/24",
            "::ffff:192.0.2.9/120",
            "0.0.0.0/0",
        ]);
        let mut builder = FlatBufferBuilder::new();
        let root = command.pack(&mut builder);
        builder.finish_minimal(root);
        let request = flatbuffers::root::<fb::UpdateConfigRequest>(builder.finished_data()).unwrap();
        assert_eq!(Some("tunnel"), request.name());
        assert_eq!(
            serde_json::json!(["192.0.2.0/24", "0.0.0.0/0"]),
            serde_json::to_value(request.prefixes4()).unwrap()
        );
        assert_eq!(
            serde_json::json!(["2001:db8::/32", "::ffff:192.0.2.0/120"]),
            serde_json::to_value(request.prefixes6()).unwrap()
        );
    }

    #[test]
    fn test_show_omitted_vectors_are_empty_json_arrays() {
        let mut builder = FlatBufferBuilder::new();
        let root = fb::ShowConfigResponse::create(&mut builder, &fb::ShowConfigResponseArgs::default());
        builder.finish_minimal(root);
        let response = flatbuffers::root::<fb::ShowConfigResponse>(builder.finished_data()).unwrap();
        assert_eq!(
            serde_json::json!({"prefixes4": [], "prefixes6": []}),
            serde_json::to_value(response).unwrap()
        );
    }
}
