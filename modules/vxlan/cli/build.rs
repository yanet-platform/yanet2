use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/vxlan/controlplane/vxlanfb/v1/vxlan.fbs").compile()
}
