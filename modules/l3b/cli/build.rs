use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::client("../../..", &["modules/l3b/controlplane/l3bpb/v2/l3b.proto"]).compile()
}
