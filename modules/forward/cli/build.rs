use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/forward/controlplane/forwardfb/v1/forward.fbs")
        .serialize(&[
            "modules.forward.controlplane.forwardfb.v1.Action",
            "common.filterfb.v1.Device",
            "common.filterfb.v1.VlanRange",
        ])
        .compile()
}
