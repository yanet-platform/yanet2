use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "controlplane/ynfb/v1/pipeline.fbs")
        .serialize(&["common.commonfb.v1.PipelineId", "controlplane.ynfb.v1.Pipeline"])
        .compile()
}
