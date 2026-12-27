use core::{
    fmt::{self, Display, Formatter},
    net::{IpAddr, Ipv4Addr, Ipv6Addr},
};
use std::path::{Path, PathBuf};

use clap::{ArgAction, Parser};
use flatbuffers::{FlatBufferBuilder, WIPOffset};
use netip::{IpNetwork, Ipv4Network, Ipv6Network};
use rules::Network;
use serde::{Deserialize, Serialize, Serializer};
use tabled::Tabled;
use tonic::codec::CompressionEncoding;
use ync::{
    client::{ConnectionArgs, LayeredChannel, Service},
    display,
    errors::Error,
    output::{self, CommonFormat},
    rpc::FlatRequest,
};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/l3b_client.rs"));
}

use self::wire::{
    common::{commonfb::v_1 as net, filterfb::v_1 as filter},
    l3b_service_client::L3bServiceClient,
    l3b_service_server::SERVICE_NAME,
    modules::l_3b::controlplane::l_3bfb::v_1 as fb,
};

mod document;
mod v2;

#[cfg(test)]
mod v2_test;

#[cfg(test)]
use {http_body as _, tempfile as _, tokio as _};

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod l3bpb_v2 {
    tonic::include_proto!("modules.l3b.controlplane.l3bpb.v2");
}

// YAML null and the quoted name "null" have distinct meanings.
fn deserialize_required_string<'de, D: serde::Deserializer<'de>>(deserializer: D) -> Result<String, D::Error> {
    document::scalar::<D, Option<String>>(deserializer)?
        .ok_or_else(|| serde::de::Error::custom("a required string must not be null; quote it for that name"))
}

#[cfg(test)]
mod test;

/// L3b module.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    #[clap(subcommand)]
    pub mode: ModeCmd,
    #[command(flatten)]
    pub connection: ConnectionArgs,
    #[arg(long, default_value = "human", global = true)]
    pub format: CommonFormat,
    /// Log verbosity level.
    #[clap(short, action = ArgAction::Count, global = true)]
    pub verbose: u8,
}

#[derive(Debug, Clone, Parser)]
pub enum ModeCmd {
    /// Manage L3B resources through the v2 API.
    V2(v2::V2Cmd),
    /// Create a named virtual service.
    CreateService(ServiceCmd),
    /// Replace a named virtual service.
    UpdateService(ServiceCmd),
    /// Delete a named virtual service.
    DeleteService(NameCmd),
    /// List virtual service names.
    ListServices,
    /// Install a named module configuration.
    UpdateModuleConfig(ModuleConfigCmd),
    /// Strictly validate a service document without contacting a Gateway.
    ValidateService(ValidateCmd),
    /// Strictly validate a module document without contacting a Gateway.
    ValidateModuleConfig(ValidateCmd),
    /// List module configuration names.
    ListModuleConfigs,
    /// Enable or disable a real server within a named virtual service.
    UpdateRealServerState(RealServerCmd),
    /// Set the weight of a real server within a named virtual service.
    UpdateRealServerWeight(WeightCmd),
    /// Page through the session records of a virtual service.
    ListSessions(SessionsCmd),
    /// Inspect a virtual service: scheduler masks and the real servers.
    ShowService(NameCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::V2(..) => "v2",
            Self::CreateService(..) => "create-service",
            Self::UpdateService(..) => "update-service",
            Self::DeleteService(..) => "delete-service",
            Self::ListServices => "list-services",
            Self::UpdateModuleConfig(..) => "update-module-config",
            Self::ValidateService(..) => "validate-service",
            Self::ValidateModuleConfig(..) => "validate-module-config",
            Self::ListModuleConfigs => "list-module-configs",
            Self::UpdateRealServerState(..) => "update-real-server-state",
            Self::UpdateRealServerWeight(..) => "update-real-server-weight",
            Self::ListSessions(..) => "list-sessions",
            Self::ShowService(..) => "show-service",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct ValidateCmd {
    /// YAML document to validate against this binary's schema.
    pub path: PathBuf,
}

#[derive(Debug, Clone, Parser)]
pub struct ServiceCmd {
    /// Virtual service name.
    #[arg(long = "name", short = 'n')]
    pub name: String,
    /// Scheduler hash mask.
    #[arg(long, default_value_t = 0)]
    pub hash_mask: u32,
    /// Scheduler index mask.
    #[arg(long, default_value_t = 0)]
    pub index_mask: u32,
    /// YAML document with the real servers and source filter rules.
    #[arg(long = "file", value_name = "PATH")]
    pub file: Option<PathBuf>,
}

#[derive(Debug, Clone, Parser)]
pub struct NameCmd {
    /// Name to operate on.
    #[arg(long = "name", short = 'n')]
    pub name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct ModuleConfigCmd {
    /// Module configuration name.
    #[arg(long = "name", short = 'n')]
    pub name: String,
    /// YAML document with the destination filter rules; each rule names the
    /// virtual service it routes to.
    #[arg(long = "file", value_name = "PATH")]
    pub file: Option<PathBuf>,
}

#[derive(Debug, Clone, Parser)]
pub struct RealServerCmd {
    /// Virtual service name.
    #[arg(long = "name", short = 'n')]
    pub service: String,
    /// Index of the real server within the service.
    #[arg(long = "index")]
    pub real_server_index: u32,
    /// Whether the real server is enabled.
    #[arg(long)]
    pub enabled: bool,
}

#[derive(Debug, Clone, Parser)]
pub struct SessionsCmd {
    /// Virtual service name.
    #[arg(long = "name", short = 'n')]
    pub service: String,
    /// Continuation token from a previous run; omit to start from the
    /// beginning.
    #[arg(long)]
    pub cursor: Option<u64>,
    /// Maximum number of records to return.
    #[arg(long, default_value_t = 100)]
    pub limit: u32,
}

#[derive(Debug, Clone, Parser)]
pub struct WeightCmd {
    /// Virtual service name.
    #[arg(long = "name", short = 'n')]
    pub service: String,
    /// Index of the real server within the service.
    #[arg(long = "index")]
    pub real_server_index: u32,
    /// New weight of the real server.
    #[arg(long)]
    pub weight: u32,
}

/// YAML document populating a virtual service: its real servers and the
/// source filter rules gating its traffic.
///
/// `hash-mask`/`index-mask` stay command flags; the document carries only
/// what has no natural flag form.
#[derive(Debug, Deserialize)]
struct ServiceDocument {
    /// Real servers the service dispatches to.
    real_servers: Vec<RealServerDoc>,
    /// Source-side match rules for incoming traffic.
    source_filter_rules: Vec<SourceFilterRuleDoc>,
    /// Hash index size of the service's session table; the default when
    /// omitted.
    #[serde(default, deserialize_with = "document::scalar")]
    session_index_size: u32,
    /// Scheduling mode bits; 1 selects one-packet scheduling from the
    /// module link packet counter.
    #[serde(default, deserialize_with = "document::scalar")]
    scheduler_flags: u32,
    /// Service behavior flags; 1 clamps the TCP MSS option of SYN packets
    /// and 2 selects pure L3 balancing.
    #[serde(default, deserialize_with = "document::scalar")]
    flags: u32,
    /// Outer-header DSCP marking: never, onlyDefault or always with a
    /// 6-bit value.
    #[serde(default)]
    dscp: Option<DSCPMarkingDoc>,
    /// Session lifetime policy in milliseconds. Each omitted or zero field
    /// selects 60000 ms.
    #[serde(default)]
    session_timeouts: SessionTimeoutsDoc,
}

/// Outer-header DSCP marking of a service.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "lowercase")]
struct DSCPMarkingDoc {
    /// never inherits the inner DSCP, onlyDefault marks a zero DSCP and
    /// always marks unconditionally.
    mode: DSCPMarkMode,
    /// The 6-bit DSCP value to mark with.
    #[serde(deserialize_with = "document::scalar")]
    value: u8,
}

/// The marking mode of a service's DSCP marking.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "lowercase")]
enum DSCPMarkMode {
    Never,
    OnlyDefault,
    Always,
}

/// Session lifetime policy, in milliseconds.
#[derive(Debug, Default, Deserialize)]
struct SessionTimeoutsDoc {
    /// Established TCP flows.
    #[serde(default, deserialize_with = "document::scalar")]
    tcp: u32,
    /// A SYN alone.
    #[serde(default, deserialize_with = "document::scalar")]
    tcp_syn: u32,
    /// A SYN+ACK.
    #[serde(default, deserialize_with = "document::scalar")]
    tcp_syn_ack: u32,
    /// A flow whose FIN was seen.
    #[serde(default, deserialize_with = "document::scalar")]
    tcp_fin: u32,
    /// UDP flows.
    #[serde(default, deserialize_with = "document::scalar")]
    udp: u32,
    /// Everything else.
    #[serde(default, deserialize_with = "document::scalar")]
    other: u32,
}

/// One real server tunnel endpoint.
#[derive(Debug, Deserialize)]
struct RealServerDoc {
    /// Tunnel destination address of the real server.
    destination_address: IpAddr,
    /// Source network the outer source address is derived from.
    source_network: Network<IpNetwork>,
}

/// One source-side match rule.
#[derive(Debug, Deserialize)]
struct SourceFilterRuleDoc {
    /// IPv6 source networks the rule accepts.
    net6s: Vec<Network<Ipv6Network>>,
    /// IPv4 source networks the rule accepts.
    net4s: Vec<Network<Ipv4Network>>,
    /// Destination port ranges the rule accepts.
    port_ranges: Vec<RangeDoc>,
}

/// An inclusive numeric range.
#[derive(Debug, Deserialize)]
struct RangeDoc {
    #[serde(deserialize_with = "document::scalar")]
    from: u16,
    #[serde(deserialize_with = "document::scalar")]
    to: u16,
}

/// YAML document populating a module configuration: the destination filter
/// rules routing traffic to services; the linked services are exactly those
/// the rules name.
#[derive(Debug, Deserialize)]
struct ModuleConfigDocument {
    /// Destination rules, in rule order.
    destination_filter_rules: Vec<DestinationRuleDoc>,
}

impl DSCPMarkingDoc {
    /// Pack the marking into the wire encoding, (dscp << 2) | mode.
    fn dscp_flags(&self) -> u32 {
        let mode = match self.mode {
            DSCPMarkMode::Never => 0,
            DSCPMarkMode::OnlyDefault => 1,
            DSCPMarkMode::Always => 2,
        };
        mode | ((u32::from(self.value) << 2) & 0xFC)
    }
}

/// One destination-side classification rule.
#[derive(Debug, Deserialize)]
struct DestinationRuleDoc {
    /// IPv6 destination networks the rule matches.
    net6s: Vec<Network<Ipv6Network>>,
    /// IPv4 destination networks the rule matches.
    net4s: Vec<Network<Ipv4Network>>,
    /// Transport protocol ranges the rule matches.
    proto_ranges: Vec<ProtoRangeDoc>,
    /// Name of the virtual service matched traffic is routed to.
    #[serde(deserialize_with = "document::scalar")]
    service: String,
}

/// A transport protocol plus an optional subtype byte range.
///
/// `tcp` with the default subtypes selects every TCP packet regardless of
/// flags; a number selects that protocol directly.
#[derive(Debug, Deserialize)]
struct ProtoRangeDoc {
    /// The transport protocol.
    proto: ProtocolDoc,
    /// First matched subtype byte; defaults to 0.
    #[serde(default, deserialize_with = "document::scalar")]
    subtype_from: Option<u8>,
    /// Last matched subtype byte; defaults to 255.
    #[serde(default, deserialize_with = "document::scalar")]
    subtype_to: Option<u8>,
}

/// A transport protocol by name or number.
#[derive(Debug, Deserialize)]
#[serde(untagged)]
enum ProtocolDoc {
    /// A well-known protocol name.
    Named(NamedProtocol),
    /// A protocol number.
    Number(u8),
}

/// A well-known protocol name.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "lowercase")]
enum NamedProtocol {
    /// Transmission Control Protocol.
    Tcp,
    /// User Datagram Protocol.
    Udp,
    /// Internet Control Message Protocol; the subtype byte is the ICMP type.
    Icmp,
    /// Internet Control Message Protocol version 6.
    Icmp6,
}

/// Protocols the dataplane submits to the destination classifier; a document
/// naming anything else installs a rule that can never match. TCP and UDP
/// match on their flag byte, ICMP and ICMPv6 on their type byte; the echo
/// types additionally receive a balancer-generated reply.
const fn classified_protocol(proto: u8) -> bool {
    matches!(proto, 1 | 6 | 17 | 58)
}

impl TryFrom<&ProtoRangeDoc> for filter::ProtoRange {
    type Error = String;

    fn try_from(range: &ProtoRangeDoc) -> Result<Self, String> {
        let proto = match range.proto {
            ProtocolDoc::Named(NamedProtocol::Tcp) => 6,
            ProtocolDoc::Named(NamedProtocol::Udp) => 17,
            ProtocolDoc::Named(NamedProtocol::Icmp) => 1,
            ProtocolDoc::Named(NamedProtocol::Icmp6) => 58,
            ProtocolDoc::Number(number) => number,
        };
        if !classified_protocol(proto) {
            return Err(format!(
                "protocol {proto} is not classified by the module: only tcp, udp, icmp and icmp6 can match"
            ));
        }
        let subtype_from = u32::from(range.subtype_from.unwrap_or(0));
        let subtype_to = u32::from(range.subtype_to.unwrap_or(u8::MAX));
        Ok(Self::new(
            (u32::from(proto) << 8) | subtype_from,
            (u32::from(proto) << 8) | subtype_to,
        ))
    }
}

impl From<Network<Ipv4Network>> for net::IPv4Network {
    fn from(Network(network): Network<Ipv4Network>) -> Self {
        Self::new(
            &net::IPv4Address::new(network.addr().to_bits()),
            &net::IPv4Address::new(network.mask().to_bits()),
        )
    }
}

impl From<Ipv6Addr> for net::IPv6Address {
    fn from(value: Ipv6Addr) -> Self {
        let bits = value.to_bits();
        Self::new((bits >> 64) as u64, bits as u64)
    }
}

impl From<&net::IPv6Address> for Ipv6Addr {
    fn from(value: &net::IPv6Address) -> Self {
        Self::from_bits(u128::from(value.hi()) << 64 | u128::from(value.lo()))
    }
}

impl From<Network<Ipv6Network>> for net::IPv6Network {
    fn from(Network(network): Network<Ipv6Network>) -> Self {
        Self::new(&network.addr().into(), &network.mask().into())
    }
}

impl Display for net::IPNetwork<'_> {
    fn fmt(&self, formatter: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        match (self.v4(), self.v6()) {
            (Some(network), None) => Ipv4Network::new(
                Ipv4Addr::from_bits(network.addr().addr()),
                Ipv4Addr::from_bits(network.mask().addr()),
            )
            .fmt(formatter),
            (None, Some(network)) => Ipv6Network::new(network.addr().into(), network.mask().into()).fmt(formatter),
            _ => formatter.write_str("invalid"),
        }
    }
}

impl Serialize for net::IPNetwork<'_> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(self)
    }
}

impl RealServerDoc {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::RealServer<'a>> {
        let destination_address = match self.destination_address {
            IpAddr::V4(address) => builder.create_vector(&address.octets()),
            IpAddr::V6(address) => builder.create_vector(&address.octets()),
        };
        let Network(source) = self.source_network;
        let source_network = match source {
            IpNetwork::V4(network) => net::IPNetwork::create(
                builder,
                &net::IPNetworkArgs {
                    v4: Some(&Network(network).into()),
                    v6: None,
                },
            ),
            IpNetwork::V6(network) => net::IPNetwork::create(
                builder,
                &net::IPNetworkArgs {
                    v4: None,
                    v6: Some(&Network(network).into()),
                },
            ),
        };
        fb::RealServer::create(
            builder,
            &fb::RealServerArgs {
                destination_address: Some(destination_address),
                source_network: Some(source_network),
            },
        )
    }
}

impl SourceFilterRuleDoc {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::SourceFilterRule<'a>> {
        let args = fb::SourceFilterRuleArgs {
            net6s: Some(builder.create_vector_from_iter(self.net6s.iter().copied().map(net::IPv6Network::from))),
            net4s: Some(builder.create_vector_from_iter(self.net4s.iter().copied().map(net::IPv4Network::from))),
            port_ranges: Some(
                builder.create_vector_from_iter(
                    self.port_ranges
                        .iter()
                        .map(|range| filter::PortRange::new(u32::from(range.from), u32::from(range.to))),
                ),
            ),
        };
        fb::SourceFilterRule::create(builder, &args)
    }
}

impl DestinationRuleDoc {
    fn pack<'a>(
        &self,
        builder: &mut FlatBufferBuilder<'a>,
    ) -> Result<WIPOffset<fb::DestinationFilterRule<'a>>, String> {
        let ranges = self
            .proto_ranges
            .iter()
            .map(filter::ProtoRange::try_from)
            .collect::<Result<Vec<_>, _>>()?;
        let args = fb::DestinationFilterRuleArgs {
            net6s: Some(builder.create_vector_from_iter(self.net6s.iter().copied().map(net::IPv6Network::from))),
            net4s: Some(builder.create_vector_from_iter(self.net4s.iter().copied().map(net::IPv4Network::from))),
            proto_ranges: Some(builder.create_vector(&ranges)),
            service: Some(builder.create_string(&self.service)),
        };
        Ok(fb::DestinationFilterRule::create(builder, &args))
    }
}

/// Retains the source file in errors and emits value-free warnings on stderr.
fn load_document<T: for<'de> Deserialize<'de>>(path: &Path, strict: bool) -> Result<T, String> {
    let content = std::fs::read_to_string(path).map_err(|err| format!("failed to read {}: {err}", path.display()))?;
    let (document, warnings) =
        document::parse(&content, strict).map_err(|err| format!("invalid document {}: {err}", path.display()))?;
    for warning in warnings {
        log::warn!("{warning}");
    }
    Ok(document)
}

impl ServiceCmd {
    fn pack<'a>(
        &self,
        builder: &mut FlatBufferBuilder<'a>,
        strict: bool,
    ) -> Result<WIPOffset<fb::VirtualService<'a>>, String> {
        let mut args = fb::VirtualServiceArgs {
            name: Some(builder.create_string(&self.name)),
            hash_mask: self.hash_mask,
            index_mask: self.index_mask,
            ..Default::default()
        };
        if let Some(path) = &self.file {
            let document: ServiceDocument = load_document(path, strict)?;
            let rules: Vec<_> = document
                .source_filter_rules
                .iter()
                .map(|rule| rule.pack(builder))
                .collect();
            let servers: Vec<_> = document
                .real_servers
                .iter()
                .map(|server| server.pack(builder))
                .collect();
            args.source_filter_rules = Some(builder.create_vector(&rules));
            args.real_servers = Some(builder.create_vector(&servers));
            args.session_index_size = document.session_index_size;
            args.scheduler_flags = document.scheduler_flags;
            args.flags = document.flags;
            args.dscp_flags = document.dscp.as_ref().map_or(0, DSCPMarkingDoc::dscp_flags);
            let timeouts = document.session_timeouts;
            args.session_timeouts = Some(fb::SessionTimeouts::create(
                builder,
                &fb::SessionTimeoutsArgs {
                    tcp: timeouts.tcp,
                    tcp_syn: timeouts.tcp_syn,
                    tcp_syn_ack: timeouts.tcp_syn_ack,
                    tcp_fin: timeouts.tcp_fin,
                    udp: timeouts.udp,
                    other: timeouts.other,
                },
            ));
        }
        Ok(fb::VirtualService::create(builder, &args))
    }

    fn create_request(&self, strict: bool) -> Result<FlatRequest<fb::CreateServiceRequest<'static>>, String> {
        let mut builder = FlatBufferBuilder::new();
        let service = Some(self.pack(&mut builder, strict)?);
        let root = fb::CreateServiceRequest::create(&mut builder, &fb::CreateServiceRequestArgs { service });
        Ok(FlatRequest::finish(builder, root))
    }

    fn update_request(&self) -> Result<FlatRequest<fb::UpdateServiceRequest<'static>>, String> {
        let mut builder = FlatBufferBuilder::new();
        let service = Some(self.pack(&mut builder, false)?);
        let root = fb::UpdateServiceRequest::create(&mut builder, &fb::UpdateServiceRequestArgs { service });
        Ok(FlatRequest::finish(builder, root))
    }
}

impl ModuleConfigCmd {
    fn request(&self, strict: bool) -> Result<FlatRequest<fb::UpdateModuleConfigRequest<'static>>, String> {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string(&self.name));
        let destination_filter_rules = if let Some(path) = &self.file {
            let document: ModuleConfigDocument = load_document(path, strict)?;
            let rules = document
                .destination_filter_rules
                .iter()
                .map(|rule| rule.pack(&mut builder))
                .collect::<Result<Vec<_>, _>>()
                .map_err(|err| format!("invalid document {}: destination_filter_rules: {err}", path.display()))?;
            Some(builder.create_vector(&rules))
        } else {
            None
        };
        let config = Some(fb::ModuleConfig::create(
            &mut builder,
            &fb::ModuleConfigArgs { name, destination_filter_rules },
        ));
        let root = fb::UpdateModuleConfigRequest::create(&mut builder, &fb::UpdateModuleConfigRequestArgs { config });
        Ok(FlatRequest::finish(builder, root))
    }
}

fn display_address(octets: Option<flatbuffers::Vector<'_, u8>>) -> String {
    let octets = octets.unwrap_or_default().bytes();
    if let Ok(octets) = <[u8; 4]>::try_from(octets) {
        return Ipv4Addr::from(octets).to_string();
    }
    if let Ok(octets) = <[u8; 16]>::try_from(octets) {
        return Ipv6Addr::from(octets).to_string();
    }
    "?".to_owned()
}

/// One rendered session row: the client flow and its pinned backend.
#[derive(Tabled)]
struct SessionRow {
    #[tabled(rename = "SOURCE")]
    source: String,
    #[tabled(rename = "REAL")]
    real: String,
    #[tabled(rename = "EXPIRES IN")]
    expires_in: String,
}

impl SessionRow {
    /// Render a record against the response's dataplane time.
    fn of(record: fb::SessionRecord<'_>, now_ns: u64) -> Self {
        let source = format!(
            "[{}]:{}",
            display_address(record.source_address()),
            record.source_port()
        );
        let real = display_address(record.real_address());
        let remaining = record.expires_at().saturating_sub(now_ns);
        let expires_in = if remaining == 0 {
            "now".to_string()
        } else {
            format!("{}s", remaining / 1_000_000_000)
        };

        Self { source, real, expires_in }
    }
}

/// One rendered real-server row of a service inspection.
#[derive(Tabled)]
struct RealServerRow {
    #[tabled(rename = "DESTINATION")]
    destination: String,
    #[tabled(rename = "SOURCE NET")]
    source_net: String,
    #[tabled(rename = "WEIGHT")]
    weight: String,
    #[tabled(rename = "STATE")]
    state: String,
}

impl From<fb::RealServerState<'_>> for RealServerRow {
    fn from(real: fb::RealServerState<'_>) -> Self {
        Self {
            destination: display_address(real.destination_address()),
            source_net: real
                .source_network()
                .map_or_else(|| "-".to_owned(), |network| network.to_string()),
            weight: real.weight().to_string(),
            state: if real.enabled() { "enabled" } else { "disabled" }.to_owned(),
        }
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| (cmd.verbose, cmd.format), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    if let ModeCmd::V2(command) = cmd.mode {
        return v2::run(&cmd.connection, command).await;
    }
    let action = cmd.mode.action();
    match &cmd.mode {
        ModeCmd::ValidateService(validation) => {
            ServiceCmd {
                name: String::new(),
                hash_mask: 0,
                index_mask: 0,
                file: Some(validation.path.clone()),
            }
            .create_request(true)
            .map_err(|err| Error::invalid_argument(action, "local", err))?;
            output::success(action, format_args!("Service document is valid."));
            return Ok(());
        }
        ModeCmd::ValidateModuleConfig(validation) => {
            ModuleConfigCmd {
                name: String::new(),
                file: Some(validation.path.clone()),
            }
            .request(true)
            .map_err(|err| Error::invalid_argument(action, "local", err))?;
            output::success(action, format_args!("Module document is valid."));
            return Ok(());
        }
        _ => {}
    }
    let mut service = L3BService::new(&cmd.connection, action).await?;

    match cmd.mode {
        ModeCmd::CreateService(cmd) => service.create_service(cmd).await,
        ModeCmd::UpdateService(cmd) => service.update_service(cmd).await,
        ModeCmd::DeleteService(cmd) => service.delete_service(cmd).await,
        ModeCmd::ListServices => service.list_services().await,
        ModeCmd::UpdateModuleConfig(cmd) => service.update_module_config(cmd).await,
        ModeCmd::ListModuleConfigs => service.list_module_configs().await,
        ModeCmd::UpdateRealServerState(cmd) => service.update_real_server_state(cmd).await,
        ModeCmd::UpdateRealServerWeight(cmd) => service.update_real_server_weight(cmd).await,
        ModeCmd::ListSessions(cmd) => service.list_sessions(cmd).await,
        ModeCmd::ShowService(cmd) => service.show_service(cmd).await,
        ModeCmd::V2(..) | ModeCmd::ValidateService(..) | ModeCmd::ValidateModuleConfig(..) => unreachable!(),
    }
}

pub struct L3BService {
    service: Service<L3bServiceClient<LayeredChannel>>,
}

impl L3BService {
    pub async fn new(connection: &ConnectionArgs, action: &'static str) -> Result<Self, Error> {
        let service = Service::connect_for(connection, action, SERVICE_NAME, |channel| {
            L3bServiceClient::new(channel)
                .send_compressed(CompressionEncoding::Zstd)
                .accept_compressed(CompressionEncoding::Zstd)
                .accept_compressed(CompressionEncoding::Gzip)
        })
        .await?;

        Ok(Self { service })
    }

    pub async fn create_service(&mut self, cmd: ServiceCmd) -> Result<(), Error> {
        let request = cmd
            .create_request(false)
            .map_err(|err| self.service.invalid("create-service", err))?;
        self.service
            .unary("create-service", request, async |client, request| {
                client.create_service(request).await
            })
            .await?;
        output::success("create-service", format_args!("Created service {}.", cmd.name));
        Ok(())
    }

    pub async fn update_service(&mut self, cmd: ServiceCmd) -> Result<(), Error> {
        let request = cmd
            .update_request()
            .map_err(|err| self.service.invalid("update-service", err))?;
        self.service
            .unary("update-service", request, async |client, request| {
                client.update_service(request).await
            })
            .await?;
        output::success("update-service", format_args!("Updated service {}.", cmd.name));
        Ok(())
    }

    pub async fn delete_service(&mut self, cmd: NameCmd) -> Result<(), Error> {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string(&cmd.name));
        let root = fb::DeleteServiceRequest::create(&mut builder, &fb::DeleteServiceRequestArgs { name });
        self.service
            .unary(
                "delete-service",
                FlatRequest::finish(builder, root),
                async |client, request| client.delete_service(request).await,
            )
            .await?;
        output::success("delete-service", format_args!("Deleted service {}.", cmd.name));
        Ok(())
    }

    pub async fn list_services(&mut self) -> Result<(), Error> {
        let mut builder = FlatBufferBuilder::new();
        let root = fb::ListServicesRequest::create(&mut builder, &fb::ListServicesRequestArgs {});
        let response = self
            .service
            .unary(
                "list-services",
                FlatRequest::finish(builder, root),
                async |client, request| client.list_services(request).await,
            )
            .await?;
        let services = response.root().services().unwrap_or_default();
        output::data(
            || services,
            || {
                if services.is_empty() {
                    output::empty(format_args!("no services"));
                    return;
                }
                for name in services.iter() {
                    println!("{name}");
                }
            },
        );
        Ok(())
    }

    pub async fn show_service(&mut self, cmd: NameCmd) -> Result<(), Error> {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string(&cmd.name));
        let root = fb::GetServiceRequest::create(&mut builder, &fb::GetServiceRequestArgs { name });
        let response = self
            .service
            .unary(
                "show-service",
                FlatRequest::finish(builder, root),
                async |client, request| client.get_service(request).await,
            )
            .await?;
        let response = response.root();
        output::data(
            || response,
            || {
                println!("{} 0x{:08x}", output::dim("hash mask:"), response.hash_mask());
                println!("{} 0x{:08x}", output::dim("index mask:"), response.index_mask());
                let servers = response.real_servers().unwrap_or_default();
                if servers.is_empty() {
                    output::empty(format_args!("no real servers for {}", cmd.name));
                    return;
                }
                let rows: Vec<_> = servers.iter().map(RealServerRow::from).collect();
                display::print_table_from_entries(rows);
            },
        );
        Ok(())
    }

    pub async fn update_module_config(&mut self, cmd: ModuleConfigCmd) -> Result<(), Error> {
        let request = cmd
            .request(false)
            .map_err(|err| self.service.invalid("update-module-config", err))?;
        self.service
            .unary("update-module-config", request, async |client, request| {
                client.update_module_config(request).await
            })
            .await?;
        output::success(
            "update-module-config",
            format_args!("Updated module config {}.", cmd.name),
        );
        Ok(())
    }

    pub async fn list_module_configs(&mut self) -> Result<(), Error> {
        let mut builder = FlatBufferBuilder::new();
        let root = fb::ListModuleConfigsRequest::create(&mut builder, &fb::ListModuleConfigsRequestArgs {});
        let response = self
            .service
            .unary(
                "list-module-configs",
                FlatRequest::finish(builder, root),
                async |client, request| client.list_module_configs(request).await,
            )
            .await?;
        let configs = response.root().configs().unwrap_or_default();
        output::data(
            || configs,
            || {
                if configs.is_empty() {
                    output::empty(format_args!("no module configs"));
                    return;
                }
                for name in configs.iter() {
                    println!("{name}");
                }
            },
        );
        Ok(())
    }

    pub async fn update_real_server_state(&mut self, cmd: RealServerCmd) -> Result<(), Error> {
        let mut builder = FlatBufferBuilder::new();
        let args = fb::UpdateRealServerStateRequestArgs {
            service: Some(builder.create_string(&cmd.service)),
            real_server_index: cmd.real_server_index,
            enabled: cmd.enabled,
        };
        let root = fb::UpdateRealServerStateRequest::create(&mut builder, &args);
        self.service
            .unary(
                "update-real-server-state",
                FlatRequest::finish(builder, root),
                async |client, request| client.update_real_server_state(request).await,
            )
            .await?;
        output::success(
            "update-real-server-state",
            format_args!(
                "Set real server {} state of {} to {}.",
                cmd.real_server_index, cmd.service, cmd.enabled
            ),
        );
        Ok(())
    }

    pub async fn list_sessions(&mut self, cmd: SessionsCmd) -> Result<(), Error> {
        let mut builder = FlatBufferBuilder::new();
        let args = fb::ListSessionsRequestArgs {
            service: Some(builder.create_string(&cmd.service)),
            cursor: cmd.cursor.unwrap_or(0),
            limit: cmd.limit,
        };
        let root = fb::ListSessionsRequest::create(&mut builder, &args);
        let response = self
            .service
            .unary(
                "list-sessions",
                FlatRequest::finish(builder, root),
                async |client, request| client.list_sessions(request).await,
            )
            .await?;
        let response = response.root();
        output::data(
            || response,
            || {
                let sessions = response.sessions().unwrap_or_default();
                if sessions.is_empty() {
                    output::empty(format_args!("no sessions for {}", cmd.service));
                    return;
                }
                let rows: Vec<_> = sessions
                    .iter()
                    .map(|record| SessionRow::of(record, response.now_ns()))
                    .collect();
                display::print_table_from_entries(rows);
                if response.next_cursor() != 0 {
                    output::empty(format_args!(
                        "more sessions available: rerun with --cursor {}",
                        response.next_cursor()
                    ));
                }
            },
        );
        Ok(())
    }

    pub async fn update_real_server_weight(&mut self, cmd: WeightCmd) -> Result<(), Error> {
        let mut builder = FlatBufferBuilder::new();
        let args = fb::UpdateRealServerWeightRequestArgs {
            service: Some(builder.create_string(&cmd.service)),
            real_server_index: cmd.real_server_index,
            weight: cmd.weight,
        };
        let root = fb::UpdateRealServerWeightRequest::create(&mut builder, &args);
        self.service
            .unary(
                "update-real-server-weight",
                FlatRequest::finish(builder, root),
                async |client, request| client.update_real_server_weight(request).await,
            )
            .await?;
        output::success(
            "update-real-server-weight",
            format_args!(
                "Set real server {} weight of {} to {}.",
                cmd.real_server_index, cmd.service, cmd.weight
            ),
        );
        Ok(())
    }
}
