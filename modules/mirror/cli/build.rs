use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/mirror/controlplane/mirrorfb/v1/mirror.fbs")
        .serialize(&["modules.mirror.controlplane.mirrorfb.v1.ShowConfigResponse"])
        .compile()
}
