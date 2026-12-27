use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/route/controlplane/routefb/v1/route.fbs")
        .serialize(&[
            "modules.route.controlplane.routefb.v1.FIBEntry",
            "modules.route.controlplane.routefb.v1.FIBHost",
        ])
        .compile()
}
