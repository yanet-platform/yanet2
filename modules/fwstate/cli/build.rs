use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/fwstate/controlplane/fwstatefb/v1/fwstate.fbs")
        .serialize(&["modules.fwstate.controlplane.fwstatefb.v1.ShowConfigResponse"])
        .compile()
}
