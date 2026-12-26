use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "controlplane/ynfb/v1/logging.fbs").compile()?;
    ync_build::flatbuffers("../../..", "controlplane/ynfb/v1/memory.fbs")
        .serialize(&["controlplane.ynfb.v1.ArenaInfo"])
        .compile()
}
