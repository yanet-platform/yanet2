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
        || registry.services(),
        || {
            let services = registry.services();
            if services.is_empty() {
                output::empty(format_args!("No services registered."));
                return;
            }

            ync::display::print_table_from_entries(services.iter().map(ServiceRow::from));
        },
    );

    Ok(())
}

/// A displayable row for the gateway services table.
#[derive(Debug, Tabled)]
pub struct ServiceRow<'a> {
    #[tabled(rename = "Name")]
    pub name: &'a str,
    #[tabled(rename = "Kind")]
    pub kind: &'static str,
    #[tabled(rename = "Endpoint")]
    pub endpoint: &'a str,
    #[tabled(rename = "Last seen")]
    pub last_seen: String,
}

impl<'a> From<RegisteredBackend<'a>> for ServiceRow<'a> {
    fn from(backend: RegisteredBackend<'a>) -> Self {
        let (name, endpoint) = backend
            .backend()
            .map(|desc| (desc.name().unwrap_or_default(), desc.endpoint().unwrap_or_default()))
            .unwrap_or_default();

        Self {
            name,
            kind: kind_display(backend.kind()),
            endpoint,
            last_seen: last_seen_cell(backend.kind(), backend.last_seen_at()),
        }
    }
}

fn kind_display(kind: BackendKind) -> &'static str {
    match kind {
        BackendKind::BACKEND_KIND_BUILTIN => "built-in",
        BackendKind::BACKEND_KIND_IN_PROCESS => "in-process",
        BackendKind::BACKEND_KIND_EXTERNAL => "external",
        _ => "unspecified",
    }
}

/// Only external services send heartbeats. Unknown kinds still show an age
/// so a stale external registration remains visible.
fn last_seen_cell(kind: BackendKind, ts: Option<&Timestamp>) -> String {
    match kind {
        BackendKind::BACKEND_KIND_BUILTIN | BackendKind::BACKEND_KIND_IN_PROCESS => "\u{2014}".to_string(),
        _ => ts
            .filter(|ts| ts.seconds() != 0 || ts.nanos() != 0)
            .map(|ts| humanfmt::age_since(ts.seconds(), SystemTime::now()))
            .unwrap_or_else(|| "-".to_string()),
    }
}

#[cfg(test)]
mod test {
    use super::*;

    #[test]
    fn test_kind_display_all_variants() {
        assert_eq!("built-in", kind_display(BackendKind::BACKEND_KIND_BUILTIN));
        assert_eq!("in-process", kind_display(BackendKind::BACKEND_KIND_IN_PROCESS));
        assert_eq!("external", kind_display(BackendKind::BACKEND_KIND_EXTERNAL));
        assert_eq!("unspecified", kind_display(BackendKind::BACKEND_KIND_UNSPECIFIED));
        assert_eq!("unspecified", kind_display(BackendKind(99)));
    }

    #[test]
    fn test_last_seen_cell_builtin_shows_em_dash() {
        let ts = Timestamp::new(1_000_000, 0);
        assert_eq!("\u{2014}", last_seen_cell(BackendKind::BACKEND_KIND_BUILTIN, Some(&ts)));
    }

    #[test]
    fn test_last_seen_cell_in_process_shows_em_dash() {
        let ts = Timestamp::new(1_000_000, 0);
        assert_eq!(
            "\u{2014}",
            last_seen_cell(BackendKind::BACKEND_KIND_IN_PROCESS, Some(&ts))
        );
    }

    #[test]
    fn test_last_seen_cell_external_shows_age() {
        let now = SystemTime::now().duration_since(std::time::UNIX_EPOCH).unwrap();
        let ts = Timestamp::new(now.as_secs() as i64 - 5, 0);
        assert_ne!(
            "\u{2014}",
            last_seen_cell(BackendKind::BACKEND_KIND_EXTERNAL, Some(&ts))
        );
    }

    #[test]
    fn test_last_seen_cell_unspecified_shows_age() {
        let now = SystemTime::now().duration_since(std::time::UNIX_EPOCH).unwrap();
        let ts = Timestamp::new(now.as_secs() as i64 - 5, 0);
        assert_ne!(
            "\u{2014}",
            last_seen_cell(BackendKind::BACKEND_KIND_UNSPECIFIED, Some(&ts))
        );
    }
}
