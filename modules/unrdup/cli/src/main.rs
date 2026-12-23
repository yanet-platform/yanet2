use core::{
    error::Error as StdError,
    fmt::{self, Display, Formatter},
    net::IpAddr,
    num::{NonZeroU16, NonZeroU32},
    str::FromStr,
};
use std::{collections::HashSet, path::PathBuf};

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use commonpb::pb::{IPv4Network, IPv6Network, IpAddress};
use serde::{Deserialize, Deserializer, Serialize, Serializer, de};
use tonic::codec::CompressionEncoding;
use unrduppb::{
    AddressList, Budget, Config, Counter, DeleteConfigRequest, Endpoint, ListConfigsRequest, Observation, Protocol,
    Service, ShowConfigRequest, ShowConfigResponse, UpdateConfigRequest, UpdateConfigResponse,
    unrdup_service_client::UnrdupServiceClient, unrdup_service_server::SERVICE_NAME,
};
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service as GrpcService, resolve_label},
    completion, display,
    errors::Error,
    output, yaml,
};

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod unrduppb {
    tonic::include_proto!("modules.unrdup.controlplane.unrduppb.v1");
}

/// Manages unrdup module configs.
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
    /// Show a config with its revision and observed state.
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
    /// Unrdup module name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Print only the configuration for reuse as update input.
    #[arg(long)]
    pub config_only: bool,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateConfigCmd {
    /// Unrdup module name to create or replace.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Revision from show (64 hex digits). Omit only for creation.
    #[arg(long, value_name = "HEX")]
    pub expected_revision: Option<Identity>,
    /// Permanently discard a removed service's balance. Repeat per incarnation.
    #[arg(long, value_name = "HEX", requires = "expected_revision")]
    pub retire: Vec<Identity>,
    /// Path to the YAML file describing the whole configuration.
    #[arg(value_name = "PATH")]
    pub file: PathBuf,
}

impl UpdateConfigCmd {
    pub fn request(self, config: UnrdupConfig) -> Result<UpdateConfigRequest, String> {
        config.validate()?;
        if self.expected_revision.is_none() && !self.retire.is_empty() {
            return Err("--retire requires --expected-revision".into());
        }
        if config
            .services
            .iter()
            .any(|service| self.retire.contains(&service.incarnation))
        {
            return Err("cannot retire a service still present in the configuration".into());
        }
        Ok(UpdateConfigRequest {
            name: self.config_name,
            config: Some(config.into()),
            expected_revision: self.expected_revision.map(Vec::from).unwrap_or_default(),
            retire: retirements(self.retire)?,
        })
    }
}

#[derive(Debug, Clone, Parser)]
pub struct DeleteConfigCmd {
    /// Unrdup module name to delete.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Revision from show (64 hex digits).
    #[arg(long, value_name = "HEX")]
    pub expected_revision: Identity,
    /// Permanently discard a service's balance. Repeat per incarnation.
    #[arg(long, value_name = "HEX")]
    pub retire: Vec<Identity>,
}

impl TryFrom<DeleteConfigCmd> for DeleteConfigRequest {
    type Error = String;

    fn try_from(value: DeleteConfigCmd) -> Result<Self, Self::Error> {
        Ok(Self {
            name: value.config_name,
            expected_revision: value.expected_revision.into(),
            retire: retirements(value.retire)?,
        })
    }
}

fn retirements(identities: Vec<Identity>) -> Result<Vec<Vec<u8>>, String> {
    let mut seen = HashSet::new();
    if identities.iter().any(|identity| !seen.insert(*identity)) {
        return Err("duplicate service incarnation in --retire".into());
    }
    Ok(identities.into_iter().map(Vec::from).collect())
}

/// A nonzero revision or incarnation, printed as 64 hexadecimal digits.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct Identity([u8; 32]);

impl TryFrom<&[u8]> for Identity {
    type Error = &'static str;

    fn try_from(value: &[u8]) -> Result<Self, Self::Error> {
        let bytes: [u8; 32] = value.try_into().map_err(|_| "expected exactly 32 bytes")?;
        if bytes == [0; 32] {
            return Err("expected a nonzero 32-byte value");
        }
        Ok(Self(bytes))
    }
}

impl FromStr for Identity {
    type Err = &'static str;

    fn from_str(text: &str) -> Result<Self, Self::Err> {
        const INVALID: &str = "expected exactly 64 hexadecimal digits";
        if text.len() != 64 || !text.bytes().all(|byte| byte.is_ascii_hexdigit()) {
            return Err(INVALID);
        }
        let mut bytes = [0; 32];
        for (index, byte) in bytes.iter_mut().enumerate() {
            *byte = u8::from_str_radix(&text[index * 2..index * 2 + 2], 16).map_err(|_| INVALID)?;
        }
        Self::try_from(bytes.as_slice())
    }
}

impl Display for Identity {
    fn fmt(&self, formatter: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        let Self(bytes) = self;
        for byte in bytes {
            write!(formatter, "{byte:02x}")?;
        }
        Ok(())
    }
}

impl Serialize for Identity {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        serializer.collect_str(self)
    }
}

impl<'de> Deserialize<'de> for Identity {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: Deserializer<'de>,
    {
        String::deserialize(deserializer)?.parse().map_err(de::Error::custom)
    }
}

impl From<Identity> for Vec<u8> {
    fn from(Identity(bytes): Identity) -> Self {
        bytes.to_vec()
    }
}

/// Transport a virtual service serves.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum TransportProto {
    Tcp,
    Udp,
}

impl From<TransportProto> for Protocol {
    fn from(value: TransportProto) -> Self {
        match value {
            TransportProto::Tcp => Protocol::Tcp,
            TransportProto::Udp => Protocol::Udp,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct EndpointConfig {
    pub port: NonZeroU16,
    pub proto: TransportProto,
    pub vs_incarnation: Identity,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ServiceConfig {
    pub vip: IpAddr,
    pub endpoints: Vec<EndpointConfig>,
    pub incarnation: Identity,
    pub module_incarnation: Identity,
    pub ingress: String,
    #[serde(deserialize_with = "membership")]
    pub peers: Vec<IpAddr>,
    #[serde(deserialize_with = "membership")]
    pub locals: Vec<IpAddr>,
    pub fanout_rate: NonZeroU32,
    pub fanout_burst: NonZeroU32,
}

// serde_yaml otherwise accepts a null sequence as an empty membership.
fn membership<'de, D: Deserializer<'de>>(input: D) -> Result<Vec<IpAddr>, D::Error> {
    Option::<Vec<IpAddr>>::deserialize(input)?.ok_or_else(|| serde::de::Error::custom("expected an address list"))
}

/// The YAML form of a whole module configuration.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct UnrdupConfig {
    #[serde(default)]
    pub source_v4: Option<IPv4Network>,
    #[serde(default)]
    pub source_v6: Option<IPv6Network>,
    #[serde(default)]
    pub services: Vec<ServiceConfig>,
}

impl UnrdupConfig {
    pub fn validate(&self) -> Result<(), String> {
        for (index, service) in self.services.iter().enumerate() {
            if service.ingress.is_empty() || service.endpoints.is_empty() {
                return Err(format!(
                    "services[{index}]: ingress and at least one endpoint are required"
                ));
            }
            let mut seen = HashSet::new();
            for endpoint in &service.endpoints {
                if !seen.insert((endpoint.port, endpoint.proto)) {
                    return Err(format!("services[{index}]: duplicate port and protocol"));
                }
            }
        }
        Ok(())
    }
}

impl From<UnrdupConfig> for Config {
    fn from(value: UnrdupConfig) -> Self {
        Self {
            source_v4: value.source_v4,
            source_v6: value.source_v6,
            services: value.services.into_iter().map(Service::from).collect(),
        }
    }
}

impl From<ServiceConfig> for Service {
    fn from(value: ServiceConfig) -> Self {
        Self {
            vip: Some(IpAddress::from(value.vip)),
            endpoints: value.endpoints.into_iter().map(Endpoint::from).collect(),
            incarnation: value.incarnation.into(),
            module_incarnation: value.module_incarnation.into(),
            ingress: value.ingress,
            peers: Some(AddressList::from(value.peers)),
            locals: Some(AddressList::from(value.locals)),
            fanout_rate: value.fanout_rate.get(),
            fanout_burst: value.fanout_burst.get(),
        }
    }
}

impl From<Vec<IpAddr>> for AddressList {
    fn from(addresses: Vec<IpAddr>) -> Self {
        Self {
            members: addresses.into_iter().map(IpAddress::from).collect(),
        }
    }
}

impl TryFrom<AddressList> for Vec<IpAddr> {
    type Error = Box<dyn StdError>;

    fn try_from(value: AddressList) -> Result<Self, Self::Error> {
        value.members.iter().map(IpAddr::try_from).collect()
    }
}

impl From<EndpointConfig> for Endpoint {
    fn from(value: EndpointConfig) -> Self {
        Self {
            port: u32::from(value.port.get()),
            protocol: Protocol::from(value.proto) as i32,
            vs_incarnation: value.vs_incarnation.into(),
        }
    }
}

impl TryFrom<Config> for UnrdupConfig {
    type Error = Box<dyn StdError>;

    fn try_from(value: Config) -> Result<Self, Self::Error> {
        let config = Self {
            source_v4: value.source_v4,
            source_v6: value.source_v6,
            services: value
                .services
                .into_iter()
                .map(ServiceConfig::try_from)
                .collect::<Result<_, _>>()?,
        };
        config.validate()?;
        Ok(config)
    }
}

impl TryFrom<Service> for ServiceConfig {
    type Error = Box<dyn StdError>;

    fn try_from(value: Service) -> Result<Self, Self::Error> {
        let vip = value.vip.as_ref().ok_or("service carries no vip")?;

        Ok(Self {
            vip: IpAddr::try_from(vip)?,
            endpoints: value
                .endpoints
                .into_iter()
                .map(EndpointConfig::try_from)
                .collect::<Result<_, _>>()?,
            incarnation: Identity::try_from(value.incarnation.as_slice())?,
            module_incarnation: Identity::try_from(value.module_incarnation.as_slice())?,
            ingress: value.ingress,
            peers: value.peers.ok_or("service carries no peers")?.try_into()?,
            locals: value.locals.ok_or("service carries no locals")?.try_into()?,
            fanout_rate: value.fanout_rate.try_into()?,
            fanout_burst: value.fanout_burst.try_into()?,
        })
    }
}

impl TryFrom<Endpoint> for EndpointConfig {
    type Error = Box<dyn StdError>;

    fn try_from(value: Endpoint) -> Result<Self, Self::Error> {
        Ok(Self {
            port: NonZeroU16::try_from(u16::try_from(value.port)?)?,
            proto: TransportProto::try_from(value.protocol())?,
            vs_incarnation: Identity::try_from(value.vs_incarnation.as_slice())?,
        })
    }
}

impl TryFrom<Protocol> for TransportProto {
    type Error = Box<dyn StdError>;

    fn try_from(value: Protocol) -> Result<Self, Self::Error> {
        match value {
            Protocol::Tcp => Ok(Self::Tcp),
            Protocol::Udp => Ok(Self::Udp),
            Protocol::Unspecified => Err("endpoint protocol is unspecified".into()),
        }
    }
}

#[derive(Debug, Serialize)]
struct BudgetView {
    incarnation: Identity,
    available: bool,
    fanout_ready: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    credit_milli: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    last_ms: Option<u64>,
}

impl TryFrom<Budget> for BudgetView {
    type Error = &'static str;

    fn try_from(value: Budget) -> Result<Self, Self::Error> {
        Ok(Self {
            incarnation: Identity::try_from(value.incarnation.as_slice())?,
            available: value.available,
            fanout_ready: value.fanout_ready,
            credit_milli: value.credit_milli,
            last_ms: value.last_ms,
        })
    }
}

#[derive(Debug, Serialize)]
struct ObservationView {
    generation: u64,
    adopted: bool,
    budgets: Vec<BudgetView>,
    counters: Vec<Counter>,
}

impl TryFrom<Observation> for ObservationView {
    type Error = &'static str;

    fn try_from(value: Observation) -> Result<Self, Self::Error> {
        Ok(Self {
            generation: value.generation,
            adopted: value.adopted,
            budgets: value
                .budgets
                .into_iter()
                .map(BudgetView::try_from)
                .collect::<Result<_, _>>()?,
            counters: value.counters,
        })
    }
}

#[derive(Debug, Serialize)]
struct ShowView {
    name: String,
    config: UnrdupConfig,
    revision: Identity,
    observed: Option<ObservationView>,
}

impl TryFrom<ShowConfigResponse> for ShowView {
    type Error = Box<dyn StdError>;

    fn try_from(value: ShowConfigResponse) -> Result<Self, Self::Error> {
        Ok(Self {
            name: value.name,
            config: value.config.ok_or("response carries no config")?.try_into()?,
            revision: Identity::try_from(value.revision.as_slice())?,
            observed: value.observed.map(ObservationView::try_from).transpose()?,
        })
    }
}

#[derive(Debug, Serialize)]
struct UpdateView {
    revision: Identity,
}

impl TryFrom<UpdateConfigResponse> for UpdateView {
    type Error = &'static str;

    fn try_from(value: UpdateConfigResponse) -> Result<Self, Self::Error> {
        Ok(Self {
            revision: Identity::try_from(value.revision.as_slice())?,
        })
    }
}

fn client(channel: LayeredChannel) -> UnrdupServiceClient<LayeredChannel> {
    UnrdupServiceClient::new(channel)
        .max_decoding_message_size(256 * 1024 * 1024)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    // Validate local inputs before opening a gateway connection.
    let connect = || GrpcService::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client);
    match cmd.mode {
        ModeCmd::List => list_configs(&mut connect().await?).await,
        ModeCmd::Show(show) => show_config(&mut connect().await?, show).await,
        ModeCmd::Update(update) => {
            let endpoint = resolve_label(&cmd.globals.connection, action)?;
            let config = yaml::load(&update.file)
                .map_err(|err| Error::invalid_argument(action, endpoint.clone(), err.to_string()))?;
            let request = update
                .request(config)
                .map_err(|err| Error::invalid_argument(action, endpoint, err))?;
            update_config(&mut connect().await?, request).await
        }
        ModeCmd::Delete(delete) => {
            let endpoint = resolve_label(&cmd.globals.connection, action)?;
            let request =
                DeleteConfigRequest::try_from(delete).map_err(|err| Error::invalid_argument(action, endpoint, err))?;
            delete_config(&mut connect().await?, request).await
        }
    }
}

type UnrdupService = GrpcService<UnrdupServiceClient<LayeredChannel>>;

async fn list_configs(service: &mut UnrdupService) -> Result<(), Error> {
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
                format_args!("No unrdup configurations found."),
                format_args!("create one with 'yanet-cli-unrdup update --name <name> <path>'"),
            )
        },
    );

    Ok(())
}

async fn show_config(service: &mut UnrdupService, cmd: ShowConfigCmd) -> Result<(), Error> {
    let request = ShowConfigRequest { name: cmd.config_name.clone() };
    let response = service
        .unary_with(
            "show",
            request,
            service.not_found("show", &format!("config '{}'", cmd.config_name)),
            async |client, request| client.show_config(request).await,
        )
        .await?;

    let view = ShowView::try_from(response).map_err(|err| service.invalid("show", err.to_string()))?;
    if cmd.config_only {
        print_yaml(&view.config);
    } else {
        print_yaml(&view);
    }
    Ok(())
}

fn print_yaml(value: &impl Serialize) {
    output::data(
        || value,
        || {
            print!(
                "{}",
                serde_yaml::to_string(value).expect("unrdup YAML serialization must not fail")
            )
        },
    );
}

async fn update_config(service: &mut UnrdupService, request: UpdateConfigRequest) -> Result<(), Error> {
    let response = service
        .unary("update", request, async |client, request| {
            client.update_config(request).await
        })
        .await?;
    let view = UpdateView::try_from(response).map_err(|err| service.invalid("update", err))?;
    print_yaml(&view);
    Ok(())
}

async fn delete_config(service: &mut UnrdupService, request: DeleteConfigRequest) -> Result<(), Error> {
    let name = request.name.clone();
    service
        .unary_with(
            "delete",
            request,
            service.not_found("delete", &format!("config '{name}'")),
            async |client, request| client.delete_config(request).await,
        )
        .await?;

    output::success("delete", format_args!("Deleted config '{name}'."));

    Ok(())
}

fn config_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        Ok(client.list_configs(ListConfigsRequest {}).await?.into_inner().configs)
    })
}

#[cfg(test)]
mod tests {
    use core::assert_matches;

    use prost::Message;

    use super::*;

    const SAMPLE: &str = r#"
source_v4: "10.0.0.1/32"
source_v6: "2001:db8:a::1/128"
services:
  - vip: "192.0.2.1"
    incarnation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    module_incarnation: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
    ingress: port0
    peers: ["10.0.0.10", "2001:db8:b::11"]
    locals: ["10.0.0.1"]
    fanout_rate: 3
    fanout_burst: 2
    endpoints:
      - port: 443
        proto: tcp
        vs_incarnation: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
      - port: 53
        proto: udp
        vs_incarnation: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
"#;

    /// Verifies that creation sends the projected identities without a
    /// revision.
    #[test]
    fn test_create_request() {
        let parsed: UnrdupConfig = serde_yaml::from_str(SAMPLE).expect("sample must parse");
        let command = UpdateConfigCmd::try_parse_from(["update", "-n", "reverse", "input.yaml"]).unwrap();
        let request = command.request(parsed).unwrap();
        assert!(request.expected_revision.is_empty());
        assert!(request.retire.is_empty());
        let config = request.config.unwrap();

        let source_v4 = config.source_v4.expect("source_v4 must be set");
        assert_eq!("10.0.0.1/32", source_v4.to_string());

        let source_v6 = config.source_v6.expect("source_v6 must be set");
        assert_eq!("2001:db8:a::1/128", source_v6.to_string());

        assert_eq!(1, config.services.len());
        let service = &config.services[0];

        assert_eq!(vec![192, 0, 2, 1], service.vip.as_ref().expect("vip").addr);
        let peers = &service.peers.as_ref().unwrap().members;
        assert_eq!(2, peers.len());
        assert_eq!(4, peers[0].addr.len());
        assert_eq!(16, peers[1].addr.len());
        assert_eq!(vec![10, 0, 0, 1], service.locals.as_ref().unwrap().members[0].addr);
        assert_eq!(vec![0xaa; 32], service.incarnation);
        assert_eq!(vec![0xbb; 32], service.module_incarnation);
        assert_eq!("port0", service.ingress);
        assert_eq!((3, 2), (service.fanout_rate, service.fanout_burst));

        assert_eq!(443, service.endpoints[0].port);
        assert_eq!(Protocol::Tcp as i32, service.endpoints[0].protocol);
        assert_eq!(vec![0xcc; 32], service.endpoints[0].vs_incarnation);
        assert_eq!(53, service.endpoints[1].port);
        assert_eq!(Protocol::Udp as i32, service.endpoints[1].protocol);
        assert_eq!(vec![0xdd; 32], service.endpoints[1].vs_incarnation);
    }

    /// Verifies that exported configuration can be used as update input.
    #[test]
    fn test_config_round_trip() {
        let parsed: UnrdupConfig = serde_yaml::from_str(SAMPLE).expect("sample must parse");
        let rendered = serde_yaml::to_string(&parsed).expect("must serialize");

        let wire = Config::from(parsed);
        let decoded = Config::decode(wire.encode_to_vec().as_slice()).unwrap();
        let back = UnrdupConfig::try_from(decoded).expect("wire form must convert back");

        assert_eq!(rendered, serde_yaml::to_string(&back).expect("must serialize"));

        let reparsed: UnrdupConfig = serde_yaml::from_str(&rendered).expect("printed output must parse as input");
        assert_eq!(rendered, serde_yaml::to_string(&reparsed).expect("must serialize"));
    }

    /// Verifies that a valid incarnation cannot mask an unspecified transport.
    #[test]
    fn test_unspecified_protocol() {
        let endpoint = Endpoint {
            port: 443,
            protocol: Protocol::Unspecified as i32,
            vs_incarnation: vec![1; 32],
        };

        assert_matches!(EndpointConfig::try_from(endpoint), Err(_));
    }

    /// Verifies that an unused address family needs no source.
    #[test]
    fn test_unused_source() {
        let parsed: UnrdupConfig = serde_yaml::from_str("services: []").expect("an empty config must parse");
        let config = Config::from(parsed);

        assert!(config.source_v4.is_none());
        assert!(config.source_v6.is_none());
    }

    /// Verifies that an out-of-range prefix fails during YAML loading.
    #[test]
    fn test_invalid_prefix() {
        let result: Result<UnrdupConfig, _> = serde_yaml::from_str("source_v4: \"10.0.0.1/33\"");

        assert_matches!(result, Err(_));
    }

    /// Verifies that present empty memberships survive protobuf encoding.
    #[test]
    fn test_empty_memberships() {
        let mut config: UnrdupConfig = serde_yaml::from_str(SAMPLE).unwrap();
        config.services[0].peers.clear();
        config.services[0].locals.clear();
        let encoded = Config::from(config).encode_to_vec();
        let wire = Config::decode(encoded.as_slice()).unwrap();
        let back = UnrdupConfig::try_from(wire.clone()).unwrap();
        let yaml = serde_yaml::to_string(&back).unwrap();
        assert_eq!(wire, Config::from(serde_yaml::from_str::<UnrdupConfig>(&yaml).unwrap()));
        for field in ["peers", "locals"] {
            let mut document = serde_yaml::to_value(&back).unwrap();
            document["services"][0][field] = serde_yaml::Value::Null;
            assert_matches!(serde_yaml::from_value::<UnrdupConfig>(document.clone()), Err(_));
            document["services"][0].as_mapping_mut().unwrap().remove(field);
            assert_matches!(serde_yaml::from_value::<UnrdupConfig>(document), Err(_));
            let mut missing = wire.clone();
            if field == "peers" {
                missing.services[0].peers = None;
            } else {
                missing.services[0].locals = None;
            }
            assert_matches!(UnrdupConfig::try_from(missing), Err(_));
        }
    }

    /// Verifies that every identity is a nonzero 32-byte value in both
    /// directions.
    #[test]
    fn test_identity_validation() {
        let valid = format!("{}AB", "00".repeat(31));
        assert_eq!(valid.to_lowercase(), valid.parse::<Identity>().unwrap().to_string());
        for invalid in [
            "00".repeat(32),
            "ff".repeat(31),
            "ff".repeat(33),
            "gg".repeat(32),
            "é".repeat(32),
        ] {
            assert_matches!(invalid.parse::<Identity>(), Err(_));
            for byte in ["aa", "bb", "cc"] {
                let text = SAMPLE.replace(&byte.repeat(32), &invalid);
                assert_matches!(serde_yaml::from_str::<UnrdupConfig>(&text), Err(_));
            }
        }
        for revision in [vec![], vec![0; 32], vec![1; 31], vec![1; 33]] {
            let response = ShowConfigResponse {
                config: Some(Config::default()),
                revision: revision.clone(),
                ..Default::default()
            };
            assert_matches!(ShowView::try_from(response), Err(_));
            assert_matches!(UpdateView::try_from(UpdateConfigResponse { revision }), Err(_));
        }
    }

    /// Verifies that replacement and deletion carry only explicit retirements.
    #[test]
    fn test_expected_revision_and_retirements() {
        let revision = "01".repeat(32);
        let first = "02".repeat(32);
        let second = "03".repeat(32);
        let flags: [&str; 8] = [
            "-n",
            "reverse",
            "--expected-revision",
            &revision,
            "--retire",
            &first,
            "--retire",
            &second,
        ];
        let update = UpdateConfigCmd::try_parse_from(["update", "input.yaml"].into_iter().chain(flags)).unwrap();
        let request = update.request(serde_yaml::from_str(SAMPLE).unwrap()).unwrap();
        assert_eq!(vec![1; 32], request.expected_revision);
        assert_eq!(vec![vec![2; 32], vec![3; 32]], request.retire);
        let delete = DeleteConfigCmd::try_parse_from(["delete"].into_iter().chain(flags)).unwrap();
        let delete = DeleteConfigRequest::try_from(delete).unwrap();
        assert_eq!(request.expected_revision, delete.expected_revision);
        assert_eq!(request.retire, delete.retire);
        let replace = UpdateConfigCmd::try_parse_from([
            "update",
            "-n",
            "reverse",
            "input.yaml",
            "--expected-revision",
            &revision,
        ])
        .unwrap();
        let request = replace.request(serde_yaml::from_str("services: []").unwrap()).unwrap();
        assert!(request.retire.is_empty());
    }

    /// Verifies that permanent retirement requires a revision and a unique
    /// removed identity.
    #[test]
    fn test_unsafe_retirement_is_rejected() {
        let revision = "01".repeat(32);
        let old = "02".repeat(32);
        assert_matches!(DeleteConfigCmd::try_parse_from(["delete", "-n", "reverse"]), Err(_));
        assert_matches!(
            UpdateConfigCmd::try_parse_from(["update", "-n", "reverse", "input.yaml", "--retire", &old]),
            Err(_)
        );
        let delete = DeleteConfigCmd::try_parse_from([
            "delete",
            "-n",
            "reverse",
            "--expected-revision",
            &revision,
            "--retire",
            &old,
            "--retire",
            &old,
        ])
        .unwrap();
        assert_matches!(DeleteConfigRequest::try_from(delete), Err(_));
        let update = UpdateConfigCmd::try_parse_from([
            "update",
            "-n",
            "reverse",
            "input.yaml",
            "--expected-revision",
            &revision,
            "--retire",
            &"aa".repeat(32),
        ])
        .unwrap();
        assert_matches!(update.request(serde_yaml::from_str(SAMPLE).unwrap()), Err(_));
    }

    /// Verifies that unavailable readings remain absent and worker cells keep
    /// their order.
    #[test]
    fn test_observed_state() {
        let response = ShowConfigResponse {
            name: "reverse".into(),
            config: Some(Config::from(serde_yaml::from_str::<UnrdupConfig>(SAMPLE).unwrap())),
            revision: vec![0xef; 32],
            observed: Some(Observation {
                generation: 42,
                adopted: true,
                budgets: vec![
                    Budget {
                        incarnation: vec![0xaa; 32],
                        available: true,
                        fanout_ready: false,
                        credit_milli: Some(0),
                        last_ms: Some(1234),
                    },
                    Budget {
                        incarnation: vec![0xbb; 32],
                        ..Default::default()
                    },
                ],
                counters: vec![Counter {
                    device: "port0".into(),
                    pipeline: "test".into(),
                    function: "main".into(),
                    chain: "ingress".into(),
                    worker: 2,
                    name: "rx".into(),
                    values: vec![7, u64::MAX],
                }],
            }),
        };
        let view = ShowView::try_from(response.clone()).unwrap();
        let document = serde_yaml::to_value(&view).unwrap();
        assert_eq!("ef".repeat(32), document["revision"].as_str().unwrap());
        let observed = &document["observed"];
        assert_eq!(Some(42), observed["generation"].as_u64());
        assert_eq!(Some(true), observed["adopted"].as_bool());
        let budgets = &observed["budgets"];
        assert_eq!(Some(0), budgets[0]["credit_milli"].as_u64());
        assert_eq!(Some(1234), budgets[0]["last_ms"].as_u64());
        assert_matches!(budgets[1].get("credit_milli"), None);
        assert_matches!(budgets[1].get("last_ms"), None);
        let counter = &observed["counters"][0];
        assert_eq!(Some(2), counter["worker"].as_u64());
        assert_eq!(Some(7), counter["values"][0].as_u64());
        assert_eq!(Some(u64::MAX), counter["values"][1].as_u64());
        assert_matches!(serde_yaml::from_value::<UnrdupConfig>(document), Err(_));
        let mut invalid = response;
        invalid.observed.as_mut().unwrap().budgets[1].incarnation.fill(0);
        assert_matches!(ShowView::try_from(invalid), Err(_));
    }
}
