//! CLI for the YANET gateway service registry.

use std::time::SystemTime;

use clap::Parser;
use tabled::Tabled;
use ync::{
    GlobalArgs,
    client::Connection,
    errors::Error,
    gateway::{self, BackendKind, RegisteredBackend, Timestamp},
    humanfmt, output,
};

/// Inspects the gateway service registry.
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
    /// List all services registered with the gateway.
    List,
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let connection = Connection::connect_for(&cmd.globals.connection, "gateway").await?;
    match cmd.mode {
        ModeCmd::List => list_services(&connection).await,
    }
}

async fn list_services(connection: &Connection) -> Result<(), Error> {
    let registry = gateway::list_services(connection, "gateway").await?;
    output::data(
        || registry.services().collect::<Vec<_>>(),
        || {
            let rows: Vec<ServiceRow> = registry.services().map(ServiceRow::from).collect();

            if rows.is_empty() {
                output::empty(format_args!("No services registered."));
                return;
            }

            ync::display::print_table_from_entries(&rows);
        },
    );

    Ok(())
}

/// A displayable row for the gateway services table.
#[derive(Debug, Tabled)]
pub struct ServiceRow {
    #[tabled(rename = "Name")]
    pub name: String,
    #[tabled(rename = "Kind")]
    pub kind: String,
    #[tabled(rename = "Endpoint")]
    pub endpoint: String,
    #[tabled(rename = "Last seen")]
    pub last_seen: String,
}

impl From<RegisteredBackend<'_>> for ServiceRow {
    fn from(backend: RegisteredBackend<'_>) -> Self {
        let (name, endpoint) = backend
            .backend
            .map(|desc| (desc.name.to_owned(), desc.endpoint.to_owned()))
            .unwrap_or_default();

        Self {
            name,
            kind: kind_display(backend.kind),
            endpoint,
            last_seen: last_seen_cell(backend.kind, backend.last_seen_at.as_ref()),
        }
    }
}

/// Returns the human-readable label for a `BackendKind`.
fn kind_display(kind: BackendKind) -> String {
    match kind {
        BackendKind::Builtin => "built-in".to_string(),
        BackendKind::InProcess => "in-process".to_string(),
        BackendKind::External => "external".to_string(),
        BackendKind::Unspecified => "unspecified".to_string(),
    }
}

/// Only external services send heartbeats. Unknown kinds still show an age
/// so a stale external registration remains visible.
fn last_seen_cell(kind: BackendKind, ts: Option<&Timestamp>) -> String {
    match kind {
        BackendKind::Builtin | BackendKind::InProcess => "\u{2014}".to_string(),
        BackendKind::External | BackendKind::Unspecified => ts
            .filter(|ts| ts.seconds != 0 || ts.nanos != 0)
            .map(|ts| humanfmt::age_since(ts.seconds, SystemTime::now()))
            .unwrap_or_else(|| "-".to_string()),
    }
}

#[cfg(test)]
mod test {
    use super::*;

    #[test]
    fn test_kind_display_all_variants() {
        assert_eq!("built-in", kind_display(BackendKind::Builtin));
        assert_eq!("in-process", kind_display(BackendKind::InProcess));
        assert_eq!("external", kind_display(BackendKind::External));
        assert_eq!("unspecified", kind_display(BackendKind::Unspecified));
    }

    #[test]
    fn test_last_seen_cell_builtin_shows_em_dash() {
        let ts = Timestamp { seconds: 1_000_000, nanos: 0 };
        assert_eq!("\u{2014}", last_seen_cell(BackendKind::Builtin, Some(&ts)));
    }

    #[test]
    fn test_last_seen_cell_in_process_shows_em_dash() {
        let ts = Timestamp { seconds: 1_000_000, nanos: 0 };
        assert_eq!("\u{2014}", last_seen_cell(BackendKind::InProcess, Some(&ts)));
    }

    #[test]
    fn test_last_seen_cell_external_shows_age() {
        let now = SystemTime::now().duration_since(std::time::UNIX_EPOCH).unwrap();
        let ts = Timestamp {
            seconds: now.as_secs() as i64 - 5,
            nanos: 0,
        };
        assert_ne!("\u{2014}", last_seen_cell(BackendKind::External, Some(&ts)));
    }

    #[test]
    fn test_last_seen_cell_unspecified_shows_age() {
        let now = SystemTime::now().duration_since(std::time::UNIX_EPOCH).unwrap();
        let ts = Timestamp {
            seconds: now.as_secs() as i64 - 5,
            nanos: 0,
        };
        assert_ne!("\u{2014}", last_seen_cell(BackendKind::Unspecified, Some(&ts)));
    }
}
