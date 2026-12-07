use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    // The v1 messages derive `Serialize`: they are printed as JSON by the
    // existing commands. The v2 messages are rendered by hand, and a oneof
    // enum has no `Serialize` of its own.
    ync_build::client("../../..", &["modules/l3b/controlplane/l3bpb/v2/l3b.proto"]).compile()?;

    ync_build::client("../../..", &["modules/l3b/controlplane/l3bpb/v1/l3b.proto"])
        .with(|builder| builder.message_attribute(".", "#[derive(Serialize)]"))
        .compile()
}
