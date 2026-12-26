//! CLI for the YANET core services.

use core::cmp::Reverse;

use bytesize::ByteSize;
use clap::{CommandFactory, Parser, Subcommand, ValueEnum};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use flatbuffers::FlatBufferBuilder;
use serde::Serialize;
use tabled::builder::Builder;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{ConnectionArgs, LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

mod logging_wire {
    include!(concat!(env!("OUT_DIR"), "/logging_client.rs"));
}

mod memory_wire {
    include!(concat!(env!("OUT_DIR"), "/memory_client.rs"));
}

use self::{
    logging_wire::{
        controlplane::ynfb::v_1 as fb, logging_client::LoggingClient, logging_server::SERVICE_NAME as LOGGING_SERVICE,
    },
    memory_wire::{
        controlplane::ynfb::v_1 as memory, memory_service_client::MemoryServiceClient,
        memory_service_server::SERVICE_NAME as MEMORY_SERVICE,
    },
};

fn memory_client(channel: LayeredChannel) -> MemoryServiceClient {
    MemoryServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// Manages the control plane process (`yanet-controlplane`): its log level and
/// the shared memory its agents run on.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
struct Cmd {
    #[command(subcommand)]
    pub mode: ModeCmd,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

#[derive(Debug, Clone, Subcommand)]
enum ModeCmd {
    /// Manage the log level of the control plane process, covering its Go
    /// logger and the hosted C libraries but not the dataplane.
    #[clap(subcommand)]
    Logging(LoggingCmd),
    /// Manage the shared memory the agents run on.
    #[clap(subcommand)]
    Memory(MemoryCmd),
}

#[derive(Debug, Clone, Parser)]
enum LoggingCmd {
    /// Set the control plane's minimum log level.
    SetLevel(SetLogLevelCmd),
    /// Show the control plane's current minimum log level.
    Show,
}

#[derive(Debug, Clone, Parser)]
struct SetLogLevelCmd {
    /// Minimum log level.
    level: LogLevel,
}

#[derive(Debug, Clone, Subcommand)]
enum MemoryCmd {
    /// List the memory every agent generation holds.
    List,
    /// Grow the memory of a live agent.
    Extend(ExtendCmd),
}

#[derive(Debug, Clone, Parser)]
struct ExtendCmd {
    /// Name of the agent to grow.
    #[arg(add = ArgValueCandidates::new(agent_candidates))]
    agent: String,
    /// How much memory to add, for example 64MiB.
    #[arg(long, value_parser = parse_size)]
    size: ByteSize,
}

fn parse_size(raw: &str) -> Result<ByteSize, String> {
    raw.parse()
        .map_err(|_| format!("expected a size such as 64MiB, got {raw:?}"))
}

/// Log level for the logging service.
#[derive(Debug, Clone, Copy, ValueEnum)]
enum LogLevel {
    Debug,
    Info,
    Warn,
    Error,
}

impl From<LogLevel> for fb::LogLevel {
    fn from(level: LogLevel) -> Self {
        match level {
            LogLevel::Debug => Self::DEBUG,
            LogLevel::Info => Self::INFO,
            LogLevel::Warn => Self::WARN,
            LogLevel::Error => Self::ERROR,
        }
    }
}

#[derive(Debug, Serialize)]
struct LogLevelReport {
    level: String,
}

impl From<fb::LogLevel> for LogLevelReport {
    fn from(level: fb::LogLevel) -> Self {
        Self {
            level: level
                .variant_name()
                .map_or_else(|| level.0.to_string(), str::to_ascii_lowercase),
        }
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

impl LoggingCmd {
    pub fn action(&self) -> &'static str {
        match self {
            LoggingCmd::SetLevel(..) => "set-level",
            LoggingCmd::Show => "show",
        }
    }
}

impl MemoryCmd {
    pub fn action(&self) -> &'static str {
        match self {
            MemoryCmd::List => "list",
            MemoryCmd::Extend(..) => "extend",
        }
    }
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    match cmd.mode {
        ModeCmd::Logging(mode) => run_logging(&cmd.globals.connection, mode).await,
        ModeCmd::Memory(mode) => run_memory(&cmd.globals.connection, mode).await,
    }
}

async fn run_logging(connection: &ConnectionArgs, mode: LoggingCmd) -> Result<(), Error> {
    let action = mode.action();
    let mut service = Service::connect_for(connection, action, LOGGING_SERVICE, |channel| {
        LoggingClient::new(channel)
            .send_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Gzip)
    })
    .await?;

    match mode {
        LoggingCmd::SetLevel(cmd) => {
            service
                .unary(action, cmd.level, async |client, level| {
                    let mut builder = FlatBufferBuilder::new();
                    let args = fb::UpdateLevelRequestArgs { level: level.into() };
                    let root = fb::UpdateLevelRequest::create(&mut builder, &args);
                    let response = client.update_level(FlatRequest::finish(builder, root)).await?;
                    Ok(response.map(|_| ()))
                })
                .await?;

            let level_name = cmd.level.to_possible_value().expect("no skipped variants");
            output::success(
                action,
                format_args!("Set the control plane log level to '{}'.", level_name.get_name()),
            );
        }
        LoggingCmd::Show => {
            let response = service
                .unary(action, (), async |client, ()| {
                    let mut builder = FlatBufferBuilder::new();
                    let root = fb::GetLevelRequest::create(&mut builder, &fb::GetLevelRequestArgs {});
                    let response = client.get_level(FlatRequest::finish(builder, root)).await?;
                    Ok(response.map(|message| LogLevelReport::from(message.root().level())))
                })
                .await?;

            output::data(
                || &response,
                || display::KeyValue::new().row("level", &response.level).print(),
            );
        }
    }

    Ok(())
}

async fn run_memory(connection: &ConnectionArgs, mode: MemoryCmd) -> Result<(), Error> {
    let action = mode.action();
    let mut service = Service::connect_for(connection, action, MEMORY_SERVICE, memory_client).await?;

    match mode {
        MemoryCmd::List => {
            let response = service
                .unary(action, (), async |client, ()| {
                    client.list_arenas(list_arenas_request()).await
                })
                .await?;

            let arenas = response.root().arenas().unwrap_or_default();
            output::data(
                || arenas,
                || {
                    if arenas.is_empty() {
                        output::empty(format_args!("No agents found."));
                        return;
                    }

                    print_arenas(arenas.iter().collect());
                },
            );
        }
        MemoryCmd::Extend(cmd) => {
            let response = service
                .unary_with(
                    action,
                    &cmd,
                    service.not_found(action, &format!("agent '{}'", cmd.agent)),
                    async |client, cmd| {
                        let mut builder = FlatBufferBuilder::new();
                        let args = memory::ExtendAgentRequestArgs {
                            agent: Some(builder.create_string(&cmd.agent)),
                            size: cmd.size.as_u64(),
                        };
                        let root = memory::ExtendAgentRequest::create(&mut builder, &args);
                        client.extend_agent(FlatRequest::finish(builder, root)).await
                    },
                )
                .await?;

            output::success(
                action,
                format_args!(
                    "Agent '{}' now holds {}.",
                    cmd.agent,
                    ByteSize::b(response.root().memory_limit())
                ),
            );
        }
    }

    Ok(())
}

fn list_arenas_request() -> FlatRequest<memory::ListArenasRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = memory::ListArenasRequest::create(&mut builder, &memory::ListArenasRequestArgs {});
    FlatRequest::finish(builder, root)
}

/// Preserve registry order for equal generations so the live arena stays first.
fn print_arenas(mut arenas: Vec<memory::ArenaInfo<'_>>) {
    arenas.sort_by_key(|arena| (arena.agent().unwrap_or_default(), Reverse(arena.generation())));

    let headers = ["Agent", "Generation", "PID", "Limit", "Free", "Retired"];
    let mut builder = Builder::with_capacity(arenas.len() + 1, headers.len());
    builder.push_record(headers);
    for arena in arenas {
        builder.push_record([
            arena.agent().unwrap_or_default().to_owned(),
            arena.generation().to_string(),
            arena.pid().to_string(),
            ByteSize::b(arena.memory_limit()).to_string(),
            ByteSize::b(arena.free_bytes()).to_string(),
            if arena.retired() { "yes" } else { "no" }.to_owned(),
        ]);
    }
    display::print_table(builder.build());
}

fn agent_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, memory_client, async move |mut client| {
        let response = client.list_arenas(list_arenas_request()).await?.into_inner();
        Ok(live_agent_names(response.root()))
    })
}

fn live_agent_names(response: memory::ListArenasResponse<'_>) -> Vec<String> {
    let mut names: Vec<_> = response
        .arenas()
        .unwrap_or_default()
        .iter()
        .filter(|arena| !arena.retired())
        .map(|arena| arena.agent().unwrap_or_default().to_owned())
        .collect();
    names.sort_unstable();
    names.dedup();
    names
}

#[cfg(test)]
mod tests {
    use serde_json::json;
    use ync::rpc::{Decode, FlatResponse};

    use super::*;

    /// Builds a verified listing with counters beyond exact floating-point
    /// range.
    fn arena_response(agents: &[(&str, bool)]) -> FlatResponse<memory::ListArenasResponse<'static>> {
        let mut builder = FlatBufferBuilder::new();
        let mut offsets = Vec::with_capacity(agents.len());
        for &(name, retired) in agents {
            let args = memory::ArenaInfoArgs {
                agent: Some(builder.create_string(name)),
                generation: u64::MAX,
                pid: 0,
                memory_limit: u64::MAX - 7,
                free_bytes: (1 << 53) + 1,
                retired,
            };
            offsets.push(memory::ArenaInfo::create(&mut builder, &args));
        }
        let arenas = builder.create_vector(&offsets);
        let root =
            memory::ListArenasResponse::create(&mut builder, &memory::ListArenasResponseArgs { arenas: Some(arenas) });
        builder.finish_minimal(root);
        FlatResponse::decode_message(builder.finished_data().to_vec().into()).unwrap()
    }

    #[test]
    fn test_arena_json_preserves_full_width_counters_and_defaults() {
        let response = arena_response(&[("route", false)]);
        assert_eq!(
            json!([{
                "agent": "route", "generation": u64::MAX, "pid": 0, "memory_limit": u64::MAX - 7,
                "free_bytes": 9_007_199_254_740_993_u64, "retired": false
            }]),
            serde_json::to_value(response.root().arenas().unwrap_or_default()).unwrap(),
        );
    }

    #[test]
    fn test_live_agent_names_sorts_deduplicates_and_skips_retired_arenas() {
        let response = arena_response(&[("route", false), ("forward", true), ("acl", false), ("route", false)]);
        assert_eq!(["acl", "route"], *live_agent_names(response.root()));
    }

    #[test]
    fn test_log_level_report_known_values() {
        for (level, expected) in [
            (LogLevel::Debug, "debug"),
            (LogLevel::Info, "info"),
            (LogLevel::Warn, "warn"),
            (LogLevel::Error, "error"),
        ] {
            let report = LogLevelReport::from(fb::LogLevel::from(level));
            assert_eq!(expected, report.level);
        }
    }

    #[test]
    fn test_log_level_report_unknown_number_is_a_json_string() {
        let report = LogLevelReport::from(fb::LogLevel(7));
        assert_eq!(r#"{"level":"7"}"#, serde_json::to_string(&report).unwrap());
    }
}
