use std::process::ExitCode;

use clap::Parser;
use ync::{
    GlobalArgs,
    errors::Error,
    output::{self, CommonFormat},
};

use yanet_cli_l3b::v2;

/// Manage L3B services, virtual services and module configurations.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about, after_help = "Examples:\n  yanet-cli-l3b vs list\n  yanet-cli-l3b vs list --unready\n  yanet-cli-l3b vs status dns-udp\n  yanet-cli-l3b real list dns-udp\n  yanet-cli-l3b real disable dns-udp 203.0.113.1\n\nUse -v for identities and status details, or --format json for scripts.")]
struct Cmd {
    #[command(flatten)]
    mode: v2::V2Cmd,
    #[command(flatten)]
    globals: GlobalArgs,
}

fn main() -> ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<ExitCode, Error> {
    if matches!(cmd.globals.format, CommonFormat::Json) {
        log::set_max_level(log::LevelFilter::Off);
    }
    let mut recovery = None;
    match v2::run(&cmd.globals.connection, cmd.mode, &mut recovery).await {
        Ok(()) => Ok(ExitCode::SUCCESS),
        Err(err) if matches!(cmd.globals.format, CommonFormat::Json) => {
            let mut failure = output::json_failure(&err);
            if let Some(id) = recovery {
                failure["error"]["message"] =
                    format!("{}; resolve with --resolve-incarnation {id}", err.message()).into();
                failure["error"]["planned_incarnation"] = id.into();
            }
            eprintln!("{failure}");
            Ok(ExitCode::from(u8::try_from(err.exit_code()).expect("CLI exit code")))
        }
        Err(err) => match recovery {
            Some(id) => Err(err.with_hint(format!("resolve with --resolve-incarnation {id}"))),
            None => Err(err),
        },
    }
}
