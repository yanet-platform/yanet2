use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers(
        "../../..",
        "modules/route-mpls/controlplane/routemplsfb/v1/routempls.fbs",
    )
    .serialize(&["modules.route_mpls.controlplane.routemplsfb.v1.ShowConfigResponse"])
    .compile()
}
