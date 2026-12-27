use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/l3b/controlplane/l3bfb/v1/l3b.fbs")
        .serialize(&[
            "modules.l3b.controlplane.l3bfb.v1.GetServiceResponse",
            "modules.l3b.controlplane.l3bfb.v1.ListSessionsResponse",
        ])
        .compile()?;
    ync_build::flatbuffers("../../..", "modules/l3b/controlplane/l3bfb/v2/l3b_v2.fbs")
        .serialize(&[
            "modules.l3b.controlplane.l3bfb.v2.VsStatusPage",
            "modules.l3b.controlplane.l3bfb.v2.PublicationStatusPage",
        ])
        .serialize_bytes("crate::v2::encode_bytes")
        .compile()
}
