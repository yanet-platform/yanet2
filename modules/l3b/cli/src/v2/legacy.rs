use core::net::IpAddr;
use std::{
    collections::{HashMap, HashSet},
    env,
    process::ExitCode,
};

use clap::Parser;
use serde_json::Value;
use ync::{GlobalArgs, errors::Error};

use super::{
    DEFAULT_EXPORT_BYTES, ModuleConfigExport, V2Service, VsExport, address_text, check_real_state, continuation,
    inventory_rows, pb,
};

/// Manage YANET1 balancer services and real servers.
#[derive(Parser)]
#[command(version=ync::version())]
pub struct Cmd {
    #[command(flatten)]
    pub globals: GlobalArgs,
    #[command(subcommand)]
    command: Option<Command>,
}

#[derive(Parser)]
enum Command {
    /// List VIP prefixes with administratively enabled real servers.
    Announce,
    /// List live sessions matching MODULE [VIP [PROTO [VPORT [RIP [RPORT]]]]].
    State {
        #[arg(required=true, num_args=1..=6)]
        filters: Vec<String>,
    },
    /// List services matching MODULE [VIP [PROTO [VPORT]]].
    Service {
        #[arg(required=true, num_args=1..=4)]
        filters: Vec<String>,
    },
    /// List MODULE [VIP PROTO VPORT RIP RPORT], enable/disable a real or flush changes.
    #[command(
        after_help = "real enable MODULE VIP PROTO VPORT RIP RPORT [WEIGHT]\nreal disable MODULE VIP PROTO VPORT RIP RPORT\nreal flush"
    )]
    Real {
        #[arg(required=true, num_args=1..=8)]
        args: Vec<String>,
    },
}

#[derive(PartialEq, Eq)]
enum View {
    Summary,
    Service,
    Real,
    State,
    Announce,
}

impl View {
    fn header(&self) -> &'static [&'static str] {
        match self {
            Self::Summary => &[
                "module",
                "services",
                "reals_enabled",
                "reals",
                "connections",
                "next_module",
            ],
            Self::Announce => &["module", "announces"],
            Self::State => &[
                "module",
                "virtual_ip",
                "proto",
                "virtual_port",
                "real_ip",
                "real_port",
                "client_ip",
                "client_port",
                "created",
                "last_seen",
            ],
            Self::Service => &[
                "module",
                "virtual_ip",
                "proto",
                "virtual_port",
                "scheduler",
                "connections",
                "packets",
                "bytes",
                "version",
            ],
            Self::Real => &[
                "module",
                "virtual_ip",
                "proto",
                "virtual_port",
                "scheduler",
                "real_ip",
                "real_port",
                "enabled",
                "weight",
                "connections",
                "packets",
                "bytes",
                "version",
            ],
        }
    }
}

pub async fn run(cmd: Cmd) -> Result<ExitCode, Error> {
    match execute(cmd).await {
        Ok(()) => Ok(ExitCode::SUCCESS),
        Err(err) => {
            eprintln!("error: {}", err.message());
            Ok(ExitCode::FAILURE)
        }
    }
}

async fn execute(cmd: Cmd) -> Result<(), Error> {
    let (view, mut args) = match cmd.command {
        None => (View::Summary, vec!["any".into()]),
        Some(Command::Announce) => (View::Announce, vec!["any".into()]),
        Some(Command::State { filters }) => (View::State, filters),
        Some(Command::Service { filters }) => (View::Service, filters),
        Some(Command::Real { args }) => (View::Real, args),
    };
    let real = view == View::Real;
    let action = match (real, args[0].as_str()) {
        (true, "flush") => "flush-reals",
        (true, "enable" | "disable") => "stage-real",
        _ => "list-module-configs",
    };
    let mut client = V2Service::new(&cmd.globals.connection, action).await?;
    if action == "flush-reals" {
        if args.len() != 1 {
            return Err(client.invalid(action, "flush takes no arguments".into()));
        }
        client
            .service
            .client()
            .flush_reals(pb::FlushRealsRequest {})
            .await
            .map_err(client.service.status(action))?;
        return Ok(());
    }
    let change = if action == "stage-real" {
        let enabled = args.remove(0) == "enable";
        let weight = if enabled && args.len() == 7 {
            Some(
                args.pop()
                    .unwrap()
                    .parse::<u32>()
                    .map_err(|_| client.invalid(action, "invalid weight".into()))?,
            )
        } else {
            None
        };
        if args.len() != 6 || args[0] == "any" {
            return Err(client.invalid(action, "expected MODULE VIP PROTO VPORT RIP RPORT".into()));
        }
        Some((enabled, weight))
    } else {
        if args.len() > 6 {
            return Err(client.invalid(action, "too many real filters".into()));
        }
        None
    };
    for (i, arg) in args.iter_mut().enumerate() {
        if arg == "any" {
            continue;
        }
        match i {
            1 | 4 => {
                *arg = arg
                    .parse::<IpAddr>()
                    .map_err(|_| client.invalid(action, "invalid IP address".into()))?
                    .to_string()
            }
            2 if !matches!(arg.as_str(), "tcp" | "udp") => {
                return Err(client.invalid(action, "expected tcp or udp".into()));
            }
            3 | 5 => {
                *arg = arg
                    .parse::<u16>()
                    .map_err(|_| client.invalid(action, "invalid port".into()))?
                    .to_string()
            }
            _ => {}
        }
    }
    let matches = |index: usize, value: &str| {
        args.get(index)
            .is_none_or(|arg| arg == value || (arg == "any" && (change.is_none() || value == "n/s")))
    };
    let json = matches!(cmd.globals.format, ync::output::CommonFormat::Json)
        || env::var("YANET_FORMAT").as_deref() == Ok("json");
    let keys = env::var("YANET_FORMAT_KEYS").unwrap_or_default();
    if change.is_none() && json && keys.split_terminator(',').count() > 128 {
        return Err(client.invalid(action, "YANET_FORMAT_KEYS exceeds 128 levels".into()));
    }
    let mut modules = vec![];
    if args[0] == "any" {
        let mut request = pb::ListModuleConfigsRequest::default();
        let mut seen = HashSet::new();
        loop {
            let page = client
                .service
                .client()
                .list_module_configs(request.clone())
                .await
                .map_err(client.service.status(action))?
                .into_inner()
                .page
                .ok_or_else(|| client.invalid(action, "missing inventory".into()))?;
            let end = super::inventory_end(&page, pb::Kind::ModuleConfig, None, &request.cursor).map_err(|e| client.invalid(action, e))?;
            inventory_rows(&page).map_err(|e| client.invalid(action, e))?;
            modules.extend(page.members.into_iter().map(|m| (m.name, Some(m.incarnation))));

            if end.complete {
                break;
            }
            if !seen.insert(end.next_cursor.clone()) {
                return Err(client.invalid(action, "repeated inventory cursor".into()));
            }
            request.cursor = end.next_cursor;
        }
    } else {
        modules.push((args[0].clone(), None))
    }
    let columns = env::var("YANET_FORMAT_COLUMNS").ok();
    let wants = |name| change.is_none() && (json || columns.as_ref().is_none_or(|v| v.split(',').any(|c| c == name)));
    let need_connections = wants("connections");
    let need_traffic = wants("packets") || wants("bytes");
    let mut rows = vec![];
    let mut staged = None;
    let port = |v: Option<u32>| v.map_or_else(|| "n/s".to_owned(), |p| p.to_string());
    modules.sort();
    for (module, expected) in modules {
        let chain = client.module_snapshot(action, &module, DEFAULT_EXPORT_BYTES).await?;
        let module_version = chain
            .accepted()
            .filter(|v| expected.as_ref().is_none_or(|id| id == &v.incarnation))
            .ok_or_else(|| client.invalid(action, "stale module inventory".into()))?;
        let export: ModuleConfigExport = chain.finish("module").map_err(|e| client.invalid(action, e))?;
        let bindings = export
            .config
            .filter(|c| c.name == module)
            .and_then(|c| c.bindings)
            .ok_or_else(|| client.invalid(action, "missing module bindings".into()))?;
        let services = bindings.members.len();
        let mut reals = 0;
        let mut enabled = 0;
        let mut sessions = 0;
        for binding in bindings.members {
            let chain = client.vs_snapshot(action, &binding.name, DEFAULT_EXPORT_BYTES).await?;
            let accepted = chain
                .accepted()
                .filter(|v| v.incarnation == binding.incarnation)
                .ok_or_else(|| client.invalid(action, "stale module binding".into()))?;
            let mut export: VsExport = chain.finish("vs").map_err(|e| client.invalid(action, e))?;
            let vs = export
                .vs
                .filter(|v| v.name == binding.name)
                .ok_or_else(|| client.invalid(action, "missing virtual service".into()))?;
            let key = vs
                .key
                .as_ref()
                .ok_or_else(|| client.invalid(action, "missing VS key".into()))?;
            if matches!(view, View::Summary | View::Announce) {
                check_real_state(&export.real_state).map_err(|e| client.invalid(action, e))?;
                let active = export
                    .real_state
                    .iter()
                    .filter(|r| r.admin_enabled == Some(true))
                    .count();
                if view == View::Announce {
                    if active > 0 {
                        let prefix = format!("{}/{}", address_text(&key.vip), key.vip.len() * 8);
                        rows.push(vec![module.clone(), prefix]);
                    }
                } else {
                    reals += export.real_state.len();
                    enabled += active;
                    if need_connections {
                        sessions += connections(&mut client, &binding, vs.parent.as_ref(), &accepted.token, |_| {})
                            .await?
                            .total;
                    }
                }
                continue;
            }
            let proto = match key.protocol() {
                pb::Transport::Tcp => "tcp",
                pb::Transport::Udp => "udp",
                _ => "n/s",
            };
            let scheduler = match vs.scheduler() {
                pb::Scheduler::Wrr => "wrr",
                pb::Scheduler::Wlc => "wlc",
                pb::Scheduler::Hash => "hash",
                _ => "n/s",
            };
            let base = vec![
                module.clone(),
                address_text(&key.vip),
                proto.into(),
                port(key.port),
                scheduler.into(),
            ];
            if view == View::State {
                if !matches(1, &base[1])
                    || (key.protocol.is_some() && !matches(2, &base[2]))
                    || (key.port.is_some() && !matches(3, &base[3]))
                {
                    continue;
                }
                connections(&mut client, &binding, vs.parent.as_ref(), &accepted.token, |record| {
                    let flow = record.key.as_ref().expect("validated session key");
                    let target = record
                        .real
                        .as_ref()
                        .and_then(|r| r.key.as_ref())
                        .expect("validated session real key");
                    let row = vec![
                        module.clone(),
                        address_text(&flow.vip),
                        super::transport_name(flow.protocol).into(),
                        port(flow.vip_port),
                        address_text(&target.destination_address),
                        port(target.port),
                        address_text(&flow.client),
                        port(flow.client_port),
                        "n/s".into(),
                        "n/s".into(),
                    ];
                    if (1..=5).all(|i| matches(i, &row[i])) {
                        rows.push(row);
                    }
                })
                .await?;
                continue;
            }
            if !(1..=3).all(|i| matches(i, &base[i])) {
                continue;
            }
            if real {
                check_real_state(&export.real_state).map_err(|e| client.invalid(action, e))?;
                export.real_state.retain(|state| {
                    let key = state
                        .real
                        .as_ref()
                        .and_then(|r| r.key.as_ref())
                        .expect("validated real key");
                    matches(4, &address_text(&key.destination_address)) && matches(5, &port(key.port))
                });
                if export.real_state.is_empty() {
                    continue;
                }
            }
            let version = vs.metadata.as_deref().unwrap_or("n/s");
            let counts = if need_connections {
                connections(&mut client, &binding, vs.parent.as_ref(), &accepted.token, |_| {}).await?
            } else {
                Connections::default()
            };
            let totals = if need_traffic {
                traffic(&mut client, &binding, &accepted.token, real).await?
            } else {
                Traffic::new()
            };
            if !real {
                rows.push([base, tail(totals.get(&binding.incarnation), counts.total, version)].concat());
                continue;
            }
            for state in export.real_state {
                let target = state
                    .real
                    .ok_or_else(|| client.invalid(action, "missing real".into()))?;
                let key = target
                    .key
                    .as_ref()
                    .ok_or_else(|| client.invalid(action, "missing real key".into()))?;
                let ip = address_text(&key.destination_address);
                let rp = port(key.port);
                if let Some((enabled, weight)) = change {
                    if staged.is_some() {
                        return Err(client.invalid(action, "ambiguous balancer key".into()));
                    }
                    staged = Some(pb::StageRealRequest {
                        module_incarnation: module_version.incarnation.clone(),
                        module: module.clone(),
                        name: binding.name.clone(),
                        expected_token: accepted.token.clone(),
                        target: Some(pb::SetState {
                            real: Some(target),
                            enabled: Some(enabled),
                        }),
                        weight,
                    });
                } else {
                    let enabled = state.admin_enabled.map_or_else(|| "n/s".into(), |v| v.to_string());
                    rows.push(
                        [
                            base.clone(),
                            vec![ip, rp, enabled, state.configured_weight.to_string()],
                            tail(
                                totals.get(&target.incarnation),
                                counts.by_real.get(&target.incarnation).copied().unwrap_or(0),
                                version,
                            ),
                        ]
                        .concat(),
                    );
                }
            }
        }
        if view == View::Summary {
            rows.push(vec![
                module,
                services.to_string(),
                enabled.to_string(),
                reals.to_string(),
                sessions.to_string(),
                "n/s".into(),
            ]);
        }
    }
    if change.is_some() {
        let request = staged.ok_or_else(|| client.invalid(action, "real not found".into()))?;
        client
            .service
            .client()
            .stage_real(request)
            .await
            .map_err(client.service.status(action))?;
    } else {
        let header = view.header();
        if view != View::Summary {
            rows.sort_by_cached_key(|row| {
                let ip = |i: usize| row.get(i).and_then(|v| v.split('/').next()?.parse::<IpAddr>().ok());
                let port = |i: usize| row.get(i).and_then(|v| v.parse::<u16>().ok());
                let target = if real { 5 } else { 4 };
                (
                    row[0].clone(),
                    ip(1),
                    row.get(2).cloned(),
                    port(3),
                    if real || view == View::State {
                        Some((ip(target), port(target + 1)))
                    } else {
                        None
                    },
                    if view == View::State {
                        Some((ip(6), port(7)))
                    } else {
                        None
                    },
                )
            });
            if matches!(view, View::Announce | View::State) {
                rows.dedup();
            }
        }
        if !json && let Some(i) = header.iter().position(|name| *name == "version") {
            for row in &mut rows {
                let version = &mut row[i];
                if version.chars().any(char::is_control) {
                    let mut escaped = String::new();
                    for ch in version.chars() {
                        if ch.is_control() {
                            escaped.extend(ch.escape_default());
                        } else {
                            escaped.push(ch);
                        }
                    }
                    *version = escaped;
                }
            }
        }
        render(header, &rows, json, &keys);
    }
    Ok(())
}

#[derive(Default)]
struct Connections {
    total: u64,
    by_real: HashMap<Vec<u8>, u64>,
}

async fn connections(
    client: &mut V2Service,
    binding: &pb::ObjectRef,
    parent: Option<&pb::ObjectRef>,
    token: &[u8],
    mut visit: impl FnMut(&pb::SessionRecord),
) -> Result<Connections, Error> {
    let action = "list-sessions";
    let mut request = pb::ListSessionsRequest {
        name: binding.name.clone(),
        ..Default::default()
    };
    let mut counts = Connections::default();
    let mut seen = HashSet::new();
    let mut context = None;
    loop {
        let page = client
            .service
            .client()
            .list_sessions(request.clone())
            .await
            .map_err(client.service.status(action))?
            .into_inner()
            .page
            .ok_or_else(|| client.invalid(action, "missing session page".into()))?;
        let (page, end) = super::session_batch(page, &binding.name, &request.cursor).map_err(|e| client.invalid(action, e))?;
        if page.service.as_ref() != parent || page.accepted.as_ref().is_none_or(|accepted| accepted.token != token) {
            return Err(client.service.status(action)(tonic::Status::aborted(
                "virtual service changed during session scan",
            )));
        }
        let current = (page.chain_id, page.clock_domain);
        if page.vs.as_ref() != Some(binding) || context.get_or_insert(current.clone()) != &current {
            return Err(client.service.status(action)(tonic::Status::aborted(
                "session table changed during scan",
            )));
        }
        for record in page.records {
            visit(&record);
            let real = record.real.expect("validated session real");
            counts.total += 1;
            *counts.by_real.entry(real.incarnation).or_default() += 1;
        }

        if end.complete {
            return Ok(counts);
        }
        if !seen.insert(end.next_cursor.clone()) {
            return Err(client.invalid(action, "repeated session cursor".into()));
        }
        request.cursor = end.next_cursor;
    }
}
type Traffic = HashMap<Vec<u8>, pb::CounterValue>;

async fn traffic(client: &mut V2Service, binding: &pb::ObjectRef, token: &[u8], reals: bool) -> Result<Traffic, Error> {
    let action = "get-virtual-service-status";
    let mut request = pb::GetVirtualServiceStatusRequest {
        name: binding.name.clone(),
        incarnation: Some(binding.incarnation.clone()),
        ..Default::default()
    };
    let mut seen = HashSet::new();
    let mut totals = HashMap::new();
    loop {
        let page = client
            .service
            .client()
            .get_virtual_service_status(request.clone())
            .await
            .map_err(client.service.status(action))?
            .into_inner()
            .page
            .ok_or_else(|| client.invalid(action, "missing status page".into()))?;
        if page.vs.as_ref() != Some(binding) || page.accepted_token != token {
            return Err(client.service.status(action)(tonic::Status::aborted(
                "VS changed during counter lookup",
            )));
        }
        let mut groups = page.groups.into_iter();
        if request.cursor.is_empty() {
            if let Some(group) = groups.next().filter(|g| g.semantic_id == b"vs")
                && group.availability() == pb::Availability::Available
                && let Some(value) = group.values.into_iter().find(|v| v.metric == "forwarded")
            {
                totals.insert(binding.incarnation.clone(), value);
            }
            if !reals {
                break;
            }
        }
        // The publisher emits a counter group next to each real, in page order.
        for (row, group) in page.reals.into_iter().zip(groups) {
            if let Some(real) = row.real
                && !real.incarnation.is_empty()
                && group.semantic_id.starts_with(b"real:")
                && group.semantic_id.ends_with(&real.incarnation)
                && group.availability() == pb::Availability::Available
                && let Some(value) = group.values.into_iter().find(|v| v.metric == "forwarded")
            {
                totals.insert(real.incarnation, value);
            }
        }
        let end = page
            .end
            .ok_or_else(|| client.invalid(action, "missing status end".into()))?;
        continuation(end.complete, &end.next_cursor, "status").map_err(|e| client.invalid(action, e))?;
        if end.complete {
            break;
        }
        if !seen.insert(end.next_cursor.clone()) {
            return Err(client.invalid(action, "repeated status cursor".into()));
        }
        request.cursor = end.next_cursor;
    }
    Ok(totals)
}

fn tail(value: Option<&pb::CounterValue>, connections: u64, version: &str) -> Vec<String> {
    let count = |v: Option<u64>| v.map_or_else(|| "n/s".to_owned(), |n| n.to_string());
    vec![
        connections.to_string(),
        count(value.and_then(|v| v.packets)),
        count(value.and_then(|v| v.bytes)),
        version.into(),
    ]
}

fn render(header: &[&str], rows: &[Vec<String>], json: bool, names: &str) {
    if json {
        let mut seen = HashSet::new();
        let keys: Vec<_> = names
            .split_terminator(',')
            .map(|key| header.iter().position(|v| *v == key).filter(|i| seen.insert(*i)))
            .collect();
        let mut root = Value::Null;
        for row in rows {
            let mut node = &mut root;
            for &i in &keys {
                node = &mut node[i.map_or("", |idx| row[idx].as_str())]
            }
            let mut item = Value::Null;
            for (i, &name) in header.iter().enumerate() {
                if !seen.contains(&i) {
                    item[name] = Value::String(row[i].clone())
                }
            }
            if node.is_null() {
                *node = Value::Array(vec![])
            }
            node.as_array_mut().unwrap().push(item);
        }
        println!("{root:#}");
        return;
    }
    let cols = if let Ok(names) = env::var("YANET_FORMAT_COLUMNS") {
        names.split_terminator(',').filter_map(|name|{
            let index=header.iter().position(|v|*v==name);
            if index.is_none() {
                eprintln!("The column name '{name}' in YANET_FORMAT_COLUMNS does not match any available column name. Skipping it.");
                eprintln!("Available column names are: {}",header.join(", "));
            }
            index
        }).collect::<Vec<_>>()
    } else {
        (0..header.len()).collect()
    };
    if cols.is_empty() {
        return;
    }
    let widths: Vec<_> = header
        .iter()
        .enumerate()
        .map(|(i, h)| rows.iter().map(|r| r[i].len()).fold(h.len(), usize::max))
        .collect();
    let line = |cells: &[String]| {
        println!(
            "{}",
            cols.iter()
                .enumerate()
                .map(|(pos, &i)| {
                    let pad = if pos == 0 || pos + 1 < cols.len() {
                        widths[i] - cells[i].len()
                    } else {
                        0
                    };
                    format!("{}{}", cells[i], " ".repeat(pad))
                })
                .collect::<Vec<_>>()
                .join("  ")
        )
    };
    line(&header.iter().copied().map(str::to_owned).collect::<Vec<_>>());
    line(&widths.iter().map(|&w| "-".repeat(w)).collect::<Vec<_>>());
    for row in rows {
        line(row)
    }
}
