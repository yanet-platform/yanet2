use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers(
        "../../..",
        "modules/blackhole/controlplane/blackholefb/v1/blackhole.fbs",
    )
    .serialize(&["modules.blackhole.controlplane.blackholefb.v1.ShowConfigResponse"])
    .compile()
}
