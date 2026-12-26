use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/decap/controlplane/decapfb/v1/decap.fbs").compile()
}
