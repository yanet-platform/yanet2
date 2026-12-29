use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/vlan/controlplane/vlanfb/v1/vlan.fbs").compile()
}
