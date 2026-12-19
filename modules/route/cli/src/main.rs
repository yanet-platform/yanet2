//! CLI for YANET "route" module.

mod fib;

use std::path::PathBuf;

use clap::{CommandFactory, Parser, error::ErrorKind as ClapErrorKind};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::{Error, ErrorKind},
    output::{self, CommonFormat},
    yaml,
};

use crate::{
    fib::render::print_fib,
    routepb::{
        DeleteConfigRequest, ListConfigsRequest, ShowFibRequest, UpdateFibRequest,
        route_service_client::RouteServiceClient, route_service_server::SERVICE_NAME,
    },
};

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod routepb {
    tonic::include_proto!("modules.route.controlplane.routepb.v1");
}

/// The FIB rules file; the command line supplies the module name.
///
/// Entries use the wire's range representation. Unknown mapping keys are
/// ignored, and the server validates the resulting entries.
#[derive(Debug, serde::Deserialize)]
struct FibConfig {
    #[serde(default)]
    entries: Vec<routepb::FibEntry>,
}

/// Manages route module configs.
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
    /// Manage FIB (Forwarding Information Base) configurations.
    ///
    /// With no subcommand, show the entries of the only FIB configuration.
    Fib(FibCmd),
}

#[derive(Debug, Clone, Parser)]
pub struct FibCmd {
    #[clap(subcommand)]
    pub action: Option<FibAction>,
}

#[derive(Debug, Clone, Parser)]
pub enum FibAction {
    /// List route module config names known to the route module shim.
    List,
    /// Dump FIB entries.
    Show(FibShowCmd),
    /// Replace the FIB atomically with entries from a YAML file.
    Update(FibUpdateCmd),
    /// Delete a config.
    Delete(FibDeleteCmd),
}

impl FibAction {
    fn verb(&self) -> &'static str {
        match self {
            Self::List => "list",
            Self::Show(..) => "show",
            Self::Update(..) => "update",
            Self::Delete(..) => "delete",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct FibUpdateCmd {
    /// Route module config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
    /// Path to the FIB YAML file.
    #[arg(value_name = "PATH")]
    pub file: PathBuf,
}

#[derive(Debug, Clone, Parser)]
pub struct FibDeleteCmd {
    /// Route module config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Default, Parser)]
pub struct FibShowCmd {
    /// Show only IPv4 FIB entries.
    #[arg(long, short = '4', conflicts_with = "ipv6")]
    pub ipv4: bool,
    /// Show only IPv6 FIB entries.
    #[arg(long, short = '6')]
    pub ipv6: bool,
    /// Route config name (defaults to the only configuration).
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: Option<String>,
    /// Show each range as the CIDR prefixes that cover it.
    #[arg(long)]
    pub cidr: bool,
}

fn client(channel: LayeredChannel) -> RouteServiceClient<LayeredChannel> {
    RouteServiceClient::new(channel)
        .max_decoding_message_size(256 * 1024 * 1024)
        .max_encoding_message_size(256 * 1024 * 1024)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn config_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        Ok(client.list_configs(ListConfigsRequest {}).await?.into_inner().configs)
    })
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let ModeCmd::Fib(fib) = cmd.mode;
    let action = fib.action.unwrap_or_else(|| FibAction::Show(FibShowCmd::default()));

    // Prefixes are only a human rendering of the ranges: the JSON of show
    // always carries the wire ranges.
    if let FibAction::Show(show) = &action
        && show.cidr
        && cmd.globals.format == CommonFormat::Json
    {
        Cmd::command()
            .error(
                ClapErrorKind::ArgumentConflict,
                "--cidr cannot be used with '--format json', which always lists the ranges",
            )
            .exit();
    }

    let mut service = Service::connect_for(&cmd.globals.connection, action.verb(), SERVICE_NAME, client).await?;

    match action {
        FibAction::List => list_fibs(&mut service).await,
        FibAction::Show(cmd) => show_fib(&mut service, cmd).await,
        FibAction::Update(cmd) => update_fib(&mut service, cmd).await,
        FibAction::Delete(cmd) => delete_fib(&mut service, cmd).await,
    }
}

type RouteService = Service<RouteServiceClient<LayeredChannel>>;

async fn update_fib(service: &mut RouteService, cmd: FibUpdateCmd) -> Result<(), Error> {
    let config: FibConfig = yaml::load(&cmd.file).map_err(|err| service.invalid("update", err.to_string()))?;
    let entry_count = config.entries.len();
    let request = UpdateFibRequest {
        module_name: cmd.config_name.clone(),
        entries: config.entries,
    };
    service
        .unary("update", request, async |client, request| {
            client.update_fib(request).await
        })
        .await?;

    output::success(
        "update",
        format_args!("Updated config '{}' ({} entries).", cmd.config_name, entry_count),
    );
    Ok(())
}

async fn delete_fib(service: &mut RouteService, cmd: FibDeleteCmd) -> Result<(), Error> {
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

async fn list_fib_names(service: &mut RouteService, verb: &'static str) -> Result<Vec<String>, Error> {
    let response = service
        .unary(verb, ListConfigsRequest {}, async |client, request| {
            client.list_configs(request).await
        })
        .await?;
    Ok(response.configs)
}

async fn list_fibs(service: &mut RouteService) -> Result<(), Error> {
    let names = list_fib_names(service, "list").await?;

    output::data(
        || &names,
        || {
            display::print_names_with_hint(
                &names,
                format_args!("No FIB configurations found."),
                format_args!("create one with 'yanet-cli-route fib update --name <name> <path>'"),
            )
        },
    );
    Ok(())
}

async fn show_fib(service: &mut RouteService, cmd: FibShowCmd) -> Result<(), Error> {
    let config_name = match cmd.config_name {
        Some(name) => name,
        None => match list_fib_names(service, "show").await?.as_slice() {
            [name] => name.clone(),
            [] => {
                return Err(Error::new(
                    ErrorKind::NotFound,
                    "show",
                    service.endpoint(),
                    "No FIB configurations found.",
                ));
            }
            _ => {
                return Err(Error::invalid_argument("show", service.endpoint(), "Multiple FIB configurations exist.")
                    .with_hint("Run 'yanet-cli route fib list' and select one with 'yanet-cli route fib show --name <name>'."));
            }
        },
    };
    let request = ShowFibRequest {
        name: config_name.clone(),
        ipv4_only: cmd.ipv4,
        ipv6_only: cmd.ipv6,
    };

    let response = service
        .unary_with(
            "show",
            request,
            service.not_found("show", &format!("config '{config_name}'")),
            async |client, request| client.show_fib(request).await,
        )
        .await?;
    let entries = response.entries;

    output::paged(
        || &entries,
        || {
            if entries.is_empty() {
                output::empty(format_args!("No FIB entries found for '{config_name}'."));
                return;
            }

            print_fib(&entries, cmd.cidr);
        },
    );

    Ok(())
}

#[cfg(test)]
mod test {
    use core::net::IpAddr;

    use commonpb::pb::{IpRange, MacAddress};
    use netip::MacAddr;

    use super::*;

    fn ip_range(start: &str, end: &str) -> IpRange {
        IpRange::from((start.parse::<IpAddr>().unwrap(), end.parse::<IpAddr>().unwrap()))
    }

    fn mac(s: &str) -> MacAddress {
        MacAddress::from(s.parse::<MacAddr>().unwrap())
    }

    #[test]
    fn fib_config_yaml_round_trips_v4() {
        let yaml = "
entries:
  - range:
      start: 10.0.0.0
      end: 10.0.0.255
    nexthops:
      - dst_mac: aa:bb:cc:dd:ee:ff
        src_mac: 11:22:33:44:55:66
        device: eth0
";
        let config: FibConfig = serde_yaml::from_str(yaml).unwrap();

        assert_eq!(
            vec![routepb::FibEntry {
                range: Some(ip_range("10.0.0.0", "10.0.0.255")),
                nexthops: vec![routepb::FibNexthop {
                    dst_mac: Some(mac("aa:bb:cc:dd:ee:ff")),
                    src_mac: Some(mac("11:22:33:44:55:66")),
                    device: "eth0".to_owned(),
                    counter: String::new(),
                }],
            }],
            config.entries
        );
    }

    /// Only `start` needs quoting here: it is a plain YAML scalar ending in
    /// a bare `::` (as any IPv6 address abbreviated down to its `::` form
    /// is), which YAML parses as a nested mapping-value indicator, not
    /// string content -- a plain YAML quirk, not something this loader can
    /// special-case away. `end` doesn't end in `::`, so it would parse
    /// unquoted too; it's quoted here only to match.
    #[test]
    fn fib_config_yaml_round_trips_v6() {
        let yaml = r#"
entries:
  - range:
      start: "2001:db8::"
      end: "2001:db8::ff"
    nexthops:
      - dst_mac: aa:bb:cc:dd:ee:ff
        src_mac: 11:22:33:44:55:66
        device: eth0
"#;
        let config: FibConfig = serde_yaml::from_str(yaml).unwrap();

        assert_eq!(
            vec![routepb::FibEntry {
                range: Some(ip_range("2001:db8::", "2001:db8::ff")),
                nexthops: vec![routepb::FibNexthop {
                    dst_mac: Some(mac("aa:bb:cc:dd:ee:ff")),
                    src_mac: Some(mac("11:22:33:44:55:66")),
                    device: "eth0".to_owned(),
                    counter: String::new(),
                }],
            }],
            config.entries
        );
    }

    /// An entry can omit `nexthops` entirely -- `UpdateFibRequest`'s proto
    /// doc comment calls that a legitimate way to skip a range without
    /// displacing an earlier entry -- and still load, thanks to
    /// `build.rs`'s `#[serde(default)]` on that field.
    #[test]
    fn fib_config_yaml_entry_without_nexthops_defaults_to_empty() {
        let yaml = "
entries:
  - range:
      start: 10.0.0.0
      end: 10.0.0.255
";
        let config: FibConfig = serde_yaml::from_str(yaml).unwrap();

        assert_eq!(1, config.entries.len());
        assert!(config.entries[0].nexthops.is_empty());
    }

    /// A nexthop can omit `counter` entirely -- `FIBNexthop.counter`'s proto
    /// doc calls that the way to ask the server to generate the name itself
    /// -- and still load, thanks to `build.rs`'s `#[serde(default)]` on that
    /// field (the same treatment `FIBEntry.nexthops` gets above, needed here
    /// too since `counter` is a plain `String` rather than a message field
    /// that would default on its own).
    #[test]
    fn fib_config_yaml_nexthop_without_counter_defaults_to_empty() {
        let yaml = "
entries:
  - range:
      start: 10.0.0.0
      end: 10.0.0.255
    nexthops:
      - dst_mac: aa:bb:cc:dd:ee:ff
        src_mac: 11:22:33:44:55:66
        device: eth0
";
        let config: FibConfig = serde_yaml::from_str(yaml).unwrap();

        assert_eq!(1, config.entries[0].nexthops.len());
        assert_eq!("", config.entries[0].nexthops[0].counter);
    }

    /// A nexthop's `counter` key, when present, loads verbatim.
    #[test]
    fn fib_config_yaml_nexthop_with_counter_loads_given_name() {
        let yaml = "
entries:
  - range:
      start: 10.0.0.0
      end: 10.0.0.255
    nexthops:
      - dst_mac: aa:bb:cc:dd:ee:ff
        src_mac: 11:22:33:44:55:66
        device: eth0
        counter: nexthop_my-counter
";
        let config: FibConfig = serde_yaml::from_str(yaml).unwrap();

        assert_eq!("nexthop_my-counter", config.entries[0].nexthops[0].counter);
    }

    /// A malformed address in the file fails to load rather than silently
    /// producing a garbage `IpAddress` -- `commonpb`'s hand-written
    /// `Deserialize` impl rejects anything `FromStr` rejects.
    #[test]
    fn fib_config_yaml_malformed_address_fails_loudly() {
        let yaml = "
entries:
  - range:
      start: not-an-ip
      end: 10.0.0.255
";
        assert!(serde_yaml::from_str::<FibConfig>(yaml).is_err());
    }

    #[test]
    fn test_fib_config_yaml_ignores_module_name_field() {
        let yaml = "
module_name: foo
entries: []
";
        assert!(serde_yaml::from_str::<FibConfig>(yaml).unwrap().entries.is_empty());
    }

    #[test]
    fn test_fib_config_yaml_ignores_unknown_entry_fields() {
        let yaml = r#"
entries:
  - prefix: "10.0.0.0/24"
    nexthops: []
"#;
        let config = serde_yaml::from_str::<FibConfig>(yaml).unwrap();
        assert_eq!(1, config.entries.len());
        assert!(config.entries[0].range.is_none());
        assert!(config.entries[0].nexthops.is_empty());
    }
}
