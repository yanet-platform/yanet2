use core::net::IpAddr;
use std::path::{Path, PathBuf};

use clap::{ArgAction, Parser};
use l3bpb::{
    CreateServiceRequest, DeleteServiceRequest, GetServiceRequest, ListModuleConfigsRequest, ListServicesRequest,
    ListSessionsRequest, ModuleConfig, UpdateModuleConfigRequest, UpdateRealServerStateRequest,
    UpdateRealServerWeightRequest, UpdateServiceRequest, VirtualService, l3b_service_client::L3bServiceClient,
    l3b_service_server::SERVICE_NAME,
};
use serde::Deserialize;
use tabled::Tabled;
use tonic::codec::CompressionEncoding;
use ync::{
    client::{ConnectionArgs, LayeredChannel, Service},
    display,
    errors::Error,
    output::{self, CommonFormat},
};

mod document;
mod v2;

#[cfg(test)]
mod v2_test;

#[cfg(test)]
mod test;

// These dependencies are exercised by the public-command integration tests.
#[cfg(test)]
use {serde_json as _, tokio as _};

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod l3bpb {
    use serde::Serialize;

    tonic::include_proto!("modules.l3b.controlplane.l3bpb.v1");
}

/// The v2 messages, whose policy binding carries ACL rules.
///
/// The v2 build maps the ACL package to [`aclpb_v1`], so the two generated
/// halves of one message graph still live in this crate.
#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod l3bpb_v2 {
    tonic::include_proto!("modules.l3b.controlplane.l3bpb.v2");
}

/// The generated ACL package the v2 policy binding refers to.
#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod aclpb_v1 {
    tonic::include_proto!("modules.acl.controlplane.aclpb.v1");
}

/// Serializes an action kind as its declared name, an undeclared number as the
/// number itself.
fn serialize_action_kind<S: serde::Serializer>(kind: &i32, serializer: S) -> Result<S::Ok, S::Error> {
    commonpb::serde_with::declared_name(kind, serializer, aclpb_v1::ActionKind::as_str_name)
}

/// Deserializes an action kind from its declared name in any case or its
/// number; null is PASS, as the native mapping says. Whether the kind is one
/// the Service policy accepts is checked with the whole rule.
fn deserialize_action_kind<'de, D: serde::Deserializer<'de>>(deserializer: D) -> Result<i32, D::Error> {
    commonpb::serde_with::from_declared_name(deserializer, aclpb_v1::ActionKind::from_str_name)
}

/// Deserializes a native repeated field, whose absent, null and empty forms all
/// mean empty, so `actions: null` is the same authored rule as no actions.
fn deserialize_null_as_empty<'de, D, T>(deserializer: D) -> Result<Vec<T>, D::Error>
where
    D: serde::Deserializer<'de>,
    T: serde::Deserialize<'de>,
{
    Ok(Option::<Vec<T>>::deserialize(deserializer)?.unwrap_or_default())
}

/// Deserializes a required string. An unquoted null and an empty value are
/// rejected here, because the YAML decoder would otherwise hand over the text
/// `null` or `""` as if the author had quoted it; a missing field and a quoted
/// empty string are left to validation.
fn deserialize_required_string<'de, D: serde::Deserializer<'de>>(deserializer: D) -> Result<String, D::Error> {
    Option::<String>::deserialize(deserializer)?
        .ok_or_else(|| serde::de::Error::custom("a required string must not be null; quote it for that name"))
}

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
    /// Operate the second generation of the protocol.
    V2(v2::V2Cmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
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
            Self::V2(cmd) => cmd.command.action_name(),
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
    source_network: commonpb::pb::IpNetwork,
}

/// One source-side match rule.
#[derive(Debug, Deserialize)]
struct SourceFilterRuleDoc {
    /// IPv6 source networks the rule accepts.
    net6s: Vec<commonpb::pb::IPv6Network>,
    /// IPv4 source networks the rule accepts.
    net4s: Vec<commonpb::pb::IPv4Network>,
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

impl ModuleConfigDocument {
    /// Converts the document into the wire rules, rejecting protocols the
    /// dataplane never classifies.
    fn try_rules(&self) -> Result<Vec<l3bpb::DestinationFilterRule>, String> {
        self.destination_filter_rules
            .iter()
            .map(l3bpb::DestinationFilterRule::try_from)
            .collect()
    }
}

/// One destination-side classification rule.
#[derive(Debug, Deserialize)]
struct DestinationRuleDoc {
    /// IPv6 destination networks the rule matches.
    net6s: Vec<commonpb::pb::IPv6Network>,
    /// IPv4 destination networks the rule matches.
    net4s: Vec<commonpb::pb::IPv4Network>,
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

impl From<&RangeDoc> for filterpb::pb::PortRange {
    fn from(range: &RangeDoc) -> Self {
        Self {
            from: u32::from(range.from),
            to: u32::from(range.to),
        }
    }
}

/// Protocols the dataplane submits to the destination classifier; a document
/// naming anything else installs a rule that can never match. TCP and UDP
/// match on their flag byte, ICMP and ICMPv6 on their type byte; the echo
/// types additionally receive a balancer-generated reply.
const fn classified_protocol(proto: u8) -> bool {
    matches!(proto, 1 | 6 | 17 | 58)
}

impl TryFrom<&ProtoRangeDoc> for filterpb::pb::ProtoRange {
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
        Ok(Self {
            from: (u32::from(proto) << 8) | subtype_from,
            to: (u32::from(proto) << 8) | subtype_to,
        })
    }
}

impl From<&RealServerDoc> for l3bpb::RealServer {
    fn from(server: &RealServerDoc) -> Self {
        Self {
            destination_address: commonpb::ip_octets(server.destination_address),
            source_network: Some(server.source_network),
        }
    }
}

impl From<&SourceFilterRuleDoc> for l3bpb::SourceFilterRule {
    fn from(rule: &SourceFilterRuleDoc) -> Self {
        Self {
            net6s: rule.net6s.clone(),
            net4s: rule.net4s.clone(),
            port_ranges: rule.port_ranges.iter().map(Into::into).collect(),
        }
    }
}

impl TryFrom<&DestinationRuleDoc> for l3bpb::DestinationFilterRule {
    type Error = String;

    fn try_from(rule: &DestinationRuleDoc) -> Result<Self, String> {
        let mut proto_ranges = Vec::with_capacity(rule.proto_ranges.len());
        for range in &rule.proto_ranges {
            proto_ranges.push(filterpb::pb::ProtoRange::try_from(range)?);
        }
        Ok(Self {
            net6s: rule.net6s.clone(),
            net4s: rule.net4s.clone(),
            proto_ranges,
            service: rule.service.clone(),
        })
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
    /// Builds the wire configuration from command flags and an optional
    /// document.
    pub fn load(&self, strict: bool) -> Result<VirtualService, String> {
        let mut service = VirtualService {
            name: self.name.clone(),
            hash_mask: self.hash_mask,
            index_mask: self.index_mask,
            ..Default::default()
        };

        if let Some(path) = &self.file {
            let document: ServiceDocument = load_document(path, strict)?;
            service.real_servers = document.real_servers.iter().map(Into::into).collect();
            service.source_filter_rules = document.source_filter_rules.iter().map(Into::into).collect();
            service.session_index_size = document.session_index_size;
            service.scheduler_flags = document.scheduler_flags;
            service.flags = document.flags;
            if let Some(marking) = &document.dscp {
                service.dscp_flags = marking.dscp_flags();
            }
            service.session_timeouts = Some(l3bpb::SessionTimeouts {
                tcp: document.session_timeouts.tcp,
                tcp_syn: document.session_timeouts.tcp_syn,
                tcp_syn_ack: document.session_timeouts.tcp_syn_ack,
                tcp_fin: document.session_timeouts.tcp_fin,
                udp: document.session_timeouts.udp,
                other: document.session_timeouts.other,
            });
        }

        Ok(service)
    }
}

impl ModuleConfigCmd {
    /// Builds destination rules without issuing a mutation.
    pub fn load(&self, strict: bool) -> Result<ModuleConfig, String> {
        let mut config = ModuleConfig {
            name: self.name.clone(),
            ..Default::default()
        };
        if let Some(path) = &self.file {
            let document: ModuleConfigDocument = load_document(path, strict)?;
            config.destination_filter_rules = document
                .try_rules()
                .map_err(|err| format!("invalid document {}: destination_filter_rules: {err}", path.display()))?;
        }
        Ok(config)
    }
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
    fn of(record: &l3bpb::SessionRecord, now_ns: u64) -> Self {
        let source = match commonpb::ip_from_octets(&record.source_address) {
            Ok(address) => format!("[{address}]:{}", record.source_port),
            Err(_) => format!("[?]:{}", record.source_port),
        };
        let real = commonpb::ip_from_octets(&record.real_address)
            .map_or_else(|_| "?".to_string(), |address| address.to_string());

        let remaining = record.expires_at.saturating_sub(now_ns);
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

impl From<&l3bpb::RealServerState> for RealServerRow {
    fn from(real: &l3bpb::RealServerState) -> Self {
        let destination = commonpb::ip_from_octets(&real.destination_address)
            .map_or_else(|_| "?".to_string(), |address| address.to_string());
        let source_net = real
            .source_network
            .as_ref()
            .map_or_else(|| "-".to_string(), ToString::to_string);

        Self {
            destination,
            source_net,
            weight: real.weight.to_string(),
            state: if real.enabled { "enabled" } else { "disabled" }.to_string(),
        }
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| (cmd.verbose, cmd.format), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    match &cmd.mode {
        ModeCmd::ValidateService(validation) => {
            ServiceCmd {
                name: String::new(),
                hash_mask: 0,
                index_mask: 0,
                file: Some(validation.path.clone()),
            }
            .load(true)
            .map_err(|err| Error::invalid_argument(action, "local", err))?;
            output::success(action, format_args!("Service document is valid."));
            return Ok(());
        }
        ModeCmd::ValidateModuleConfig(validation) => {
            ModuleConfigCmd {
                name: String::new(),
                file: Some(validation.path.clone()),
            }
            .load(true)
            .map_err(|err| Error::invalid_argument(action, "local", err))?;
            output::success(action, format_args!("Module document is valid."));
            return Ok(());
        }
        _ => {}
    }
    if let ModeCmd::V2(v2) = &cmd.mode {
        return v2::run(&cmd.connection, v2.clone()).await;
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

    fn invalid(&self, verb: &'static str, message: String) -> Error {
        self.service.invalid(verb, message)
    }

    pub async fn create_service(&mut self, cmd: ServiceCmd) -> Result<(), Error> {
        let service = cmd.load(false).map_err(|err| self.invalid("create-service", err))?;
        let request = CreateServiceRequest { service: Some(service) };
        log::trace!("create service request: {request:?}");
        self.service
            .client()
            .create_service(request)
            .await
            .map_err(self.service.status("create-service"))?;
        output::success("create-service", format_args!("Created service {}.", cmd.name));
        Ok(())
    }

    pub async fn update_service(&mut self, cmd: ServiceCmd) -> Result<(), Error> {
        let service = cmd.load(false).map_err(|err| self.invalid("update-service", err))?;
        let request = UpdateServiceRequest { service: Some(service) };
        log::trace!("update service request: {request:?}");
        self.service
            .client()
            .update_service(request)
            .await
            .map_err(self.service.status("update-service"))?;
        output::success("update-service", format_args!("Updated service {}.", cmd.name));
        Ok(())
    }

    pub async fn delete_service(&mut self, cmd: NameCmd) -> Result<(), Error> {
        let request = DeleteServiceRequest { name: cmd.name.clone() };
        log::trace!("delete service request: {request:?}");
        self.service
            .client()
            .delete_service(request)
            .await
            .map_err(self.service.status("delete-service"))?;
        output::success("delete-service", format_args!("Deleted service {}.", cmd.name));
        Ok(())
    }

    pub async fn list_services(&mut self) -> Result<(), Error> {
        let request = ListServicesRequest {};
        log::trace!("list services request: {request:?}");
        let response = self
            .service
            .client()
            .list_services(ListServicesRequest {})
            .await
            .map_err(self.service.status("list-services"))?
            .into_inner();
        log::debug!("list services response: {response:?}");

        output::data(
            || &response.services,
            || {
                if response.services.is_empty() {
                    output::empty(format_args!("no services"));
                    return;
                }
                for name in &response.services {
                    println!("{name}");
                }
            },
        );

        Ok(())
    }

    pub async fn show_service(&mut self, cmd: NameCmd) -> Result<(), Error> {
        let request = GetServiceRequest { name: cmd.name.clone() };
        log::trace!("get service request: {request:?}");
        let response = self
            .service
            .client()
            .get_service(request)
            .await
            .map_err(self.service.status("show-service"))?
            .into_inner();
        log::debug!("get service response: {response:?}");

        output::data(
            || &response,
            || {
                println!("{} 0x{:08x}", output::dim("hash mask:"), response.hash_mask);
                println!("{} 0x{:08x}", output::dim("index mask:"), response.index_mask);
                if response.real_servers.is_empty() {
                    output::empty(format_args!("no real servers for {}", cmd.name));
                    return;
                }
                let rows: Vec<RealServerRow> = response.real_servers.iter().map(RealServerRow::from).collect();
                display::print_table_from_entries(rows);
            },
        );

        Ok(())
    }

    pub async fn update_module_config(&mut self, cmd: ModuleConfigCmd) -> Result<(), Error> {
        let config = cmd
            .load(false)
            .map_err(|err| self.invalid("update-module-config", err))?;
        let request = UpdateModuleConfigRequest { config: Some(config) };
        log::trace!("update module config request: {request:?}");
        self.service
            .client()
            .update_module_config(request)
            .await
            .map_err(self.service.status("update-module-config"))?;
        output::success(
            "update-module-config",
            format_args!("Updated module config {}.", cmd.name),
        );
        Ok(())
    }

    pub async fn list_module_configs(&mut self) -> Result<(), Error> {
        let request = ListModuleConfigsRequest {};
        log::trace!("list module configs request: {request:?}");
        let response = self
            .service
            .client()
            .list_module_configs(ListModuleConfigsRequest {})
            .await
            .map_err(self.service.status("list-module-configs"))?
            .into_inner();
        log::debug!("list module configs response: {response:?}");

        output::data(
            || &response.configs,
            || {
                if response.configs.is_empty() {
                    output::empty(format_args!("no module configs"));
                    return;
                }
                for name in &response.configs {
                    println!("{name}");
                }
            },
        );

        Ok(())
    }

    pub async fn update_real_server_state(&mut self, cmd: RealServerCmd) -> Result<(), Error> {
        let request = UpdateRealServerStateRequest {
            service: cmd.service.clone(),
            real_server_index: cmd.real_server_index,
            enabled: cmd.enabled,
        };
        log::trace!("update real server state request: {request:?}");
        self.service
            .client()
            .update_real_server_state(request)
            .await
            .map_err(self.service.status("update-real-server-state"))?;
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
        let request = ListSessionsRequest {
            service: cmd.service.clone(),
            cursor: cmd.cursor.unwrap_or(0),
            limit: cmd.limit,
        };
        log::trace!("list sessions request: {request:?}");
        let response = self
            .service
            .client()
            .list_sessions(request)
            .await
            .map_err(self.service.status("list-sessions"))?
            .into_inner();
        log::debug!("list sessions response: {response:?}");

        output::data(
            || &response,
            || {
                if response.sessions.is_empty() {
                    output::empty(format_args!("no sessions for {}", cmd.service));
                    return;
                }
                let rows: Vec<SessionRow> = response
                    .sessions
                    .iter()
                    .map(|record| SessionRow::of(record, response.now_ns))
                    .collect();
                display::print_table_from_entries(rows);
                if response.next_cursor != 0 {
                    output::empty(format_args!(
                        "more sessions available: rerun with --cursor {}",
                        response.next_cursor
                    ));
                }
            },
        );

        Ok(())
    }

    pub async fn update_real_server_weight(&mut self, cmd: WeightCmd) -> Result<(), Error> {
        let request = UpdateRealServerWeightRequest {
            service: cmd.service.clone(),
            real_server_index: cmd.real_server_index,
            weight: cmd.weight,
        };
        log::trace!("update real server weight request: {request:?}");
        self.service
            .client()
            .update_real_server_weight(request)
            .await
            .map_err(self.service.status("update-real-server-weight"))?;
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
