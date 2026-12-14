//! CLI for YANET "route-mpls" module.

use std::path::PathBuf;

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod routemplspb {
    tonic::include_proto!("modules.route_mpls.controlplane.routemplspb.v1");
}

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use routemplspb::{
    CreateConfigRequest, DeleteConfigRequest, ListConfigsRequest, Rule, ShowConfigRequest,
    route_mpls_service_client::RouteMplsServiceClient, route_mpls_service_server::SERVICE_NAME,
};
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output, yaml,
};

/// Manages route-mpls module configs.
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
    /// Show the MPLS routes of a config.
    Show(RouteShowCmd),
    /// Replace the rules of a config with those of a YAML file, creating the
    /// config when it is missing.
    Create(RouteCreateCmd),
    /// Delete a config.
    Delete(RouteDeleteCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::List => "list",
            Self::Show(..) => "show",
            Self::Create(..) => "create",
            Self::Delete(..) => "delete",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct RouteShowCmd {
    /// Show only rules of IPv4 prefixes.
    #[arg(long, short = '4', conflicts_with = "ipv6")]
    pub ipv4: bool,
    /// Show only rules of IPv6 prefixes.
    #[arg(long, short = '6')]
    pub ipv6: bool,
    /// Route config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteCreateCmd {
    /// Route config name.
    #[arg(long = "name", short = 'n')]
    pub config_name: String,
    /// Path to the rules YAML file, in the shape `show` prints.
    #[arg(value_name = "PATH")]
    pub file: PathBuf,
}

/// Rules read from a YAML file in the shape `show` prints.
///
/// The `rules` key is required, so a misspelt key cannot replace a live
/// config with an empty one. An empty config is spelt `rules: []`.
///
/// Any other key is refused, except the `name` that `show` prints, which is
/// ignored in favour of `--name`.
#[derive(Debug, serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct RulesConfig {
    #[serde(default, rename = "name")]
    _name: serde::de::IgnoredAny,
    rules: Vec<Rule>,
}

#[derive(Debug, Clone, Parser)]
pub struct RouteDeleteCmd {
    /// Route config name.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(config_candidates))]
    pub config_name: String,
}

fn client(channel: LayeredChannel) -> RouteMplsServiceClient<LayeredChannel> {
    RouteMplsServiceClient::new(channel)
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
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::List => list_configs(&mut service).await,
        ModeCmd::Show(cmd) => show_config(&mut service, cmd).await,
        ModeCmd::Create(cmd) => create_config(&mut service, cmd).await,
        ModeCmd::Delete(cmd) => delete_config(&mut service, cmd).await,
    }
}

type RouteMplsService = Service<RouteMplsServiceClient<LayeredChannel>>;

async fn list_configs(service: &mut RouteMplsService) -> Result<(), Error> {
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
                format_args!("No route-mpls configurations found."),
                format_args!("create one with 'yanet-cli-route-mpls create --name <name> <path>'"),
            )
        },
    );

    Ok(())
}

async fn show_config(service: &mut RouteMplsService, cmd: RouteShowCmd) -> Result<(), Error> {
    let request = ShowConfigRequest {
        name: cmd.config_name.clone(),
        ipv4_only: cmd.ipv4,
        ipv6_only: cmd.ipv6,
    };
    let response = service
        .unary_with(
            "show",
            request,
            service.not_found("show", &format!("config '{}'", cmd.config_name)),
            async |client, request| client.show_config(request).await,
        )
        .await?;

    output::data(
        || &response,
        || {
            print!(
                "{}",
                serde_yaml::to_string(&response).expect("route-mpls config YAML serialization must not fail")
            );

            if response.rules.is_empty() {
                output::empty(format_args!("No route-mpls rules found for '{}'.", cmd.config_name));
            }
        },
    );

    Ok(())
}

async fn create_config(service: &mut RouteMplsService, cmd: RouteCreateCmd) -> Result<(), Error> {
    let config: RulesConfig = yaml::load(&cmd.file).map_err(|err| service.invalid("create", err.to_string()))?;
    let rule_count = config.rules.len();
    let request = CreateConfigRequest {
        name: cmd.config_name.clone(),
        rules: config.rules,
    };
    service
        .unary("create", request, async |client, request| {
            client.create_config(request).await
        })
        .await?;

    output::success(
        "create",
        format_args!("Replaced config '{}' ({} rules).", cmd.config_name, rule_count),
    );

    Ok(())
}

async fn delete_config(service: &mut RouteMplsService, cmd: RouteDeleteCmd) -> Result<(), Error> {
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

#[cfg(test)]
mod tests {
    use core::net::IpAddr;

    use commonpb::pb::IpPrefix;

    use super::*;
    use crate::routemplspb::{NextHop, ShowConfigResponse};

    fn tunnel_rule(prefix: &str, destination: &str, label: u32) -> Rule {
        Rule {
            prefix: Some(prefix.parse::<IpPrefix>().unwrap()),
            nexthop: Some(NextHop {
                kind: routemplspb::ActionKind::Tunnel.into(),
                label,
                source_ip: Some("192.0.2.254".parse::<IpAddr>().unwrap().into()),
                destination_ip: Some(destination.parse::<IpAddr>().unwrap().into()),
                weight: 3,
                counter: String::new(),
            }),
        }
    }

    #[test]
    fn test_rules_config_reads_omitted_scalars_as_zero() {
        let yaml = r#"
rules:
  - prefix: 10.0.0.0/24
    nexthop:
      source_ip: 192.0.2.254
      destination_ip: 203.0.113.1
      weight: 1
"#;
        let config: RulesConfig = serde_yaml::from_str(yaml).unwrap();

        assert_eq!(
            vec![Rule {
                prefix: Some("10.0.0.0/24".parse::<IpPrefix>().unwrap()),
                nexthop: Some(NextHop {
                    kind: 0,
                    label: 0,
                    source_ip: Some("192.0.2.254".parse::<IpAddr>().unwrap().into()),
                    destination_ip: Some("203.0.113.1".parse::<IpAddr>().unwrap().into()),
                    weight: 1,
                    counter: String::new(),
                }),
            }],
            config.rules
        );
    }

    #[test]
    fn test_rules_config_without_weight_is_refused() {
        let yaml = r#"
rules:
  - prefix: 10.0.0.0/24
    nexthop:
      source_ip: 192.0.2.254
      destination_ip: 203.0.113.1
      label: 100
"#;
        let err = serde_yaml::from_str::<RulesConfig>(yaml).unwrap_err();

        assert!(err.to_string().contains("missing field `weight`"), "{err}");
    }

    #[test]
    fn test_rules_config_reads_show_output() {
        let rules = vec![
            tunnel_rule("10.0.0.0/24", "203.0.113.1", 100),
            tunnel_rule("2001:db8:1::/48", "2001:db8::1", 200),
        ];
        let shown = serde_yaml::to_string(&ShowConfigResponse {
            name: "mpls0".to_owned(),
            rules: rules.clone(),
        })
        .unwrap();

        let config: RulesConfig = serde_yaml::from_str(&shown).unwrap();

        assert_eq!(rules, config.rules);
    }

    #[test]
    fn test_rules_config_without_rules_is_refused() {
        let err = serde_yaml::from_str::<RulesConfig>("name: mpls0\n").unwrap_err();

        assert!(err.to_string().contains("missing field `rules`"), "{err}");
    }

    #[test]
    fn test_rules_config_with_misspelt_rules_is_refused() {
        let err = serde_yaml::from_str::<RulesConfig>("rules: []\nrule: []\n").unwrap_err();

        assert!(err.to_string().contains("unknown field `rule`"), "{err}");
    }

    #[test]
    fn test_rules_config_with_misspelt_label_is_refused() {
        let yaml = r#"
rules:
  - prefix: 10.0.0.0/24
    nexthop:
      source_ip: 192.0.2.254
      destination_ip: 203.0.113.1
      lable: 100
      weight: 1
"#;
        let err = serde_yaml::from_str::<RulesConfig>(yaml).unwrap_err();

        assert!(err.to_string().contains("unknown field `lable`"), "{err}");
    }

    #[test]
    fn test_rules_config_with_misspelt_rule_key_is_refused() {
        let yaml = r#"
rules:
  - prefix: 10.0.0.0/24
    next_hop:
      source_ip: 192.0.2.254
      destination_ip: 203.0.113.1
      weight: 1
"#;
        let err = serde_yaml::from_str::<RulesConfig>(yaml).unwrap_err();

        assert!(err.to_string().contains("unknown field `next_hop`"), "{err}");
    }

    #[test]
    fn test_rules_config_with_empty_rules_is_empty() {
        let config: RulesConfig = serde_yaml::from_str("rules: []\n").unwrap();

        assert_eq!(Vec::<Rule>::new(), config.rules);
    }
}
