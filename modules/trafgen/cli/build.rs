use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/trafgen/controlplane/trafgenfb/v1/trafgen.fbs").compile()
}
