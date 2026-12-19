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
#[command(version = ync::version(), about, after_help = "Examples:\n  yanet-cli-l3b vs list\n  yanet-cli-l3b vs status dns-udp\n  yanet-cli-l3b real disable dns-udp 203.0.113.1")]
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
    match v2::run(&cmd.globals.connection, cmd.mode).await {
        Ok(()) => Ok(ExitCode::SUCCESS),
        Err(err) if matches!(cmd.globals.format, CommonFormat::Json) => {
            eprintln!("{}", output::json_failure(&err));
            Ok(ExitCode::from(u8::try_from(err.exit_code()).expect("CLI exit code")))
        }
        Err(err) => Err(err),
    }
}
