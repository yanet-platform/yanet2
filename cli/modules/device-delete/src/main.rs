//! CLI for YANET "device delete" command.

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use device_client::{SERVICE_NAME, client, delete_request};
use ync::{GlobalArgs, client::Service, errors::Error, output};

/// Deletes a configured device.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    /// Name of the device to delete.
    #[arg(add = ArgValueCandidates::new(device_candidates))]
    pub name: String,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = "delete";
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    let name = cmd.name;
    service
        .unary_with(
            action,
            delete_request(&name),
            service.not_found(action, &format!("device '{name}'")),
            async |client, request| client.delete(request).await,
        )
        .await?;

    output::success(action, format_args!("Deleted device '{name}'."));

    Ok(())
}

fn device_candidates() -> Vec<CompletionCandidate> {
    device_client::candidates(Cmd::command, None)
}
