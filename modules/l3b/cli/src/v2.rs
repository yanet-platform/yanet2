//! Command surface of the l3b v2 protocol.

use core::{cmp::Ordering, fmt::Write, net::IpAddr};

use base64::{
    Engine,
    engine::general_purpose::{
        STANDARD as BASE64, STANDARD_NO_PAD as BASE64_NO_PAD, URL_SAFE as BASE64_URL,
        URL_SAFE_NO_PAD as BASE64_URL_NO_PAD,
    },
};
use clap::{Parser, ValueEnum};
use pb::{l3b_service_client::L3bServiceClient, l3b_service_server::SERVICE_NAME};
use prost::Message;
use tabled::builder::Builder;
use tonic::codec::CompressionEncoding;
use ync::{
    client::{ConnectionArgs, LayeredChannel, Service},
    display,
    errors::Error,
    metrics::format_number,
    output,
};

mod human;
pub mod legacy;

use crate::{document, l3bpb_v2 as pb};

#[derive(Debug, Clone, Parser)]
pub struct V2Cmd {
    #[clap(subcommand)]
    pub command: Surface,
}

#[derive(Debug, Clone, Parser)]
pub enum Surface {
    /// Request a create permit or resolve an earlier creation attempt.
    PrepareCreate(PrepareCreateCmd),
    /// Virtual services.
    #[clap(subcommand)]
    Vs(VsSurface),
    /// List, enable, disable or reweight real servers.
    #[clap(subcommand)]
    Real(RealSurface),
    /// Services.
    #[clap(subcommand)]
    Service(ServiceSurface),
    /// Module configurations.
    #[clap(subcommand)]
    ModuleConfig(ModuleConfigSurface),
}

#[derive(Debug, Clone, Parser)]
pub enum RealSurface {
    /// Show admin state, health, effective state and weights.
    List(VirtualServiceStatusCmd),
    /// Allow a real to receive traffic when healthy.
    Enable(Target),
    /// Stop assigning new connections to a real.
    Disable(Target),
    /// Set a real's configured weight.
    SetWeight {
        #[command(flatten)]
        target: Target,
        weight: u32,
    },
    /// Apply a YAML batch of state changes.
    ApplyState(StateCmd),
    /// Apply a YAML batch of weights.
    ApplyWeight(WeightCmd),
}

#[derive(Debug, Clone, Parser)]
pub struct Target {
    /// Virtual service name.
    name: String,
    /// Real destination address.
    address: IpAddr,
    /// Disambiguate reals at the same address.
    #[arg(long)]
    port: Option<u16>,
    /// Match only the real with an absent port.
    #[arg(long, conflicts_with = "port")]
    no_port: bool,
    /// Require the version observed by a previous read.
    #[arg(long)]
    expected_token: Option<String>,
}

/// Operations on one virtual service.
#[derive(Debug, Clone, Parser)]
pub enum VsSurface {
    /// Create a virtual service under a permit.
    Create(CreateVirtualServiceCmd),
    /// Replace the writable block of a virtual service.
    Update(UpdateVirtualServiceCmd),
    /// Delete a virtual service.
    Delete(TokenNameCmd),
    /// Page through the virtual services, optionally of one parent.
    List(ListVirtualServicesCmd),
    /// Page through the accepted export of a virtual service.
    Get(ReadCmd),
    /// Report the runtime state of a virtual service.
    Status(VirtualServiceStatusCmd),
    /// Grow the session capacity of a virtual service.
    ResizeSessions(ResizeSessionsCmd),
    /// Page through the logical sessions of a virtual service.
    ListSessions(SessionsCmd),
}

/// Operations on one service.
#[derive(Debug, Clone, Parser)]
pub enum ServiceSurface {
    /// Create a service under a permit.
    Create(CreateServiceCmd),
    /// Delete a service.
    Delete(TokenNameCmd),
    /// Page through the service names.
    List(ListCmd),
    /// Page through the accepted export of a service.
    Get(ReadCmd),
    /// Report publication status of a service without counter groups.
    Status(ServiceStatusCmd),
}

/// Operations on one module configuration.
#[derive(Debug, Clone, Parser)]
pub enum ModuleConfigSurface {
    /// Create a module configuration under a permit.
    Create(CreateModuleConfigCmd),
    /// Replace the writable block of a module configuration.
    Update(UpdateModuleConfigCmd),
    /// Delete a module configuration.
    Delete(TokenNameCmd),
    /// Page through the module configuration names.
    List(ListCmd),
    /// Page through the accepted export of a module configuration.
    Get(ReadCmd),
    /// Report publication status and counter groups of a module configuration.
    Status(ModuleConfigStatusCmd),
}

/// One v2 operation after the command surface has been parsed.
///
/// The surface is grouped for the caller; the wire calls are not, so the
/// groups are flattened before dispatch.
#[derive(Debug, Clone)]
enum Operation {
    ChangeReal(Target, Change),
    PrepareCreate(PrepareCreateCmd),
    CreateVirtualService(CreateVirtualServiceCmd),
    UpdateVirtualService(UpdateVirtualServiceCmd),
    DeleteVirtualService(TokenNameCmd),
    ListVirtualServices(ListVirtualServicesCmd),
    GetVirtualService(ReadCmd),
    GetVirtualServiceStatus(VirtualServiceStatusCmd),
    ResizeVirtualServiceSessions(ResizeSessionsCmd),
    ListSessions(SessionsCmd),
    CreateModuleConfig(CreateModuleConfigCmd),
    UpdateModuleConfig(UpdateModuleConfigCmd),
    DeleteModuleConfig(TokenNameCmd),
    ListModuleConfigs(ListCmd),
    GetModuleConfig(ReadCmd),
    GetModuleConfigStatus(ModuleConfigStatusCmd),
    UpdateRealServerState(StateCmd),
    UpdateRealServerWeight(WeightCmd),
    CreateService(CreateServiceCmd),
    DeleteService(TokenNameCmd),
    ListServices(ListCmd),
    GetService(ReadCmd),
    GetServiceStatus(ServiceStatusCmd),
}

#[derive(Debug, Clone)]
enum Change {
    State(bool),
    Weight(u32),
}

impl Surface {
    /// The action name used in status messages and permission records.
    pub fn action_name(&self) -> &'static str {
        match self {
            Self::PrepareCreate(..) => "prepare-create",
            Self::Real(RealSurface::List(_)) => "get-virtual-service-status",
            Self::Real(RealSurface::SetWeight { .. } | RealSurface::ApplyWeight(_)) => "update-real-server-weight",
            Self::Real(_) => "update-real-server-state",
            Self::Vs(cmd) => cmd.action(),
            Self::Service(cmd) => cmd.action(),
            Self::ModuleConfig(cmd) => cmd.action(),
        }
    }

    fn operation(self) -> Operation {
        match self {
            Self::PrepareCreate(cmd) => Operation::PrepareCreate(cmd),
            Self::Real(cmd) => match cmd {
                RealSurface::List(cmd) => Operation::GetVirtualServiceStatus(cmd),
                RealSurface::Enable(target) => Operation::ChangeReal(target, Change::State(true)),
                RealSurface::Disable(target) => Operation::ChangeReal(target, Change::State(false)),
                RealSurface::SetWeight { target, weight } => Operation::ChangeReal(target, Change::Weight(weight)),
                RealSurface::ApplyState(cmd) => Operation::UpdateRealServerState(cmd),
                RealSurface::ApplyWeight(cmd) => Operation::UpdateRealServerWeight(cmd),
            },
            Self::Vs(cmd) => match cmd {
                VsSurface::Create(cmd) => Operation::CreateVirtualService(cmd),
                VsSurface::Update(cmd) => Operation::UpdateVirtualService(cmd),
                VsSurface::Delete(cmd) => Operation::DeleteVirtualService(cmd),
                VsSurface::List(cmd) => Operation::ListVirtualServices(cmd),
                VsSurface::Get(cmd) => Operation::GetVirtualService(cmd),
                VsSurface::Status(cmd) => Operation::GetVirtualServiceStatus(cmd),
                VsSurface::ResizeSessions(cmd) => Operation::ResizeVirtualServiceSessions(cmd),
                VsSurface::ListSessions(cmd) => Operation::ListSessions(cmd),
            },
            Self::Service(cmd) => match cmd {
                ServiceSurface::Create(cmd) => Operation::CreateService(cmd),
                ServiceSurface::Delete(cmd) => Operation::DeleteService(cmd),
                ServiceSurface::List(cmd) => Operation::ListServices(cmd),
                ServiceSurface::Get(cmd) => Operation::GetService(cmd),
                ServiceSurface::Status(cmd) => Operation::GetServiceStatus(cmd),
            },
            Self::ModuleConfig(cmd) => match cmd {
                ModuleConfigSurface::Create(cmd) => Operation::CreateModuleConfig(cmd),
                ModuleConfigSurface::Update(cmd) => Operation::UpdateModuleConfig(cmd),
                ModuleConfigSurface::Delete(cmd) => Operation::DeleteModuleConfig(cmd),
                ModuleConfigSurface::List(cmd) => Operation::ListModuleConfigs(cmd),
                ModuleConfigSurface::Get(cmd) => Operation::GetModuleConfig(cmd),
                ModuleConfigSurface::Status(cmd) => Operation::GetModuleConfigStatus(cmd),
            },
        }
    }
}

impl VsSurface {
    fn action(&self) -> &'static str {
        match self {
            Self::Create(..) => "create-virtual-service",
            Self::Update(..) => "update-virtual-service",
            Self::Delete(..) => "delete-virtual-service",
            Self::List(..) => "list-virtual-services",
            Self::Get(..) => "get-virtual-service",
            Self::Status(..) => "get-virtual-service-status",
            Self::ResizeSessions(..) => "resize-virtual-service-sessions",
            Self::ListSessions(..) => "list-sessions",
        }
    }
}

impl ServiceSurface {
    fn action(&self) -> &'static str {
        match self {
            Self::Create(..) => "create-service",
            Self::Delete(..) => "delete-service",
            Self::List(..) => "list-services",
            Self::Get(..) => "get-service",
            Self::Status(..) => "get-service-status",
        }
    }
}

impl ModuleConfigSurface {
    fn action(&self) -> &'static str {
        match self {
            Self::Create(..) => "create-module-config",
            Self::Update(..) => "update-module-config",
            Self::Delete(..) => "delete-module-config",
            Self::List(..) => "list-module-configs",
            Self::Get(..) => "get-module-config",
            Self::Status(..) => "get-module-config-status",
        }
    }
}

/// Object class a create permit is issued for.
#[derive(Debug, Clone, Copy, ValueEnum)]
pub enum KindArg {
    Service,
    VirtualService,
    ModuleConfig,
}

impl From<KindArg> for i32 {
    fn from(value: KindArg) -> Self {
        match value {
            KindArg::Service => pb::Kind::Service as i32,
            KindArg::VirtualService => pb::Kind::VirtualService as i32,
            KindArg::ModuleConfig => pb::Kind::ModuleConfig as i32,
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct PrepareCreateCmd {
    /// Object class the permit is issued for.
    pub kind: KindArg,
    /// Name the create will use.
    pub name: String,
    /// Close this attempt and read the current incarnation instead of issuing a
    /// permit.
    #[arg(long, value_name = "BASE64")]
    pub resolve_incarnation: Option<String>,
}

#[derive(Debug, Clone, Parser)]
pub struct CreateVirtualServiceCmd {
    /// Virtual service name.
    pub name: String,
    /// YAML document with the writable block of the service.
    #[arg(long, value_name = "PATH")]
    pub file: std::path::PathBuf,
    /// Use a pre-issued permit instead of preparing automatically.
    #[arg(long)]
    pub permit: Option<String>,
    /// Initial session capacity; omit to let the profile decide.
    #[arg(long)]
    pub initial_session_slots: Option<u32>,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateVirtualServiceCmd {
    /// Virtual service name.
    pub name: String,
    /// YAML document with the writable block of the service.
    #[arg(long, value_name = "PATH")]
    pub file: std::path::PathBuf,
    /// Accepted token of the version being replaced, base64 encoded.
    #[arg(long)]
    pub expected_token: String,
}

#[derive(Debug, Clone, Parser)]
pub struct TokenNameCmd {
    /// Object name.
    pub name: String,
    /// Accepted token of the version being deleted, base64 encoded.
    #[arg(long)]
    pub expected_token: String,
}

#[derive(Debug, Clone, Parser)]
pub struct ListVirtualServicesCmd {
    /// Scan all pages and show only services known not to be serving.
    #[arg(long)]
    pub unready: bool,
    /// Parent service name; the filter needs both this and the incarnation.
    #[arg(long, requires = "parent_incarnation")]
    pub parent: Option<String>,
    /// Parent incarnation, base64 encoded; the filter needs both this and the
    /// name.
    #[arg(long, requires = "parent")]
    pub parent_incarnation: Option<String>,
    /// Continuation from a previous run, base64 encoded.
    #[arg(long)]
    pub cursor: Option<String>,
    /// Page size; 0 selects the server default.
    #[arg(long, default_value_t = 0)]
    pub limit: u32,
}

#[derive(Debug, Clone, Parser)]
pub struct ListCmd {
    /// Continuation from a previous run, base64 encoded.
    #[arg(long)]
    pub cursor: Option<String>,
    /// Page size; 0 selects the server default.
    #[arg(long, default_value_t = 0)]
    pub limit: u32,
}

#[derive(Debug, Clone, Parser)]
pub struct ReadCmd {
    /// Object name.
    pub name: String,
    /// Limit the assembled export to this many bytes.
    #[arg(long, default_value_t = DEFAULT_EXPORT_BYTES, value_parser = clap::value_parser!(u32).range(1..))]
    pub config_max_export_bytes: u32,
}

#[derive(Debug, Clone, Parser)]
pub struct VirtualServiceStatusCmd {
    /// Virtual service name.
    pub name: String,
    /// Continuation from a previous run, base64 encoded.
    #[arg(long)]
    pub cursor: Option<String>,
    /// Page size; 0 selects the server default.
    #[arg(long, default_value_t = 0)]
    pub limit: u32,
    /// Restrict the read to one incarnation, base64 encoded.
    #[arg(long)]
    pub incarnation: Option<String>,
}

#[derive(Debug, Clone, Parser)]
pub struct ResizeSessionsCmd {
    /// Virtual service name.
    pub name: String,
    /// Accepted token of the version being changed, base64 encoded.
    #[arg(long)]
    pub expected_token: String,
    /// Requested capacity.
    #[arg(long)]
    pub new_slots: u32,
}

#[derive(Debug, Clone, Parser)]
pub struct SessionsCmd {
    /// Virtual service name.
    pub name: String,
    /// Continuation from a previous run, base64 encoded.
    #[arg(long)]
    pub cursor: Option<String>,
    /// Page size; 0 selects the server default.
    #[arg(long, default_value_t = 0)]
    pub limit: u32,
}

#[derive(Debug, Clone, Parser)]
pub struct CreateModuleConfigCmd {
    /// Module configuration name.
    pub name: String,
    /// YAML document with the bindings of the configuration.
    #[arg(long, value_name = "PATH")]
    pub file: std::path::PathBuf,
    /// Use a pre-issued permit instead of preparing automatically.
    #[arg(long)]
    pub permit: Option<String>,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateModuleConfigCmd {
    /// Module configuration name.
    pub name: String,
    /// YAML document with the bindings of the configuration.
    #[arg(long, value_name = "PATH")]
    pub file: std::path::PathBuf,
    /// Accepted token of the version being replaced, base64 encoded.
    #[arg(long)]
    pub expected_token: String,
}

#[derive(Debug, Clone, Parser)]
pub struct ModuleConfigStatusCmd {
    /// Module configuration name.
    pub name: String,
    /// Continuation from a previous run, base64 encoded.
    #[arg(long)]
    pub cursor: Option<String>,
    /// Page size; 0 selects the server default.
    #[arg(long, default_value_t = 0)]
    pub limit: u32,
}

#[derive(Debug, Clone, Parser)]
pub struct StateCmd {
    /// Virtual service name.
    pub name: String,
    /// Accepted token of the version being changed, base64 encoded.
    #[arg(long)]
    pub expected_token: String,
    /// YAML document listing the reals and their requested state.
    #[arg(long, value_name = "PATH")]
    pub file: std::path::PathBuf,
}

#[derive(Debug, Clone, Parser)]
pub struct WeightCmd {
    /// Virtual service name.
    pub name: String,
    /// Accepted token of the version being changed, base64 encoded.
    #[arg(long)]
    pub expected_token: String,
    /// YAML document listing the reals and their requested weights.
    #[arg(long, value_name = "PATH")]
    pub file: std::path::PathBuf,
}

#[derive(Debug, Clone, Parser)]
pub struct CreateServiceCmd {
    /// Service name.
    pub name: String,
    /// Use a pre-issued permit instead of preparing automatically.
    #[arg(long)]
    pub permit: Option<String>,
}

#[derive(Debug, Clone, Parser)]
pub struct ServiceStatusCmd {
    /// Service name.
    pub name: String,
    /// Continuation from a previous run, base64 encoded.
    #[arg(long)]
    pub cursor: Option<String>,
    /// Page size; 0 selects the server default.
    #[arg(long, default_value_t = 0)]
    pub limit: u32,
}

/// Writable block of a virtual service, without its name.
#[derive(Debug, serde::Deserialize, serde::Serialize)]
pub struct VirtualServiceDocument {
    pub key: VirtualServiceKeyDocument,
    pub parent: ObjectRefDocument,
    pub reals: Vec<RealDocument>,
    #[serde(default, deserialize_with = "document_enum", skip_serializing_if = "Option::is_none")]
    pub scheduler: Option<SchedulerDocument>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ops: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub wlc_power: Option<u32>,
    #[serde(default, deserialize_with = "deserialize_timeouts")]
    pub session_timeouts: TimeoutsDocument,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_base_ipv4: Option<IpAddr>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_base_ipv6: Option<IpAddr>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_override_ipv4: Option<IpAddr>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_template_ipv6: Option<TemplateDocument>,
    #[serde(default, deserialize_with = "document_enum", skip_serializing_if = "Option::is_none")]
    pub encapsulation: Option<EncapsulationDocument>,
    #[serde(
        default,
        deserialize_with = "document::scalar",
        skip_serializing_if = "Option::is_none"
    )]
    pub metadata: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_session_slots: Option<u32>,
}

#[derive(Debug, serde::Deserialize, serde::Serialize)]
pub struct VirtualServiceKeyDocument {
    pub vip: IpAddr,
    #[serde(default, deserialize_with = "document_enum", skip_serializing_if = "Option::is_none")]
    pub protocol: Option<TransportDocument>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub port: Option<u32>,
}

#[derive(Debug, serde::Deserialize, serde::Serialize)]
pub struct ObjectRefDocument {
    // Both are required identities: an unquoted null must reject instead of
    // becoming the name `null` or the base64 of the text `null`.
    #[serde(deserialize_with = "crate::deserialize_required_string")]
    pub name: String,
    /// Incarnation, base64 encoded.
    #[serde(deserialize_with = "crate::deserialize_required_string")]
    pub incarnation: String,
}

#[derive(Debug, serde::Deserialize, serde::Serialize)]
pub struct RealDocument {
    pub destination: IpAddr,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub port: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub initial_weight: Option<u32>,
    #[serde(
        default,
        deserialize_with = "document::scalar",
        skip_serializing_if = "Option::is_none"
    )]
    pub metadata: Option<String>,
}

#[derive(Debug, Clone, Copy, serde::Deserialize, serde::Serialize)]
#[serde(rename_all = "lowercase")]
pub enum TransportDocument {
    Tcp,
    Udp,
}

#[derive(Debug, Clone, Copy, serde::Deserialize, serde::Serialize)]
#[serde(rename_all = "lowercase")]
pub enum SchedulerDocument {
    Wrr,
    Hash,
    Wlc,
}

#[derive(Debug, Clone, Copy, serde::Deserialize, serde::Serialize)]
#[serde(rename_all = "lowercase")]
pub enum EncapsulationDocument {
    Ipip,
    Gre,
}

/// Deserializes the timeout container, whose absent, null and empty forms all
/// mean every child absent; an explicit zero is a value, not an absence.
fn deserialize_timeouts<'de, D: serde::Deserializer<'de>>(deserializer: D) -> Result<TimeoutsDocument, D::Error> {
    Ok(<Option<TimeoutsDocument> as serde::Deserialize>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Debug, Default, serde::Deserialize, serde::Serialize)]
pub struct TimeoutsDocument {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tcp: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tcp_established: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tcp_syn: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tcp_time_wait: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub udp: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub other: Option<u32>,
}

#[derive(Debug, serde::Deserialize, serde::Serialize)]
pub struct TemplateDocument {
    pub address: IpAddr,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub prefix_length: Option<u32>,
}

/// Writable block of a module configuration, without its name.
#[derive(Debug, serde::Deserialize, serde::Serialize)]
pub struct ModuleConfigDocument {
    pub bindings: Vec<ObjectRefDocument>,
    #[serde(
        default,
        deserialize_with = "document::scalar",
        skip_serializing_if = "Option::is_none"
    )]
    pub metadata: Option<String>,
}

#[derive(Debug, serde::Deserialize)]
pub struct StateTargetsDocument {
    pub targets: Vec<StateTargetDocument>,
}

#[derive(Debug, serde::Deserialize)]
pub struct StateTargetDocument {
    pub real: RealRefDocument,
    pub enabled: bool,
}

#[derive(Debug, serde::Deserialize)]
pub struct RealRefDocument {
    pub destination: IpAddr,
    #[serde(default)]
    pub port: Option<u32>,
    /// Incarnation of the real, base64 encoded.
    #[serde(deserialize_with = "crate::deserialize_required_string")]
    pub incarnation: String,
}

#[derive(Debug, serde::Deserialize)]
pub struct WeightTargetsDocument {
    pub targets: Vec<WeightTargetDocument>,
}

#[derive(Debug, serde::Deserialize)]
pub struct WeightTargetDocument {
    pub real: RealRefDocument,
    pub weight: u32,
}

/// Builds the inventory request of one virtual service page.
///
/// The parent filter is optional (O05); when it is present, its name and
/// incarnation select one parent together.
pub(crate) fn list_virtual_services_request(
    cmd: &ListVirtualServicesCmd,
) -> Result<pb::ListVirtualServicesRequest, String> {
    Ok(pb::ListVirtualServicesRequest {
        cursor: cursor(&cmd.cursor)?,
        limit: cmd.limit,
        parent: parent_filter(cmd.parent.as_deref(), cmd.parent_incarnation.as_deref())?,
        ..Default::default()
    })
}

/// Builds the service inventory request of one page.
pub(crate) fn list_services_request(cmd: &ListCmd) -> Result<pb::ListServicesRequest, String> {
    Ok(pb::ListServicesRequest {
        cursor: cursor(&cmd.cursor)?,
        limit: cmd.limit,
        ..Default::default()
    })
}

/// Builds the module-config inventory request of one page.
pub(crate) fn list_module_configs_request(cmd: &ListCmd) -> Result<pb::ListModuleConfigsRequest, String> {
    Ok(pb::ListModuleConfigsRequest {
        cursor: cursor(&cmd.cursor)?,
        limit: cmd.limit,
        ..Default::default()
    })
}

/// Builds the status request of one virtual service.
///
/// A pin is a request identity, so it obeys the same 1..256 domain as the
/// response identities: an empty value would select an identity no page can
/// carry.
pub(crate) fn virtual_service_status_request(
    cmd: &VirtualServiceStatusCmd,
) -> Result<pb::GetVirtualServiceStatusRequest, String> {
    request_name("name", &cmd.name)?;
    Ok(pb::GetVirtualServiceStatusRequest {
        name: cmd.name.clone(),
        cursor: cursor(&cmd.cursor)?,
        limit: cmd.limit,
        incarnation: cmd
            .incarnation
            .as_deref()
            .map(|incarnation| request_identity("incarnation", incarnation))
            .transpose()?,
    })
}

/// Decodes one request identity: a value the caller pins must be 1..256 bytes,
/// because no page can carry an empty or oversized identity.
pub(crate) fn request_identity(name: &str, value: &str) -> Result<Vec<u8>, String> {
    let decoded = decode_bytes(name, value)?;
    match decoded.len() {
        0 => Err(format!("--{name} must not be empty")),
        length if length > 256 => Err(format!("--{name} must be at most 256 bytes, not {length}")),
        _ => Ok(decoded),
    }
}

/// Builds the optional parent filter of the virtual service inventory.
///
/// O05 makes the filter optional, but the name and the incarnation select one
/// parent together: one without the other is a caller mistake, not a partial
/// filter.
pub(crate) fn parent_filter(name: Option<&str>, incarnation: Option<&str>) -> Result<Option<pb::ObjectRef>, String> {
    match (name, incarnation) {
        (None, None) => Ok(None),
        (Some(name), Some(incarnation)) => {
            // O05 makes the pair one identity, so the name half is held to F01
            // as well: an empty or oversized name selects nothing the server
            // could answer.
            name_identity(name, "parent filter")?;
            Ok(Some(pb::ObjectRef {
                name: name.to_owned(),
                incarnation: request_identity("parent-incarnation", incarnation)?,
            }))
        }
        (Some(_), None) => Err("--parent needs --parent-incarnation".to_owned()),
        (None, Some(_)) => Err("--parent-incarnation needs --parent".to_owned()),
    }
}

/// The wire octets of an address.
fn octets(address: IpAddr) -> Vec<u8> {
    match address {
        IpAddr::V4(address) => address.octets().to_vec(),
        IpAddr::V6(address) => address.octets().to_vec(),
    }
}

/// Canonical padded base64 of an opaque byte string.
///
/// ProtoJSON emits bytes this way, and the CLI's YAML matches it so a value
/// read from one format works in the other.
pub fn encode_bytes(bytes: &[u8]) -> String {
    BASE64.encode(bytes)
}

pub fn serialize_bytes<S: serde::Serializer>(bytes: &[u8], serializer: S) -> Result<S::Ok, S::Error> {
    serializer.serialize_str(&encode_bytes(bytes))
}

#[derive(serde::Serialize)]
struct Permit {
    permit: String,
    valid_for_ms: u32,
    planned_incarnation: String,
}

#[derive(serde::Serialize)]
struct Resolution {
    resolved_incarnation: String,
    current_incarnation: Option<String>,
}

/// Decodes an opaque byte string, accepting the ProtoJSON base64 variants.
///
/// A parser takes standard or URL-safe base64, with or without padding; an
/// empty value decodes to empty. Decoding is not a validity check: identities
/// have their own non-empty and width rules upstream.
pub fn decode_bytes(field: &str, value: &str) -> Result<Vec<u8>, String> {
    for engine in [&BASE64, &BASE64_NO_PAD, &BASE64_URL, &BASE64_URL_NO_PAD] {
        if let Ok(bytes) = engine.decode(value) {
            return Ok(bytes);
        }
    }
    Err(format!("{field} must be base64 encoded"))
}

fn real_ref(document: RealRefDocument) -> Result<pb::RealRef, String> {
    Ok(pb::RealRef {
        key: Some(pb::RealKey {
            destination_address: octets(document.destination),
            port: document.port,
        }),
        incarnation: decode_bytes("incarnation", &document.incarnation)?,
    })
}

fn object_ref(document: ObjectRefDocument) -> Result<pb::ObjectRef, String> {
    request_name("name", &document.name)?;
    Ok(pb::ObjectRef {
        name: document.name,
        incarnation: request_identity("incarnation", &document.incarnation)?,
    })
}

impl VirtualServiceDocument {
    /// Builds the wire message of the service, named by the command.
    pub fn into_message(self, name: &str) -> Result<pb::VirtualService, String> {
        let reals = self
            .reals
            .into_iter()
            .map(|real| pb::Real {
                key: Some(pb::RealKey {
                    destination_address: octets(real.destination),
                    port: real.port,
                }),
                initial_weight: real.initial_weight,
                metadata: real.metadata,
            })
            .collect();

        let template = self.source_template_ipv6.map(|template| pb::Ipv6SourceTemplate {
            address: octets(template.address),
            prefix_length: template.prefix_length,
        });

        Ok(pb::VirtualService {
            name: name.to_owned(),
            key: Some(pb::VsKey {
                vip: octets(self.key.vip),
                protocol: self.key.protocol.map(|protocol| match protocol {
                    TransportDocument::Tcp => pb::Transport::Tcp as i32,
                    TransportDocument::Udp => pb::Transport::Udp as i32,
                }),
                port: self.key.port,
            }),
            parent: Some(object_ref(self.parent)?),
            reals: Some(pb::RealList { members: reals }),
            scheduler: self.scheduler.map(|scheduler| match scheduler {
                SchedulerDocument::Wrr => pb::Scheduler::Wrr as i32,
                SchedulerDocument::Hash => pb::Scheduler::Hash as i32,
                SchedulerDocument::Wlc => pb::Scheduler::Wlc as i32,
            }),
            ops: self.ops,
            wlc_power: self.wlc_power,
            session_timeouts: Some(pb::SessionTimeouts {
                tcp: self.session_timeouts.tcp,
                tcp_established: self.session_timeouts.tcp_established,
                tcp_syn: self.session_timeouts.tcp_syn,
                tcp_time_wait: self.session_timeouts.tcp_time_wait,
                udp: self.session_timeouts.udp,
                other: self.session_timeouts.other,
            }),
            source_base_ipv4: self.source_base_ipv4.map(octets),
            source_base_ipv6: self.source_base_ipv6.map(octets),
            source_override_ipv4: self.source_override_ipv4.map(octets),
            source_template_ipv6: template,
            encapsulation: self.encapsulation.map(|encapsulation| match encapsulation {
                EncapsulationDocument::Ipip => pb::Encapsulation::Ipip as i32,
                EncapsulationDocument::Gre => pb::Encapsulation::Gre as i32,
            }),
            metadata: self.metadata,
            max_session_slots: self.max_session_slots,
        })
    }
}

impl ModuleConfigDocument {
    /// Builds the wire message of the configuration, named by the command.
    pub fn into_message(self, name: &str) -> Result<pb::ModuleConfig, String> {
        let members = self
            .bindings
            .into_iter()
            .map(object_ref)
            .collect::<Result<Vec<_>, _>>()?;
        Ok(pb::ModuleConfig {
            name: name.to_owned(),
            bindings: Some(pb::BindingList { members }),
            metadata: self.metadata,
        })
    }
}

/// The version 1 payload of a virtual service snapshot.
///
/// F30 keeps the writable replacement descriptor and the read-only
/// observations in one canonical message: `vs` is what an update sends back,
/// `actual_slots` and `real_state` are diagnostics. The message is not part of
/// the v2 wire proto; it is the body of `SnapshotPage.chunk`.
#[derive(Clone, PartialEq, Message)]
pub struct VsExport {
    #[prost(message, optional, tag = "1")]
    pub vs: Option<pb::VirtualService>,
    #[prost(uint32, tag = "2")]
    pub actual_slots: u32,
    #[prost(message, repeated, tag = "3")]
    pub real_state: Vec<AcceptedReal>,
}

/// One real server's accepted administrative state, read-only.
#[derive(Clone, PartialEq, Message)]
pub struct AcceptedReal {
    #[prost(message, optional, tag = "1")]
    pub real: Option<pb::RealRef>,
    #[prost(uint32, tag = "2")]
    pub configured_weight: u32,
    /// Presence separates "not recorded" from a recorded `false`.
    ///
    /// F06 makes the administrative state mandatory knowledge in the accepted
    /// configuration, so an export that omits it does not mean the real was
    /// disabled. Declaring the field without presence would also make the
    /// disabled body non-canonical: the re-encode in `finish` drops a plain
    /// `false`, so an export that spells it out would be refused as bytes the
    /// client cannot reproduce.
    #[prost(bool, optional, tag = "3")]
    pub admin_enabled: Option<bool>,
}

/// The version 1 payload of a module configuration snapshot.
#[derive(Clone, PartialEq, Message)]
pub struct ModuleConfigExport {
    #[prost(message, optional, tag = "1")]
    pub config: Option<pb::ModuleConfig>,
}

/// The version 1 payload of a service snapshot.
#[derive(Clone, PartialEq, Message)]
pub struct ServiceExport {
    #[prost(string, tag = "1")]
    pub name: String,
}

/// One accepted export assembled from its pages.
///
/// Every page is checked before its bytes are kept, so a document is only
/// decoded from a chain that is contiguous, of one accepted identity and
/// framed the way the contract describes. A partial chain never yields a
/// document.
pub struct SnapshotChain {
    max_bytes: u64,
    accepted: Option<pb::AcceptedVersion>,
    encoding_version: u32,
    total_bytes: u64,
    bytes: Vec<u8>,
    next_cursor: Vec<u8>,
    pages: u32,
}

const MIN_SNAPSHOT_PAYLOAD: u64 = 4096 - 256;
const MAX_CURSOR_BYTES: usize = 1024;

const DEFAULT_EXPORT_BYTES: u32 = 4 << 20;

impl Default for SnapshotChain {
    fn default() -> Self {
        Self::new()
    }
}

impl SnapshotChain {
    /// Starts an empty chain.
    pub fn new() -> Self {
        Self::with_limit(DEFAULT_EXPORT_BYTES)
    }

    pub(crate) fn with_limit(max_bytes: u32) -> Self {
        Self {
            max_bytes: max_bytes.into(),
            accepted: None,
            encoding_version: 0,
            total_bytes: 0,
            bytes: Vec::new(),
            next_cursor: Vec::new(),
            pages: 0,
        }
    }

    /// The continuation to request the next page with.
    pub fn next_cursor(&self) -> &[u8] {
        &self.next_cursor
    }

    /// The accepted identity the first page reported.
    pub fn accepted(&self) -> Option<&pb::AcceptedVersion> {
        self.accepted.as_ref()
    }

    /// Checks one page, keeps its bytes and reports whether more are due.
    pub fn push(&mut self, page: pb::SnapshotPage) -> Result<bool, String> {
        let accepted = page.accepted.ok_or("a snapshot page has no accepted identity")?;
        // F28 gives a returned incarnation and token 1..256 bytes each, and F30
        // requires both on every page. Each field is checked on its own, before
        // any byte is kept, so neither a first page nor a continuation can
        // assemble a document from an identity no response may carry.
        page_identity("accepted incarnation", &accepted.incarnation, "snapshot")?;
        page_identity("accepted token", &accepted.token, "snapshot")?;

        match self.accepted.as_ref() {
            None => {
                if page.encoding_version != 1 {
                    return Err(format!(
                        "snapshot encoding version {} is not supported; only version 1 is",
                        page.encoding_version
                    ));
                }
                if page.total_bytes > self.max_bytes {
                    return Err(format!(
                        "snapshot declares {} bytes, above the {} this client assembles",
                        page.total_bytes, self.max_bytes
                    ));
                }
                self.accepted = Some(accepted);
                self.encoding_version = page.encoding_version;
                self.total_bytes = page.total_bytes;
            }
            Some(first) => {
                if accepted.incarnation != first.incarnation || accepted.token != first.token {
                    return Err("snapshot accepted identity changed between pages".to_owned());
                }
                if page.encoding_version != self.encoding_version {
                    return Err("snapshot encoding version changed between pages".to_owned());
                }
                if page.total_bytes != self.total_bytes {
                    return Err("snapshot total changed between pages".to_owned());
                }
            }
        }

        if page.offset != self.bytes.len() as u64 {
            return Err(format!(
                "snapshot page starts at offset {}, expected {}",
                page.offset,
                self.bytes.len()
            ));
        }
        let end = page
            .offset
            .checked_add(page.chunk.len() as u64)
            .ok_or("snapshot page offset overflows")?;
        if end > self.total_bytes {
            return Err(format!(
                "snapshot page ends at {end}, past the declared {} bytes",
                self.total_bytes
            ));
        }
        if page.complete {
            if !page.next_cursor.is_empty() {
                return Err("a complete snapshot page still carries a continuation".to_owned());
            }
            if end != self.total_bytes {
                return Err(format!("snapshot completed at {end} of {} bytes", self.total_bytes));
            }
        } else {
            if end == self.total_bytes {
                return Err(format!(
                    "snapshot reached its {} bytes without completing",
                    self.total_bytes
                ));
            }
            if page.next_cursor.is_empty() {
                return Err("an incomplete snapshot page has no continuation".to_owned());
            }
            if page.next_cursor.len() > MAX_CURSOR_BYTES {
                return Err("snapshot continuation exceeds 1024 bytes".to_owned());
            }
            if end == page.offset {
                return Err("an incomplete snapshot page has no progress".to_owned());
            }
        }

        self.pages += 1;
        let max_pages = 65_536.max(self.max_bytes.div_ceil(MIN_SNAPSHOT_PAYLOAD));
        if u64::from(self.pages) > max_pages {
            return Err(format!("snapshot exceeded {max_pages} pages before completing"));
        }
        self.bytes.extend_from_slice(&page.chunk);
        self.next_cursor = page.next_cursor;

        Ok(!page.complete)
    }

    /// Decodes the assembled bytes as the version 1 export.
    ///
    /// Re-encoding must reproduce the received bytes exactly: that is how an
    /// unknown field, a duplicated field, a non-minimal varint or an
    /// out-of-order field is refused. Prost sorts the fields by tag before it
    /// emits the encoder and drops unknown fields, so tag order is canonical
    /// regardless of declaration order and the comparison is the canonical
    /// encoder check, not a second implementation of it.
    pub fn finish<M: Message + Default>(&self, field: &str) -> Result<M, String> {
        let message = M::decode(self.bytes.as_slice()).map_err(|err| format!("{field} is not a v1 export: {err}"))?;
        let mut canonical = Vec::with_capacity(self.bytes.len());
        message
            .encode(&mut canonical)
            .map_err(|err| format!("{field} cannot be re-encoded: {err}"))?;
        if canonical != self.bytes {
            return Err(format!("{field} is not canonically encoded"));
        }
        Ok(message)
    }
}

/// The accepted version a descriptor was read from.
#[derive(serde::Serialize)]
struct AcceptedIdentity {
    incarnation: String,
    token: String,
}

/// One real server's read-only state, rendered next to the descriptor.
#[derive(serde::Serialize)]
struct RealState {
    destination: String,
    port: Option<u32>,
    incarnation: String,
    configured_weight: u32,
    /// `None` is "the export did not record it", which JSON reports as null and
    /// the human line as `-`; it is never the same fact as `false`.
    admin_enabled: Option<bool>,
}

#[derive(serde::Serialize)]
struct VsDescriptor<'a> {
    name: &'a str,
    accepted: &'a AcceptedIdentity,
    document: &'a VirtualServiceDocument,
    diagnostics: VsDiagnostics<'a>,
}

#[derive(serde::Serialize)]
struct VsDiagnostics<'a> {
    actual_slots: u32,
    real_state: &'a [RealState],
}

#[derive(serde::Serialize)]
struct ModuleConfigDescriptor<'a> {
    name: &'a str,
    accepted: &'a AcceptedIdentity,
    document: &'a ModuleConfigDocument,
}

#[derive(serde::Serialize)]
struct ServiceDescriptor<'a> {
    name: &'a str,
    accepted: &'a AcceptedIdentity,
}

/// Renders a host address as text, as the contract requires for YAML and
/// tables; a value that is not 4 or 16 bytes falls back to base64 so a
/// diagnostic row still shows the bytes it was given.
pub(crate) fn address_text(bytes: &[u8]) -> String {
    if let Ok(address) = <[u8; 4]>::try_from(bytes) {
        return IpAddr::from(address).to_string();
    }
    if let Ok(address) = <[u8; 16]>::try_from(bytes) {
        return IpAddr::from(address).to_string();
    }
    encode_bytes(bytes)
}

/// One accepted real state's identity: what the format orders by.
type RealIdentity<'a> = (&'a [u8], Option<u32>, &'a [u8]);

/// Renders an identity the way the refusals below name it.
///
/// The incarnation is part of the identity the check compares, so it is part of
/// the text: without it two elements that differ only by incarnation would be
/// named identically and the refusal would say one identity was listed after
/// itself.
fn identity_text(identity: RealIdentity<'_>) -> String {
    let port = identity.1.map_or_else(String::new, |port| format!(":{port}"));
    format!(
        "{}{port} incarnation={}",
        address_text(identity.0),
        encode_bytes(identity.2)
    )
}

/// Compares two identities in the order the format fixes.
///
/// Address by length and then by bytes, an absent port before a present one and
/// present ports by value, the incarnation by length and then by bytes. The
/// publisher applies the same order, so a body either matches it or is refused.
fn compare_identities(left: RealIdentity<'_>, right: RealIdentity<'_>) -> Ordering {
    left.0
        .len()
        .cmp(&right.0.len())
        .then_with(|| left.0.cmp(right.0))
        .then_with(|| match (left.1, right.1) {
            (None, None) => Ordering::Equal,
            (None, Some(_)) => Ordering::Less,
            (Some(_), None) => Ordering::Greater,
            (Some(left), Some(right)) => left.cmp(&right),
        })
        .then_with(|| left.2.len().cmp(&right.2.len()))
        .then_with(|| left.2.cmp(right.2))
}

/// Exported real states must have unique identities in the fixed order.
///
/// Validation preserves the accepted snapshot and finishes before stdout.
/// The first failing adjacent comparison determines the diagnostic: equal
/// identities are duplicates; a descending pair violates the order.
fn check_real_state(real_state: &[AcceptedReal]) -> Result<(), String> {
    let mut previous: Option<RealIdentity<'_>> = None;
    for state in real_state {
        let reference = state
            .real
            .as_ref()
            .ok_or("an accepted real state has no real reference")?;
        let key = reference.key.as_ref().ok_or("an accepted real state has no real key")?;
        let current: RealIdentity<'_> = (
            key.destination_address.as_slice(),
            key.port,
            reference.incarnation.as_slice(),
        );
        if let Some(previous) = previous {
            match compare_identities(previous, current) {
                Ordering::Less => {}
                Ordering::Equal => {
                    return Err(format!(
                        "the accepted export carries two real states for {}; the snapshot is not unambiguous",
                        identity_text(current)
                    ));
                }
                Ordering::Greater => {
                    return Err(format!(
                        "the accepted export lists {} after {}; the real state is not in the fixed order",
                        identity_text(current),
                        identity_text(previous)
                    ));
                }
            }
        }
        previous = Some(current);
    }
    Ok(())
}

/// Reads a 4- or 16-byte address of an accepted export.
fn ip_address(field: &str, bytes: &[u8]) -> Result<IpAddr, String> {
    if let Ok(address) = <[u8; 4]>::try_from(bytes) {
        return Ok(IpAddr::from(address));
    }
    if let Ok(address) = <[u8; 16]>::try_from(bytes) {
        return Ok(IpAddr::from(address));
    }
    Err(format!("{field} must be 4 or 16 bytes, got {}", bytes.len()))
}

/// Reads a 4-byte address of an accepted export.
fn ipv4_address(field: &str, bytes: &[u8]) -> Result<IpAddr, String> {
    <[u8; 4]>::try_from(bytes)
        .map(IpAddr::from)
        .map_err(|_| format!("{field} must be 4 bytes, got {}", bytes.len()))
}

/// Reads a 16-byte address of an accepted export.
fn ipv6_address(field: &str, bytes: &[u8]) -> Result<IpAddr, String> {
    <[u8; 16]>::try_from(bytes)
        .map(IpAddr::from)
        .map_err(|_| format!("{field} must be 16 bytes, got {}", bytes.len()))
}

fn document_enum<'de, D, T>(deserializer: D) -> Result<Option<T>, D::Error>
where
    D: serde::Deserializer<'de>,
    T: serde::Deserialize<'de> + TryFrom<i32, Error = String>,
{
    use serde::Deserialize;

    #[derive(Deserialize)]
    #[serde(untagged)]
    enum NameOrNumber<T> {
        Number(i32),
        Name(T),
    }

    match Option::<NameOrNumber<T>>::deserialize(deserializer)? {
        None => Ok(None),
        Some(NameOrNumber::Name(name)) => Ok(Some(name)),
        Some(NameOrNumber::Number(value)) => T::try_from(value).map(Some).map_err(serde::de::Error::custom),
    }
}

impl TryFrom<i32> for TransportDocument {
    type Error = String;

    fn try_from(value: i32) -> Result<Self, String> {
        match pb::Transport::try_from(value) {
            Ok(pb::Transport::Tcp) => Ok(Self::Tcp),
            Ok(pb::Transport::Udp) => Ok(Self::Udp),
            _ => Err(format!("invalid transport {value}")),
        }
    }
}

impl TryFrom<i32> for SchedulerDocument {
    type Error = String;

    fn try_from(value: i32) -> Result<Self, String> {
        match pb::Scheduler::try_from(value) {
            Ok(pb::Scheduler::Wrr) => Ok(Self::Wrr),
            Ok(pb::Scheduler::Hash) => Ok(Self::Hash),
            Ok(pb::Scheduler::Wlc) => Ok(Self::Wlc),
            _ => Err(format!("invalid scheduler {value}")),
        }
    }
}

impl TryFrom<i32> for EncapsulationDocument {
    type Error = String;

    fn try_from(value: i32) -> Result<Self, String> {
        match pb::Encapsulation::try_from(value) {
            Ok(pb::Encapsulation::Ipip) => Ok(Self::Ipip),
            Ok(pb::Encapsulation::Gre) => Ok(Self::Gre),
            _ => Err(format!("invalid encapsulation {value}")),
        }
    }
}

impl VirtualServiceDocument {
    /// Rebuilds the writable block from an accepted export.
    pub fn from_message(vs: pb::VirtualService) -> Result<Self, String> {
        let key = vs.key.ok_or("the accepted virtual service has no key")?;
        let parent = vs.parent.ok_or("the accepted virtual service has no parent")?;
        let reals = vs.reals.ok_or("the accepted virtual service has no reals")?;
        let timeouts = vs.session_timeouts.unwrap_or_default();
        // The export re-emits a write document, so a value the writer could
        // never send must not read back: the identities a status page checks
        // are the same ones here (F28).
        name_identity(&parent.name, "accepted parent")?;
        export_identity("parent incarnation", &parent.incarnation)?;

        Ok(Self {
            key: VirtualServiceKeyDocument {
                vip: ip_address("key.vip", &key.vip)?,
                protocol: key.protocol.map(TransportDocument::try_from).transpose()?,
                port: key.port,
            },
            parent: ObjectRefDocument {
                name: parent.name,
                incarnation: encode_bytes(&parent.incarnation),
            },
            reals: reals
                .members
                .into_iter()
                .map(|real| {
                    let key = real.key.ok_or("an accepted real has no key")?;
                    address_identity(&key.destination_address, "an accepted real", "address")?;
                    if key.port.is_some_and(|port| port > u16::MAX.into()) {
                        return Err("an accepted real carries a port outside 0..65535".to_owned());
                    }
                    Ok(RealDocument {
                        destination: ip_address("real.destination_address", &key.destination_address)?,
                        port: key.port,
                        initial_weight: real.initial_weight,
                        metadata: real.metadata,
                    })
                })
                .collect::<Result<_, String>>()?,
            scheduler: vs.scheduler.map(SchedulerDocument::try_from).transpose()?,
            ops: vs.ops,
            wlc_power: vs.wlc_power,
            session_timeouts: TimeoutsDocument {
                tcp: timeouts.tcp,
                tcp_established: timeouts.tcp_established,
                tcp_syn: timeouts.tcp_syn,
                tcp_time_wait: timeouts.tcp_time_wait,
                udp: timeouts.udp,
                other: timeouts.other,
            },
            source_base_ipv4: vs
                .source_base_ipv4
                .as_deref()
                .map(|address| ipv4_address("source_base_ipv4", address))
                .transpose()?,
            source_base_ipv6: vs
                .source_base_ipv6
                .as_deref()
                .map(|address| ipv6_address("source_base_ipv6", address))
                .transpose()?,
            source_override_ipv4: vs
                .source_override_ipv4
                .as_deref()
                .map(|address| ipv4_address("source_override_ipv4", address))
                .transpose()?,
            source_template_ipv6: vs
                .source_template_ipv6
                .map(|template| -> Result<TemplateDocument, String> {
                    Ok(TemplateDocument {
                        address: ipv6_address("source_template_ipv6.address", &template.address)?,
                        prefix_length: template.prefix_length,
                    })
                })
                .transpose()?,
            encapsulation: vs.encapsulation.map(EncapsulationDocument::try_from).transpose()?,
            metadata: vs.metadata,
            max_session_slots: vs.max_session_slots,
        })
    }
}

impl ModuleConfigDocument {
    /// Rebuilds the writable block from an accepted export.
    pub fn from_message(config: pb::ModuleConfig) -> Result<Self, String> {
        let bindings = config
            .bindings
            .ok_or("the accepted module configuration has no bindings")?;

        Ok(Self {
            bindings: bindings
                .members
                .into_iter()
                .map(|member| ObjectRefDocument {
                    name: member.name,
                    incarnation: encode_bytes(&member.incarnation),
                })
                .collect(),
            metadata: config.metadata,
        })
    }
}

/// Checks one returned identity of an accepted export.
///
/// F28 gives a returned identity 1..256 bytes; an empty or over-long value is a
/// page defect, not a document this client re-emits.
fn export_identity(field: &str, value: &[u8]) -> Result<(), String> {
    if value.is_empty() {
        return Err(format!("the accepted export carries an empty {field}"));
    }
    if value.len() > 256 {
        return Err(format!("the accepted export carries a {}-byte {field}", value.len()));
    }
    Ok(())
}

/// The accepted identity of an assembled chain.
fn accepted_identity(chain: &SnapshotChain) -> Result<AcceptedIdentity, String> {
    let accepted = chain.accepted().ok_or("the snapshot reported no accepted identity")?;
    Ok(AcceptedIdentity {
        incarnation: encode_bytes(&accepted.incarnation),
        token: encode_bytes(&accepted.token),
    })
}

/// Flattens a value interpolated into a comment line.
///
/// The human render promises that stdout is still one YAML document, and a
/// line break inside a comment would end the comment and break that promise.
pub(crate) fn comment_text(value: &str) -> String {
    value.replace(['\n', '\r'], " ")
}

/// Renders the diagnostics of a virtual service snapshot as comments after the
/// descriptor, so the whole output still parses as one YAML document.
fn render_vs(name: &str, accepted: &AcceptedIdentity, yaml: &str, actual_slots: u32, real_state: &[RealState]) {
    println!("# {}", comment_text(name));
    println!(
        "# accepted incarnation={} token={}",
        accepted.incarnation, accepted.token
    );
    print!("{yaml}");
    println!("# diagnostics");
    println!("# actual_slots: {actual_slots}");
    for real in real_state {
        let port = real.port.map(|port| format!(":{port}")).unwrap_or_default();
        let admin_enabled = real
            .admin_enabled
            .map_or_else(|| "-".to_owned(), |enabled| enabled.to_string());
        println!(
            "# real {}{} incarnation={} configured_weight={} admin_enabled={admin_enabled}",
            real.destination, port, real.incarnation, real.configured_weight
        );
    }
}

fn render_module_config(name: &str, accepted: &AcceptedIdentity, yaml: &str) {
    println!("# {}", comment_text(name));
    println!(
        "# accepted incarnation={} token={}",
        accepted.incarnation, accepted.token
    );
    print!("{yaml}");
}

fn render_service(name: &str, accepted: &AcceptedIdentity) {
    println!("# {}", comment_text(name));
    println!(
        "# accepted incarnation={} token={}",
        accepted.incarnation, accepted.token
    );
}

pub(crate) fn read_document<T: serde::de::DeserializeOwned>(path: &std::path::Path) -> Result<T, String> {
    let content = std::fs::read_to_string(path).map_err(|err| format!("{}: {err}", path.display()))?;
    // A write input is strict: a field the writable block does not carry —
    // an observation such as `actual_slots`, or a misspelt name — is an error,
    // not something to drop, because dropping it would accept a document that
    // means something other than what was written.
    document::parse::<T>(&content, true)
        .map(|(document, _)| document)
        .map_err(|err| format!("{}: {err}", path.display()))
}

/// Client of the v2 service.
pub struct V2Service {
    service: Service<L3bServiceClient<LayeredChannel>>,
}

fn finish_create(
    action: &'static str,
    result: Result<Option<pb::AcceptedVersion>, tonic::Status>,
    planned: Option<&str>,
) -> Result<(), tonic::Status> {
    result.and_then(|receipt| {
        if let Some(id) = planned
            && receipt.as_ref().is_some_and(|v| encode_bytes(&v.incarnation) != id)
        {
            return Err(tonic::Status::data_loss("unexpected creation identity"));
        }
        accepted(action, receipt)
    })
}

fn grant(response: pb::PrepareCreateResponse) -> Result<Permit, String> {
    if !(1..=256).contains(&response.permit.len())
        || response.valid_for_ms == 0
        || response.planned_incarnation.len() != 32
        || !response.resolved_incarnation.is_empty()
        || response.current_incarnation.is_some()
    {
        return Err("invalid create permit response".into());
    }
    Ok(Permit {
        permit: encode_bytes(&response.permit),
        valid_for_ms: response.valid_for_ms,
        planned_incarnation: encode_bytes(&response.planned_incarnation),
    })
}

impl V2Service {
    async fn module_snapshot(&mut self, action: &'static str, name: &str, limit: u32) -> Result<SnapshotChain, Error> {
        let mut chain = SnapshotChain::with_limit(limit);
        loop {
            let request = pb::GetModuleConfigRequest {
                name: name.to_owned(),
                cursor: chain.next_cursor().to_vec(),
            };
            log::trace!("get module config request: {request:?}");
            let page = self
                .service
                .client()
                .get_module_config(request)
                .await
                .map_err(self.service.status(action))?
                .into_inner()
                .page
                .ok_or_else(|| self.invalid(action, "the response has no page".to_owned()))?;
            if !chain.push(page).map_err(|err| self.invalid(action, err))? {
                break;
            }
        }

        Ok(chain)
    }

    async fn vs_snapshot(&mut self, action: &'static str, name: &str, limit: u32) -> Result<SnapshotChain, Error> {
        let mut chain = SnapshotChain::with_limit(limit);
        loop {
            let request = pb::GetVirtualServiceRequest {
                name: name.to_owned(),
                cursor: chain.next_cursor().to_vec(),
            };
            log::trace!("get virtual service request: {request:?}");
            let page = self
                .service
                .client()
                .get_virtual_service(request)
                .await
                .map_err(self.service.status(action))?
                .into_inner()
                .page
                .ok_or_else(|| self.invalid(action, "the response has no page".to_owned()))?;
            if !chain.push(page).map_err(|err| self.invalid(action, err))? {
                break;
            }
        }

        Ok(chain)
    }

    async fn new(connection: &ConnectionArgs, action: &'static str) -> Result<Self, Error> {
        let service = Service::connect_for(connection, action, SERVICE_NAME, |channel| {
            L3bServiceClient::new(channel)
                .max_decoding_message_size(256 * 1024 * 1024)
                .send_compressed(CompressionEncoding::Zstd)
                .accept_compressed(CompressionEncoding::Zstd)
                .accept_compressed(CompressionEncoding::Gzip)
        })
        .await?;
        Ok(Self { service })
    }

    async fn permit(
        &mut self,
        action: &'static str,
        kind: pb::Kind,
        name: &str,
        permit: Option<String>,
    ) -> Result<(Vec<u8>, Option<String>), Error> {
        if let Some(value) = permit {
            return request_identity("permit", &value)
                .map(|permit| (permit, None))
                .map_err(|err| self.invalid(action, err));
        }
        let response = self
            .service
            .client()
            .prepare_create(pb::PrepareCreateRequest {
                kind: Some(kind as i32),
                name: name.into(),
                resolve_incarnation: None,
            })
            .await
            .map_err(self.service.status(action))?
            .into_inner();
        let permit = grant(response).map_err(|err| self.invalid(action, err))?;
        Ok((
            decode_bytes("permit", &permit.permit).map_err(|err| self.invalid(action, err))?,
            Some(permit.planned_incarnation),
        ))
    }

    async fn resolve_real(&mut self, action: &'static str, target: &Target) -> Result<(pb::RealRef, Vec<u8>), Error> {
        let mut request = pb::GetVirtualServiceStatusRequest {
            name: target.name.clone(),
            ..Default::default()
        };
        let mut token = None;
        let mut found = None;
        let mut seen = std::collections::HashSet::new();
        let address = octets(target.address);
        loop {
            let page = self
                .service
                .client()
                .get_virtual_service_status(request.clone())
                .await
                .map_err(self.service.status(action))?
                .into_inner()
                .page
                .ok_or_else(|| self.invalid(action, "missing status page".into()))?;
            let object = page_object(
                page.vs.as_ref(),
                &target.name,
                request.incarnation.as_deref(),
                "virtual service status",
            )
            .map_err(|err| self.invalid(action, err))?;
            request.incarnation = Some(object.incarnation.clone());
            page_identity("accepted token", &page.accepted_token, "virtual service status")
                .map_err(|err| self.invalid(action, err))?;
            if token.as_ref().is_some_and(|previous| previous != &page.accepted_token) {
                return Err(self.service.status(action)(tonic::Status::aborted(
                    "virtual service changed during lookup",
                )));
            }
            token = Some(page.accepted_token);
            for row in page.reals {
                let real = row.real.ok_or_else(|| self.invalid(action, "missing real".into()))?;
                let key = real
                    .key
                    .as_ref()
                    .ok_or_else(|| self.invalid(action, "missing real key".into()))?;
                if key.destination_address == address
                    && (!target.no_port || key.port.is_none())
                    && target.port.is_none_or(|port| key.port == Some(port.into()))
                {
                    page_identity("incarnation", &real.incarnation, "real").map_err(|err| self.invalid(action, err))?;
                    if found.replace(real).is_some() {
                        return Err(self.invalid(action, "ambiguous real address; specify --port or --no-port".into()));
                    }
                }
            }
            let end = page
                .end
                .ok_or_else(|| self.invalid(action, "missing page end".into()))?;
            continuation(end.complete, &end.next_cursor, "status").map_err(|err| self.invalid(action, err))?;
            if end.complete {
                break;
            }
            if !seen.insert(end.next_cursor.clone()) {
                return Err(self.invalid(action, "repeated status cursor".into()));
            }
            request.cursor = end.next_cursor;
        }
        let real = found.ok_or_else(|| self.service.status(action)(tonic::Status::not_found("real not found")))?;
        let expected = match &target.expected_token {
            Some(value) => request_identity("expected-token", value).map_err(|err| self.invalid(action, err))?,
            None => token.expect("at least one status page"),
        };
        Ok((real, expected))
    }

    fn invalid(&self, action: &'static str, message: String) -> Error {
        self.service.invalid(action, message)
    }
}

/// Runs one v2 command.
pub async fn run(connection: &ConnectionArgs, cmd: V2Cmd, recovery: &mut Option<String>) -> Result<(), Error> {
    let action = cmd.command.action_name();
    let connect = V2Service::new(connection, action);
    let invalid = |message: String| {
        let label = ync::client::resolve_label(connection, action).unwrap_or_default();
        Error::invalid_argument(action, label, message)
    };

    let real_list = matches!(cmd.command, Surface::Real(RealSurface::List(_)));
    match cmd.command.operation() {
        Operation::PrepareCreate(cmd) => {
            let planned = cmd
                .resolve_incarnation
                .as_deref()
                .map(|value| decode_bytes("resolve_incarnation", value))
                .transpose()
                .map_err(invalid)?;
            if planned.as_ref().is_some_and(|id| id.len() != 32) {
                return Err(invalid("resolve_incarnation must contain 32 bytes".into()));
            }
            let request = pb::PrepareCreateRequest {
                kind: Some(cmd.kind.into()),
                name: cmd.name,
                resolve_incarnation: planned.clone(),
            };
            let mut service = connect.await?;
            log::trace!("prepare create request: {request:?}");
            let response = service
                .service
                .client()
                .prepare_create(request)
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            if let Some(planned) = planned {
                if response.resolved_incarnation != planned
                    || response.current_incarnation.as_ref().is_some_and(|id| id.len() != 32)
                    || !response.permit.is_empty()
                    || !response.planned_incarnation.is_empty()
                    || response.valid_for_ms != 0
                {
                    return Err(service.invalid(action, "invalid creation resolution".into()));
                }
                let resolution = Resolution {
                    resolved_incarnation: encode_bytes(&planned),
                    current_incarnation: response.current_incarnation.as_deref().map(encode_bytes),
                };
                output::data(
                    || &resolution,
                    || {
                        println!(
                            "resolved_incarnation={} current_incarnation={}",
                            resolution.resolved_incarnation,
                            resolution.current_incarnation.as_deref().unwrap_or("absent")
                        )
                    },
                );
            } else {
                let grant = grant(response).map_err(invalid)?;
                output::data(
                    || &grant,
                    || {
                        println!(
                            "permit={} valid_for_ms={} planned_incarnation={}",
                            grant.permit, grant.valid_for_ms, grant.planned_incarnation
                        )
                    },
                );
            }
        }
        Operation::CreateVirtualService(cmd) => {
            let document = read_document::<VirtualServiceDocument>(&cmd.file).map_err(invalid)?;
            let mut service = connect.await?;
            let vs = document
                .into_message(&cmd.name)
                .map_err(|err| service.invalid(action, err))?;
            let (permit, planned) = service
                .permit(action, pb::Kind::VirtualService, &cmd.name, cmd.permit)
                .await?;
            let request = pb::CreateVirtualServiceRequest {
                vs: Some(vs),
                permit,
                initial_session_slots: cmd.initial_session_slots,
            };
            log::trace!("create virtual service request: {request:?}");
            let result = service
                .service
                .client()
                .create_virtual_service(request)
                .await
                .map(|response| response.into_inner().accepted);
            finish_create(action, result, planned.as_deref()).map_err(|err| {
                *recovery = planned;
                service.service.status(action)(err)
            })?;
        }
        Operation::UpdateVirtualService(cmd) => {
            let document = read_document::<VirtualServiceDocument>(&cmd.file).map_err(invalid)?;
            let mut service = connect.await?;
            let request = pb::UpdateVirtualServiceRequest {
                vs: Some(
                    document
                        .into_message(&cmd.name)
                        .map_err(|err| service.invalid(action, err))?,
                ),
                expected_token: decode_bytes("expected_token", &cmd.expected_token)
                    .map_err(|err| service.invalid(action, err))?,
            };
            log::trace!("update virtual service request: {request:?}");
            let response = service
                .service
                .client()
                .update_virtual_service(request)
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            accepted(action, response.accepted).map_err(service.service.status(action))?;
        }
        Operation::DeleteVirtualService(cmd) => {
            let mut service = connect.await?;
            let request = pb::DeleteVirtualServiceRequest {
                name: cmd.name.clone(),
                expected_token: decode_bytes("expected_token", &cmd.expected_token)
                    .map_err(|err| service.invalid(action, err))?,
            };
            log::trace!("delete virtual service request: {request:?}");
            service
                .service
                .client()
                .delete_virtual_service(request)
                .await
                .map_err(service.service.status(action))?;
            output::success(action, format_args!("Deleted virtual service {}.", cmd.name));
        }
        Operation::ListVirtualServices(cmd) => {
            let mut service = connect.await?;
            let mut request = list_virtual_services_request(&cmd).map_err(invalid)?;
            let mut unready = Vec::new();
            let mut seen = std::collections::HashSet::new();
            loop {
                let response = service
                    .service
                    .client()
                    .list_virtual_services(request.clone())
                    .await
                    .map_err(service.service.status(action))?
                    .into_inner();
                if !cmd.unready {
                    inventory(response.page, pb::Kind::VirtualService, request.parent.as_ref(), &request.cursor).map_err(invalid)?;
                    break;
                }
                let page = response.page.ok_or_else(|| invalid("missing inventory".into()))?;
                let end = inventory_end(&page, pb::Kind::VirtualService, request.parent.as_ref(), &request.cursor).map_err(invalid)?;
                let rows = inventory_rows(&page).map_err(invalid)?;
                for (member, row) in page.members.into_iter().zip(rows) {
                    let status = service
                        .service
                        .client()
                        .get_virtual_service_status(pb::GetVirtualServiceStatusRequest {
                            name: member.name.clone(),
                            incarnation: Some(member.incarnation.clone()),
                            limit: 1,
                            cursor: vec![],
                        })
                        .await
                        .map_err(service.service.status(action))?
                        .into_inner()
                        .page
                        .ok_or_else(|| invalid("missing status".into()))?;
                    page_object(status.vs.as_ref(), &member.name, Some(&member.incarnation), "status")
                        .map_err(invalid)?;
                    page_identity("accepted token", &status.accepted_token, "status").map_err(invalid)?;
                    if status.accepted_token != member.accepted_token {
                        return Err(invalid("status revision differs from inventory".into()));
                    }
                    if status.parent != member.service {
                        return Err(invalid("status parent differs from inventory".into()));
                    }
                    let end = status.end.as_ref().ok_or_else(|| invalid("missing status page end".into()))?;
                    continuation(end.complete, &end.next_cursor, "status").map_err(invalid)?;
                    if serving(&status, false) == Some(false) {
                        unready.push(row);
                    }
                }
                if end.complete {
                    let mut table = Builder::new();
                    let mut rows = inventory_output(&mut table);
                    for row in &unready {
                        rows.push(row);
                    }
                    rows.finish(format_args!("no unready virtual services"));
                    print_rows(table);
                    break;
                }
                request.cursor = end.next_cursor;
                if !seen.insert(request.cursor.clone()) {
                    return Err(invalid("repeated inventory cursor".into()));
                }
            }
        }
        Operation::GetVirtualService(cmd) => {
            let mut service = connect.await?;
            let chain = service
                .vs_snapshot(action, &cmd.name, cmd.config_max_export_bytes)
                .await?;
            let export: VsExport = chain
                .finish("the virtual service export")
                .map_err(|err| service.invalid(action, err))?;
            check_real_state(&export.real_state).map_err(|err| service.invalid(action, err))?;
            let vs = export
                .vs
                .ok_or_else(|| service.invalid(action, "the export carries no virtual service".to_owned()))?;
            if vs.name != cmd.name {
                return Err(service.invalid(action, format!("the export names {}, not {}", vs.name, cmd.name)));
            }
            let document = VirtualServiceDocument::from_message(vs).map_err(|err| service.invalid(action, err))?;
            // `real_state` is map-like, so one real identity has one element.
            // The order and the absence of duplicates are checked above, before
            // any part of the descriptor is rendered.
            let real_state = export
                .real_state
                .iter()
                .map(|real| {
                    let reference = real
                        .real
                        .as_ref()
                        .ok_or("an accepted real state has no real reference")?;
                    let key = reference.key.as_ref().ok_or("an accepted real state has no real key")?;
                    Ok(RealState {
                        destination: address_text(&key.destination_address),
                        port: key.port,
                        incarnation: encode_bytes(&reference.incarnation),
                        configured_weight: real.configured_weight,
                        admin_enabled: real.admin_enabled,
                    })
                })
                .collect::<Result<Vec<_>, String>>()
                .map_err(|err| service.invalid(action, err))?;
            let accepted = accepted_identity(&chain).map_err(|err| service.invalid(action, err))?;
            let yaml = serde_yaml::to_string(&document)
                .map_err(|err| service.invalid(action, format!("cannot render the descriptor: {err}")))?;

            output::data(
                || VsDescriptor {
                    name: &cmd.name,
                    accepted: &accepted,
                    document: &document,
                    diagnostics: VsDiagnostics {
                        actual_slots: export.actual_slots,
                        real_state: &real_state,
                    },
                },
                || render_vs(&cmd.name, &accepted, &yaml, export.actual_slots, &real_state),
            );
        }
        Operation::GetVirtualServiceStatus(cmd) => {
            let mut service = connect.await?;
            let request = virtual_service_status_request(&cmd).map_err(|err| service.invalid(action, err))?;
            let incarnation = request.incarnation.clone();
            log::trace!("get virtual service status request: {request:?}");
            let response = service
                .service
                .client()
                .get_virtual_service_status(request)
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            render_status(response.page, &cmd.name, incarnation.as_deref(), real_list)
                .map_err(|err| service.invalid(action, err))?;
        }
        Operation::ResizeVirtualServiceSessions(cmd) => {
            let mut service = connect.await?;
            let request = pb::ResizeVirtualServiceSessionsRequest {
                name: cmd.name.clone(),
                expected_token: decode_bytes("expected_token", &cmd.expected_token)
                    .map_err(|err| service.invalid(action, err))?,
                new_slots: Some(cmd.new_slots),
            };
            log::trace!("resize virtual service sessions request: {request:?}");
            let response = service
                .service
                .client()
                .resize_virtual_service_sessions(request)
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            accepted(action, response.accepted).map_err(service.service.status(action))?;
        }
        Operation::ListSessions(cmd) => {
            let mut service = connect.await?;
            let request = sessions_request(&cmd).map_err(|err| service.invalid(action, err))?;
            log::trace!("list sessions request: {request:?}");
            let response = service
                .service
                .client()
                .list_sessions(request.clone())
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            sessions(response.page, &cmd.name, &request.cursor).map_err(|err| service.invalid(action, err))?;
        }
        Operation::CreateModuleConfig(cmd) => {
            let document = read_document::<ModuleConfigDocument>(&cmd.file).map_err(invalid)?;
            let mut service = connect.await?;
            let config = document
                .into_message(&cmd.name)
                .map_err(|err| service.invalid(action, err))?;
            let (permit, planned) = service
                .permit(action, pb::Kind::ModuleConfig, &cmd.name, cmd.permit)
                .await?;
            let request = pb::CreateModuleConfigRequest { config: Some(config), permit };
            log::trace!("create module config request: {request:?}");
            let result = service
                .service
                .client()
                .create_module_config(request)
                .await
                .map(|response| response.into_inner().accepted);
            finish_create(action, result, planned.as_deref()).map_err(|err| {
                *recovery = planned;
                service.service.status(action)(err)
            })?;
        }
        Operation::UpdateModuleConfig(cmd) => {
            let document = read_document::<ModuleConfigDocument>(&cmd.file).map_err(invalid)?;
            let mut service = connect.await?;
            let request = pb::UpdateModuleConfigRequest {
                expected_publication: None,
                admit_before_ms: None,
                config: Some(
                    document
                        .into_message(&cmd.name)
                        .map_err(|err| service.invalid(action, err))?,
                ),
                expected_token: decode_bytes("expected_token", &cmd.expected_token)
                    .map_err(|err| service.invalid(action, err))?,
            };
            log::trace!("update module config request: {request:?}");
            let response = service
                .service
                .client()
                .update_module_config(request)
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            accepted(action, response.accepted).map_err(service.service.status(action))?;
        }
        Operation::DeleteModuleConfig(cmd) => {
            let mut service = connect.await?;
            let request = pb::DeleteModuleConfigRequest {
                name: cmd.name.clone(),
                expected_token: decode_bytes("expected_token", &cmd.expected_token)
                    .map_err(|err| service.invalid(action, err))?,
            };
            log::trace!("delete module config request: {request:?}");
            service
                .service
                .client()
                .delete_module_config(request)
                .await
                .map_err(service.service.status(action))?;
            output::success(action, format_args!("Deleted module configuration {}.", cmd.name));
        }
        Operation::ListModuleConfigs(cmd) => {
            let mut service = connect.await?;
            let request = list_module_configs_request(&cmd).map_err(|err| service.invalid(action, err))?;
            log::trace!("list module configs request: {request:?}");
            let response = service
                .service
                .client()
                .list_module_configs(request.clone())
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            inventory(response.page, pb::Kind::ModuleConfig, None, &request.cursor).map_err(|err| service.invalid(action, err))?;
        }
        Operation::GetModuleConfig(cmd) => {
            let mut service = connect.await?;
            let chain = service
                .module_snapshot(action, &cmd.name, cmd.config_max_export_bytes)
                .await?;
            let export: ModuleConfigExport = chain
                .finish("the module configuration export")
                .map_err(|err| service.invalid(action, err))?;
            let config = export
                .config
                .ok_or_else(|| service.invalid(action, "the export carries no module configuration".to_owned()))?;
            if config.name != cmd.name {
                return Err(service.invalid(action, format!("the export names {}, not {}", config.name, cmd.name)));
            }
            let document = ModuleConfigDocument::from_message(config).map_err(|err| service.invalid(action, err))?;
            let accepted = accepted_identity(&chain).map_err(|err| service.invalid(action, err))?;
            let yaml = serde_yaml::to_string(&document)
                .map_err(|err| service.invalid(action, format!("cannot render the descriptor: {err}")))?;

            output::data(
                || ModuleConfigDescriptor {
                    name: &cmd.name,
                    accepted: &accepted,
                    document: &document,
                },
                || render_module_config(&cmd.name, &accepted, &yaml),
            );
        }
        Operation::GetModuleConfigStatus(cmd) => {
            let mut service = connect.await?;
            let request = module_config_status_request(&cmd).map_err(|err| service.invalid(action, err))?;
            log::trace!("get module config status request: {request:?}");
            let response = service
                .service
                .client()
                .get_module_config_status(request)
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            publication_status(response.page, &cmd.name).map_err(|err| service.invalid(action, err))?;
        }
        Operation::ChangeReal(target, change) => {
            let mut service = connect.await?;
            let (real, expected_token) = service.resolve_real(action, &target).await?;
            let name = target.name;
            let real = Some(real);
            let receipt = match change {
                Change::State(enabled) => {
                    service
                        .service
                        .client()
                        .update_real_server_state(pb::UpdateRealServerStateRequest {
                            name,
                            expected_token,
                            targets: vec![pb::SetState { real, enabled: Some(enabled) }],
                        })
                        .await
                        .map_err(service.service.status(action))?
                        .into_inner()
                        .accepted
                }
                Change::Weight(weight) => {
                    service
                        .service
                        .client()
                        .update_real_server_weight(pb::UpdateRealServerWeightRequest {
                            name,
                            expected_token,
                            targets: vec![pb::SetWeight { real, weight: Some(weight) }],
                        })
                        .await
                        .map_err(service.service.status(action))?
                        .into_inner()
                        .accepted
                }
            };
            accepted(action, receipt).map_err(service.service.status(action))?;
        }
        Operation::UpdateRealServerState(cmd) => {
            let document = read_document::<StateTargetsDocument>(&cmd.file).map_err(invalid)?;
            let mut service = connect.await?;
            let targets = document
                .targets
                .into_iter()
                .map(|target| {
                    Ok(pb::SetState {
                        real: Some(real_ref(target.real)?),
                        enabled: Some(target.enabled),
                    })
                })
                .collect::<Result<Vec<_>, String>>()
                .map_err(|err| service.invalid(action, err))?;
            let request = pb::UpdateRealServerStateRequest {
                name: cmd.name.clone(),
                expected_token: decode_bytes("expected_token", &cmd.expected_token)
                    .map_err(|err| service.invalid(action, err))?,
                targets,
            };
            log::trace!("update real server state request: {request:?}");
            let response = service
                .service
                .client()
                .update_real_server_state(request)
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            accepted(action, response.accepted).map_err(service.service.status(action))?;
        }
        Operation::UpdateRealServerWeight(cmd) => {
            let document = read_document::<WeightTargetsDocument>(&cmd.file).map_err(invalid)?;
            let mut service = connect.await?;
            let targets = document
                .targets
                .into_iter()
                .map(|target| {
                    Ok(pb::SetWeight {
                        real: Some(real_ref(target.real)?),
                        weight: Some(target.weight),
                    })
                })
                .collect::<Result<Vec<_>, String>>()
                .map_err(|err| service.invalid(action, err))?;
            let request = pb::UpdateRealServerWeightRequest {
                name: cmd.name.clone(),
                expected_token: decode_bytes("expected_token", &cmd.expected_token)
                    .map_err(|err| service.invalid(action, err))?,
                targets,
            };
            log::trace!("update real server weight request: {request:?}");
            let response = service
                .service
                .client()
                .update_real_server_weight(request)
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            accepted(action, response.accepted).map_err(service.service.status(action))?;
        }
        Operation::CreateService(cmd) => {
            let mut service = connect.await?;
            let (permit, planned) = service.permit(action, pb::Kind::Service, &cmd.name, cmd.permit).await?;
            let request = pb::CreateServiceRequest { name: cmd.name.clone(), permit };
            log::trace!("create service request: {request:?}");
            let result = service
                .service
                .client()
                .create_service(request)
                .await
                .map(|response| response.into_inner().accepted);
            finish_create(action, result, planned.as_deref()).map_err(|err| {
                *recovery = planned;
                service.service.status(action)(err)
            })?;
        }
        Operation::DeleteService(cmd) => {
            let mut service = connect.await?;
            let request = pb::DeleteServiceRequest {
                name: cmd.name.clone(),
                expected_token: decode_bytes("expected_token", &cmd.expected_token)
                    .map_err(|err| service.invalid(action, err))?,
            };
            log::trace!("delete service request: {request:?}");
            service
                .service
                .client()
                .delete_service(request)
                .await
                .map_err(service.service.status(action))?;
            output::success(action, format_args!("Deleted service {}.", cmd.name));
        }
        Operation::ListServices(cmd) => {
            let mut service = connect.await?;
            let request = list_services_request(&cmd).map_err(|err| service.invalid(action, err))?;
            log::trace!("list services request: {request:?}");
            let response = service
                .service
                .client()
                .list_services(request.clone())
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            inventory(response.page, pb::Kind::Service, None, &request.cursor).map_err(|err| service.invalid(action, err))?;
        }
        Operation::GetService(cmd) => {
            let mut service = connect.await?;
            let mut chain = SnapshotChain::with_limit(cmd.config_max_export_bytes);
            loop {
                let request = pb::GetServiceRequest {
                    name: cmd.name.clone(),
                    cursor: chain.next_cursor().to_vec(),
                };
                log::trace!("get service request: {request:?}");
                let page = service
                    .service
                    .client()
                    .get_service(request)
                    .await
                    .map_err(service.service.status(action))?
                    .into_inner()
                    .page
                    .ok_or_else(|| service.invalid(action, "the response has no page".to_owned()))?;
                if !chain.push(page).map_err(|err| service.invalid(action, err))? {
                    break;
                }
            }

            let export: ServiceExport = chain
                .finish("the service export")
                .map_err(|err| service.invalid(action, err))?;
            if export.name != cmd.name {
                return Err(service.invalid(action, format!("the export names {}, not {}", export.name, cmd.name)));
            }
            let accepted = accepted_identity(&chain).map_err(|err| service.invalid(action, err))?;

            output::data(
                || ServiceDescriptor { name: &cmd.name, accepted: &accepted },
                || render_service(&cmd.name, &accepted),
            );
        }
        Operation::GetServiceStatus(cmd) => {
            let mut service = connect.await?;
            let request = service_status_request(&cmd).map_err(|err| service.invalid(action, err))?;
            log::trace!("get service status request: {request:?}");
            let response = service
                .service
                .client()
                .get_service_status(request)
                .await
                .map_err(service.service.status(action))?
                .into_inner();
            publication_status(response.page, &cmd.name).map_err(|err| service.invalid(action, err))?;
        }
    }

    Ok(())
}

/// Decodes an optional continuation; an absent flag starts the listing.
pub(crate) fn cursor(value: &Option<String>) -> Result<Vec<u8>, String> {
    match value {
        Some(value) => {
            let cursor = decode_bytes("cursor", value)?;
            // A scripted variable that was never set decodes to nothing; taking
            // that as "start" would silently re-read the first page forever.
            if cursor.is_empty() {
                return Err("the cursor is empty; omit the flag to start from the first page".to_owned());
            }
            Ok(cursor)
        }
        None => Ok(Vec::new()),
    }
}

pub fn accepted(action: &'static str, accepted: Option<pb::AcceptedVersion>) -> Result<(), tonic::Status> {
    let uncertain =
        |reason: &str| tonic::Status::data_loss(format!("invalid receipt: {reason}; the mutation may have applied"));
    let accepted = accepted.ok_or_else(|| uncertain("missing accepted version"))?;
    for (field, bytes) in [("incarnation", &accepted.incarnation), ("token", &accepted.token)] {
        page_identity(field, bytes, "mutation").map_err(|err| uncertain(&err))?;
    }
    let incarnation = encode_bytes(&accepted.incarnation);
    let token = encode_bytes(&accepted.token);
    output::data(
        || serde_json::json!({"ok":true, "action":action,"incarnation":incarnation,"token":token}),
        || output::success(action, format_args!("accepted incarnation={incarnation} token={token}")),
    );
    Ok(())
}

#[derive(serde::Serialize)]
pub(crate) struct InventoryRow {
    pub(crate) name: String,
    pub(crate) incarnation: String,
}

/// Prints the continuation instruction for a truncated page.
///
/// Unlike the empty-result notes, the rows of this page are already on stdout
/// and the instruction is the only channel carrying the next cursor.
/// `output::empty` drops it for a serializing backend and for a non-terminal
/// stdout, which would leave `--format json` and a scripted reader with no way
/// to ask for page two, so the note is written directly to stderr.
fn continuation_hint(hint: &str) {
    eprintln!("    hint: {}", output::dim(hint));
}

fn inventory_output(table: &mut Builder) -> output::Rows<'_, InventoryRow> {
    let verbose = log::log_enabled!(log::Level::Debug);
    output::rows(
        || {},
        move |row: &InventoryRow| {
            let count = if verbose { 2 } else { 1 };
            if table.count_records() == 0 {
                table.push_record(["Name", "Incarnation"].into_iter().take(count));
            }
            table.push_record([&row.name, &row.incarnation].into_iter().take(count));
        },
    )
}

fn print_rows(table: Builder) {
    if table.count_records() > 0 {
        display::print_table(table.build());
    }
}

fn inventory_end(
    page: &pb::InventoryPage,
    kind: pb::Kind,
    parent: Option<&pb::ObjectRef>,
    cursor: &[u8],
) -> Result<pb::PageEnd, String> {
    let scope = page.scope.as_ref().ok_or("missing inventory scope")?;
    if scope.service.as_ref() != parent || scope.module.is_some() || scope.vs.is_some() {
        return Err("wrong inventory scope".into());
    }
    for row in &page.members {
        if let Some(module) = &row.module {
            if kind == pb::Kind::ModuleConfig {
                return Err("unexpected inventory module".into());
            }
            name_identity(&module.name, "inventory module")?;
            page_identity("module incarnation", &module.incarnation, "inventory")?;
        }
        if kind == pb::Kind::VirtualService {
            let service = row.service.as_ref().ok_or("missing inventory parent")?;
            name_identity(&service.name, "inventory parent")?;
            page_identity("parent incarnation", &service.incarnation, "inventory")?;
            if parent.is_some_and(|expected| service != expected) {
                return Err("wrong inventory parent".into());
            }
        } else if row.service.is_some() {
            return Err("unexpected inventory parent".into());
        }
    }
    let end = page.end.clone().ok_or("missing inventory end")?;
    continuation(end.complete, &end.next_cursor, "object")?;
    if !end.complete && end.next_cursor == cursor {
        return Err("repeated inventory cursor".into());
    }
    Ok(end)
}

pub(crate) fn inventory(
    page: Option<pb::InventoryPage>,
    kind: pb::Kind,
    parent: Option<&pb::ObjectRef>,
    cursor: &[u8],
) -> Result<(), String> {
    let Some(page) = page else {
        return Err("the object inventory response carries no page".to_owned());
    };
    let end = inventory_end(&page, kind, parent, cursor)?;
    let continuation = continuation(end.complete, &end.next_cursor, "object")?;
    // Every member is checked before the first row is written, so a page with
    // one unusable identity is refused instead of half-shown.
    let members = inventory_rows(&page)?;
    let mut table = Builder::new();
    let mut rows = inventory_output(&mut table);
    for row in &members {
        rows.push(row);
    }
    rows.finish(format_args!("no objects"));
    print_rows(table);
    if let Some(cursor) = continuation {
        continuation_hint(&inventory_hint(&cursor, parent));
    }
    Ok(())
}

/// Builds the session-page request, holding its name to F01 first.
pub(crate) fn sessions_request(cmd: &SessionsCmd) -> Result<pb::ListSessionsRequest, String> {
    request_name("name", &cmd.name)?;
    Ok(pb::ListSessionsRequest {
        name: cmd.name.clone(),
        cursor: cursor(&cmd.cursor)?,
        limit: cmd.limit,
        ..Default::default()
    })
}

/// Builds the publication-status request of a module configuration, holding its
/// name to F01 first.
pub(crate) fn module_config_status_request(
    cmd: &ModuleConfigStatusCmd,
) -> Result<pb::GetModuleConfigStatusRequest, String> {
    request_name("name", &cmd.name)?;
    Ok(pb::GetModuleConfigStatusRequest {
        name: cmd.name.clone(),
        cursor: cursor(&cmd.cursor)?,
        limit: cmd.limit,
    })
}

/// Builds the publication-status request of a service, holding its name to F01
/// first.
pub(crate) fn service_status_request(cmd: &ServiceStatusCmd) -> Result<pb::GetServiceStatusRequest, String> {
    request_name("name", &cmd.name)?;
    Ok(pb::GetServiceStatusRequest {
        name: cmd.name.clone(),
        cursor: cursor(&cmd.cursor)?,
        limit: cmd.limit,
    })
}

/// Checks a name the request puts on the wire.
///
/// The server holds a request name to the same F01 domain, so an unusable one
/// is refused here as invalid input rather than answered as a page about an
/// object that never existed. A name with a space or a newline also never
/// reaches a hint line.
pub(crate) fn request_name(flag: &str, value: &str) -> Result<(), String> {
    if value.is_empty() {
        return Err(format!("--{flag} must not be empty"));
    }
    if value.len() > 255 {
        return Err(format!("--{flag} must be at most 255 bytes, not {}", value.len()));
    }
    if !value
        .bytes()
        .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'_' | b'.' | b'-'))
    {
        return Err(format!("--{flag} must be within [A-Za-z0-9_.-]"));
    }
    Ok(())
}

/// Checks one F01 name: 1..255 ASCII bytes of `[A-Za-z0-9_.-]`.
///
/// A name is an exact identifier, so a control byte, a space or a non-ASCII
/// character is a malformed response rather than something to print; a control
/// byte would otherwise forge a table row or a `key=value` line.
pub(crate) fn name_identity(name: &str, what: &str) -> Result<(), String> {
    if name.is_empty() {
        return Err(format!("the {what} carries an empty name"));
    }
    if name.len() > 255 {
        return Err(format!("the {what} carries a {}-byte name", name.len()));
    }
    if !name
        .bytes()
        .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'_' | b'.' | b'-'))
    {
        return Err(format!("the {what} carries a name outside [A-Za-z0-9_.-]"));
    }
    Ok(())
}

/// Builds the rows of an inventory page, refusing a page whose members do not
/// carry the identities F01 and F41 require.
///
/// It runs as a pre-pass: the caller prints only after every member passed, so
/// an unusable identity cannot reach the table as a blank column.
pub(crate) fn inventory_rows(page: &pb::InventoryPage) -> Result<Vec<InventoryRow>, String> {
    page.members
        .iter()
        .enumerate()
        .map(|(index, member)| {
            let position = index + 1;
            name_identity(&member.name, &format!("inventory page at position {position}"))?;
            page_identity(
                &format!("object {position} incarnation"),
                &member.incarnation,
                "inventory",
            )?;
            page_identity("accepted token", &member.accepted_token, "inventory")?;
            Ok(InventoryRow {
                name: member.name.clone(),
                incarnation: encode_bytes(&member.incarnation),
            })
        })
        .collect()
}

fn session_batch(
    page: pb::SessionPage,
    requested: &str,
    cursor: &[u8],
) -> Result<(pb::SessionBatch, pb::PageEnd), String> {
    let [batch]: [_; 1] = page.batches.try_into().map_err(|_| "expected one session batch")?;
    session_page_identity(&batch, requested)?;
    if page.scan_budget == 0
        || batch.examined_slots > page.scan_budget
        || batch.records.len() > batch.examined_slots as usize
    {
        return Err("invalid session scan counts".into());
    }
    session_records(&batch)?;
    let scope = page.scope.ok_or("missing session scope")?;
    if scope.vs != batch.vs || scope.service.is_some() || scope.module.is_some() {
        return Err("wrong session scope".into());
    }
    let end = page.end.ok_or("missing session end")?;
    continuation(end.complete, &end.next_cursor, "session")?;
    if !end.complete && end.next_cursor == cursor {
        return Err("repeated session cursor".into());
    }
    Ok((batch, end))
}

pub(crate) fn sessions(page: Option<pb::SessionPage>, requested: &str, cursor: &[u8]) -> Result<(), String> {
    let Some(page) = page else {
        return Err("the session response carries no page".to_owned());
    };
    let (page, end) = session_batch(page, requested, cursor)?;
    let continuation = continuation(end.complete, &end.next_cursor, "session")?;
    // Every record is checked before the first row is written, so a page with
    // one unusable record is refused instead of half-shown.
    let records: Vec<_> = page.records.iter().map(session_row).collect();
    let verbose = log::log_enabled!(log::Level::Debug);
    if verbose {
        eprintln!("{}", session_clock(&page));
    }
    let vs = page.vs.as_ref().ok_or("missing session VS")?;
    let vs_incarnation = encode_bytes(&vs.incarnation);
    let chain_id = encode_bytes(&page.chain_id);
    let clock_domain = encode_bytes(&page.clock_domain);
    #[derive(serde::Serialize)]
    struct SessionLine<'a> {
        vs: &'a str,
        vs_incarnation: &'a str,
        chain_id: &'a str,
        now_ms: u64,
        clock_domain: &'a str,
        #[serde(flatten)]
        record: &'a SessionRow,
    }
    let mut table = Builder::new();
    let mut rows = output::rows(
        || {},
        |line: &SessionLine<'_>| {
            let row = line.record;
            if verbose {
                if table.count_records() == 0 {
                    table.push_record([
                        "Protocol",
                        "Client",
                        "Port",
                        "VIP",
                        "Port",
                        "Real",
                        "Expires (ms)",
                        "Real port",
                        "Real incarnation",
                        "Layer ID",
                        "Layer",
                    ]);
                }
                table.push_record(session_row_text(row).split('\t'));
            } else {
                if table.count_records() == 0 {
                    table.push_record(["Protocol", "Client", "VIP", "Real", "Layer", "TTL (ms)"]);
                }
                table.push_record([
                    row.protocol.to_owned(),
                    human::endpoint(&row.client, row.client_port),
                    human::endpoint(&row.vip, row.vip_port),
                    human::endpoint(&row.real, row.real_port),
                    row.layer_role.to_owned(),
                    format_number(row.expires_at_ms.saturating_sub(line.now_ms)),
                ]);
            }
        },
    );
    for record in &records {
        rows.push(&SessionLine {
            vs: &vs.name,
            vs_incarnation: &vs_incarnation,
            chain_id: &chain_id,
            now_ms: page.now_ms.expect("validated session clock"),
            clock_domain: &clock_domain,
            record,
        });
    }
    rows.finish(format_args!("no sessions"));
    print_rows(table);
    if let Some(cursor) = continuation {
        continuation_hint(&session_hint(&cursor, requested));
    }
    Ok(())
}

/// Composes the continuation hint of a session page.
///
/// The service name is required by the rerun as much as the cursor is, so the
/// hint names both.
pub(crate) fn session_hint(cursor: &str, requested: &str) -> String {
    format!("{} -- {requested}", list_hint("session", cursor))
}

/// Checks that a page can be continued as it claims and returns its canonical
/// next cursor. It runs before anything is printed, so an inconsistent page is
/// refused rather than half-shown.
pub(crate) fn continuation(complete: bool, next_cursor: &[u8], page: &str) -> Result<Option<String>, String> {
    if next_cursor.len() > MAX_CURSOR_BYTES {
        return Err(format!("{page} continuation exceeds {MAX_CURSOR_BYTES} bytes"));
    }
    match (complete, next_cursor.is_empty()) {
        (true, true) => Ok(None),
        (true, false) => Err(format!("a complete {page} page still carries a continuation")),
        (false, false) => Ok(Some(encode_bytes(next_cursor))),
        (false, true) => Err(format!("an incomplete {page} page has no continuation")),
    }
}

/// Checks that a response page names the object that was requested and that
/// the identity it names is a real one.
///
/// It runs before anything is printed, so a page for another object is refused
/// rather than rendered as the answer to this request.
pub(crate) fn page_object<'a>(
    reference: Option<&'a pb::ObjectRef>,
    requested: &str,
    requested_incarnation: Option<&[u8]>,
    page: &str,
) -> Result<&'a pb::ObjectRef, String> {
    let reference = reference.ok_or_else(|| format!("the {page} page carries no object identity"))?;
    if reference.name != requested {
        return Err(format!("the {page} page names another object than {requested}"));
    }
    page_identity("object incarnation", &reference.incarnation, page)?;
    if let Some(requested) = requested_incarnation
        && reference.incarnation != requested
    {
        return Err(format!(
            "the {page} page carries another incarnation than the one requested"
        ));
    }
    Ok(reference)
}

/// Checks one opaque response identity against the contract's 1..256 domain.
///
/// A missing or oversized identity is not something a client can render: it
/// would either invent a zero identity or print an unbounded value.
fn page_identity(name: &str, value: &[u8], page: &str) -> Result<(), String> {
    if value.is_empty() {
        return Err(format!("the {page} page carries an empty {name}"));
    }
    if value.len() > 256 {
        return Err(format!(
            "the {page} page carries an over-long {name} of {} bytes",
            value.len()
        ));
    }
    Ok(())
}

/// Checks the identity of a session page: the requested virtual service and
/// incarnation, and the page's own chain and clock domains.
pub(crate) fn session_page_identity(page: &pb::SessionBatch, requested: &str) -> Result<(), String> {
    let vs = page_object(page.vs.as_ref(), requested, None, "session")?;
    let service = page.service.as_ref().ok_or("missing session service")?;
    for object in std::iter::once(service).chain(page.module.as_ref()) {
        name_identity(&object.name, "session")?;
        page_identity("object incarnation", &object.incarnation, "session")?;
    }
    let accepted = page.accepted.as_ref().ok_or("missing accepted version")?;
    if accepted.incarnation != vs.incarnation {
        return Err("wrong accepted incarnation".into());
    }
    page_identity("accepted token", &accepted.token, "session")?;
    let observations = page.observations.as_ref().ok_or("missing session observations")?;
    page_identity("generation", &observations.generation, "session")?;
    observations.observed_at_ms.ok_or("missing session observed_at_ms")?;
    for gap in &observations.unavailable {
        if gap.projection == 0 || pb::Include::try_from(gap.projection).is_err() || gap.reason.is_empty() {
            return Err("invalid session observation gap".into());
        }
    }
    page_identity("front layer identity", &page.front_layer_id, "session")?;
    if let Some(back) = &page.back_layer_id {
        page_identity("back layer identity", back, "session")?;
        if back == &page.front_layer_id {
            return Err("front and back share one layer identity".into());
        }
    }
    page_identity("chain identity", &page.chain_id, "session")?;
    page_identity("clock domain", &page.clock_domain, "session")?;
    Ok(())
}

/// Composes the continuation hint of the inventory.
///
/// A filtered page continues under the same parent, so the hint repeats the
/// exact filter: a bare rerun would silently become unfiltered, and the
/// incarnation is an opaque value the operator does not keep by hand. Values
/// are glued with `=`, because F01 allows a name that starts with `-` and the
/// space form would then be read as a flag.
pub(crate) fn inventory_hint(cursor: &str, parent: Option<&pb::ObjectRef>) -> String {
    let filter = parent.map_or_else(String::new, |parent| {
        format!(
            " --parent={} --parent-incarnation={}",
            parent.name,
            encode_bytes(&parent.incarnation)
        )
    });
    format!("{}{filter}", list_hint("object", cursor))
}

/// Composes the continuation hint of a list page.
pub(crate) fn list_hint(what: &str, cursor: &str) -> String {
    format!("more {what}s available: rerun with --cursor={cursor}")
}

/// Returns the continuation hint of a status page, refusing a page that cannot
/// be continued as it claims.
///
/// The page end is required. A page that does not state whether it is complete
/// is neither complete nor continuable, so the CLI refuses it instead of
/// choosing one of the two.
pub(crate) fn status_continuation(
    end: &pb::PageEnd,
    name: &str,
    incarnation: Option<&[u8]>,
) -> Result<Option<String>, String> {
    Ok(continuation(end.complete, &end.next_cursor, "status")?.map(|cursor| status_hint(&cursor, name, incarnation)))
}

/// Tells whether the page reports pending cleanup of the pinned incarnation.
///
/// A live publication can also be draining an old session layer.
/// Otherwise require all three signals:
/// - the request pinned an incarnation, and `page_object` has already compared
///   the page's own incarnation with it; a pin identifies the object, not the
///   fact that it is gone;
/// - the cleanup observation is `AVAILABLE`, so the group can be read at all;
/// - the phase is a pending-cleanup phase. `UNSPECIFIED` states no work, and an
///   `AVAILABLE` group with an unstated phase still admits a live page, so it
///   cannot carry the absent token of a deleted incarnation.
pub(crate) fn retained_cleanup(page: &pb::VsStatusPage, requested_incarnation: Option<&[u8]>) -> bool {
    let Some(state) = page.vs_state.as_ref() else {
        return false;
    };
    let live = !state.publication.is_empty() && state.front_slots != 0;
    requested_incarnation.is_some()
        && !live
        && state.cleanup.as_ref().is_some_and(|cleanup| {
            cleanup.availability == pb::Availability::Available as i32 && cleanup_phase_name(cleanup.phase).is_some()
        })
}

/// Renders the runtime observation of a status page.
///
/// Missing observations and cleanup-only pages have no live slot counts.
pub(crate) fn runtime_text(state: Option<&pb::VsRuntime>, retained: bool) -> String {
    let Some(state) = state else {
        return "readiness=- front_slots=- back_slots=-".to_owned();
    };
    if retained {
        return "readiness=- front_slots=- back_slots=-".to_owned();
    }
    let readiness = if state.readiness.is_empty() {
        "-".to_owned()
    } else {
        state.readiness.len().to_string()
    };
    let front = state.front_slots.to_string();
    let back = state
        .back_slots
        .map_or_else(|| "-".to_owned(), |slots| slots.to_string());
    format!("readiness={readiness} front_slots={front} back_slots={back}")
}

/// Renders the cleanup observation of a status page.
///
/// The cleanup group is an observation like the readiness groups: its
/// availability is printed either way, but its phase and typed value only when
/// the group is available. An unavailable group reports no phase, no retained
/// size and no provenance, so the wire defaults are not printed as if they were
/// observed. The phase is printed whether or not the request pinned an
/// incarnation: it describes the group, not the caller's context.
/// `retained_bytes` is optional on the wire, so an explicit zero and an absent
/// value say different things; provenance uses the same opaque-bytes form as
/// every other byte field.
pub(crate) fn cleanup_text(state: Option<&pb::VsRuntime>) -> String {
    let Some(cleanup) = state.and_then(|state| state.cleanup.as_ref()) else {
        return "cleanup=- cleanup_phase=- retained_bytes=- provenance=-".to_owned();
    };
    let availability = availability_name(cleanup.availability);
    if cleanup.availability != pb::Availability::Available as i32 {
        return format!("cleanup={availability} cleanup_phase=- retained_bytes=- provenance=-");
    }
    let retained = cleanup
        .retained_bytes
        .map_or_else(|| "-".to_owned(), |bytes| bytes.to_string());
    format!(
        "cleanup={availability} cleanup_phase={} retained_bytes={retained} provenance={}",
        cleanup_phase_name(cleanup.phase).unwrap_or("-"),
        encode_bytes(&cleanup.provenance)
    )
}

/// Names one pending cleanup phase. Section 6 requires the surface to tell the
/// three waits apart; an unnamed or unknown phase is not one of them, so it has
/// no name to print.
fn cleanup_phase_name(phase: i32) -> Option<&'static str> {
    match pb::CleanupPhase::try_from(phase) {
        Ok(pb::CleanupPhase::Expiry) => Some("expiry"),
        Ok(pb::CleanupPhase::ReaderSafety) => Some("reader-safety"),
        Ok(pb::CleanupPhase::Reclamation) => Some("reclamation"),
        _ => None,
    }
}

fn availability_name(availability: i32) -> &'static str {
    match pb::Availability::try_from(availability) {
        Ok(pb::Availability::Available) => "available",
        Ok(pb::Availability::Unavailable) => "unavailable",
        Ok(pb::Availability::NotApplicable) => "not-applicable",
        _ => "unspecified",
    }
}

/// Composes the continuation hint of a status page.
///
/// The rerun has to name the object, and it has to keep a pinned incarnation:
/// without the pin the same command answers about the current incarnation,
/// which is not the page the operator was reading. Values are glued with `=`,
/// because F01 allows a name that starts with `-`.
pub(crate) fn status_hint(cursor: &str, name: &str, incarnation: Option<&[u8]>) -> String {
    let pin = incarnation.map_or_else(String::new, |incarnation| {
        format!(" --incarnation={}", encode_bytes(incarnation))
    });
    format!("more available: rerun with --cursor={cursor}{pin} -- {name}")
}

/// Renders a session port, keeping a portless session apart from port zero.
pub(crate) fn port_text(port: Option<u32>) -> String {
    port.map_or_else(|| "-".to_owned(), |port| port.to_string())
}

/// Renders one session as a tab-separated table row, in header order.
pub(crate) fn session_row_text(row: &SessionRow) -> String {
    format!(
        "{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}",
        row.protocol,
        row.client,
        port_text(row.client_port),
        row.vip,
        port_text(row.vip_port),
        row.real,
        row.expires_at_ms,
        port_text(row.real_port),
        row.real_incarnation,
        row.layer_id,
        row.layer_role
    )
}

/// Renders the page clock of a session page: the reading and its domain.
pub(crate) fn session_clock(page: &pb::SessionBatch) -> String {
    format!(
        "now_ms={} clock_domain={}",
        page.now_ms.expect("validated session clock"),
        encode_bytes(&page.clock_domain)
    )
}

/// Validate the whole batch before either caller consumes its first record.
pub(crate) fn session_records(batch: &pb::SessionBatch) -> Result<&[pb::SessionRecord], String> {
    let now = batch.now_ms.ok_or("missing session observation time")?;
    for (index, record) in batch.records.iter().enumerate() {
        session_record_identity(record, index + 1)?;
        if record.created_at_ms.is_some_and(|created| created > now) || record.expires_at_ms <= now {
            return Err(format!("record {} is not live at observation time", index + 1));
        }
        let layer = if record.layer_role == pb::LayerRole::Front as i32 {
            Some(&batch.front_layer_id)
        } else {
            batch.back_layer_id.as_ref()
        };
        if layer != Some(&record.layer_id) {
            return Err(format!("record {} has conflicting layer identity", index + 1));
        }
    }
    Ok(&batch.records)
}

/// Checks one record against the finite types F33 requires: the flow key and
/// its 4- or 16-byte addresses, the stored real key and incarnation, the layer
/// identity and the layer role.
///
/// Nothing here is reconstructed from a current lookup or defaulted: a record
/// that lacks any of it is an invalid response, not a row with blanks.
pub(crate) fn session_record_identity(record: &pb::SessionRecord, number: usize) -> Result<(), String> {
    let key = record
        .key
        .as_ref()
        .ok_or_else(|| format!("record {number} carries no flow key"))?;
    match pb::Transport::try_from(key.protocol) {
        Ok(pb::Transport::Tcp) | Ok(pb::Transport::Udp) => {}
        _ => return Err(format!("record {number} carries no TCP or UDP transport")),
    }
    if let Some(class) = record.tcp_class
        && (key.protocol != pb::Transport::Tcp as i32
            || !matches!(pb::TcpClass::try_from(class), Ok(pb::TcpClass::Syn | pb::TcpClass::Established | pb::TcpClass::TimeWait)))
    {
        return Err(format!("record {number} carries an invalid TCP class"));
    }
    address_identity(&key.client, &format!("record {number}"), "client address")?;
    address_identity(&key.vip, &format!("record {number}"), "virtual address")?;
    if key.client.len() != key.vip.len() {
        return Err(format!("record {number} mixes address families"));
    }
    if key.client_port.is_some() != key.vip_port.is_some() {
        return Err(format!("record {number} carries one transport port without the other"));
    }
    // F02/F03: a port is a 16-bit value, so a wider one is a malformed record
    // rather than a port the dataplane could have seen.
    for port in [key.client_port, key.vip_port].into_iter().flatten() {
        if port > u16::MAX.into() {
            return Err(format!("record {number} carries a port outside 0..65535"));
        }
    }

    let real = record
        .real
        .as_ref()
        .ok_or_else(|| format!("record {number} carries no real"))?;
    let real_key = real
        .key
        .as_ref()
        .ok_or_else(|| format!("record {number} carries no real key"))?;
    // The real is the outer destination, so its family is independent of the
    // inner flow: an IPv6 real behind an IPv4 VIP is a supported configuration.
    address_identity(
        &real_key.destination_address,
        &format!("record {number}"),
        "real address",
    )?;
    if real_key.port.is_some_and(|port| port > u16::MAX.into()) {
        return Err(format!("record {number} carries a real port outside 0..65535"));
    }
    page_identity(
        &format!("record {number} real incarnation"),
        &real.incarnation,
        "session",
    )?;

    page_identity(&format!("record {number} layer identity"), &record.layer_id, "session")?;
    match pb::LayerRole::try_from(record.layer_role) {
        Ok(pb::LayerRole::Front) | Ok(pb::LayerRole::Back) => Ok(()),
        _ => Err(format!("record {number} carries no front or back layer role")),
    }
}

/// Checks an address width, naming the thing it belongs to.
///
/// `subject` is the operator-facing noun phrase ("record 2", "real group 1"),
/// so a session row and a status-page group do not borrow each other's words.
fn address_identity(value: &[u8], subject: &str, name: &str) -> Result<(), String> {
    match value.len() {
        4 | 16 => Ok(()),
        length => Err(format!("{subject} carries a {length}-byte {name}")),
    }
}

pub(crate) fn session_row(record: &pb::SessionRecord) -> SessionRow {
    let key = record.key.as_ref();
    let real = record.real.as_ref();
    let target = real.and_then(|real| real.key.as_ref());
    SessionRow {
        protocol: key.map(|key| transport_name(key.protocol)).unwrap_or("unknown"),
        client: key.map(|key| address_text(&key.client)).unwrap_or_default(),
        client_port: key.and_then(|key| key.client_port),
        vip: key.map(|key| address_text(&key.vip)).unwrap_or_default(),
        vip_port: key.and_then(|key| key.vip_port),
        real: target
            .map(|key| address_text(&key.destination_address))
            .unwrap_or_default(),
        real_port: target.and_then(|key| key.port),
        real_incarnation: real.map(|real| encode_bytes(&real.incarnation)).unwrap_or_default(),
        layer_id: encode_bytes(&record.layer_id),
        layer_role: match record.layer_role() {
            pb::LayerRole::Front => "front",
            pb::LayerRole::Back => "back",
            _ => "unknown",
        },
        expires_at_ms: record.expires_at_ms,
    }
}

#[derive(serde::Serialize)]
pub(crate) struct SessionRow {
    pub(crate) protocol: &'static str,
    pub(crate) client: String,
    pub(crate) client_port: Option<u32>,
    pub(crate) vip: String,
    pub(crate) vip_port: Option<u32>,
    pub(crate) real: String,
    pub(crate) real_port: Option<u32>,
    pub(crate) real_incarnation: String,
    pub(crate) layer_id: String,
    pub(crate) layer_role: &'static str,
    pub(crate) expires_at_ms: u64,
}

fn transport_name(protocol: i32) -> &'static str {
    match pb::Transport::try_from(protocol) {
        Ok(pb::Transport::Tcp) => "tcp",
        Ok(pb::Transport::Udp) => "udp",
        _ => "unknown",
    }
}

fn serving(page: &pb::VsStatusPage, retained: bool) -> Option<bool> {
    page.vs_state
        .as_ref()
        .filter(|_| !retained)?
        .readiness
        .iter()
        .find(|group| {
            group.scope() == pb::ReadinessScope::Serving && group.availability() == pb::Availability::Available
        })?
        .ready
}

fn status_json(page: &pb::VsStatusPage, retained: bool) -> serde_json::Value {
    let mut data = serde_json::to_value(page).expect("status fields are JSON-compatible");
    data["ready"] = serde_json::json!(serving(page, retained));
    if let Some(state) = data["vs_state"].as_object_mut() {
        if retained {
            state.retain(|field, _| field == "cleanup");
        }
        if let Some(cleanup) = state.get_mut("cleanup").and_then(serde_json::Value::as_object_mut)
            && cleanup["availability"] != pb::Availability::Available as i32
        {
            cleanup.retain(|field, _| field == "availability");
        }
    }
    data
}

#[cfg(test)]
pub(crate) fn virtual_service_status(
    page: Option<pb::VsStatusPage>,
    requested: &str,
    requested_incarnation: Option<&[u8]>,
) -> Result<(), String> {
    render_status(page, requested, requested_incarnation, false)
}

fn render_status(
    page: Option<pb::VsStatusPage>,
    requested: &str,
    requested_incarnation: Option<&[u8]>,
    real_list: bool,
) -> Result<(), String> {
    let Some(page) = page else {
        return Err("the virtual service status response carries no page".to_owned());
    };
    let object = page_object(
        page.vs.as_ref(),
        requested,
        requested_incarnation,
        "virtual service status",
    )?;
    // A retained-cleanup page has no accepted configuration left, so its token
    // may be empty; every other page must carry a valid one, and a token that
    // is present is checked even here. An empty token without an established
    // deleted context is refused before any output: the response cannot tell a
    // deleted virtual service from a live one whose token is missing.
    let retained = retained_cleanup(&page, requested_incarnation);
    if page.accepted_token.is_empty() {
        if !retained {
            return Err(if requested_incarnation.is_some() {
                "the page context is not established: a deleted virtual service and a live one \
                 whose token is missing read the same"
                    .to_owned()
            } else {
                "the virtual service status page carries an empty accepted token".to_owned()
            });
        }
    } else {
        page_identity("accepted token", &page.accepted_token, "virtual service status")?;
    }
    // F40 and O16: every virtual service has exactly one immutable parent, and
    // a status page identifies the parent incarnation separately from the VS
    // context. That holds for a retained-cleanup page too, where the publisher
    // takes the historical pair from the cleanup anchor rather than looking the
    // parent up by its current name. So an absent parent is as invalid as an
    // unnamed one, on every page.
    let parent = page
        .parent
        .as_ref()
        .ok_or("the virtual service status page carries no parent")?;
    name_identity(&parent.name, "virtual service status page parent")?;
    page_identity("parent incarnation", &parent.incarnation, "virtual service status")?;
    // O16 requires the page to distinguish the contexts it reports: the VS
    // incarnation and the parent incarnation are taken from the page that
    // passed the checks above, never from the request or a later lookup, so a
    // retained page still names the deleted incarnation and its historical
    // parent.
    //
    // O16: each returned real group carries its full key and incarnation. The
    // list may be empty, but a group that is present must be whole.
    for (index, real) in page.reals.iter().enumerate() {
        let number = index + 1;
        let reference = real
            .real
            .as_ref()
            .ok_or_else(|| format!("real group {number} carries no identity"))?;
        let key = reference
            .key
            .as_ref()
            .ok_or_else(|| format!("real group {number} carries no key"))?;
        address_identity(&key.destination_address, &format!("real group {number}"), "address")?;
        if key.port.is_some_and(|port| port > u16::MAX.into()) {
            return Err(format!("real group {number} carries a port outside 0..65535"));
        }
        page_identity(
            &format!("real group {number} incarnation"),
            &reference.incarnation,
            "virtual service status",
        )?;
    }
    let end = page
        .end
        .as_ref()
        .ok_or("the virtual service status page carries no page end")?;
    let continuation = status_continuation(end, requested, requested_incarnation)?;
    output::data(
        || status_json(&page, retained),
        || {
            if real_list {
                human::reals(&page.reals);
                return;
            }
            human::status(&page, requested, &parent.name, retained);
            if !log::log_enabled!(log::Level::Debug) {
                return;
            }
            let mut details = counter_text(&page.groups);
            if let Some(state) = page.vs_state.as_ref().filter(|_| !retained) {
                write!(details, "\npublication={}", encode_bytes(&state.publication)).unwrap();
                for item in &state.readiness {
                    write!(
                        details,
                        "\nscope={} availability={} ready={}",
                        item.scope().as_str_name(),
                        availability_name(item.availability),
                        observed(item.ready)
                    )
                    .unwrap();
                }
                if let Some(wlc) = &state.wlc {
                    write!(
                        details,
                        "\nwlc={} mode={} freshness={} applicable={} sample={} adoption={} input_publication={} result_publication={} confirmation_id={} cohort={}",
                        availability_name(wlc.availability),
                        wlc.mode().as_str_name(),
                        wlc.freshness().as_str_name(),
                        observed(wlc.applicable),
                        encode_bytes(&wlc.sample_id),
                        adoption_name(wlc.adoption),
                        encode_bytes(&wlc.input_publication),
                        encode_bytes(&wlc.result_publication),
                        encode_bytes(&wlc.confirmation_id),
                        encode_bytes(&wlc.cohort)
                    )
                    .unwrap();
                }
            }
            for item in &page.reals {
                let Some(real) = &item.real else { continue };
                let Some(key) = &real.key else { continue };
                write!(
                    details,
                    "\nreal={} port={} incarnation={} admin_enabled={} health={} health_eligible={} effective_enabled={} configured_weight={} selector_weight={} publication={} deadline_ms={}",
                    address_text(&key.destination_address),
                    port_text(key.port),
                    encode_bytes(&real.incarnation),
                    observed(item.admin_enabled),
                    availability_name(item.health),
                    observed(item.health_eligible),
                    observed(item.effective_enabled),
                    observed(item.configured_weight),
                    observed(item.selector_weight),
                    encode_bytes(&item.publication),
                    observed(item.deadline_ms)
                )
                .unwrap();
            }
            println!(
                "accepted_token={} vs_incarnation={} parent={} parent_incarnation={} reals={} {} {} complete={}{details}",
                encode_bytes(&page.accepted_token),
                encode_bytes(&object.incarnation),
                parent.name,
                encode_bytes(&parent.incarnation),
                page.reals.len(),
                runtime_text(page.vs_state.as_ref(), retained),
                cleanup_text(page.vs_state.as_ref()),
                end.complete,
            )
        },
    );
    if let Some(hint) = continuation {
        continuation_hint(&hint);
    }
    Ok(())
}

pub(crate) fn publication_status(page: Option<pb::PublicationStatusPage>, requested: &str) -> Result<(), String> {
    let Some(page) = page else {
        return Err("the publication status response carries no page".to_owned());
    };
    let object = page_object(page.object.as_ref(), requested, None, "publication status")?;
    page_identity("accepted token", &page.accepted_token, "publication status")?;
    // O17 returns the target publication separately from the adoption state, so
    // every publication page names one, including a NOT_APPLICABLE page whose
    // cohort is empty. The contract states no width for a publication identity,
    // so only its presence is checked: an invented bound would refuse a valid
    // page.
    if page.target_publication.is_empty() {
        return Err("the publication status page carries no target publication".to_owned());
    }
    let end = page
        .end
        .as_ref()
        .ok_or("the publication status page carries no page end")?;
    let continuation = status_continuation(end, requested, None)?;
    output::data(
        || &page,
        || {
            human::publication(&page, &object.name);
            if !log::log_enabled!(log::Level::Debug) {
                return;
            }
            let mut details = counter_text(&page.groups);
            for worker in &page.workers {
                write!(
                    details,
                    "\nworker={} adoption={} publication={}",
                    encode_bytes(&worker.worker_id),
                    adoption_name(worker.adoption),
                    encode_bytes(&worker.publication)
                )
                .unwrap();
            }
            println!(
                "object={} accepted_token={} target_publication={} cohort={} adoption={} workers={} groups={} complete={}{details}",
                object.name,
                encode_bytes(&page.accepted_token),
                encode_bytes(&page.target_publication),
                encode_bytes(&page.cohort),
                adoption_name(page.adoption),
                page.workers.len(),
                page.groups.len(),
                end.complete,
            )
        },
    );
    if let Some(hint) = continuation {
        continuation_hint(&hint);
    }
    Ok(())
}

fn observed(value: Option<impl ToString>) -> String {
    value.map_or_else(|| "-".to_owned(), |value| value.to_string())
}

fn counter_text(groups: &[pb::CounterGroup]) -> String {
    let mut text = String::new();
    for group in groups {
        write!(
            text,
            "\ngroup={} accumulation={} availability={}",
            encode_bytes(&group.semantic_id),
            encode_bytes(&group.accumulation_id),
            availability_name(group.availability)
        )
        .unwrap();
        for value in &group.values {
            write!(
                text,
                "\n  metric={:?} packets={} bytes={}",
                value.metric,
                observed(value.packets),
                observed(value.bytes)
            )
            .unwrap();
        }
    }
    text
}

fn adoption_name(adoption: i32) -> &'static str {
    match pb::Adoption::try_from(adoption) {
        Ok(pb::Adoption::Adopted) => "adopted",
        Ok(pb::Adoption::Pending) => "pending",
        Ok(pb::Adoption::Unavailable) => "unavailable",
        Ok(pb::Adoption::NotApplicable) => "not-applicable",
        _ => "unspecified",
    }
}
