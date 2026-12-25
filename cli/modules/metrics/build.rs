use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "controlplane/ynfb/v1/metrics.fbs").compile()
}
