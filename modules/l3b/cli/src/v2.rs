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
use flatbuffers::{FlatBufferBuilder, Vector, WIPOffset};
use tonic::codec::CompressionEncoding;
use ync::{
    client::{ConnectionArgs, LayeredChannel, Service},
    errors::Error,
    output,
    rpc::FlatRequest,
};

use crate::document;

mod wire {
    include!(concat!(env!("OUT_DIR"), "/l3b_v2_client.rs"));
}

use self::wire::{
    l3b_service_client::L3bServiceClient, l3b_service_server::SERVICE_NAME,
    modules::l_3b::controlplane::l_3bfb::v_2 as fb,
};

#[cfg(test)]
#[path = "v2_test.rs"]
mod tests;

// Keep the CLI status format numeric for every enum, including new values.
macro_rules! numeric_status {
    ($($name:ident),+) => {
        $(
            impl serde::Serialize for fb::$name {
                fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
                    serializer.serialize_i32(self.0)
                }
            }
        )+
    };
}

numeric_status!(
    Adoption,
    Availability,
    CleanupPhase,
    ReadinessScope,
    Scheduler,
    WlcFreshness
);

fn bytes(value: Option<Vector<'_, u8>>) -> &[u8] {
    value.unwrap_or_default().bytes()
}

/// Second generation of the l3b control protocol.
#[derive(Debug, Clone, Parser)]
pub struct V2Cmd {
    #[clap(subcommand)]
    pub command: Surface,
}

/// Top level of the v2 command surface.
///
/// The published surface is grouped by object, not by operation: `vs` and
/// `module-config` each carry `create`, `update`, `delete`, `list`, `get` and
/// `status`, `service` carries the same without `update`, and the real-server
/// operations live under `vs` because they change one virtual service. A flat
/// alias is not offered, so a script cannot silently keep working with an
/// operation that moved.
#[derive(Debug, Clone, Parser)]
pub enum Surface {
    /// Request a create permit or resolve an earlier creation attempt.
    PrepareCreate(PrepareCreateCmd),
    /// Virtual services.
    #[clap(subcommand)]
    Vs(VsSurface),
    /// Services.
    #[clap(subcommand)]
    Service(ServiceSurface),
    /// Module configurations.
    #[clap(subcommand)]
    ModuleConfig(ModuleConfigSurface),
}

/// Operations on one virtual service.
#[derive(Debug, Clone, Parser)]
pub enum VsSurface {
    /// Create a virtual service under a permit.
    Create(CreateVirtualServiceCmd),
    /// Replace the writable block of a virtual service.
    Update(UpdateVirtualServiceCmd),
    /// Retire a virtual service before confirming its removal.
    Retire(TokenNameCmd),
    /// Delete a virtual service.
    Delete(TokenNameCmd),
    /// Page through the virtual services, optionally of one parent.
    List(ListVirtualServicesCmd),
    /// Page through the accepted export of a virtual service.
    Get(ReadCmd),
    /// Report the runtime state of a virtual service.
    Status(VirtualServiceStatusCmd),
    /// Enable or disable reals of a virtual service.
    SetRealState(StateCmd),
    /// Grow the session capacity of a virtual service.
    ResizeSessions(ResizeSessionsCmd),
    /// Page through the logical sessions of a virtual service.
    ListSessions(SessionsCmd),
}

/// Operations on one service.
#[derive(Debug, Clone, Parser)]
pub enum ServiceSurface {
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
    PrepareCreate(PrepareCreateCmd),
    CreateVirtualService(CreateVirtualServiceCmd),
    UpdateVirtualService(UpdateVirtualServiceCmd),
    RetireVirtualService(TokenNameCmd),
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
    ListServices(ListCmd),
    GetService(ReadCmd),
    GetServiceStatus(ServiceStatusCmd),
}

impl Surface {
    /// The action name used in status messages and permission records.
    pub fn action_name(&self) -> &'static str {
        match self {
            Self::PrepareCreate(..) => "prepare-create",
            Self::Vs(cmd) => cmd.action(),
            Self::Service(cmd) => cmd.action(),
            Self::ModuleConfig(cmd) => cmd.action(),
        }
    }

    fn operation(self) -> Operation {
        match self {
            Self::PrepareCreate(cmd) => Operation::PrepareCreate(cmd),
            Self::Vs(cmd) => match cmd {
                VsSurface::Create(cmd) => Operation::CreateVirtualService(cmd),
                VsSurface::Update(cmd) => Operation::UpdateVirtualService(cmd),
                VsSurface::Retire(cmd) => Operation::RetireVirtualService(cmd),
                VsSurface::Delete(cmd) => Operation::DeleteVirtualService(cmd),
                VsSurface::List(cmd) => Operation::ListVirtualServices(cmd),
                VsSurface::Get(cmd) => Operation::GetVirtualService(cmd),
                VsSurface::Status(cmd) => Operation::GetVirtualServiceStatus(cmd),
                VsSurface::SetRealState(cmd) => Operation::UpdateRealServerState(cmd),
                VsSurface::ResizeSessions(cmd) => Operation::ResizeVirtualServiceSessions(cmd),
                VsSurface::ListSessions(cmd) => Operation::ListSessions(cmd),
            },
            Self::Service(cmd) => match cmd {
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
            Self::Retire(..) => "retire-virtual-service",
            Self::Delete(..) => "delete-virtual-service",
            Self::List(..) => "list-virtual-services",
            Self::Get(..) => "get-virtual-service",
            Self::Status(..) => "get-virtual-service-status",
            Self::SetRealState(..) => "update-real-server-state",
            Self::ResizeSessions(..) => "resize-virtual-service-sessions",
            Self::ListSessions(..) => "list-sessions",
        }
    }
}

impl ServiceSurface {
    fn action(&self) -> &'static str {
        match self {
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

impl From<KindArg> for fb::Kind {
    fn from(value: KindArg) -> Self {
        match value {
            KindArg::Service => Self::Service,
            KindArg::VirtualService => Self::VirtualService,
            KindArg::ModuleConfig => Self::ModuleConfig,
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
    #[arg(long, short = 'n')]
    pub name: String,
    /// YAML document with the writable block of the service.
    #[arg(long, value_name = "PATH")]
    pub file: std::path::PathBuf,
    /// Permit issued by `prepare-create`, base64 encoded.
    #[arg(long)]
    pub permit: String,
    /// Initial session capacity; omit to let the profile decide.
    #[arg(long)]
    pub initial_session_slots: Option<u32>,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateVirtualServiceCmd {
    /// Virtual service name.
    #[arg(long, short = 'n')]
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
    #[arg(long, short = 'n')]
    pub name: String,
    /// Accepted token of the version being deleted, base64 encoded.
    #[arg(long)]
    pub expected_token: String,
}

#[derive(Debug, Clone, Parser)]
pub struct ListVirtualServicesCmd {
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
    #[arg(long, short = 'n')]
    pub name: String,
    /// Limit the assembled export to this many bytes.
    #[arg(long, default_value_t = DEFAULT_EXPORT_BYTES, value_parser = clap::value_parser!(u32).range(1..))]
    pub config_max_export_bytes: u32,
}

#[derive(Debug, Clone, Parser)]
pub struct VirtualServiceStatusCmd {
    /// Virtual service name.
    #[arg(long, short = 'n')]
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
    #[arg(long, short = 'n')]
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
    #[arg(long, short = 'n')]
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
    #[arg(long, short = 'n')]
    pub name: String,
    /// YAML document with the bindings of the configuration.
    #[arg(long, value_name = "PATH")]
    pub file: std::path::PathBuf,
    /// Permit issued by `prepare-create`, base64 encoded.
    #[arg(long)]
    pub permit: String,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateModuleConfigCmd {
    /// Module configuration name.
    #[arg(long, short = 'n')]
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
    #[arg(long, short = 'n')]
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
    #[arg(long, short = 'n')]
    pub name: String,
    /// Accepted token of the version being changed, base64 encoded.
    #[arg(long)]
    pub expected_token: String,
    /// YAML document listing the reals and their requested state.
    #[arg(long, value_name = "PATH")]
    pub file: std::path::PathBuf,
}

#[derive(Debug, Clone, Parser)]
pub struct ServiceStatusCmd {
    /// Service name.
    #[arg(long, short = 'n')]
    pub name: String,
    /// Continuation from a previous run, base64 encoded.
    #[arg(long)]
    pub cursor: Option<String>,
    /// Page size; 0 selects the server default.
    #[arg(long, default_value_t = 0)]
    pub limit: u32,
}

mod collection {
    use std::collections::BTreeMap;

    use serde::{Deserialize, Deserializer, Serialize, Serializer, de::Error};

    pub fn deserialize<'de, D, T>(deserializer: D) -> Result<Vec<T>, D::Error>
    where
        D: Deserializer<'de>,
        T: Deserialize<'de>,
    {
        let mut fields = BTreeMap::<String, Vec<T>>::deserialize(deserializer)?;
        let members = fields.remove("members").unwrap_or_default();
        if !fields.is_empty() {
            return Err(D::Error::custom("expected only members"));
        }
        Ok(members)
    }

    pub fn serialize<S, T>(items: &[T], serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
        T: Serialize,
    {
        BTreeMap::from([("members", items)]).serialize(serializer)
    }
}

/// Writable block of a virtual service, without its name.
#[derive(Debug, serde::Deserialize, serde::Serialize)]
pub struct VirtualServiceDocument {
    pub key: VirtualServiceKeyDocument,
    pub parent: ObjectRefDocument,
    #[serde(with = "collection")]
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
    pub initial_admin_enabled: Option<bool>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub assignment_id: String,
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

#[derive(Debug, serde::Deserialize, serde::Serialize)]
pub struct ServiceBindingDocument {
    pub service: ObjectRefDocument,
    #[serde(deserialize_with = "crate::deserialize_required_string")]
    pub membership_revision: String,
}

/// Writable block of a module configuration, without its name.
#[derive(Debug, serde::Deserialize, serde::Serialize)]
pub struct ModuleConfigDocument {
    #[serde(with = "collection")]
    pub services: Vec<ServiceBindingDocument>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub excluded_vips: Vec<IpAddr>,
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

/// A virtual service inventory is either unfiltered or pinned to one parent.
#[derive(Debug, PartialEq)]
struct ParentFilter<'a> {
    name: &'a str,
    incarnation: Vec<u8>,
}

fn parent_filter<'a>(name: Option<&'a str>, incarnation: Option<&str>) -> Result<Option<ParentFilter<'a>>, String> {
    match (name, incarnation) {
        (None, None) => Ok(None),
        (Some(name), Some(incarnation)) => {
            name_identity(name, "parent filter")?;
            Ok(Some(ParentFilter {
                name,
                incarnation: request_identity("parent-incarnation", incarnation)?,
            }))
        }
        (Some(_), None) => Err("--parent needs --parent-incarnation".to_owned()),
        (None, Some(_)) => Err("--parent-incarnation needs --parent".to_owned()),
    }
}

/// Decodes one request identity: a value the caller pins must be 1..256 bytes,
/// because no page can carry an empty or oversized identity.
fn request_identity(name: &str, value: &str) -> Result<Vec<u8>, String> {
    let decoded = decode_bytes(name, value)?;
    match decoded.len() {
        0 => Err(format!("--{name} must not be empty")),
        length if length > 256 => Err(format!("--{name} must be at most 256 bytes, not {length}")),
        _ => Ok(decoded),
    }
}

fn address<'a>(builder: &mut FlatBufferBuilder<'a>, value: IpAddr) -> WIPOffset<Vector<'a, u8>> {
    match value {
        IpAddr::V4(address) => builder.create_vector(&address.octets()),
        IpAddr::V6(address) => builder.create_vector(&address.octets()),
    }
}

/// Opaque identities use padded base64 in both JSON and YAML.
pub fn encode_bytes(bytes: &[u8]) -> String {
    BASE64.encode(bytes)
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

/// Decodes an opaque byte string, accepting standard and URL-safe base64.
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

impl RealRefDocument {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> Result<WIPOffset<fb::RealRef<'a>>, String> {
        let destination_address = Some(address(builder, self.destination));
        let key = fb::RealKey::create(builder, &fb::RealKeyArgs { destination_address, port: self.port });
        let incarnation = Some(builder.create_vector(&decode_bytes("incarnation", &self.incarnation)?));
        Ok(fb::RealRef::create(
            builder,
            &fb::RealRefArgs { key: Some(key), incarnation },
        ))
    }
}

fn object_ref<'a>(builder: &mut FlatBufferBuilder<'a>, name: &str, incarnation: &[u8]) -> WIPOffset<fb::ObjectRef<'a>> {
    let args = fb::ObjectRefArgs {
        name: Some(builder.create_string(name)),
        incarnation: Some(builder.create_vector(incarnation)),
    };
    fb::ObjectRef::create(builder, &args)
}

impl ObjectRefDocument {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> Result<WIPOffset<fb::ObjectRef<'a>>, String> {
        Ok(object_ref(
            builder,
            &self.name,
            &decode_bytes("incarnation", &self.incarnation)?,
        ))
    }
}

impl VirtualServiceDocument {
    fn pack<'a>(
        &self,
        builder: &mut FlatBufferBuilder<'a>,
        name: &str,
    ) -> Result<WIPOffset<fb::VirtualService<'a>>, String> {
        let key = fb::VsKeyArgs {
            vip: Some(address(builder, self.key.vip)),
            protocol: self.key.protocol.map(Into::into),
            port: self.key.port,
        };
        let key = Some(fb::VsKey::create(builder, &key));
        let parent = Some(self.parent.pack(builder)?);
        let mut members = Vec::with_capacity(self.reals.len());
        for real in &self.reals {
            let destination_address = Some(address(builder, real.destination));
            let key = fb::RealKey::create(builder, &fb::RealKeyArgs { destination_address, port: real.port });
            let args = fb::RealArgs {
                key: Some(key),
                initial_weight: real.initial_weight,
                initial_admin_enabled: real.initial_admin_enabled,
                assignment_id: Some(builder.create_vector(&decode_bytes("assignment_id", &real.assignment_id)?)),
                metadata: real.metadata.as_deref().map(|value| builder.create_string(value)),
            };
            members.push(fb::Real::create(builder, &args));
        }
        let members = Some(builder.create_vector(&members));
        let reals = Some(fb::RealList::create(builder, &fb::RealListArgs { members }));
        let timeouts = &self.session_timeouts;
        let session_timeouts = Some(fb::SessionTimeouts::create(
            builder,
            &fb::SessionTimeoutsArgs {
                tcp: timeouts.tcp,
                tcp_established: timeouts.tcp_established,
                tcp_syn: timeouts.tcp_syn,
                tcp_time_wait: timeouts.tcp_time_wait,
                udp: timeouts.udp,
                other: timeouts.other,
            },
        ));
        let source_template_ipv6 = self.source_template_ipv6.as_ref().map(|template| {
            let args = fb::Ipv6SourceTemplateArgs {
                address: Some(address(builder, template.address)),
                prefix_length: template.prefix_length,
            };
            fb::Ipv6SourceTemplate::create(builder, &args)
        });
        let args = fb::VirtualServiceArgs {
            name: Some(builder.create_string(name)),
            key,
            parent,
            reals,
            scheduler: self.scheduler.map(Into::into),
            ops: self.ops,
            wlc_power: self.wlc_power,
            session_timeouts,
            source_base_ipv4: self.source_base_ipv4.map(|value| address(builder, value)),
            source_base_ipv6: self.source_base_ipv6.map(|value| address(builder, value)),
            source_override_ipv4: self.source_override_ipv4.map(|value| address(builder, value)),
            source_template_ipv6,
            encapsulation: self.encapsulation.map(Into::into),
            metadata: self.metadata.as_deref().map(|value| builder.create_string(value)),
            max_session_slots: self.max_session_slots,
            retiring: false,
        };
        Ok(fb::VirtualService::create(builder, &args))
    }
}

impl ModuleConfigDocument {
    fn pack<'a>(
        &self,
        builder: &mut FlatBufferBuilder<'a>,
        name: &str,
    ) -> Result<WIPOffset<fb::ModuleConfig<'a>>, String> {
        let mut members = Vec::new();
        for link in &self.services {
            let args = fb::ServiceBindingArgs {
                service: Some(link.service.pack(builder)?),
                membership_revision: Some(
                    builder.create_vector(&decode_bytes("membership_revision", &link.membership_revision)?),
                ),
            };
            members.push(fb::ServiceBinding::create(builder, &args));
        }
        let members = Some(builder.create_vector(&members));
        let mut excluded = Vec::new();
        for ip in &self.excluded_vips {
            let args = fb::VipArgs { address: Some(address(builder, *ip)) };
            excluded.push(fb::Vip::create(builder, &args));
        }
        let args = fb::ModuleConfigArgs {
            name: Some(builder.create_string(name)),
            services: Some(fb::ServiceList::create(builder, &fb::ServiceListArgs { members })),
            confirmed: None,
            excluded_vips: Some(builder.create_vector(&excluded)),
            metadata: self.metadata.as_deref().map(|value| builder.create_string(value)),
        };
        Ok(fb::ModuleConfig::create(builder, &args))
    }
}

/// The first page pins the identity and size until assembly finishes.
struct SnapshotChain {
    max_bytes: u64,
    accepted: Option<(Vec<u8>, Vec<u8>)>,
    total_bytes: u64,
    bytes: Vec<u8>,
    next_cursor: Vec<u8>,
    pages: u32,
}

const SNAPSHOT_VERSION: u32 = 2;
const MIN_SNAPSHOT_PAYLOAD: u64 = 4096 - 256;
const MAX_CURSOR_BYTES: usize = 1024;
const DEFAULT_EXPORT_BYTES: u32 = 4 << 20;

impl SnapshotChain {
    fn with_limit(max_bytes: u32) -> Self {
        Self {
            max_bytes: max_bytes.into(),
            accepted: None,
            total_bytes: 0,
            bytes: Vec::new(),
            next_cursor: Vec::new(),
            pages: 0,
        }
    }

    /// Retains only the bytes and identities needed after the response drops.
    fn push(&mut self, page: fb::SnapshotPage<'_>) -> Result<bool, String> {
        if self.pages != 0 && self.next_cursor.is_empty() {
            return Err("snapshot is already complete".to_owned());
        }
        let accepted = page.accepted().ok_or("a snapshot page has no accepted identity")?;
        let incarnation = bytes(accepted.incarnation());
        let token = bytes(accepted.token());
        page_identity("accepted incarnation", incarnation, "snapshot")?;
        page_identity("accepted token", token, "snapshot")?;
        if page.encoding_version() != SNAPSHOT_VERSION {
            return Err(format!(
                "snapshot encoding version {} is not supported",
                page.encoding_version()
            ));
        }
        let total = page.total_bytes();
        if total > self.max_bytes {
            return Err(format!(
                "snapshot declares {total} bytes, above the {} this client assembles",
                self.max_bytes
            ));
        }
        if let Some((first_incarnation, first_token)) = &self.accepted {
            if incarnation != first_incarnation || token != first_token {
                return Err("snapshot accepted identity changed between pages".to_owned());
            }
            if total != self.total_bytes {
                return Err("snapshot total changed between pages".to_owned());
            }
        }
        let offset = page.offset();
        let chunk = bytes(page.chunk());
        let cursor = bytes(page.next_cursor());
        if offset != self.bytes.len() as u64 {
            return Err(format!(
                "snapshot page starts at offset {offset}, expected {}",
                self.bytes.len()
            ));
        }
        let end = offset
            .checked_add(chunk.len() as u64)
            .ok_or("snapshot page offset overflows")?;
        if end > total {
            return Err(format!("snapshot page ends at {end}, past the declared {total} bytes"));
        }
        if page.complete() != (end == total) || page.complete() != cursor.is_empty() {
            return Err("inconsistent snapshot completion or cursor".to_owned());
        }
        if !page.complete() && chunk.is_empty() {
            return Err("an incomplete snapshot page has no progress".to_owned());
        }
        if cursor.len() > MAX_CURSOR_BYTES {
            return Err("snapshot continuation exceeds 1024 bytes".to_owned());
        }
        let max_pages = 65_536.max(self.max_bytes.div_ceil(MIN_SNAPSHOT_PAYLOAD));
        if u64::from(self.pages) >= max_pages {
            return Err(format!("snapshot exceeded {max_pages} pages before completing"));
        }
        if self.accepted.is_none() {
            self.accepted = Some((incarnation.to_vec(), token.to_vec()));
            self.total_bytes = total;
        }
        self.pages += 1;
        self.bytes.extend_from_slice(chunk);
        self.next_cursor.clear();
        self.next_cursor.extend_from_slice(cursor);
        Ok(!page.complete())
    }

    /// The assembled buffer has a separate root from its page envelopes.
    fn finish(&self) -> Result<(AcceptedIdentity, fb::Snapshot<'_>), String> {
        let (incarnation, token) = self.accepted.as_ref().ok_or("missing snapshot")?;
        if !self.next_cursor.is_empty() {
            return Err("incomplete snapshot".to_owned());
        }
        let snapshot = fb::root_as_snapshot(&self.bytes).map_err(|err| format!("invalid snapshot: {err}"))?;
        let accepted = AcceptedIdentity {
            incarnation: encode_bytes(incarnation),
            token: encode_bytes(token),
        };
        Ok((accepted, snapshot))
    }
}

/// The accepted version a descriptor was read from.
#[derive(Debug, serde::Serialize)]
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
    confirmed: &'a [ObjectRefDocument],
}

#[derive(serde::Serialize)]
struct ServiceDescriptor<'a> {
    policy_mode: &'static str,
    source: &'a str,
    key: &'a str,
    revision: Option<&'a str>,
    policy_token: &'a str,
    name: &'a str,
    accepted: &'a AcceptedIdentity,
}

/// Renders a host address as text, as the contract requires for YAML and
/// tables; a value that is not 4 or 16 bytes falls back to base64 so a
/// diagnostic row still shows the bytes it was given.
fn address_text(bytes: &[u8]) -> String {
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
fn real_states(export: fb::VsExport<'_>) -> Result<Vec<RealState>, String> {
    let states = export.real_state().unwrap_or_default();
    let mut result = Vec::with_capacity(states.len());
    let mut previous: Option<RealIdentity<'_>> = None;
    for state in states.iter() {
        let reference = state.real();
        let key = reference.key().ok_or("an accepted real state has no real key")?;
        let destination = bytes(key.destination_address());
        let incarnation = bytes(reference.incarnation());
        address_identity(destination, "an accepted real state", "address")?;
        export_identity("real incarnation", incarnation)?;
        if key.port().is_some_and(|port| port > u16::MAX.into()) {
            return Err("an accepted real state carries a port outside 0..65535".to_owned());
        }
        let current = (destination, key.port(), incarnation);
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
        result.push(RealState {
            destination: address_text(destination),
            port: key.port(),
            incarnation: encode_bytes(incarnation),
            configured_weight: state.configured_weight(),
            admin_enabled: state.admin_enabled(),
        });
    }
    Ok(result)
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

impl From<TransportDocument> for fb::Transport {
    fn from(value: TransportDocument) -> Self {
        match value {
            TransportDocument::Tcp => Self::Tcp,
            TransportDocument::Udp => Self::Udp,
        }
    }
}

impl TryFrom<i32> for TransportDocument {
    type Error = String;

    fn try_from(value: i32) -> Result<Self, String> {
        match fb::Transport(value) {
            fb::Transport::Tcp => Ok(Self::Tcp),
            fb::Transport::Udp => Ok(Self::Udp),
            _ => Err(format!("invalid transport {value}")),
        }
    }
}

impl From<SchedulerDocument> for fb::Scheduler {
    fn from(value: SchedulerDocument) -> Self {
        match value {
            SchedulerDocument::Wrr => Self::Wrr,
            SchedulerDocument::Hash => Self::Hash,
            SchedulerDocument::Wlc => Self::Wlc,
        }
    }
}

impl TryFrom<i32> for SchedulerDocument {
    type Error = String;

    fn try_from(value: i32) -> Result<Self, String> {
        match fb::Scheduler(value) {
            fb::Scheduler::Wrr => Ok(Self::Wrr),
            fb::Scheduler::Hash => Ok(Self::Hash),
            fb::Scheduler::Wlc => Ok(Self::Wlc),
            _ => Err(format!("invalid scheduler {value}")),
        }
    }
}

impl From<EncapsulationDocument> for fb::Encapsulation {
    fn from(value: EncapsulationDocument) -> Self {
        match value {
            EncapsulationDocument::Ipip => Self::Ipip,
            EncapsulationDocument::Gre => Self::Gre,
        }
    }
}

impl TryFrom<i32> for EncapsulationDocument {
    type Error = String;

    fn try_from(value: i32) -> Result<Self, String> {
        match fb::Encapsulation(value) {
            fb::Encapsulation::Ipip => Ok(Self::Ipip),
            fb::Encapsulation::Gre => Ok(Self::Gre),
            _ => Err(format!("invalid encapsulation {value}")),
        }
    }
}

impl VirtualServiceDocument {
    /// Rebuilds the writable block from an accepted export.
    fn from_message(vs: fb::VirtualService<'_>) -> Result<Self, String> {
        let key = vs.key().ok_or("the accepted virtual service has no key")?;
        let parent = vs.parent().ok_or("the accepted virtual service has no parent")?;
        let reals = vs.reals().ok_or("the accepted virtual service has no reals")?;
        let timeouts = vs.session_timeouts();
        // The export re-emits a write document, so a value the writer could
        // never send must not read back: the identities a status page checks
        // are the same ones here (F28).
        name_identity(parent.name().unwrap_or_default(), "accepted parent")?;
        export_identity("parent incarnation", bytes(parent.incarnation()))?;

        Ok(Self {
            key: VirtualServiceKeyDocument {
                vip: ip_address("key.vip", bytes(key.vip()))?,
                protocol: key
                    .protocol()
                    .map(|value| TransportDocument::try_from(value.0))
                    .transpose()?,
                port: key.port(),
            },
            parent: ObjectRefDocument {
                name: parent.name().unwrap_or_default().to_owned(),
                incarnation: encode_bytes(bytes(parent.incarnation())),
            },
            reals: reals
                .members()
                .unwrap_or_default()
                .iter()
                .map(|real| {
                    let key = real.key().ok_or("an accepted real has no key")?;
                    address_identity(bytes(key.destination_address()), "an accepted real", "address")?;
                    if key.port().is_some_and(|port| port > u16::MAX.into()) {
                        return Err("an accepted real carries a port outside 0..65535".to_owned());
                    }
                    Ok(RealDocument {
                        destination: ip_address("real.destination_address", bytes(key.destination_address()))?,
                        port: key.port(),
                        initial_weight: real.initial_weight(),
                        initial_admin_enabled: real.initial_admin_enabled(),
                        assignment_id: encode_bytes(bytes(real.assignment_id())),
                        metadata: real.metadata().map(str::to_owned),
                    })
                })
                .collect::<Result<_, String>>()?,
            scheduler: vs
                .scheduler()
                .map(|value| SchedulerDocument::try_from(value.0))
                .transpose()?,
            ops: vs.ops(),
            wlc_power: vs.wlc_power(),
            session_timeouts: TimeoutsDocument {
                tcp: timeouts.and_then(|timeouts| timeouts.tcp()),
                tcp_established: timeouts.and_then(|timeouts| timeouts.tcp_established()),
                tcp_syn: timeouts.and_then(|timeouts| timeouts.tcp_syn()),
                tcp_time_wait: timeouts.and_then(|timeouts| timeouts.tcp_time_wait()),
                udp: timeouts.and_then(|timeouts| timeouts.udp()),
                other: timeouts.and_then(|timeouts| timeouts.other()),
            },
            source_base_ipv4: vs
                .source_base_ipv4()
                .map(|address| ipv4_address("source_base_ipv4", address.bytes()))
                .transpose()?,
            source_base_ipv6: vs
                .source_base_ipv6()
                .map(|address| ipv6_address("source_base_ipv6", address.bytes()))
                .transpose()?,
            source_override_ipv4: vs
                .source_override_ipv4()
                .map(|address| ipv4_address("source_override_ipv4", address.bytes()))
                .transpose()?,
            source_template_ipv6: vs
                .source_template_ipv6()
                .map(|template| -> Result<TemplateDocument, String> {
                    Ok(TemplateDocument {
                        address: ipv6_address("source_template_ipv6.address", bytes(template.address()))?,
                        prefix_length: template.prefix_length(),
                    })
                })
                .transpose()?,
            encapsulation: vs
                .encapsulation()
                .map(|value| EncapsulationDocument::try_from(value.0))
                .transpose()?,
            metadata: vs.metadata().map(str::to_owned),
            max_session_slots: vs.max_session_slots(),
        })
    }
}

impl ModuleConfigDocument {
    /// Rebuilds the writable block from an accepted export.
    fn from_message(config: fb::ModuleConfig<'_>) -> Result<Self, String> {
        let services = config.services().ok_or("missing services")?;
        Ok(Self {
            services: services
                .members()
                .unwrap_or_default()
                .iter()
                .map(|link| {
                    let member = link.service().ok_or("missing service")?;
                    let name = member.name().unwrap_or_default();
                    name_identity(name, "accepted binding")?;
                    let incarnation = bytes(member.incarnation());
                    export_identity("binding incarnation", incarnation)?;
                    let revision = bytes(link.membership_revision());
                    export_identity("membership_revision", revision)?;
                    Ok(ServiceBindingDocument {
                        service: ObjectRefDocument {
                            name: name.to_owned(),
                            incarnation: encode_bytes(incarnation),
                        },
                        membership_revision: encode_bytes(revision),
                    })
                })
                .collect::<Result<_, String>>()?,
            excluded_vips: config
                .excluded_vips()
                .unwrap_or_default()
                .iter()
                .map(|ip| {
                    address_text(bytes(ip.address()))
                        .parse()
                        .map_err(|_| "invalid excluded vip")
                })
                .collect::<Result<_, _>>()?,
            metadata: config.metadata().map(str::to_owned),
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

/// Flattens a value interpolated into a comment line.
///
/// The human render promises that stdout is still one YAML document, and a
/// line break inside a comment would end the comment and break that promise.
fn comment_text(value: &str) -> String {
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

fn read_document<T: serde::de::DeserializeOwned>(path: &std::path::Path) -> Result<T, String> {
    let content = std::fs::read_to_string(path).map_err(|err| format!("{}: {err}", path.display()))?;
    // A write input is strict: a field the writable block does not carry —
    // an observation such as `actual_slots`, or a misspelt name — is an error,
    // not something to drop, because dropping it would accept a document that
    // means something other than what was written.
    document::parse::<T>(&content, true)
        .map(|(document, _)| document)
        .map_err(|err| format!("{}: {err}", path.display()))
}

async fn connect(
    connection: &ConnectionArgs,
    action: &'static str,
) -> Result<Service<L3bServiceClient<LayeredChannel>>, Error> {
    Service::connect_for(connection, action, SERVICE_NAME, |channel| {
        L3bServiceClient::new(channel)
            .max_decoding_message_size(256 * 1024 * 1024)
            .send_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Gzip)
    })
    .await
}

fn list_virtual_services_request<'a>(
    builder: &mut FlatBufferBuilder<'a>,
    cmd: &ListVirtualServicesCmd,
    parent: Option<&ParentFilter<'_>>,
) -> Result<WIPOffset<fb::ListVirtualServicesRequest<'a>>, String> {
    let args = fb::ListVirtualServicesRequestArgs {
        cursor: Some(builder.create_vector(&cursor(&cmd.cursor)?)),
        limit: cmd.limit,
        parent: parent.map(|filter| object_ref(builder, filter.name, &filter.incarnation)),
    };
    Ok(fb::ListVirtualServicesRequest::create(builder, &args))
}

fn virtual_service_status_request<'a>(
    builder: &mut FlatBufferBuilder<'a>,
    cmd: &VirtualServiceStatusCmd,
    incarnation: Option<&[u8]>,
) -> Result<WIPOffset<fb::GetVirtualServiceStatusRequest<'a>>, String> {
    request_name("name", &cmd.name)?;
    let args = fb::GetVirtualServiceStatusRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        cursor: Some(builder.create_vector(&cursor(&cmd.cursor)?)),
        limit: cmd.limit,
        incarnation: incarnation.map(|value| builder.create_vector(value)),
    };
    Ok(fb::GetVirtualServiceStatusRequest::create(builder, &args))
}

fn sessions_request<'a>(
    builder: &mut FlatBufferBuilder<'a>,
    cmd: &SessionsCmd,
) -> Result<WIPOffset<fb::ListSessionsRequest<'a>>, String> {
    request_name("name", &cmd.name)?;
    let args = fb::ListSessionsRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        cursor: Some(builder.create_vector(&cursor(&cmd.cursor)?)),
        limit: cmd.limit,
    };
    Ok(fb::ListSessionsRequest::create(builder, &args))
}

fn service_status_request<'a>(
    builder: &mut FlatBufferBuilder<'a>,
    cmd: &ServiceStatusCmd,
) -> Result<WIPOffset<fb::GetServiceStatusRequest<'a>>, String> {
    request_name("name", &cmd.name)?;
    let args = fb::GetServiceStatusRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        cursor: Some(builder.create_vector(&cursor(&cmd.cursor)?)),
        limit: cmd.limit,
    };
    Ok(fb::GetServiceStatusRequest::create(builder, &args))
}

fn module_config_status_request<'a>(
    builder: &mut FlatBufferBuilder<'a>,
    cmd: &ModuleConfigStatusCmd,
) -> Result<WIPOffset<fb::GetModuleConfigStatusRequest<'a>>, String> {
    request_name("name", &cmd.name)?;
    let args = fb::GetModuleConfigStatusRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        cursor: Some(builder.create_vector(&cursor(&cmd.cursor)?)),
        limit: cmd.limit,
    };
    Ok(fb::GetModuleConfigStatusRequest::create(builder, &args))
}

fn list_services_request<'a>(
    builder: &mut FlatBufferBuilder<'a>,
    cmd: &ListCmd,
) -> Result<WIPOffset<fb::ListServicesRequest<'a>>, String> {
    let args = fb::ListServicesRequestArgs {
        cursor: Some(builder.create_vector(&cursor(&cmd.cursor)?)),
        limit: cmd.limit,
    };
    Ok(fb::ListServicesRequest::create(builder, &args))
}

fn list_module_configs_request<'a>(
    builder: &mut FlatBufferBuilder<'a>,
    cmd: &ListCmd,
) -> Result<WIPOffset<fb::ListModuleConfigsRequest<'a>>, String> {
    let args = fb::ListModuleConfigsRequestArgs {
        cursor: Some(builder.create_vector(&cursor(&cmd.cursor)?)),
        limit: cmd.limit,
    };
    Ok(fb::ListModuleConfigsRequest::create(builder, &args))
}

/// Runs one v2 command.
pub async fn run(connection: &ConnectionArgs, cmd: V2Cmd) -> Result<(), Error> {
    let action = cmd.command.action_name();
    let connect = connect(connection, action);
    let invalid = |message: String| {
        let label = ync::client::resolve_label(connection, action).unwrap_or_default();
        Error::invalid_argument(action, label, message)
    };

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
            let mut builder = FlatBufferBuilder::new();
            let args = fb::PrepareCreateRequestArgs {
                kind: Some(cmd.kind.into()),
                name: Some(builder.create_string(&cmd.name)),
                resolve_incarnation: planned.as_deref().map(|value| builder.create_vector(value)),
            };
            let root = fb::PrepareCreateRequest::create(&mut builder, &args);
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.prepare_create(request).await
                })
                .await?;
            let response = response.root();
            if let Some(planned) = planned {
                if bytes(response.resolved_incarnation()) != planned
                    || response.current_incarnation().is_some_and(|id| id.len() != 32)
                    || !bytes(response.permit()).is_empty()
                    || !bytes(response.planned_incarnation()).is_empty()
                    || response.valid_for_ms() != 0
                {
                    return Err(service.invalid(action, "invalid creation resolution"));
                }
                let resolution = Resolution {
                    resolved_incarnation: encode_bytes(&planned),
                    current_incarnation: response.current_incarnation().map(|value| encode_bytes(value.bytes())),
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
                if !(1..=256).contains(&bytes(response.permit()).len())
                    || response.valid_for_ms() == 0
                    || bytes(response.planned_incarnation()).len() != 32
                    || !bytes(response.resolved_incarnation()).is_empty()
                    || response.current_incarnation().is_some()
                {
                    return Err(service.invalid(action, "invalid create permit response"));
                }
                let grant = Permit {
                    permit: encode_bytes(bytes(response.permit())),
                    valid_for_ms: response.valid_for_ms(),
                    planned_incarnation: encode_bytes(bytes(response.planned_incarnation())),
                };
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
            let mut builder = FlatBufferBuilder::new();
            let args = fb::CreateVirtualServiceRequestArgs {
                vs: Some(document.pack(&mut builder, &cmd.name).map_err(invalid)?),
                permit: Some(builder.create_vector(&decode_bytes("permit", &cmd.permit).map_err(invalid)?)),
                initial_session_slots: cmd.initial_session_slots,
            };
            let root = fb::CreateVirtualServiceRequest::create(&mut builder, &args);
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.create_virtual_service(request).await
                })
                .await?;
            accepted(action, response.root().accepted()).map_err(service.status(action))?;
        }
        Operation::UpdateVirtualService(cmd) => {
            let document = read_document::<VirtualServiceDocument>(&cmd.file).map_err(invalid)?;
            let mut builder = FlatBufferBuilder::new();
            let args = fb::UpdateVirtualServiceRequestArgs {
                vs: Some(document.pack(&mut builder, &cmd.name).map_err(invalid)?),
                expected_token: Some(
                    builder.create_vector(&decode_bytes("expected_token", &cmd.expected_token).map_err(invalid)?),
                ),
            };
            let root = fb::UpdateVirtualServiceRequest::create(&mut builder, &args);
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.update_virtual_service(request).await
                })
                .await?;
            accepted(action, response.root().accepted()).map_err(service.status(action))?;
        }
        Operation::RetireVirtualService(cmd) => {
            let mut builder = FlatBufferBuilder::new();
            let args = fb::RetireVirtualServiceRequestArgs {
                name: Some(builder.create_string(&cmd.name)),
                expected_token: Some(
                    builder.create_vector(&decode_bytes("expected_token", &cmd.expected_token).map_err(invalid)?),
                ),
            };
            let root = fb::RetireVirtualServiceRequest::create(&mut builder, &args);
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.retire_virtual_service(request).await
                })
                .await?;
            accepted(action, response.root().accepted()).map_err(service.status(action))?;
        }
        Operation::DeleteVirtualService(cmd) => {
            let mut builder = FlatBufferBuilder::new();
            let args = fb::DeleteVirtualServiceRequestArgs {
                name: Some(builder.create_string(&cmd.name)),
                expected_token: Some(
                    builder.create_vector(&decode_bytes("expected_token", &cmd.expected_token).map_err(invalid)?),
                ),
            };
            let root = fb::DeleteVirtualServiceRequest::create(&mut builder, &args);
            let mut service = connect.await?;
            service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.delete_virtual_service(request).await
                })
                .await?;
            output::success(action, format_args!("Deleted virtual service {}.", cmd.name));
        }
        Operation::ListVirtualServices(cmd) => {
            let parent = parent_filter(cmd.parent.as_deref(), cmd.parent_incarnation.as_deref()).map_err(invalid)?;
            let mut builder = FlatBufferBuilder::new();
            let root = list_virtual_services_request(&mut builder, &cmd, parent.as_ref()).map_err(invalid)?;
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.list_virtual_services(request).await
                })
                .await?;

            inventory(response.root().page(), fb::Kind::VirtualService, parent.as_ref())
                .map_err(|err| service.invalid(action, err))?;
        }
        Operation::GetVirtualService(cmd) => {
            let mut service = connect.await?;
            let mut chain = SnapshotChain::with_limit(cmd.config_max_export_bytes);
            loop {
                let mut builder = FlatBufferBuilder::new();
                let args = fb::GetVirtualServiceRequestArgs {
                    name: Some(builder.create_string(&cmd.name)),
                    cursor: Some(builder.create_vector(&chain.next_cursor)),
                };
                let root = fb::GetVirtualServiceRequest::create(&mut builder, &args);
                let response = service
                    .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                        client.get_virtual_service(request).await
                    })
                    .await?;
                let page = response
                    .root()
                    .page()
                    .ok_or_else(|| service.invalid(action, "missing snapshot page"))?;
                if !chain.push(page).map_err(|err| service.invalid(action, err))? {
                    break;
                }
            }
            let (accepted, snapshot) = chain.finish().map_err(|err| service.invalid(action, err))?;
            let export = snapshot
                .body_as_vs_export()
                .ok_or_else(|| service.invalid(action, "unexpected snapshot type"))?;
            let descriptor = export.vs();
            if descriptor.name() != Some(cmd.name.as_str()) {
                return Err(service.invalid(action, "snapshot names another object"));
            }
            let document =
                VirtualServiceDocument::from_message(descriptor).map_err(|err| service.invalid(action, err))?;
            let real_state = real_states(export).map_err(|err| service.invalid(action, err))?;
            let yaml = serde_yaml::to_string(&document)
                .map_err(|err| service.invalid(action, format!("cannot render the descriptor: {err}")))?;

            output::data(
                || VsDescriptor {
                    name: &cmd.name,
                    accepted: &accepted,
                    document: &document,
                    diagnostics: VsDiagnostics {
                        actual_slots: export.actual_slots(),
                        real_state: &real_state,
                    },
                },
                || render_vs(&cmd.name, &accepted, &yaml, export.actual_slots(), &real_state),
            );
        }
        Operation::GetVirtualServiceStatus(cmd) => {
            let incarnation = cmd
                .incarnation
                .as_deref()
                .map(|value| request_identity("incarnation", value))
                .transpose()
                .map_err(invalid)?;
            let mut builder = FlatBufferBuilder::new();
            let root = virtual_service_status_request(&mut builder, &cmd, incarnation.as_deref()).map_err(invalid)?;
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.get_virtual_service_status(request).await
                })
                .await?;

            virtual_service_status(response.root().page(), &cmd.name, incarnation.as_deref())
                .map_err(|err| service.invalid(action, err))?;
        }
        Operation::ResizeVirtualServiceSessions(cmd) => {
            let mut builder = FlatBufferBuilder::new();
            let args = fb::ResizeVirtualServiceSessionsRequestArgs {
                name: Some(builder.create_string(&cmd.name)),
                expected_token: Some(
                    builder.create_vector(&decode_bytes("expected_token", &cmd.expected_token).map_err(invalid)?),
                ),
                new_slots: Some(cmd.new_slots),
            };
            let root = fb::ResizeVirtualServiceSessionsRequest::create(&mut builder, &args);
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.resize_virtual_service_sessions(request).await
                })
                .await?;
            accepted(action, response.root().accepted()).map_err(service.status(action))?;
        }
        Operation::ListSessions(cmd) => {
            let mut builder = FlatBufferBuilder::new();
            let root = sessions_request(&mut builder, &cmd).map_err(invalid)?;
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.list_sessions(request).await
                })
                .await?;

            sessions(response.root().page(), &cmd.name).map_err(|err| service.invalid(action, err))?;
        }
        Operation::CreateModuleConfig(cmd) => {
            let document = read_document::<ModuleConfigDocument>(&cmd.file).map_err(invalid)?;
            let mut builder = FlatBufferBuilder::new();
            let args = fb::CreateModuleConfigRequestArgs {
                config: Some(document.pack(&mut builder, &cmd.name).map_err(invalid)?),
                permit: Some(builder.create_vector(&decode_bytes("permit", &cmd.permit).map_err(invalid)?)),
            };
            let root = fb::CreateModuleConfigRequest::create(&mut builder, &args);
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.create_module_config(request).await
                })
                .await?;
            accepted(action, response.root().accepted()).map_err(service.status(action))?;
        }
        Operation::UpdateModuleConfig(cmd) => {
            let document = read_document::<ModuleConfigDocument>(&cmd.file).map_err(invalid)?;
            let mut builder = FlatBufferBuilder::new();
            let args = fb::UpdateModuleConfigRequestArgs {
                config: Some(document.pack(&mut builder, &cmd.name).map_err(invalid)?),
                expected_token: Some(
                    builder.create_vector(&decode_bytes("expected_token", &cmd.expected_token).map_err(invalid)?),
                ),
                ..Default::default()
            };
            let root = fb::UpdateModuleConfigRequest::create(&mut builder, &args);
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.update_module_config(request).await
                })
                .await?;
            accepted(action, response.root().accepted()).map_err(service.status(action))?;
        }
        Operation::DeleteModuleConfig(cmd) => {
            let mut builder = FlatBufferBuilder::new();
            let args = fb::DeleteModuleConfigRequestArgs {
                name: Some(builder.create_string(&cmd.name)),
                expected_token: Some(
                    builder.create_vector(&decode_bytes("expected_token", &cmd.expected_token).map_err(invalid)?),
                ),
            };
            let root = fb::DeleteModuleConfigRequest::create(&mut builder, &args);
            let mut service = connect.await?;
            service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.delete_module_config(request).await
                })
                .await?;
            output::success(action, format_args!("Deleted module configuration {}.", cmd.name));
        }
        Operation::ListModuleConfigs(cmd) => {
            let mut builder = FlatBufferBuilder::new();
            let root = list_module_configs_request(&mut builder, &cmd).map_err(invalid)?;
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.list_module_configs(request).await
                })
                .await?;

            inventory(response.root().page(), fb::Kind::ModuleConfig, None)
                .map_err(|err| service.invalid(action, err))?;
        }
        Operation::GetModuleConfig(cmd) => {
            let mut service = connect.await?;
            let mut chain = SnapshotChain::with_limit(cmd.config_max_export_bytes);
            loop {
                let mut builder = FlatBufferBuilder::new();
                let args = fb::GetModuleConfigRequestArgs {
                    name: Some(builder.create_string(&cmd.name)),
                    cursor: Some(builder.create_vector(&chain.next_cursor)),
                };
                let root = fb::GetModuleConfigRequest::create(&mut builder, &args);
                let response = service
                    .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                        client.get_module_config(request).await
                    })
                    .await?;
                let page = response
                    .root()
                    .page()
                    .ok_or_else(|| service.invalid(action, "missing snapshot page"))?;
                if !chain.push(page).map_err(|err| service.invalid(action, err))? {
                    break;
                }
            }
            let (accepted, snapshot) = chain.finish().map_err(|err| service.invalid(action, err))?;
            let export = snapshot
                .body_as_module_config_export()
                .ok_or_else(|| service.invalid(action, "unexpected snapshot type"))?;
            let descriptor = export.config();
            if descriptor.name() != Some(cmd.name.as_str()) {
                return Err(service.invalid(action, "snapshot names another object"));
            }
            let document =
                ModuleConfigDocument::from_message(descriptor).map_err(|err| service.invalid(action, err))?;
            let yaml = serde_yaml::to_string(&document)
                .map_err(|err| service.invalid(action, format!("cannot render the descriptor: {err}")))?;

            let confirmed = descriptor
                .confirmed()
                .ok_or_else(|| service.invalid(action, "missing confirmed membership"))?
                .members()
                .unwrap_or_default()
                .iter()
                .map(|member| {
                    let name = member.name().unwrap_or_default();
                    name_identity(name, "confirmed member")?;
                    let incarnation = bytes(member.incarnation());
                    export_identity("confirmed incarnation", incarnation)?;
                    Ok(ObjectRefDocument {
                        name: name.to_owned(),
                        incarnation: encode_bytes(incarnation),
                    })
                })
                .collect::<Result<Vec<_>, String>>()
                .map_err(|err| service.invalid(action, err))?;
            output::data(
                || ModuleConfigDescriptor {
                    name: &cmd.name,
                    accepted: &accepted,
                    document: &document,
                    confirmed: &confirmed,
                },
                || {
                    render_module_config(&cmd.name, &accepted, &yaml);
                    for member in &confirmed {
                        println!("# confirmed {} {}", member.name, member.incarnation);
                    }
                },
            );
        }
        Operation::GetModuleConfigStatus(cmd) => {
            let mut builder = FlatBufferBuilder::new();
            let root = module_config_status_request(&mut builder, &cmd).map_err(invalid)?;
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.get_module_config_status(request).await
                })
                .await?;

            publication_status(response.root().page(), &cmd.name).map_err(|err| service.invalid(action, err))?;
        }
        Operation::UpdateRealServerState(cmd) => {
            let document = read_document::<StateTargetsDocument>(&cmd.file).map_err(invalid)?;
            let mut builder = FlatBufferBuilder::new();
            let mut targets = Vec::with_capacity(document.targets.len());
            for target in document.targets {
                let args = fb::SetStateArgs {
                    real: Some(target.real.pack(&mut builder).map_err(invalid)?),
                    enabled: Some(target.enabled),
                };
                targets.push(fb::SetState::create(&mut builder, &args));
            }
            let args = fb::UpdateRealServerStateRequestArgs {
                name: Some(builder.create_string(&cmd.name)),
                expected_token: Some(
                    builder.create_vector(&decode_bytes("expected_token", &cmd.expected_token).map_err(invalid)?),
                ),
                targets: Some(builder.create_vector(&targets)),
            };
            let root = fb::UpdateRealServerStateRequest::create(&mut builder, &args);
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.update_real_server_state(request).await
                })
                .await?;
            accepted(action, response.root().accepted()).map_err(service.status(action))?;
        }
        Operation::ListServices(cmd) => {
            let mut builder = FlatBufferBuilder::new();
            let root = list_services_request(&mut builder, &cmd).map_err(invalid)?;
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.list_services(request).await
                })
                .await?;

            inventory(response.root().page(), fb::Kind::Service, None).map_err(|err| service.invalid(action, err))?;
        }
        Operation::GetService(cmd) => {
            let mut service = connect.await?;
            let mut chain = SnapshotChain::with_limit(cmd.config_max_export_bytes);
            loop {
                let mut builder = FlatBufferBuilder::new();
                let args = fb::GetServiceRequestArgs {
                    name: Some(builder.create_string(&cmd.name)),
                    cursor: Some(builder.create_vector(&chain.next_cursor)),
                };
                let root = fb::GetServiceRequest::create(&mut builder, &args);
                let response = service
                    .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                        client.get_service(request).await
                    })
                    .await?;
                let page = response
                    .root()
                    .page()
                    .ok_or_else(|| service.invalid(action, "missing snapshot page"))?;
                if !chain.push(page).map_err(|err| service.invalid(action, err))? {
                    break;
                }
            }
            let (accepted, snapshot) = chain.finish().map_err(|err| service.invalid(action, err))?;
            let export = snapshot
                .body_as_service_export()
                .ok_or_else(|| service.invalid(action, "unexpected snapshot type"))?;
            if export.name() != cmd.name {
                return Err(service.invalid(action, "snapshot names another service"));
            }
            let reference = export
                .policy_ref()
                .ok_or_else(|| service.invalid(action, "missing policy ref"))?;
            let source = reference.source().unwrap_or_default();
            let key = reference.key().unwrap_or_default();
            name_identity(source, "policy source").map_err(|err| service.invalid(action, err))?;
            let policy_token = encode_bytes(bytes(export.policy_token()));
            let revision = export.policy().and_then(|p| p.revision());
            if key.is_empty()
                || key.len() > 255
                || key.trim() != key
                || key.contains(['\0', '\n', '\r'])
                || export.policy().is_some() == policy_token.is_empty()
                || export.policy().is_some_and(|p| {
                    p.policy_ref()
                        .is_none_or(|r| r.key() != reference.key() || r.source() != reference.source())
                        || revision.unwrap_or_default().is_empty()
                })
            {
                return Err(service.invalid(action, "inconsistent policy identity"));
            }
            let policy_mode = match export.policy() {
                None => "unbound",
                Some(p) if p.deny_all() == Some(true) && p.rules().unwrap_or_default().is_empty() => "deny_all",
                Some(p) if p.deny_all().is_none() && !p.rules().unwrap_or_default().is_empty() => "rules",
                _ => return Err(service.invalid(action, "inconsistent service policy mode")),
            };
            output::data(
                || ServiceDescriptor {
                    policy_mode,
                    source,
                    key,
                    revision,
                    policy_token: &policy_token,
                    name: &cmd.name,
                    accepted: &accepted,
                },
                || {
                    render_service(&cmd.name, &accepted);
                    println!(
                        "Policy: {source}/{key}  Mode: {policy_mode}  Revision: {}  Token: {policy_token}",
                        revision.unwrap_or("-")
                    );
                },
            );
        }
        Operation::GetServiceStatus(cmd) => {
            let mut builder = FlatBufferBuilder::new();
            let root = service_status_request(&mut builder, &cmd).map_err(invalid)?;
            let mut service = connect.await?;
            let response = service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.get_service_status(request).await
                })
                .await?;

            publication_status(response.root().page(), &cmd.name).map_err(|err| service.invalid(action, err))?;
        }
    }
    Ok(())
}

/// Decodes an optional continuation; an absent flag starts the listing.
fn cursor(value: &Option<String>) -> Result<Vec<u8>, String> {
    match value {
        Some(value) => {
            let cursor = decode_bytes("cursor", value)?;
            // A scripted variable that was never set decodes to nothing; taking
            // that as "start" would silently re-read the first page forever.
            if cursor.is_empty() {
                return Err("the cursor is empty; omit the flag to start from the first page".to_owned());
            }
            if cursor.len() > MAX_CURSOR_BYTES {
                return Err("the cursor exceeds 1024 bytes".to_owned());
            }
            Ok(cursor)
        }
        None => Ok(Vec::new()),
    }
}

fn accepted(action: &'static str, accepted: Option<fb::AcceptedVersion<'_>>) -> Result<(), tonic::Status> {
    let uncertain =
        |reason: &str| tonic::Status::data_loss(format!("invalid receipt: {reason}; the mutation may have applied"));
    let accepted = accepted.ok_or_else(|| uncertain("missing accepted version"))?;
    for (field, bytes) in [
        ("incarnation", bytes(accepted.incarnation())),
        ("token", bytes(accepted.token())),
    ] {
        page_identity(field, bytes, "mutation").map_err(|err| uncertain(&err))?;
    }
    output::success(
        action,
        format_args!(
            "accepted incarnation={} token={}",
            encode_bytes(bytes(accepted.incarnation())),
            encode_bytes(bytes(accepted.token()))
        ),
    );
    Ok(())
}

#[derive(serde::Serialize)]
struct InventoryRow<'a> {
    name: &'a str,
    incarnation: String,
    token: String,
    retiring: bool,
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

fn inventory(
    page: Option<fb::InventoryPage<'_>>,
    kind: fb::Kind,
    parent: Option<&ParentFilter<'_>>,
) -> Result<(), String> {
    let Some(page) = page else {
        return Err("the object inventory response carries no page".to_owned());
    };
    let continuation = continuation(page.complete(), bytes(page.next_cursor()), "object")?;
    // Every member is checked before the first row is written, so a page with
    // one unusable identity is refused instead of half-shown.
    let members = inventory_rows(page)?;
    if kind == fb::Kind::ModuleConfig && members.iter().any(|row| row.name.len() > 79) {
        return Err("the inventory carries an oversized module name".to_owned());
    }
    if kind == fb::Kind::VirtualService {
        page_identity("membership_revision", bytes(page.membership_revision()), "inventory")?;
        let revision = encode_bytes(bytes(page.membership_revision()));
        output::data(
            || {
                serde_json::json!({
                    "membership_revision": revision,
                    "next_cursor": continuation,
                    "complete": page.complete(),
                    "members": members,
                })
            },
            || {
                println!("Membership revision: {revision}");
                for member in &members {
                    let retiring = member.retiring;
                    println!(
                        "{}\t{}\t{}\tretiring={retiring}",
                        member.name, member.incarnation, member.token
                    );
                }
            },
        );
        if let Some(cursor) = continuation {
            continuation_hint(&inventory_hint(&cursor, parent));
        }
        return Ok(());
    }
    let mut rows = output::rows(
        || println!("NAME\tINCARNATION\tTOKEN"),
        |row: &InventoryRow| println!("{}\t{}\t{}", row.name, row.incarnation, row.token),
    );
    for row in &members {
        rows.push(row);
    }
    rows.finish(format_args!("no objects"));
    if let Some(cursor) = continuation {
        continuation_hint(&inventory_hint(&cursor, parent));
    }
    Ok(())
}

/// Checks a name the request puts on the wire.
///
/// The server holds a request name to the same F01 domain, so an unusable one
/// is refused here as invalid input rather than answered as a page about an
/// object that never existed. A name with a space or a newline also never
/// reaches a hint line.
fn request_name(flag: &str, value: &str) -> Result<(), String> {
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
fn name_identity(name: &str, what: &str) -> Result<(), String> {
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
fn inventory_rows(page: fb::InventoryPage<'_>) -> Result<Vec<InventoryRow<'_>>, String> {
    page.members()
        .unwrap_or_default()
        .iter()
        .enumerate()
        .map(|(index, member)| {
            let position = index + 1;
            let token = bytes(member.token());
            page_identity(&format!("object {position} token"), token, "inventory")?;
            let retiring = member.retiring();
            let member = member.ref_().ok_or_else(|| format!("missing object {position}"))?;
            name_identity(
                member.name().unwrap_or_default(),
                &format!("inventory page at position {position}"),
            )?;
            page_identity(
                &format!("object {position} incarnation"),
                bytes(member.incarnation()),
                "inventory",
            )?;
            Ok(InventoryRow {
                token: encode_bytes(token),
                retiring,
                name: member.name().unwrap_or_default(),
                incarnation: encode_bytes(bytes(member.incarnation())),
            })
        })
        .collect()
}

fn sessions(page: Option<fb::SessionPage<'_>>, requested: &str) -> Result<(), String> {
    let Some(page) = page else {
        return Err("the session response carries no page".to_owned());
    };
    session_page_identity(&page, requested)?;
    let continuation = continuation(page.complete(), bytes(page.next_cursor()), "session")?;
    // Every record is checked before the first row is written, so a page with
    // one unusable record is refused instead of half-shown.
    let records = session_rows(&page)?;
    let clock = session_clock(&page);
    let vs = page.vs().ok_or("missing session VS")?;
    let vs_incarnation = encode_bytes(bytes(vs.incarnation()));
    let chain_id = encode_bytes(bytes(page.chain_id()));
    let clock_domain = encode_bytes(bytes(page.clock_domain()));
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
    let mut rows = output::rows(
        || {
            eprintln!("{clock}");
            println!(
                "PROTOCOL\tCLIENT\tCLIENT_PORT\tVIP\tVIP_PORT\tREAL\tEXPIRES_AT_MS\tREAL_PORT\tREAL_INCARNATION\tLAYER_ID\tLAYER_ROLE"
            );
        },
        |line: &SessionLine<'_>| println!("{}", session_row_text(line.record)),
    );
    for record in &records {
        rows.push(&SessionLine {
            vs: vs.name().unwrap_or_default(),
            vs_incarnation: &vs_incarnation,
            chain_id: &chain_id,
            now_ms: page.now_ms(),
            clock_domain: &clock_domain,
            record,
        });
    }
    rows.finish(format_args!("no sessions; {clock}"));
    if let Some(cursor) = continuation {
        continuation_hint(&session_hint(&cursor, requested));
    }
    Ok(())
}

/// Composes the continuation hint of a session page.
///
/// The service name is required by the rerun as much as the cursor is, so the
/// hint names both.
fn session_hint(cursor: &str, requested: &str) -> String {
    format!("{} --name={requested}", list_hint("session", cursor))
}

/// Checks that a page can be continued as it claims and returns its canonical
/// next cursor. It runs before anything is printed, so an inconsistent page is
/// refused rather than half-shown.
fn continuation(complete: bool, next_cursor: &[u8], page: &str) -> Result<Option<String>, String> {
    if next_cursor.len() > MAX_CURSOR_BYTES {
        return Err(format!("the {page} continuation exceeds 1024 bytes"));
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
fn page_object<'a>(
    reference: Option<fb::ObjectRef<'a>>,
    requested: &str,
    requested_incarnation: Option<&[u8]>,
    page: &str,
) -> Result<fb::ObjectRef<'a>, String> {
    let reference = reference.ok_or_else(|| format!("the {page} page carries no object identity"))?;
    if reference.name() != Some(requested) {
        return Err(format!("the {page} page names another object than {requested}"));
    }
    page_identity("object incarnation", bytes(reference.incarnation()), page)?;
    if let Some(requested) = requested_incarnation
        && bytes(reference.incarnation()) != requested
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
fn session_page_identity(page: &fb::SessionPage<'_>, requested: &str) -> Result<(), String> {
    page_object(page.vs(), requested, None, "session")?;
    page_identity("chain identity", bytes(page.chain_id()), "session")?;
    page_identity("clock domain", bytes(page.clock_domain()), "session")?;
    Ok(())
}

/// Composes the continuation hint of the inventory.
///
/// A filtered page continues under the same parent, so the hint repeats the
/// exact filter: a bare rerun would silently become unfiltered, and the
/// incarnation is an opaque value the operator does not keep by hand. Values
/// are glued with `=`, because F01 allows a name that starts with `-` and the
/// space form would then be read as a flag.
fn inventory_hint(cursor: &str, parent: Option<&ParentFilter<'_>>) -> String {
    let filter = parent.map_or_else(String::new, |filter| {
        format!(
            " --parent={} --parent-incarnation={}",
            filter.name,
            encode_bytes(&filter.incarnation)
        )
    });
    format!("{}{filter}", list_hint("object", cursor))
}

/// Composes the continuation hint of a list page.
fn list_hint(what: &str, cursor: &str) -> String {
    format!("more {what}s available: rerun with --cursor={cursor}")
}

/// Returns the continuation hint of a status page, refusing a page that cannot
/// be continued as it claims.
///
/// The page end is required. A page that does not state whether it is complete
/// is neither complete nor continuable, so the CLI refuses it instead of
/// choosing one of the two.
fn status_continuation(end: fb::PageEnd<'_>, name: &str, incarnation: Option<&[u8]>) -> Result<Option<String>, String> {
    Ok(continuation(end.complete(), bytes(end.next_cursor()), "status")?
        .map(|cursor| status_hint(&cursor, name, incarnation)))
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
fn retained_cleanup(page: &fb::VsStatusPage<'_>, requested_incarnation: Option<&[u8]>) -> bool {
    let Some(state) = page.vs_state() else {
        return false;
    };
    let live = !bytes(state.publication()).is_empty() && state.front_slots() != 0;
    requested_incarnation.is_some()
        && !live
        && state.cleanup().is_some_and(|cleanup| {
            cleanup.availability() == fb::Availability::Available && cleanup_phase_name(cleanup.phase()).is_some()
        })
}

/// Renders the runtime observation of a status page.
///
/// Missing observations and cleanup-only pages have no live slot counts.
fn runtime_text(state: Option<fb::VsRuntime<'_>>, retained: bool) -> String {
    let Some(state) = state else {
        return "readiness=- front_slots=- back_slots=-".to_owned();
    };
    if retained {
        return "readiness=- front_slots=- back_slots=-".to_owned();
    }
    let readiness = if state.readiness().unwrap_or_default().is_empty() {
        "-".to_owned()
    } else {
        state.readiness().unwrap_or_default().len().to_string()
    };
    let front = state.front_slots().to_string();
    let back = state
        .back_slots()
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
fn cleanup_text(state: Option<fb::VsRuntime<'_>>) -> String {
    let Some(cleanup) = state.and_then(|state| state.cleanup()) else {
        return "cleanup=- cleanup_phase=- retained_bytes=- provenance=-".to_owned();
    };
    let availability = availability_name(cleanup.availability());
    if cleanup.availability() != fb::Availability::Available {
        return format!("cleanup={availability} cleanup_phase=- retained_bytes=- provenance=-");
    }
    let retained = cleanup
        .retained_bytes()
        .map_or_else(|| "-".to_owned(), |bytes| bytes.to_string());
    format!(
        "cleanup={availability} cleanup_phase={} retained_bytes={retained} provenance={}",
        cleanup_phase_name(cleanup.phase()).unwrap_or("-"),
        encode_bytes(bytes(cleanup.provenance()))
    )
}

/// Names one pending cleanup phase. Section 6 requires the surface to tell the
/// three waits apart; an unnamed or unknown phase is not one of them, so it has
/// no name to print.
fn cleanup_phase_name(phase: fb::CleanupPhase) -> Option<&'static str> {
    match phase {
        fb::CleanupPhase::Expiry => Some("expiry"),
        fb::CleanupPhase::ReaderSafety => Some("reader-safety"),
        fb::CleanupPhase::Reclamation => Some("reclamation"),
        _ => None,
    }
}

fn availability_name(availability: fb::Availability) -> &'static str {
    match availability {
        fb::Availability::Available => "available",
        fb::Availability::Unavailable => "unavailable",
        fb::Availability::NotApplicable => "not-applicable",
        _ => "unspecified",
    }
}

/// Composes the continuation hint of a status page.
///
/// The rerun has to name the object, and it has to keep a pinned incarnation:
/// without the pin the same command answers about the current incarnation,
/// which is not the page the operator was reading. Values are glued with `=`,
/// because F01 allows a name that starts with `-`.
fn status_hint(cursor: &str, name: &str, incarnation: Option<&[u8]>) -> String {
    let pin = incarnation.map_or_else(String::new, |incarnation| {
        format!(" --incarnation={}", encode_bytes(incarnation))
    });
    format!("more available: rerun with --cursor={cursor} --name={name}{pin}")
}

/// Renders a session port, keeping a portless session apart from port zero.
fn port_text(port: Option<u32>) -> String {
    port.map_or_else(|| "-".to_owned(), |port| port.to_string())
}

/// Renders one session as a tab-separated table row, in header order.
fn session_row_text(row: &SessionRow) -> String {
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
fn session_clock(page: &fb::SessionPage<'_>) -> String {
    format!(
        "now_ms={} clock_domain={}",
        page.now_ms(),
        encode_bytes(bytes(page.clock_domain()))
    )
}

/// Builds the rows of a session page, refusing a page whose records do not
/// carry the identities F33 requires.
///
/// It runs as a pre-pass: the caller prints only after every record passed, so
/// a page with one bad record produces no rows at all.
fn session_rows(page: &fb::SessionPage<'_>) -> Result<Vec<SessionRow>, String> {
    page.records()
        .unwrap_or_default()
        .iter()
        .enumerate()
        .map(|(index, record)| {
            session_record_identity(&record, index + 1)?;
            Ok(session_row(&record))
        })
        .collect()
}

/// Checks one record against the finite types F33 requires: the flow key and
/// its 4- or 16-byte addresses, the stored real key and incarnation, the layer
/// identity and the layer role.
///
/// Nothing here is reconstructed from a current lookup or defaulted: a record
/// that lacks any of it is an invalid response, not a row with blanks.
fn session_record_identity(record: &fb::SessionRecord<'_>, number: usize) -> Result<(), String> {
    let key = record
        .key()
        .ok_or_else(|| format!("record {number} carries no flow key"))?;
    match key.protocol() {
        fb::Transport::Tcp | fb::Transport::Udp => {}
        _ => return Err(format!("record {number} carries no TCP or UDP transport")),
    }
    address_identity(bytes(key.client()), &format!("record {number}"), "client address")?;
    address_identity(bytes(key.vip()), &format!("record {number}"), "virtual address")?;
    if bytes(key.client()).len() != bytes(key.vip()).len() {
        return Err(format!("record {number} mixes address families"));
    }
    if key.client_port().is_some() != key.vip_port().is_some() {
        return Err(format!("record {number} carries one transport port without the other"));
    }
    // F02/F03: a port is a 16-bit value, so a wider one is a malformed record
    // rather than a port the dataplane could have seen.
    for port in [key.client_port(), key.vip_port()].into_iter().flatten() {
        if port > u16::MAX.into() {
            return Err(format!("record {number} carries a port outside 0..65535"));
        }
    }

    let real = record
        .real()
        .ok_or_else(|| format!("record {number} carries no real"))?;
    let real_key = real
        .key()
        .ok_or_else(|| format!("record {number} carries no real key"))?;
    // The real is the outer destination, so its family is independent of the
    // inner flow: an IPv6 real behind an IPv4 VIP is a supported configuration.
    address_identity(
        bytes(real_key.destination_address()),
        &format!("record {number}"),
        "real address",
    )?;
    if real_key.port().is_some_and(|port| port > u16::MAX.into()) {
        return Err(format!("record {number} carries a real port outside 0..65535"));
    }
    page_identity(
        &format!("record {number} real incarnation"),
        bytes(real.incarnation()),
        "session",
    )?;

    page_identity(
        &format!("record {number} layer identity"),
        bytes(record.layer_id()),
        "session",
    )?;
    match record.layer_role() {
        fb::LayerRole::Front | fb::LayerRole::Back => Ok(()),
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

fn session_row(record: &fb::SessionRecord<'_>) -> SessionRow {
    let key = record.key();
    let real = record.real();
    let target = real.and_then(|real| real.key());
    SessionRow {
        protocol: key.map(|key| transport_name(key.protocol())).unwrap_or("unknown"),
        client: key.map(|key| address_text(bytes(key.client()))).unwrap_or_default(),
        client_port: key.and_then(|key| key.client_port()),
        vip: key.map(|key| address_text(bytes(key.vip()))).unwrap_or_default(),
        vip_port: key.and_then(|key| key.vip_port()),
        real: target
            .map(|key| address_text(bytes(key.destination_address())))
            .unwrap_or_default(),
        real_port: target.and_then(|key| key.port()),
        real_incarnation: real
            .map(|real| encode_bytes(bytes(real.incarnation())))
            .unwrap_or_default(),
        layer_id: encode_bytes(bytes(record.layer_id())),
        layer_role: match record.layer_role() {
            fb::LayerRole::Front => "front",
            fb::LayerRole::Back => "back",
            _ => "unknown",
        },
        expires_at_ms: record.expires_at_ms(),
    }
}

#[derive(serde::Serialize)]
struct SessionRow {
    protocol: &'static str,
    client: String,
    client_port: Option<u32>,
    vip: String,
    vip_port: Option<u32>,
    real: String,
    real_port: Option<u32>,
    real_incarnation: String,
    layer_id: String,
    layer_role: &'static str,
    expires_at_ms: u64,
}

fn transport_name(protocol: fb::Transport) -> &'static str {
    match protocol {
        fb::Transport::Tcp => "tcp",
        fb::Transport::Udp => "udp",
        _ => "unknown",
    }
}

fn status_json(page: &fb::VsStatusPage<'_>, retained: bool) -> serde_json::Value {
    let mut data = serde_json::to_value(page).expect("status fields are JSON-compatible");
    if let Some(state) = data["vs_state"].as_object_mut() {
        if retained {
            state.retain(|field, _| field == "cleanup");
        }
        if let Some(cleanup) = state.get_mut("cleanup").and_then(serde_json::Value::as_object_mut)
            && cleanup["availability"] != fb::Availability::Available.0
        {
            cleanup.retain(|field, _| field == "availability");
        }
    }
    data
}

fn virtual_service_status(
    page: Option<fb::VsStatusPage<'_>>,
    requested: &str,
    requested_incarnation: Option<&[u8]>,
) -> Result<(), String> {
    let Some(page) = page else {
        return Err("the virtual service status response carries no page".to_owned());
    };
    let object = page_object(page.vs(), requested, requested_incarnation, "virtual service status")?;
    // A retained-cleanup page has no accepted configuration left, so its token
    // may be empty; every other page must carry a valid one, and a token that
    // is present is checked even here. An empty token without an established
    // deleted context is refused before any output: the response cannot tell a
    // deleted virtual service from a live one whose token is missing.
    let retained = retained_cleanup(&page, requested_incarnation);
    if bytes(page.accepted_token()).is_empty() {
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
        page_identity("accepted token", bytes(page.accepted_token()), "virtual service status")?;
    }
    // F40 and O16: every virtual service has exactly one immutable parent, and
    // a status page identifies the parent incarnation separately from the VS
    // context. That holds for a retained-cleanup page too, where the publisher
    // takes the historical pair from the cleanup anchor rather than looking the
    // parent up by its current name. So an absent parent is as invalid as an
    // unnamed one, on every page.
    let parent = page
        .parent()
        .ok_or("the virtual service status page carries no parent")?;
    name_identity(parent.name().unwrap_or_default(), "virtual service status page parent")?;
    page_identity(
        "parent incarnation",
        bytes(parent.incarnation()),
        "virtual service status",
    )?;
    // O16 requires the page to distinguish the contexts it reports: the VS
    // incarnation and the parent incarnation are taken from the page that
    // passed the checks above, never from the request or a later lookup, so a
    // retained page still names the deleted incarnation and its historical
    // parent.
    //
    // O16: each returned real group carries its full key and incarnation. The
    // list may be empty, but a group that is present must be whole.
    for (index, real) in page.reals().unwrap_or_default().iter().enumerate() {
        let number = index + 1;
        let reference = real
            .real()
            .ok_or_else(|| format!("real group {number} carries no identity"))?;
        let key = reference
            .key()
            .ok_or_else(|| format!("real group {number} carries no key"))?;
        address_identity(
            bytes(key.destination_address()),
            &format!("real group {number}"),
            "address",
        )?;
        if key.port().is_some_and(|port| port > u16::MAX.into()) {
            return Err(format!("real group {number} carries a port outside 0..65535"));
        }
        page_identity(
            &format!("real group {number} incarnation"),
            bytes(reference.incarnation()),
            "virtual service status",
        )?;
    }
    let end = page
        .end()
        .ok_or("the virtual service status page carries no page end")?;
    let continuation = status_continuation(end, requested, requested_incarnation)?;
    output::data(
        || status_json(&page, retained),
        || {
            let mut details = counter_text(page.groups().unwrap_or_default().iter());
            if let Some(state) = page.vs_state().filter(|_| !retained) {
                write!(details, "\npublication={}", encode_bytes(bytes(state.publication()))).unwrap();
                for item in state.readiness().unwrap_or_default().iter() {
                    write!(
                        details,
                        "\nscope=READINESS_SCOPE_{} availability={} ready={}",
                        item.scope()
                            .variant_name()
                            .unwrap_or("Unspecified")
                            .to_ascii_uppercase(),
                        availability_name(item.availability()),
                        observed(item.ready())
                    )
                    .unwrap();
                }
                if let Some(wlc) = state.wlc() {
                    write!(
                        details,
                        "\nwlc={} mode=SCHEDULER_{} freshness=WLC_FRESHNESS_{} applicable={} sample={} adoption={} input_publication={} result_publication={} confirmation_id={} cohort={}",
                        availability_name(wlc.availability()),
                        wlc.mode().variant_name().unwrap_or("Unspecified").to_ascii_uppercase(),
                        wlc.freshness().variant_name().unwrap_or("Unspecified").to_ascii_uppercase(),
                        observed(wlc.applicable()),
                        encode_bytes(bytes(wlc.sample_id())),
                        adoption_name(wlc.adoption()),
                        encode_bytes(bytes(wlc.input_publication())),
                        encode_bytes(bytes(wlc.result_publication())),
                        encode_bytes(bytes(wlc.confirmation_id())),
                        encode_bytes(bytes(wlc.cohort()))
                    )
                    .unwrap();
                }
            }
            for item in page.reals().unwrap_or_default().iter() {
                let Some(real) = item.real() else { continue };
                let Some(key) = real.key() else { continue };
                write!(
                    details,
                    "\nreal={} port={} incarnation={} admin_enabled={} health={} health_eligible={} effective_enabled={} configured_weight={} selector_weight={} publication={} deadline_ms={}",
                    address_text(bytes(key.destination_address())),
                    port_text(key.port()),
                    encode_bytes(bytes(real.incarnation())),
                    item.admin_enabled(),
                    availability_name(item.health()),
                    observed(item.health_eligible()),
                    observed(item.effective_enabled()),
                    item.configured_weight(),
                    observed(item.selector_weight()),
                    encode_bytes(bytes(item.publication())),
                    observed(item.deadline_ms())
                )
                .unwrap();
            }
            println!(
                "accepted_token={} vs_incarnation={} parent={} parent_incarnation={} reals={} {} {} complete={}{details}",
                encode_bytes(bytes(page.accepted_token())),
                encode_bytes(bytes(object.incarnation())),
                parent.name().unwrap_or_default(),
                encode_bytes(bytes(parent.incarnation())),
                page.reals().unwrap_or_default().len(),
                runtime_text(page.vs_state(), retained),
                cleanup_text(page.vs_state()),
                end.complete(),
            )
        },
    );
    if let Some(hint) = continuation {
        continuation_hint(&hint);
    }
    Ok(())
}

fn publication_status(page: Option<fb::PublicationStatusPage<'_>>, requested: &str) -> Result<(), String> {
    let Some(page) = page else {
        return Err("the publication status response carries no page".to_owned());
    };
    let object = page_object(page.object(), requested, None, "publication status")?;
    page_identity("accepted token", bytes(page.accepted_token()), "publication status")?;
    // O17 returns the target publication separately from the adoption state, so
    // every publication page names one, including a NOT_APPLICABLE page whose
    // cohort is empty. The contract states no width for a publication identity,
    // so only its presence is checked: an invented bound would refuse a valid
    // page.
    if bytes(page.target_publication()).is_empty() {
        return Err("the publication status page carries no target publication".to_owned());
    }
    let end = page.end().ok_or("the publication status page carries no page end")?;
    let continuation = status_continuation(end, requested, None)?;
    output::data(
        || &page,
        || {
            let mut details = counter_text(page.groups().unwrap_or_default().iter());
            for worker in page.workers().unwrap_or_default().iter() {
                write!(
                    details,
                    "\nworker={} adoption={} publication={}",
                    encode_bytes(bytes(worker.worker_id())),
                    adoption_name(worker.adoption()),
                    encode_bytes(bytes(worker.publication()))
                )
                .unwrap();
            }
            println!(
                "object={} accepted_token={} target_publication={} cohort={} adoption={} workers={} groups={} complete={}{details}",
                object.name().unwrap_or_default(),
                encode_bytes(bytes(page.accepted_token())),
                encode_bytes(bytes(page.target_publication())),
                encode_bytes(bytes(page.cohort())),
                adoption_name(page.adoption()),
                page.workers().unwrap_or_default().len(),
                page.groups().unwrap_or_default().len(),
                end.complete(),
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

fn counter_text<'a>(groups: impl Iterator<Item = fb::CounterGroup<'a>>) -> String {
    let mut text = String::new();
    for group in groups {
        write!(
            text,
            "\ngroup={} accumulation={} availability={}",
            encode_bytes(bytes(group.semantic_id())),
            encode_bytes(bytes(group.accumulation_id())),
            availability_name(group.availability())
        )
        .unwrap();
        for value in group.values().unwrap_or_default().iter() {
            write!(
                text,
                "\n  metric={:?} packets={} bytes={}",
                value.metric().unwrap_or_default(),
                observed(value.packets()),
                observed(value.bytes())
            )
            .unwrap();
        }
    }
    text
}

fn adoption_name(adoption: fb::Adoption) -> &'static str {
    match adoption {
        fb::Adoption::Adopted => "adopted",
        fb::Adoption::Pending => "pending",
        fb::Adoption::Unavailable => "unavailable",
        fb::Adoption::NotApplicable => "not-applicable",
        _ => "unspecified",
    }
}
