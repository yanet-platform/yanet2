use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::client("../../..", &["controlplane/ynpb/v1/device.proto"])
        .runtime("::ync_rpc")
        .serialize()
        .compile()
}
