use clap::Parser;
use ync::{GlobalArgs, errors::Error};

mod document;
mod v2;

#[cfg(test)]
mod v2_test;

#[cfg(test)]
use {http_body as _, serde_json as _, tempfile as _, tokio as _};

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod modules {
    pub mod acl {
        pub mod controlplane {
            pub mod aclpb {
                pub mod v1 {
                    tonic::include_proto!("modules.acl.controlplane.aclpb.v1");
                }
            }
        }
    }
    pub mod l3b {
        pub mod controlplane {
            pub mod l3bpb {
                pub mod v2 {
                    tonic::include_proto!("modules.l3b.controlplane.l3bpb.v2");
                }
            }
        }
    }
}
pub use modules::l3b::controlplane::l3bpb::v2 as l3bpb_v2;

// YAML null and the quoted name "null" have distinct meanings.
fn deserialize_required_string<'de, D: serde::Deserializer<'de>>(deserializer: D) -> Result<String, D::Error> {
    document::scalar::<D, Option<String>>(deserializer)?
        .ok_or_else(|| serde::de::Error::custom("a required string must not be null; quote it for that name"))
}

/// Manage L3B services, virtual services and module configurations.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about, flatten_help = true)]
struct Cmd {
    #[clap(subcommand)]
    mode: ModeCmd,
    #[command(flatten)]
    globals: GlobalArgs,
}

#[derive(Debug, Clone, Parser)]
enum ModeCmd {
    /// Manage L3B resources through the v2 API.
    V2(v2::V2Cmd),
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let ModeCmd::V2(command) = cmd.mode;
    v2::run(&cmd.globals.connection, command).await
}
