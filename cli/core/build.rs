use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../..", "controlplane/ynfb/v1/gateway.fbs")
        .runtime("::ync_rpc")
        .compile()
}
