use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/dscp/controlplane/dscpfb/v1/dscp.fbs")
        .serialize(&["modules.dscp.controlplane.dscpfb.v1.DscpConfig"])
        .compile()
}
