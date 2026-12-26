use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers(
        "../../..",
        "objects/fwstate/controlplane/fwstatemapfb/v1/fwstatemap.fbs",
    )
    .serialize(&[
        "objects.fwstate.controlplane.fwstatemapfb.v1.GetMapStatsResponse",
        "objects.fwstate.controlplane.fwstatemapfb.v1.FwStateEntry",
    ])
    .compile()
}
