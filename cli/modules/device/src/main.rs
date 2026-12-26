//! CLI for YANET "device list" command.
//!
//! Lists all configured devices with their registry indices, allowing
//! consumers to resolve numeric device_id values (e.g. from a ring
//! record's `device_id`) to human-readable names.

use clap::Parser;
use colored::Colorize;
use device_client::{SERVICE_NAME, client, list_request};
use ync::{GlobalArgs, client::Service, errors::Error, output};

/// Lists the configured devices with their registry indices.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    #[command(flatten)]
    pub globals: GlobalArgs,
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = "device-list";
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;
    let response = service
        .unary(action, list_request(), async |client, request| {
            client.list(request).await
        })
        .await?;
    let response = response.root();

    output::data(
        || response,
        || {
            let ids = response.ids().unwrap_or_default();
            if ids.is_empty() {
                output::empty(format_args!("No devices found."));
                return;
            }

            println!("{:<8} {:<12} {}", "INDEX".bold(), "TYPE".bold(), "NAME".bold());
            for device in ids {
                println!(
                    "{:<8} {:<12} {}",
                    device.index(),
                    device.type_().unwrap_or_default(),
                    device.name().unwrap_or_default()
                );
            }
        },
    );

    Ok(())
}
