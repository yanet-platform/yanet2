use core::{
    fmt::{self, Display, Formatter},
    net::{IpAddr, Ipv4Addr, Ipv6Addr},
};

use clap::{CommandFactory, Parser, ValueEnum, value_parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use flatbuffers::{FlatBufferBuilder, Vector, WIPOffset};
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
    include!(concat!(env!("OUT_DIR"), "/dscp_client.rs"));
}

use self::wire::{
    common::commonfb::v_1 as net, dscp_service_client::DscpServiceClient, dscp_service_server::SERVICE_NAME,
    modules::dscp::controlplane::dscpfb::v_1 as fb,
};

/// How to create a config: an update carries the whole config, its marking
/// included.
const CREATE_CONFIG_HINT: &str =
    "create one with 'yanet-cli-dscp update --name <name> --destination-prefix <cidr> --flag <flag> --mark <mark>'";

/// Manages dscp module configs.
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
    /// DSCP module name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateConfigCmd {
    /// DSCP module name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Source prefixes to mark, intersected with any destination prefixes.
    #[arg(long = "source-prefix", required_unless_present = "destination_prefixes", num_args = 0..)]
    pub source_prefixes: Vec<Contiguous<IpNetwork>>,
    /// Destination prefixes to mark, intersected with any source prefixes.
    #[arg(long = "destination-prefix", alias = "prefix", short = 'p', required_unless_present = "source_prefixes", num_args = 0..)]
    pub destination_prefixes: Vec<Contiguous<IpNetwork>>,
    /// When the DSCP field is rewritten.
    #[arg(long, value_enum)]
    pub flag: MarkingFlag,
    /// DSCP mark value in 0..=63.
    #[arg(long, value_parser = value_parser!(u32).range(0..=63))]
    pub mark: u32,
}

impl UpdateConfigCmd {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::UpdateConfigRequest<'a>> {
        let (source4, source6) = pack_prefixes(builder, &self.source_prefixes);
        let (destination4, destination6) = pack_prefixes(builder, &self.destination_prefixes);
        let marking = fb::DscpConfig::create(
            builder,
            &fb::DscpConfigArgs {
                flag: self.flag.into(),
                mark: self.mark,
            },
        );
        let config = fb::Config::create(
            builder,
            &fb::ConfigArgs {
                source_prefixes4: Some(source4),
                source_prefixes6: Some(source6),
                destination_prefixes4: Some(destination4),
                destination_prefixes6: Some(destination6),
                dscp_config: Some(marking),
            },
        );
        let name = builder.create_string(&self.config_name);
        fb::UpdateConfigRequest::create(
            builder,
            &fb::UpdateConfigRequestArgs {
                name: Some(name),
                config: Some(config),
            },
        )
    }
}

type PrefixVectors<'a> = (
    WIPOffset<Vector<'a, net::IPv4Prefix>>,
    WIPOffset<Vector<'a, net::IPv6Prefix>>,
);

fn pack_prefixes<'a>(builder: &mut FlatBufferBuilder<'a>, prefixes: &[Contiguous<IpNetwork>]) -> PrefixVectors<'a> {
    // Write the two vectors backwards, preserving order within each family
    // without staging a second copy of the input.
    let count4 = prefixes.iter().filter(|prefix| prefix.addr().is_ipv4()).count();
    let count6 = prefixes.len() - count4;
    builder.start_vector::<net::IPv4Prefix>(count4);
    for prefix in prefixes.iter().rev() {
        if let IpAddr::V4(address) = prefix.addr() {
            let address = net::IPv4Address::new(address.to_bits());
            builder.push(net::IPv4Prefix::new(&address, u32::from(prefix.prefix())));
        }
    }
    let prefixes4 = builder.end_vector(count4);

    builder.start_vector::<net::IPv6Prefix>(count6);
    for prefix in prefixes.iter().rev() {
        if let IpAddr::V6(address) = prefix.addr() {
            let bits = address.to_bits();
            let address = net::IPv6Address::new((bits >> 64) as u64, bits as u64);
            builder.push(net::IPv6Prefix::new(&address, u32::from(prefix.prefix())));
        }
    }
    let prefixes6 = builder.end_vector(count6);

    (prefixes4, prefixes6)
}

/// The marking mode of a DSCP config, carried on the wire as its number.
#[derive(Debug, Clone, Copy, ValueEnum)]
pub enum MarkingFlag {
    /// Never rewrite the DSCP field.
    Never,
    /// Rewrite the DSCP field only when the original value is 0.
    Default,
    /// Always rewrite the DSCP field.
    Always,
}

impl From<MarkingFlag> for u32 {
    fn from(flag: MarkingFlag) -> Self {
        match flag {
            MarkingFlag::Never => 0,
            MarkingFlag::Default => 1,
            MarkingFlag::Always => 2,
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct DeleteConfigCmd {
    /// DSCP module name to delete.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

fn client(channel: LayeredChannel) -> DscpServiceClient<LayeredChannel> {
    DscpServiceClient::new(channel)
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

type DscpService = Service<DscpServiceClient<LayeredChannel>>;

fn list_request() -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs {});
    FlatRequest::finish(builder, root)
}

async fn list_configs(service: &mut DscpService) -> Result<(), Error> {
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
                format_args!("No DSCP configurations found."),
                format_args!("{CREATE_CONFIG_HINT}"),
            )
        },
    );

    Ok(())
}

async fn show_config(service: &mut DscpService, cmd: ShowConfigCmd) -> Result<(), Error> {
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
                    format_args!("No DSCP configuration found for '{}'.", cmd.config_name),
                    format_args!("{CREATE_CONFIG_HINT}"),
                );
                return;
            };

            config_block(config).print();
        },
    );

    Ok(())
}

async fn update_config(service: &mut DscpService, cmd: UpdateConfigCmd) -> Result<(), Error> {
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

async fn delete_config(service: &mut DscpService, cmd: DeleteConfigCmd) -> Result<(), Error> {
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
    let mut block = display::KeyValue::new();

    if let Some(marking) = config.dscp_config() {
        block = block
            .row("flag", flag_to_string(marking.flag()))
            .row("mark", format!("{} (0x{:02x})", marking.mark(), marking.mark()));
    }

    block
        .rows(
            "source prefixes",
            display_prefixes(config.source_prefixes4(), config.source_prefixes6()),
        )
        .rows(
            "destination prefixes",
            display_prefixes(config.destination_prefixes4(), config.destination_prefixes6()),
        )
}

fn display_prefixes<'a>(
    prefixes4: Option<Vector<'a, net::IPv4Prefix>>,
    prefixes6: Option<Vector<'a, net::IPv6Prefix>>,
) -> impl Iterator<Item = String> + 'a {
    prefixes4
        .unwrap_or_default()
        .iter()
        .map(ToString::to_string)
        .chain(prefixes6.unwrap_or_default().iter().map(ToString::to_string))
}

fn flag_to_string(flag: u32) -> String {
    match flag {
        0 => "Never".to_string(),
        1 => "Default (only if original DSCP is 0)".to_string(),
        2 => "Always".to_string(),
        _ => format!("Unknown ({flag})"),
    }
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
        let mut response = serializer.serialize_struct("ShowConfigResponse", 1)?;
        response.serialize_field("config", &self.config())?;
        response.end()
    }
}

impl Serialize for fb::Config<'_> {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        let mut config = serializer.serialize_struct("Config", 5)?;
        config.serialize_field("source_prefixes4", &self.source_prefixes4().unwrap_or_default())?;
        config.serialize_field("source_prefixes6", &self.source_prefixes6().unwrap_or_default())?;
        config.serialize_field(
            "destination_prefixes4",
            &self.destination_prefixes4().unwrap_or_default(),
        )?;
        config.serialize_field(
            "destination_prefixes6",
            &self.destination_prefixes6().unwrap_or_default(),
        )?;
        config.serialize_field("dscp_config", &self.dscp_config())?;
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
    use serde_json::json;

    use super::*;

    #[test]
    fn test_update_config_partitions_directions_and_families() {
        let command = UpdateConfigCmd::parse_from([
            "update",
            "--name",
            "mark",
            "--source-prefix",
            "2001:db8:1::1/48",
            "192.0.2.1/24",
            "10.0.0.0/8",
            "--destination-prefix",
            "198.51.100.0/24",
            "::ffff:192.0.2.9/120",
            "--flag",
            "always",
            "--mark",
            "46",
        ]);
        let mut builder = FlatBufferBuilder::new();
        let root = command.pack(&mut builder);
        builder.finish_minimal(root);
        let request = flatbuffers::root::<fb::UpdateConfigRequest>(builder.finished_data()).unwrap();
        assert_eq!(Some("mark"), request.name());
        assert_eq!(
            json!({
                "source_prefixes4": ["192.0.2.0/24", "10.0.0.0/8"],
                "source_prefixes6": ["2001:db8:1::/48"],
                "destination_prefixes4": ["198.51.100.0/24"],
                "destination_prefixes6": ["::ffff:192.0.2.0/120"],
                "dscp_config": {"flag": 2, "mark": 46}
            }),
            serde_json::to_value(request.config()).unwrap()
        );
    }

    #[test]
    fn test_update_config_legacy_prefixes_select_destinations() {
        for alias in ["--prefix", "-p"] {
            let command = UpdateConfigCmd::parse_from([
                "update",
                "-n",
                "mark",
                alias,
                "198.51.100.0/24",
                "--flag",
                "default",
                "--mark",
                "0",
            ]);
            let mut builder = FlatBufferBuilder::new();
            let root = command.pack(&mut builder);
            builder.finish_minimal(root);
            let request = flatbuffers::root::<fb::UpdateConfigRequest>(builder.finished_data()).unwrap();
            let config = request.config().unwrap();
            assert!(config.source_prefixes4().unwrap().is_empty());
            assert!(config.source_prefixes6().unwrap().is_empty());
            assert_eq!(
                json!(["198.51.100.0/24"]),
                serde_json::to_value(config.destination_prefixes4()).unwrap()
            );
        }
    }

    #[test]
    fn test_show_omitted_lists_and_marking() {
        let mut builder = FlatBufferBuilder::new();
        let config = Some(fb::Config::create(&mut builder, &fb::ConfigArgs::default()));
        let root = fb::ShowConfigResponse::create(&mut builder, &fb::ShowConfigResponseArgs { config });
        builder.finish_minimal(root);
        let response = flatbuffers::root::<fb::ShowConfigResponse>(builder.finished_data()).unwrap();
        assert_eq!(
            json!({"config": {
                "source_prefixes4": [], "source_prefixes6": [],
                "destination_prefixes4": [], "destination_prefixes6": [],
                "dscp_config": null
            }}),
            serde_json::to_value(response).unwrap()
        );
    }
}
