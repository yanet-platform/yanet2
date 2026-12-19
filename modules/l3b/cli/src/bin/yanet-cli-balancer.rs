use std::process::ExitCode;

use yanet_cli_l3b::v2::legacy::{Cmd, run};

fn main() -> ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}
