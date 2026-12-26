use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/unrdup/controlplane/unrdupfb/v1/unrdup.fbs")
        .serialize(&["modules.unrdup.controlplane.unrdupfb.v1.Config"])
        .compile()
}
