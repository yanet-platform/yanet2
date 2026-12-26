use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "devices/plain/controlplane/plainfb/v1/plain.fbs")
        .serialize(&["devices.plain.controlplane.plainfb.v1.ShowDevicePlainResponse"])
        .compile()
}
