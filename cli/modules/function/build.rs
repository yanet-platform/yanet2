use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "controlplane/ynfb/v1/function.fbs")
        .serialize(&["common.commonfb.v1.FunctionId", "controlplane.ynfb.v1.Function"])
        .compile()
}
