use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "controlplane/ynfb/v1/inspect.fbs")
        .serialize(&["controlplane.ynfb.v1.InspectResponse"])
        .compile()
}
