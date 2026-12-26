use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/nat64/controlplane/nat64fb/v1/nat64.fbs")
        .serialize(&["modules.nat64.controlplane.nat64fb.v1.ShowConfigResponse"])
        .compile()
}
