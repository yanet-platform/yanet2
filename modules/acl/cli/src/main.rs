use core::fmt::Write;
use std::collections::HashMap;

use args::{CountersMode, DeleteCmd, MetricsRulesCmd, ModeCmd, RuleCountersCmd, ShowCmd, UpdateCmd};
use clap::{CommandFactory, Parser, error::ErrorKind};
use clap_complete::engine::CompletionCandidate;
use config::{ACLConfig, Rule};
use flatbuffers::{ForwardsUOffset, Vector};
use ipfw::RuleLine;
use metric_wire::{
    metrics_service_client::MetricsServiceClient, metrics_service_server::SERVICE_NAME as METRICS_SERVICE_NAME,
};
use tabled::builder::Builder;
use tokio::try_join;
use tonic::codec::CompressionEncoding;
use wire::{
    acl_service_client::AclServiceClient,
    acl_service_server::SERVICE_NAME as ACL_SERVICE_NAME,
    common::{commonfb::v_1 as net, filterfb::v_1 as filter},
    modules::acl::controlplane::aclfb::v_1 as fb,
};
use ync::{
    GlobalArgs,
    client::{Connection, ConnectionArgs, LayeredChannel, Service, resolve_label},
    completion, display,
    errors::Error,
    metrics,
    output::{self, CommonFormat, Paint, Painted},
    yaml,
};

mod args;
mod config;
mod ipfw;
mod rpc;

mod wire {
    include!(concat!(env!("OUT_DIR"), "/acl_client.rs"));
}

mod metric_wire {
    include!(concat!(env!("OUT_DIR"), "/metrics_client.rs"));
}

struct RuleCounterRow<'a> {
    location: [&'a str; 5],
    counter: &'a str,
    packets: Option<u64>,
    bytes: Option<u64>,
}

/// Pair packet and byte totals by position and counter in first-seen order.
fn rule_counter_rows(metrics: metrics_client::Metrics<'_>) -> Vec<RuleCounterRow<'_>> {
    let mut rows = Vec::new();
    let mut index = HashMap::new();

    for metric in metrics {
        let label = |name| metric.label_value(name).unwrap_or_default();
        let counter = label("counter");
        if counter.is_empty() {
            continue;
        }

        let location = ["config", "device", "pipeline", "function", "chain"].map(label);
        let position = *index.entry((location, counter)).or_insert_with(|| {
            rows.push(RuleCounterRow {
                location,
                counter,
                packets: None,
                bytes: None,
            });
            rows.len() - 1
        });

        let row = &mut rows[position];
        let value = metric.value_as_counter().expect("expected a rule counter").value();
        let name = metric.name().unwrap_or_default();
        if name.ends_with("_packets") {
            row.packets = Some(value);
        } else if name.ends_with("_bytes") {
            row.bytes = Some(value);
        }
    }

    rows
}

/// Group locations in order of first appearance, preserving counter order.
fn print_rule_counter_groups<'a>(rows: impl IntoIterator<Item = RuleCounterRow<'a>>) {
    let mut groups = Vec::new();
    let mut index = HashMap::new();
    for row in rows {
        let group = *index.entry(row.location).or_insert_with(|| {
            groups.push(Vec::new());
            groups.len() - 1
        });
        groups[group].push(row);
    }

    for rows in groups {
        let [config, device, pipeline, function, chain] = rows[0].location;
        println!(
            "ACL RULE COUNTERS  config={config} device={device} pipeline={pipeline} function={function} chain={chain}"
        );
        println!();

        print_counter_table(&rows);
        println!();
    }
}

/// Omit a column only when every counter in the group lacks that total.
fn print_counter_table(rows: &[RuleCounterRow<'_>]) {
    let packets = rows.iter().any(|row| row.packets.is_some());
    let bytes = rows.iter().any(|row| row.bytes.is_some());
    if !packets && !bytes {
        return;
    }

    let header = [Some("Counter"), packets.then_some("Packets"), bytes.then_some("Bytes")];
    let mut builder = Builder::with_capacity(rows.len() + 1, header.iter().flatten().count());
    builder.push_record(header.into_iter().flatten());
    let format_total = |total: Option<u64>| total.map_or_else(|| "-".to_owned(), metrics::format_number);
    for row in rows {
        let cells = [
            Some(row.counter.to_owned()),
            packets.then(|| format_total(row.packets)),
            bytes.then(|| format_total(row.bytes)),
        ];
        builder.push_record(cells.into_iter().flatten());
    }
    display::print_table(builder.build());
}

/// Prints numbered `add` lines, with counters summed over positions: `-` for
/// a rule no count action moves, only counted rules in the nonzero mode.
fn print_rules(
    rules: Vector<'_, ForwardsUOffset<fb::Rule<'_>>>,
    counters: Option<(fb::GetRulesCountersResponse<'_>, CountersMode)>,
) {
    let colored = output::is_colored() && output::stdout_is_terminal();
    let width = digits(rules.len().saturating_sub(1) as u64);

    let Some((counters, mode)) = counters else {
        for (idx, rule) in rules.iter().enumerate() {
            println!(
                "{:>width$}  {}",
                Paint::Dim.when(colored, idx),
                RuleLine::new(&Rule::from(rule), colored)
            );
        }
        return;
    };

    let mut totals: HashMap<&str, (u64, u64)> = HashMap::new();
    for counter in counters.counters().unwrap_or_default() {
        let total = totals.entry(counter.counter().unwrap_or_default()).or_default();
        total.0 = total.0.saturating_add(counter.packets());
        total.1 = total.1.saturating_add(counter.bytes());
    }

    let mut implicit = String::new();
    let cells = rules
        .iter()
        .enumerate()
        .map(|(idx, rule)| {
            let actions = rule.actions().unwrap_or_default();
            let cell = ipfw::counts(actions.iter().map(|action| action.kind())).then(|| {
                let name = rule.counter().unwrap_or_default();
                let name = if name.is_empty() {
                    implicit.clear();
                    write!(implicit, "rule {idx}").expect("writing to a string does not fail");
                    implicit.as_str()
                } else {
                    name
                };
                totals.get(name).copied().unwrap_or_default()
            });
            (idx, cell)
        })
        .filter(|(_, cell)| mode == CountersMode::All || cell.is_some_and(|(packets, _)| packets > 0))
        .collect::<Vec<_>>();

    if cells.is_empty() {
        output::empty(format_args!("No rule has counted a packet."));
        return;
    }

    let packets_width = cells
        .iter()
        .filter_map(|(_, cell)| *cell)
        .map(|(packets, _)| digits(packets))
        .fold("packets".len(), usize::max);
    let bytes_width = cells
        .iter()
        .filter_map(|(_, cell)| *cell)
        .map(|(_, bytes)| digits(bytes))
        .fold("bytes".len(), usize::max);

    println!(
        "{:>width$}  {:>packets_width$}  {:>bytes_width$}  {}",
        Paint::Dim.when(colored, "#"),
        Paint::Dim.when(colored, "packets"),
        Paint::Dim.when(colored, "bytes"),
        Paint::Dim.when(colored, "rule"),
    );
    for (idx, cell) in cells {
        let rule = Rule::from(rules.get(idx));
        let line = RuleLine::new(&rule, colored);
        match cell {
            None => println!(
                "{:>width$}  {:>packets_width$}  {:>bytes_width$}  {line}",
                Paint::Dim.when(colored, idx),
                Paint::Dim.when(colored, "-"),
                Paint::Dim.when(colored, "-"),
            ),
            Some((packets, bytes)) => {
                let paint = (colored && packets == 0).then_some(Paint::Dim);
                println!(
                    "{:>width$}  {:>packets_width$}  {:>bytes_width$}  {line}",
                    Paint::Dim.when(colored, idx),
                    Painted::new(paint, packets),
                    Painted::new(paint, bytes),
                );
            }
        }
    }
}

/// Returns the number of decimal digits of a value.
fn digits(value: u64) -> usize {
    value.checked_ilog10().map_or(1, |log| log as usize + 1)
}

/// Manages acl module configs.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
pub struct Cmd {
    #[clap(subcommand)]
    pub mode: ModeCmd,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

fn client(channel: LayeredChannel) -> AclServiceClient<LayeredChannel> {
    AclServiceClient::new(channel)
        .max_decoding_message_size(256 * 1024 * 1024)
        .max_encoding_message_size(256 * 1024 * 1024)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

fn metrics_client(channel: LayeredChannel) -> MetricsServiceClient<LayeredChannel> {
    MetricsServiceClient::new(channel)
        .max_decoding_message_size(256 * 1024 * 1024)
        .max_encoding_message_size(256 * 1024 * 1024)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

pub struct ACLService {
    service: Service<AclServiceClient<LayeredChannel>>,
    /// A second client over the same channel, for a call running concurrently
    /// with the first.
    concurrent: Service<AclServiceClient<LayeredChannel>>,
    metrics: Service<MetricsServiceClient<LayeredChannel>>,
}

impl ACLService {
    pub async fn new(connection: &ConnectionArgs, action: &'static str) -> Result<Self, Error> {
        let conn = Connection::connect_for(connection, action).await?;
        let service = Service::new(&conn, ACL_SERVICE_NAME, client);
        let concurrent = Service::new(&conn, ACL_SERVICE_NAME, client);
        let metrics = Service::new(&conn, METRICS_SERVICE_NAME, metrics_client);

        Ok(Self { service, concurrent, metrics })
    }

    pub async fn list_configs(&mut self) -> Result<(), Error> {
        let response = self
            .service
            .unary("list", rpc::list(), async |client, request| {
                client.list_configs(request).await
            })
            .await?;

        let configs = response.root().configs().unwrap_or_default();
        output::data(
            || configs,
            || {
                display::print_names_with_hint(
                    configs,
                    format_args!("No ACL configurations found."),
                    format_args!("create one with 'yanet-cli-acl update --name <name> <path>'"),
                )
            },
        );

        Ok(())
    }

    pub async fn show_config(&mut self, cmd: ShowCmd) -> Result<(), Error> {
        let progress = if cmd.counters.is_some() {
            output::progress(format_args!(
                "Loading config '{}' and its rule counters",
                cmd.config_name
            ))
        } else {
            output::progress(format_args!("Loading config '{}'", cmd.config_name))
        };

        // The rules and their counters load at once, as a large config
        // takes seconds for each.
        let (service, concurrent) = (&mut self.service, &mut self.concurrent);
        let not_found = service.not_found("show", &format!("config '{}'", cmd.config_name));
        let config = service.unary_with(
            "show",
            rpc::show(&cmd.config_name),
            not_found,
            async |client, request| client.show_config(request).await,
        );
        let counters = async {
            if cmd.counters.is_none() {
                return Ok(None);
            }

            let request = rpc::counters(&cmd.config_name);
            let not_found = concurrent.not_found("show", &format!("config '{}'", cmd.config_name));
            concurrent
                .unary_with("show", request, not_found, async |client, request| {
                    client.get_rules_counters(request).await
                })
                .await
                .map(Some)
        };

        let loaded = try_join!(config, counters);
        drop(progress);
        let (response, counters) = loaded?;
        let counters = counters.as_ref().map(|message| message.root());
        let response = response.root();

        output::paged(
            || response,
            || {
                let rules = response.rules().unwrap_or_default();
                if rules.is_empty() {
                    output::empty_with_hint(
                        format_args!("No ACL rules found for '{}'.", cmd.config_name),
                        format_args!("create one with 'yanet-cli-acl update --name <name> <path>'"),
                    );
                    return;
                }

                print_rules(rules, counters.zip(cmd.counters));
            },
        );

        Ok(())
    }

    pub async fn delete_config(&mut self, cmd: DeleteCmd) -> Result<(), Error> {
        let request = rpc::delete(&cmd.config_name);
        self.service
            .unary_with(
                "delete",
                request,
                self.service
                    .not_found("delete", &format!("config '{}'", cmd.config_name)),
                async |client, request| client.delete_config(request).await,
            )
            .await?;

        output::success("delete", format_args!("Deleted config '{}'.", cmd.config_name));

        Ok(())
    }

    pub async fn update_config(&mut self, cmd: UpdateCmd, config: ACLConfig) -> Result<(), Error> {
        let rule_count = config.rules.len();

        // A flag wins for that field whenever it is passed, even as an
        // explicit empty value: an empty map name declares no link, so
        // `--map-name-v4 ''` clears a name the YAML carries. Absent
        // flags fall back to the YAML fields.
        let request = rpc::update(
            &config,
            cmd.map_name_v4
                .as_deref()
                .or(config.fwtable_name_v4.as_deref())
                .unwrap_or_default(),
            cmd.map_name_v6
                .as_deref()
                .or(config.fwtable_name_v6.as_deref())
                .unwrap_or_default(),
        );
        self.service
            .unary("update", request, async |client, request| {
                client.update_config(request).await
            })
            .await?;

        output::success(
            "update",
            format_args!("Updated config '{}' ({} rules).", cmd.config_name, rule_count),
        );

        Ok(())
    }

    pub async fn rule_counters(&mut self, cmd: RuleCountersCmd) -> Result<(), Error> {
        let request = rpc::counters(cmd.config_name.as_deref().unwrap_or_default());
        let resource = cmd.config_name.as_ref().map(|name| format!("config '{name}'"));
        let response = self
            .service
            .unary_with(
                "rule-counters",
                request,
                self.service
                    .not_found("rule-counters", resource.as_deref().unwrap_or("requested config")),
                async |client, request| client.get_rules_counters(request).await,
            )
            .await?;

        let counters = response.root().counters().unwrap_or_default();
        output::data(
            || counters,
            || {
                if counters.is_empty() {
                    match cmd.config_name.as_deref() {
                        Some(name) => output::empty(format_args!("No rule counters found for '{name}'.")),
                        None => output::empty(format_args!("No rule counters found.")),
                    }
                    return;
                }

                print_rule_counter_groups(counters.iter().map(|entry| RuleCounterRow {
                    location: [
                        entry.config().unwrap_or_default(),
                        entry.device().unwrap_or_default(),
                        entry.pipeline().unwrap_or_default(),
                        entry.function().unwrap_or_default(),
                        entry.chain().unwrap_or_default(),
                    ],
                    counter: entry.counter().unwrap_or_default(),
                    packets: Some(entry.packets()),
                    bytes: Some(entry.bytes()),
                }));
            },
        );

        Ok(())
    }

    pub async fn metrics_rules(&mut self, cmd: MetricsRulesCmd) -> Result<(), Error> {
        let request = rpc::metrics_rules(&cmd);
        let response = self
            .metrics
            .unary("metrics-rules", request, async |client, request| {
                client.get_metrics_rules(request).await
            })
            .await?;

        let metrics = metrics_client::counters(&response)
            .ok_or_else(|| tonic::Status::internal("expected a rule counter"))
            .map_err(self.metrics.status("metrics-rules"))?;

        output::data(
            || metrics,
            || {
                if metrics.is_empty() {
                    match cmd.config_name.as_deref() {
                        Some(name) => output::empty(format_args!("No ACL rule metrics found for '{name}'.")),
                        None => output::empty(format_args!("No ACL rule metrics found.")),
                    }
                    return;
                }

                print_rule_counter_groups(rule_counter_rows(metrics))
            },
        );

        Ok(())
    }
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();

    // Counters are columns of the human rules, the JSON of show stays the
    // config document update reads.
    if let ModeCmd::Show(show) = &cmd.mode
        && show.counters.is_some()
        && cmd.globals.format == CommonFormat::Json
    {
        Cmd::command()
            .error(
                ErrorKind::ArgumentConflict,
                "--counters cannot be used with '--format json', use 'yanet-cli-acl rule-counters --format json'",
            )
            .exit();
    }

    // The update file is read and bound before the connection, so bad local
    // input fails the same with or without a reachable gateway.
    let update = match &cmd.mode {
        ModeCmd::Update(update) => {
            let endpoint = resolve_label(&cmd.globals.connection, action)?;
            let mut config: ACLConfig = yaml::load(&update.file)
                .map_err(|err| Error::invalid_argument("update", endpoint.clone(), err.to_string()))?;
            yaml::bind_name(&mut config.name, &update.config_name)
                .map_err(|err| Error::invalid_argument("update", endpoint, err))?;
            Some(config)
        }
        _ => None,
    };

    let mut service = ACLService::new(&cmd.globals.connection, action).await?;
    match cmd.mode {
        ModeCmd::List => service.list_configs().await,
        ModeCmd::Delete(cmd) => service.delete_config(cmd).await,
        ModeCmd::Update(cmd) => {
            let config = update.expect("prepared for the update mode");
            service.update_config(cmd, config).await
        }
        ModeCmd::Show(cmd) => service.show_config(cmd).await,
        ModeCmd::MetricsRules(cmd) => service.metrics_rules(cmd).await,
        ModeCmd::RuleCounters(cmd) => service.rule_counters(cmd).await,
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn config_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        let response = client.list_configs(rpc::list()).await?.into_inner();
        Ok(response
            .root()
            .configs()
            .unwrap_or_default()
            .iter()
            .map(str::to_owned)
            .collect())
    })
}

#[cfg(test)]
mod test {
    use core::assert_matches;

    use flatbuffers::FlatBufferBuilder;
    use metrics_client::{Response, counters};
    use ync::rpc::Decode;

    use super::*;

    /// Builds a verified response with all positions on the same chain.
    fn rule_metrics<const N: usize>(entries: [(&str, &str, &str, u64); N]) -> Response {
        use metrics_client::fb;

        let mut builder = FlatBufferBuilder::new();
        let metrics = entries.map(|(name, config, counter, value)| {
            let labels = [
                ("config", config),
                ("device", "port0"),
                ("pipeline", "p"),
                ("function", "f"),
                ("chain", "c"),
                ("counter", counter),
            ]
            .map(|(name, value)| {
                let name = builder.create_string(name);
                let value = builder.create_string(value);
                fb::Label::create(&mut builder, &fb::LabelArgs { name: Some(name), value: Some(value) })
            });
            let name = builder.create_string(name);
            let labels = builder.create_vector(&labels);
            let counter = fb::Counter::create(&mut builder, &fb::CounterArgs { value });
            fb::Metric::create(
                &mut builder,
                &fb::MetricArgs {
                    name: Some(name),
                    labels: Some(labels),
                    value_type: fb::Value::Counter,
                    value: Some(counter.as_union_value()),
                },
            )
        });
        let metrics = builder.create_vector(&metrics);
        let root = fb::GetMetricsResponse::create(&mut builder, &fb::GetMetricsResponseArgs { metrics: Some(metrics) });
        builder.finish_minimal(root);
        Response::decode_message(builder.finished_data().to_vec().into()).unwrap()
    }

    #[test]
    fn test_rule_counter_rows_pairs_totals_in_first_seen_order() {
        let response = rule_metrics([
            ("acl_rule_packets", "test", "svc_counter", 3),
            ("acl_rule_bytes", "test", "svc_counter", 300),
            ("acl_rule_packets", "test", "other", 1),
        ]);

        let rows = rule_counter_rows(counters(&response).unwrap());

        assert_eq!(2, rows.len());
        assert_eq!("svc_counter", rows[0].counter);
        assert_eq!(Some(3), rows[0].packets);
        assert_eq!(Some(300), rows[0].bytes);
        assert_eq!("other", rows[1].counter);
        assert_eq!(Some(1), rows[1].packets);
        assert_eq!(None, rows[1].bytes);
    }

    #[test]
    fn test_rule_counter_rows_keep_totals_beyond_f64_precision() {
        let exact = (1_u64 << 53) + 1;
        let response = rule_metrics([("acl_rule_bytes", "test", "svc_counter", exact)]);

        let rows = rule_counter_rows(counters(&response).unwrap());

        assert_eq!(Some(exact), rows[0].bytes);
    }

    #[test]
    fn test_rule_counter_rows_keep_positions_whose_names_carry_field_markers() {
        let response = rule_metrics([
            ("acl_rule_packets", "a device=b", "svc_counter", 1),
            ("acl_rule_packets", "a", "svc_counter", 2),
        ]);

        let rows = rule_counter_rows(counters(&response).unwrap());

        assert_eq!(2, rows.len(), "two positions must not collapse into one row");
        assert_eq!(Some(1), rows[0].packets);
        assert_eq!(Some(2), rows[1].packets);
    }

    #[test]
    fn deserialize_fixture_acl_yaml() {
        let content = include_str!("../../../../tests/functional/testdata/acl.yaml");
        let config: ACLConfig = serde_yaml::from_str(content).expect("acl.yaml fixture must deserialize");
        assert!(!config.rules.is_empty());
    }

    #[test]
    fn deserialize_fixture_acl_fwstate_yaml() {
        let content = include_str!("../../../../tests/functional/testdata/acl+fwstate.yaml");
        let config: ACLConfig = serde_yaml::from_str(content).expect("acl+fwstate.yaml fixture must deserialize");
        assert!(!config.rules.is_empty());
    }

    #[test]
    fn test_acl_config_ignores_legacy_sync_config() {
        let config = serde_yaml::from_str::<ACLConfig>("rules: []\nsync_config: {}\n").unwrap();

        assert!(config.rules.is_empty());
    }

    #[test]
    fn test_counts_stops_at_the_first_terminal_action() {
        use fb::ActionKind;

        assert!(ipfw::counts([ActionKind::Count, ActionKind::Pass].into_iter()));
        assert!(!ipfw::counts([ActionKind::Deny, ActionKind::Count].into_iter()));
        assert!(!ipfw::counts([ActionKind::Pass, ActionKind::Count].into_iter()));
        assert!(!ipfw::counts(core::iter::empty()));
    }

    #[test]
    fn test_layer_conditions_round_trip() {
        let yaml = r#"
rules:
  - kind: RULE_KIND_L3
    actions: [{kind: ACTION_KIND_PASS}]
    sources4: [10.0.0.0/8]
    destinations4: [0.0.0.0/0]
    fragment: {kind: 2}
    proto_ranges: [{from: 17, to: 17}]
  - kind: RULE_KIND_L4
    transports: [{tcp: {syn: true, ack: false}}, {udp: {}}, {icmp: {types: {values: [8]}}}, {icmpv6: {}}]
"#;
        let config: ACLConfig = serde_yaml::from_str(yaml).unwrap();
        let line = RuleLine::new(&config.rules[0], false).to_string();
        assert!(line.contains("udp from 10.0.0.0/8 to any"), "{line}");
        let saved = serde_yaml::to_string(&config).unwrap();
        let restored: ACLConfig = serde_yaml::from_str(&saved).unwrap();
        assert_eq!(config.rules, restored.rules);
        for invalid in ["{udp: {}, tcp: {}}", "{any: {}}", "{icmp: {types: {values: [256]}}}"] {
            assert_matches!(serde_yaml::from_str::<config::Transport>(invalid), Err(_));
        }
    }

    /// Verifies that L3 needs a complete address pair, L4 also needs
    /// protocols and L2 can match all devices.
    #[test]
    fn test_declared_layers_preserve_empty_conditions() {
        let yaml = r#"
rules:
  - kind: RULE_KIND_L3
    sources4: [10.0.0.0/8]
  - kind: RULE_KIND_L3
    sources4: [10.0.0.0/8]
    destinations4: [0.0.0.0/0]
    proto_ranges: [{from: 0, to: 255}]
  - kind: RULE_KIND_L4
    sources4: [10.0.0.0/8]
    destinations4: [0.0.0.0/0]
  - kind: RULE_KIND_L2
  - kind: RULE_KIND_L2
    devices: [{name: kni0.802}]
"#;
        let config: ACLConfig = serde_yaml::from_str(yaml).unwrap();
        let line = |idx: usize| RuleLine::new(&config.rules[idx], false).to_string();
        assert!(line(0).contains("to none"));
        assert!(line(1).contains("ip from 10.0.0.0/8 to any"));
        assert!(line(2).contains("none from"));
        assert!(line(3).contains("layer2"));
        assert!(line(4).contains("layer2 via kni0.802"));
    }

    #[test]
    fn test_rules_yaml_requires_explicit_kind() {
        for text in ["rules: [{}]", "rules: [{kind: RULE_KIND_UNSPECIFIED}]"] {
            assert_matches!(serde_yaml::from_str::<ACLConfig>(text), Err(_));
        }
    }

    #[test]
    fn test_rules_yaml_typed_network_lists_parse() {
        let yaml = r#"
rules:
  - kind: RULE_KIND_L3
    actions:
      - kind: ACTION_KIND_PASS
    sources4:
      - 192.0.2.0/24
      - 192.0.3.1/255.255.255.255
    sources6:
      - 2001:db8::/32
      - "2001:db8::/ffff:ffff:ffff:0:ffff::"
    destinations4:
      - 0.0.0.0/0
    destinations6:
      - "::/::"
"#;
        let config: ACLConfig = serde_yaml::from_str(yaml).expect("typed network lists must parse");

        let rule = &config.rules[0];
        assert_eq!(2, rule.sources4.len());
        assert_eq!(2, rule.sources6.len());
        assert_eq!(1, rule.destinations4.len());
        assert_eq!(1, rule.destinations6.len());
    }
}
